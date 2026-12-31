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

package clienttest

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/containerd/containerd/api/services/tasks/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/api/types/task"
)

const checkpointWaitTimeout = 5 * time.Second

type taskCheckpointContainers struct {
	containers.Store
}

func (taskCheckpointContainers) Get(context.Context, string) (containers.Container, error) {
	return containers.Container{ID: "source", Runtime: containers.RuntimeInfo{Name: "io.containerd.kata.v2"}}, nil
}

type taskCheckpointImages struct {
	images.Store
	created []images.Image
}

func (s *taskCheckpointImages) Create(_ context.Context, image images.Image) (images.Image, error) {
	s.created = append(s.created, image)
	return image, nil
}

type taskCheckpointTasks struct {
	tasks.TasksClient
	descriptors []*types.Descriptor
	state       string
}

func (s *taskCheckpointTasks) Get(_ context.Context, req *tasks.GetRequest, _ ...grpc.CallOption) (*tasks.GetResponse, error) {
	return &tasks.GetResponse{Process: &task.Process{ID: req.GetContainerID(), Status: task.Status_PAUSED}}, nil
}

func (s *taskCheckpointTasks) Checkpoint(_ context.Context, request *tasks.CheckpointTaskRequest, _ ...grpc.CallOption) (*tasks.CheckpointTaskResponse, error) {
	s.state = request.CriuState
	return &tasks.CheckpointTaskResponse{Descriptors: s.descriptors}, nil
}

type taskCheckpointContinuation struct {
	tasks.TasksClient
	status        task.Status
	pauseErr      error
	checkpoint    func(context.Context) error
	resumeErr     error
	resumeContext context.Context
	resumeCalls   int
}

func (s *taskCheckpointContinuation) Get(_ context.Context, req *tasks.GetRequest, _ ...grpc.CallOption) (*tasks.GetResponse, error) {
	return &tasks.GetResponse{Process: &task.Process{ID: req.GetContainerID(), Status: s.status}}, nil
}

func (s *taskCheckpointContinuation) Pause(ctx context.Context, _ *tasks.PauseTaskRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.pauseErr != nil {
		return nil, errgrpc.ToGRPC(s.pauseErr)
	}
	s.status = task.Status_PAUSED
	return &emptypb.Empty{}, nil
}

func (s *taskCheckpointContinuation) Checkpoint(ctx context.Context, _ *tasks.CheckpointTaskRequest, _ ...grpc.CallOption) (*tasks.CheckpointTaskResponse, error) {
	if s.checkpoint != nil {
		if err := s.checkpoint(ctx); err != nil {
			return nil, err
		}
	}
	return &tasks.CheckpointTaskResponse{}, nil
}

func (s *taskCheckpointContinuation) Resume(ctx context.Context, _ *tasks.ResumeTaskRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	s.resumeCalls++
	s.resumeContext = ctx
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.resumeErr != nil {
		return nil, errgrpc.ToGRPC(s.resumeErr)
	}
	s.status = task.Status_RUNNING
	return &emptypb.Empty{}, nil
}

func loadCheckpointTask(t *testing.T, ctx context.Context, c *client.Client) client.Task {
	t.Helper()
	container, err := c.LoadContainer(ctx, "source")
	require.NoError(t, err)
	task, err := container.Task(ctx, nil)
	require.NoError(t, err)
	return task
}

func TestTaskCheckpointResumesAfterCancellation(t *testing.T) {
	for _, cancellation := range []string{"cancel", "deadline"} {
		t.Run(cancellation, func(t *testing.T) {
			ctx := namespaces.WithNamespace(context.Background(), "checkpoint-test")
			ctx = leases.WithLease(ctx, "test-existing-lease")
			service := &taskCheckpointContinuation{status: task.Status_RUNNING}
			c, err := client.New("", client.WithServices(client.WithContainerStore(taskCheckpointContainers{}), client.WithTaskClient(service)))
			require.NoError(t, err)
			defer c.Close()
			checkpointTask := loadCheckpointTask(t, ctx, c)

			var cancel context.CancelFunc
			if cancellation == "deadline" {
				ctx, cancel = context.WithTimeout(ctx, checkpointWaitTimeout)
			} else {
				ctx, cancel = context.WithCancel(ctx)
			}
			defer cancel()
			service.checkpoint = func(ctx context.Context) error {
				if cancellation == "cancel" {
					cancel()
				}
				<-ctx.Done()
				return errgrpc.ToGRPC(ctx.Err())
			}
			image, err := checkpointTask.Checkpoint(ctx)
			require.ErrorIs(t, err, ctx.Err())
			require.Nil(t, image)
			require.Equal(t, task.Status_RUNNING, service.status, "checkpoint cancellation must not strand a running source task paused")
			require.Equal(t, 1, service.resumeCalls)
			namespace, ok := namespaces.Namespace(service.resumeContext)
			require.True(t, ok)
			require.Equal(t, "checkpoint-test", namespace)
			deadline, ok := service.resumeContext.Deadline()
			require.True(t, ok, "resume cleanup must be bounded")
			require.True(t, deadline.After(time.Now()))
		})
	}
}

