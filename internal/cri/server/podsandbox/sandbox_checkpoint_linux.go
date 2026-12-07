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

package podsandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"

	tasksapi "github.com/containerd/containerd/api/services/tasks/v1"
	apitypes "github.com/containerd/containerd/api/types"
	runcoptions "github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	imagearchive "github.com/containerd/containerd/v2/core/images/archive"
	"github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/internal/cri/server/podoperation"
	ctrdutil "github.com/containerd/containerd/v2/internal/cri/util"
	"github.com/containerd/containerd/v2/pkg/archive"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/containerd/v2/pkg/protobuf/proto"
	"github.com/containerd/containerd/v2/pkg/rootfs"
	shimpodoperation "github.com/containerd/containerd/v2/pkg/shim/podoperation"
	"github.com/containerd/containerd/v2/plugins"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/containerd/v2/plugins/diff/walking"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/containerd/platforms"
	"github.com/containerd/typeurl/v2"
	digest "github.com/opencontainers/go-digest"
	imagespecversion "github.com/opencontainers/image-spec/specs-go"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/opencontainers/selinux/go-selinux/label"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/anypb"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// podCheckpointState holds the in-memory state of Pod checkpoint and
// restore operations and their recovery.
type podCheckpointState struct {
	checkCriuOnce sync.Once
	checkCriuErr  error

	// podCheckpointsInProgress is keyed by podCheckpointKey.
	podCheckpointsInProgress sync.Map

	// Task recovery progress is retained under the sandbox reservation so a
	// failed marker write cannot authorize replay of successful resumes.
	podCheckpointRecoveries sync.Map

	recoveryMu      sync.Mutex
	recoveryRunning bool
	recoveryPending bool
}

const (
	podCheckpointManifestVersion = 2
	podCheckpointManifestFile    = "checkpoint-manifest.json"
	podCheckpointConfigFile      = "pod-config.json"
	checkpointArchiveTempPrefix  = ".checkpoint-image-"
	checkpointMetadataTempPrefix = ".checkpoint-metadata-"
	checkpointWorkDirPrefix      = ".checkpoint-work-"
	checkpointRuntimeNameLabel   = "io.containerd.checkpoint.runtime"
	checkpointSnapshotterLabel   = "io.containerd.checkpoint.snapshotter"

	maxPodCheckpointManifestSize = 16 << 20
	maxPodCheckpointConfigSize   = 4 << 20
	maxCheckpointIndexSize       = 4 << 20
	maxCheckpointArchiveSize     = 1 << 40
	maxPodCheckpointContainers   = 1024
)

type podCheckpointManifest struct {
	Version    int                              `json:"version"`
	SandboxID  string                           `json:"sandboxId"`
	Containers []podCheckpointManifestContainer `json:"containers"`
}

type podCheckpointManifestContainer struct {
	Name    string          `json:"name"`
	ID      string          `json:"id"`
	Archive string          `json:"archive"`
	Config  json.RawMessage `json:"config"`
	Status  json.RawMessage `json:"status"`
}

type checkpointContainer struct {
	id        string
	name      string
	config    *runtime.ContainerConfig
	manifest  podCheckpointManifestContainer
	container client.Container
	task      client.Task
}

func (c *CheckpointService) checkCriu() error {
	c.checkCriuOnce.Do(func() {
		if err := ctrdutil.CheckCriu(c.shimPath); err != nil {
			c.checkCriuErr = fmt.Errorf("%w: %w", err, errdefs.ErrFailedPrecondition)
		}
	})
	return c.checkCriuErr
}

