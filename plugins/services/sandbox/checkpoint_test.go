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
	"github.com/containerd/typeurl/v2"
	"google.golang.org/protobuf/proto"
	"net"
	"testing"
	"time"

	api "github.com/containerd/containerd/api/services/sandbox/v1"
	"github.com/containerd/containerd/v2/core/events/exchange"
	coresandbox "github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/core/sandbox/proxy"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/anypb"
)

type checkpointServiceController struct {
	coresandbox.Controller
	checkpointSandboxID string
	checkpointOptions   coresandbox.PodCheckpointOptions
	restoreSandboxID    string
	restoreOptions      coresandbox.PodRestoreOptions
	createOptions       coresandbox.CreateOptions
	cancelID            string
	cancelSandbox       string
	cancelKind          string
	cancelErr           error
}

func (c *checkpointServiceController) CheckpointPod(_ context.Context, sandboxID string, options coresandbox.PodCheckpointOptions) error {
	c.checkpointSandboxID = sandboxID
	c.checkpointOptions = options
	return nil
}

func (c *checkpointServiceController) PrepareRestoreContainers(_ context.Context, sandboxID string, options coresandbox.PodRestoreOptions) (coresandbox.PodRestoreResult, error) {
	c.restoreSandboxID = sandboxID
	c.restoreOptions = options
	return coresandbox.PodRestoreResult{
		RestoredContainers: []coresandbox.RestoredContainer{{
			Name:                "app",
			TaskCheckpointImage: "localhost/checkpoint:app",
			ID:                  "new-container-id",
		}},
	}, nil
}

func TestControllerServiceTransportsCheckpointData(t *testing.T) {
	controller := new(checkpointServiceController)
	service := &controllerService{sc: map[string]coresandbox.Controller{"remote": controller}}
	sandboxConfig := &anypb.Any{TypeUrl: "types.example/Sandbox", Value: []byte("sandbox")}
	containerConfig := &anypb.Any{TypeUrl: "types.example/Container", Value: []byte("container")}
	containerStatus := &anypb.Any{TypeUrl: "types.example/Status", Value: []byte("status")}

	opts, err := (coresandbox.PodCheckpointOptions{OperationID: "checkpoint-operation", OutputPath: "/checkpoint/output", SandboxConfig: sandboxConfig, Containers: []coresandbox.PodCheckpointContainer{{ID: "container-id", Name: "app", Config: containerConfig, Status: containerStatus}}, Options: map[string]string{"mode": "controller-defined"}}).SandboxOptions()
	require.NoError(t, err)
	_, err = service.Checkpoint(context.Background(), &api.ControllerCheckpointRequest{Sandboxer: "remote", SandboxID: "sandbox-id", Path: opts.Path, Containers: coresandbox.CheckpointContainersToProto(opts.Containers), Extensions: coresandbox.ExtensionsToProto(opts.Extensions), Annotations: opts.Annotations})
	require.NoError(t, err)
	assert.Equal(t, "sandbox-id", controller.checkpointSandboxID)
	assert.Equal(t, "/checkpoint/output", controller.checkpointOptions.OutputPath)
	assert.True(t, proto.Equal(sandboxConfig, typeurl.MarshalProto(controller.checkpointOptions.SandboxConfig)))
	require.Len(t, controller.checkpointOptions.Containers, 1)
	assert.True(t, proto.Equal(containerConfig, typeurl.MarshalProto(controller.checkpointOptions.Containers[0].Config)))
	assert.True(t, proto.Equal(containerStatus, typeurl.MarshalProto(controller.checkpointOptions.Containers[0].Status)))

	response, err := service.PrepareRestoreContainers(context.Background(), &api.ControllerPrepareRestoreContainersRequest{
		OperationID: "restore-operation", Sandboxer: "remote",
		SandboxID:      "new-sandbox-id",
		CheckpointPath: "/checkpoint/input",
		SandboxConfig:  sandboxConfig,
		Containers: []*api.ControllerRestoreContainer{{
			ID:     "new-container-id",
			Name:   "app",
			Config: containerConfig,
		}},
		Options: map[string]string{"mode": "controller-defined"},
	})
	require.NoError(t, err)
	assert.Equal(t, "new-sandbox-id", controller.restoreSandboxID)
	assert.Equal(t, "/checkpoint/input", controller.restoreOptions.CheckpointPath)
	assert.Equal(t, "new-container-id", controller.restoreOptions.Containers[0].ID)
	require.Len(t, response.GetContainers(), 1)
	assert.Equal(t, "localhost/checkpoint:app", response.GetContainers()[0].GetTaskCheckpointImage())
}

