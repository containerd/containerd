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

package tasks

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	api "github.com/containerd/containerd/api/services/tasks/v1"
	"github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/containerd/v2/pkg/protobuf/types"
	"github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/containerd/v2/plugins"
	"github.com/containerd/typeurl/v2"
	"github.com/stretchr/testify/require"
)

type checkpointContainerStore struct{ containers.Store }

func (checkpointContainerStore) Get(context.Context, string) (containers.Container, error) {
	return containers.Container{ID: "container", Runtime: containers.RuntimeInfo{Name: plugins.RuntimeRuncV2}}, nil
}

type checkpointRuntime struct {
	runtime.PlatformRuntime
	task runtime.Task
}

func (r checkpointRuntime) Get(context.Context, string) (runtime.Task, error) { return r.task, nil }

type unfinishedCheckpointTask struct {
	runtime.Task
	path   string
	resume chan struct{}
	done   chan error
}

func (t *unfinishedCheckpointTask) Checkpoint(_ context.Context, path string, _ *types.Any) error {
	t.path = path
	go func() {
		<-t.resume
		t.done <- os.WriteFile(filepath.Join(path, "late-image"), []byte("native writer"), 0600)
	}()
	return context.Canceled
}

func TestCanceledCheckpointRetainsNativeWriterDirectory(t *testing.T) {
	work := t.TempDir()
	options, err := typeurl.MarshalAnyToProto(&options.CheckpointOptions{WorkPath: work})
	require.NoError(t, err)
	task := &unfinishedCheckpointTask{resume: make(chan struct{}), done: make(chan error, 1)}
	local := &local{containers: checkpointContainerStore{}, v2Runtime: checkpointRuntime{task: task}}
	ctx := podoperation.With(t.Context(), podoperation.Checkpoint, "capture")
	_, err = local.Checkpoint(ctx, &api.CheckpointTaskRequest{ContainerID: "container", Options: options})
	require.Error(t, err)
	// Always release the simulated native writer, including on assertion failure.
	close(task.resume)
	writeErr := <-task.done
	require.NoError(t, writeErr, "transport cancellation cannot unlink a surviving native writer's directory")
	require.Equal(t, work, filepath.Dir(task.path), "the existing recovery marker must own native image data")
	require.FileExists(t, filepath.Join(task.path, "late-image"))
}