func (c *CheckpointService) CheckpointPod(ctx context.Context, sandboxID string, opts sandbox.PodCheckpointOptions) (retErr error) {
	if sandboxID == "" {
		return fmt.Errorf("sandbox ID is required for checkpoint: %w", errdefs.ErrInvalidArgument)
	}
	namespace, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	if err := validatePodCheckpointOptions(opts.Options); err != nil {
		return err
	}
	key := podCheckpointKey(namespace, sandboxID)
	if _, loaded := c.podCheckpointsInProgress.LoadOrStore(key, struct{}{}); loaded {
		return fmt.Errorf("checkpoint for pod sandbox %q is already in progress: %w", sandboxID, errdefs.ErrAlreadyExists)
	}
	defer c.podCheckpointsInProgress.Delete(key)

	if err := c.recoverStalePodCheckpointMarker(ctx, namespace, sandboxID); err != nil {
		return err
	}
	output, err := openPodCheckpointOutput(opts.OutputPath, true)
	if err != nil {
		return err
	}
	defer output.Close()
	if err := c.checkCheckpointOutputReservation(output); err != nil {
		return err
	}
	outputPath := output.path

	sandboxConfig, containers, err := c.prepareCheckpointContainers(ctx, sandboxID, opts)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(containers))
	for _, container := range containers {
		ids = append(ids, container.id)
	}
	if podoperation.ID(ctx) != "" {
		if err := c.checkPodOperationShim(ctx, sandboxID, true, ids...); err != nil {
			return err
		}
	}
	// Check CRIU after the runtimes, so a runtime this backend cannot
	// checkpoint is reported as such rather than as missing CRIU.
	if err := c.checkCriu(); err != nil {
		return err
	}
	freezer, err := loadPodCgroupFreezer(sandboxConfig.GetLinux().GetCgroupParent())
	if err != nil {
		return err
	}

	configData, err := marshalCheckpointMetadata(podCheckpointConfigFile, sandboxConfig, maxPodCheckpointConfigSize)
	if err != nil {
		return err
	}
	manifest := podCheckpointManifest{
		Version:    podCheckpointManifestVersion,
		SandboxID:  sandboxID,
		Containers: make([]podCheckpointManifestContainer, 0, len(containers)),
	}
	for _, container := range containers {
		manifest.Containers = append(manifest.Containers, container.manifest)
	}
	manifestData, err := marshalCheckpointMetadata(podCheckpointManifestFile, manifest, maxPodCheckpointManifestSize)
	if err != nil {
		return err
	}
	containerIDs := make([]string, 0, len(containers))
	tasks := make([]podCheckpointRuntimeTask, 0, len(containers))
	for _, container := range containers {
		containerIDs = append(containerIDs, container.id)
		tasks = append(tasks, container.task)
	}
	marker := podCheckpointRecoveryMarker{
		Version:      podCheckpointMarkerVersion,
		OperationID:  podoperation.ID(ctx),
		Namespace:    namespace,
		SandboxID:    sandboxID,
		CgroupParent: sandboxConfig.GetLinux().GetCgroupParent(),
		ContainerIDs: containerIDs,
		OutputPath:   outputPath,
		OutputDevice: output.device,
		OutputInode:  output.inode,
	}
	markerActive, markerErr := c.beginPodCheckpoint(ctx, freezer, marker)
	var recovery podCheckpointTaskRecovery
	if markerActive {
		c.podCheckpointRecoveries.Store(key, &recovery)
	}
	tasksResumed := false
	defer func() {
		if !markerActive {
			return
		}
		retErr = errors.Join(retErr, c.finishPodCheckpoint(ctx, marker, &recovery, tasksResumed, output))
	}()
	if markerErr != nil {
		return markerErr
	}
	// Record cleanup ownership before creating any checkpoint output.
	if err := output.writeMetadata(podCheckpointConfigFile, configData); err != nil {
		return fmt.Errorf("failed to write sandbox config: %w", err)
	}

	err = podoperation.Join(ctx, func(joined context.Context) error {
		var err error
		recovery, err = pausePodCheckpointTasks(joined, freezer, tasks)
		return err
	})
	if err != nil {
		return err
	}

	checkpointImages := make([]*podCheckpointImage, 0, len(containers))
	for _, container := range containers {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("pod checkpoint aborted: %w", err)
		}
		image, err := c.createContainerCheckpointImage(ctx, container, outputPath)
		if err != nil {
			return fmt.Errorf("failed to checkpoint container %q: %w", container.name, err)
		}
		checkpointImages = append(checkpointImages, image)
	}

	cleanupCtx, cancel := podCheckpointCleanupContext(namespace)
	if id := podoperation.ID(ctx); id != "" {
		cleanupCtx = shimpodoperation.With(cleanupCtx, shimpodoperation.Checkpoint, id)
	}
	if err := podoperation.Join(podoperation.WithCleanup(cleanupCtx, ctx), func(joined context.Context) error { return recovery.recover(joined) }); err != nil {
		cancel()
		return fmt.Errorf("failed to resume pod after checkpoint: %w", err)
	}
	cancel()
	if err := c.markPodCheckpointResumed(marker); err != nil {
		return err
	}
	tasksResumed = true

	// Exporting the content-addressed checkpoint images does not require the
	// processes to remain paused. Keep this work outside the Pod freeze window.
	for i, container := range containers {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("pod checkpoint export aborted: %w", err)
		}
		if err := output.writeAtomic(container.manifest.Archive, checkpointArchiveTempPrefix, func(w io.Writer) error {
			return imagearchive.Export(ctx, checkpointImages[i].store, w,
				imagearchive.WithManifest(checkpointImages[i].descriptor),
				imagearchive.WithSkipDockerManifest(),
			)
		}); err != nil {
			return fmt.Errorf("failed to export checkpoint for container %q: %w", container.name, err)
		}
	}

	if err := output.verifyPath(); err != nil {
		return err
	}
	if err := output.writeMetadata(podCheckpointManifestFile, manifestData); err != nil {
		return fmt.Errorf("failed to write checkpoint manifest: %w", err)
	}
	return nil
}

