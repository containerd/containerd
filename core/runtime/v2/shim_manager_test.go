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
	"time"

	bootapi "github.com/containerd/containerd/api/runtime/bootstrap/v1"
	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/containerd/v2/internal/kmutex"
	"github.com/containerd/containerd/v2/pkg/namespaces"
)

// bootstrappedShimInstance is a ShimInstance that also implements
// shimCapabilities, standing in for a real *shim in tests.
type bootstrappedShimInstance struct {
	ShimInstance
	result *bootapi.BootstrapResult
}

func (s *bootstrappedShimInstance) BootstrapResult() *bootapi.BootstrapResult { return s.result }

func TestSandboxShimExtensions(t *testing.T) {
	extensions := []*bootapi.Extension{{}}

	t.Run("returns the sandbox shim's extensions", func(t *testing.T) {
		process := &bootstrappedShimInstance{result: &bootapi.BootstrapResult{Extensions: extensions}}
		assert.Equal(t, extensions, sandboxShimExtensions(process))
	})

	t.Run("nil bootstrap result returns nil", func(t *testing.T) {
		process := &bootstrappedShimInstance{result: nil}
		assert.Nil(t, sandboxShimExtensions(process))
	})

	t.Run("a shim instance that predates capabilities returns nil", func(t *testing.T) {
		process := &legacyShimInstance{}
		assert.Nil(t, sandboxShimExtensions(process))
	})
}

// legacyShimInstance is a ShimInstance that does not implement
// shimCapabilities, as an out-of-tree implementation predating the
// capability protocol would not.
type legacyShimInstance struct {
	ShimInstance
}

func TestStartWorkDir(t *testing.T) {
	const (
		ns = "test"
		id = "test-shim"
	)
	var (
		ctx = namespaces.WithNamespace(t.Context(), ns)
		m   = &ShimManager{shims: runtime.NewNSMap[ShimInstance]()}
		// No runtime is set, so the shim cannot be started.
		opts = runtime.CreateOpts{}
	)

	t.Run("a failed start removes the directory it created", func(t *testing.T) {
		state := t.TempDir()

		_, err := m.Start(ctx, id, state, opts)
		require.Error(t, err)
		assert.NoDirExists(t, filepath.Join(state, ns, id))
	})

	t.Run("an existing directory is rejected and left in place, or replaced on Windows", func(t *testing.T) {
		state := t.TempDir()
		path := filepath.Join(state, ns, id)
		require.NoError(t, os.MkdirAll(path, 0700))
		bootstrap := filepath.Join(path, "bootstrap.json")
		require.NoError(t, os.WriteFile(bootstrap, nil, 0600))

		_, err := m.Start(ctx, id, state, opts)
		if replaceLeftover {
			require.Error(t, err)
			require.NotErrorIs(t, err, errdefs.ErrAlreadyExists)
			assert.NoDirExists(t, path)
			return
		}
		require.ErrorIs(t, err, errdefs.ErrAlreadyExists)
		assert.FileExists(t, bootstrap)
	})
}

func TestShimManagerLockID(t *testing.T) {
	m := &ShimManager{idLocks: kmutex.New()}
	ctx := namespaces.WithNamespace(context.Background(), "a")

	unlock, err := m.LockID(ctx, "id")
	require.NoError(t, err)

	other, err := m.LockID(ctx, "other")
	require.NoError(t, err, "other IDs must not wait")
	other()
	other, err = m.LockID(namespaces.WithNamespace(context.Background(), "b"), "id")
	require.NoError(t, err, "other namespaces must not wait")
	other()

	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_, err = m.LockID(short, "id")
	require.ErrorIs(t, err, context.DeadlineExceeded, "the second request must wait for the first")

	unlock()
	unlock, err = m.LockID(ctx, "id")
	require.NoError(t, err)
	unlock()
}

func TestShimManagerLockCreate(t *testing.T) {
	m := &ShimManager{idLocks: kmutex.New()}
	ctx := namespaces.WithNamespace(context.Background(), "a")

	unlock, err := m.LockCreate(ctx, "id")
	require.NoError(t, err)

	_, err = m.LockCreate(ctx, "id")
	require.ErrorIs(t, err, errdefs.ErrAlreadyExists, "a second create must not wait")

	other, err := m.LockCreate(ctx, "other")
	require.NoError(t, err)
	other()

	unlock()
	unlock, err = m.LockCreate(ctx, "id")
	require.NoError(t, err)
	unlock()

	del, err := m.LockID(ctx, "id")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		unlock, err := m.LockCreate(ctx, "id")
		if err == nil {
			unlock()
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("create must wait for a delete, returned %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	del()
	require.NoError(t, <-done)
}

func TestShimManagerRegisteredFoldsCase(t *testing.T) {
	ctx, root, state := bundleDirs(t)
	m := &ShimManager{shims: runtime.NewNSMap[ShimInstance]()}

	b, err := NewBundle(ctx, root, state, "Task", nil)
	require.NoError(t, err)
	require.NoError(t, m.shims.Add(ctx, &shim{id: b.ID, namespace: b.Namespace, path: b.Path}))

	assert.True(t, m.registered(ctx, "Task", false))
	assert.False(t, m.registered(ctx, "task", false))
	assert.True(t, m.registered(ctx, "task", true))
	assert.False(t, m.registered(ctx, "other", true))
}

func TestShimManagerNewBundleReplacesOnlyUnregisteredBundle(t *testing.T) {
	ctx, root, state := bundleDirs(t)
	m := &ShimManager{shims: runtime.NewNSMap[ShimInstance]()}
	const id = "leftover"

	b, err := m.newBundle(ctx, root, state, id, nil, true)
	require.NoError(t, err)
	live := filepath.Join(b.Path, "live")
	require.NoError(t, os.WriteFile(live, []byte("x"), 0600))
	require.NoError(t, m.shims.Add(ctx, &shim{id: b.ID, namespace: b.Namespace, path: b.Path}))

	_, err = m.newBundle(ctx, root, state, id, nil, true)
	require.ErrorIs(t, err, errdefs.ErrAlreadyExists)
	assert.FileExists(t, live, "the bundle of a registered shim must be left alone")

	m.shims.Delete(ctx, id)
	_, err = m.newBundle(ctx, root, state, id, nil, true)
	require.NoError(t, err)
	assert.NoFileExists(t, live, "the bundle of an unregistered shim is a leftover")
}
