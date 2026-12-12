/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package client

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/cgroups/v3"
	"github.com/containerd/containerd/api/types/runc/options"
	. "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/containerd/v2/plugins"
	"github.com/containerd/containerd/v2/plugins/snapshots/overlay"
	"github.com/containerd/containerd/v2/plugins/snapshots/overlay/overlayutils"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/opencontainers/image-spec/identity"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"
)

// TestDaemonRuntimeRoot ensures plugin.linux.runtime_root is not ignored
func TestDaemonRuntimeRoot(t *testing.T) {
	runtimeRoot := t.TempDir()
	configTOML := `
version = 2
[plugins]
 [plugins."io.containerd.grpc.v1.cri"]
   stream_server_port = "0"
`

	client, _, cleanup := newDaemonWithConfig(t, configTOML)
	defer cleanup()

	ctx, cancel := testContext(t)
	defer cancel()
	// FIXME(AkihiroSuda): import locally frozen image?
	image, err := client.Pull(ctx, testImage, WithPullUnpack)
	if err != nil {
		t.Fatal(err)
	}

	id := t.Name()
	container, err := client.NewContainer(ctx, id, WithNewSnapshot(id, image), WithNewSpec(oci.WithImageConfig(image), withProcessArgs("top")), WithRuntime(plugins.RuntimeRuncV2, &options.Options{
		Root: runtimeRoot,
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer container.Delete(ctx, WithSnapshotCleanup)

	task, err := container.NewTask(ctx, empty())
	if err != nil {
		t.Fatal(err)
	}
	defer task.Delete(ctx)

	status, err := task.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}

	containerPath := filepath.Join(runtimeRoot, testNamespace, id)
	if _, err = os.Stat(containerPath); err != nil {
		t.Errorf("error while getting stat for %s: %v", containerPath, err)
	}

	if err = task.Kill(ctx, syscall.SIGKILL); err != nil {
		t.Error(err)
	}
	<-status
}

// code most copy from https://github.com/opencontainers/runc
func getCgroupPath() (map[string]string, error) {
	cgroupPath := make(map[string]string)
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		text := scanner.Text()
		fields := strings.Split(text, " ")
		// Safe as mountinfo encodes mountpoints with spaces as \040.
		_, after, _ := strings.Cut(text, " - ")
		postSeparatorFields := strings.Fields(after)
		numPostFields := len(postSeparatorFields)

		// This is an error as we can't detect if the mount is for "cgroup"
		if numPostFields == 0 {
			continue
		}

		if postSeparatorFields[0] == "cgroup" {
			// Check that the mount is properly formatted.
			if numPostFields < 3 {
				continue
			}
			cgroupPath[filepath.Base(fields[4])] = fields[4]
		}
	}

	return cgroupPath, nil
}

// TestDaemonCustomCgroup ensures plugin.cgroup.path is not ignored
func TestDaemonCustomCgroup(t *testing.T) {
	if cgroups.Mode() == cgroups.Unified {
		t.Skip("test requires cgroup1")
	}
	cgroupPath, err := getCgroupPath()
	if err != nil {
		t.Fatal(err)
	}
	if len(cgroupPath) == 0 {
		t.Skip("skip TestDaemonCustomCgroup since no cgroup path available")
	}

	customCgroup := strconv.Itoa(time.Now().Nanosecond())
	configTOML := `
version = 2
[cgroup]
  path = "` + customCgroup + `"`

	_, _, cleanup := newDaemonWithConfig(t, configTOML)

	defer func() {
		// do cgroup path clean
		for _, v := range cgroupPath {
			if _, err := os.Stat(filepath.Join(v, customCgroup)); err == nil {
				if err := os.RemoveAll(filepath.Join(v, customCgroup)); err != nil {
					t.Logf("failed to remove cgroup path %s", filepath.Join(v, customCgroup))
				}
			}
		}
	}()

	defer cleanup()

	paths := []string{
		"devices",
		"memory",
		"cpu",
		"blkio",
	}

	for _, p := range paths {
		v := cgroupPath[p]
		if v == "" {
			continue
		}
		path := filepath.Join(v, customCgroup)
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				t.Fatalf("custom cgroup path %s should exist, actually not", path)
			}
		}
	}
}

