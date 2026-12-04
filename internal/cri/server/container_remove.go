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
	"path/filepath"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	shimoperation "github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/containerd/v2/pkg/tracing"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// RemoveContainer removes the container.
func (c *criService) RemoveContainer(ctx context.Context, r *runtime.RemoveContainerRequest) (_ *runtime.RemoveContainerResponse, retErr error) {
	span := tracing.SpanFromContext(ctx)
	start := time.Now()
	ctrID := r.GetContainerId()
	container, err := c.containerStore.Get(ctrID)
	if err != nil {
		if !errdefs.IsNotFound(err) {
			return nil, fmt.Errorf("an error occurred when try to find container %q: %w", ctrID, err)
		}
		// Do not return error if container metadata doesn't exist.
		log.G(ctx).Tracef("RemoveContainer called for container %q that does not exist", ctrID)
		return &runtime.RemoveContainerResponse{}, nil
	}
	lifetimeID := container.PodRestoreOperationID
	if lifetimeID == "" {
		if sb, err := c.sandboxStore.Get(container.SandboxID); err == nil {
			lifetimeID = sb.PodRestoreOperationID
		}
	}
	if lifetimeID != "" {
		ctx = shimoperation.With(ctx, shimoperation.Restore, lifetimeID)
	}
	removing := false
	defer func() {
		if retErr != nil && removing {
			if err := resetContainerRemoving(container); err != nil {
				log.G(ctx).WithError(err).Errorf("failed to reset removing state for container %q", container.ID)
			}
		}
	}()
	if container.PodRestoreOperationID != "" {
		if err := container.Status.Update(func(status containerstore.Status) (containerstore.Status, error) {
			if status.Starting || status.Removing {
				return status, fmt.Errorf("container %q is being started or removed: %w", container.ID, errdefs.ErrFailedPrecondition)
			}
			status.Removing = true
			return status, nil
		}); err != nil {
			return nil, err
		}
		removing = true
		if !podoperation.CleanupOwns(ctx, podoperation.Restore, container.PodRestoreOperationID) {
			manager, err := c.podOperationManager(ctx)
			if err != nil {
				return nil, err
			}
			record, err := podoperation.Read(manager.StateDirectory(), podoperation.Restore, container.PodRestoreOperationID)
			if err != nil {
				return nil, err
			}
			if record.ResourceID != container.SandboxID || !record.Succeeded || (record.Canceled && !record.BackendSettled) || record.Uncertain || record.Active {
				return nil, fmt.Errorf("restore operation %q has not settled its task work: %w", record.ID, errdefs.ErrFailedPrecondition)
			}
		}
	}

	defer c.nri.BlockPluginSync().Unblock()

	id := container.ID
	span.SetAttributes(tracing.Attribute("container.id", id))
	i, err := container.Container.Info(ctx)
	if err != nil {
		if !errdefs.IsNotFound(err) {
			return nil, fmt.Errorf("get container info: %w", err)
		}
		// Since containerd doesn't see the container and criservice's content store does,
		// we should try to recover from this state by removing entry for this container
		// from the container store as well and return successfully.
		log.G(ctx).WithError(err).Warn("get container info failed")
		if err := c.removeContainerTaskCheckpoint(ctx, container); err != nil {
			return nil, err
		}
		if err := c.removeContainerRestoreLog(container); err != nil {
			return nil, err
		}
		c.containerStore.Delete(ctrID)
		c.containerNameIndex.ReleaseByKey(ctrID)
		return &runtime.RemoveContainerResponse{}, nil
	}

	// Forcibly stop the containers if they are in running or unknown state
	state := container.Status.Get().State()
	if state == runtime.ContainerState_CONTAINER_RUNNING ||
		state == runtime.ContainerState_CONTAINER_UNKNOWN {
		log.L.Infof("Forcibly stopping container %q", id)
		if err := c.stopContainerRetryOnConnectionClosed(ctx, container, 0); err != nil {
			return nil, fmt.Errorf("failed to forcibly stop container %q: %w", id, err)
		}

	}

	if container.PodRestoreOperationID != "" && state == runtime.ContainerState_CONTAINER_CREATED {
		// Prepared restore tasks exist before StartContainer. The owner check
		// above ensures native work has settled before deleting their inputs.
		task, err := container.Container.Task(ctx, nil)
		if err != nil && !errdefs.IsNotFound(err) {
			return nil, fmt.Errorf("failed to load prepared restore task %q: %w", id, err)
		}
		if err == nil {
			if _, err := task.Delete(ctx, containerd.WithProcessKill); err != nil && !errdefs.IsNotFound(err) {
				return nil, fmt.Errorf("failed to delete prepared restore task %q: %w", id, err)
			}
		}
	}

	// Set removing state to prevent other start/remove operations against this container
	// while it's being removed.
	if !removing {
		if err := setContainerRemoving(container); err != nil {
			return nil, fmt.Errorf("failed to set removing state for container %q: %w", id, err)
		}
		removing = true
	}

	sandbox, err := c.sandboxStore.Get(container.SandboxID)
	if err != nil {
		err = c.nri.RemoveContainer(ctx, nil, &container)
	} else {
		err = c.nri.RemoveContainer(ctx, &sandbox, &container)
	}
	if err != nil {
		log.G(ctx).WithError(err).Error("NRI failed to remove container")
	}

	// NOTE(random-liu): Docker set container to "Dead" state when start removing the
	// container so as to avoid start/restart the container again. However, for current
	// kubelet implementation, we'll never start a container once we decide to remove it,
	// so we don't need the "Dead" state for now.

	// Keep the container metadata until checkpoint image cleanup succeeds so a
	// failed image deletion can be retried without losing its owner.
	if err := c.removeContainerTaskCheckpoint(ctx, container); err != nil {
		return nil, err
	}
	if err := c.removeContainerRestoreLog(container); err != nil {
		return nil, err
	}

	// Delete containerd container.
	if err := container.Container.Delete(ctx, containerd.WithSnapshotCleanup); err != nil {
		if !errdefs.IsNotFound(err) {
			return nil, fmt.Errorf("failed to delete containerd container %q: %w", id, err)
		}
		log.G(ctx).Tracef("Remove called for containerd container %q that does not exist", id)
	}

	// Delete container checkpoint.
	if err := container.Delete(); err != nil {
		return nil, fmt.Errorf("failed to delete container checkpoint for %q: %w", id, err)
	}

	containerRootDir := c.getContainerRootDir(id)
	if err := ensureRemoveAll(ctx, containerRootDir); err != nil {
		return nil, fmt.Errorf("failed to remove container root directory %q: %w",
			containerRootDir, err)
	}
	volatileContainerRootDir := c.getVolatileContainerRootDir(id)
	if err := ensureRemoveAll(ctx, volatileContainerRootDir); err != nil {
		return nil, fmt.Errorf("failed to remove volatile container root directory %q: %w",
			volatileContainerRootDir, err)
	}

	c.containerStore.Delete(id)

	c.containerNameIndex.ReleaseByKey(id)

	c.generateAndSendContainerEvent(ctx, id, container.SandboxID, runtime.ContainerEventType_CONTAINER_DELETED_EVENT)

	containerRemoveTimer.WithValues(i.Runtime.Name).UpdateSince(start)

	span.AddEvent("container removed",
		tracing.Attribute("container.id", container.ID),
		tracing.Attribute("container.remove.duration", time.Since(start).String()),
	)

	return &runtime.RemoveContainerResponse{}, nil
}

