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
	"errors"
	"fmt"

	operationapi "github.com/containerd/containerd/api/runtime/podoperation/v1"
	taskapi "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/protobuf/types"
	"github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"golang.org/x/sys/unix"
)

func (s *service) lockPodPause(ctx context.Context) (func(), error) {
	s.podPauseMu.Lock()
	if s.podPauseGate == nil {
		s.podPauseGate = make(chan struct{}, 1)
	}
	gate := s.podPauseGate
	s.podPauseMu.Unlock()
	select {
	case gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-gate
			return nil, err
		}
		return func() { <-gate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *service) beginPodOperation(ctx context.Context, target, step string) (context.Context, func(error) error, error) {
	operation, ok, err := podoperation.FromContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	owner, owned := podoperation.Operation{}, false
	if s.podOperations != nil {
		owner, owned = s.podOperations.Owner(target)
	}
	if !ok {
		if owned && (step == "create" || step == "start") {
			return nil, nil, fmt.Errorf("restored container requires its Pod operation identity: %w", errdefs.ErrFailedPrecondition)
		}
		return ctx, func(error) error { return nil }, nil
	}
	if s.podOperations == nil {
		return nil, nil, errdefs.ErrNotImplemented
	}
	if ((step == "checkpoint" || step == "pause" || step == "resume") && operation.Kind != podoperation.Checkpoint) || ((step == "create" || step == "start") && operation.Kind != podoperation.Restore) {
		return nil, nil, fmt.Errorf("pod operation kind does not match task action: %w", errdefs.ErrInvalidArgument)
	}
	if owned && operation.Kind == podoperation.Restore && owner != operation {
		return nil, nil, fmt.Errorf("container belongs to another Pod restore operation: %w", errdefs.ErrFailedPrecondition)
	}
	if step == "start" && !owned {
		return nil, nil, fmt.Errorf("pod restore task has no prepared operation binding: %w", errdefs.ErrFailedPrecondition)
	}
	return s.podOperations.Begin(ctx, operation, target, step)
}

func (s *service) createForPodOperation(ctx context.Context, r *taskapi.CreateTaskRequest) (_ *taskapi.CreateTaskResponse, retErr error) {
	ctx, finish, err := s.beginPodOperation(ctx, r.ID, "create")
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	completed := false
	defer finishPodNativeScope(ctx, finish, &retErr, &completed)
	response, callErr := s.create(ctx, r)
	completed = true
	return response, callErr
}

func (s *service) startForPodOperation(ctx context.Context, r *taskapi.StartRequest) (_ *taskapi.StartResponse, retErr error) {
	if r.ExecID != "" {
		return s.start(ctx, r)
	}
	ctx, finish, err := s.beginPodOperation(ctx, r.ID, "start")
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	completed := false
	defer finishPodNativeScope(ctx, finish, &retErr, &completed)
	response, callErr := s.start(ctx, r)
	completed = true
	return response, callErr
}

func (s *service) checkpointForPodOperation(ctx context.Context, r *taskapi.CheckpointTaskRequest) (_ *types.Empty, retErr error) {
	ctx, finish, err := s.beginPodOperation(ctx, r.ID, "checkpoint")
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	completed := false
	defer finishPodNativeScope(ctx, finish, &retErr, &completed)
	response, callErr := s.checkpoint(ctx, r)
	completed = true
	return response, callErr
}

func (s *service) pauseForPodOperation(ctx context.Context, r *taskapi.PauseRequest) (_ *types.Empty, retErr error) {
	unlock, err := s.lockPodPause(ctx)
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	defer unlock()
	ctx, finish, err := s.beginPodOperation(ctx, r.ID, "pause")
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	completed := false
	defer finishPodNativeScope(ctx, finish, &retErr, &completed)
	response, callErr := s.pause(ctx, r)
	completed = true
	return response, callErr
}

func (s *service) resumeForPodOperation(ctx context.Context, r *taskapi.ResumeRequest) (_ *types.Empty, retErr error) {
	unlock, err := s.lockPodPause(ctx)
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	defer unlock()
	ctx, finish, err := s.beginPodOperation(ctx, r.ID, "resume")
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	completed := false
	defer finishPodNativeScope(ctx, finish, &retErr, &completed)
	if s.podOperations != nil {
		release, err := s.podOperations.BeginPauseRelease(r.ID)
		if err != nil {
			completed = true
			return nil, errgrpc.ToGRPC(err)
		}
		defer finishPodNativeScope(ctx, release, &retErr, &completed)
	}
	response, callErr := s.resume(ctx, r)
	completed = true
	return response, callErr
}

func (s *service) Delete(ctx context.Context, r *taskapi.DeleteRequest) (_ *taskapi.DeleteResponse, retErr error) {
	if r.ExecID != "" {
		return s.deleteTask(ctx, r)
	}
	operation, identified, err := podoperation.FromContext(ctx)
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	if s.podOperations != nil {
		if !identified {
			operation, identified = s.podOperations.Owner(r.ID)
		}
		if identified && operation.Kind == podoperation.Restore {
			// A lost Create reply can arrive after CRI begins removing this
			// container. Fence its identity before deleting its bundle.
			if err := s.podOperations.RetireTargetAndWait(ctx, operation, r.ID); err != nil {
				return nil, errgrpc.ToGRPC(err)
			}
		}
	}
	unlock, err := s.lockPodPause(ctx)
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	defer unlock()
	completed := false
	if s.podOperations != nil {
		release, err := s.podOperations.BeginPauseRelease(r.ID)
		if err != nil {
			completed = true
			return nil, errgrpc.ToGRPC(err)
		}
		defer finishPodNativeScope(ctx, release, &retErr, &completed)
	}
	response, callErr := s.deleteTask(ctx, r)
	completed = true
	return response, callErr
}

type podOperationService struct{ service *service }

func (s *podOperationService) Cancel(ctx context.Context, r *operationapi.OperationRequest) (*types.Empty, error) {
	return s.finish(ctx, r, true)
}

func (s *podOperationService) Quiesce(ctx context.Context, r *operationapi.OperationRequest) (*types.Empty, error) {
	return s.finish(ctx, r, false)
}

func (s *podOperationService) finish(ctx context.Context, r *operationapi.OperationRequest, remove bool) (*types.Empty, error) {
	s.service.podCancelMu.Lock()
	if s.service.podCancelGate == nil {
		s.service.podCancelGate = make(chan struct{}, 1)
	}
	gate := s.service.podCancelGate
	s.service.podCancelMu.Unlock()
	select {
	case gate <- struct{}{}:
		defer func() { <-gate }()
	case <-ctx.Done():
		return nil, errgrpc.ToGRPC(ctx.Err())
	}
	if err := ctx.Err(); err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	if _, err := namespaces.NamespaceRequired(ctx); err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	if s.service.podOperations == nil {
		return nil, errgrpc.ToGRPC(errdefs.ErrNotImplemented)
	}
	operation := podoperation.Operation{Kind: r.GetKind(), ID: r.GetOperationID()}
	if err := operation.Validate(); err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	if !remove {
		if s.service.podGate == nil {
			return nil, errgrpc.ToGRPC(errdefs.ErrNotImplemented)
		}
		if err := s.service.podGate.FenceAndWait(ctx); err != nil {
			return nil, errgrpc.ToGRPC(err)
		}
	}
	targets, err := s.service.podOperations.FenceAndWait(ctx, operation)
	if err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	if operation.Kind == podoperation.Checkpoint {
		unlock, err := s.service.lockPodPause(ctx)
		if err != nil {
			return nil, errgrpc.ToGRPC(err)
		}
		defer unlock()
		for _, id := range s.service.podOperations.PausedTargets(operation) {
			container, err := s.service.getContainer(id)
			if err != nil {
				return nil, err
			}
			p, err := container.Process("")
			if err != nil {
				return nil, errgrpc.ToGRPC(err)
			}
			state, err := p.Status(ctx)
			if err != nil {
				return nil, errgrpc.ToGRPC(err)
			}
			release, releaseErr := s.service.podOperations.BeginPauseRelease(id)
			if releaseErr != nil {
				return nil, errgrpc.ToGRPC(releaseErr)
			}
			if state == "paused" {
				_, resumeErr := s.service.resume(ctx, &taskapi.ResumeRequest{ID: id})
				releaseErr = release(resumeErr)
				if resumeErr != nil || releaseErr != nil {
					return nil, errors.Join(resumeErr, releaseErr)
				}
			} else if state != "running" && state != "stopped" {
				_ = release(errdefs.ErrFailedPrecondition)
				return nil, errgrpc.ToGRPCf(errdefs.ErrFailedPrecondition, "source container %q has unresolved state %q", id, state)
			} else if err := release(nil); err != nil {
				return nil, errgrpc.ToGRPC(err)
			}
		}
	}
	if remove && operation.Kind == podoperation.Restore {
		for _, id := range targets {
			container, err := s.service.getContainer(id)
			if errdefs.IsNotFound(errgrpc.ToNative(err)) {
				continue
			}
			if err != nil {
				return nil, err
			}
			p, err := container.Process("")
			if err != nil {
				return nil, errgrpc.ToGRPC(err)
			}
			state, err := p.Status(ctx)
			if err != nil {
				return nil, errgrpc.ToGRPC(err)
			}
			if state == "running" || state == "paused" || state == "pausing" {
				if err := container.Kill(ctx, &taskapi.KillRequest{ID: id, Signal: uint32(unix.SIGKILL), All: true}); err != nil && !errdefs.IsNotFound(err) {
					return nil, errgrpc.ToGRPC(err)
				}
				if err := p.Wait(ctx); err != nil {
					return nil, errgrpc.ToGRPC(err)
				}
			}
			if _, err := s.service.Delete(ctx, &taskapi.DeleteRequest{ID: id}); err != nil && !errdefs.IsNotFound(errgrpc.ToNative(err)) {
				return nil, err
			}
		}
	}
	if !remove {
		if err := s.service.podOperations.Quiesce(operation); err != nil {
			return nil, errgrpc.ToGRPC(err)
		}
		return empty, nil
	}
	if err := s.service.podOperations.Settle(operation); err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	return empty, nil
}

func (s *podOperationService) Status(ctx context.Context, r *operationapi.OperationRequest) (*operationapi.StatusResponse, error) {
	if _, err := namespaces.NamespaceRequired(ctx); err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	operation := podoperation.Operation{Kind: r.GetKind(), ID: r.GetOperationID()}
	if err := operation.Validate(); err != nil {
		return nil, errgrpc.ToGRPC(err)
	}
	if s.service.podOperations == nil {
		return nil, errgrpc.ToGRPC(errdefs.ErrNotImplemented)
	}
	fenced, active, uncertain := s.service.podOperations.Status(operation)
	return &operationapi.StatusResponse{Fenced: fenced, Active: active, Uncertain: uncertain}, nil
}

func (s *podOperationService) Capabilities(context.Context, *types.Empty) (*operationapi.CapabilitiesResponse, error) {
	return &operationapi.CapabilitiesResponse{CompletionBarrier: s.service.podOperations != nil && s.service.podGate != nil, Quiescence: s.service.podOperations != nil && s.service.podGate != nil, CheckpointStorageIsolation: s.service.podOperations != nil && s.service.podGate != nil}, nil
}

func finishPodNativeScope(ctx context.Context, finish func(error) error, retErr *error, completed *bool) {
	nativeErr := *retErr
	if !*completed {
		nativeErr = fmt.Errorf("native task mutation did not return: %w", errdefs.ErrFailedPrecondition)
	} else if nativeErr != nil && podoperation.NativeWorkSettled(ctx) {
		nativeErr = nil
	}
	*retErr = errors.Join(*retErr, finish(nativeErr))
}