func TestControllerServiceRejectsMissingCheckpointCapability(t *testing.T) {
	service := &controllerService{sc: map[string]coresandbox.Controller{"plain": &stubController{checkpointErr: errdefs.ErrNotImplemented}}}
	_, err := service.Checkpoint(context.Background(), &api.ControllerCheckpointRequest{Sandboxer: "plain"})
	require.Error(t, err)
	assert.Equal(t, codes.Unimplemented, status.Code(err))
}

func (c *checkpointServiceController) Create(_ context.Context, _ coresandbox.Sandbox, options ...coresandbox.CreateOpt) error {
	for _, option := range options {
		if err := option(&c.createOptions); err != nil {
			return err
		}
	}
	return nil
}

func (c *checkpointServiceController) PodOperationCancellationSupported() bool { return true }

func (c *checkpointServiceController) CancelCheckpoint(_ context.Context, sandboxID, operationID string) error {
	c.cancelSandbox, c.cancelID, c.cancelKind = sandboxID, operationID, "checkpoint"
	return c.cancelErr
}

func (c *checkpointServiceController) CancelRestore(_ context.Context, sandboxID, operationID string) error {
	c.cancelSandbox, c.cancelID, c.cancelKind = sandboxID, operationID, "restore"
	return c.cancelErr
}

func (c *checkpointServiceController) QuiesceCheckpoint(_ context.Context, sandboxID, operationID string) error {
	c.cancelSandbox, c.cancelID, c.cancelKind = sandboxID, operationID, "quiesce-checkpoint"
	return c.cancelErr
}

func (c *checkpointServiceController) QuiesceRestore(_ context.Context, sandboxID, operationID string) error {
	c.cancelSandbox, c.cancelID, c.cancelKind = sandboxID, operationID, "quiesce-restore"
	return c.cancelErr
}

func (c *checkpointServiceController) CheckpointCapabilities(_ context.Context, runtime coresandbox.RuntimeOpts, handler, sandboxID string) (coresandbox.CheckpointCapabilities, error) {
	if runtime.Name != "native.runtime" || sandboxID != "source" || handler != "native-handler" {
		return coresandbox.CheckpointCapabilities{}, nil
	}
	return coresandbox.CheckpointCapabilities{Checkpoint: true, Restore: true, OperationCancellation: true, PrepareRestore: true, DeferredStart: true, CheckpointStorageIsolation: true}, nil
}

