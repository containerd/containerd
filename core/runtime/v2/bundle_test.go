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
	"testing"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	// When testutil is imported for one platform (bundle_linux_test.go) it
	// should be imported for all platforms.
	_ "github.com/containerd/containerd/v2/pkg/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A sandbox shim's working directory has neither a rootfs nor a work link.
func TestDeleteDirWithoutBundle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test-shim")
	require.NoError(t, os.Mkdir(path, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(path, "bootstrap.json"), nil, 0600))

	require.NoError(t, deleteDir(path))
	assert.NoDirExists(t, path)
}

// bundleDirs returns a context and the root and state dirs to create bundles in.
func bundleDirs(t *testing.T) (context.Context, string, string) {
	dir := t.TempDir()
	ctx := namespaces.WithNamespace(context.Background(), namespaces.Default)
	return ctx, filepath.Join(dir, "root"), filepath.Join(dir, "state")
}

// failDelete makes b.Delete fail, as it does on Windows when a shim that is
// still exiting holds files in the bundle, and returns a function that undoes
// that. A rootfs with content cannot be removed, but is not a live mount.
func failDelete(t *testing.T, b *Bundle) (release func()) {
	busy := filepath.Join(b.Path, "rootfs", "busy")
	require.NoError(t, os.WriteFile(busy, []byte("x"), 0600))
	require.ErrorContains(t, b.Delete(), "failed to remove bundle rootfs")
	return func() { require.NoError(t, os.Remove(busy)) }
}

// TestNewBundleRejectsExistingBundle verifies that a second create for the ID of
// a bundle fails and leaves that bundle alone.
func TestNewBundleRejectsExistingBundle(t *testing.T) {
	ctx, root, state := bundleDirs(t)
	const id = "existing"

	b, err := NewBundle(ctx, root, state, id, nil)
	require.NoError(t, err)
	live := filepath.Join(b.Path, "live")
	require.NoError(t, os.WriteFile(live, []byte("x"), 0600))

	_, err = NewBundle(ctx, root, state, id, nil)
	require.ErrorIs(t, err, errdefs.ErrAlreadyExists)
	require.ErrorContains(t, err, "bundle for "+id)
	assert.FileExists(t, live)
	_, err = os.Stat(filepath.Join(b.Path, "work"))
	assert.NoError(t, err, "work link of the live bundle must be kept")

	require.NoError(t, b.Delete())
	_, err = NewBundle(ctx, root, state, id, nil)
	assert.NoError(t, err, "ID must be reusable once the bundle is deleted")
}

// TestNewBundleReplacesLeftoverBundle verifies that a bundle left behind by a
// failed Delete is replaced when the caller allows it.
func TestNewBundleReplacesLeftoverBundle(t *testing.T) {
	ctx, root, state := bundleDirs(t)
	const id = "leftover"

	b, err := NewBundle(ctx, root, state, id, nil)
	require.NoError(t, err)
	failDelete(t, b)()
	stale := filepath.Join(b.Path, "stale")
	require.NoError(t, os.WriteFile(stale, []byte("x"), 0600))

	_, err = NewBundle(ctx, root, state, id, nil)
	require.ErrorIs(t, err, errdefs.ErrAlreadyExists, "a leftover is kept unless the caller allows replacing it")
	assert.FileExists(t, stale)

	repl, err := newBundle(ctx, root, state, id, nil, true)
	require.NoError(t, err)
	assert.NoFileExists(t, stale)
	_, err = os.Stat(filepath.Join(repl.Path, "work"))
	assert.NoError(t, err, "work link of the new bundle must be kept")
}

// TestNewBundleKeepsBusyLeftover verifies that a leftover bundle is not removed
// through a rootfs that is still in use, and can be replaced once it is not.
func TestNewBundleKeepsBusyLeftover(t *testing.T) {
	ctx, root, state := bundleDirs(t)
	const id = "busy-leftover"

	b, err := NewBundle(ctx, root, state, id, nil)
	require.NoError(t, err)
	release := failDelete(t, b)

	_, err = newBundle(ctx, root, state, id, nil, true)
	require.ErrorContains(t, err, "failed to remove bundle rootfs")
	assert.FileExists(t, filepath.Join(b.Path, "rootfs", "busy"))

	release()
	_, err = newBundle(ctx, root, state, id, nil, true)
	assert.NoError(t, err)
}

// TestBundleDeleteWithStaleAtomicPath verifies that a removal left behind by an
// earlier failed Delete does not make later Deletes fail.
func TestBundleDeleteWithStaleAtomicPath(t *testing.T) {
	ctx, root, state := bundleDirs(t)

	b, err := NewBundle(ctx, root, state, "stale-atomic", nil)
	require.NoError(t, err)
	hidden := filepath.Join(filepath.Dir(b.Path), "."+b.ID)
	require.NoError(t, os.MkdirAll(filepath.Join(hidden, "rootfs"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(hidden, "rootfs", "x"), []byte("x"), 0600))

	require.NoError(t, b.Delete())
	assert.NoDirExists(t, b.Path)
	assert.NoDirExists(t, hidden)
}