func (c *CheckpointService) finishPodCheckpoint(ctx context.Context, marker podCheckpointRecoveryMarker, recovery *podCheckpointTaskRecovery, tasksResumed bool, output *podCheckpointOutput) error {
	if err := podoperation.CheckJoined(ctx); err != nil {
		return err
	}
	cleanupCtx, cancel := podCheckpointCleanupContext(marker.Namespace)
	defer cancel()
	cleanupCtx = podoperation.WithCleanup(cleanupCtx, ctx)
	if marker.OperationID != "" {
		cleanupCtx = shimpodoperation.With(cleanupCtx, shimpodoperation.Checkpoint, marker.OperationID)
	}
	err := podoperation.Join(cleanupCtx, recovery.recover)
	if err == nil && !tasksResumed {
		err = c.markPodCheckpointResumed(marker)
	}
	if err == nil {
		err = c.finishPodCheckpointCleanupAt(cleanupCtx, marker, output)
	}
	if err != nil {
		if marker.OperationID != "" {
			// Only the operation owner can settle native work and retry cleanup.
			return fmt.Errorf("finish Pod checkpoint for sandbox %q: %w", marker.SandboxID, err)
		}
		log.G(ctx).WithError(err).WithField("sandbox", marker.SandboxID).Error("Failed to finish Pod checkpoint")
		c.RecoverInBackground()
	}
	return nil
}

// Apply the restore reader's bounds before freezing any tasks.
func marshalCheckpointMetadata(name string, value any, limit int) ([]byte, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("marshal %s: %w", name, err)
	}
	if len(data) > limit {
		return nil, fmt.Errorf("%s size %d exceeds limit %d: %w", name, len(data), limit, errdefs.ErrInvalidArgument)
	}
	return data, nil
}

// podCheckpointCleanupContext returns a context for cleanup that must run even
// when the request context is canceled, in the namespace of the request.
func podCheckpointCleanupContext(namespace string) (context.Context, context.CancelFunc) {
	ctx, cancel := ctrdutil.DeferContext()
	return namespaces.WithNamespace(ctx, namespace), cancel
}

