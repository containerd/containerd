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
	"os"
	"path/filepath"
	"slices"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/sandbox"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	ctrdutil "github.com/containerd/containerd/v2/internal/cri/util"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// CheckpointPod coordinates CRI-owned Pod validation and delegates the
// implementation-specific checkpoint transaction to the sandbox controller.
func (c *criService) checkpointPod(ctx context.Context, r *runtime.CheckpointPodRequest) (*runtime.CheckpointPodResponse, error) {
	if r == nil {
		return nil, fmt.Errorf("checkpoint request is required: %w", errdefs.ErrInvalidArgument)
	}
	if err := requirePodCheckpointDeadline(ctx, "pod checkpoint"); err != nil {
		return nil, err
	}
	if r.GetPodSandboxId() == "" {
		return nil, fmt.Errorf("pod sandbox ID is required: %w", errdefs.ErrInvalidArgument)
	}
	if err := c.checkPodCheckpointSupport(); err != nil {
		return nil, fmt.Errorf("pod checkpoint is unavailable: %w", err)
	}

	sb, err := c.sandboxStore.Get(r.GetPodSandboxId())
	if err != nil {
		return nil, fmt.Errorf("failed to find sandbox %q: %w", r.GetPodSandboxId(), err)
	}
	if state := sb.Status.Get().State; state != sandboxstore.StateReady {
		return nil, fmt.Errorf("pod sandbox %q must be running, found state %s: %w", sb.ID, state, errdefs.ErrFailedPrecondition)
	}
	controller, err := c.checkpointController(sb.Sandboxer, "checkpoint")
	if err != nil {
		return nil, err
	}

	opts, containerIDs, err := c.checkpointOptions(ctx, sb, r)
	if err != nil {
		return nil, err
	}
	if podoperation.ID(ctx) != "" {
		if operations, ok := controller.(sandbox.CheckpointOperationController); !ok || !operations.PodOperationCancellationSupported() {
			return nil, fmt.Errorf("sandbox controller %q does not support Pod operation cancellation: %w", sb.Sandboxer, errdefs.ErrNotImplemented)
		}
		info, err := c.client.SandboxStore().Get(ctx, sb.ID)
		if err != nil {
			return nil, fmt.Errorf("read runtime binding for checkpoint sandbox %q: %w", sb.ID, err)
		}
		if err := requireControllerCheckpointCapabilities(ctx, controller, info.Runtime, sb.RuntimeHandler, sb.ID); err != nil {
			return nil, err
		}
	}
	release, err := c.reserveContainerCheckpoints(containerIDs)
	if err != nil {
		return nil, err
	}
	defer release()

	output, err := openPodCheckpointLogOutput(opts.OutputPath)
	if err != nil {
		return nil, err
	}
	defer output.Close()
	if err := podoperation.BindCheckpoint(ctx, sb.ID, sb.Sandboxer, func() error {
		_, err := c.sandboxStore.Get(sb.ID)
		return err
	}); err != nil {
		return nil, err
	}
	stage, err := stagePodCheckpointOutput(ctx, output)
	if err != nil {
		return nil, err
	}
	defer stage.Close()
	opts.OutputPath = stage.Name()
	logs, err := c.capturePodCheckpointLogs(ctx, stage, opts.Containers)
	if err != nil {
		return nil, err
	}
	defer logs.Close()

	capture, err := opts.SandboxOptions()
	if err != nil {
		return nil, err
	}
	if err := podoperation.Join(ctx, func(joined context.Context) error {
		_, err := controller.Checkpoint(joined, sb.ID, capture)
		return err
	}); err != nil {
		return nil, err
	}
	if err := logs.Publish(ctx, stage); err != nil {
		return nil, fmt.Errorf("publish Pod checkpoint logs: %w", err)
	}
	if err := publishPodCheckpointOutput(output, stage); err != nil {
		return nil, err
	}
	return &runtime.CheckpointPodResponse{}, nil
}