func TestDaemonOverlayLayerContentCaches(t *testing.T) {
	ctx, cancel := testContext(t)
	defer cancel()

	preloadCacheRoot := func(t *testing.T, rootDir string) {
		t.Helper()
		preloadConfig := fmt.Sprintf(`
version = 3
root = %q
[plugins."io.containerd.cri.v1.runtime"]
  stream_server_port = "0"
`, rootDir)
		preloadClient, _, preloadCleanup := newDaemonWithConfig(t, preloadConfig)
		defer preloadCleanup()

		_, err := preloadClient.Pull(ctx, testImage, WithPullUnpack)
		require.NoError(t, err)
	}

	assertPrimarySnapshotsFromCache := func(t *testing.T, client *Client, primaryRoot string) {
		t.Helper()
		var committed int
		require.NoError(t, client.SnapshotService("overlayfs").Walk(ctx, func(_ context.Context, info snapshots.Info) error {
			if info.Kind == snapshots.KindCommitted {
				committed++
			}
			return nil
		}))
		require.NotZero(t, committed, "primary snapshotter must record committed snapshots")

		primarySnapshotsDir := filepath.Join(primaryRoot, "io.containerd.snapshotter.v1.overlayfs", "snapshots")
		primaryEntries, err := os.ReadDir(primarySnapshotsDir)
		require.NoError(t, err)
		require.Empty(t, primaryEntries, "cached layers must not create local snapshot directories")
	}

	runContainerFromImage := func(t *testing.T, client *Client, img Image, id string) {
		t.Helper()
		container, err := client.NewContainer(
			ctx,
			id,
			WithNewSnapshot(id, img),
			WithNewSpec(oci.WithImageConfig(img), withExitStatus(0)),
		)
		require.NoError(t, err)
		defer container.Delete(ctx, WithSnapshotCleanup)

		task, err := container.NewTask(ctx, empty())
		require.NoError(t, err)
		defer task.Delete(ctx)

		statusC, err := task.Wait(ctx)
		require.NoError(t, err)

		require.NoError(t, task.Start(ctx))
		status := <-statusC
		code, _, err := status.Result()
		require.NoError(t, err)
		require.EqualValues(t, 0, code)
	}

	t.Run("SnapshotterRootCache", func(t *testing.T) {
		cacheRoot := t.TempDir()
		primaryRoot := t.TempDir()

		preloadCacheRoot(t, cacheRoot)
		cacheOverlayRoot := filepath.Join(cacheRoot, "io.containerd.snapshotter.v1.overlayfs")
		cacheSnapshotsDir := filepath.Join(cacheOverlayRoot, "snapshots")
		cacheEntriesBefore, err := os.ReadDir(cacheSnapshotsDir)
		require.NoError(t, err)
		require.NotEmpty(t, cacheEntriesBefore)

		primaryConfig := fmt.Sprintf(`
version = 3
root = %q
[plugins."io.containerd.cri.v1.runtime"]
  stream_server_port = "0"
[plugins."io.containerd.snapshotter.v1.overlayfs"]
  layer_content_caches = [%q]
`, primaryRoot, cacheOverlayRoot)
		client, _, cleanup := newDaemonWithConfig(t, primaryConfig)
		defer cleanup()

		img, err := client.Pull(ctx, testImage, WithPullUnpack)
		require.NoError(t, err)

		// Primary snapshots directory must remain empty because cached layers
		// are mounted directly from the cache without creating local layer dirs.
		assertPrimarySnapshotsFromCache(t, client, primaryRoot)

		runContainerFromImage(t, client, img, "ctr-overlay-cache")

		require.NoError(t, client.ImageService().Delete(ctx, testImage, images.SynchronousDelete()))

		cacheEntriesAfter, err := os.ReadDir(cacheSnapshotsDir)
		require.NoError(t, err)
		require.Len(t, cacheEntriesAfter, len(cacheEntriesBefore), "cache snapshots must remain untouched after image deletion")
	})

	t.Run("ReadOnlyCacheMount", func(t *testing.T) {
		cacheBackingRoot := t.TempDir()
		cacheROMount := t.TempDir()
		primaryRoot := t.TempDir()

		preloadCacheRoot(t, cacheBackingRoot)

		require.NoError(t, syscall.Mount(cacheBackingRoot, cacheROMount, "none", syscall.MS_BIND|syscall.MS_REC, ""))
		t.Cleanup(func() {
			_ = syscall.Unmount(cacheROMount, syscall.MNT_DETACH)
		})
		require.NoError(t, syscall.Mount("none", cacheROMount, "", syscall.MS_REMOUNT|syscall.MS_BIND|syscall.MS_RDONLY, ""))

		primaryConfig := fmt.Sprintf(`
version = 3
root = %q
[plugins."io.containerd.cri.v1.runtime"]
  stream_server_port = "0"
[plugins."io.containerd.snapshotter.v1.overlayfs"]
  layer_content_caches = [%q]
`, primaryRoot, cacheROMount)
		client, _, cleanup := newDaemonWithConfig(t, primaryConfig)
		defer cleanup()

		img, err := client.Pull(ctx, testImage, WithPullUnpack)
		require.NoError(t, err)

		// Verify layers were actually served from the read-only cache mount
		// rather than falling back to downloading and extracting locally.
		assertPrimarySnapshotsFromCache(t, client, primaryRoot)

		runContainerFromImage(t, client, img, "ctr-overlay-ro-cache")

		require.NoError(t, client.ImageService().Delete(ctx, testImage, images.SynchronousDelete()))

		roSnapshotsDir := filepath.Join(cacheROMount, "io.containerd.snapshotter.v1.overlayfs", "snapshots")
		entries, err := os.ReadDir(roSnapshotsDir)
		require.NoError(t, err)
		require.NotEmpty(t, entries, "read-only cache snapshots must remain on disk")
	})

	t.Run("DetachedCacheMount", func(t *testing.T) {
		cacheBackingRoot := t.TempDir()
		cacheROMount := t.TempDir()
		primaryRoot := t.TempDir()

		preloadCacheRoot(t, cacheBackingRoot)

		mounted := false
		require.NoError(t, syscall.Mount(cacheBackingRoot, cacheROMount, "none", syscall.MS_BIND|syscall.MS_REC, ""))
		mounted = true
		t.Cleanup(func() {
			if mounted {
				_ = syscall.Unmount(cacheROMount, syscall.MNT_DETACH)
			}
		})
		require.NoError(t, syscall.Mount("none", cacheROMount, "", syscall.MS_REMOUNT|syscall.MS_BIND|syscall.MS_RDONLY, ""))

		primaryConfig := fmt.Sprintf(`
version = 3
root = %q
[plugins."io.containerd.cri.v1.runtime"]
  stream_server_port = "0"
[plugins."io.containerd.snapshotter.v1.overlayfs"]
  layer_content_caches = [%q]
`, primaryRoot, cacheROMount)
		client, _, cleanup := newDaemonWithConfig(t, primaryConfig)
		defer cleanup()

		img, err := client.Pull(ctx, testImage, WithPullUnpack)
		require.NoError(t, err)
		assertPrimarySnapshotsFromCache(t, client, primaryRoot)
		runContainerFromImage(t, client, img, "ctr-overlay-before-detach")

		// Detach the cache mount while the daemon keeps its in-memory index and
		// primary metadata still references the cached layer path.
		require.NoError(t, syscall.Unmount(cacheROMount, syscall.MNT_DETACH))
		mounted = false

		// Creating a container backed by the detached cache fails with an
		// explicit layer_content_caches error rather than mounting an empty dir.
		_, err = client.NewContainer(
			ctx,
			"ctr-overlay-after-detach",
			WithNewSnapshot("ctr-overlay-after-detach", img),
			WithNewSpec(oci.WithImageConfig(img), withExitStatus(0)),
		)
		require.Error(t, err)
		require.ErrorContains(t, err, "layer_content_caches unmounted or modified after pull")

		// Deleting the stale image and re-pulling while the cache remains
		// detached falls back to downloading and extracting locally even though
		// the daemon's in-memory cache index still lists the layer.
		require.NoError(t, client.ImageService().Delete(ctx, testImage, images.SynchronousDelete()))

		recoveredImg, err := client.Pull(ctx, testImage, WithPullUnpack)
		require.NoError(t, err)

		primarySnapshotsDir := filepath.Join(primaryRoot, "io.containerd.snapshotter.v1.overlayfs", "snapshots")
		primaryEntries, err := os.ReadDir(primarySnapshotsDir)
		require.NoError(t, err)
		require.NotEmpty(t, primaryEntries)
		var populated int
		for _, entry := range primaryEntries {
			fsEntries, err := os.ReadDir(filepath.Join(primarySnapshotsDir, entry.Name(), "fs"))
			require.NoError(t, err)
			if len(fsEntries) > 0 {
				populated++
			}
		}
		require.NotZero(t, populated, "re-pulled layers must be extracted locally when cache mount is detached")

		runContainerFromImage(t, client, recoveredImg, "ctr-overlay-recovered")
	})

	t.Run("IDMappedMixedLayers", func(t *testing.T) {
		checkUserNS(t)
		if ok, err := overlayutils.SupportsIDMappedMounts(); err != nil || !ok {
			t.Skip("overlayfs doesn't support idmapped mounts")
		}

		cacheRoot := t.TempDir()
		primaryRoot := t.TempDir()
		// State directory ancestors must be world-traversable (0o711) so the
		// userns-remapped runtime process can traverse to the bundle rootfs;
		// t.TempDir() creates a 0o700 parent.
		stateBase := t.TempDir()
		require.NoError(t, os.Chmod(filepath.Dir(stateBase), 0o711))
		require.NoError(t, os.Chmod(stateBase, 0o711))
		primaryState := filepath.Join(stateBase, "state")

		// Seed testMultiLayeredImage into cacheRoot, then remove its top
		// committed layer so primary unpacks a mixed stack: base layer(s) from
		// cacheRoot and top layer extracted locally in primaryRoot.
		var (
			topChainID string
			numLayers  int
		)
		func() {
			preloadConfig := fmt.Sprintf(`
version = 3
root = %q
[plugins."io.containerd.cri.v1.runtime"]
  stream_server_port = "0"
`, cacheRoot)
			preloadClient, _, preloadCleanup := newDaemonWithConfig(t, preloadConfig)
			defer preloadCleanup()

			preloadedImg, err := preloadClient.Pull(ctx, testMultiLayeredImage, WithPullUnpack)
			require.NoError(t, err)

			diffIDs, err := preloadedImg.RootFS(ctx)
			require.NoError(t, err)
			numLayers = len(diffIDs)
			require.GreaterOrEqual(t, numLayers, 2, "testMultiLayeredImage must have at least 2 layers")
			topChainID = identity.ChainID(diffIDs).String()
		}()

		cacheOverlayRoot := filepath.Join(cacheRoot, "io.containerd.snapshotter.v1.overlayfs")
		cacheSn, err := overlay.NewSnapshotter(cacheOverlayRoot)
		require.NoError(t, err)
		var leafBackendKey string
		require.NoError(t, cacheSn.Walk(ctx, func(_ context.Context, info snapshots.Info) error {
			if strings.HasSuffix(info.Name, "/"+topChainID) {
				leafBackendKey = info.Name
			}
			return nil
		}))
		require.NotEmpty(t, leafBackendKey, "expected committed top layer %s in cache", topChainID)
		require.NoError(t, cacheSn.Remove(ctx, leafBackendKey))
		require.NoError(t, cacheSn.Close())

		primaryConfig := fmt.Sprintf(`
version = 3
root = %q
state = %q
[plugins."io.containerd.cri.v1.runtime"]
  stream_server_port = "0"
[plugins."io.containerd.snapshotter.v1.overlayfs"]
  layer_content_caches = [%q]
`, primaryRoot, primaryState, cacheRoot)
		client, _, cleanup := newDaemonWithConfig(t, primaryConfig)
		defer cleanup()

		img, err := client.Pull(ctx, testMultiLayeredImage, WithPullUnpack)
		require.NoError(t, err)

		// Verify mixed cache hit: all numLayers snapshots must be committed in
		// metadata, while only the 1 uncached top layer creates a local
		// snapshot directory in primaryRoot.
		var committed int
		require.NoError(t, client.SnapshotService("overlayfs").Walk(ctx, func(_ context.Context, info snapshots.Info) error {
			if info.Kind == snapshots.KindCommitted {
				committed++
			}
			return nil
		}))
		require.Equal(t, numLayers, committed, "expected all image layers to be committed")

		primarySnapshotsDir := filepath.Join(primaryRoot, "io.containerd.snapshotter.v1.overlayfs", "snapshots")
		primaryEntries, err := os.ReadDir(primarySnapshotsDir)
		require.NoError(t, err)
		require.Len(t, primaryEntries, 1, "only the uncached top layer must create a local snapshot directory")
		fsEntries, err := os.ReadDir(filepath.Join(primarySnapshotsDir, primaryEntries[0].Name(), "fs"))
		require.NoError(t, err)
		require.NotEmpty(t, fsEntries, "uncached top layer must be extracted locally")

		const (
			hostID = uint32(65536)
			mapLen = uint32(65536)
			id     = "ctr-overlay-idmap-mixed"
		)
		idMaps := []specs.LinuxIDMapping{{
			ContainerID: 0,
			HostID:      hostID,
			Size:        mapLen,
		}}

		container, err := client.NewContainer(
			ctx,
			id,
			WithNewSnapshot(id, img, WithRemapperLabels(0, hostID, 0, hostID, mapLen)),
			WithNewSpec(
				oci.WithImageConfig(img),
				oci.WithUserNamespace(idMaps, idMaps),
				withExitStatus(0),
			),
		)
		require.NoError(t, err)
		defer container.Delete(ctx, WithSnapshotCleanup)

		mounts, err := client.SnapshotService("overlayfs").Mounts(ctx, id)
		require.NoError(t, err)
		require.Len(t, mounts, 1)
		require.Equal(t, "overlay", mounts[0].Type)
		require.Contains(t, mounts[0].Options, fmt.Sprintf("uidmap=0:%d:%d", hostID, mapLen))
		require.Contains(t, mounts[0].Options, fmt.Sprintf("gidmap=0:%d:%d", hostID, mapLen))

		var hasPrimaryLower, hasCacheLower bool
		for _, opt := range mounts[0].Options {
			if after, ok := strings.CutPrefix(opt, "lowerdir="); ok {
				for lower := range strings.SplitSeq(after, ":") {
					if strings.HasPrefix(lower, primaryRoot) {
						hasPrimaryLower = true
					}
					if strings.HasPrefix(lower, cacheRoot) {
						hasCacheLower = true
					}
				}
			}
		}
		require.True(t, hasPrimaryLower, "overlay lowerdir must include local primary snapshot root")
		require.True(t, hasCacheLower, "overlay lowerdir must include layer_content_caches root")

		task, err := container.NewTask(ctx, empty(), func(_ context.Context, _ *Client, r *TaskInfo) error {
			r.Options = &options.Options{
				IoUid: hostID,
				IoGid: hostID,
			}
			return nil
		})
		require.NoError(t, err)
		defer task.Delete(ctx)

		statusC, err := task.Wait(ctx)
		require.NoError(t, err)

		require.NoError(t, task.Start(ctx))
		status := <-statusC
		code, _, err := status.Result()
		require.NoError(t, err)
		require.EqualValues(t, 0, code)
	})

	t.Run("LegacyV23ClientPull", func(t *testing.T) {
		// Seed a writable cache with testMultiLayeredImage so any accidental
		// write during a v2.3-style pull or Apply would mutate files on disk.
		cacheRoot := t.TempDir()
		func() {
			preloadConfig := fmt.Sprintf(`
version = 3
root = %q
[plugins."io.containerd.cri.v1.runtime"]
  stream_server_port = "0"
`, cacheRoot)
			preloadClient, _, preloadCleanup := newDaemonWithConfig(t, preloadConfig)
			defer preloadCleanup()

			_, err := preloadClient.Pull(ctx, testMultiLayeredImage, WithPullUnpack)
			require.NoError(t, err)
		}()

		cacheOverlayRoot := filepath.Join(cacheRoot, "io.containerd.snapshotter.v1.overlayfs")

		snapshotDirTree := func(t *testing.T, root string) map[string]string {
			t.Helper()
			tree := make(map[string]string)
			err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				rel, err := filepath.Rel(root, p)
				if err != nil {
					return err
				}
				if rel == "." {
					return nil
				}
				switch {
				case d.IsDir():
					tree[rel] = "dir"
				case d.Type()&fs.ModeSymlink != 0:
					target, err := os.Readlink(p)
					if err != nil {
						return err
					}
					tree[rel] = "symlink:" + target
				case d.Type().IsRegular():
					f, err := os.Open(p)
					if err != nil {
						return err
					}
					h := sha256.New()
					_, copyErr := io.Copy(h, f)
					closeErr := f.Close()
					if copyErr != nil {
						return copyErr
					}
					if closeErr != nil {
						return closeErr
					}
					tree[rel] = "file:" + hex.EncodeToString(h.Sum(nil))
				default:
					tree[rel] = "mode:" + d.Type().String()
				}
				return nil
			})
			require.NoError(t, err)
			return tree
		}

		// Mirrors v2.3.5 core/unpack/unpacker.go bindToOverlay, which converts
		// a single bind mount into an overlay with upperdir=Source in parallel
		// unpack mode.
		bindToOverlayV23 := func(mounts []mount.Mount) []mount.Mount {
			if len(mounts) != 1 || mounts[0].Type != "bind" {
				return mounts
			}
			m := mount.Mount{
				Type:   "overlay",
				Source: "overlay",
			}
			for _, o := range mounts[0].Options {
				if o != "rbind" {
					m.Options = append(m.Options, o)
				}
			}
			m.Options = append(m.Options, "upperdir="+mounts[0].Source)
			return []mount.Mount{m}
		}

		cacheBefore := snapshotDirTree(t, cacheOverlayRoot)
		require.NotEmpty(t, cacheBefore)

		for _, tc := range []struct {
			name     string
			parallel bool
		}{
			{name: "sequential", parallel: false},
			{name: "parallel", parallel: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				primaryRoot := t.TempDir()
				primaryConfig := fmt.Sprintf(`
version = 3
root = %q
[plugins."io.containerd.cri.v1.runtime"]
  stream_server_port = "0"
[plugins."io.containerd.snapshotter.v1.overlayfs"]
  layer_content_caches = [%q]
`, primaryRoot, cacheOverlayRoot)
				client, _, cleanup := newDaemonWithConfig(t, primaryConfig)
				defer cleanup()

				pullCtx, done, err := client.WithLease(ctx)
				require.NoError(t, err)
				defer func() {
					require.NoError(t, done(pullCtx))
				}()

				img, err := client.Pull(pullCtx, testMultiLayeredImage)
				require.NoError(t, err)

				diffIDs, err := img.RootFS(pullCtx)
				require.NoError(t, err)
				require.GreaterOrEqual(t, len(diffIDs), 2, "testMultiLayeredImage must have at least 2 layers")
				chainIDs := identity.ChainIDs(slices.Clone(diffIDs))

				manifest, err := images.Manifest(pullCtx, client.ContentStore(), img.Target(), platforms.Default())
				require.NoError(t, err)
				require.Len(t, manifest.Layers, len(diffIDs))

				sn := client.SnapshotService("overlayfs")
				applier := client.DiffService()

				// Simulate a v2.3.5 client: send extract-, snapshot.ref, and
				// diff-id WITHOUT allow-staged, then unconditionally Apply.
				for i := range diffIDs {
					var parent string
					if !tc.parallel && i > 0 {
						parent = chainIDs[i-1].String()
					}
					key := fmt.Sprintf(snapshots.UnpackKeyFormat, fmt.Sprintf("v23-%s-%d", tc.name, i), chainIDs[i])
					v23Opt := snapshots.WithLabels(map[string]string{
						snapshots.LabelSnapshotRef:    chainIDs[i].String(),
						snapshots.LabelSnapshotDiffID: diffIDs[i].String(),
					})

					mounts, err := sn.Prepare(pullCtx, key, parent, v23Opt)
					require.NoError(t, err)
					require.NotEmpty(t, mounts)
					require.False(t, mounts[len(mounts)-1].ReadOnly(), "v2.3 client without allow-staged must receive a writable extraction mount")

					applyMounts := mounts
					if tc.parallel {
						applyMounts = bindToOverlayV23(mounts)
					}
					applied, err := applier.Apply(pullCtx, manifest.Layers[i], applyMounts)
					require.NoError(t, err)
					require.Equal(t, diffIDs[i], applied.Digest)

					commitOpts := []snapshots.Opt{v23Opt}
					if tc.parallel && i > 0 {
						commitOpts = append(commitOpts, snapshots.WithParent(chainIDs[i-1].String()))
					}
					require.NoError(t, sn.Commit(pullCtx, chainIDs[i].String(), key, commitOpts...))
				}

				primarySnapshotsDir := filepath.Join(primaryRoot, "io.containerd.snapshotter.v1.overlayfs", "snapshots")
				primaryEntries, err := os.ReadDir(primarySnapshotsDir)
				require.NoError(t, err)
				require.Len(t, primaryEntries, len(diffIDs), "all layers must be extracted locally for a v2.3 client")

				runContainerFromImage(t, client, img, "ctr-v23-"+tc.name)

				require.Equal(t, cacheBefore, snapshotDirTree(t, cacheOverlayRoot), "cache contents must remain intact after v2.3 client pull")
			})
		}

		t.Run("apply_guard_blocks_read_only_cache_mount", func(t *testing.T) {
			primaryRoot := t.TempDir()
			primaryConfig := fmt.Sprintf(`
version = 3
root = %q
[plugins."io.containerd.cri.v1.runtime"]
  stream_server_port = "0"
[plugins."io.containerd.snapshotter.v1.overlayfs"]
  layer_content_caches = [%q]
`, primaryRoot, cacheOverlayRoot)
			client, _, cleanup := newDaemonWithConfig(t, primaryConfig)
			defer cleanup()

			pullCtx, done, err := client.WithLease(ctx)
			require.NoError(t, err)
			defer func() {
				require.NoError(t, done(pullCtx))
			}()

			img, err := client.Pull(pullCtx, testMultiLayeredImage)
			require.NoError(t, err)

			diffIDs, err := img.RootFS(pullCtx)
			require.NoError(t, err)
			require.NotEmpty(t, diffIDs)
			chainIDs := identity.ChainIDs(slices.Clone(diffIDs))

			manifest, err := images.Manifest(pullCtx, client.ContentStore(), img.Target(), platforms.Default())
			require.NoError(t, err)
			require.Len(t, manifest.Layers, len(diffIDs))

			sn := client.SnapshotService("overlayfs")
			applier := client.DiffService()

			key := fmt.Sprintf(snapshots.UnpackKeyFormat, "ro-guard-0", chainIDs[0])
			mounts, err := sn.Prepare(pullCtx, key, "", snapshots.WithLabels(map[string]string{
				snapshots.LabelSnapshotRef:         chainIDs[0].String(),
				snapshots.LabelSnapshotDiffID:      diffIDs[0].String(),
				snapshots.LabelSnapshotAllowStaged: "true",
			}))
			require.NoError(t, err)
			defer func() {
				require.NoError(t, sn.Remove(pullCtx, key))
			}()
			require.Len(t, mounts, 1)
			require.True(t, mounts[0].ReadOnly(), "staged cache hit must return a read-only mount")
			require.True(t, strings.HasPrefix(mounts[0].Source, cacheOverlayRoot), "staged cache mount must reference the cache")

			_, err = applier.Apply(pullCtx, manifest.Layers[0], mounts)
			require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)

			_, err = applier.Apply(pullCtx, manifest.Layers[0], bindToOverlayV23(mounts))
			require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)

			require.Equal(t, cacheBefore, snapshotDirTree(t, cacheOverlayRoot), "read-only Apply attempts must leave cache contents intact")
		})
	})
}