func (c *CheckpointService) prepareCheckpointContainers(ctx context.Context, sandboxID string, opts sandbox.PodCheckpointOptions) (*runtime.PodSandboxConfig, []checkpointContainer, error) {
	if opts.SandboxConfig == nil {
		return nil, nil, fmt.Errorf("sandbox config is required for checkpoint: %w", errdefs.ErrInvalidArgument)
	}
	sandboxConfig := new(runtime.PodSandboxConfig)
	if err := typeurl.UnmarshalTo(opts.SandboxConfig, sandboxConfig); err != nil {
		return nil, nil, fmt.Errorf("failed to decode sandbox checkpoint config: %v: %w", err, errdefs.ErrInvalidArgument)
	}
	if len(opts.Containers) == 0 {
		return nil, nil, fmt.Errorf("at least one container is required for pod checkpoint: %w", errdefs.ErrInvalidArgument)
	}
	if len(opts.Containers) > maxPodCheckpointContainers {
		return nil, nil, fmt.Errorf("pod checkpoint contains %d containers; maximum is %d: %w", len(opts.Containers), maxPodCheckpointContainers, errdefs.ErrInvalidArgument)
	}
	seenIDs := make(map[string]struct{}, len(opts.Containers))
	seenNames := make(map[string]struct{}, len(opts.Containers))
	containers := make([]checkpointContainer, 0, len(opts.Containers))
	for i, input := range opts.Containers {
		if input.ID == "" {
			return nil, nil, fmt.Errorf("checkpoint container at index %d has no ID: %w", i, errdefs.ErrInvalidArgument)
		}
		if _, ok := seenIDs[input.ID]; ok {
			return nil, nil, fmt.Errorf("checkpoint container ID %q is duplicated: %w", input.ID, errdefs.ErrInvalidArgument)
		}
		seenIDs[input.ID] = struct{}{}
		if input.Name == "" {
			return nil, nil, fmt.Errorf("checkpoint container %q has no name: %w", input.ID, errdefs.ErrInvalidArgument)
		}
		if _, ok := seenNames[input.Name]; ok {
			return nil, nil, fmt.Errorf("checkpoint container name %q is duplicated: %w", input.Name, errdefs.ErrInvalidArgument)
		}
		seenNames[input.Name] = struct{}{}

		config := new(runtime.ContainerConfig)
		if input.Config == nil {
			return nil, nil, fmt.Errorf("checkpoint container %q has no config: %w", input.ID, errdefs.ErrInvalidArgument)
		}
		if err := typeurl.UnmarshalTo(input.Config, config); err != nil {
			return nil, nil, fmt.Errorf("failed to decode checkpoint container %q config: %v: %w", input.ID, err, errdefs.ErrInvalidArgument)
		}
		if config.GetMetadata().GetName() != input.Name {
			return nil, nil, fmt.Errorf("checkpoint container %q config name %q does not match %q: %w", input.ID, config.GetMetadata().GetName(), input.Name, errdefs.ErrInvalidArgument)
		}
		status := new(runtime.ContainerStatus)
		if input.Status == nil {
			return nil, nil, fmt.Errorf("checkpoint container %q has no status: %w", input.ID, errdefs.ErrInvalidArgument)
		}
		if err := typeurl.UnmarshalTo(input.Status, status); err != nil {
			return nil, nil, fmt.Errorf("failed to decode checkpoint container %q status: %v: %w", input.ID, err, errdefs.ErrInvalidArgument)
		}
		if status.GetState() != runtime.ContainerState_CONTAINER_RUNNING {
			return nil, nil, fmt.Errorf("checkpoint container %q must be running, found state %s: %w", input.ID, status.GetState(), errdefs.ErrFailedPrecondition)
		}

		container, err := c.client.LoadContainer(ctx, input.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to load checkpoint container %q: %w", input.ID, err)
		}
		info, err := container.Info(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to inspect checkpoint container %q: %w", input.ID, err)
		}
		if info.SandboxID != sandboxID {
			return nil, nil, fmt.Errorf("checkpoint container %q belongs to sandbox %q, not %q: %w", input.ID, info.SandboxID, sandboxID, errdefs.ErrInvalidArgument)
		}
		if err := c.checkPodCheckpointRuntimeInfo(ctx, input.ID, info.Runtime); err != nil {
			return nil, nil, err
		}
		if err := checkPodCgroupMember(ctx, container, sandboxConfig.GetLinux().GetCgroupParent()); err != nil {
			return nil, nil, err
		}
		task, err := container.Task(ctx, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to load checkpoint task for container %q: %w", input.ID, err)
		}
		taskStatus, err := task.Status(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to inspect checkpoint task for container %q: %w", input.ID, err)
		}
		if taskStatus.Status != client.Running {
			return nil, nil, fmt.Errorf("checkpoint task for container %q must be running, found state %s: %w", input.ID, taskStatus.Status, errdefs.ErrFailedPrecondition)
		}
		configData, err := json.Marshal(config)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal checkpoint container %q config: %w", input.ID, err)
		}
		statusData, err := json.Marshal(status)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal checkpoint container %q status: %w", input.ID, err)
		}
		containers = append(containers, checkpointContainer{
			id:        input.ID,
			name:      input.Name,
			config:    config,
			container: container,
			task:      task,
			manifest: podCheckpointManifestContainer{
				Name:    input.Name,
				ID:      input.ID,
				Archive: checkpointArchiveName(input.ID),
				Config:  configData,
				Status:  statusData,
			},
		})
	}
	// The freezer acts on the cgroup parent from the caller's sandbox config.
	// Check that it is the cgroup the pause container was created in, so a
	// wrong config cannot freeze or thaw an unrelated cgroup subtree.
	sandboxContainer, err := c.client.LoadContainer(ctx, sandboxID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load sandbox container %q: %w", sandboxID, err)
	}
	if err := checkPodCgroupMember(ctx, sandboxContainer, sandboxConfig.GetLinux().GetCgroupParent()); err != nil {
		return nil, nil, err
	}
	return sandboxConfig, containers, nil
}