func TestTaskCheckpointReportsResumeFailure(t *testing.T) {
	for _, checkpointFails := range []bool{false, true} {
		t.Run(map[bool]string{false: "checkpoint-succeeded", true: "checkpoint-failed"}[checkpointFails], func(t *testing.T) {
			checkpointErr := errdefs.ErrUnavailable
			resumeErr := errdefs.ErrPermissionDenied
			service := &taskCheckpointContinuation{status: task.Status_RUNNING, resumeErr: resumeErr}
			if checkpointFails {
				service.checkpoint = func(context.Context) error { return errgrpc.ToGRPC(checkpointErr) }
			}
			store, err := local.NewStore(t.TempDir())
			require.NoError(t, err)
			c, err := client.New("", client.WithServices(client.WithContainerStore(taskCheckpointContainers{}), client.WithTaskClient(service),
				client.WithContentStore(store), client.WithImageStore(&taskCheckpointImages{})))
			require.NoError(t, err)
			defer c.Close()
			ctx := leases.WithLease(context.Background(), "test-existing-lease")
			_, err = loadCheckpointTask(t, ctx, c).Checkpoint(ctx)
			require.ErrorIs(t, err, resumeErr, "checkpoint must not silently report success when source resume fails")
			if checkpointFails {
				require.ErrorIs(t, err, checkpointErr, "the checkpoint failure must remain discoverable")
			}
			require.Equal(t, 1, service.resumeCalls)
		})
	}
}

func TestTaskCheckpointPreservesPreexistingPause(t *testing.T) {
	checkpointErr := errdefs.ErrUnavailable
	service := &taskCheckpointContinuation{status: task.Status_PAUSED,
		checkpoint: func(context.Context) error { return errgrpc.ToGRPC(checkpointErr) }}
	c, err := client.New("", client.WithServices(client.WithContainerStore(taskCheckpointContainers{}), client.WithTaskClient(service)))
	require.NoError(t, err)
	defer c.Close()
	ctx := leases.WithLease(context.Background(), "test-existing-lease")
	_, err = loadCheckpointTask(t, ctx, c).Checkpoint(ctx)
	require.ErrorIs(t, err, checkpointErr)
	require.Zero(t, service.resumeCalls)
	require.Equal(t, task.Status_PAUSED, service.status)
}

func TestTaskCheckpointDoesNotResumeAfterPauseFailure(t *testing.T) {
	pauseErr := errdefs.ErrUnavailable
	service := &taskCheckpointContinuation{status: task.Status_RUNNING, pauseErr: pauseErr}
	c, err := client.New("", client.WithServices(client.WithContainerStore(taskCheckpointContainers{}), client.WithTaskClient(service)))
	require.NoError(t, err)
	defer c.Close()
	ctx := leases.WithLease(context.Background(), "test-existing-lease")
	_, err = loadCheckpointTask(t, ctx, c).Checkpoint(ctx)
	require.ErrorIs(t, err, pauseErr)
	require.Zero(t, service.resumeCalls)
	require.Equal(t, task.Status_RUNNING, service.status)
}

func TestTaskCheckpointPackagesDefaultAndFirstState(t *testing.T) {
	for _, state := range []string{"", "FIRST_CKPT", "INC_CKPT", "LAST_CKPT"} {
		t.Run("state="+state, func(t *testing.T) {
			ctx := leases.WithLease(context.Background(), "test-existing-lease")
			store, err := local.NewStore(t.TempDir())
			require.NoError(t, err)
			archive := []byte("checkpoint-task-archive")
			config := []byte("checkpoint-task-config")
			archiveDigest, configDigest := digest.FromBytes(archive), digest.FromBytes(config)
			taskService := &taskCheckpointTasks{descriptors: []*types.Descriptor{
				{MediaType: images.MediaTypeContainerd1Checkpoint, Digest: archiveDigest.String(), Size: int64(len(archive))},
				{MediaType: images.MediaTypeContainerd1CheckpointConfig, Digest: configDigest.String(), Size: int64(len(config))},
			}}
			imageService := &taskCheckpointImages{}
			c, err := client.New("", client.WithServices(client.WithContainerStore(taskCheckpointContainers{}), client.WithTaskClient(taskService), client.WithContentStore(store), client.WithImageStore(imageService)))
			require.NoError(t, err)
			defer c.Close()
			image, err := loadCheckpointTask(t, ctx, c).Checkpoint(ctx, func(info *client.CheckpointTaskInfo) error {
				info.CritState = state
				info.Name = "test-checkpoint"
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, state, taskService.state)
			if state == "INC_CKPT" || state == "LAST_CKPT" {
				require.Empty(t, imageService.created)
				return
			}
			require.Len(t, imageService.created, 1, "default and first checkpoint must publish the returned descriptors")
			require.Equal(t, "test-checkpoint", image.Name())
			raw, err := content.ReadBlob(ctx, store, image.Target())
			require.NoError(t, err)
			var index ocispec.Index
			require.NoError(t, json.Unmarshal(raw, &index))
			const ociSchemaVersion = 2
			require.Equal(t, ociSchemaVersion, index.SchemaVersion)
			const expectedManifests = 2
			require.Len(t, index.Manifests, expectedManifests)
			require.Equal(t, archiveDigest, index.Manifests[0].Digest)
			require.Equal(t, images.MediaTypeContainerd1Checkpoint, index.Manifests[0].MediaType)
			require.Equal(t, configDigest, index.Manifests[1].Digest)
			require.Equal(t, images.MediaTypeContainerd1CheckpointConfig, index.Manifests[1].MediaType)
		})
	}
}
