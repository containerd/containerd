//go:build linux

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

package devmapper

import (
	"context"
	_ "crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/containerd/continuity/fs/fstest"
	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
	"github.com/containerd/containerd/v2/core/snapshots/testsuite"
	"github.com/containerd/containerd/v2/internal/kmutex"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/testutil"
	"github.com/containerd/containerd/v2/plugins/snapshots/devmapper/dmsetup"
	"github.com/containerd/log"
)

func TestSnapshotterSuite(t *testing.T) {
	testutil.RequiresRoot(t)

	assert.NoError(t, log.SetLevel(log.DebugLevel))

	snapshotterFn := func(ctx context.Context, root string) (snapshots.Snapshotter, func() error, error) {
		poolName := fmt.Sprintf("containerd-snapshotter-suite-pool-%d", time.Now().Nanosecond())
		config := &Config{
			RootPath:      root,
			PoolName:      poolName,
			BaseImageSize: "16Mb",
		}
		return createSnapshotter(ctx, t, config)
	}

	testsuite.SnapshotterSuite(t, "devmapper", snapshotterFn)

	ctx := context.Background()
	ctx = namespaces.WithNamespace(ctx, "testsuite")

	t.Run("DevMapperUsage", func(t *testing.T) {
		snapshotter, closer, err := snapshotterFn(ctx, t.TempDir())
		assert.NoError(t, err)
		defer closer()

		testUsage(t, snapshotter)
	})
}

// testUsage tests devmapper's Usage implementation. This is an approximate test as it's hard to
// predict how many blocks will be consumed under different conditions and parameters.
func testUsage(t *testing.T, snapshotter snapshots.Snapshotter) {
	ctx := context.Background()

	// Create empty base layer
	_, err := snapshotter.Prepare(ctx, "prepare-1", "")
	assert.NoError(t, err)

	emptyLayerUsage, err := snapshotter.Usage(ctx, "prepare-1")
	assert.NoError(t, err)

	// Should be > 0 as just written file system also consumes blocks
	assert.Greater(t, emptyLayerUsage.Size, int64(0))

	err = snapshotter.Commit(ctx, "layer-1", "prepare-1")
	assert.NoError(t, err)

	// Create child layer with 1MB file

	var (
		sizeBytes   int64 = 1048576 // 1MB
		baseApplier       = fstest.Apply(fstest.CreateRandomFile("/a", 12345679, sizeBytes, 0777))
	)

	mounts, err := snapshotter.Prepare(ctx, "prepare-2", "layer-1")
	assert.NoError(t, err)

	err = mount.WithTempMount(ctx, mounts, baseApplier.Apply)
	assert.NoError(t, err)

	err = snapshotter.Commit(ctx, "layer-2", "prepare-2")
	assert.NoError(t, err)

	layer2Usage, err := snapshotter.Usage(ctx, "layer-2")
	assert.NoError(t, err)

	// Should be at least 1 MB + fs metadata
	assert.GreaterOrEqual(t, layer2Usage.Size, sizeBytes,
		"%d > %d", layer2Usage.Size, sizeBytes)
}

func TestMkfsExt4(t *testing.T) {
	ctx := context.Background()
	// We test the default setting which is lazy init is disabled
	err := mkfs(ctx, "ext4", "nodiscard,lazy_itable_init=0,lazy_journal_init=0", "")
	assert.Contains(t, err.Error(), `mkfs.ext4 couldn't initialize ""`)
}

func TestMkfsExt4NonDefault(t *testing.T) {
	ctx := context.Background()
	// We test a non default setting where we enable lazy init for ext4
	err := mkfs(ctx, "ext4", "nodiscard", "")
	assert.Contains(t, err.Error(), `mkfs.ext4 couldn't initialize ""`)
}

func TestMkfsXfs(t *testing.T) {
	ctx := context.Background()
	err := mkfs(ctx, "xfs", "", "")
	assert.Contains(t, err.Error(), `mkfs.xfs couldn't initialize ""`)
}

func TestMkfsXfsNonDefault(t *testing.T) {
	ctx := context.Background()
	err := mkfs(ctx, "xfs", "noquota", "")
	assert.Contains(t, err.Error(), `mkfs.xfs couldn't initialize ""`)
}

