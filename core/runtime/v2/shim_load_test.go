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
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/emptypb"

	apitask "github.com/containerd/containerd/api/runtime/task/v3"
	tasktypes "github.com/containerd/containerd/api/types/task"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/events/exchange"
	runtimeapi "github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/pkg/namespaces"
)

type fakeContainerStore struct {
	containers.Store
	runtime string
}

func (s fakeContainerStore) Get(context.Context, string) (containers.Container, error) {
	if s.runtime == "" {
		return containers.Container{}, errdefs.ErrNotFound
	}
	return containers.Container{Runtime: containers.RuntimeInfo{Name: s.runtime}}, nil
}

type fakeSandboxStore struct {
	sandbox.Store
	runtime string
}

func (s fakeSandboxStore) Get(context.Context, string) (sandbox.Sandbox, error) {
	if s.runtime == "" {
		return sandbox.Sandbox{}, errdefs.ErrNotFound
	}
	return sandbox.Sandbox{Runtime: sandbox.RuntimeOpts{Name: s.runtime}}, nil
}

func TestShouldCleanupShim(t *testing.T) {
	otherErr := errors.New("some other error")

	testCases := []struct {
		Name     string
		SgetErr  error
		PidErr   error
		PInfo    []runtimeapi.ProcessInfo
		Expected bool
	}{
		{
			Name:     "sandbox found",
			SgetErr:  nil,
			PidErr:   nil,
			PInfo:    nil,
			Expected: false,
		},
		{
			Name:     "sandbox lookup fails with unrelated error",
			SgetErr:  otherErr,
			PidErr:   nil,
			PInfo:    nil,
			Expected: false,
		},
		{
			Name:     "not a sandbox, no pids running",
			SgetErr:  errdefs.ErrNotFound,
			PidErr:   nil,
			PInfo:    []runtimeapi.ProcessInfo{},
			Expected: true,
		},
		{
			Name:     "not a sandbox, pids still running",
			SgetErr:  errdefs.ErrNotFound,
			PidErr:   nil,
			PInfo:    []runtimeapi.ProcessInfo{{Pid: 1234}},
			Expected: false,
		},
		{
			Name:     "not a sandbox, pids lookup returns not found",
			SgetErr:  errdefs.ErrNotFound,
			PidErr:   errdefs.ErrNotFound,
			PInfo:    nil,
			Expected: true,
		},
		{
			Name:     "not a sandbox, pids lookup fails with other error",
			SgetErr:  errdefs.ErrNotFound,
			PidErr:   otherErr,
			PInfo:    nil,
			Expected: false,
		},
		{
			// Not answering in time is not proof of a dead shim.
			Name:     "not a sandbox, pids lookup times out",
			SgetErr:  errdefs.ErrNotFound,
			PidErr:   context.DeadlineExceeded,
			PInfo:    nil,
			Expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Name, func(t *testing.T) {
			require.Equal(t, tc.Expected, shouldCleanupShim(tc.SgetErr, tc.PidErr, tc.PInfo))
		})
	}
}

func TestShimTaskAlive(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state runtimeapi.State
		err   error
		want  bool
	}{
		// A failure to query state, other than NotFound, is not evidence that
		// the task is dead: keep the shim registered.
		{name: "state query not found", err: errdefs.ErrNotFound, want: false},
		{name: "state query fails transiently", err: errors.New("transient"), want: true},
		{name: "state query times out", err: context.DeadlineExceeded, want: true},
		{name: "created", state: runtimeapi.State{Status: runtimeapi.CreatedStatus}, want: true},
		{name: "running", state: runtimeapi.State{Status: runtimeapi.RunningStatus}, want: true},
		{name: "pausing", state: runtimeapi.State{Status: runtimeapi.PausingStatus}, want: true},
		{name: "paused", state: runtimeapi.State{Status: runtimeapi.PausedStatus}, want: true},
		{name: "stopped", state: runtimeapi.State{Status: runtimeapi.StoppedStatus}, want: false},
		{name: "deleted", state: runtimeapi.State{Status: runtimeapi.DeletedStatus}, want: false},
		// The recorded pid is not a liveness signal: a task whose init has
		// exited but whose execs are still running is reported as running.
		{name: "running without pid", state: runtimeapi.State{Status: runtimeapi.RunningStatus}, want: true},
		// An unrecognized status is not evidence of death.
		{name: "unrecognized status", state: runtimeapi.State{}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, shimTaskAlive(tc.state, tc.err))
		})
	}
}