func (c *criService) removeContainerRestoreLog(container containerstore.Container) error {
	ownerPath := filepath.Join(c.getContainerRootDir(container.ID), "restore-log.json")
	if err := removePodRestoreLog(ownerPath, container.Status.Get().StartedAt == 0); err != nil {
		return fmt.Errorf("remove restored log ownership for container %q: %w", container.ID, err)
	}
	return nil
}

func (c *criService) removeContainerTaskCheckpoint(ctx context.Context, container containerstore.Container) error {
	status := container.Status.Get()
	image := status.TaskCheckpointImage
	if image == "" {
		return nil
	}
	if err := c.client.ImageService().Delete(ctx, image, images.SynchronousDelete()); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("failed to delete task checkpoint image %q for container %q: %w", image, container.ID, err)
	}
	// Keep the reference for an unstarted container until its metadata is removed.
	// If removal fails, StartContainer must not create a task without restoring it.
	if status.StartedAt == 0 && status.FinishedAt == 0 {
		return nil
	}
	if err := container.Status.UpdateSync(func(status containerstore.Status) (containerstore.Status, error) {
		status.TaskCheckpointImage = ""
		return status, nil
	}); err != nil {
		return fmt.Errorf("failed to clear task checkpoint image for container %q: %w", container.ID, err)
	}
	return nil
}

// setContainerRemoving sets the container into removing state. In removing state, the
// container will not be started or removed again.
func setContainerRemoving(container containerstore.Container) error {
	return container.Status.Update(func(status containerstore.Status) (containerstore.Status, error) {
		// Do not remove container if it's still running or unknown.
		if status.State() == runtime.ContainerState_CONTAINER_RUNNING {
			return status, errors.New("container is still running, to stop first")
		}
		if status.State() == runtime.ContainerState_CONTAINER_UNKNOWN {
			return status, errors.New("container state is unknown, to stop first")
		}
		if status.Starting {
			return status, errors.New("container is in starting state, can't be removed")
		}
		if status.Removing {
			return status, errors.New("container is already in removing state")
		}
		status.Removing = true
		return status, nil
	})
}

// resetContainerRemoving resets the container removing state on remove failure. So
// that we could remove the container again.
func resetContainerRemoving(container containerstore.Container) error {
	return container.Status.Update(func(status containerstore.Status) (containerstore.Status, error) {
		status.Removing = false
		return status, nil
	})
}
