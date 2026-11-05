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

package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"
	shimoperation "github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/containerd/v2/pkg/tracing"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	containerd "github.com/containerd/containerd/v2/client"
	cio "github.com/containerd/containerd/v2/internal/cri/io"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	ctrdutil "github.com/containerd/containerd/v2/internal/cri/util"
	containerdio "github.com/containerd/containerd/v2/pkg/cio"
)

// Retirement must also join ordinary cold starts after a restore.
func (c *criService) StartContainer(ctx context.Context, r *runtime.StartContainerRequest) (*runtime.StartContainerResponse, error) {
	cntr, err := c.containerStore.Get(r.GetContainerId())
	if err != nil {
		return c.startContainer(ctx, r)
	}
	var response *runtime.StartContainerResponse
	err = c.withPodResource(ctx, cntr.SandboxID, func(ctx context.Context) error {
		var err error
		response, err = c.startContainerForCRI(ctx, r)
		return err
	})
	return response, err
}

func (c *criService) startContainerForCRI(ctx context.Context, r *runtime.StartContainerRequest) (*runtime.StartContainerResponse, error) {
	cntr, err := c.containerStore.Get(r.GetContainerId())
	if err != nil {
		return c.startContainer(ctx, r)
	}
	if cntr.PodRestoreOperationID == "" {
		return c.startContainer(ctx, r)
	}
	m, err := c.podOperationManager(ctx)
	if err != nil {
		return nil, err
	}
	var response *runtime.StartContainerResponse
	err = m.Attach(ctx, podoperation.Restore, cntr.PodRestoreOperationID, func(ctx context.Context) error {
		var err error
		ctx = shimoperation.With(ctx, shimoperation.Restore, cntr.PodRestoreOperationID)
		response, err = c.startContainer(ctx, r)
		return err
	})
	if err != nil {
		if errors.Is(err, podoperation.ErrUncertain) {
			c.schedulePodOperationCleanup(ctx, podoperation.Restore, cntr.PodRestoreOperationID)
		}
		return nil, err
	}
	return response, nil
}

