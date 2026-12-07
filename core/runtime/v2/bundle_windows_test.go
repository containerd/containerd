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

package v2

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNewBundleReplacesLeftoverBundle verifies that NewBundle recovers when the
// Delete of a previous bundle left its directory behind. On Windows,
// atomicDelete's os.Rename can fail while a still-exiting shim holds files in
// the bundle, and the next NewTask must not fail with "file already exists".
func TestNewBundleReplacesLeftoverBundle(t *testing.T) {
	ctx, root, state := bundleDirs(t)
	const id = "leftover"

	b, err := NewBundle(ctx, root, state, id, nil)
	require.NoError(t, err)
	release := failDelete(t, b)
	release()
	stale := filepath.Join(b.Path, "stale")
	require.NoError(t, os.WriteFile(stale, []byte("x"), 0600))

	_, err = NewBundle(ctx, root, state, id, nil)
	require.NoError(t, err, "NewBundle should replace the leftover bundle")
	assert.NoFileExists(t, stale)

	_, err = NewBundle(ctx, root, state, id, nil)
	assert.ErrorIs(t, err, errdefs.ErrAlreadyExists, "the new bundle is live and must not be replaced")
}

// TestNewBundleReplacesLeftoverWithOpenFile verifies the failure of Delete on
// Windows for real: a file open in the bundle, as a shim that is still exiting
// has it, blocks the rename of the bundle until it is closed.
func TestNewBundleReplacesLeftoverWithOpenFile(t *testing.T) {
	ctx, root, state := bundleDirs(t)
	const id = "open-file"

	b, err := NewBundle(ctx, root, state, id, nil)
	require.NoError(t, err)
	open := filepath.Join(b.Path, "open")
	f, err := os.Create(open)
	require.NoError(t, err)
	defer f.Close()
	require.Error(t, b.Delete(), "the bundle must not be removable while a file in it is open")

	require.NoError(t, f.Close())
	_, err = NewBundle(ctx, root, state, id, nil)
	require.NoError(t, err, "NewBundle should replace the leftover bundle")
	assert.NoFileExists(t, open)
}

// TestNewBundleKeepsBusyLeftover verifies that a leftover bundle is not removed
// through a rootfs that is still in use, and can be replaced once it is not.
func TestNewBundleKeepsBusyLeftover(t *testing.T) {
	ctx, root, state := bundleDirs(t)
	const id = "busy-leftover"

	b, err := NewBundle(ctx, root, state, id, nil)
	require.NoError(t, err)
	release := failDelete(t, b)

	_, err = NewBundle(ctx, root, state, id, nil)
	require.ErrorContains(t, err, "failed to remove bundle rootfs")
	assert.FileExists(t, filepath.Join(b.Path, "rootfs", "busy"))

	release()
	_, err = NewBundle(ctx, root, state, id, nil)
	assert.NoError(t, err)
}

// TestNewBundleConcurrentLeftover verifies that of several creates racing for a
// leftover bundle, exactly one replaces it.
func TestNewBundleConcurrentLeftover(t *testing.T) {
	ctx, root, state := bundleDirs(t)
	const id = "concurrent-leftover"

	b, err := NewBundle(ctx, root, state, id, nil)
	require.NoError(t, err)
	failDelete(t, b)()

	var (
		wg      sync.WaitGroup
		created atomic.Int32
	)
	for range 8 {
		wg.Go(func() {
			if _, err := NewBundle(ctx, root, state, id, nil); err == nil {
				created.Add(1)
			} else {
				assert.ErrorIs(t, err, errdefs.ErrAlreadyExists)
			}
		})
	}
	wg.Wait()
	assert.EqualValues(t, 1, created.Load())
	_, err = os.Stat(filepath.Join(b.Path, "work"))
	assert.NoError(t, err, "work link of the new bundle must be kept")
}

