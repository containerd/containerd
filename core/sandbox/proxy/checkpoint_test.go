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

package proxy

import (
	"context"
	"github.com/containerd/typeurl/v2"
	"google.golang.org/protobuf/proto"
	"testing"

	api "github.com/containerd/containerd/api/services/sandbox/v1"
	apitypes "github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/core/sandbox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/anypb"
)

type checkpointControllerClient struct {
	api.ControllerClient
	api.CheckpointClient
	createRequest     *api.ControllerCreateRequest
	checkpointRequest *api.ControllerCheckpointRequest
	restoreRequest    *api.ControllerPrepareRestoreContainersRequest
}

func (c *checkpointControllerClient) Create(_ context.Context, request *api.ControllerCreateRequest, _ ...grpc.CallOption) (*api.ControllerCreateResponse, error) {
	c.createRequest = request
	return &api.ControllerCreateResponse{SandboxID: request.GetSandboxID()}, nil
}

func (c *checkpointControllerClient) Checkpoint(_ context.Context, request *api.ControllerCheckpointRequest, _ ...grpc.CallOption) (*api.ControllerCheckpointResponse, error) {
	c.checkpointRequest = request
	return &api.ControllerCheckpointResponse{}, nil
}

func (c *checkpointControllerClient) PrepareRestoreContainers(_ context.Context, request *api.ControllerPrepareRestoreContainersRequest, _ ...grpc.CallOption) (*api.ControllerPrepareRestoreContainersResponse, error) {
	c.restoreRequest = request
	return &api.ControllerPrepareRestoreContainersResponse{
		Containers: []*api.ControllerRestoredContainer{{
			Name:                "app",
			TaskCheckpointImage: "localhost/checkpoint:app",
			ID:                  "new-container-id",
		}},
	}, nil
}

func TestCheckpointControllerRoundTripsDataOverGRPC(t *testing.T) {
	client := new(checkpointControllerClient)
	controller := NewSandboxControllerWithCheckpoint(client, "remote", client).(sandbox.CheckpointController)
	sandboxConfig := &anypb.Any{TypeUrl: "types.example/Sandbox", Value: []byte("sandbox")}
	containerConfig := &anypb.Any{TypeUrl: "types.example/Container", Value: []byte("container")}
	containerStatus := &anypb.Any{TypeUrl: "types.example/Status", Value: []byte("status")}

	err := controller.CheckpointPod(context.Background(), "sandbox-id", sandbox.PodCheckpointOptions{
		OperationID: "capture-operation", OutputPath: "/checkpoint/output",
		SandboxConfig: sandboxConfig,
		Containers: []sandbox.PodCheckpointContainer{{
			ID:     "container-id",
			Name:   "app",
			Config: containerConfig,
			Status: containerStatus,
		}},
		Options: map[string]string{"mode": "controller-defined"},
	})
	require.NoError(t, err)
	require.NotNil(t, client.checkpointRequest)
	assert.Equal(t, "remote", client.checkpointRequest.GetSandboxer())
	assert.Equal(t, "sandbox-id", client.checkpointRequest.GetSandboxID())
	assert.Equal(t, "/checkpoint/output", client.checkpointRequest.GetPath())
	md, err := sandbox.PodCheckpointFromOptions(sandbox.CheckpointOptions{Extensions: sandbox.ExtensionsFromProto(client.checkpointRequest.GetExtensions()), Containers: sandbox.CheckpointContainersFromProto(client.checkpointRequest.GetContainers())})
	require.NoError(t, err)
	assert.Equal(t, "capture-operation", md.OperationID)
	assert.True(t, proto.Equal(sandboxConfig, typeurl.MarshalProto(md.SandboxConfig)))
	require.Len(t, md.Containers, 1)
	assert.True(t, proto.Equal(containerConfig, typeurl.MarshalProto(md.Containers[0].Config)))
	assert.True(t, proto.Equal(containerStatus, typeurl.MarshalProto(md.Containers[0].Status)))

	result, err := controller.PrepareRestoreContainers(context.Background(), "new-sandbox-id", sandbox.PodRestoreOptions{
		OperationID: "restore-operation", CheckpointPath: "/checkpoint/input",
		SandboxConfig: sandboxConfig,
		Containers: []sandbox.PodRestoreContainer{{
			ID:     "new-container-id",
			Name:   "app",
			Config: containerConfig,
		}},
		Options: map[string]string{"mode": "controller-defined"},
	})
	require.NoError(t, err)
	require.NotNil(t, client.restoreRequest)
	assert.Equal(t, "remote", client.restoreRequest.GetSandboxer())
	assert.Equal(t, "restore-operation", client.restoreRequest.GetOperationID())
	assert.Equal(t, "new-sandbox-id", client.restoreRequest.GetSandboxID())
	assert.Equal(t, "/checkpoint/input", client.restoreRequest.GetCheckpointPath())
	assert.Equal(t, "new-container-id", client.restoreRequest.GetContainers()[0].GetID())
	assert.Equal(t, containerConfig, client.restoreRequest.GetContainers()[0].GetConfig())
	require.Equal(t, sandbox.PodRestoreResult{
		RestoredContainers: []sandbox.RestoredContainer{{
			Name:                "app",
			TaskCheckpointImage: "localhost/checkpoint:app",
			ID:                  "new-container-id",
		}},
	}, result)
}

func TestCreateControllerPassesPrepareRestoreOverGRPC(t *testing.T) {
	client := new(checkpointControllerClient)
	controller := NewSandboxController(client, "remote")

	err := controller.Create(context.Background(), sandbox.Sandbox{ID: "sandbox-id"},
		sandbox.WithOptions(&apitypes.Sandbox{SandboxID: "sandbox-id"}),
		sandbox.WithPrepareRestore(sandbox.PrepareRestoreOptions{
			OperationID: "restore-operation", CheckpointPath: "/checkpoint/input",
			Options: map[string]string{"mode": "vm"},
		}),
	)
	require.NoError(t, err)
	require.NotNil(t, client.createRequest)
	require.NotNil(t, client.createRequest.GetOptions())
	require.NotNil(t, client.createRequest.GetPrepareRestore())
	assert.Equal(t, "/checkpoint/input", client.createRequest.GetPrepareRestore().GetCheckpointPath())
	assert.Equal(t, map[string]string{"mode": "vm"}, client.createRequest.GetPrepareRestore().GetOptions())
}

func TestCheckpointControllerIsOptionalForRemoteController(t *testing.T) {
	controller := NewSandboxController(new(checkpointControllerClient), "remote")
	_, ok := controller.(sandbox.CheckpointController)
	assert.False(t, ok)
}