// StartContainer starts the container.
func (c *criService) startContainer(ctx context.Context, r *runtime.StartContainerRequest) (retRes *runtime.StartContainerResponse, retErr error) {
	taskRequested := false
	defer func() {
		if !taskRequested {
			retErr = podoperation.BeforeEffects(ctx, retErr)
		}
	}()
	span := tracing.SpanFromContext(ctx)
	start := time.Now()
	cntr, err := c.containerStore.Get(r.GetContainerId())
	if err != nil {
		return nil, fmt.Errorf("an error occurred when try to find container %q: %w", r.GetContainerId(), err)
	}
	span.SetAttributes(tracing.Attribute("container.id", cntr.ID))
	info, err := cntr.Container.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("get container info: %w", err)
	}

	id := cntr.ID
	meta := cntr.Metadata
	container := cntr.Container
	ownedRestore := cntr.PodRestoreOperationID != ""
	_, ownedLifetime, lifetimeErr := shimoperation.FromContext(ctx)
	if lifetimeErr != nil {
		return nil, lifetimeErr
	}
	ownedLifetime = ownedLifetime || ownedRestore

	// Set starting state to prevent other start/remove operations against this container
	// while it's being started.
	if err := setContainerStarting(cntr); err != nil {
		return nil, fmt.Errorf("failed to set starting state for container %q: %w", id, err)
	}
	// Keep failed task adoption unknown until the restore owner confirms backend
	// settlement, or ordinary task deletion completes.
	var taskCleanupFailed bool
	defer func() {
		if retErr != nil {
			if ownedLifetime && taskRequested {
				taskCleanupFailed = true
			}
			if err := cntr.Status.UpdateSync(func(status containerstore.Status) (containerstore.Status, error) {
				// Set container to exited if fail to start.
				status.Pid = 0
				status.FinishedAt = time.Now().UnixNano()
				status.ExitCode = errorStartExitCode
				status.Reason = errorStartReason
				status.Message = retErr.Error()
				// Task deletion wasn't confirmed, keep the container unknown so
				// RemoveContainer retries the task cleanup.
				if taskCleanupFailed {
					status.Unknown = true
				}
				return status, nil
			}); err != nil {
				log.G(ctx).WithError(err).Errorf("failed to set start failure state for container %q", id)
			}
		}
		if err := resetContainerStarting(cntr); err != nil {
			log.G(ctx).WithError(err).Errorf("failed to reset starting state for container %q", id)
		}
	}()

	// Get sandbox config from sandbox store.
	sandbox, err := c.sandboxStore.Get(meta.SandboxID)
	if err != nil {
		return nil, fmt.Errorf("sandbox %q not found: %w", meta.SandboxID, err)
	}
	sandboxID := meta.SandboxID
	if sandbox.Status.Get().State != sandboxstore.StateReady {
		return nil, fmt.Errorf("sandbox container %q is not running", sandboxID)
	}
	span.SetAttributes(tracing.Attribute("sandbox.id", sandboxID))

	taskCheckpointImage := cntr.Status.Get().TaskCheckpointImage
	var task containerd.Task
	if ownedRestore {
		taskRequested = true
		task, err = container.Task(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to find prepared restore task %q: %w", id, err)
		}
		status, err := task.Status(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to inspect prepared restore task %q: %w", id, err)
		}
		if status.Status != containerd.Created {
			return nil, fmt.Errorf("restore task %q is %s instead of created: %w", id, status.Status, errdefs.ErrFailedPrecondition)
		}
	} else {
		task, taskRequested, err = c.newContainerTask(ctx, cntr, sandbox)
		if err != nil {
			return nil, err
		}
	}
	defer func() {
		if retErr != nil && !ownedLifetime {
			deferCtx, deferCancel := ctrdutil.DeferContext()
			defer deferCancel()
			// It's possible that task is deleted by event monitor.
			if _, err := task.Delete(deferCtx, containerd.WithProcessKill); err != nil && !errdefs.IsNotFound(err) {
				taskCleanupFailed = true
				log.G(ctx).WithError(err).Errorf("Failed to delete containerd task %q", id)
			}
		}
	}()

	// wait is a long running background request, no timeout needed.
	exitCh, err := task.Wait(ctrdutil.NamespacedContext())
	if err != nil {
		return nil, fmt.Errorf("failed to wait for containerd task: %w", err)
	}

	defer c.nri.BlockPluginSync().Unblock()

	defer func() {
		if retErr != nil && !ownedLifetime {
			deferCtx, deferCancel := ctrdutil.DeferContext()
			defer deferCancel()
			err = c.nri.StopContainer(deferCtx, &sandbox, &cntr)
			if err != nil {
				log.G(ctx).WithError(err).Errorf("NRI stop failed for failed container %q", id)
			}
		}
	}()

	err = c.nri.StartContainer(ctx, &sandbox, &cntr)
	if err != nil {
		log.G(ctx).WithError(err).Errorf("NRI container start failed")
		return nil, fmt.Errorf("NRI container start failed: %w", err)
	}

	// Start containerd task.
	if err := task.Start(ctx); err != nil {
		return nil, fmt.Errorf("failed to start containerd task %q: %w", id, err)
	}

	// Update container start timestamp.
	if err := cntr.Status.UpdateSync(func(status containerstore.Status) (containerstore.Status, error) {
		status.Pid = task.Pid()
		status.StartedAt = time.Now().UnixNano()
		return status, nil
	}); err != nil {
		return nil, fmt.Errorf("failed to update container %q state: %w", id, err)
	}
	if err := c.removeContainerRestoreLog(cntr); err != nil {
		log.G(ctx).WithError(err).Warnf("failed to release restored log ownership for container %q", id)
	}
	if taskCheckpointImage != "" {
		if err := c.removeContainerTaskCheckpoint(ctx, cntr); err != nil {
			log.G(ctx).WithError(err).Warnf("failed to remove consumed task checkpoint image for container %q", id)
		}
	}

	// It handles the TaskExit event and update container state after this.
	c.startContainerExitMonitor(context.Background(), id, task.Pid(), exitCh)

	c.generateAndSendContainerEvent(ctx, id, sandboxID, runtime.ContainerEventType_CONTAINER_STARTED_EVENT)

	err = c.nri.PostStartContainer(ctx, &sandbox, &cntr)
	if err != nil {
		log.G(ctx).WithError(err).Errorf("NRI post-start notification failed")
	}

	containerStartTimer.WithValues(info.Runtime.Name).UpdateSince(start)

	span.AddEvent("container started",
		tracing.Attribute("container.start.duration", time.Since(start).String()),
	)

	return &runtime.StartContainerResponse{}, nil
}

