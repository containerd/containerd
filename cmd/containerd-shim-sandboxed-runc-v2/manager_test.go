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

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/containerd/api/types/runc/options"
	gorunc "github.com/containerd/go-runc"
	"github.com/containerd/log"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/runc"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins"
)

func TestManagerName(t *testing.T) {
	assert.Equal(t, plugins.RuntimeRuncV2, newManager().Name())
}

func TestStopCleansUpTheBundle(t *testing.T) {
	t.Run("sandbox bundle", func(t *testing.T) {
		// "shim delete" in a sandbox bundle removes sandbox files without
		// warnings and leaves containerd-owned files intact.
		root := t.TempDir()
		const id = "sandbox-id"
		bundle := filepath.Join(root, id)
		require.NoError(t, os.MkdirAll(filepath.Join(bundle, "ns"), 0o700))
		require.NoError(t, os.Mkdir(filepath.Join(bundle, "rootfs"), 0o700))
		for _, f := range []string{"hostname", "hosts", "resolv.conf", filepath.Join("ns", "ipc"), filepath.Join("ns", "uts")} {
			require.NoError(t, os.WriteFile(filepath.Join(bundle, f), nil, 0o600))
		}
		require.NoError(t, runc.WriteOptions(bundle, &options.Options{BinaryName: "true"}))
		t.Chdir(bundle)

		var logs bytes.Buffer
		logger := logrus.New()
		logger.SetOutput(&logs)
		ctx := log.WithLogger(namespaces.WithNamespace(context.Background(), "test"), logrus.NewEntry(logger))

		status, err := newManager().Stop(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, 128+int(syscall.SIGKILL), status.ExitStatus)
		assert.False(t, status.ExitedAt.IsZero())
		assert.Empty(t, logs.String())

		for _, f := range []string{"hostname", "hosts", "resolv.conf", "ns"} {
			_, err := os.Stat(filepath.Join(bundle, f))
			assert.True(t, os.IsNotExist(err), "%s should be gone", f)
		}
		_, err = os.Stat(filepath.Join(bundle, "rootfs"))
		assert.NoError(t, err, "what containerd created is left alone")
	})

	t.Run("task bundle", func(t *testing.T) {
		// "shim delete" in a task bundle (marked by "sandbox") delegates to
		// the runc task cleanup and returns the recorded exit status.
		root := t.TempDir()
		const id = "container-id"
		bundle := filepath.Join(root, id)
		require.NoError(t, os.MkdirAll(bundle, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(bundle, "sandbox"), []byte("sandbox-id"), 0o600))
		exitedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		require.NoError(t, runc.WriteExitStatus(bundle, gorunc.Exit{Pid: 42, Status: 7, Timestamp: exitedAt}))
		t.Chdir(bundle)

		status, err := newManager().Stop(namespaces.WithNamespace(context.Background(), "test"), id)
		require.NoError(t, err)
		assert.Equal(t, 42, status.Pid)
		assert.Equal(t, 7, status.ExitStatus)
		assert.True(t, exitedAt.Equal(status.ExitedAt))
	})
}
