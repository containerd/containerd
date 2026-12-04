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

package blockfile

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/pkg/testutil"
)

func TestViewExt4JournalRecovery(t *testing.T) {
	testutil.RequiresRoot(t)
	ctx := t.Context()
	opts, err := setupSnapshotter(t)
	require.NoError(t, err)
	opts = append(opts, withViewHookHelper(nil))
	root := t.TempDir()
	s, err := NewSnapshotter(root, opts...)
	require.NoError(t, err)
	t.Cleanup(func() {
		if s != nil {
			require.NoError(t, s.Close())
		}
	})

	active, err := s.Prepare(ctx, "active", "")
	require.NoError(t, err)
	const payload = "blockfile contents\n"
	require.NoError(t, mount.WithTempMount(ctx, active, func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "data"), []byte(payload), 0600)
	}))
	backing := active[0].Source
	markExt4NeedsRecovery(t, backing)
	require.NoError(t, s.Commit(ctx, "committed", "active"))

	before, err := os.ReadFile(backing)
	require.NoError(t, err)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.View(canceled, "view", "committed")
	require.ErrorIs(t, err, context.Canceled)
	_, err = s.Stat(ctx, "view")
	require.ErrorIs(t, err, errdefs.ErrNotFound)

	view, err := s.View(ctx, "view", "committed")
	require.NoError(t, err)
	require.NoError(t, mount.WithTempMount(ctx, view, func(dir string) error {
		data, err := os.ReadFile(filepath.Join(dir, "data"))
		require.NoError(t, err)
		require.Equal(t, payload, string(data))
		require.ErrorIs(t, os.WriteFile(filepath.Join(dir, "write"), nil, 0600), unix.EROFS)
		return nil
	}))
	require.NotEqual(t, backing, view[0].Source)
	usage, err := s.Usage(ctx, "view")
	require.NoError(t, err)
	require.Equal(t, int64(len(before)), usage.Size)
	require.Equal(t, int64(1), usage.Inodes)
	for _, option := range []string{"noload", "norecovery", "noload,discard", "norecovery,discard"} {
		require.NoError(t, s.Close())
		s, err = NewSnapshotter(root, append(opts, WithMountOptions([]string{"loop", option}))...)
		require.NoError(t, err)
		mounts, err := s.Mounts(ctx, "view")
		require.NoError(t, err)
		require.Equal(t, view[0].Source, mounts[0].Source)
		reopenedUsage, err := s.Usage(ctx, "view")
		require.NoError(t, err)
		require.Equal(t, usage, reopenedUsage)

		withoutRecovery, err := s.View(ctx, "skip-recovery", "committed")
		require.NoError(t, err)
		require.Equal(t, backing, withoutRecovery[0].Source, "mount option %s", option)
		require.NoError(t, s.Remove(ctx, "skip-recovery"))
	}
	require.NoError(t, s.Remove(ctx, "view"))
	require.NoFileExists(t, view[0].Source)
	after, err := os.ReadFile(backing)
	require.NoError(t, err)
	require.True(t, bytes.Equal(before, after), "journal recovery modified the committed image")
}

func TestViewExt4RecoveryCommitFailure(t *testing.T) {
	testutil.RequiresRoot(t)
	ctx := t.Context()
	var originalLimit unix.Rlimit
	require.NoError(t, unix.Getrlimit(unix.RLIMIT_FSIZE, &originalLimit))
	signal.Ignore(unix.SIGXFSZ)
	t.Cleanup(func() {
		require.NoError(t, unix.Setrlimit(unix.RLIMIT_FSIZE, &originalLimit))
		signal.Reset(unix.SIGXFSZ)
	})

	opts, err := setupSnapshotter(t)
	require.NoError(t, err)
	var image string
	var cancelBeforeCommit context.CancelFunc
	failCommit := false
	opts = append(opts, withViewHookHelper(func(path, _ string, _ []string) error {
		if cancelBeforeCommit != nil {
			image = path
			cancelBeforeCommit()
			return nil
		}
		if !failCommit {
			return nil
		}
		image = path
		// The recovery image is ready. Fail the next write to metadata.db.
		return unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Max: originalLimit.Max})
	}))
	s, err := NewSnapshotter(t.TempDir(), opts...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	active, err := s.Prepare(ctx, "active", "")
	require.NoError(t, err)
	backing := active[0].Source
	markExt4NeedsRecovery(t, backing)
	require.NoError(t, s.Commit(ctx, "committed", "active"))

	failCommit = true
	_, err = s.View(ctx, "view", "committed")
	require.NoError(t, unix.Setrlimit(unix.RLIMIT_FSIZE, &originalLimit))
	failCommit = false
	require.ErrorIs(t, err, unix.EFBIG)
	require.ErrorContains(t, err, "commit failed")
	require.NotEmpty(t, image)
	require.NotEqual(t, backing, image)
	require.NoFileExists(t, image)
	require.FileExists(t, backing)
	_, err = s.Stat(ctx, "view")
	require.ErrorIs(t, err, errdefs.ErrNotFound)

	viewCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cancelBeforeCommit = cancel
	image = ""
	_, err = s.View(viewCtx, "view", "committed")
	cancelBeforeCommit = nil
	require.ErrorIs(t, err, context.Canceled)
	require.NotEmpty(t, image)
	require.NoFileExists(t, image)
	_, err = s.Stat(ctx, "view")
	require.ErrorIs(t, err, errdefs.ErrNotFound)

	view, err := s.View(ctx, "view", "committed")
	require.NoError(t, err)
	require.Equal(t, image, view[0].Source)
	// Cleanup delayed until after a retry must preserve the new owner's image.
	require.NoError(t, s.(*snapshotter).cleanupRecoveryImage(ctx, filepath.Base(image)))
	require.FileExists(t, image)
}

