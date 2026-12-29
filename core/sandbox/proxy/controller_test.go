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
	"testing"
	"time"

	api "github.com/containerd/containerd/api/services/sandbox/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/containerd/containerd/v2/core/sandbox"
)

// statusClient answers Status with a fixed response.
type statusClient struct {
	api.ControllerClient
	resp *api.ControllerStatusResponse
}

func (c *statusClient) Status(context.Context, *api.ControllerStatusRequest, ...grpc.CallOption) (*api.ControllerStatusResponse, error) {
	return c.resp, nil
}

// A timestamp the controller did not set is the zero time, so that callers
// can tell it from a real one.
func TestStatusTimestamps(t *testing.T) {
	createdAt := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	c := NewSandboxController(&statusClient{resp: &api.ControllerStatusResponse{
		CreatedAt: timestamppb.New(createdAt),
	}}, "remote")

	status, err := c.Status(context.Background(), "sb", false)
	require.NoError(t, err)
	require.Equal(t, createdAt, status.CreatedAt)
	require.True(t, status.ExitedAt.IsZero(), "got %v", status.ExitedAt)

	c = NewSandboxController(&statusClient{resp: &api.ControllerStatusResponse{
		ExitedAt: &timestamppb.Timestamp{},
	}}, "remote")
	status, err = c.Status(context.Background(), "sb", false)
	require.NoError(t, err)
	require.Zero(t, status.CreatedAt)
	require.Equal(t, time.Unix(0, 0).UTC(), status.ExitedAt)
}

// A failing create option ends Create before the request is sent: the
// controller has no client here, so getting past the options would panic.
func TestCreateOptionError(t *testing.T) {
	c := NewSandboxController(nil, "remote")
	err := c.Create(context.Background(), sandbox.Sandbox{ID: "sb"}, sandbox.WithRuntimePath("containerd-shim-example-v1"))
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
}

var restoredAttachments = &types.SandboxAttachments{
	LinuxNamespaces: []*types.LinuxNamespace{{Type: "ipc", Scope: types.LinuxNamespace_SCOPE_SANDBOX, Path: "/ns/ipc"}},
}

// fakeControllerClient records the requests of the methods it implements.
// Calling any other method panics on the nil embedded client.
type fakeControllerClient struct {
	api.ControllerClient
	create     *api.ControllerCreateRequest
	checkpoint *api.ControllerCheckpointRequest
	restore    *api.ControllerRestoreRequest
	update     *api.ControllerUpdateRequest
	err        error
}

func (f *fakeControllerClient) Update(_ context.Context, req *api.ControllerUpdateRequest, _ ...grpc.CallOption) (*api.ControllerUpdateResponse, error) {
	f.update = req
	return &api.ControllerUpdateResponse{}, f.err
}

func (f *fakeControllerClient) Create(_ context.Context, req *api.ControllerCreateRequest, _ ...grpc.CallOption) (*api.ControllerCreateResponse, error) {
	f.create = req
	return &api.ControllerCreateResponse{SandboxID: req.GetSandboxID()}, f.err
}

func (f *fakeControllerClient) Checkpoint(_ context.Context, req *api.ControllerCheckpointRequest, _ ...grpc.CallOption) (*api.ControllerCheckpointResponse, error) {
	f.checkpoint = req
	if f.err != nil {
		return nil, f.err
	}
	return &api.ControllerCheckpointResponse{
		Annotations: map[string]string{"runtime": "test"},
	}, nil
}

func (f *fakeControllerClient) Restore(_ context.Context, req *api.ControllerRestoreRequest, _ ...grpc.CallOption) (*api.ControllerRestoreResponse, error) {
	f.restore = req
	if f.err != nil {
		return nil, f.err
	}
	return &api.ControllerRestoreResponse{
		SandboxID: req.GetSandboxID(),
		Pid:       42,
		CreatedAt: timestamppb.New(time.Unix(1, 0)),
		Labels:    map[string]string{"env": "test"},
		Address:   "ttrpc+unix:///run/sb.sock",
		Version:   3,

		Attachments: restoredAttachments,
	}, nil
}

// A controller of an older release reads only the deprecated field.
func TestCreateNetNSPath(t *testing.T) {
	client := &fakeControllerClient{}
	c := NewSandboxController(client, "remote")
	info := sandbox.Sandbox{ID: "sb", Config: &types.SandboxConfig{NetnsPath: "/var/run/netns/config"}}

	require.NoError(t, c.Create(context.Background(), info))
	assert.Equal(t, "/var/run/netns/config", client.create.GetNetnsPath())

	require.NoError(t, c.Create(context.Background(), info, sandbox.WithNetNSPath("/var/run/netns/option")))
	assert.Equal(t, "/var/run/netns/option", client.create.GetNetnsPath())

	require.NoError(t, c.Create(context.Background(), sandbox.Sandbox{ID: "sb"}))
	assert.Empty(t, client.create.GetNetnsPath())
}