// fakeShimInstance is a ShimInstance and taskDeleteState backed by no real
// process, used to drive reapOrRegister without a live shim connection.
type fakeShimInstance struct {
	id   string
	exit *runtimeapi.Exit
}

func (f *fakeShimInstance) ID() string                                   { return f.id }
func (f *fakeShimInstance) Namespace() string                            { return "test" }
func (f *fakeShimInstance) Bundle() string                               { return "" }
func (f *fakeShimInstance) WorkDir() string                              { return "" }
func (f *fakeShimInstance) Client() any                                  { return nil }
func (f *fakeShimInstance) Endpoint() (string, int)                      { return "", 0 }
func (f *fakeShimInstance) Close() error                                 { return nil }
func (f *fakeShimInstance) Delete(context.Context) error                 { return nil }
func (f *fakeShimInstance) recordTaskDeleteResult(exit *runtimeapi.Exit) { f.exit = exit }
func (f *fakeShimInstance) taskDeleteResult() *runtimeapi.Exit           { return f.exit }

// fakeTaskServiceClient answers only the RPCs reapOrRegister's two paths
// make: Pids/State to decide, Delete/Shutdown to reap. Embedding a nil
// TaskServiceClient keeps it satisfying the interface without implementing
// the rest, which these paths never call.
type fakeTaskServiceClient struct {
	TaskServiceClient

	pInfo []*tasktypes.ProcessInfo

	state    tasktypes.Status
	stateErr error

	deleteCalled bool
}

func (f *fakeTaskServiceClient) Pids(context.Context, *apitask.PidsRequest) (*apitask.PidsResponse, error) {
	return &apitask.PidsResponse{Processes: f.pInfo}, nil
}

func (f *fakeTaskServiceClient) State(context.Context, *apitask.StateRequest) (*apitask.StateResponse, error) {
	if f.stateErr != nil {
		return nil, f.stateErr
	}
	return &apitask.StateResponse{Status: f.state}, nil
}

func (f *fakeTaskServiceClient) Delete(context.Context, *apitask.DeleteRequest) (*apitask.DeleteResponse, error) {
	f.deleteCalled = true
	return &apitask.DeleteResponse{}, nil
}