func markExt4NeedsRecovery(t *testing.T, backing string) {
	t.Helper()
	debugfs, err := exec.LookPath("debugfs")
	if err != nil {
		t.Skip("debugfs is required to mark an ext4 image as needing journal recovery")
	}
	// Mark the unmounted image as needing replay without racing a live ext4 writer.
	out, err := exec.CommandContext(t.Context(), debugfs, "-w", "-R", "feature needs_recovery", backing).CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func TestViewAfterLazyExt4Unmount(t *testing.T) {
	testutil.RequiresRoot(t)
	ctx := t.Context()
	opts, err := setupSnapshotter(t)
	require.NoError(t, err)
	s, err := NewSnapshotter(t.TempDir(), append(opts, withViewHookHelper(nil))...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	active, err := s.Prepare(ctx, "active", "")
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, mount.All(active, dir))
	t.Cleanup(func() { require.NoError(t, mount.UnmountAll(dir, 0)) })
	require.NoError(t, os.WriteFile(filepath.Join(dir, "data"), []byte("test"), 0600))
	ref, err := os.Open(dir)
	require.NoError(t, err)
	defer ref.Close()
	require.NoError(t, mount.Unmount(dir, unix.MNT_DETACH))
	require.NoError(t, s.Commit(ctx, "committed", "active"))

	// The detached mount is still live until its last open reference closes.
	waitCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, err = s.View(waitCtx, "view", "committed")
	require.ErrorIs(t, err, errdefs.ErrUnavailable)
	_, err = s.Stat(ctx, "view")
	require.ErrorIs(t, err, errdefs.ErrNotFound)

	require.NoError(t, ref.Close())
	view, err := s.View(ctx, "view", "committed")
	require.NoError(t, err)
	require.Equal(t, active[0].Source, view[0].Source)
	require.NoError(t, mount.WithTempMount(ctx, view, func(dir string) error {
		data, err := os.ReadFile(filepath.Join(dir, "data"))
		require.NoError(t, err)
		require.Equal(t, "test", string(data))
		return nil
	}))
}

func TestRecoverExt4ViewPreservesSparseImage(t *testing.T) {
	testutil.RequiresRoot(t)
	mkfs, err := exec.LookPath("mkfs.ext4")
	if err != nil {
		t.Skipf("Could not find mkfs.ext4: %v", err)
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "sparse")
	dst := filepath.Join(dir, "recovered")
	const size = int64(128 << 20)
	file, err := os.Create(src)
	require.NoError(t, err)
	require.NoError(t, file.Truncate(size))
	require.NoError(t, file.Close())
	out, err := exec.CommandContext(t.Context(), mkfs, "-F", "-q", src).CombinedOutput()
	require.NoError(t, err, "%s", out)
	markExt4NeedsRecovery(t, src)

	file, err = os.Open(src)
	require.NoError(t, err)
	hole, err := file.Seek(0, unix.SEEK_HOLE)
	require.NoError(t, file.Close())
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) || hole == size {
		t.Skip("Backing filesystem does not report sparse extents")
	}
	require.NoError(t, err)

	recovered, err := recoverExt4View(t.Context(), src, dst)
	require.NoError(t, err)
	require.True(t, recovered)
	var before, after unix.Stat_t
	require.NoError(t, unix.Stat(src, &before))
	require.NoError(t, unix.Stat(dst, &after))
	require.Equal(t, size, after.Size)
	allocated := int64(after.Blocks) * 512
	t.Logf("Image size %d bytes, allocated %d bytes before and %d bytes after recovery", size, int64(before.Blocks)*512, allocated)
	require.Less(t, allocated, size/2)
}

func TestCopyRecoveryDataCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var dst bytes.Buffer
	src := bytes.NewReader(make([]byte, 2*recoveryCopyChunkSize))
	err := copyRecoveryData(ctx, cancelOnWrite{Writer: &dst, cancel: cancel}, src, int64(src.Len()))
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, dst.Bytes(), recoveryCopyChunkSize)
}

type cancelOnWrite struct {
	io.Writer
	cancel context.CancelFunc
}

func (w cancelOnWrite) Write(p []byte) (int, error) {
	w.cancel()
	return w.Writer.Write(p)
}