func (c *criService) capturePodCheckpointLogs(ctx context.Context, output *os.File, containers []sandbox.PodCheckpointContainer) (*podCheckpointLogsArchive, error) {
	sources := make([]podCheckpointLogSource, 0, len(containers))
	for _, selected := range containers {
		container, err := c.containerStore.Get(selected.ID)
		if err != nil {
			return nil, err
		}
		source := podCheckpointLogSource{Name: selected.Name}
		if container.LogPath != "" {
			if container.IO == nil {
				return nil, fmt.Errorf("container %q has no active log IO: %w", selected.Name, errdefs.ErrFailedPrecondition)
			}
			reader, size, err := container.IO.SnapshotLog(ctx)
			if err != nil {
				return nil, fmt.Errorf("snapshot container %q log: %w", selected.Name, err)
			}
			defer reader.Close()
			source.Reader, source.Size = reader, size
		}
		sources = append(sources, source)
	}
	// Backends can resume the source before returning. Seal the history first
	// so output produced after the process snapshot cannot enter the archive.
	return stagePodCheckpointLogs(ctx, output, sources)
}

// RestorePod owns sandbox and container creation and asks the selected
// controller to prepare those resources from its checkpoint format.
func (c *criService) restorePod(ctx context.Context, r *runtime.RestorePodRequest) (*runtime.RestorePodResponse, error) {
	if r == nil {
		return nil, fmt.Errorf("restore request is required: %w", errdefs.ErrInvalidArgument)
	}
	if err := requirePodCheckpointDeadline(ctx, "pod restore"); err != nil {
		return nil, err
	}
	if err := c.checkPodCheckpointSupport(); err != nil {
		return nil, fmt.Errorf("pod restore is unavailable: %w", err)
	}

	opts, err := restoreOptionsFromCRI(r)
	opts.OperationID = podoperation.ID(ctx)
	if err != nil {
		return nil, err
	}
	ociRuntime, err := c.config.GetSandboxRuntime(r.GetConfig(), r.GetRuntimeHandler())
	if err != nil {
		return nil, fmt.Errorf("failed to resolve restore runtime handler %q: %w", r.GetRuntimeHandler(), err)
	}
	// Check everything that is cheap to check before creating anything.
	controller, err := c.checkpointController(ociRuntime.Sandboxer, "restore")
	if err != nil {
		return nil, err
	}

	if podoperation.ID(ctx) != "" {
		if operations, ok := controller.(sandbox.CheckpointOperationController); !ok || !operations.PodOperationCancellationSupported() {
			return nil, fmt.Errorf("sandbox controller %q does not support Pod operation cancellation: %w", ociRuntime.Sandboxer, errdefs.ErrNotImplemented)
		}
		selected := sandbox.RuntimeOpts{Name: ociRuntime.Type}
		if ociRuntime.Path != "" {
			selected.Name = ociRuntime.Path
		}
		options, err := criconfig.GenerateRuntimeOptions(ociRuntime)
		if err != nil {
			return nil, err
		}
		if options != nil {
			selected.Options, err = typeurl.MarshalAny(options)
			if err != nil {
				return nil, err
			}
		}
		if err := requireControllerCheckpointCapabilities(ctx, controller, selected, r.GetRuntimeHandler(), ""); err != nil {
			return nil, err
		}
	}
	if err := c.resolveRestoreImages(r, opts.Containers); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(opts.Containers))
	for _, container := range opts.Containers {
		names = append(names, container.Name)
	}
	opts.CheckpointPath, err = publishedPodCheckpointPath(opts.CheckpointPath)
	if err != nil {
		return nil, fmt.Errorf("read Pod checkpoint logs: %w", err)
	}
	logs, err := loadPodCheckpointLogs(ctx, opts.CheckpointPath, names)
	if err != nil {
		return nil, fmt.Errorf("read Pod checkpoint logs: %w", err)
	}
	defer logs.Close()
	return restorePodResources(ctx, r, opts, controller, c, ociRuntime.Sandboxer != string(criconfig.ModePodSandbox), logs)
}

