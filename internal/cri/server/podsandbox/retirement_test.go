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

package podsandbox

import (
	"context"
	"errors"
	"testing"
	"time"

	eventtypes "github.com/containerd/containerd/api/events"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/internal/cri/server/podsandbox/types"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/protobuf"
	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/require"
)

type retirementContainer struct {
	containerd.Container
	task func() error
}

func (c retirementContainer) Task(context.Context, cio.Attach) (containerd.Task, error) {
	return nil, c.task()
}

func TestSandboxExitRetiresBeforeDeletingTaskAndPublishingExit(t *testing.T) {
	controller := newControllerService()
	sb := types.NewPodSandbox("sandbox", sandboxstore.Status{State: sandboxstore.StateReady})
	blocked := errors.New("native work still active")
	controller.SetPodOperationRetirer(func(context.Context, string) (bool, error) { return false, blocked })
	inspected := false
	sb.Container = retirementContainer{task: func() error { inspected = true; return errdefs.ErrNotFound }}
	event := &eventtypes.TaskExit{ExitStatus: 17, ExitedAt: protobuf.ToTimestamp(time.Now())}
	require.ErrorIs(t, controller.handleSandboxTaskExit(t.Context(), sb, event), blocked)
	require.False(t, inspected)
	require.Equal(t, sandboxstore.StateReady, sb.Status.Get().State)
	acknowledged := false
	controller.SetPodOperationRetirer(func(_ context.Context, id string) (bool, error) {
		require.Equal(t, sb.ID, id)
		acknowledged = true
		return false, nil
	})
	sb.Container = retirementContainer{task: func() error { require.True(t, acknowledged); return errdefs.ErrNotFound }}
	require.NoError(t, controller.handleSandboxTaskExit(t.Context(), sb, event))
	exit, err := sb.Wait(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint32(17), exit.ExitCode())
}

func TestOperationOwnedExitRetainsExactTaskUntilBackendCancellation(t *testing.T) {
	controller := newControllerService()
	sb := types.NewPodSandbox("restored", sandboxstore.Status{State: sandboxstore.StateReady})
	controller.SetPodOperationRetirer(func(_ context.Context, id string) (bool, error) {
		require.Equal(t, sb.ID, id)
		return true, nil
	})
	sb.Container = retirementContainer{task: func() error {
		t.Fatal("operation-owned native SDK was disposed before destructive acknowledgement")
		return errdefs.ErrNotFound
	}}
	event := &eventtypes.TaskExit{ExitStatus: 23, ExitedAt: protobuf.ToTimestamp(time.Now())}
	require.NoError(t, controller.handleSandboxTaskExit(t.Context(), sb, event))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	exit, err := sb.Wait(ctx)
	require.NoError(t, err)
	require.Equal(t, uint32(23), exit.ExitCode(), "retaining the SDK must not withhold actual exit publication")
}