func TestMultipleXfsMounts(t *testing.T) {
	testutil.RequiresRoot(t)

	assert.NoError(t, log.SetLevel(log.DebugLevel))

	ctx := context.Background()
	ctx = namespaces.WithNamespace(ctx, "testsuite")

	poolName := fmt.Sprintf("containerd-snapshotter-suite-pool-%d", time.Now().Nanosecond())
	config := &Config{
		RootPath: t.TempDir(),
		PoolName: poolName,
		// Size for xfs volume is kept at 300Mb because xfsprogs 5.19.0 (>=ubuntu 24.04) enforces a minimum volume size
		BaseImageSize:  "300Mb",
		FileSystemType: "xfs",
	}
	snapshotter, closer, err := createSnapshotter(ctx, t, config)
	assert.NoError(t, err)
	defer closer()

	var (
		sizeBytes   int64 = 1048576 // 1MB
		baseApplier       = fstest.Apply(fstest.CreateRandomFile("/a", 12345679, sizeBytes, 0777))
	)

	// Create base layer
	mounts, err := snapshotter.Prepare(ctx, "prepare-1", "")
	assert.NoError(t, err)

	root1 := t.TempDir()
	defer func() {
		mount.UnmountAll(root1, 0)
	}()
	err = mount.All(mounts, root1)
	assert.NoError(t, err)
	baseApplier.Apply(root1)
	snapshotter.Commit(ctx, "layer-1", "prepare-1")

	// Create one child layer
	mounts, err = snapshotter.Prepare(ctx, "prepare-2", "layer-1")
	assert.NoError(t, err)

	root2 := t.TempDir()
	defer func() {
		mount.UnmountAll(root2, 0)
	}()
	err = mount.All(mounts, root2)
	assert.NoError(t, err)
}

func createSnapshotter(ctx context.Context, t *testing.T, config *Config) (snapshots.Snapshotter, func() error, error) {
	// Create loopback devices for each test case
	_, loopDataDevice := createLoopbackDevice(t, config.RootPath)
	_, loopMetaDevice := createLoopbackDevice(t, config.RootPath)

	err := dmsetup.CreatePool(config.PoolName, loopDataDevice, loopMetaDevice, 64*1024/dmsetup.SectorSize)
	assert.Nil(t, err, "failed to create pool %q", config.PoolName)

	snap, err := NewSnapshotter(ctx, config)
	if err != nil {
		return nil, nil, err
	}

	// Remove device mapper pool and detach loop devices after test completes
	removePool := func() error {
		result := errors.Join(
			snap.pool.RemovePool(ctx),
			mount.DetachLoopDevice(loopDataDevice, loopMetaDevice))

		return result
	}

	// Pool cleanup should be called before closing metadata store (as we need to retrieve device names)
	snap.cleanupFn = append([]closeFunc{removePool}, snap.cleanupFn...)

	return snap, snap.Close, nil
}

