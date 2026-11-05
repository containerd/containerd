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

package podoperation

import (
	"context"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRetirementJoinsOrdinaryResourceWritesAndRejectsLateWork(t *testing.T) {
	manager, err := New(t.TempDir(), "boot")
	require.NoError(t, err)
	admitted := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	output := filepath.Join(t.TempDir(), "ordinary-create")
	go func() {
		done <- manager.AttachResource(t.Context(), "sandbox", func(ctx context.Context) error {
			close(admitted)
			<-release
			if ctx.Err() == nil {
				t.Error("retirement did not cancel admitted ordinary work")
			}
			return os.WriteFile(output, []byte("joined"), 0600)
		})
	}()
	<-admitted
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, manager.RetireResource(ctx, "sandbox", func(context.Context, Record) error { t.Fatal("ordinary work has no operation binding"); return nil }), context.DeadlineExceeded)
	require.ErrorIs(t, manager.AttachResource(t.Context(), "sandbox", func(context.Context) error { t.Fatal("admitted ordinary work after retirement"); return nil }), ErrCanceled)
	close(release)
	require.NoError(t, <-done)
	require.NoError(t, manager.RetireResource(t.Context(), "sandbox", func(context.Context, Record) error { return nil }))
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	require.Equal(t, "joined", string(data))
	reopened, err := New(manager.dir, "boot")
	require.NoError(t, err)
	require.ErrorIs(t, reopened.AttachResource(t.Context(), "sandbox", func(context.Context) error { t.Fatal("ordinary work escaped durable sandbox fence"); return nil }), ErrCanceled)
}

func TestCleanupRetirementDoesNotWaitForItsOwnOperation(t *testing.T) {
	manager, id := newRetirementOperation(t, 2)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.NoError(t, manager.Cancel(ctx, 2, id, func(owner context.Context, _ Record) error {
		return manager.RetireResource(owner, "sandbox", func(context.Context, Record) error { t.Fatal("cleanup joined its own operation"); return nil })
	}))
}
