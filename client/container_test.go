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

package client

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	tasks "github.com/containerd/containerd/api/services/tasks/v1"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type taskCreateFailureClient struct {
	tasks.TasksClient
	creates int
}

func (c *taskCreateFailureClient) Create(context.Context, *tasks.CreateTaskRequest, ...grpc.CallOption) (*tasks.CreateTaskResponse, error) {
	c.creates++
	return nil, context.DeadlineExceeded
}

type taskCreateContainers struct{ containers.Store }

func (*taskCreateContainers) Get(_ context.Context, id string) (containers.Container, error) {
	return containers.Container{ID: id}, nil
}

type retainedTaskIO struct {
	path     string
	canceled bool
}

func (i *retainedTaskIO) Config() cio.Config { return cio.Config{Stdout: i.path} }
func (i *retainedTaskIO) Cancel()            { i.canceled = true }
func (i *retainedTaskIO) Wait()              {}
func (i *retainedTaskIO) Close() error {
	err := os.Remove(i.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func TestNewTaskKeepsOwnedRestoreIOUntilSettlement(t *testing.T) {
	for _, test := range []struct {
		name            string
		owned           bool
		failBeforeRPC   bool
		expectRetained  bool
		expectedCreates int
	}{
		{name: "ordinary transport failure", expectedCreates: 1},
		{name: "restore transport failure", owned: true, expectRetained: true, expectedCreates: 1},
		{name: "restore local option failure", owned: true, failBeforeRPC: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			tasks := new(taskCreateFailureClient)
			client, err := New("", WithServices(WithTaskClient(tasks), WithContainerStore(&taskCreateContainers{})))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			container, err := client.LoadContainer(t.Context(), "restored")
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "stdout")
			require.NoError(t, os.WriteFile(path, nil, 0600))
			io := &retainedTaskIO{path: path}
			t.Cleanup(func() { require.NoError(t, io.Close()) })
			ctx := t.Context()
			if test.owned {
				ctx = podoperation.With(ctx, podoperation.Restore, "operation")
			}
			var options []NewTaskOpts
			if test.failBeforeRPC {
				options = append(options, func(context.Context, *Client, *TaskInfo) error { return errors.New("invalid task options") })
			}
			_, err = container.NewTask(ctx, func(string) (cio.IO, error) { return io, nil }, options...)
			require.Error(t, err)
			require.Equal(t, test.expectedCreates, tasks.creates)
			if test.expectRetained {
				require.FileExists(t, path)
				require.False(t, io.canceled)
				require.NoError(t, os.WriteFile(path, []byte("native writer still owns stdout"), 0600))
				require.NoError(t, io.Close())
				require.NoFileExists(t, path)
			} else {
				require.NoFileExists(t, path)
				require.True(t, io.canceled)
			}
		})
	}
}