func TestMountsCommittedSnapshotReturnsError(t *testing.T) {
	ctx := context.Background()
	store, err := storage.NewMetaStore(filepath.Join(t.TempDir(), "metadata.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	s := &Snapshotter{store: store, config: &Config{PoolName: "pool"}, snapshotLocks: kmutex.New()}

	err = store.WithTransaction(ctx, true, func(ctx context.Context) error {
		if _, err := storage.CreateSnapshot(ctx, snapshots.KindActive, "active", "",
			snapshots.WithLabels(map[string]string{devmapperSnapshotFsType: string(fsTypeExt4)})); err != nil {
			return err
		}
		_, err := storage.CommitActive(ctx, "active", "committed", snapshots.Usage{})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	mounts, err := s.Mounts(ctx, "committed")
	if !errdefs.IsFailedPrecondition(err) {
		t.Fatalf("expected a failed precondition error for a committed snapshot, got err=%v mounts=%+v", err, mounts)
	}
}

// Exercise the real metadata transaction and public key guards without requiring dm-thin.
func TestSnapshotCreationCleanupDoesNotHoldMetadataWriter(t *testing.T) {
	const count = 50
	store, err := storage.NewMetaStore(filepath.Join(t.TempDir(), metadataFileName))
	require.NoError(t, err)
	defer store.Close()
	s := &Snapshotter{store: store, snapshotLocks: kmutex.New()}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()

	entered := make(chan string, count)
	release := make(chan struct{})
	results := make(chan error, count)
	for i := range count {
		key := fmt.Sprintf("active-%d", i)
		workers.Go(func() {
			_, err := s.createSnapshotWithCleanup(ctx, key, func(ctx context.Context) ([]mount.Mount, error) {
				_, err := storage.CreateSnapshot(ctx, snapshots.KindActive, key, "")
				return nil, err
			}, func(_ context.Context, _ []mount.Mount) {
				entered <- key
				select {
				case <-release:
				case <-ctx.Done():
				}
			})
			results <- err
		})
	}

	for range count {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("not all snapshots reached cleanup: cleanup blocked other metadata writers")
		}
	}

	// All cleanup callbacks are still paused. These operations must wait for
	// the cleanup for their key, rather than reaching the (absent) device pool.
	key := "active-0"
	for _, op := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"Mounts", func(ctx context.Context) error { _, err := s.Mounts(ctx, key); return err }},
		{"Commit", func(ctx context.Context) error { return s.Commit(ctx, "committed", key) }},
		{"Remove", func(ctx context.Context) error { return s.Remove(ctx, key) }},
	} {
		t.Run(op.name, func(t *testing.T) {
			wait, stop := context.WithTimeout(ctx, 20*time.Millisecond)
			defer stop()
			require.ErrorIs(t, op.run(wait), context.DeadlineExceeded)
		})
	}

	close(release)
	for range count {
		require.NoError(t, <-results)
	}
	info, err := s.Stat(ctx, key)
	require.NoError(t, err)
	require.Equal(t, snapshots.KindActive, info.Kind)
}

func TestSnapshotCreationSkipsCleanupOnRollback(t *testing.T) {
	store, err := storage.NewMetaStore(filepath.Join(t.TempDir(), metadataFileName))
	require.NoError(t, err)
	defer store.Close()
	s := &Snapshotter{store: store, snapshotLocks: kmutex.New()}
	ctx := context.Background()
	const key = "incomplete"
	wantErr := errors.New("device creation failed")
	m, err := s.createSnapshotWithCleanup(ctx, key, func(ctx context.Context) ([]mount.Mount, error) {
		_, err := storage.CreateSnapshot(ctx, snapshots.KindActive, key, "")
		if err != nil {
			return nil, err
		}
		return nil, wantErr
	}, func(context.Context, []mount.Mount) {
		t.Error("cleanup called after a failed creation")
	})
	require.ErrorIs(t, err, wantErr)
	require.Nil(t, m)
	_, err = s.Stat(ctx, key)
	require.ErrorIs(t, err, errdefs.ErrNotFound)

	// On error the key lock must also be released.
	retryCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, err = s.createSnapshotWithCleanup(retryCtx, key, func(ctx context.Context) ([]mount.Mount, error) {
		_, err := storage.CreateSnapshot(ctx, snapshots.KindActive, key, "")
		return nil, err
	}, func(context.Context, []mount.Mount) {})
	require.NoError(t, err)
}

// Run the real kernel-backed path with both synchronous deletion and the
// asynchronous mode, where Cleanup can reclaim removed devices during creates.
func TestConcurrentSnapshotLifecycle(t *testing.T) {
	testutil.RequiresRoot(t)
	for _, async := range []bool{false, true} {
		t.Run(fmt.Sprintf("async-remove=%t", async), func(t *testing.T) {
			testConcurrentSnapshotLifecycle(t, async)
		})
	}
}

func testConcurrentSnapshotLifecycle(t *testing.T, async bool) {
	const count = 50
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	config := &Config{
		RootPath:       t.TempDir(),
		PoolName:       fmt.Sprintf("containerd-concurrent-snapshots-%d", time.Now().UnixNano()),
		BaseImageSize:  "16Mb",
		FileSystemType: fsTypeExt4,
		AsyncRemove:    async,
	}
	snap, closer, err := createSnapshotter(ctx, t, config)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, closer()) })
	s := snap.(*Snapshotter)

	const parent = "parent"
	mounts, err := s.Prepare(ctx, "base", "")
	require.NoError(t, err)
	// Reintroduce lost+found so the child path is tested, not only mkfs.
	require.NoError(t, mount.WithTempMount(ctx, mounts, func(root string) error {
		dir := filepath.Join(root, "lost+found")
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("base lost+found: expected absent, got %v", err)
		}
		return os.Mkdir(dir, 0700)
	}))
	require.NoError(t, s.Commit(ctx, parent, "base"))
	t.Run("same-key-remove", func(t *testing.T) {
		testLifecycleWaitsForUnmount(ctx, t, s, parent, s.Remove)
	})
	t.Run("same-key-commit", func(t *testing.T) {
		testLifecycleWaitsForUnmount(ctx, t, s, parent, func(ctx context.Context, key string) error {
			return s.Commit(ctx, "same-key-committed", key)
		})
	})
	require.NoError(t, s.Remove(ctx, "same-key-committed"))

	g, work := errgroup.WithContext(ctx)
	start := make(chan struct{})
	for i := range count {
		g.Go(func() error {
			<-start
			return testSnapshotLifecycle(work, s, parent, i)
		})
	}
	finished := make(chan struct{})
	cleanupResult := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-finished:
				cleanupResult <- nil
				return
			case <-ticker.C:
				if err := s.Cleanup(ctx); err != nil {
					cleanupResult <- err
					return
				}
			}
		}
	}()
	close(start)
	err = g.Wait()
	close(finished)
	require.NoError(t, errors.Join(err, <-cleanupResult))
	require.NoError(t, s.Remove(ctx, parent))
	require.NoError(t, s.Cleanup(ctx))
	require.NoError(t, s.Walk(ctx, func(_ context.Context, info snapshots.Info) error {
		return fmt.Errorf("unexpected remaining snapshot %q", info.Name)
	}))
	devices, err := s.pool.metadata.GetDeviceNames(ctx)
	require.NoError(t, err)
	require.Empty(t, devices, "thin devices should all be reclaimed")
}