// A configured executable path is distinct from the shim's canonical runtime
// identity. Query it with its actual options rather than guessing from a name.
func (c *CheckpointService) checkPodCheckpointRuntimeInfo(ctx context.Context, containerID string, selected containers.RuntimeInfo) error {
	if selected.Name == plugins.RuntimeRuncV2 {
		return nil
	}
	if filepath.IsAbs(selected.Name) {
		provider, ok := c.shims.(interface {
			RuntimeInfo(context.Context, *apitypes.RuntimeRequest) (*apitypes.RuntimeInfo, error)
		})
		if ok {
			info, err := provider.RuntimeInfo(ctx, &apitypes.RuntimeRequest{RuntimePath: selected.Name, Options: typeurl.MarshalProto(selected.Options)})
			if err != nil {
				return err
			}
			if info != nil && info.Name == plugins.RuntimeRuncV2 {
				return nil
			}
		}
	}
	return checkPodCheckpointRuntime(containerID, selected.Name)
}

// checkPodCheckpointRuntime rejects runtimes other than the runc v2 shim before
// the Pod is frozen. Other shims need not implement task pause and checkpoint
// in the way this backend uses them: the runsc shim, for example, cannot report
// task state while the Pod cgroup is frozen and does not implement checkpoint.
func checkPodCheckpointRuntime(containerID, runtimeName string) error {
	if runtimeName != plugins.RuntimeRuncV2 {
		return fmt.Errorf("checkpoint container %q uses runtime %q, but the pause-container backend supports only %q: %w", containerID, runtimeName, plugins.RuntimeRuncV2, errdefs.ErrNotImplemented)
	}
	return nil
}