// TestStaleBundleDeleteKeepsReplacement verifies that a Delete from the owner of
// a bundle that was replaced after its failed Delete leaves the replacement
// alone, as a cleanup that runs twice can do during a failed create.
func TestStaleBundleDeleteKeepsReplacement(t *testing.T) {
	for _, tc := range []struct {
		name string
		old  func(ctx context.Context, t *testing.T, root, state, id string) *Bundle
	}{
		{"created", func(ctx context.Context, t *testing.T, root, state, id string) *Bundle {
			b, err := NewBundle(ctx, root, state, id, nil)
			require.NoError(t, err)
			return b
		}},
		{"loaded", func(ctx context.Context, t *testing.T, root, state, id string) *Bundle {
			require.NoError(t, os.MkdirAll(filepath.Join(state, namespaces.Default, id, "rootfs"), 0700))
			b, err := LoadBundle(ctx, state, id)
			require.NoError(t, err)
			return b
		}},
		{"created then loaded", func(ctx context.Context, t *testing.T, root, state, id string) *Bundle {
			_, err := NewBundle(ctx, root, state, id, nil)
			require.NoError(t, err)
			b, err := LoadBundle(ctx, state, id)
			require.NoError(t, err)
			return b
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, root, state := bundleDirs(t)
			const id = "stale-owner"

			old := tc.old(ctx, t, root, state, id)
			failDelete(t, old)()

			repl, err := NewBundle(ctx, root, state, id, nil)
			require.NoError(t, err)
			live := filepath.Join(repl.Path, "live")
			require.NoError(t, os.WriteFile(live, []byte("x"), 0600))

			require.NoError(t, old.Delete())
			assert.FileExists(t, live)
			_, err = os.Stat(filepath.Join(repl.Path, "work"))
			assert.NoError(t, err, "work link of the replacement must be kept")
			_, err = NewBundle(ctx, root, state, id, nil)
			assert.ErrorIs(t, err, errdefs.ErrAlreadyExists, "the replacement must stay live")

			require.NoError(t, repl.Delete())
			assert.NoDirExists(t, repl.Path)
		})
	}
}

// TestStaleBundleDeleteKeepsCaseOnlyReplacement verifies that IDs differing only
// in case share one owner, as Windows paths ignore case.
func TestStaleBundleDeleteKeepsCaseOnlyReplacement(t *testing.T) {
	ctx, root, state := bundleDirs(t)

	old, err := NewBundle(ctx, root, state, "Task", nil)
	require.NoError(t, err)
	failDelete(t, old)()

	repl, err := NewBundle(ctx, root, state, "task", nil)
	require.NoError(t, err)
	live := filepath.Join(repl.Path, "live")
	require.NoError(t, os.WriteFile(live, []byte("x"), 0600))

	require.NoError(t, old.Delete())
	assert.FileExists(t, live)
}

// TestStaleBundleDeleteKeepsRelativeReplacement verifies that a relative and an
// absolute path of one bundle share one owner.
func TestStaleBundleDeleteKeepsRelativeReplacement(t *testing.T) {
	ctx, root, state := bundleDirs(t)
	t.Chdir(filepath.Dir(state))

	old, err := NewBundle(ctx, root, state, "rel", nil)
	require.NoError(t, err)
	failDelete(t, old)()

	repl, err := NewBundle(ctx, filepath.Base(root), filepath.Base(state), "rel", nil)
	require.NoError(t, err)
	live := filepath.Join(repl.Path, "live")
	require.NoError(t, os.WriteFile(live, []byte("x"), 0600))

	require.NoError(t, old.Delete())
	assert.FileExists(t, live)
}

// TestCleanupAfterDeadShimIgnoresCaseOnlyReuse verifies that a late disconnect
// of an old shim does not act on a bundle reused by an ID that differs only in
// case, but still lets the caller drop the old shim's own registration.
func TestCleanupAfterDeadShimIgnoresCaseOnlyReuse(t *testing.T) {
	ctx, root, state := bundleDirs(t)

	old, err := NewBundle(ctx, root, state, "Task", nil)
	require.NoError(t, err)
	failDelete(t, old)()
	repl, err := NewBundle(ctx, root, state, "task", nil)
	require.NoError(t, err)

	rt := runtime.NewNSMap[ShimInstance]()
	require.NoError(t, rt.Add(ctx, &shimTask{ShimInstance: &shim{bundle: old}}))

	owned := cleanupAfterDeadShim(ctx, old.ID, rt, nil, &binary{bundle: old})
	assert.True(t, owned, "the old shim's registration must be dropped")
	assert.DirExists(t, repl.Path)
}

// TestBundleLocksSamePath verifies that create and delete of one bundle path
// wait for each other, so a Delete cannot publish a stale leftover marker after
// a create. Other paths must not wait.
func TestBundleLocksSamePath(t *testing.T) {
	ctx, root, state := bundleDirs(t)

	b, err := NewBundle(ctx, root, state, "locked", nil)
	require.NoError(t, err)
	require.NoError(t, bundleLocks.Lock(ctx, b.key()))

	_, err = NewBundle(ctx, root, state, "other", nil)
	assert.NoError(t, err, "other paths must not wait")

	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_, err = NewBundle(short, root, state, "locked", nil)
	assert.ErrorIs(t, err, context.DeadlineExceeded, "create must wait for the lock")

	done := make(chan error, 1)
	go func() { done <- b.Delete() }()
	select {
	case err := <-done:
		t.Fatalf("Delete must wait for the lock, got %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	bundleLocks.Unlock(b.key())
	require.NoError(t, <-done)
}