func TestCheckpointLifecycleOverControllerTransport(t *testing.T) {
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	backend := new(checkpointServiceController)
	service := &controllerService{sc: map[string]coresandbox.Controller{"native": backend}, publisher: exchange.NewExchange()}
	require.NoError(t, service.Register(server))
	t.Cleanup(server.Stop)
	t.Cleanup(func() { _ = listener.Close() })
	go func() { _ = server.Serve(listener) }()
	ctx, cancel := context.WithTimeout(namespaces.WithNamespace(context.Background(), "transport-test"), 5*time.Second)
	defer cancel()
	connection, err := grpc.NewClient("passthrough:///checkpoint", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = connection.Close() })
	remote := proxy.NewSandboxControllerWithCheckpoint(api.NewControllerClient(connection), "native", api.NewCheckpointClient(connection))
	config := &anypb.Any{TypeUrl: "example/container", Value: []byte("destination")}
	require.NoError(t, remote.Create(ctx, coresandbox.Sandbox{ID: "destination"}, coresandbox.WithPrepareRestore(coresandbox.PrepareRestoreOptions{
		OperationID: "restore-operation", CheckpointPath: "/checkpoint", RuntimeHandler: "native-handler", SandboxConfig: config,
		Containers: []coresandbox.PodRestoreContainer{{Name: "app", Config: config}},
	})))
	require.NotNil(t, backend.createOptions.PrepareRestore)
	require.Equal(t, "restore-operation", backend.createOptions.PrepareRestore.OperationID)
	require.Equal(t, "native-handler", backend.createOptions.PrepareRestore.RuntimeHandler)
	require.Equal(t, "", backend.createOptions.PrepareRestore.Containers[0].ID)
	require.Equal(t, config, backend.createOptions.PrepareRestore.Containers[0].Config)
	require.NoError(t, remote.(coresandbox.CheckpointController).CheckpointPod(ctx, "source", coresandbox.PodCheckpointOptions{OperationID: "checkpoint-operation"}))
	require.Equal(t, "checkpoint-operation", backend.checkpointOptions.OperationID)
	result, err := remote.(coresandbox.CheckpointController).PrepareRestoreContainers(ctx, "destination", coresandbox.PodRestoreOptions{OperationID: "restore-operation"})
	require.NoError(t, err)
	require.Equal(t, "new-container-id", result.RestoredContainers[0].ID)
	require.Equal(t, "restore-operation", backend.restoreOptions.OperationID)
	capabilities, err := remote.(coresandbox.CheckpointCapabilityController).CheckpointCapabilities(ctx, coresandbox.RuntimeOpts{Name: "native.runtime"}, "native-handler", "source")
	require.NoError(t, err)
	require.True(t, capabilities.DeferredStart)
	require.True(t, capabilities.CheckpointStorageIsolation)
	capabilities, err = remote.(coresandbox.CheckpointCapabilityController).CheckpointCapabilities(ctx, coresandbox.RuntimeOpts{Name: "other.runtime"}, "native-handler", "source")
	require.NoError(t, err)
	require.False(t, capabilities.Restore)
	quiescence := remote.(coresandbox.CheckpointQuiesceController)
	require.NoError(t, quiescence.QuiesceCheckpoint(ctx, "source", "checkpoint-operation"))
	require.Equal(t, "quiesce-checkpoint", backend.cancelKind)
	require.Equal(t, "checkpoint-operation", backend.cancelID)
	require.Equal(t, "source", backend.cancelSandbox)
	require.NoError(t, quiescence.QuiesceRestore(ctx, "destination", "restore-operation"))
	require.Equal(t, "quiesce-restore", backend.cancelKind)
	require.Equal(t, "restore-operation", backend.cancelID)
	require.Equal(t, "destination", backend.cancelSandbox)
	operations := remote.(coresandbox.CheckpointOperationController)
	require.NoError(t, operations.CancelCheckpoint(ctx, "source", "checkpoint-operation"))
	require.Equal(t, "checkpoint", backend.cancelKind)
	require.Equal(t, "checkpoint-operation", backend.cancelID)
	require.Equal(t, "source", backend.cancelSandbox)
	backend.cancelErr = errdefs.ErrUnavailable
	require.ErrorIs(t, operations.CancelRestore(ctx, "destination", "restore-operation"), errdefs.ErrUnavailable)
}

func (c *checkpointServiceController) Checkpoint(ctx context.Context, id string, opts coresandbox.CheckpointOptions) (coresandbox.CheckpointResult, error) {
	pod, err := coresandbox.PodCheckpointFromOptions(opts)
	if err != nil {
		return coresandbox.CheckpointResult{}, err
	}
	return coresandbox.CheckpointResult{}, c.CheckpointPod(ctx, id, pod)
}
