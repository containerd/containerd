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

package sandbox

import (
	"context"
	runtimeapi "github.com/containerd/containerd/api/runtime/sandbox/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/core/runtime"
	runtimev2 "github.com/containerd/containerd/v2/core/runtime/v2"
	coresandbox "github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/anypb"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCancelBeforeSandboxCreatePersistsOutsideBundle(t *testing.T) {
	root := t.TempDir()
	ctx := namespaces.WithNamespace(context.Background(), "tenant-a")
	controller := &controllerLocal{root: root}
	require.NoError(t, controller.CancelRestore(ctx, "not-created", "operation"))
	// A new controller represents daemon restart; no shim ever existed.
	recovered := &controllerLocal{root: root}
	manager, err := recovered.operationManager(ctx)
	require.NoError(t, err)
	_, _, err = manager.Begin(ctx, podoperation.Operation{Kind: podoperation.Restore, ID: "operation"}, "not-created", "create")
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.NoError(t, recovered.CancelRestore(ctx, "not-created", "operation"))
	other := namespaces.WithNamespace(context.Background(), "tenant-b")
	manager, err = recovered.operationManager(other)
	require.NoError(t, err)
	_, finish, err := manager.Begin(other, podoperation.Operation{Kind: podoperation.Restore, ID: "operation"}, "not-created", "create")
	require.NoError(t, err)
	require.NoError(t, finish(nil))
}

func TestMissingAdmittedShimDoesNotConfirmCancellation(t *testing.T) {
	controller := &controllerLocal{root: t.TempDir()}
	ctx := namespaces.WithNamespace(context.Background(), "tenant")
	manager, err := controller.operationManager(ctx)
	require.NoError(t, err)
	operation := podoperation.Operation{Kind: podoperation.Restore, ID: "operation"}
	require.NoError(t, manager.Bind(operation, "sandbox"))
	_, finish, err := manager.Begin(ctx, operation, "sandbox", "create")
	require.NoError(t, err)
	require.NoError(t, finish(nil))
	// A wrong target must not dispatch cancellation or acknowledge another
	// sandbox's completion, even when there is no shim client to contact.
	require.ErrorIs(t, controller.CancelRestore(ctx, "another-sandbox", operation.ID), errdefs.ErrFailedPrecondition)
	fenced, _, _ := manager.Status(operation)
	require.False(t, fenced, "wrong-target cancellation must not fence the owned operation")
}

type operationTestShim struct {
	runtimev2.ShimInstance
	connection *grpc.ClientConn
	bundle     string
}

func (s *operationTestShim) Client() any    { return s.connection }
func (s *operationTestShim) Bundle() string { return s.bundle }

type operationTestShims struct {
	shim    *operationTestShim
	loaded  bool
	starts  int
	deletes int
}

func (s *operationTestShims) Get(context.Context, string) (runtimev2.ShimInstance, error) {
	if !s.loaded {
		return nil, errdefs.ErrNotFound
	}
	return s.shim, nil
}
func (s *operationTestShims) Start(_ context.Context, _ string, bundle *runtimev2.Bundle, _ runtime.CreateOpts) (runtimev2.ShimInstance, error) {
	s.loaded = true
	s.starts++
	s.shim.bundle = bundle.Path
	return s.shim, nil
}
func (s *operationTestShims) Delete(context.Context, string) error {
	s.deletes++
	s.loaded = false
	return nil
}
func (s *operationTestShims) RuntimeInfo(context.Context, *types.RuntimeRequest) (*types.RuntimeInfo, error) {
	return &types.RuntimeInfo{SandboxCheckpointCapabilities: testRuntimeCapabilities()}, nil
}
func testRuntimeCapabilities() *types.SandboxCheckpointCapabilities {
	return &types.SandboxCheckpointCapabilities{Checkpoint: true, Restore: true, OperationCancellation: true, PrepareRestore: true, DeferredStart: true, CheckpointStorageIsolation: true}
}

type operationTestBackend struct {
	restoreRequests chan *runtimeapi.RestoreSandboxRequest
	restoreErr      error
	runtimeapi.UnimplementedSandboxServer
	runtimeapi.UnimplementedCheckpointServer
	entered       chan struct{}
	release       chan struct{}
	releaseOnce   sync.Once
	shutdowns     atomic.Int32
	quiesces      atomic.Int32
	cancels       atomic.Int32
	capabilityErr error
	capabilities  *types.SandboxCheckpointCapabilities
}

func (b *operationTestBackend) Capabilities(context.Context, *runtimeapi.CheckpointCapabilitiesRequest) (*runtimeapi.CheckpointCapabilitiesResponse, error) {
	if b.capabilityErr != nil {
		return nil, b.capabilityErr
	}
	if b.capabilities != nil {
		return &runtimeapi.CheckpointCapabilitiesResponse{Capabilities: b.capabilities}, nil
	}
	return &runtimeapi.CheckpointCapabilitiesResponse{Capabilities: testRuntimeCapabilities()}, nil
}
func (b *operationTestBackend) CheckpointSandbox(ctx context.Context, _ *runtimeapi.CheckpointSandboxRequest) (*runtimeapi.CheckpointSandboxResponse, error) {
	close(b.entered)
	select {
	case <-b.release:
		return &runtimeapi.CheckpointSandboxResponse{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (b *operationTestBackend) CancelCheckpoint(context.Context, *runtimeapi.CancelOperationRequest) (*runtimeapi.CancelOperationResponse, error) {
	b.releaseOnce.Do(func() { close(b.release) })
	return &runtimeapi.CancelOperationResponse{}, nil
}
func (b *operationTestBackend) QuiesceCheckpoint(ctx context.Context, request *runtimeapi.CancelOperationRequest) (*runtimeapi.CancelOperationResponse, error) {
	return b.CancelCheckpoint(ctx, request)
}
func (b *operationTestBackend) QuiesceRestore(context.Context, *runtimeapi.CancelOperationRequest) (*runtimeapi.CancelOperationResponse, error) {
	b.quiesces.Add(1)
	return &runtimeapi.CancelOperationResponse{}, nil
}
func (b *operationTestBackend) CancelRestore(context.Context, *runtimeapi.CancelOperationRequest) (*runtimeapi.CancelOperationResponse, error) {
	b.cancels.Add(1)
	return &runtimeapi.CancelOperationResponse{}, nil
}
func (b *operationTestBackend) CreateSandbox(context.Context, *runtimeapi.CreateSandboxRequest) (*runtimeapi.CreateSandboxResponse, error) {
	return nil, status.Error(codes.Unavailable, "restore response lost")
}
func (b *operationTestBackend) ShutdownSandbox(context.Context, *runtimeapi.ShutdownSandboxRequest) (*runtimeapi.ShutdownSandboxResponse, error) {
	b.shutdowns.Add(1)
	return &runtimeapi.ShutdownSandboxResponse{}, nil
}

func newOperationTestController(t *testing.T, backend *operationTestBackend, loaded bool) (*controllerLocal, *operationTestShims, context.Context) {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	runtimeapi.RegisterSandboxServer(server, backend)
	runtimeapi.RegisterCheckpointServer(server, backend)
	t.Cleanup(server.Stop)
	t.Cleanup(func() { _ = listener.Close() })
	go func() { _ = server.Serve(listener) }()
	connection, err := grpc.NewClient("passthrough:///shim", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = connection.Close() })
	shims := &operationTestShims{shim: &operationTestShim{connection: connection}, loaded: loaded}
	controller := &controllerLocal{root: t.TempDir(), state: t.TempDir(), shims: shims}
	ctx, cancel := context.WithTimeout(namespaces.WithNamespace(t.Context(), "operation-test"), 5*time.Second)
	t.Cleanup(cancel)
	return controller, shims, ctx
}

func TestCheckpointCapabilitiesUseRunningShimStorageGuarantee(t *testing.T) {
	for _, isolated := range []bool{false, true} {
		caps := testRuntimeCapabilities()
		caps.CheckpointStorageIsolation = isolated
		controller, _, ctx := newOperationTestController(t, &operationTestBackend{capabilities: caps}, true)
		selected, err := controller.CheckpointCapabilities(ctx, coresandbox.RuntimeOpts{Name: "native.runtime"}, "native", "source")
		if isolated {
			require.NoError(t, err)
			require.True(t, selected.CheckpointStorageIsolation)
		} else {
			require.ErrorIs(t, err, errdefs.ErrNotImplemented)
		}
	}
}

func TestControllerCancelsBackendBeforeJoiningBlockedCall(t *testing.T) {
	backend := &operationTestBackend{entered: make(chan struct{}), release: make(chan struct{})}
	controller, _, ctx := newOperationTestController(t, backend, true)
	result := make(chan error, 1)
	opts, err := (coresandbox.PodCheckpointOptions{OperationID: "operation"}).SandboxOptions()
	require.NoError(t, err)
	go func() {
		_, err := controller.Checkpoint(ctx, "sandbox", opts)
		result <- err
	}()
	select {
	case <-backend.entered:
	case <-ctx.Done():
		t.Fatal("checkpoint never reached backend")
	}
	cancelCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	require.NoError(t, controller.CancelCheckpoint(cancelCtx, "sandbox", "operation"))
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("checkpoint call did not join")
	}
	// Cleanup is not repeated after the operation is durably settled.
	require.NoError(t, controller.CancelCheckpoint(ctx, "sandbox", "operation"))
}

func TestControllerQuiescenceDoesNotSkipLaterCancellation(t *testing.T) {
	backend := new(operationTestBackend)
	controller, shims, ctx := newOperationTestController(t, backend, true)
	manager, err := controller.operationManager(ctx)
	require.NoError(t, err)
	operation := podoperation.Operation{Kind: podoperation.Restore, ID: "restore"}
	require.NoError(t, manager.Bind(operation, "sandbox"))
	_, finish, err := manager.Begin(ctx, operation, "sandbox", "create")
	require.NoError(t, err)
	require.NoError(t, finish(nil))
	require.NoError(t, controller.QuiesceRestore(ctx, "sandbox", operation.ID))
	require.EqualValues(t, 1, backend.quiesces.Load())
	require.Zero(t, backend.cancels.Load())

	reopened := &controllerLocal{root: controller.root, shims: shims}
	require.NoError(t, reopened.QuiesceRestore(ctx, "sandbox", operation.ID))
	require.EqualValues(t, 1, backend.quiesces.Load())
	require.NoError(t, reopened.CancelRestore(ctx, "sandbox", operation.ID))
	require.EqualValues(t, 1, backend.cancels.Load())
	require.NoError(t, reopened.CancelRestore(ctx, "sandbox", operation.ID))
	require.EqualValues(t, 1, backend.cancels.Load())
}

func TestUnconfirmedRestoreCreationRetainsBundleAndShim(t *testing.T) {
	backend := new(operationTestBackend)
	controller, shims, ctx := newOperationTestController(t, backend, false)
	err := controller.Create(ctx, coresandbox.Sandbox{ID: "destination", Runtime: coresandbox.RuntimeOpts{Name: "native.runtime"}}, coresandbox.WithPrepareRestore(coresandbox.PrepareRestoreOptions{OperationID: "operation", CheckpointPath: "/checkpoint"}))
	require.ErrorIs(t, err, errdefs.ErrUnavailable)
	require.DirExists(t, shims.shim.bundle)
	require.EqualValues(t, 0, backend.shutdowns.Load())
	require.Zero(t, shims.deletes)
}

func TestRejectedRestoreCapabilitiesRetainShimForCancellation(t *testing.T) {
	for _, test := range []struct {
		name    string
		backend *operationTestBackend
	}{
		{name: "capability RPC failure", backend: &operationTestBackend{capabilityErr: status.Error(codes.FailedPrecondition, "runtime identity rejected")}},
		{name: "unsupported capability", backend: &operationTestBackend{capabilities: &types.SandboxCheckpointCapabilities{}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			controller, shims, ctx := newOperationTestController(t, test.backend, false)
			err := controller.Create(ctx, coresandbox.Sandbox{ID: "destination", Runtime: coresandbox.RuntimeOpts{Name: "native.runtime"}}, coresandbox.WithPrepareRestore(coresandbox.PrepareRestoreOptions{OperationID: "operation", CheckpointPath: "/checkpoint"}))
			require.Error(t, err)
			require.True(t, shims.loaded, "the operation must retain its exact shim for cancellation")
			require.DirExists(t, shims.shim.bundle)
			require.Zero(t, test.backend.shutdowns.Load())
			require.Zero(t, shims.deletes)

			require.NoError(t, controller.CancelRestore(ctx, "destination", "operation"))
			require.EqualValues(t, 1, test.backend.cancels.Load())
			require.NoError(t, controller.CancelRestore(ctx, "destination", "operation"))
			require.EqualValues(t, 1, test.backend.cancels.Load())
			require.NoError(t, controller.Shutdown(ctx, "destination"))
			require.EqualValues(t, 1, test.backend.shutdowns.Load())
			require.Equal(t, 1, shims.deletes)
		})
	}
}

func TestDelayedCreateAfterCancelDoesNotStartShim(t *testing.T) {
	controller, shims, ctx := newOperationTestController(t, new(operationTestBackend), false)
	require.NoError(t, controller.CancelRestore(ctx, "destination", "operation"))
	err := controller.Create(ctx, coresandbox.Sandbox{ID: "destination", Runtime: coresandbox.RuntimeOpts{Name: "native.runtime"}}, coresandbox.WithPrepareRestore(coresandbox.PrepareRestoreOptions{OperationID: "operation", CheckpointPath: "/checkpoint"}))
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.Zero(t, shims.starts)
}

func (s *operationTestShim) Endpoint() (string, int) { return s.bundle, 3 }

func (b *operationTestBackend) RestoreSandbox(_ context.Context, request *runtimeapi.RestoreSandboxRequest) (*runtimeapi.RestoreSandboxResponse, error) {
	b.restoreRequests <- request
	return &runtimeapi.RestoreSandboxResponse{Pid: 123}, b.restoreErr
}

func TestNativeRestoreRetainsOperationOwner(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "success"},
		{name: "failure after dispatch", err: status.Error(codes.Unavailable, "restore interrupted")},
	} {
		t.Run(test.name, func(t *testing.T) {
			const sandboxID = "destination"
			backend := &operationTestBackend{restoreRequests: make(chan *runtimeapi.RestoreSandboxRequest, 1), restoreErr: test.err}
			controller, shims, ctx := newOperationTestController(t, backend, true)
			manager, err := controller.operationManager(ctx)
			require.NoError(t, err)
			operation := podoperation.Operation{Kind: podoperation.Restore, ID: "owner"}
			require.NoError(t, manager.Bind(operation, sandboxID))
			_, finish, err := manager.Begin(ctx, operation, sandboxID, "create")
			require.NoError(t, err)
			require.NoError(t, finish(nil))
			_, err = controller.Start(ctx, sandboxID)
			require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
			opts := coresandbox.RestoreOptions{
				Path:        "/checkpoint",
				Containers:  []coresandbox.RestoreContainer{{ID: "new", Name: "app"}},
				Annotations: map[string]string{"profile": "test"},
			}
			_, err = controller.Restore(ctx, sandboxID, opts)
			require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
			require.Empty(t, backend.restoreRequests)

			extension, err := anypb.New(&types.SandboxPrepareRestoreOptions{OperationID: operation.ID})
			require.NoError(t, err)
			opts.Extensions = map[string]typeurl.Any{coresandbox.PodRestoreExtension: extension}
			res, err := controller.Restore(ctx, sandboxID, opts)
			if test.err == nil {
				require.NoError(t, err)
				require.EqualValues(t, 123, res.Pid)
			} else {
				require.Error(t, err)
			}
			request := <-backend.restoreRequests
			require.Equal(t, sandboxID, request.SandboxID)
			require.Equal(t, opts.Path, request.Path)
			require.Equal(t, opts.Annotations, request.Annotations)
			require.Len(t, request.Containers, 1)
			require.Equal(t, "new", request.Containers[0].ID)
			require.Equal(t, "app", request.Containers[0].Name)
			require.Zero(t, backend.shutdowns.Load())
			require.Zero(t, shims.deletes)
			require.NoError(t, controller.CancelRestore(ctx, sandboxID, operation.ID))
			require.EqualValues(t, 1, backend.cancels.Load())
		})
	}
}
