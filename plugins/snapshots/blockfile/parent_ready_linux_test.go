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

package blockfile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func requireLeaseSupport(t *testing.T, dir string) {
	t.Helper()
	probe := filepath.Join(dir, "lease-probe")
	require.NoError(t, os.WriteFile(probe, []byte("ok"), 0600))
	f, err := os.Open(probe)
	require.NoError(t, err)
	defer f.Close()
	supported, err := acquireReadLease(f)
	require.NoError(t, err)
	if supported {
		releaseReadLease(f)
	}
	if !supported {
		t.Skip("filesystem does not support Linux file leases (F_SETLEASE)")
	}
}

func TestPrepareRejectsParentWithActiveWriter(t *testing.T) {
	ctx := context.Background()
	scratch := makeSyntheticExt4Image(t, t.TempDir(), "scratch.img", 0x02c2)
	bf := newTestBlockfileSnapshotter(t, "ext4", scratch)
	requireLeaseSupport(t, bf.root)

	_, err := bf.Prepare(ctx, "p1-active", "")
	require.NoError(t, err)
	require.NoError(t, bf.Commit(ctx, "p1", "p1-active"))

	parentFile := blockFilePathForKey(t, bf, "p1")
	writer, err := os.OpenFile(parentFile, os.O_RDWR, 0)
	require.NoError(t, err)
	defer writer.Close()

	beforeEntries, err := os.ReadDir(filepath.Join(bf.root, "snapshots"))
	require.NoError(t, err)

	_, err = bf.Prepare(ctx, "child-1", "p1")
	require.Error(t, err)
	assert.ErrorIs(t, err, errdefs.ErrUnavailable)

	afterEntries, err := os.ReadDir(filepath.Join(bf.root, "snapshots"))
	require.NoError(t, err)
	assert.Len(t, afterEntries, len(beforeEntries), "failed Prepare must not leave an orphaned child block file")
}

func TestPrepareWaitsForActiveWriterToClose(t *testing.T) {
	ctx := context.Background()
	scratch := makeSyntheticExt4Image(t, t.TempDir(), "scratch.img", 0x02c2)
	bf := newTestBlockfileSnapshotter(t, "ext4", scratch)
	bf.parentReadyTimeout = 2 * time.Second
	bf.parentReadyPollInterval = 10 * time.Millisecond
	requireLeaseSupport(t, bf.root)

	_, err := bf.Prepare(ctx, "p1-active", "")
	require.NoError(t, err)
	require.NoError(t, bf.Commit(ctx, "p1", "p1-active"))

	parentFile := blockFilePathForKey(t, bf, "p1")
	writer, err := os.OpenFile(parentFile, os.O_RDWR, 0)
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(50 * time.Millisecond)
		_ = writer.Close()
	}()
	t.Cleanup(func() {
		<-done
	})

	mounts, err := bf.Prepare(ctx, "child-1", "p1")
	require.NoError(t, err)
	require.Len(t, mounts, 1)
}

func TestPrepareAllowsConcurrentReadOnlyOpen(t *testing.T) {
	ctx := context.Background()
	scratch := makeSyntheticExt4Image(t, t.TempDir(), "scratch.img", 0x02c2)
	bf := newTestBlockfileSnapshotter(t, "ext4", scratch)
	requireLeaseSupport(t, bf.root)

	_, err := bf.Prepare(ctx, "p1-active", "")
	require.NoError(t, err)
	require.NoError(t, bf.Commit(ctx, "p1", "p1-active"))

	// Simulate an active read-only View mount holding the committed block file open O_RDONLY.
	parentFile := blockFilePathForKey(t, bf, "p1")
	ro, err := os.Open(parentFile)
	require.NoError(t, err)
	defer ro.Close()

	mounts, err := bf.Prepare(ctx, "child-1", "p1")
	require.NoError(t, err)
	require.Len(t, mounts, 1)
}

func TestPrepareRespectsContextCancelWhileWaiting(t *testing.T) {
	scratch := makeSyntheticExt4Image(t, t.TempDir(), "scratch.img", 0x02c2)
	bf := newTestBlockfileSnapshotter(t, "ext4", scratch)
	bf.parentReadyTimeout = 5 * time.Second
	bf.parentReadyPollInterval = 10 * time.Millisecond
	requireLeaseSupport(t, bf.root)

	_, err := bf.Prepare(context.Background(), "p1-active", "")
	require.NoError(t, err)
	require.NoError(t, bf.Commit(context.Background(), "p1", "p1-active"))

	parentFile := blockFilePathForKey(t, bf, "p1")
	writer, err := os.OpenFile(parentFile, os.O_RDWR, 0)
	require.NoError(t, err)
	defer writer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = bf.Prepare(ctx, "child-1", "p1")
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.ErrorIs(t, err, errdefs.ErrUnavailable)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, elapsed, time.Second, "Prepare should abort promptly on context cancellation")
}

func TestPrepareHoldsReadLeaseThroughCopy(t *testing.T) {
	ctx := context.Background()
	scratch := makeSyntheticExt4Image(t, t.TempDir(), "scratch.img", 0x02c2)
	bf := newTestBlockfileSnapshotter(t, "ext4", scratch)
	requireLeaseSupport(t, bf.root)

	_, err := bf.Prepare(ctx, "p1-active", "")
	require.NoError(t, err)
	require.NoError(t, bf.Commit(ctx, "p1", "p1-active"))

	parentFile := blockFilePathForKey(t, bf, "p1")
	beforeEntries, err := os.ReadDir(filepath.Join(bf.root, "snapshots"))
	require.NoError(t, err)

	var writerOpenErr error
	bf.testBeforeParentCopyHook = func(source string) error {
		assert.Equal(t, parentFile, source)
		f, err := os.OpenFile(source, os.O_RDWR|unix.O_NONBLOCK, 0)
		writerOpenErr = err
		if err == nil {
			_ = f.Close()
		}
		return nil
	}
	t.Cleanup(func() {
		bf.testBeforeParentCopyHook = nil
	})

	_, err = bf.Prepare(ctx, "child-contested", "p1")
	require.Error(t, err)
	assert.ErrorIs(t, err, errdefs.ErrUnavailable)
	require.Error(t, writerOpenErr)
	assert.True(t, errors.Is(writerOpenErr, unix.EAGAIN) || errors.Is(writerOpenErr, unix.EWOULDBLOCK),
		"writable open during parent copy must be blocked by read lease, got: %v", writerOpenErr)

	afterEntries, err := os.ReadDir(filepath.Join(bf.root, "snapshots"))
	require.NoError(t, err)
	assert.Len(t, afterEntries, len(beforeEntries), "contested Prepare must clean up partial child block file")

	// After a clean Prepare without concurrent writer attempts, no read lease remains held.
	bf.testBeforeParentCopyHook = nil
	mounts, err := bf.Prepare(ctx, "child-clean", "p1")
	require.NoError(t, err)
	require.Len(t, mounts, 1)

	f, err := os.OpenFile(parentFile, os.O_RDWR|unix.O_NONBLOCK, 0)
	require.NoError(t, err, "parent read lease must be released after Prepare returns")
	require.NoError(t, f.Close())
}