// checkPodCgroupMember checks that a container was created in the pod cgroup.
func checkPodCgroupMember(ctx context.Context, container podCgroupMember, cgroupParent string) error {
	spec, err := container.Spec(ctx)
	if err != nil {
		return fmt.Errorf("failed to read spec of container %q: %w", container.ID(), err)
	}
	var cgroupsPath string
	if spec.Linux != nil {
		cgroupsPath = spec.Linux.CgroupsPath
	}
	if want := getCgroupsPath(cgroupParent, container.ID()); cgroupsPath != want {
		return fmt.Errorf("container %q cgroup %q is not in pod cgroup %q: %w", container.ID(), cgroupsPath, cgroupParent, errdefs.ErrInvalidArgument)
	}
	return nil
}

type podCgroupMember interface {
	ID() string
	Spec(context.Context) (*oci.Spec, error)
}

// podCheckpointImage owns operation-local content. The global content store and
// differ cannot be used here: they would escape the caller's filesystem limit.
type podCheckpointImage struct {
	store      content.Store
	descriptor imagespec.Descriptor
}

func (c *CheckpointService) createContainerCheckpointImage(ctx context.Context, container checkpointContainer, outputPath string) (_ *podCheckpointImage, retErr error) {
	workDir, err := os.MkdirTemp(outputPath, checkpointWorkDirPrefix)
	if err != nil {
		return nil, fmt.Errorf("failed to create checkpoint work directory: %w", err)
	}
	// Recovery owns this directory until native runtime work has joined. A
	// successful image needs its local blobs until export finishes.
	defer func() {
		if retErr != nil && podoperation.CheckJoined(ctx) == nil {
			retErr = errors.Join(retErr, os.RemoveAll(workDir))
		}
	}()
	spec, err := container.container.Spec(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read checkpoint container spec: %w", err)
	}
	if spec.Linux != nil {
		if err := label.Relabel(workDir, spec.Linux.MountLabel, false); err != nil {
			return nil, fmt.Errorf("failed to label checkpoint work directory: %w", err)
		}
	}
	store, err := local.NewLabeledStore(filepath.Join(workDir, "content"), &checkpointContentLabels{labels: make(map[digest.Digest]map[string]string)})
	if err != nil {
		return nil, err
	}
	imagePath := filepath.Join(workDir, "images")
	if err := os.Mkdir(imagePath, 0700); err != nil {
		return nil, err
	}
	opts := &runcoptions.CheckpointOptions{ImagePath: imagePath, WorkPath: workDir, FileLocks: true}
	encoded, err := typeurl.MarshalAnyToProto(opts)
	if err != nil {
		return nil, err
	}
	info, err := container.container.Info(ctx)
	if err != nil {
		return nil, err
	}
	image, err := container.container.Image(ctx)
	if err != nil {
		return nil, err
	}
	index := imagespec.Index{
		Versioned: imagespecversion.Versioned{SchemaVersion: 2},
		Annotations: map[string]string{
			imagespec.AnnotationRefName: image.Name(), checkpointRuntimeNameLabel: info.Runtime.Name, checkpointSnapshotterLabel: info.Snapshotter,
		},
	}
	// Explicit ImagePath keeps the daemon task service from committing the CRIU
	// archive into its own content store. Writable diffs use the local comparer too.
	err = podoperation.Join(ctx, func(joined context.Context) error {
		_, err := c.client.TaskService().Checkpoint(joined, &tasksapi.CheckpointTaskRequest{ContainerID: container.id, Options: encoded})
		if err != nil {
			return err
		}
		tar := archive.Diff(joined, "", imagePath)
		desc, writeErr := writePodCheckpointBlob(joined, store, images.MediaTypeContainerd1Checkpoint, "task", tar)
		closeErr := tar.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			return err
		}
		index.Manifests = append(index.Manifests, desc)
		for _, item := range []struct {
			media, ref string
			value      *anypb.Any
		}{
			{images.MediaTypeContainerd1CheckpointConfig, "spec", typeurl.MarshalProto(info.Spec)},
			{images.MediaTypeContainerd1CheckpointOptions, "options", encoded},
			{images.MediaTypeContainerd1CheckpointRuntimeOptions, "runtime", typeurl.MarshalProto(info.Runtime.Options)},
		} {
			if item.ref == "runtime" && info.Runtime.Options == nil {
				continue
			}
			data, err := proto.Marshal(item.value)
			if err != nil {
				return err
			}
			desc, err := writePodCheckpointBlob(joined, store, item.media, item.ref, bytes.NewReader(data))
			if err != nil {
				return err
			}
			index.Manifests = append(index.Manifests, desc)
		}
		rw, err := rootfs.CreateDiff(joined, info.SnapshotKey, c.client.SnapshotService(info.Snapshotter), walking.NewWalkingDiff(store))
		if err != nil {
			return err
		}
		platform := platforms.DefaultSpec()
		rw.Platform = &platform
		index.Manifests = append(index.Manifests, rw)
		return nil
	})
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(index)
	if err != nil {
		return nil, err
	}
	desc, err := writePodCheckpointBlob(ctx, store, imagespec.MediaTypeImageIndex, "index", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return &podCheckpointImage{store: store, descriptor: desc}, nil
}

