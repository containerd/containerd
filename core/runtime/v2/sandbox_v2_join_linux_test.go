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

package v2

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	sandboxapi "github.com/containerd/containerd/api/runtime/sandbox/v1"
	taskapi "github.com/containerd/containerd/api/runtime/task/v2"
	"github.com/containerd/containerd/v2/core/events/exchange"
	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/containerd/ttrpc"
	"github.com/containerd/typeurl/v2"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"
)

type sandboxJoinStore struct {
	sandbox.Store
	record sandbox.Sandbox
}

func (s *sandboxJoinStore) Get(context.Context, string) (sandbox.Sandbox, error) {
	return s.record, nil
}

type sandboxV2Service struct {
	taskapi.TTRPCTaskService
	sandboxapi.TTRPCSandboxService
	creates  atomic.Int32
	statusID string
}

func (s *sandboxV2Service) Create(context.Context, *taskapi.CreateTaskRequest) (*taskapi.CreateTaskResponse, error) {
	s.creates.Add(1)
	return &taskapi.CreateTaskResponse{Pid: 123}, nil
}
func (s *sandboxV2Service) SandboxStatus(context.Context, *sandboxapi.SandboxStatusRequest) (*sandboxapi.SandboxStatusResponse, error) {
	return &sandboxapi.SandboxStatusResponse{SandboxID: s.statusID, State: "SANDBOX_READY"}, nil
}

type sandboxV2Owner struct {
	ShimInstance
	id, namespace, address string
	client                 *ttrpc.Client
}

func (s *sandboxV2Owner) ID() string              { return s.id }
func (s *sandboxV2Owner) Namespace() string       { return s.namespace }
func (s *sandboxV2Owner) Endpoint() (string, int) { return s.address, 2 }
func (s *sandboxV2Owner) Client() any             { return s.client }

func TestTaskV2JoinsAuthoritativeSandboxOwner(t *testing.T) {
	for _, tc := range []struct {
		name                                                         string
		legacy, wrongEndpoint, wrongRuntime, wrongNamespace, wrongID bool
	}{
		{name: "native task v2 sandbox"},
		{name: "legacy task-only owner", legacy: true},
		{name: "unrelated endpoint", wrongEndpoint: true},
		{name: "different runtime", wrongRuntime: true},
		{name: "different namespace", wrongNamespace: true},
		{name: "different sandbox response", wrongID: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := namespaces.WithNamespace(t.Context(), "sandbox-v2")
			directory, err := os.MkdirTemp("", "sandbox-v2-")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(directory) })
			path := filepath.Join(directory, "shim.sock")
			listener, err := net.Listen("unix", path)
			require.NoError(t, err)
			server, err := ttrpc.NewServer()
			require.NoError(t, err)
			backend := &sandboxV2Service{statusID: "sandbox"}
			if tc.wrongID {
				backend.statusID = "unrelated"
			}
			taskapi.RegisterTTRPCTaskService(server, backend)
			if !tc.legacy {
				sandboxapi.RegisterTTRPCSandboxService(server, backend)
			}
			go func() { _ = server.Serve(ctx, listener) }()
			conn, err := net.Dial("unix", path)
			require.NoError(t, err)
			client := ttrpc.NewClient(conn)
			t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
			address := "ttrpc+unix://" + path
			owner := &sandboxV2Owner{id: "sandbox", namespace: "sandbox-v2", address: address, client: client}
			if tc.wrongNamespace {
				owner.namespace = "other"
			}
			selected := "/usr/bin/true"
			marker := filepath.Join(directory, "legacy-started")
			if tc.legacy {
				selected = filepath.Join(directory, "legacy-shim")
				require.NoError(t, os.WriteFile(selected, []byte("#!/bin/sh\nprintf invoked > '"+marker+"'\nexit 1\n"), 0700))
			}
			shims := &ShimManager{shims: runtime.NewNSMap[ShimInstance](), sandboxStore: &sandboxJoinStore{record: sandbox.Sandbox{ID: "sandbox", Sandboxer: "shim", Runtime: sandbox.RuntimeOpts{Name: selected}}}, events: exchange.NewExchange()}
			require.NoError(t, shims.shims.Add(ctx, owner))
			manager := &TaskManager{root: t.TempDir(), state: t.TempDir(), manager: shims, taskMounts: &taskMountController{manager: &fakeMountManager{}}}
			spec, err := typeurl.MarshalAny(&specs.Spec{})
			require.NoError(t, err)
			opts := runtime.CreateOpts{Runtime: selected, SandboxID: "sandbox", Address: address, Version: 2, Spec: spec}
			if tc.wrongEndpoint {
				opts.Address = "ttrpc+unix:///unrelated.sock"
			}
			if tc.wrongRuntime {
				opts.Runtime = "/usr/bin/false"
			}
			task, err := manager.Create(ctx, "task", opts)
			if tc.legacy {
				require.Error(t, err)
				_, statErr := os.Stat(marker)
				require.NoError(t, statErr, "legacy task-only shims must retain binary startup")
				require.Zero(t, backend.creates.Load())
				return
			}
			if tc.wrongEndpoint || tc.wrongRuntime || tc.wrongNamespace || tc.wrongID {
				require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
				require.Zero(t, backend.creates.Load())
				return
			}
			require.NoError(t, err)
			require.Equal(t, "task", task.ID())
			require.EqualValues(t, 1, backend.creates.Load(), "Create must use actual Task APIv2 on the existing sandbox connection")
			joined, err := shims.Get(ctx, "task")
			require.NoError(t, err)
			gotAddress, gotVersion := joined.Endpoint()
			require.Equal(t, address, gotAddress)
			require.Equal(t, 2, gotVersion)
		})
	}
}
