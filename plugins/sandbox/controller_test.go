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
	"testing"

	"github.com/containerd/errdefs"
	"github.com/containerd/ttrpc"
	"github.com/containerd/typeurl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/containerd/containerd/v2/core/events/exchange"
	v2 "github.com/containerd/containerd/v2/core/runtime/v2"
	"github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/pkg/namespaces"
)

// A failing create option ends Create before any shim is involved: the
// controller has no shim manager here, so getting past the options would panic.
func TestCreateOptionError(t *testing.T) {
	c := &controllerLocal{}
	err := c.Create(context.Background(), sandbox.Sandbox{ID: "sb"}, sandbox.WithRuntimePath("containerd-shim-example-v1"))
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
}

func TestStatusWithoutShim(t *testing.T) {
	// A sandbox whose shim is gone, or that this controller never started,
	// is reported as not found. The callers (CRI recovery, PodSandboxStatus)
	// map that to not ready.
	shims, err := v2.NewShimManager(&v2.ManagerConfig{Events: exchange.NewExchange()})
	require.NoError(t, err)
	c := &controllerLocal{shims: shims}

	_, err = c.Status(namespaces.WithNamespace(context.Background(), "test"), "no-such-sandbox", false)
	require.Error(t, err)
	assert.True(t, errdefs.IsNotFound(err), "got %v", err)
}

func TestShimError(t *testing.T) {
	err := shimError(ttrpc.ErrClosed)
	require.ErrorIs(t, err, errdefs.ErrNotFound, "the shim is gone")
	require.ErrorIs(t, err, ttrpc.ErrClosed)

	err = shimError(status.Error(codes.Unimplemented, "not supported"))
	require.ErrorIs(t, err, errdefs.ErrNotImplemented)
	require.NotErrorIs(t, err, errdefs.ErrNotFound)
}

func TestCheckpointRequest(t *testing.T) {
	req := checkpointRequest("sb", sandbox.CheckpointOptions{
		Path:        "/checkpoints/sb",
		Containers:  []sandbox.CheckpointContainer{{ID: "c1", Name: "app"}},
		Annotations: map[string]string{"key": "value"},
		Extensions:  map[string]typeurl.Any{"io.example.feature": &anypb.Any{TypeUrl: "feature"}},
		Stop:        true,
	})
	assert.Equal(t, "sb", req.GetSandboxID())
	assert.Equal(t, "/checkpoints/sb", req.GetPath())
	require.Len(t, req.GetContainers(), 1)
	assert.Equal(t, "c1", req.GetContainers()[0].GetID())
	assert.Equal(t, "app", req.GetContainers()[0].GetName())
	assert.Equal(t, map[string]string{"key": "value"}, req.GetAnnotations())
	assert.Equal(t, "feature", req.GetExtensions()["io.example.feature"].GetTypeUrl())
	assert.True(t, req.GetStop())

	// The sandbox keeps running unless the caller asks for a stop.
	assert.False(t, checkpointRequest("sb", sandbox.CheckpointOptions{}).GetStop())
}
