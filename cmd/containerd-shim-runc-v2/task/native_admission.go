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

package task

import (
	"context"

	taskapi "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/v2/pkg/protobuf/types"
	"github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/errdefs/pkg/errgrpc"
)

func (s *service) runNativeMutation(ctx context.Context, fn func(context.Context) error) error {
	if s.podGate == nil {
		return fn(ctx)
	}
	_, owned, err := podoperation.FromContext(ctx)
	if err != nil {
		return errgrpc.ToGRPC(err)
	}
	if owned {
		if err := s.podGate.Arm(); err != nil {
			return errgrpc.ToGRPC(err)
		}
	}
	return errgrpc.ToGRPC(s.podGate.Run(ctx, fn))
}

func (s *service) Create(ctx context.Context, r *taskapi.CreateTaskRequest) (response *taskapi.CreateTaskResponse, retErr error) {
	retErr = s.runNativeMutation(ctx, func(ctx context.Context) error {
		var err error
		response, err = s.createForPodOperation(ctx, r)
		return err
	})
	return response, retErr
}

func (s *service) Start(ctx context.Context, r *taskapi.StartRequest) (response *taskapi.StartResponse, retErr error) {
	retErr = s.runNativeMutation(ctx, func(ctx context.Context) error {
		var err error
		response, err = s.startForPodOperation(ctx, r)
		return err
	})
	return response, retErr
}

func (s *service) Checkpoint(ctx context.Context, r *taskapi.CheckpointTaskRequest) (response *types.Empty, retErr error) {
	retErr = s.runNativeMutation(ctx, func(ctx context.Context) error {
		var err error
		response, err = s.checkpointForPodOperation(ctx, r)
		return err
	})
	return response, retErr
}

func (s *service) Pause(ctx context.Context, r *taskapi.PauseRequest) (response *types.Empty, retErr error) {
	retErr = s.runNativeMutation(ctx, func(ctx context.Context) error {
		var err error
		response, err = s.pauseForPodOperation(ctx, r)
		return err
	})
	return response, retErr
}

func (s *service) Resume(ctx context.Context, r *taskapi.ResumeRequest) (response *types.Empty, retErr error) {
	retErr = s.runNativeMutation(ctx, func(ctx context.Context) error {
		var err error
		response, err = s.resumeForPodOperation(ctx, r)
		return err
	})
	return response, retErr
}

func (s *service) Exec(ctx context.Context, r *taskapi.ExecProcessRequest) (response *types.Empty, retErr error) {
	retErr = s.runNativeMutation(ctx, func(ctx context.Context) error { var err error; response, err = s.exec(ctx, r); return err })
	return response, retErr
}

func (s *service) Update(ctx context.Context, r *taskapi.UpdateTaskRequest) (response *types.Empty, retErr error) {
	retErr = s.runNativeMutation(ctx, func(ctx context.Context) error { var err error; response, err = s.updateForNative(ctx, r); return err })
	return response, retErr
}
