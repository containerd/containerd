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
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	taskapi "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/v2/core/events/exchange"
	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/typeurl/v2"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type restoreOwnershipSandboxStore struct{ sandbox.Store }

func (*restoreOwnershipSandboxStore) Get(_ context.Context, id string) (sandbox.Sandbox, error) {
	return sandbox.Sandbox{ID: id}, nil
}

type heldTaskCreate struct {
	taskapi.UnimplementedTaskServer
	entered chan struct{}
	release chan struct{}
	written chan error
	deletes atomic.Int32
}

func (s *heldTaskCreate) Create(_ context.Context, request *taskapi.CreateTaskRequest) (*taskapi.CreateTaskResponse, error) {
	close(s.entered)
	<-s.release
	// The native worker can still use its bundle after its RPC caller leaves.
	s.written <- os.WriteFile(filepath.Join(request.Bundle, "native-progress"), []byte("done"), 0600)
	return &taskapi.CreateTaskResponse{}, nil
}

func (s *heldTaskCreate) Delete(context.Context, *taskapi.DeleteRequest) (*taskapi.DeleteResponse, error) {
	s.deletes.Add(1)
	return &taskapi.DeleteResponse{}, nil
}

func TestOwnedRestoreCreateRetainsResourcesAfterTransportCancellation(t *testing.T) {
	ctx := namespaces.WithNamespace(t.Context(), "restore-ownership")
	directory, err := os.MkdirTemp("", "restore-shim-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	address := filepath.Join(directory, "shim.sock")
	listener, err := net.Listen("unix", address)
	require.NoError(t, err)
	server := grpc.NewServer()
	backend := &heldTaskCreate{entered: make(chan struct{}), release: make(chan struct{}), written: make(chan error, 1)}
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(backend.release) }); server.Stop() })
	taskapi.RegisterTaskServer(server, backend)
	go func() { _ = server.Serve(listener) }()

	shims := &ShimManager{shims: runtime.NewNSMap[ShimInstance](), sandboxStore: &restoreOwnershipSandboxStore{}, events: exchange.NewExchange()}
	mounts := &fakeMountManager{}
	manager := &TaskManager{root: t.TempDir(), state: t.TempDir(), manager: shims, taskMounts: &taskMountController{manager: mounts}}
	spec, err := typeurl.MarshalAny(&specs.Spec{})
	require.NoError(t, err)
	callCtx, cancel := context.WithCancel(podoperation.With(ctx, podoperation.Restore, "restore-operation"))
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := manager.Create(callCtx, "restored-task", runtime.CreateOpts{Runtime: "/usr/bin/true", SandboxID: "sandbox", Address: "grpc+" + address, Version: 3, Spec: spec})
		result <- err
	}()
	select {
	case <-backend.entered:
	case err := <-result:
		t.Fatalf("task create failed before shim dispatch: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("task create did not reach the shim")
	}
	cancel()
	select {
	case err := <-result:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("transport cancellation did not return")
	}
	require.DirExists(t, filepath.Join(manager.state, "restore-ownership", "restored-task"))
	require.Empty(t, mounts.deactivated, "an active restore can still use its rootfs")
	require.Zero(t, backend.deletes.Load(), "cleanup must wait for the operation owner")
	instance, err := shims.Get(ctx, "restored-task")
	require.NoError(t, err, "the alias must remain reachable for cancellation")
	t.Cleanup(func() { _ = instance.Close() })
	release.Do(func() { close(backend.release) })
	select {
	case err := <-backend.written:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("held native worker did not finish")
	}
}
