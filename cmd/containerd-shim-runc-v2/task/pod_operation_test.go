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

package task

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	operationapi "github.com/containerd/containerd/api/runtime/podoperation/v1"
	taskapi "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/runc"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/containerd/ttrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func newPodOperationTestClient(t *testing.T, manager *podoperation.Manager, containers ...*runc.Container) *ttrpc.Client {
	t.Helper()
	server, err := ttrpc.NewServer()
	require.NoError(t, err)
	service := &service{context: t.Context(), podOperations: manager, containers: map[string]*runc.Container{}}
	service.podGate, err = podoperation.NewGate(filepath.Join(t.TempDir(), "admission"))
	require.NoError(t, err)
	require.NoError(t, service.RegisterTTRPC(server))
	for _, container := range containers {
		service.containers[container.ID] = container
	}
	path := filepath.Join(t.TempDir(), "shim.sock")
	listener, err := net.Listen("unix", path)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() { _ = server.Serve(t.Context(), listener); close(done) }()
	conn, err := net.Dial("unix", path)
	require.NoError(t, err)
	client := ttrpc.NewClient(conn)
	t.Cleanup(func() { client.Close(); server.Close(); <-done })
	return client
}

func TestShimCancellationFencesDelayedTaskTraffic(t *testing.T) {
	directory := t.TempDir()
	manager, err := podoperation.NewManager(directory)
	require.NoError(t, err)
	ctx := namespaces.WithNamespace(t.Context(), "testing")
	request := &operationapi.OperationRequest{Kind: podoperation.Restore, OperationID: "restore-operation"}
	client := newPodOperationTestClient(t, manager)
	control := operationapi.NewTTRPCPodOperationClient(client)
	_, err = control.Cancel(ctx, request)
	require.NoError(t, err)
	response, err := control.Status(ctx, request)
	require.NoError(t, err)
	require.True(t, response.GetFenced())
	require.False(t, response.GetActive())
	require.False(t, response.GetUncertain())
	// Repeat through a freshly loaded journal to cover the durable fence as
	// well as the identity actually serialized by the task transport.
	recovered, err := podoperation.NewManager(directory)
	require.NoError(t, err)
	for _, connection := range []*ttrpc.Client{client, newPodOperationTestClient(t, recovered)} {
		tasks := taskapi.NewTTRPCTaskClient(connection)
		owned := podoperation.With(ctx, podoperation.Restore, request.OperationID)
		bundle := filepath.Join(t.TempDir(), "uncreated-bundle")
		_, err = tasks.Create(owned, &taskapi.CreateTaskRequest{ID: "late-container", Bundle: bundle, Checkpoint: "/checkpoint"})
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		_, err = os.Stat(bundle)
		require.True(t, os.IsNotExist(err), "a fenced request must not reach task creation")
	}
}

func TestRestoredTaskStartRequiresItsPreparedOperation(t *testing.T) {
	manager, err := podoperation.NewManager(t.TempDir())
	require.NoError(t, err)
	operation := podoperation.Operation{Kind: podoperation.Restore, ID: "restore-operation"}
	_, finish, err := manager.Begin(t.Context(), operation, "container", "create")
	require.NoError(t, err)
	require.NoError(t, finish(nil))
	client := newPodOperationTestClient(t, manager)
	tasks := taskapi.NewTTRPCTaskClient(client)
	for _, ctx := range []context.Context{
		namespaces.WithNamespace(t.Context(), "testing"),
		podoperation.With(namespaces.WithNamespace(t.Context(), "testing"), podoperation.Restore, "different-operation"),
	} {
		_, err := tasks.Start(ctx, &taskapi.StartRequest{ID: "container"})
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
	}
}

func TestLateCancelDoesNotRevisitRecoveredSource(t *testing.T) {
	manager, err := podoperation.NewManager(t.TempDir())
	require.NoError(t, err)
	operation := podoperation.Operation{Kind: podoperation.Checkpoint, ID: "capture"}
	for _, step := range []string{"pause", "checkpoint", "resume"} {
		_, finish, err := manager.Begin(t.Context(), operation, "container", step)
		require.NoError(t, err)
		require.NoError(t, finish(nil))
	}
	client := newPodOperationTestClient(t, manager)
	// No source task is installed: any attempt to revisit its state fails.
	// A late cancel only owns the fence once normal recovery released it.
	_, err = operationapi.NewTTRPCPodOperationClient(client).Cancel(namespaces.WithNamespace(t.Context(), "testing"), &operationapi.OperationRequest{Kind: operation.Kind, OperationID: operation.ID})
	require.NoError(t, err)
}