func (f *fakeTaskServiceClient) Shutdown(context.Context, *apitask.ShutdownRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

// TestReapOrRegister is a regression test for the loadShim guard itself: it
// exercises shouldCleanupShim and shimAlive wired together exactly as
// loadShim calls them, not just in isolation, so a future change that only
// looks right in each function alone cannot silently break the branch that
// decides between reaping a shim and keeping it registered.
func TestReapOrRegister(t *testing.T) {
	for _, tc := range []struct {
		name           string
		sgetErr        error
		pInfo          []*tasktypes.ProcessInfo
		state          tasktypes.Status
		stateErr       error
		wantRegistered bool
		wantDeleted    bool
	}{
		{
			// The bug this change fixes: cgroup pids are empty but the task
			// is still running, so the shim must not be reaped.
			name:           "running shim with empty cgroup stays registered",
			sgetErr:        errdefs.ErrNotFound,
			pInfo:          nil,
			state:          tasktypes.Status_RUNNING,
			wantRegistered: true,
			wantDeleted:    false,
		},
		{
			name:           "stopped shim with empty cgroup is still reaped",
			sgetErr:        errdefs.ErrNotFound,
			pInfo:          nil,
			state:          tasktypes.Status_STOPPED,
			wantRegistered: false,
			wantDeleted:    true,
		},
		{
			name:    "task not found is still reaped",
			sgetErr: errdefs.ErrNotFound,
			pInfo:   nil,
			// The shim's State RPC reports NotFound the same way a real shim
			// would: as a grpc/ttrpc status, not a bare sentinel error.
			stateErr:       errgrpc.ToGRPC(errdefs.ErrNotFound),
			wantRegistered: false,
			wantDeleted:    true,
		},
		{
			name:           "sandbox shim with empty cgroup is never reaped",
			sgetErr:        nil,
			pInfo:          nil,
			state:          tasktypes.Status_RUNNING,
			wantRegistered: true,
			wantDeleted:    false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := namespaces.WithNamespace(context.Background(), "test")
			fakeShim := &fakeShimInstance{id: "id"}
			fakeTask := &fakeTaskServiceClient{pInfo: tc.pInfo, state: tc.state, stateErr: tc.stateErr}
			shim := &shimTask{ShimInstance: fakeShim, task: fakeTask}

			m := &ShimManager{shims: runtimeapi.NewNSMap[ShimInstance]()}
			require.NoError(t, m.reapOrRegister(ctx, "id", shim, tc.sgetErr))

			_, err := m.shims.Get(ctx, "id")
			require.Equal(t, tc.wantRegistered, err == nil)
			require.Equal(t, tc.wantDeleted, fakeTask.deleteCalled)
		})
	}
}

func TestLoadShimKeepsBundleWhenBinaryMissing(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses the unix shim log")
	}
	ctx := namespaces.WithNamespace(context.Background(), "test")
	path := t.TempDir()
	gone := filepath.Join(t.TempDir(), "gone", "containerd-shim-runc-v2")
	require.NoError(t, os.WriteFile(filepath.Join(path, "shim-binary-path"), []byte(gone), 0o600))

	sock := filepath.Join(path, "missing.sock")
	require.NoError(t, os.WriteFile(filepath.Join(path, "address"), []byte("unix://"+sock), 0o600))

	m := &ShimManager{
		containers:   fakeContainerStore{},
		sandboxStore: fakeSandboxStore{},
		shims:        runtimeapi.NewNSMap[ShimInstance](),
		events:       exchange.NewExchange(),
	}
	// It gets as far as connecting, which fails for lack of a shim.
	require.ErrorContains(t, m.loadShim(ctx, path), "unable to make connection")
	require.DirExists(t, path)
}

func TestResolveLoadRuntime(t *testing.T) {
	ctx := namespaces.WithNamespace(context.Background(), "test")
	newBinary := func() string {
		p := filepath.Join(t.TempDir(), "containerd-shim-test")
		require.NoError(t, os.WriteFile(p, nil, 0o700))
		return p
	}
	recorded, fromContainer, fromSandbox := newBinary(), newBinary(), newBinary()
	gone := filepath.Join(t.TempDir(), "gone", "containerd-shim-test")

	for _, tc := range []struct {
		name      string
		recorded  string
		container string
		sandbox   string
		want      string
	}{
		{name: "recorded path exists", recorded: recorded, container: fromContainer, want: recorded},
		{name: "container name", recorded: gone, container: fromContainer, want: fromContainer},
		{name: "sandbox name", recorded: gone, sandbox: fromSandbox, want: fromSandbox},
		{name: "container before sandbox", recorded: gone, container: fromContainer, sandbox: fromSandbox, want: fromContainer},
		{name: "no metadata", recorded: gone, want: gone},
		{name: "name cannot be resolved", recorded: gone, container: gone + "2", want: gone},
		{name: "name equals recorded", recorded: gone, container: gone, want: gone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &ShimManager{
				containers:   fakeContainerStore{runtime: tc.container},
				sandboxStore: fakeSandboxStore{runtime: tc.sandbox},
			}
			require.Equal(t, tc.want, m.resolveLoadRuntime(ctx, "id", tc.recorded))
		})
	}
}