// newContainerTask reports whether creation was attempted, since a failed
// request can leave native work using the operation-owned IO.
func (c *criService) newContainerTask(ctx context.Context, cntr containerstore.Container, sandbox sandboxstore.Sandbox) (containerd.Task, bool, error) {
	id := cntr.ID
	meta := cntr.Metadata
	container := cntr.Container
	config := meta.Config
	sandboxID := meta.SandboxID
	ioCreation := func(id string) (_ containerdio.IO, err error) {
		stdoutWC, stderrWC, err := c.createContainerLoggers(meta.LogPath, config.GetTty())
		if err != nil {
			return nil, fmt.Errorf("failed to create container loggers: %w", err)
		}
		cntr.IO.AddOutput("log", stdoutWC, stderrWC)
		cntr.IO.Pipe()
		return cntr.IO, nil
	}

	// Recheck target container validity in Linux namespace options.
	if linux := config.GetLinux(); linux != nil {
		nsOpts := linux.GetSecurityContext().GetNamespaceOptions()
		if nsOpts.GetPid() == runtime.NamespaceMode_TARGET {
			_, err := c.validateTargetContainer(sandboxID, nsOpts.TargetId)
			if err != nil {
				return nil, false, fmt.Errorf("invalid target container: %w", err)
			}
		}
	}

	ociRuntime, err := c.config.GetSandboxRuntime(sandbox.Config, sandbox.Metadata.RuntimeHandler)
	if err != nil {
		return nil, false, fmt.Errorf("failed to get sandbox runtime: %w", err)
	}

	var taskOpts []containerd.NewTaskOpts
	if ociRuntime.Path != "" {
		taskOpts = append(taskOpts, containerd.WithRuntimePath(ociRuntime.Path))
	}

	// append endpoint to the options so that task manager can get task api endpoint directly
	endpoint := sandbox.Endpoint
	if endpoint.IsValid() {
		taskOpts = append(taskOpts,
			containerd.WithTaskAPIEndpoint(endpoint.Address, endpoint.Version))
	}

	ioOwnerTaskOpts, err := updateContainerIOOwner(ctx, container, config)
	if err != nil {
		return nil, false, fmt.Errorf("failed to update container IO owner: %w", err)
	}
	taskOpts = append(taskOpts, ioOwnerTaskOpts...)
	taskCheckpointImage := cntr.Status.Get().TaskCheckpointImage
	if taskCheckpointImage != "" {
		checkpoint, err := c.client.GetImage(ctx, taskCheckpointImage)
		if err != nil {
			return nil, false, fmt.Errorf("failed to load task checkpoint image %q for container %q: %w", taskCheckpointImage, id, err)
		}
		taskOpts = append(taskOpts, containerd.WithTaskCheckpoint(checkpoint))
	}

	task, err := container.NewTask(ctx, ioCreation, taskOpts...)
	if err != nil {
		return nil, true, fmt.Errorf("failed to create containerd task: %w", err)
	}
	return task, true, nil
}