func TestCancelDeadlineWhileAnotherPauseOwnsSerialization(t *testing.T) {
	manager, err := podoperation.NewManager(t.TempDir())
	require.NoError(t, err)
	operation := podoperation.Operation{Kind: podoperation.Checkpoint, ID: "capture"}
	_, finish, err := manager.Begin(t.Context(), operation, "container", "pause")
	require.NoError(t, err)
	require.NoError(t, finish(nil))
	service := &service{podOperations: manager}
	unlock, err := service.lockPodPause(t.Context())
	require.NoError(t, err)
	defer unlock()
	ctx, cancel := context.WithTimeout(namespaces.WithNamespace(t.Context(), "testing"), 20*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := (&podOperationService{service: service}).Cancel(ctx, &operationapi.OperationRequest{Kind: operation.Kind, OperationID: operation.ID})
		done <- err
	}()
	select {
	case err := <-done:
		require.Equal(t, codes.DeadlineExceeded, status.Code(err))
	case <-time.After(time.Second):
		t.Fatal("cancellation ignored its deadline while waiting for another pause")
	}
}

func TestQuiescePreservesAdoptedRestoreTasks(t *testing.T) {
	manager, err := podoperation.NewManager(t.TempDir())
	require.NoError(t, err)
	operation := podoperation.Operation{Kind: podoperation.Restore, ID: "restore"}
	_, finish, err := manager.Begin(t.Context(), operation, "live-sibling", "create")
	require.NoError(t, err)
	require.NoError(t, finish(nil))
	// An attempt to inspect or delete this task fails; retirement must leave it
	// available for the caller's ordinary stop signal and grace period.
	client := newPodOperationTestClient(t, manager, &runc.Container{ID: "live-sibling"})
	ctx := namespaces.WithNamespace(t.Context(), "testing")
	request := &operationapi.OperationRequest{Kind: operation.Kind, OperationID: operation.ID}
	control := operationapi.NewTTRPCPodOperationClient(client)
	_, err = control.Quiesce(ctx, request)
	require.NoError(t, err)
	_, err = taskapi.NewTTRPCTaskClient(client).Start(podoperation.With(ctx, operation.Kind, operation.ID), &taskapi.StartRequest{ID: "live-sibling"})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	// Full cancellation still owns the retained target after non-destructive retirement.
	_, err = control.Cancel(ctx, request)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestQuiesceFencesOrdinaryTaskTrafficWithoutOperationIdentity(t *testing.T) {
	manager, err := podoperation.NewManager(t.TempDir())
	require.NoError(t, err)
	client := newPodOperationTestClient(t, manager)
	ctx := namespaces.WithNamespace(t.Context(), "testing")
	_, err = operationapi.NewTTRPCPodOperationClient(client).Quiesce(ctx, &operationapi.OperationRequest{Kind: podoperation.Restore, OperationID: "restore"})
	require.NoError(t, err)
	tasks := taskapi.NewTTRPCTaskClient(client)
	bundle := filepath.Join(t.TempDir(), "late-ordinary-create")
	_, err = tasks.Create(ctx, &taskapi.CreateTaskRequest{ID: "ordinary", Bundle: bundle})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = os.Stat(bundle)
	require.True(t, os.IsNotExist(err))
	_, err = tasks.Start(ctx, &taskapi.StartRequest{ID: "ordinary"})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestIndividualDeleteJoinsColdCreateAndFencesLateReplies(t *testing.T) {
	manager, err := podoperation.NewManager(t.TempDir())
	require.NoError(t, err)
	operation := podoperation.Operation{Kind: podoperation.Restore, ID: "restore-operation"}
	_, finish, err := manager.Begin(t.Context(), operation, "cold-container", "create")
	require.NoError(t, err)
	client := newPodOperationTestClient(t, manager)
	tasks := taskapi.NewTTRPCTaskClient(client)
	ctx := podoperation.With(namespaces.WithNamespace(t.Context(), "testing"), operation.Kind, operation.ID)
	bounded, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_, err = tasks.Delete(bounded, &taskapi.DeleteRequest{ID: "cold-container"})
	require.Equal(t, codes.DeadlineExceeded, status.Code(errgrpc.ToGRPC(err)))
	require.NoError(t, finish(nil))
	_, err = tasks.Delete(ctx, &taskapi.DeleteRequest{ID: "cold-container"})
	require.Equal(t, codes.NotFound, status.Code(err))
	bundle := filepath.Join(t.TempDir(), "late-bundle")
	_, err = tasks.Create(ctx, &taskapi.CreateTaskRequest{ID: "cold-container", Bundle: bundle})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = os.Stat(bundle)
	require.True(t, os.IsNotExist(err))
	_, siblingFinish, err := manager.Begin(ctx, operation, "live-sibling", "create")
	require.NoError(t, err, "individual deletion must leave sibling admission open")
	require.NoError(t, siblingFinish(nil))
}

func TestShimReportsCheckpointStorageIsolationOverTransport(t *testing.T) {
	manager, err := podoperation.NewManager(t.TempDir())
	require.NoError(t, err)
	connection := newPodOperationTestClient(t, manager)
	response, err := operationapi.NewTTRPCPodOperationClient(connection).Capabilities(t.Context(), &emptypb.Empty{})
	require.NoError(t, err)
	require.True(t, response.GetCheckpointStorageIsolation())
}