// Labels are needed by the walking differ only until export. Keeping this small
// index in memory avoids a second durable database and any writes outside output.
type checkpointContentLabels struct {
	mu     sync.Mutex
	labels map[digest.Digest]map[string]string
}

func (l *checkpointContentLabels) Get(d digest.Digest) (map[string]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return maps.Clone(l.labels[d]), nil
}
func (l *checkpointContentLabels) Set(d digest.Digest, labels map[string]string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.labels[d] = maps.Clone(labels)
	return nil
}
func (l *checkpointContentLabels) Update(d digest.Digest, labels map[string]string) (map[string]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	current := l.labels[d]
	if current == nil {
		current = make(map[string]string)
	}
	for key, value := range labels {
		if value == "" {
			delete(current, key)
		} else {
			current[key] = value
		}
	}
	l.labels[d] = current
	return maps.Clone(current), nil
}

func writePodCheckpointBlob(ctx context.Context, store content.Store, mediaType, ref string, data io.Reader) (imagespec.Descriptor, error) {
	writer, err := store.Writer(ctx, content.WithRef(ref))
	if err != nil {
		return imagespec.Descriptor{}, err
	}
	defer writer.Close()
	size, err := io.Copy(writer, data)
	if err != nil {
		return imagespec.Descriptor{}, err
	}
	if err := writer.Commit(ctx, size, ""); err != nil && !errdefs.IsAlreadyExists(err) {
		return imagespec.Descriptor{}, err
	}
	platform := platforms.DefaultSpec()
	return imagespec.Descriptor{MediaType: mediaType, Digest: writer.Digest(), Size: size, Platform: &platform}, nil
}

// writeCheckpointFileAtomic uses recognizable temporary names so recovery can
// remove files left by a crash before publication.
func writeCheckpointFileAtomic(destination, prefix string, write func(io.Writer) error) error {
	root, err := os.OpenRoot(filepath.Dir(destination))
	if err != nil {
		return err
	}
	defer root.Close()
	return writeCheckpointFileAtomicAt(root, filepath.Base(destination), prefix, write)
}