func testSnapshotLifecycle(ctx context.Context, s *Snapshotter, parent string, i int) error {
	key := fmt.Sprintf("snapshot-%d", i)
	if i%5 == 0 {
		m, err := s.View(ctx, key, parent)
		if err != nil {
			return fmt.Errorf("create view %q: %w", key, err)
		}
		// A read-only view should still contain the parent's directory.
		if err := mount.WithTempMount(ctx, m, func(root string) error {
			_, err := os.Stat(filepath.Join(root, "lost+found"))
			return err
		}); err != nil {
			return fmt.Errorf("verify view %q: %w", key, err)
		}
		return s.Remove(ctx, key)
	}
	m, err := s.Prepare(ctx, key, parent)
	if err != nil {
		return fmt.Errorf("prepare %q: %w", key, err)
	}
	if err := mount.WithTempMount(ctx, m, func(root string) error {
		if _, err := os.Stat(filepath.Join(root, "lost+found")); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("lost+found: expected absent, got %v", err)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("verify active snapshot %q: %w", key, err)
	}
	if i%2 == 0 {
		name := key + "-committed"
		if err := s.Commit(ctx, name, key); err != nil {
			return fmt.Errorf("commit %q: %w", key, err)
		}
		key = name
	}
	return s.Remove(ctx, key)
}

// Hold a real temporary mount open between metadata commit and unmount.
func testLifecycleWaitsForUnmount(ctx context.Context, t *testing.T, s *Snapshotter, parent string, operation func(context.Context, string) error) {
	key := t.Name()
	started := make(chan struct{})
	result := make(chan error, 1)
	mountCtx, unmount := context.WithCancel(ctx)
	defer unmount()
	go func() {
		var cleanupErr error
		_, err := s.createSnapshotWithCleanup(ctx, key, func(tx context.Context) ([]mount.Mount, error) {
			return s.createSnapshotInTransaction(tx, snapshots.KindActive, key, parent)
		}, func(ctx context.Context, mounts []mount.Mount) {
			cleanupErr = mount.WithTempMount(ctx, mounts, func(root string) error {
				close(started)
				<-mountCtx.Done()
				return os.Remove(filepath.Join(root, "lost+found"))
			})
		})
		result <- errors.Join(err, cleanupErr)
	}()

	select {
	case <-started:
	case err := <-result:
		t.Fatalf("snapshot creation ended before the temporary mount: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	wait, stop := context.WithTimeout(ctx, 30*time.Millisecond)
	defer stop()
	err := operation(wait, key)
	unmount()
	require.NoError(t, <-result)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, operation(ctx, key))
}
