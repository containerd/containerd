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

package overlay

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/continuity/fs"
	"github.com/containerd/errdefs"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/pkg/archive"
	"github.com/containerd/containerd/v2/pkg/labels"
	"github.com/containerd/containerd/v2/pkg/testutil"
	"github.com/containerd/containerd/v2/plugins/content/local"
)

func requireSafeUpperDir(ctx context.Context, lower, upper string) error {
	return walkOverlayChanges(ctx, lower, upper, func(fs.ChangeKind, string, os.FileInfo, error) error {
		return nil
	})
}

func assertWalkingFallback(t *testing.T, lower, upper string) {
	t.Helper()
	err := requireSafeUpperDir(context.Background(), lower, upper)
	if !errdefs.IsNotImplemented(err) {
		t.Fatalf("expected walking differ fallback, got %v", err)
	}
}

func assertWalkingRoundTrip(t *testing.T, lower, merged, target string) {
	t.Helper()
	var buf bytes.Buffer
	if err := archive.WriteDiff(context.Background(), &buf, lower, merged); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Apply(context.Background(), target, bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatal(err)
	}
}

// A dangling symlink in the lower tree must be removed with an OCI whiteout,
// not archived as an added overlayfs character device.
func TestDanglingSymlinkWhiteoutUsesWalkingFallback(t *testing.T) {
	testutil.RequiresRoot(t)
	lower, upper, merged, target := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	for _, root := range []string{lower, target} {
		if err := os.Symlink("missing-target", filepath.Join(root, "gone")); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mknod(filepath.Join(upper, "gone"), unix.S_IFCHR|0600, 0); err != nil {
		t.Skipf("creating overlay whiteout not permitted: %v", err)
	}

	assertWalkingFallback(t, lower, upper)
	assertWalkingRoundTrip(t, lower, merged, target)
	if _, err := os.Lstat(filepath.Join(target, "gone")); !os.IsNotExist(err) {
		t.Fatalf("dangling link still exists after whiteout: %v", err)
	}
}

// A stale overlay whiteout with no corresponding lower path must not be
// archived as an added device node. The mounted-view differ is authoritative.
func TestOrphanOverlayWhiteoutUsesWalkingFallback(t *testing.T) {
	testutil.RequiresRoot(t)
	lower, upper := t.TempDir(), t.TempDir()
	if err := unix.Mknod(filepath.Join(upper, "orphan"), unix.S_IFCHR|0600, 0); err != nil {
		t.Skipf("creating overlay whiteout not permitted: %v", err)
	}
	assertWalkingFallback(t, lower, upper)
}

// A lower symlink must not be followed into an unrelated path when an upper
// entry replaces it (including when replacing a symlink by a directory).
func TestSymlinkReplacementUsesWalkingFallback(t *testing.T) {
	lower, upper, target := t.TempDir(), t.TempDir(), t.TempDir()
	for _, root := range []string{lower, target} {
		if err := os.Symlink("missing-target", filepath.Join(root, "entry")); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(upper, "entry"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper, "entry", "child"), []byte("contents"), 0644); err != nil {
		t.Fatal(err)
	}

	assertWalkingFallback(t, lower, upper)
	assertWalkingRoundTrip(t, lower, upper, target)
	data, err := os.ReadFile(filepath.Join(target, "entry", "child"))
	if err != nil || string(data) != "contents" {
		t.Fatalf("replaced symlink child = %q, error %v", data, err)
	}
}

// Directory-only chown operations can leave size, mode and mtime unchanged;
// the continuity fast path then skips the metadata change.
func TestDirectoryOwnershipUsesWalkingFallback(t *testing.T) {
	testutil.RequiresRoot(t)
	lower, upper, target := t.TempDir(), t.TempDir(), t.TempDir()
	for _, root := range []string{lower, upper, target} {
		if err := os.Mkdir(filepath.Join(root, "dir"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	mtime := time.Unix(1700000000, 0)
	for _, root := range []string{lower, upper} {
		if err := os.Chtimes(filepath.Join(root, "dir"), mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	owner := os.Getuid() + 1
	if err := os.Chown(filepath.Join(upper, "dir"), owner, os.Getgid()); err != nil {
		t.Skipf("cannot change directory owner: %v", err)
	}

	assertWalkingFallback(t, lower, upper)
	assertWalkingRoundTrip(t, lower, upper, target)
	stat, err := os.Lstat(filepath.Join(target, "dir"))
	if err != nil {
		t.Fatal(err)
	}
	if got := stat.Sys().(*syscall.Stat_t).Uid; int(got) != owner {
		t.Fatalf("applied directory owner = %d, want %d", got, owner)
	}
}

// A directory chowned after the walk begins must not be skipped based on
// metadata gathered in an earlier pass.
func TestDirectoryOwnershipChangeDuringDiffWalk(t *testing.T) {
	testutil.RequiresRoot(t)
	lower, upper := t.TempDir(), t.TempDir()
	for _, root := range []string{lower, upper} {
		require.NoError(t, os.Mkdir(filepath.Join(root, "z-dir"), 0755))
	}
	mtime := time.Unix(1700000000, 0)
	for _, root := range []string{lower, upper} {
		require.NoError(t, os.Chtimes(filepath.Join(root, "z-dir"), mtime, mtime))
	}
	require.NoError(t, os.WriteFile(filepath.Join(upper, "a-file"), []byte("new"), 0644))

	changed := false
	err := walkOverlayChanges(context.Background(), lower, upper, func(kind fs.ChangeKind, path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		require.Equal(t, fs.ChangeKindAdd, kind)
		require.Equal(t, "/a-file", path)
		if err := os.Chown(filepath.Join(upper, "z-dir"), os.Getuid()+1, os.Getgid()); err != nil {
			t.Skipf("cannot change directory owner: %v", err)
		}
		changed = true
		return nil
	})
	require.True(t, changed)
	require.True(t, errdefs.IsNotImplemented(err), "expected walking fallback, got %v", err)
}

func TestFileReplacedByDirectoryUsesWalkingFallback(t *testing.T) {
	lower, upper, target := t.TempDir(), t.TempDir(), t.TempDir()
	for _, root := range []string{lower, target} {
		if err := os.WriteFile(filepath.Join(root, "entry"), []byte("old"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(upper, "entry"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper, "entry", "child"), []byte("new"), 0644); err != nil {
		t.Fatal(err)
	}

	assertWalkingFallback(t, lower, upper)
	assertWalkingRoundTrip(t, lower, upper, target)
	data, err := os.ReadFile(filepath.Join(target, "entry", "child"))
	if err != nil || string(data) != "new" {
		t.Fatalf("replaced file child = %q, error %v", data, err)
	}
}

func TestCancelledUpperdirInspection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := requireSafeUpperDir(ctx, t.TempDir(), t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled upperdir inspection, got %v", err)
	}
	called := false
	handler := withCancellation(ctx, func(intKind fs.ChangeKind, path string, info os.FileInfo, err error) error {
		called = true
		return nil
	})
	if err := handler(fs.ChangeKindAdd, "/entry", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled diff callback, got %v", err)
	}
	if called {
		t.Fatal("canceled callback should not write a change")
	}

	var contents bytes.Buffer
	writer := contextWriter{ctx: ctx, writer: &contents}
	if _, err := writer.Write([]byte("must not be written")); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled archive writer, got %v", err)
	}
	if contents.Len() != 0 {
		t.Fatalf("archive writer wrote %d bytes after cancellation", contents.Len())
	}
}

// compareLabelStore is a label store for the sequential Compare round-trip test.
type compareLabelStore map[digest.Digest]map[string]string

func (s compareLabelStore) Get(d digest.Digest) (map[string]string, error) {
	return s[d], nil
}

func (s compareLabelStore) Set(d digest.Digest, values map[string]string) error {
	s[d] = values
	return nil
}

func (s compareLabelStore) Update(d digest.Digest, values map[string]string) (map[string]string, error) {
	if s[d] == nil {
		s[d] = make(map[string]string)
	}
	for k, v := range values {
		if v == "" {
			delete(s[d], k)
		} else {
			s[d][k] = v
		}
	}
	return s[d], nil
}

func TestCompareRoundTrip(t *testing.T) {
	testutil.RequiresRoot(t)
	for _, symlink := range []bool{false, true} {
		name := "directory"
		if symlink {
			name = "symlink"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			lower, target := t.TempDir(), t.TempDir()
			root := t.TempDir()
			upper, work := filepath.Join(root, "upper"), filepath.Join(root, "work")
			require.NoError(t, os.Mkdir(upper, 0755))
			require.NoError(t, os.Mkdir(work, 0755))
			for _, dir := range []string{lower, target} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "modified"), []byte("old"), 0644))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "removed"), []byte("gone"), 0644))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "unchanged"), []byte("keep"), 0644))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "metadata"), []byte("preserved"), 0644))
			}

			upperPath := upper
			if symlink {
				upperPath = filepath.Join(root, "link")
				require.NoError(t, os.Symlink(upper, upperPath))
			}
			upperMounts := []mount.Mount{{Type: "overlay", Source: "overlay", Options: []string{
				"lowerdir=" + lower, "upperdir=" + upperPath, "workdir=" + work,
				"metacopy=off", "redirect_dir=off", "index=off",
			}}}
			mtime := time.Unix(1700000000, 0)
			// Exercise real overlayfs copy-up and whiteout generation rather
			// than manufacturing the raw upperdir entries. Unmount before
			// Compare so the snapshot is stable while being archived.
			require.NoError(t, mount.WithTempMount(ctx, upperMounts, func(merged string) error {
				require.NoError(t, os.WriteFile(filepath.Join(merged, "added"), []byte("new"), 0644))
				require.NoError(t, os.Link(filepath.Join(merged, "added"), filepath.Join(merged, "hardlink")))
				require.NoError(t, os.WriteFile(filepath.Join(merged, "modified"), []byte("changed"), 0644))
				require.NoError(t, os.Chmod(filepath.Join(merged, "modified"), 0600))
				require.NoError(t, os.Chtimes(filepath.Join(merged, "modified"), mtime, mtime))
				require.NoError(t, os.Chmod(filepath.Join(merged, "metadata"), 0600))
				require.NoError(t, os.Remove(filepath.Join(merged, "removed")))
				return nil
			}))
			store, err := local.NewLabeledStore(t.TempDir(), compareLabelStore{})
			require.NoError(t, err)
			desc, err := NewOverlayDiff(store).Compare(ctx,
				[]mount.Mount{{Type: "bind", Source: lower, Options: []string{"bind", "ro"}}},
				upperMounts,
			)
			require.NoError(t, err)
			require.Equal(t, ocispec.MediaTypeImageLayerGzip, desc.MediaType)
			blob, err := content.ReadBlob(ctx, store, desc)
			require.NoError(t, err)
			require.Equal(t, int64(len(blob)), desc.Size)
			require.Equal(t, digest.FromBytes(blob), desc.Digest)
			reader, err := gzip.NewReader(bytes.NewReader(blob))
			require.NoError(t, err)
			uncompressed, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.NoError(t, reader.Close())
			info, err := store.Info(ctx, desc.Digest)
			require.NoError(t, err)
			require.Equal(t, digest.FromBytes(uncompressed).String(), info.Labels[labels.LabelUncompressed])
			_, err = archive.Apply(ctx, target, bytes.NewReader(uncompressed))
			require.NoError(t, err)
			for file, want := range map[string]string{
				"added": "new", "hardlink": "new", "modified": "changed", "unchanged": "keep",
				"metadata": "preserved",
			} {
				data, err := os.ReadFile(filepath.Join(target, file))
				require.NoError(t, err)
				require.Equal(t, want, string(data), file)
			}
			_, err = os.Lstat(filepath.Join(target, "removed"))
			require.True(t, os.IsNotExist(err), "removed file: %v", err)
			modified, err := os.Stat(filepath.Join(target, "modified"))
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0600), modified.Mode().Perm())
			require.True(t, modified.ModTime().Equal(mtime))
			metadata, err := os.Stat(filepath.Join(target, "metadata"))
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0600), metadata.Mode().Perm())
			added, err := os.Stat(filepath.Join(target, "added"))
			require.NoError(t, err)
			hardlink, err := os.Stat(filepath.Join(target, "hardlink"))
			require.NoError(t, err)
			require.True(t, os.SameFile(added, hardlink))
		})
	}
}