func (c *criService) prepareContainerTaskForRestore(ctx context.Context, containerID string) (retErr error) {
	cntr, err := c.containerStore.Get(containerID)
	if err != nil {
		return err
	}
	if cntr.PodRestoreOperationID == "" || cntr.PodRestoreOperationID != podoperation.ID(ctx) {
		return fmt.Errorf("container %q has no matching restore operation: %w", containerID, errdefs.ErrFailedPrecondition)
	}
	sandbox, err := c.sandboxStore.Get(cntr.SandboxID)
	if err != nil {
		return err
	}
	if sandbox.Status.Get().State != sandboxstore.StateReady {
		return fmt.Errorf("restore sandbox %q is not running: %w", sandbox.ID, errdefs.ErrFailedPrecondition)
	}
	if err := cntr.Status.Update(func(status containerstore.Status) (containerstore.Status, error) {
		if !status.RestorePending || status.State() != runtime.ContainerState_CONTAINER_CREATED || status.Starting || status.Removing {
			return status, fmt.Errorf("container %q is no longer awaiting restore task creation: %w", containerID, errdefs.ErrFailedPrecondition)
		}
		status.Starting = true
		return status, nil
	}); err != nil {
		return err
	}
	taskRequested := false
	defer func() {
		err := cntr.Status.Update(func(status containerstore.Status) (containerstore.Status, error) {
			status.Starting = false
			if retErr != nil && taskRequested {
				status.Unknown = true
			}
			return status, nil
		})
		retErr = errors.Join(retErr, err)
	}()
	ctx = shimoperation.With(ctx, shimoperation.Restore, cntr.PodRestoreOperationID)
	task, requested, err := c.newContainerTask(ctx, cntr, sandbox)
	taskRequested = requested
	if err != nil {
		return err
	}
	state, err := task.Status(ctx)
	if err != nil {
		return fmt.Errorf("failed to inspect prepared restore task %q: %w", containerID, err)
	}
	if state.Status != containerd.Created {
		return fmt.Errorf("restore task %q is %s instead of created: %w", containerID, state.Status, errdefs.ErrFailedPrecondition)
	}
	return cntr.Status.UpdateSync(func(status containerstore.Status) (containerstore.Status, error) {
		status.Pid = task.Pid()
		status.RestorePending = false
		return status, nil
	})
}

// setContainerStarting sets the container into starting state. In starting state, the
// container will not be removed or started again.
func setContainerStarting(container containerstore.Container) error {
	return container.Status.Update(func(status containerstore.Status) (containerstore.Status, error) {
		if status.RestorePending {
			return status, fmt.Errorf("container restore preparation is incomplete: %w", errdefs.ErrFailedPrecondition)
		}
		// Return error if container is not in created state.
		if status.State() != runtime.ContainerState_CONTAINER_CREATED {
			return status, fmt.Errorf("container is in %s state", criContainerStateToString(status.State()))
		}
		// Do not start the container when there is a removal in progress.
		if status.Removing {
			return status, errors.New("container is in removing state, can't be started")
		}
		if status.Starting {
			return status, errors.New("container is already in starting state")
		}
		status.Starting = true
		return status, nil
	})
}

// resetContainerStarting resets the container starting state on start failure. So
// that we could remove the container later.
func resetContainerStarting(container containerstore.Container) error {
	return container.Status.Update(func(status containerstore.Status) (containerstore.Status, error) {
		status.Starting = false
		return status, nil
	})
}

// createContainerLoggers creates container loggers and return write closer for stdout and stderr.
func (c *criService) createContainerLoggers(logPath string, tty bool) (stdout io.WriteCloser, stderr io.WriteCloser, err error) {
	if logPath != "" {
		// Only generate container log when log path is specified.
		f, err := openLogFile(logPath)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create and open log file: %w", err)
		}
		defer func() {
			if err != nil {
				f.Close()
			}
		}()
		var stdoutCh, stderrCh <-chan struct{}
		wc := cio.NewLogFile(f)
		stdout, stdoutCh = cio.NewCRILogger(logPath, wc, cio.Stdout, c.config.MaxContainerLogLineSize)
		// Only redirect stderr when there is no tty.
		if !tty {
			stderr, stderrCh = cio.NewCRILogger(logPath, wc, cio.Stderr, c.config.MaxContainerLogLineSize)
		}
		go func() {
			if stdoutCh != nil {
				<-stdoutCh
			}
			if stderrCh != nil {
				<-stderrCh
			}
			log.L.Debugf("Finish redirecting log file %q, closing it", logPath)
			wc.Close()
		}()
	} else {
		stdout = cio.NewDiscardLogger()
		stderr = cio.NewDiscardLogger()
	}
	return
}