func writeCheckpointFileAtomicAt(root *os.Root, destination, prefix string, write func(io.Writer) error) (retErr error) {
	tempName := prefix + rand.Text()
	temp, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("failed to create temporary checkpoint file: %w", err)
	}
	tempClosed := false
	defer func() {
		if !tempClosed {
			retErr = errors.Join(retErr, temp.Close())
		}
		if err := root.Remove(tempName); err != nil && !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, err)
		}
	}()
	if err := temp.Chmod(0o600); err != nil {
		return err
	}
	if err := write(temp); err != nil {
		return fmt.Errorf("failed to write checkpoint file: %w", err)
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	tempClosed = true
	if err := root.Rename(tempName, destination); err != nil {
		return fmt.Errorf("failed to publish checkpoint file %q: %w", destination, err)
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// podCheckpointOutput keeps output operations attached to the directory that
// was validated, even when its pathname is renamed or replaced. The advisory
// lock also serializes requests for different sandboxes using the same inode.
type podCheckpointOutput struct {
	root   *os.Root
	dir    *os.File
	path   string
	device uint64
	inode  uint64
}

func openPodCheckpointOutput(checkpointDir string, empty bool) (_ *podCheckpointOutput, retErr error) {
	if checkpointDir == "" || !filepath.IsAbs(checkpointDir) {
		return nil, fmt.Errorf("checkpoint output path %q must be absolute: %w", checkpointDir, errdefs.ErrInvalidArgument)
	}
	info, err := os.Lstat(checkpointDir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("checkpoint output path %q is not a real directory: %w", checkpointDir, errdefs.ErrInvalidArgument)
	}
	canonical, err := filepath.EvalSymlinks(checkpointDir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return nil, err
	}
	output := &podCheckpointOutput{root: root, path: canonical}
	defer func() {
		if retErr != nil {
			output.Close()
		}
	}()
	pinned, err := root.Stat(".")
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, pinned) {
		return nil, fmt.Errorf("checkpoint output directory %q changed during validation", checkpointDir)
	}
	stat := pinned.Sys().(*syscall.Stat_t)
	output.device, output.inode = stat.Dev, stat.Ino
	output.dir, err = root.Open(".")
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(output.dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("checkpoint output directory %q is already in use: %w", checkpointDir, errdefs.ErrAlreadyExists)
		}
		return nil, err
	}
	if empty {
		entries, err := output.dir.ReadDir(1)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if len(entries) != 0 {
			return nil, fmt.Errorf("checkpoint output directory %q must be empty: %w", checkpointDir, errdefs.ErrFailedPrecondition)
		}
	}
	return output, nil
}

func (o *podCheckpointOutput) Close() {
	if o.dir != nil {
		o.dir.Close()
	}
	o.root.Close()
}

func (o *podCheckpointOutput) verifyPath() error {
	info, err := os.Lstat(o.path)
	if err != nil {
		return err
	}
	pinned, err := o.root.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(info, pinned) {
		return fmt.Errorf("checkpoint output directory %q was replaced", o.path)
	}
	return nil
}

func (o *podCheckpointOutput) writeAtomic(name, prefix string, write func(io.Writer) error) error {
	return writeCheckpointFileAtomicAt(o.root, name, prefix, write)
}

func (o *podCheckpointOutput) writeMetadata(name string, data []byte) error {
	return o.writeAtomic(name, checkpointMetadataTempPrefix, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

func checkpointArchiveName(containerID string) string {
	return fmt.Sprintf("container-%x.tar", sha256.Sum256([]byte(containerID)))
}

func checkpointImageName(containerID string) string {
	return fmt.Sprintf("localhost/containerd-pod-checkpoint:%x", sha256.Sum256([]byte(containerID)))
}

func validatePodCheckpointOptions(options map[string]string) error {
	return rejectUnsupportedPodOptions("pod checkpoint", options)
}

func rejectUnsupportedPodOptions(operation string, options map[string]string) error {
	if len(options) == 0 {
		return nil
	}
	keys := make([]string, 0, len(options))
	for key := range options {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return fmt.Errorf("%s options %q are not supported by the pause controller: %w", operation, keys, errdefs.ErrInvalidArgument)
}