func TestUpdate(t *testing.T) {
	client := &fakeControllerClient{}
	c := NewSandboxController(client, "remote")

	require.NoError(t, c.Update(context.Background(), "sb", sandbox.Sandbox{ID: "sb"}, "extensions"))
	assert.Equal(t, "sb", client.update.GetSandboxID())
	assert.Equal(t, "remote", client.update.GetSandboxer())
	assert.Equal(t, "sb", client.update.GetSandbox().GetSandboxID())
	assert.Equal(t, []string{"extensions"}, client.update.GetFields())

	// CRI tolerates this error from controllers that do not support Update.
	client.err = status.Error(codes.Unimplemented, "not implemented")
	err := c.Update(context.Background(), "sb", sandbox.Sandbox{ID: "sb"}, "extensions")
	require.ErrorIs(t, err, errdefs.ErrNotImplemented)
}

func TestCheckpoint(t *testing.T) {
	client := &fakeControllerClient{}
	c := NewSandboxController(client, "remote")

	res, err := c.Checkpoint(context.Background(), "sb", sandbox.CheckpointOptions{
		Path:        "/checkpoints/sb",
		Containers:  []sandbox.CheckpointContainer{{ID: "c1", Name: "app"}},
		Annotations: map[string]string{"key": "value"},
		Extensions:  map[string]typeurl.Any{"io.example.feature": &anypb.Any{TypeUrl: "feature"}},
		Stop:        true,
	})
	require.NoError(t, err)
	assert.Equal(t, "sb", client.checkpoint.GetSandboxID())
	assert.Equal(t, "remote", client.checkpoint.GetSandboxer())
	assert.Equal(t, "/checkpoints/sb", client.checkpoint.GetPath())
	require.Len(t, client.checkpoint.GetContainers(), 1)
	assert.Equal(t, "c1", client.checkpoint.GetContainers()[0].GetID())
	assert.Equal(t, "app", client.checkpoint.GetContainers()[0].GetName())
	assert.Equal(t, map[string]string{"key": "value"}, client.checkpoint.GetAnnotations())
	assert.Equal(t, "feature", client.checkpoint.GetExtensions()["io.example.feature"].GetTypeUrl())
	assert.True(t, client.checkpoint.GetStop())
	assert.Equal(t, map[string]string{"runtime": "test"}, res.Annotations)

	client.err = status.Error(codes.Unimplemented, "not implemented")
	_, err = c.Checkpoint(context.Background(), "sb", sandbox.CheckpointOptions{})
	require.ErrorIs(t, err, errdefs.ErrNotImplemented)
	assert.False(t, client.checkpoint.GetStop())
}

func TestRestore(t *testing.T) {
	client := &fakeControllerClient{}
	c := NewSandboxController(client, "remote")

	res, err := c.Restore(context.Background(), "sb", sandbox.RestoreOptions{
		Path:        "/checkpoints/sb",
		Containers:  []sandbox.RestoreContainer{{ID: "c2", Name: "app"}},
		Annotations: map[string]string{"key": "value"},
		Extensions:  map[string]typeurl.Any{"io.example.feature": &anypb.Any{TypeUrl: "feature"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "sb", client.restore.GetSandboxID())
	assert.Equal(t, "remote", client.restore.GetSandboxer())
	assert.Equal(t, "/checkpoints/sb", client.restore.GetPath())
	require.Len(t, client.restore.GetContainers(), 1)
	assert.Equal(t, "c2", client.restore.GetContainers()[0].GetID())
	assert.Equal(t, "app", client.restore.GetContainers()[0].GetName())
	assert.Equal(t, map[string]string{"key": "value"}, client.restore.GetAnnotations())
	assert.Equal(t, "feature", client.restore.GetExtensions()["io.example.feature"].GetTypeUrl())
	assert.Equal(t, sandbox.ControllerInstance{
		SandboxID: "sb",
		Pid:       42,
		CreatedAt: time.Unix(1, 0).UTC(),
		Labels:    map[string]string{"env": "test"},
		Address:   "ttrpc+unix:///run/sb.sock",
		Version:   3,

		Attachments: restoredAttachments,
	}, res)

	client.err = status.Error(codes.Unimplemented, "not implemented")
	_, err = c.Restore(context.Background(), "sb", sandbox.RestoreOptions{})
	require.ErrorIs(t, err, errdefs.ErrNotImplemented)
}
