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
	"os"
	"path/filepath"
	"time"

	crmetadata "github.com/checkpoint-restore/checkpointctl/lib"
	"github.com/checkpoint-restore/go-criu/v7/stats"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/internal/cri/constants"
	cio "github.com/containerd/containerd/v2/internal/cri/io"
	"github.com/containerd/containerd/v2/internal/cri/restoreintent"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	ctrdutil "github.com/containerd/containerd/v2/internal/cri/util"
	containerdio "github.com/containerd/containerd/v2/pkg/cio"
	cioutil "github.com/containerd/containerd/v2/pkg/ioutil"
	"github.com/containerd/containerd/v2/pkg/tracing"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// StartContainer starts the container.
func (c *criService) StartContainer(ctx context.Context, r *runtime.StartContainerRequest) (retRes *runtime.StartContainerResponse, retErr error) {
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
	config := meta.Config

	// Set starting state to prevent other start/remove operations against this container
	// while it's being started.
	if err := setContainerStarting(cntr); err != nil {
		return nil, fmt.Errorf("failed to set starting state for container %q: %w", id, err)
	}
	// Set by the task cleanup defer below when it cannot confirm the task was
	// deleted (e.g. the delete timed out on a wedged shim).
	var taskCleanupFailed bool
	defer func() {
		if retErr != nil {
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

	ioCreation := func(id string) (_ containerdio.IO, err error) {
		stdoutWC, stderrWC, err := c.createContainerLoggers(meta.LogPath, config.GetTty())
		if err != nil {
			return nil, fmt.Errorf("failed to create container loggers: %w", err)
		}
		cntr.IO.AddOutput("log", stdoutWC, stderrWC)
		cntr.IO.Pipe()
		return cntr.IO, nil
	}

	if cntr.Status.Get().Restore {
		// If during start the container is detected as a checkpoint the container
		// will be marked with Restore() == true. In this case not the normal
		// start code is needed but this code which does a restore.
		restorePath := filepath.Join(c.getContainerRootDir(r.GetContainerId()), crmetadata.CheckpointDirectory)
		var restoreOpts []containerd.NewTaskOpts
		if digest, trustedVMRestore := sandbox.Config.GetAnnotations()[restoreintent.ManifestAnnotation]; trustedVMRestore {
			if err := restoreintent.Validate(sandbox.Config.GetAnnotations(), sandbox.RuntimeHandler); err != nil {
				return nil, err
			}
			if config.GetAnnotations()[restoreintent.RuntimeAnnotation] != "true" {
				return nil, fmt.Errorf("validated VM restore workload marker is missing: %w", errdefs.ErrFailedPrecondition)
			}
			if c.restoreSessions == nil {
				return nil, fmt.Errorf("VM restore session service unavailable: %w", errdefs.ErrFailedPrecondition)
			}
			sandboxMetadata := sandbox.Config.GetMetadata()
			policy := restoreintent.TargetPolicy{
				Namespace: constants.K8sContainerdNamespace,
				PodUID:    sandboxMetadata.GetUid(),
				Attempt:   sandboxMetadata.GetAttempt(),
				SandboxID: sandbox.ID,
				Digest:    digest,
			}
			if _, err := c.restoreSessions.RequireBound(ctrdutil.NamespacedContext(), policy, id); err != nil {
				return nil, err
			}
			restorePath, err = restoreintent.Resolve(c.restoreSessions.Root, digest) //nolint:staticcheck // non-Linux resolver stub always reports unavailable
			if err != nil {                                                          //nolint:staticcheck // non-Linux resolver stub always reports unavailable
				return nil, fmt.Errorf("resolve trusted VM restore artifact: %w", err)
			}
			restoreOpts = append(restoreOpts, containerd.WithTrustedVMRestore(restorePath, containerd.RestorePhaseWorkload, true))
		}
		pid, err := container.Restore(ctx, ioCreation, restorePath, restoreOpts...)

		if err != nil {
			return nil, fmt.Errorf("failed to restore containerd task: %w", err)
		}
		if pid < 0 {
			return nil, fmt.Errorf("restore returned a PID < 0 (%d); that should not happen", pid)
		}

		task, err := cntr.Container.Task(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to get task for container %q: %w", id, err)
		}
		if config.GetAnnotations()[restoreintent.RuntimeAnnotation] == "true" {
			if err := task.Start(ctx); err != nil {
				return nil, fmt.Errorf("failed to start restored Kata task: %w", err)
			}
		}
		if err := cntr.Status.UpdateSync(func(status containerstore.Status) (containerstore.Status, error) {
			status.Pid = uint32(pid)
			status.StartedAt = time.Now().UnixNano()
			return status, nil
		}); err != nil {
			return nil, fmt.Errorf("failed to update container %q state: %w", id, err)
		}
		c.generateAndSendContainerEvent(ctx, id, sandboxID, runtime.ContainerEventType_CONTAINER_STARTED_EVENT)

		// wait is a long running background request, no timeout needed.
		exitCh, err := task.Wait(ctrdutil.NamespacedContext())
		if err != nil {
			return nil, fmt.Errorf("failed to wait for containerd task: %w", err)
		}

		defer func() {
			if retErr != nil {
				deferCtx, deferCancel := ctrdutil.DeferContext()
				defer deferCancel()
				err = c.nri.StopContainer(deferCtx, &sandbox, &cntr)
				if err != nil {
					log.G(ctx).WithError(err).Errorf("NRI stop failed for failed container %q", id)
				}
			}
		}()
		// It handles the TaskExit event and update container state after this.
		c.startContainerExitMonitor(context.Background(), id, task.Pid(), exitCh)

		// cleanup checkpoint artifacts after restore.
		cleanup := [...]string{
			crmetadata.RestoreLogFile,
			crmetadata.DumpLogFile,
			stats.StatsDump,
			stats.StatsRestore,
			crmetadata.NetworkStatusFile,
			crmetadata.RootFsDiffTar,
			crmetadata.DeletedFilesFile,
			crmetadata.CheckpointDirectory,
			crmetadata.StatusDumpFile,
			crmetadata.ConfigDumpFile,
			crmetadata.SpecDumpFile,
			"container.log",
		}
		for _, del := range cleanup {
			file := filepath.Join(c.getContainerRootDir(r.GetContainerId()), del)
			if err := os.RemoveAll(file); err != nil {
				log.G(ctx).Warnf("Non-fatal: removal of checkpoint file (%s) failed: %v", file, err)
			}
		}

		log.G(ctx).Infof("Restored container %s successfully", r.GetContainerId())
		return &runtime.StartContainerResponse{}, nil
	}
	// Recheck target container validity in Linux namespace options.
	if linux := config.GetLinux(); linux != nil {
		nsOpts := linux.GetSecurityContext().GetNamespaceOptions()
		if nsOpts.GetPid() == runtime.NamespaceMode_TARGET {
			_, err := c.validateTargetContainer(sandboxID, nsOpts.TargetId)
			if err != nil {
				return nil, fmt.Errorf("invalid target container: %w", err)
			}
		}
	}

	ociRuntime, err := c.config.GetSandboxRuntime(sandbox.Config, sandbox.Metadata.RuntimeHandler)
	if err != nil {
		return nil, fmt.Errorf("failed to get sandbox runtime: %w", err)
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
		return nil, fmt.Errorf("failed to update container IO owner: %w", err)
	}
	taskOpts = append(taskOpts, ioOwnerTaskOpts...)

	task, err := container.NewTask(ctx, ioCreation, taskOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create containerd task: %w", err)
	}
	defer func() {
		if retErr != nil {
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
		if retErr != nil {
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

// setContainerStarting sets the container into starting state. In starting state, the
// container will not be removed or started again.
func setContainerStarting(container containerstore.Container) error {
	return container.Status.Update(func(status containerstore.Status) (containerstore.Status, error) {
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
		wc := cioutil.NewSerialWriteCloser(f)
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
			f.Close()
		}()
	} else {
		stdout = cio.NewDiscardLogger()
		stderr = cio.NewDiscardLogger()
	}
	return
}