// podRestoreOperations is the CRI-owned side of the restore transaction. It is
// deliberately kept on this side of CheckpointController so no CRI lifecycle
// callbacks or stores cross the controller boundary.
type podRestoreOperations interface {
	runPodSandboxForRestore(context.Context, *runtime.RunPodSandboxRequest, *nativePodRestore, ...sandbox.PrepareRestoreOptions) (*runtime.RunPodSandboxResponse, error)
	commitPodRestore(context.Context, string) error
	createContainerForRestore(context.Context, *runtime.CreateContainerRequest, string) (*runtime.CreateContainerResponse, error)
	RemovePodSandbox(context.Context, *runtime.RemovePodSandboxRequest) (*runtime.RemovePodSandboxResponse, error)
	saveContainerTaskCheckpoint(string, string) error
	prepareContainerTaskForRestore(context.Context, string) error
	containerImageRefForRestore(string) (string, error)
	deleteTaskCheckpoint(context.Context, string) error
	containerLogPathsForRestore(string) (string, string, error)
}

func restorePodResources(
	ctx context.Context,
	request *runtime.RestorePodRequest,
	opts sandbox.PodRestoreOptions,
	controller sandbox.Controller,
	operations podRestoreOperations,
	nativeRuntime bool,
	logs *podCheckpointLogHistory,
) (_ *runtime.RestorePodResponse, retErr error) {
	if len(request.GetContainerConfigs()) != len(opts.Containers) {
		return nil, fmt.Errorf("restore options contain %d containers, but request contains %d", len(opts.Containers), len(request.GetContainerConfigs()))
	}
	prepare := sandbox.PrepareRestoreOptions{
		OperationID: opts.OperationID, CheckpointPath: opts.CheckpointPath, Options: opts.Options,
		SandboxConfig: opts.SandboxConfig, Containers: opts.Containers, RuntimeHandler: request.GetRuntimeHandler(),
	}
	var native *nativePodRestore
	if nativeRuntime {
		native = &nativePodRestore{}
		for _, container := range opts.Containers {
			native.containers = append(native.containers, sandbox.RestoreContainer{ID: ctrdutil.GenerateID(), Name: container.Name})
		}
	}
	runResponse, err := operations.runPodSandboxForRestore(ctx, &runtime.RunPodSandboxRequest{Config: request.GetConfig(), RuntimeHandler: request.GetRuntimeHandler()}, native, prepare)

	if err != nil {
		return nil, fmt.Errorf("failed to create sandbox for restore: %w", err)
	}
	sandboxID := runResponse.GetPodSandboxId()
	if sandboxID == "" {
		return nil, errors.New("failed to create sandbox for restore: runtime returned an empty sandbox ID")
	}

	rollback := true
	var taskCheckpoints []string
	defer func() {
		if !rollback {
			return
		}
		// The cancellation owner runs after Run returns and joins the backend
		// before removing inputs or resources that a delayed restore may use.
		if podoperation.ID(ctx) != "" {
			return
		}
		if err := podoperation.CheckJoined(ctx); err != nil {
			retErr = errors.Join(retErr, err)
			return
		}
		cleanupCtx, cancel := ctrdutil.DeferContext()
		cleanupCtx = podoperation.WithCleanup(cleanupCtx, ctx)
		defer cancel()
		for _, image := range taskCheckpoints {
			if image == "" {
				continue
			}
			if err := operations.deleteTaskCheckpoint(cleanupCtx, image); err != nil && !errdefs.IsNotFound(err) {
				retErr = errors.Join(retErr, fmt.Errorf("failed to remove prepared task checkpoint image %q: %w", image, err))
			}
		}
		if err := podoperation.Join(cleanupCtx, func(joined context.Context) error {
			_, err := operations.RemovePodSandbox(joined, &runtime.RemovePodSandboxRequest{PodSandboxId: sandboxID})
			return err
		}); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("failed to roll back restored sandbox %q: %w", sandboxID, err))
		}
	}()

	response := &runtime.RestorePodResponse{PodSandboxId: sandboxID}
	seenContainerIDs := make(map[string]struct{}, len(opts.Containers))
	for i, config := range request.GetContainerConfigs() {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("pod restore aborted before creating container %q: %w", opts.Containers[i].Name, err)
		}
		var destinationID string
		if native != nil {
			destinationID = native.containers[i].ID
		}
		var createResponse *runtime.CreateContainerResponse
		err := podoperation.Join(ctx, func(joined context.Context) error {
			var err error
			createResponse, err = operations.createContainerForRestore(joined, &runtime.CreateContainerRequest{PodSandboxId: sandboxID, Config: config, SandboxConfig: request.GetConfig()}, destinationID)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create restored container %q: %w", opts.Containers[i].Name, err)
		}
		containerID := createResponse.GetContainerId()
		if destinationID != "" && destinationID != containerID {
			return nil, fmt.Errorf("runtime allocated container %q instead of restored container %q: %w", containerID, destinationID, errdefs.ErrFailedPrecondition)
		}
		if containerID == "" {
			return nil, fmt.Errorf("failed to create restored container %q: runtime returned an empty container ID", opts.Containers[i].Name)
		}
		if _, ok := seenContainerIDs[containerID]; ok {
			return nil, fmt.Errorf("failed to create restored container %q: runtime returned duplicate container ID %q", opts.Containers[i].Name, containerID)
		}
		seenContainerIDs[containerID] = struct{}{}
		opts.Containers[i].ID = containerID
		imageRef, err := operations.containerImageRefForRestore(containerID)
		if err != nil {
			return nil, fmt.Errorf("failed to read restored container %q image identity: %w", opts.Containers[i].Name, err)
		}
		if imageRef == "" {
			return nil, fmt.Errorf("restored container %q has no resolved image identity: %w", opts.Containers[i].Name, errdefs.ErrFailedPrecondition)
		}
		if prepared := opts.Containers[i].ImageRef; prepared != "" && imageRef != prepared {
			return nil, fmt.Errorf("restored container %q image identity changed from %q to %q after sandbox preparation: %w", opts.Containers[i].Name, prepared, imageRef, errdefs.ErrFailedPrecondition)
		}
		opts.Containers[i].ImageRef = imageRef
		response.RestoredContainers = append(response.RestoredContainers, &runtime.RestoredContainer{
			Name:        opts.Containers[i].Name,
			ContainerId: containerID,
		})
	}

	var result sandbox.PodRestoreResult
	if native != nil {
		for _, container := range native.containers {
			result.RestoredContainers = append(result.RestoredContainers, sandbox.RestoredContainer{ID: container.ID, Name: container.Name})
		}
	} else {
		err = podoperation.Join(ctx, func(joined context.Context) error {
			var err error
			preparer, ok := controller.(sandbox.CheckpointController)
			if !ok {
				return fmt.Errorf("sandbox controller cannot prepare restored containers: %w", errdefs.ErrNotImplemented)
			}
			result, err = preparer.PrepareRestoreContainers(joined, sandboxID, opts)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	for _, container := range result.RestoredContainers {
		if container.TaskCheckpointImage != "" {
			taskCheckpoints = append(taskCheckpoints, container.TaskCheckpointImage)
		}
	}
	prepared, err := validateRestoreResult(opts.Containers, result)
	if err != nil {
		return nil, err
	}
	for _, container := range opts.Containers {
		image := prepared[container.Name]
		if err := operations.saveContainerTaskCheckpoint(container.ID, image); err != nil {
			return nil, fmt.Errorf("failed to save task checkpoint image for container %q: %w", container.ID, err)
		}
	}

	if logs != nil {
		for _, container := range opts.Containers {
			path, ownerPath, err := operations.containerLogPathsForRestore(container.ID)
			if err != nil {
				return nil, fmt.Errorf("read restored container %q log path: %w", container.Name, err)
			}
			log, err := logs.Restore(ctx, container.Name, path, ownerPath)
			if err != nil {
				return nil, fmt.Errorf("restore container %q log: %w", container.Name, err)
			}
			if log != nil {
				log.Close()
			}
		}
	}

	for _, container := range opts.Containers {
		if err := podoperation.Join(ctx, func(joined context.Context) error {
			return operations.prepareContainerTaskForRestore(joined, container.ID)
		}); err != nil {
			return nil, fmt.Errorf("failed to prepare restored task %q: %w", container.Name, err)
		}
	}

	if err := operations.commitPodRestore(ctx, sandboxID); err != nil {
		return nil, fmt.Errorf("commit Pod restore: %w", err)
	}
	rollback = false
	return response, nil
}

func (c *criService) saveContainerTaskCheckpoint(containerID, image string) error {
	cntr, err := c.containerStore.Get(containerID)
	if err != nil {
		return err
	}
	return cntr.Status.UpdateSync(func(status containerstore.Status) (containerstore.Status, error) {
		if !status.RestorePending || status.State() != runtime.ContainerState_CONTAINER_CREATED || status.Removing || status.Starting {
			return status, fmt.Errorf("container %q is no longer awaiting restore preparation: %w", containerID, errdefs.ErrFailedPrecondition)
		}
		status.TaskCheckpointImage = image
		return status, nil
	})
}

func (c *criService) containerImageRefForRestore(containerID string) (string, error) {
	cntr, err := c.containerStore.Get(containerID)
	if err != nil {
		return "", err
	}
	return cntr.ImageRef, nil
}

func (c *criService) containerLogPathsForRestore(containerID string) (string, string, error) {
	container, err := c.containerStore.Get(containerID)
	if err != nil {
		return "", "", err
	}
	return container.LogPath, filepath.Join(c.getContainerRootDir(containerID), "restore-log.json"), nil
}

func (c *criService) deleteTaskCheckpoint(ctx context.Context, image string) error {
	return c.client.ImageService().Delete(ctx, image, images.SynchronousDelete())
}

func (c *criService) checkpointController(sandboxer, operation string) (sandbox.Controller, error) {
	controller, err := c.sandboxService.SandboxController(sandboxer)
	if err != nil {
		return nil, err
	}
	_, ok := controller.(sandbox.CheckpointOperationController)
	if !ok {
		return nil, fmt.Errorf("sandbox controller %q does not support Pod %s: %w", sandboxer, operation, errdefs.ErrNotImplemented)
	}
	return controller, nil
}

// checkpointOptions validates the selected containers and supplies their CRI
// configuration and status. Controllers also check their runtime-specific state.
func (c *criService) checkpointOptions(ctx context.Context, sb sandboxstore.Sandbox, r *runtime.CheckpointPodRequest) (sandbox.PodCheckpointOptions, []string, error) {
	if len(r.GetContainerIds()) == 0 {
		return sandbox.PodCheckpointOptions{}, nil, fmt.Errorf("at least one container ID is required for checkpoint: %w", errdefs.ErrInvalidArgument)
	}
	if r.GetOutputPath() == "" {
		return sandbox.PodCheckpointOptions{}, nil, fmt.Errorf("checkpoint output path is required: %w", errdefs.ErrInvalidArgument)
	}
	if !filepath.IsAbs(r.GetOutputPath()) {
		return sandbox.PodCheckpointOptions{}, nil, fmt.Errorf("checkpoint output path %q must be absolute: %w", r.GetOutputPath(), errdefs.ErrInvalidArgument)
	}
	sandboxConfig, err := typeurl.MarshalAny(sb.Config)
	if err != nil {
		return sandbox.PodCheckpointOptions{}, nil, fmt.Errorf("failed to encode sandbox checkpoint config: %w", err)
	}
	opts := sandbox.PodCheckpointOptions{
		OperationID:   podoperation.ID(ctx),
		OutputPath:    r.GetOutputPath(),
		SandboxConfig: sandboxConfig,
		Containers:    make([]sandbox.PodCheckpointContainer, 0, len(r.GetContainerIds())),
		Options:       r.GetOptions(),
	}
	containerIDs := make([]string, 0, len(r.GetContainerIds()))
	for _, requestedID := range r.GetContainerIds() {
		if requestedID == "" {
			return sandbox.PodCheckpointOptions{}, nil, fmt.Errorf("checkpoint container ID must not be empty: %w", errdefs.ErrInvalidArgument)
		}
		cntr, err := c.containerStore.Get(requestedID)
		if err != nil {
			return sandbox.PodCheckpointOptions{}, nil, fmt.Errorf("failed to find checkpoint container %q: %w", requestedID, err)
		}
		if cntr.SandboxID != sb.ID {
			return sandbox.PodCheckpointOptions{}, nil, fmt.Errorf("checkpoint container %q does not belong to sandbox %q: %w", cntr.ID, sb.ID, errdefs.ErrInvalidArgument)
		}
		if state := cntr.Status.Get().State(); state != runtime.ContainerState_CONTAINER_RUNNING {
			return sandbox.PodCheckpointOptions{}, nil, fmt.Errorf("checkpoint container %q must be running, found state %s: %w", cntr.ID, state, errdefs.ErrFailedPrecondition)
		}
		// Truncated IDs can name the same container twice, which would make
		// the container reservation conflict with itself.
		if slices.Contains(containerIDs, cntr.ID) {
			return sandbox.PodCheckpointOptions{}, nil, fmt.Errorf("container %q is selected more than once: %w", cntr.ID, errdefs.ErrInvalidArgument)
		}
		config, err := typeurl.MarshalAny(cntr.Config)
		if err != nil {
			return sandbox.PodCheckpointOptions{}, nil, fmt.Errorf("failed to encode checkpoint container %q config: %w", cntr.ID, err)
		}
		// The pause controller verifies ImageRef against the restored
		// container, so record the image config digest rather than the
		// repository digest that ContainerStatus reports.
		criStatus, err := toCRIContainerStatus(ctx, cntr, cntr.Config.GetImage(), cntr.ImageRef, cntr.ImageRef)
		if err != nil {
			return sandbox.PodCheckpointOptions{}, nil, fmt.Errorf("failed to get checkpoint container %q status: %w", cntr.ID, err)
		}
		status, err := typeurl.MarshalAny(criStatus)
		if err != nil {
			return sandbox.PodCheckpointOptions{}, nil, fmt.Errorf("failed to encode checkpoint container %q status: %w", cntr.ID, err)
		}
		opts.Containers = append(opts.Containers, sandbox.PodCheckpointContainer{
			ID:     cntr.ID,
			Name:   cntr.Config.GetMetadata().GetName(),
			Config: config,
			Status: status,
		})
		containerIDs = append(containerIDs, cntr.ID)
	}
	return opts, containerIDs, nil
}

func (c *criService) checkPodCheckpointSupport() error {
	if !c.config.CheckpointRestoreEnabled() {
		return fmt.Errorf("checkpoint/restore support is disabled by configuration: %w", errdefs.ErrFailedPrecondition)
	}
	return nil
}

func restoreOptionsFromCRI(r *runtime.RestorePodRequest) (sandbox.PodRestoreOptions, error) {
	if r.GetCheckpointPath() == "" {
		return sandbox.PodRestoreOptions{}, fmt.Errorf("checkpoint path is required: %w", errdefs.ErrInvalidArgument)
	}
	if !filepath.IsAbs(r.GetCheckpointPath()) {
		return sandbox.PodRestoreOptions{}, fmt.Errorf("checkpoint path %q must be absolute: %w", r.GetCheckpointPath(), errdefs.ErrInvalidArgument)
	}
	if r.GetConfig() == nil {
		return sandbox.PodRestoreOptions{}, fmt.Errorf("pod sandbox config is required for restore: %w", errdefs.ErrInvalidArgument)
	}
	if len(r.GetContainerConfigs()) == 0 {
		return sandbox.PodRestoreOptions{}, fmt.Errorf("at least one container config is required for restore: %w", errdefs.ErrInvalidArgument)
	}
	sandboxConfig, err := typeurl.MarshalAny(r.GetConfig())
	if err != nil {
		return sandbox.PodRestoreOptions{}, fmt.Errorf("failed to encode sandbox restore config: %w", err)
	}
	opts := sandbox.PodRestoreOptions{

		CheckpointPath: r.GetCheckpointPath(),
		Options:        r.GetOptions(),
		SandboxConfig:  sandboxConfig,
		Containers:     make([]sandbox.PodRestoreContainer, 0, len(r.GetContainerConfigs())),
	}
	seenNames := make(map[string]struct{}, len(r.GetContainerConfigs()))
	for i, config := range r.GetContainerConfigs() {
		if config == nil {
			return sandbox.PodRestoreOptions{}, fmt.Errorf("container config at index %d is required: %w", i, errdefs.ErrInvalidArgument)
		}
		name := config.GetMetadata().GetName()
		if name == "" {
			return sandbox.PodRestoreOptions{}, fmt.Errorf("container config at index %d has no metadata name: %w", i, errdefs.ErrInvalidArgument)
		}
		if _, ok := seenNames[name]; ok {
			return sandbox.PodRestoreOptions{}, fmt.Errorf("container config name %q is duplicated: %w", name, errdefs.ErrInvalidArgument)
		}
		seenNames[name] = struct{}{}
		if config.GetImage().GetImage() == "" {
			return sandbox.PodRestoreOptions{}, fmt.Errorf("container config %q has no image: %w", name, errdefs.ErrInvalidArgument)
		}
		encoded, err := typeurl.MarshalAny(config)
		if err != nil {
			return sandbox.PodRestoreOptions{}, fmt.Errorf("failed to encode sandbox restore container config at index %d: %w", i, err)
		}
		opts.Containers = append(opts.Containers, sandbox.PodRestoreContainer{
			Name:   name,
			Config: encoded,
		})
	}
	return opts, nil
}

// resolveRestoreImages supplies immutable image identities before the controller
// prepares its sandbox. The kubelet has already applied its image pull policy.
func (c *criService) resolveRestoreImages(r *runtime.RestorePodRequest, containers []sandbox.PodRestoreContainer) error {
	if len(containers) != len(r.GetContainerConfigs()) {
		return fmt.Errorf("restore image resolution requires %d containers, got %d: %w", len(r.GetContainerConfigs()), len(containers), errdefs.ErrInvalidArgument)
	}
	for i, config := range r.GetContainerConfigs() {
		image := config.GetImage().GetImage()
		resolved, err := c.LocalResolve(image)
		if err != nil {
			if errdefs.IsNotFound(err) {
				return fmt.Errorf("restore image %q is not present; it must be pulled before RestorePod: %w", image, errdefs.ErrFailedPrecondition)
			}
			return fmt.Errorf("failed to resolve restore image %q: %w", image, err)
		}
		if resolved.ID == "" {
			return fmt.Errorf("restore image %q has no resolved image identity: %w", image, errdefs.ErrFailedPrecondition)
		}
		containers[i].ImageRef = resolved.ID
	}
	return nil
}

func validateRestoreResult(containers []sandbox.PodRestoreContainer, result sandbox.PodRestoreResult) (map[string]string, error) {
	if len(result.RestoredContainers) != len(containers) {
		return nil, fmt.Errorf("sandbox controller prepared %d containers, expected %d", len(result.RestoredContainers), len(containers))
	}
	expected := make(map[string]string, len(containers))
	for _, container := range containers {
		expected[container.Name] = container.ID
	}

	prepared := make(map[string]string, len(result.RestoredContainers))
	for i, container := range result.RestoredContainers {
		if container.Name == "" {
			return nil, fmt.Errorf("sandbox controller restore result at index %d has no container name", i)
		}
		containerID, ok := expected[container.Name]
		if !ok {
			return nil, fmt.Errorf("sandbox controller prepared unexpected container %q", container.Name)
		}
		if _, ok := prepared[container.Name]; ok {
			return nil, fmt.Errorf("sandbox controller prepared container %q more than once", container.Name)
		}
		if container.ID == "" {
			return nil, fmt.Errorf("sandbox controller restore result for container %q has no container ID", container.Name)
		}
		if container.ID != containerID {
			return nil, fmt.Errorf("sandbox controller prepared container %q with ID %q, expected %q", container.Name, container.ID, containerID)
		}

		prepared[container.Name] = container.TaskCheckpointImage
	}
	return prepared, nil
}

func requirePodCheckpointDeadline(ctx context.Context, operation string) error {
	if ctx == nil {
		return fmt.Errorf("%s requires a non-nil context with a finite deadline: %w", operation, errdefs.ErrInvalidArgument)
	}
	if _, ok := ctx.Deadline(); !ok {
		return fmt.Errorf("%s requires a finite context deadline: %w", operation, errdefs.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s cannot start: %w", operation, err)
	}
	return nil
}

func (c *criService) reserveContainerCheckpoints(containerIDs []string) (func(), error) {
	reserved := make([]string, 0, len(containerIDs))
	release := func() {
		for i := len(reserved) - 1; i >= 0; i-- {
			c.containerCheckpointsInProgress.Delete(reserved[i])
		}
	}
	for _, containerID := range containerIDs {
		if _, loaded := c.containerCheckpointsInProgress.LoadOrStore(containerID, struct{}{}); loaded {
			release()
			return nil, fmt.Errorf("checkpoint for container %q is already in progress: %w", containerID, errdefs.ErrAlreadyExists)
		}
		reserved = append(reserved, containerID)
	}
	return release, nil
}

// Discover support for this handler before allocating destination resources.
func requireControllerCheckpointCapabilities(ctx context.Context, controller sandbox.Controller, selected sandbox.RuntimeOpts, handler, sandboxID string) error {
	if _, ok := controller.(sandbox.CheckpointQuiesceController); !ok {
		return fmt.Errorf("sandbox controller does not support normal Pod operation retirement: %w", errdefs.ErrNotImplemented)
	}
	provider, ok := controller.(sandbox.CheckpointCapabilityController)
	if !ok {
		return fmt.Errorf("runtime %q has no Pod checkpoint capability discovery: %w", selected.Name, errdefs.ErrNotImplemented)
	}
	capabilities, err := provider.CheckpointCapabilities(ctx, selected, handler, sandboxID)
	if err != nil {
		return fmt.Errorf("query Pod checkpoint capabilities for runtime %q: %w", selected.Name, err)
	}
	supported := capabilities.Checkpoint && capabilities.OperationCancellation && capabilities.CheckpointStorageIsolation
	if sandboxID == "" {
		supported = capabilities.Restore && capabilities.OperationCancellation && capabilities.PrepareRestore && capabilities.DeferredStart
	}
	if !supported {
		return fmt.Errorf("runtime %q does not support the requested Pod checkpoint/restore lifecycle: %w", selected.Name, errdefs.ErrNotImplemented)
	}
	return nil
}

// nativePodRestore retains the destination IDs across sandbox restore and CRI
// container creation. The tasks remain prepared until StartContainer.
type nativePodRestore struct {
	containers []sandbox.RestoreContainer
}

func (n *nativePodRestore) restore(ctx context.Context, ctrl sandbox.Controller, id string, prepare sandbox.PrepareRestoreOptions) (sandbox.ControllerInstance, error) {
	extension, err := typeurl.MarshalAny(prepare.ToProto())
	if err != nil {
		return sandbox.ControllerInstance{}, err
	}
	result, err := ctrl.Restore(ctx, id, sandbox.RestoreOptions{
		Path:        prepare.CheckpointPath,
		Containers:  n.containers,
		Annotations: prepare.Options,
		Extensions:  map[string]typeurl.Any{sandbox.PodRestoreExtension: extension},
	})
	return result.ControllerInstance, err
}
