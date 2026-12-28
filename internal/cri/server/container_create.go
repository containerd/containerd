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
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	apitypes "github.com/containerd/containerd/api/types"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/internal/cri/annotations"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	"github.com/containerd/containerd/v2/internal/cri/constants"
	cio "github.com/containerd/containerd/v2/internal/cri/io"
	crilabels "github.com/containerd/containerd/v2/internal/cri/labels"
	customopts "github.com/containerd/containerd/v2/internal/cri/opts"
	"github.com/containerd/containerd/v2/internal/cri/restoreintent"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/containerd/v2/internal/cri/util"
	"github.com/containerd/containerd/v2/internal/registrar"
	"github.com/containerd/containerd/v2/pkg/blockio"
	"github.com/containerd/containerd/v2/pkg/deprecation"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/containerd/v2/pkg/tracing"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/containerd/platforms"
	"github.com/containerd/typeurl/v2"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
	runtimespec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/selinux/go-selinux"
	"github.com/opencontainers/selinux/go-selinux/label"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func init() {
	typeurl.Register(&containerstore.Metadata{},
		"github.com/containerd/cri/pkg/store/container", "Metadata")
}

// CreateContainer creates a new container in the given PodSandbox.
func (c *criService) CreateContainer(ctx context.Context, r *runtime.CreateContainerRequest) (_ *runtime.CreateContainerResponse, retErr error) {
	span := tracing.SpanFromContext(ctx)
	config := r.GetConfig()
	sandboxConfig := r.GetSandboxConfig()
	// Request annotations cannot opt an existing cold sandbox into VM restore.
	// Reject them before logging or looking up a controller.
	if _, present := config.GetAnnotations()[restoreintent.ManifestAnnotation]; present {
		if err := restoreintent.Gate(config.GetAnnotations(), ""); err != nil {
			return nil, err
		}
	}
	if config.GetAnnotations()[restoreintent.RuntimeAnnotation] != "" {
		return nil, fmt.Errorf("runtime restore marker is reserved for validated checkpoint imports: %w", errdefs.ErrInvalidArgument)
	}
	if config.GetAnnotations()[restoreintent.PhaseAnnotation] != "" {
		return nil, fmt.Errorf("restore phase annotation is reserved for trusted two-phase restores: %w", errdefs.ErrInvalidArgument)
	}
	sandbox, err := c.sandboxStore.Get(r.GetPodSandboxId())
	if err != nil {
		return nil, fmt.Errorf("failed to find sandbox id %q: %w", r.GetPodSandboxId(), err)
	}

	// Stored metadata is authoritative even if the caller omits the annotation.
	if err := restoreintent.Validate(sandbox.Config.GetAnnotations(), sandbox.RuntimeHandler); err != nil {
		return nil, err
	}
	restoreDigest, restoreRequested := sandbox.Config.GetAnnotations()[restoreintent.ManifestAnnotation]
	if echo, present := sandboxConfig.GetAnnotations()[restoreintent.ManifestAnnotation]; present && (!restoreRequested || echo != restoreDigest) {
		return nil, fmt.Errorf("restore intent must match the stored PodSandbox: %w", errdefs.ErrFailedPrecondition)
	}
	if restoreRequested {
		if checkpointRef := config.GetImage().GetImage(); checkpointRef == "" {
			return nil, fmt.Errorf("restore workload must reference a checkpoint image: %w", errdefs.ErrFailedPrecondition)
		}
		log.G(ctx).WithField("digest", restoreDigest).WithField("sandbox", sandbox.ID).Info("CRI VM restore workload admitted")
	}
	log.G(ctx).Debugf("Container config %+v", config)

	cstatus, err := c.sandboxService.SandboxStatus(ctx, sandbox.Sandboxer, sandbox.ID, false)
	if err != nil {
		return nil, fmt.Errorf("failed to get controller status: %w", err)
	}

	var (
		sandboxID  = cstatus.SandboxID
		sandboxPid = cstatus.Pid
	)
	if sandbox.Status.Get().State != sandboxstore.StateReady {
		return nil, fmt.Errorf("sandbox container %q is not running", sandboxID)
	}
	span.SetAttributes(
		tracing.Attribute("sandbox.id", sandboxID),
		tracing.Attribute("sandbox.pid", sandboxPid),
	)
	// Generate unique id and name for the container and reserve the name.
	// Reserve the container name to avoid concurrent `CreateContainer` request creating
	// the same container.
	id := util.GenerateID()
	metadata := config.GetMetadata()
	if metadata == nil {
		return nil, errors.New("container config must include metadata")
	}
	sandboxMetadata := sandboxConfig.GetMetadata()
	if sandboxMetadata == nil {
		return nil, errors.New("pod sandbox config must include metadata")
	}
	containerName := metadata.Name
	name := makeContainerName(metadata, sandboxMetadata)
	if restoreRequested {
		if c.restoreSessions == nil {
			return nil, fmt.Errorf("VM restore session service unavailable: %w", errdefs.ErrFailedPrecondition)
		}
		sandboxMetadata := sandbox.Config.GetMetadata()
		policy := restoreintent.TargetPolicy{
			Namespace: constants.K8sContainerdNamespace,
			PodUID:    sandboxMetadata.GetUid(),
			Attempt:   sandboxMetadata.GetAttempt(),
			SandboxID: sandbox.ID,
			Digest:    restoreDigest,
		}
		if _, err := c.restoreSessions.Bind(util.WithNamespace(ctx), policy, containerName, "workload", id); err != nil {
			return nil, err
		}
		defer func() {
			if retErr != nil {
				deferCtx, deferCancel := util.DeferContext()
				defer deferCancel()
				if err := c.restoreSessions.Unbind(deferCtx, policy, id); err != nil {
					log.G(deferCtx).WithError(err).Error("failed to roll back restore workload binding")
				}
			}
		}()
	}
	log.G(ctx).Debugf("Generated id %q for container %q", id, name)
	if _, err := criSignalToOCIStopSignal(config.GetStopSignal()); err != nil {
		return nil, err
	}
	if err = c.containerNameIndex.Reserve(name, id); err != nil {
		if _, ok := errors.AsType[*registrar.ReservedErr](err); ok {
			log.G(ctx).WithError(err).Warn("possible concurrent CreateContainer request")
			return nil, fmt.Errorf("failed to reserve container name %q; check if another CreateContainer request is in progress: %w", name, err)
		}
		return nil, fmt.Errorf("failed to reserve container name %q: %w", name, err)
	}
	span.SetAttributes(
		tracing.Attribute("container.id", id),
		tracing.Attribute("container.name", name),
	)
	defer func() {
		// Release the name if the function returns with an error.
		if retErr != nil {
			c.containerNameIndex.ReleaseByName(name)
		}
	}()

	// Create initial internal container metadata.
	meta := containerstore.Metadata{
		ID:        id,
		Name:      name,
		SandboxID: sandboxID,
		Config:    config,
	}

	// Check if image is a file. If it is a file it might be a checkpoint archive.
	checkpointImage, err := func() (bool, error) {
		if _, err := c.os.Stat(config.GetImage().GetImage()); err == nil {
			log.G(ctx).Infof(
				"%q is a file. Assuming it is a checkpoint archive",
				config.GetImage().GetImage(),
			)
			return true, nil
		}
		// Check if this is an OCI checkpoint image
		imageID, err := c.checkIfCheckpointOCIImage(ctx, config.GetImage().GetImage())
		if err != nil {
			return false, fmt.Errorf("failed to check if this is a checkpoint image: %w", err)
		}

		return imageID != "", nil
	}()
	if err != nil {
		return nil, err
	}

	if restoreRequested && !checkpointImage {
		return nil, fmt.Errorf("restore workload must reference a checkpoint image: %w", errdefs.ErrFailedPrecondition)
	}

	if checkpointImage {
		// This might be a checkpoint image. Let's pass
		// it to the checkpoint code.

		if c.warningService != nil {
			c.warningService.Emit(ctx, deprecation.CRICreateContainerCheckpointRestore)
			if msg, ok := deprecation.Message(deprecation.CRICreateContainerCheckpointRestore); ok {
				log.G(ctx).WithFields(log.Fields{
					"podsandboxid":  sandboxID,
					"containerid":   id,
					"containername": name,
				}).Warn(msg)
			}
		}

		if sandboxConfig.GetMetadata() == nil {
			return nil, fmt.Errorf("sandboxConfig must not be empty")
		}

		ctrID, err := c.CRImportCheckpoint(
			ctx,
			&meta,
			&sandbox,
			sandboxConfig,
		)
		if err != nil {
			log.G(ctx).Errorf("failed to prepare %s for restore %q", ctrID, err)
			return nil, err
		}
		log.G(ctx).Infof("Prepared %s for restore", ctrID)

		return &runtime.CreateContainerResponse{
			ContainerId: id,
		}, nil
	}

	// Prepare container image snapshot. For container, the image should have
	// been pulled before creating the container, so do not ensure the image.
	image, err := c.LocalResolve(config.GetImage().GetImage())
	if err != nil {
		return nil, fmt.Errorf("failed to resolve image %q: %w", config.GetImage().GetImage(), err)
	}
	containerdImage, err := c.toContainerdImage(ctx, image)
	if err != nil {
		return nil, fmt.Errorf("failed to get image from containerd %q: %w", image.ID, err)
	}

	span.SetAttributes(
		tracing.Attribute("container.image.ref", containerdImage.Name()),
	)

	_, err = c.createContainer(
		&createContainerRequest{
			ctx:                   ctx,
			containerID:           id,
			sandbox:               &sandbox,
			sandboxID:             sandboxID,
			imageID:               image.ID,
			containerConfig:       config,
			imageConfig:           &image.ImageSpec.Config,
			podSandboxConfig:      sandboxConfig,
			sandboxRuntimeHandler: sandbox.Metadata.RuntimeHandler,
			sandboxPid:            sandboxPid,
			sandboxAttachments:    sandbox.Attachments,
			NetNSPath:             sandbox.NetNSPath,
			containerName:         containerName,
			containerdImage:       &containerdImage,
			meta:                  &meta,
			start:                 time.Now(),
		},
	)
	if err != nil {
		return nil, err
	}

	return &runtime.CreateContainerResponse{ContainerId: id}, nil
}

type createContainerRequest struct {
	ctx                   context.Context
	containerID           string
	sandbox               *sandboxstore.Sandbox
	sandboxID             string
	imageID               string
	containerConfig       *runtime.ContainerConfig
	imageConfig           *imagespec.ImageConfig
	podSandboxConfig      *runtime.PodSandboxConfig
	sandboxRuntimeHandler string
	sandboxPid            uint32
	NetNSPath             string
	containerName         string
	containerdImage       *containerd.Image
	meta                  *containerstore.Metadata
	restore               bool
	restorePhase          string
	start                 time.Time
	// sandboxAttachments are the attachments returned by the sandbox
	// controller on start. They are the source of the pod namespace paths and
	// shared file mounts of a sandbox without a process.
	sandboxAttachments *apitypes.SandboxAttachments
}

func (c *criService) createContainer(r *createContainerRequest) (_ string, retErr error) {
	span := tracing.SpanFromContext(r.ctx)
	// Create container root directory.
	containerRootDir := c.getContainerRootDir(r.containerID)
	log.G(r.ctx).Debugf("criService creatingContainer enter! containerRootDir:%s", containerRootDir)
	if err := c.os.MkdirAll(containerRootDir, 0755); err != nil {
		return "", fmt.Errorf(
			"failed to create container root directory %q: %w",
			containerRootDir,
			err,
		)
	}
	defer func() {
		if retErr != nil {
			// Cleanup the container root directory.
			if err := c.os.RemoveAll(containerRootDir); err != nil {
				log.G(r.ctx).WithError(err).Errorf(
					"Failed to remove container root directory %q",
					containerRootDir,
				)
			}
		}
	}()
	volatileContainerRootDir := c.getVolatileContainerRootDir(r.containerID)
	if err := c.os.MkdirAll(volatileContainerRootDir, 0755); err != nil {
		return "", fmt.Errorf(
			"failed to create volatile container root directory %q: %w",
			volatileContainerRootDir,
			err,
		)
	}
	defer func() {
		if retErr != nil {
			// Cleanup the volatile container root directory.
			if err := c.os.RemoveAll(volatileContainerRootDir); err != nil {
				log.G(r.ctx).WithError(err).Errorf(
					"Failed to remove volatile container root directory %q",
					volatileContainerRootDir,
				)
			}
		}
	}()

	platform, err := c.sandboxService.SandboxPlatform(r.ctx, r.sandbox.Sandboxer, r.sandboxID)
	if err != nil {
		return "", fmt.Errorf("failed to query sandbox platform: %w", err)
	}
	ociRuntime, err := c.getPodSandboxRuntime(r.sandboxID)
	if err != nil {
		return "", fmt.Errorf("failed to get sandbox runtime: %w", err)
	}

	// mutate the extra CRI volume mounts from the runtime spec to properly specify the OCI image volume mount requests as bind mounts for this container
	err = c.mutateMounts(r.ctx, r.containerConfig.GetMounts(), c.RuntimeSnapshotter(r.ctx, ociRuntime), r.sandboxID, platform)
	if err != nil {
		return "", fmt.Errorf("failed to mount image volume: %w", err)
	}

	var volumeMounts []*runtime.Mount
	if !c.config.IgnoreImageDefinedVolumes {
		// create a list of image volume mounts from the image spec that are not also already in the runtime config volume list
		volumeMounts = c.volumeMounts(platform, containerRootDir, r.containerConfig, r.imageConfig)
	} else if len(r.imageConfig.Volumes) != 0 {
		log.G(r.ctx).Debugf("Ignoring volumes defined in image %v because IgnoreImageDefinedVolumes is set", r.imageID)
	}

	runtimeHandler, ok := c.runtimeHandlers[r.sandboxRuntimeHandler]
	if !ok {
		return "", fmt.Errorf("failed to find runtime handler %q", r.sandboxRuntimeHandler)
	}
	log.G(r.ctx).Debugf("Use OCI runtime %+v for sandbox %q and container %q", ociRuntime, r.sandboxID, r.containerID)

	imageName := (*r.containerdImage).Name()
	if name := r.containerConfig.GetImage().GetUserSpecifiedImage(); name != "" {
		imageName = name
	}

	spec, err := c.buildContainerSpec(
		platform,
		r.containerID,
		r.sandboxID,
		r.sandboxPid,
		r.NetNSPath,
		r.containerName,
		imageName,
		r.containerConfig,
		r.podSandboxConfig,
		r.imageConfig,
		volumeMounts,
		ociRuntime,
		runtimeHandler,
		r.sandboxAttachments,
	)
	if err != nil {
		return "", fmt.Errorf("failed to generate container %q spec: %w", r.containerID, err)
	}
	if r.restore {
		if spec.Annotations == nil {
			spec.Annotations = make(map[string]string)
		}
		spec.Annotations[restoreintent.RuntimeAnnotation] = "true"
		// The phase marker steers the shim's StartShim routing: without it a
		// trusted phase-two workload would be dispatched standalone like the
		// legacy direct-CRI restore (run evidence: qdisc conflict on a fresh
		// VM). Reserved — stripped from checkpoint imports and rejected on
		// requests above.
		if r.restorePhase != "" {
			spec.Annotations[restoreintent.PhaseAnnotation] = r.restorePhase
		}
	}

	r.meta.ProcessLabel = spec.Process.SelinuxLabel

	// handle any KVM based runtime
	if err := modifyProcessLabel(ociRuntime.Type, spec); err != nil {
		return "", err
	}

	if r.containerConfig.GetLinux().GetSecurityContext().GetPrivileged() {
		// If privileged don't set the SELinux label but still record it on the container so
		// the unused MCS label can be release later
		spec.Process.SelinuxLabel = ""
	}
	defer func() {
		if retErr != nil {
			selinux.ReleaseLabel(spec.Process.SelinuxLabel)
		}
	}()

	logger := log.G(r.ctx)
	if logger.Logger.IsLevelEnabled(log.DebugLevel) {
		logger.WithField("spec", spec).Debugf("Container %q spec", r.containerID)
	}

	sOpts, err := snapshotOpts(r.containerConfig)
	if err != nil {
		return "", err
	}

	// Set snapshotter before any other options.
	opts := []containerd.NewContainerOpts{
		containerd.WithSnapshotter(c.RuntimeSnapshotter(r.ctx, ociRuntime)),
	}
	if r.restore {
		// A VM restore workload references a checkpoint image with no OCI
		// layers; its real root filesystem is the restored guest, staged by the
		// kata shim from the exported rootfs diffs. Building a snapshot from the
		// checkpoint image would try to unpack non-OCI checkpoint layers and
		// fail, so give the container an empty writable snapshot instead.
		opts = append(opts, customopts.WithEmptySnapshot(r.containerID, sOpts...))
	} else {
		// Prepare container rootfs. This is always writeable even if
		// the container wants a readonly rootfs since we want to give
		// the runtime (runc) a chance to modify (e.g. to create mount
		// points corresponding to spec.Mounts) before making the
		// rootfs readonly (requested by spec.Root.Readonly).
		opts = append(opts, customopts.WithNewSnapshot(r.containerID, *r.containerdImage, !c.ImageService.Config().DisableSnapshotAnnotations, sOpts...))
	}
	if len(volumeMounts) > 0 {
		mountMap := make(map[string]string)
		for _, v := range volumeMounts {
			mountMap[filepath.Clean(v.HostPath)] = v.ContainerPath
		}
		opts = append(opts, customopts.WithVolumes(mountMap, platform))
	}
	r.meta.ImageRef = r.imageID
	r.meta.ImageDigest = (*r.containerdImage).Target().Digest.String()
	r.meta.ImageName = (*r.containerdImage).Name()
	if signal := r.containerConfig.GetStopSignal(); signal != runtime.Signal_SIGNAL_RUNTIME_DEFAULT {
		stopSignal, err := criSignalToOCIStopSignal(signal)
		if err != nil {
			return "", err
		}
		r.meta.StopSignal = stopSignal
	} else if r.imageConfig.StopSignal != "" {
		r.meta.StopSignal = r.imageConfig.StopSignal
	}

	// Validate log paths and compose full container log path.
	if r.podSandboxConfig.GetLogDirectory() != "" && r.containerConfig.GetLogPath() != "" {
		r.meta.LogPath = filepath.Join(r.podSandboxConfig.GetLogDirectory(), r.containerConfig.GetLogPath())
		log.G(r.ctx).Debugf("Composed container full log path %q using sandbox log dir %q and container log path %q",
			r.meta.LogPath, r.podSandboxConfig.GetLogDirectory(), r.containerConfig.GetLogPath())
	} else {
		log.G(r.ctx).Debugf("Logging will be disabled due to empty log paths for sandbox (%q) or container (%q)",
			r.podSandboxConfig.GetLogDirectory(), r.containerConfig.GetLogPath())
	}

	var containerIO *cio.ContainerIO
	switch ociRuntime.IOType {
	case criconfig.IOTypeStreaming:
		containerIO, err = cio.NewContainerIO(r.containerID,
			cio.WithStreams(r.sandbox.Endpoint.Address, r.containerConfig.GetTty(), r.containerConfig.GetStdin()))
	default:
		containerIO, err = cio.NewContainerIO(r.containerID,
			cio.WithNewFIFOs(volatileContainerRootDir, r.containerConfig.GetTty(), r.containerConfig.GetStdin()))
	}
	if err != nil {
		return "", fmt.Errorf("failed to create container io: %w", err)
	}
	defer func() {
		if retErr != nil {
			if err := containerIO.Close(); err != nil {
				log.G(r.ctx).WithError(err).Errorf("Failed to close container io %q", r.containerID)
			}
		}
	}()

	specOpts, err := c.platformSpecOpts(platform, r.containerConfig, r.imageConfig)
	if err != nil {
		return "", fmt.Errorf("failed to get container spec opts: %w", err)
	}

	containerLabels := util.BuildLabels(r.containerConfig.Labels, r.imageConfig.Labels, crilabels.ContainerKindContainer)

	// TODO the sandbox in the cache should hold this info
	runtimeName, runtimeOption, err := c.runtimeInfo(r.ctx, r.sandboxID)
	if err != nil {
		return "", fmt.Errorf("unable to get sandbox %q runtime info: %w", r.sandboxID, err)
	}

	opts = append(opts,
		containerd.WithSpec(spec, specOpts...),
		containerd.WithRuntime(runtimeName, runtimeOption),
		containerd.WithContainerLabels(containerLabels),
		containerd.WithContainerExtension(crilabels.ContainerMetadataExtension, r.meta),
	)

	opts = append(opts, containerd.WithSandbox(r.sandboxID))

	opts = append(opts, c.nri.WithContainerAdjustment())
	defer func() {
		if retErr != nil {
			deferCtx, deferCancel := util.DeferContext()
			defer deferCancel()
			c.nri.UndoCreateContainer(deferCtx, r.sandbox, r.containerID, spec)
		}
	}()

	defer c.nri.BlockPluginSync().Unblock()

	var cntr containerd.Container
	if cntr, err = c.client.NewContainer(r.ctx, r.containerID, opts...); err != nil {
		return "", fmt.Errorf("failed to create containerd container: %w", err)
	}
	defer func() {
		if retErr != nil {
			deferCtx, deferCancel := util.DeferContext()
			defer deferCancel()
			if err := cntr.Delete(deferCtx, containerd.WithSnapshotCleanup); err != nil {
				log.G(r.ctx).WithError(err).Errorf("Failed to delete containerd container %q", r.containerID)
			}
		}
	}()

	log.G(r.ctx).Infof("criService createContainer Restore: %v", r.restore)
	status := containerstore.Status{CreatedAt: time.Now().UnixNano(), Restore: r.restore}
	status = copyResourcesToStatus(spec, status)
	container, err := containerstore.NewContainer(*r.meta,
		containerstore.WithStatus(status, containerRootDir),
		containerstore.WithContainer(cntr),
		containerstore.WithContainerIO(containerIO),
	)
	if err != nil {
		return "", fmt.Errorf("failed to create internal container object for %q: %w", r.containerID, err)
	}
	defer func() {
		if retErr != nil {
			// Cleanup container checkpoint on error.
			if err := container.Delete(); err != nil {
				log.G(r.ctx).WithError(err).Errorf("Failed to cleanup container checkpoint for %q", r.containerID)
			}
		}
	}()

	// Add container into container store.
	if err := c.containerStore.Add(container); err != nil {
		return "", fmt.Errorf("failed to add container %q into store: %w", r.containerID, err)
	}

	c.generateAndSendContainerEvent(r.ctx, r.containerID, r.sandboxID, runtime.ContainerEventType_CONTAINER_CREATED_EVENT)

	err = c.nri.PostCreateContainer(r.ctx, r.sandbox, &container)
	if err != nil {
		log.G(r.ctx).WithError(err).Errorf("NRI post-create notification failed")
	}

	containerCreateTimer.WithValues(ociRuntime.Type).UpdateSince(r.start)

	span.AddEvent("container created",
		tracing.Attribute("container.create.duration", time.Since(r.start).String()),
	)

	log.G(r.ctx).Infof("criService createContainer successfully")

	return containerRootDir, nil
}

// volumeMounts sets up image volumes for container. Rely on the removal of container
// root directory to do cleanup. Note that image volume will be skipped, if there is criMounts
// specified with the same destination.
func (c *criService) volumeMounts(platform imagespec.Platform, containerRootDir string, containerConfig *runtime.ContainerConfig, config *imagespec.ImageConfig) []*runtime.Mount {
	var uidMappings, gidMappings []*runtime.IDMapping
	if platform.OS == "linux" {
		if usernsOpts := containerConfig.GetLinux().GetSecurityContext().GetNamespaceOptions().GetUsernsOptions(); usernsOpts != nil {
			uidMappings = usernsOpts.GetUids()
			gidMappings = usernsOpts.GetGids()
		}
	}

	criMounts := containerConfig.GetMounts()

	if len(config.Volumes) == 0 {
		return nil
	}
	var mounts []*runtime.Mount
	for dst := range config.Volumes {
		if isInCRIMounts(dst, criMounts) {
			// Skip the image volume, if there is CRI defined volume mapping.
			// TODO(random-liu): This should be handled by Kubelet in the future.
			// Kubelet should decide what to use for image volume, and also de-duplicate
			// the image volume and user mounts.
			continue
		}
		volumeID := util.GenerateID()
		src := filepath.Join(containerRootDir, "volumes", volumeID)
		// When the platform OS is Linux, ensure dst is a _Linux_ abs path.
		// We can't use filepath.IsAbs() because, when executing on Windows, it checks for
		// Windows abs paths.
		if platform.OS == "linux" && !strings.HasPrefix(dst, "/") {
			// On Windows, ToSlash() is needed to ensure the path is a valid Linux path.
			// On Linux, ToSlash() is a no-op.
			oldDst := dst
			dst = filepath.ToSlash(filepath.Join("/", dst))
			log.L.Debugf("Volume destination %q is not absolute, converted to %q", oldDst, dst)
		}
		// addOCIBindMounts will create these volumes.
		mounts = append(mounts, &runtime.Mount{
			ContainerPath:  dst,
			HostPath:       src,
			SelinuxRelabel: true,
			UidMappings:    uidMappings,
			GidMappings:    gidMappings,
		})
	}
	return mounts
}

// runtimeSpec returns a default runtime spec used in cri-containerd.
func (c *criService) runtimeSpec(id string, platform imagespec.Platform, baseSpecFile string, opts ...oci.SpecOpts) (*runtimespec.Spec, error) {
	// GenerateSpec needs namespace.
	ctx := util.NamespacedContext()
	container := &containers.Container{ID: id}

	if baseSpecFile != "" {
		baseSpec, err := c.LoadOCISpec(baseSpecFile)
		if err != nil {
			return nil, fmt.Errorf("can't load base OCI spec %q: %w", baseSpecFile, err)
		}

		spec := oci.Spec{}
		if err := util.DeepCopy(&spec, &baseSpec); err != nil {
			return nil, fmt.Errorf("failed to clone OCI spec: %w", err)
		}

		// Fix up cgroups path
		applyOpts := append([]oci.SpecOpts{oci.WithNamespacedCgroup()}, opts...)

		if err := oci.ApplyOpts(ctx, nil, container, &spec, applyOpts...); err != nil {
			return nil, fmt.Errorf("failed to apply OCI options: %w", err)
		}

		return &spec, nil
	}

	spec, err := oci.GenerateSpecWithPlatform(ctx, nil, platforms.Format(platform), container, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to generate spec: %w", err)
	}

	return spec, nil
}

const (
	// relativeRootfsPath is the rootfs path relative to bundle path.
	relativeRootfsPath = "rootfs"
	// hostnameEnv is the key for HOSTNAME env.
	hostnameEnv = "HOSTNAME"
)

// platformSpecOpts adds additional runtime spec options that may rely on
// runtime information (rootfs mounted), or platform specific checks with
// no defined workaround (yet) to specify for other platforms.
func (c *criService) platformSpecOpts(
	platform imagespec.Platform,
	config *runtime.ContainerConfig,
	imageConfig *imagespec.ImageConfig,
) ([]oci.SpecOpts, error) {
	var specOpts []oci.SpecOpts

	// First deal with the set of options we can use across platforms currently.
	// Linux user strings have workarounds on other platforms to avoid needing to
	// mount the rootfs, but on Linux hosts it must be mounted
	//
	// TODO(dcantah): I think the seccomp package can be made to compile on
	// !linux and used here as well.
	if platform.OS == "linux" {
		// Set container username. This could only be done by containerd, because it needs
		// access to the container rootfs. Pass user name to containerd, and let it overwrite
		// the spec for us.
		securityContext := config.GetLinux().GetSecurityContext()
		userstr, err := util.GenerateUserString(
			securityContext.GetRunAsUsername(),
			securityContext.GetRunAsUser(),
			securityContext.GetRunAsGroup())
		if err != nil {
			return nil, fmt.Errorf("failed to generate user string: %w", err)
		}
		if userstr == "" {
			// Lastly, since no user override was passed via CRI try to set via OCI
			// Image
			userstr = imageConfig.User
		}
		if userstr != "" {
			specOpts = append(specOpts, oci.WithUser(userstr))
		}
	}

	// Now grab the truly platform specific options (seccomp, apparmor etc. for linux
	// for example).
	ctrSpecOpts, err := c.containerSpecOpts(config, imageConfig)
	if err != nil {
		return nil, err
	}
	specOpts = append(specOpts, ctrSpecOpts...)

	return specOpts, nil
}

// buildContainerSpec build container's OCI spec depending on controller's target platform OS.
func (c *criService) buildContainerSpec(
	platform imagespec.Platform,
	id string,
	sandboxID string,
	sandboxPid uint32,
	netNSPath string,
	containerName string,
	imageName string,
	config *runtime.ContainerConfig,
	sandboxConfig *runtime.PodSandboxConfig,
	imageConfig *imagespec.ImageConfig,
	extraMounts []*runtime.Mount,
	ociRuntime criconfig.Runtime,
	runtimeHandler *runtime.RuntimeHandler,
	attachments *apitypes.SandboxAttachments,
) (_ *runtimespec.Spec, retErr error) {
	var (
		specOpts []oci.SpecOpts
		err      error

		// Platform helpers
		isLinux   = platform.OS == "linux"
		isWindows = platform.OS == "windows"
		isDarwin  = platform.OS == "darwin"
	)

	switch {
	case isLinux:
		// Generate container mounts.
		// No mounts are passed for other platforms.
		linuxMounts := c.linuxContainerMounts(config, attachments)

		specOpts, err = c.buildLinuxSpec(
			id,
			sandboxID,
			sandboxPid,
			attachments,
			containerName,
			imageName,
			config,
			sandboxConfig,
			imageConfig,
			append(linuxMounts, extraMounts...),
			ociRuntime,
			runtimeHandler,
		)
	case isWindows:
		specOpts, err = c.buildWindowsSpec(
			sandboxID,
			netNSPath,
			containerName,
			imageName,
			config,
			sandboxConfig,
			imageConfig,
			extraMounts,
			ociRuntime,
		)
	case isDarwin:
		specOpts, err = c.buildDarwinSpec(
			sandboxID,
			containerName,
			imageName,
			config,
			sandboxConfig,
			imageConfig,
			extraMounts,
			ociRuntime,
		)
	default:
		return nil, fmt.Errorf("unsupported spec platform: %s", platform.OS)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to generate spec opts: %w", err)
	}

	return c.runtimeSpec(id, platform, ociRuntime.BaseRuntimeSpec, specOpts...)
}

func (c *criService) buildLinuxSpec(
	id string,
	sandboxID string,
	sandboxPid uint32,
	attachments *apitypes.SandboxAttachments,
	containerName string,
	imageName string,
	config *runtime.ContainerConfig,
	sandboxConfig *runtime.PodSandboxConfig,
	imageConfig *imagespec.ImageConfig,
	extraMounts []*runtime.Mount,
	ociRuntime criconfig.Runtime,
	runtimeHandler *runtime.RuntimeHandler,
) (_ []oci.SpecOpts, retErr error) {
	specOpts := []oci.SpecOpts{
		oci.WithoutRunMount,
	}
	// only clear the default security settings if the runtime does not have a custom
	// base runtime spec spec.  Admins can use this functionality to define
	// default ulimits, seccomp, or other default settings.
	if ociRuntime.BaseRuntimeSpec == "" {
		specOpts = append(specOpts, customopts.WithoutDefaultSecuritySettings)
	}

	specOpts = append(specOpts,
		customopts.WithRelativeRoot(relativeRootfsPath),
		customopts.WithProcessArgs(config, imageConfig),
		oci.WithDefaultPathEnv,
		// this will be set based on the security context below
		oci.WithNewPrivileges,
	)

	if config.GetWorkingDir() != "" {
		specOpts = append(specOpts, oci.WithProcessCwd(config.GetWorkingDir()))
	} else if imageConfig.WorkingDir != "" {
		specOpts = append(specOpts, oci.WithProcessCwd(imageConfig.WorkingDir))
	}

	if config.GetTty() {
		specOpts = append(specOpts, oci.WithTTY)
	}

	// Add HOSTNAME env.
	var (
		err      error
		hostname = sandboxConfig.GetHostname()
	)
	if hostname == "" {
		if hostname, err = c.os.Hostname(); err != nil {
			return nil, err
		}
	}
	specOpts = append(specOpts, oci.WithEnv([]string{hostnameEnv + "=" + hostname}))

	// Apply envs from image config first, so that envs from container config
	// can override them.
	env := append([]string{}, imageConfig.Env...)
	for _, e := range config.GetEnvs() {
		env = append(env, e.GetKey()+"="+string(e.GetValue()))
	}
	specOpts = append(specOpts, oci.WithEnv(env))

	securityContext := config.GetLinux().GetSecurityContext()
	labelOptions, err := toLabel(securityContext.GetSelinuxOptions())
	if err != nil {
		return nil, err
	}
	if len(labelOptions) == 0 {
		// Use pod level SELinux config
		if sandbox, err := c.sandboxStore.Get(sandboxID); err == nil {
			labelOptions, err = selinux.DupSecOpt(sandbox.ProcessLabel)
			if err != nil {
				return nil, err
			}
		}
	}

	processLabel, mountLabel, err := label.InitLabels(labelOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to init selinux options %+v: %w", securityContext.GetSelinuxOptions(), err)
	}
	defer func() {
		if retErr != nil {
			selinux.ReleaseLabel(processLabel)
		}
	}()

	cgroupnsMode, err := resolveCgroupnsMode(securityContext, isUnifiedCgroupsMode())
	if err != nil {
		return nil, err
	}
	switch cgroupnsMode {
	case runtime.NamespaceMode_CONTAINER:
		specOpts = append(specOpts, oci.WithLinuxNamespace(runtimespec.LinuxNamespace{Type: runtimespec.CgroupNamespace}))
	case runtime.NamespaceMode_NODE:
		// A writable cgroup filesystem in the node cgroupns would expose the
		// node's entire cgroup hierarchy as writable to the container.
		if !securityContext.GetPrivileged() {
			if securityContext.GetCgroupMountMode() == runtime.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE {
				return nil, errors.New("cgroup mount mode READ_WRITE cannot be used with cgroup namespace mode NODE for a non-privileged container")
			}
			if securityContext.GetCgroupMountMode() == runtime.CgroupMountMode_CGROUP_MOUNT_MODE_UNSPECIFIED && ociRuntime.CgroupWritable {
				return nil, errors.New("cgroup_writable cannot be used with cgroup namespace mode NODE for a non-privileged container")
			}
		}
		// When NODE is explicitly specified, remove the cgroupns that might be
		// inherited from the base runtime spec.
		// When CgroupnsOptions is nil, the base runtime spec is kept as is, for compatibility.
		if securityContext.GetNamespaceOptions().GetCgroupnsOptions() != nil {
			specOpts = append(specOpts, customopts.WithoutNamespace(runtimespec.CgroupNamespace))
		}
	}

	usernsOpts := securityContext.GetNamespaceOptions().GetUsernsOptions()
	usernsEnabled := usernsOpts != nil && usernsOpts.GetMode() == runtime.NamespaceMode_POD
	hostNetwork := sandboxConfig.GetLinux().GetSecurityContext().GetNamespaceOptions().GetNetwork() == runtime.NamespaceMode_NODE
	bindMountHostSysReadOnly := hostNetwork && usernsEnabled

	mode := securityContext.GetCgroupMountMode()
	var cgroupWritable bool
	switch mode {
	case runtime.CgroupMountMode_CGROUP_MOUNT_MODE_UNSPECIFIED:
		cgroupWritable = ociRuntime.CgroupWritable
	case runtime.CgroupMountMode_CGROUP_MOUNT_MODE_READ_ONLY:
		if securityContext.GetPrivileged() {
			return nil, errors.New("read-only cgroups are not supported for privileged containers")
		}
		cgroupWritable = false
	case runtime.CgroupMountMode_CGROUP_MOUNT_MODE_READ_WRITE:
		if err := c.checkWritableCgroupsSupported(); err != nil {
			return nil, err
		}
		if bindMountHostSysReadOnly {
			return nil, errors.New("writable cgroups are not supported for host-network containers in a user namespace")
		}
		cgroupWritable = true
	default:
		return nil, fmt.Errorf("unsupported cgroup mount mode %q", mode)
	}
	if mode != runtime.CgroupMountMode_CGROUP_MOUNT_MODE_UNSPECIFIED {
		if dst, ok := coversCgroupMount(slices.Concat(config.GetMounts(), extraMounts)); ok {
			return nil, fmt.Errorf("cgroup mount mode %s cannot be honored: the mount at %q covers /sys/fs/cgroup", mode, dst)
		}
	}

	var ociSpecOpts oci.SpecOpts
	if cgroupWritable {
		ociSpecOpts = customopts.WithMountsCgroupWritable(c.os, config, extraMounts, mountLabel, runtimeHandler)
	} else {
		ociSpecOpts = customopts.WithMounts(c.os, config, extraMounts, mountLabel, runtimeHandler)
	}

	specOpts = append(specOpts, ociSpecOpts)

	if !c.config.DisableProcMount {
		// Change the default masked/readonly paths to empty slices
		// See https://github.com/containerd/containerd/issues/5029
		// TODO: Provide an option to set default paths to the ones in oci.populateDefaultUnixSpec()
		specOpts = append(specOpts, oci.WithMaskedPaths([]string{}), oci.WithReadonlyPaths([]string{}))

		// Apply masked paths if specified.
		// If the container is privileged, this will be cleared later on.
		if maskedPaths := securityContext.GetMaskedPaths(); maskedPaths != nil {
			specOpts = append(specOpts, oci.WithMaskedPaths(maskedPaths))
		}

		// Apply readonly paths if specified.
		// If the container is privileged, this will be cleared later on.
		if readonlyPaths := securityContext.GetReadonlyPaths(); readonlyPaths != nil {
			specOpts = append(specOpts, oci.WithReadonlyPaths(readonlyPaths))
		}
	}

	specOpts = append(specOpts, customopts.WithDevices(c.os, config, c.config.DeviceOwnershipFromSecurityContext),
		customopts.WithCapabilities(securityContext, c.allCaps))

	if securityContext.GetPrivileged() {
		if !sandboxConfig.GetLinux().GetSecurityContext().GetPrivileged() {
			return nil, errors.New("no privileged container allowed in sandbox")
		}
		specOpts = append(specOpts, oci.WithPrivileged)
		if !ociRuntime.PrivilegedWithoutHostDevices {
			specOpts = append(specOpts, oci.WithHostDevices, oci.WithAllDevicesAllowed)
		} else if ociRuntime.PrivilegedWithoutHostDevicesAllDevicesAllowed {
			// allow rwm on all devices for the container
			specOpts = append(specOpts, oci.WithAllDevicesAllowed)
		}
	}

	// Clear all ambient capabilities. The implication of non-root + caps
	// is not clearly defined in Kubernetes.
	// See https://github.com/kubernetes/kubernetes/issues/56374
	// Keep docker's behavior for now.
	specOpts = append(specOpts,
		customopts.WithoutAmbientCaps,
		customopts.WithSelinuxLabels(processLabel, mountLabel),
	)

	// TODO: Figure out whether we should set no new privilege for sandbox container by default
	if securityContext.GetNoNewPrivs() {
		specOpts = append(specOpts, oci.WithNoNewPrivileges)
	}
	// TODO(random-liu): [P1] Set selinux options (privileged or not).
	if securityContext.GetReadonlyRootfs() {
		specOpts = append(specOpts, oci.WithRootFSReadonly())
	}

	specOpts = append(specOpts, customopts.WithResources(config.GetLinux().GetResources(), c.config.TolerateMissingHugetlbController, c.config.DisableHugetlbController))
	if sandboxConfig.GetLinux().GetCgroupParent() != "" {
		cgroupsPath := getCgroupsPath(sandboxConfig.GetLinux().GetCgroupParent(), id)
		specOpts = append(specOpts, oci.WithCgroup(cgroupsPath))
	}

	supplementalGroups := securityContext.GetSupplementalGroups()

	// Get blockio class
	blockIOClass, err := c.blockIOClassFromAnnotations(config.GetMetadata().GetName(), config.Annotations, sandboxConfig.Annotations)
	if err != nil {
		return nil, fmt.Errorf("failed to set blockio class: %w", err)
	}
	if blockIOClass != "" {
		if linuxBlockIO, err := blockio.ClassNameToLinuxOCI(blockIOClass); err == nil {
			specOpts = append(specOpts, oci.WithBlockIO(linuxBlockIO))
		} else {
			return nil, err
		}
	}

	// Get RDT class
	rdtClass, err := c.rdtClassFromAnnotations(config.GetMetadata().GetName(), config.Annotations, sandboxConfig.Annotations)
	if err != nil {
		return nil, fmt.Errorf("failed to set RDT class: %w", err)
	}
	if rdtClass != "" {
		specOpts = append(specOpts, oci.WithRdt(rdtClass, "", ""))
	}

	for pKey, pValue := range util.GetPassthroughAnnotations(sandboxConfig.Annotations,
		ociRuntime.PodAnnotations) {
		specOpts = append(specOpts, customopts.WithAnnotation(pKey, pValue))
	}

	for pKey, pValue := range util.GetPassthroughAnnotations(config.Annotations,
		ociRuntime.ContainerAnnotations) {
		specOpts = append(specOpts, customopts.WithAnnotation(pKey, pValue))
	}

	// Default target PID namespace is the sandbox PID.
	targetPid := sandboxPid
	// If the container targets another container's PID namespace,
	// set targetPid to the PID of that container.
	nsOpts := securityContext.GetNamespaceOptions()
	if nsOpts.GetPid() == runtime.NamespaceMode_TARGET {
		targetContainer, err := c.validateTargetContainer(sandboxID, nsOpts.TargetId)
		if err != nil {
			return nil, fmt.Errorf("invalid target container: %w", err)
		}

		status := targetContainer.Status.Get()
		targetPid = status.Pid
	}

	uids, gids, err := parseUsernsIDs(nsOpts.GetUsernsOptions())
	if err != nil {
		return nil, fmt.Errorf("user namespace configuration: %w", err)
	}

	// Check sandbox userns config is consistent with container config.
	sandboxUsernsOpts := sandboxConfig.GetLinux().GetSecurityContext().GetNamespaceOptions().GetUsernsOptions()
	if !sameUsernsConfig(sandboxUsernsOpts, nsOpts.GetUsernsOptions()) {
		return nil, fmt.Errorf("user namespace config for sandbox is different from container. Sandbox userns config: %v - Container userns config: %v", sandboxUsernsOpts, nsOpts.GetUsernsOptions())
	}

	// When using both host network and user namespace, we need to bind mount /sys
	// instead of mounting sysfs, because mounting sysfs will fail with EPERM in this configuration.
	if bindMountHostSysReadOnly {
		specOpts = append(specOpts, oci.WithoutMounts("/sys"))
		// Add bind mount for /sys
		specOpts = append(specOpts, oci.WithMounts([]runtimespec.Mount{
			{
				Source:      "/sys",
				Destination: "/sys",
				Type:        "bind",
				Options:     []string{"rbind", "rro", "nosuid", "nodev", "noexec"},
			},
		}))
	}

	specOpts = append(specOpts,
		customopts.WithOOMScoreAdj(config, c.config.RestrictOOMScoreAdj),
		customopts.WithPodNamespacePaths(securityContext, sandboxConfig.GetLinux().GetSecurityContext().GetNamespaceOptions(), podNamespacePaths(sandboxPid, targetPid, attachments), uids, gids),
		customopts.WithSupplementalGroups(supplementalGroups),
	)
	specOpts = append(
		specOpts,
		oci.WithAnnotations(annotations.DefaultCRIAnnotations(sandboxID, containerName, imageName, sandboxConfig, false)),
	)

	return specOpts, nil
}

func (c *criService) checkWritableCgroupsSupported() error {
	if !isUnifiedCgroupsMode() {
		return errors.New("writable cgroups are only supported on cgroup v2")
	}
	// CRIU can clear nsdelegate from /sys/fs/cgroup.
	// See https://github.com/checkpoint-restore/criu/issues/3029.
	if c.checkCriu() == nil {
		return errors.New("writable cgroups cannot be used while CRIU support is enabled, set enable_criu to false")
	}
	mountInfo, err := c.os.LookupMount("/sys/fs/cgroup")
	if err != nil {
		return fmt.Errorf("failed to look up the cgroup mount: %w", err)
	}
	// nsdelegate makes the kernel treat the container's cgroup namespace as a
	// delegation boundary. Processes in the container cannot write to the
	// resource-control files of the namespace root (like memory.max).
	if !slices.Contains(strings.Split(mountInfo.VFSOptions, ","), "nsdelegate") {
		return errors.New("writable cgroups require /sys/fs/cgroup to be mounted with nsdelegate")
	}
	return nil
}

func coversCgroupMount(mounts []*runtime.Mount) (string, bool) {
	coveringPaths := []string{"/", "/sys", "/sys/fs", "/sys/fs/cgroup"}
	for _, m := range mounts {
		dst := filepath.Clean(m.GetContainerPath())
		if slices.Contains(coveringPaths, dst) {
			return dst, true
		}
	}
	return "", false
}

func (c *criService) buildWindowsSpec(
	sandboxID string,
	netNSPath string,
	containerName string,
	imageName string,
	config *runtime.ContainerConfig,
	sandboxConfig *runtime.PodSandboxConfig,
	imageConfig *imagespec.ImageConfig,
	extraMounts []*runtime.Mount,
	ociRuntime criconfig.Runtime,
) (_ []oci.SpecOpts, retErr error) {
	var specOpts []oci.SpecOpts
	specOpts = append(specOpts, customopts.WithProcessCommandLineOrArgsForWindows(config, imageConfig))

	// All containers in a pod need to have HostProcess set if it was set on the pod,
	// and vice versa no containers in the pod can be HostProcess if the pods spec
	// didn't have the field set. The only case that is valid is if these are the same value.
	cntrHpc := config.GetWindows().GetSecurityContext().GetHostProcess()
	sandboxHpc := sandboxConfig.GetWindows().GetSecurityContext().GetHostProcess()
	if cntrHpc != sandboxHpc {
		return nil, errors.New("pod spec and all containers inside must have the HostProcess field set to be valid")
	}

	if config.GetWorkingDir() != "" {
		specOpts = append(specOpts, oci.WithProcessCwd(config.GetWorkingDir()))
	} else if imageConfig.WorkingDir != "" {
		specOpts = append(specOpts, oci.WithProcessCwd(imageConfig.WorkingDir))
	} else if cntrHpc {
		specOpts = append(specOpts, oci.WithProcessCwd(`C:\hpc`))
	}

	if config.GetTty() {
		specOpts = append(specOpts, oci.WithTTY)
	}

	// Apply envs from image config first, so that envs from container config
	// can override them.
	env := append([]string{}, imageConfig.Env...)
	for _, e := range config.GetEnvs() {
		env = append(env, e.GetKey()+"="+string(e.GetValue()))
	}
	specOpts = append(specOpts, oci.WithEnv(env))

	specOpts = append(specOpts,
		// Clear the root location since hcsshim expects it.
		// NOTE: readonly rootfs doesn't work on windows.
		customopts.WithoutRoot,
		oci.WithWindowsNetworkNamespace(netNSPath),
		oci.WithHostname(sandboxConfig.GetHostname()),
	)

	specOpts = append(specOpts, customopts.WithWindowsMounts(c.os, config, extraMounts), customopts.WithWindowsDevices(config))

	// Start with the image config user and override below if RunAsUsername is not "".
	username := imageConfig.User

	windowsConfig := config.GetWindows()
	if windowsConfig != nil {
		specOpts = append(specOpts, customopts.WithWindowsResources(windowsConfig.GetResources()))
		securityCtx := windowsConfig.GetSecurityContext()
		if securityCtx != nil {
			runAsUser := securityCtx.GetRunAsUsername()
			if runAsUser != "" {
				username = runAsUser
			}
			cs := securityCtx.GetCredentialSpec()
			if cs != "" {
				specOpts = append(specOpts, customopts.WithWindowsCredentialSpec(cs))
			}
		}
	}

	// There really isn't a good Windows way to verify that the username is available in the
	// image as early as here like there is for Linux. Later on in the stack hcsshim
	// will handle the behavior of erroring out if the user isn't available in the image
	// when trying to run the init process.
	specOpts = append(specOpts, oci.WithUser(username))

	for pKey, pValue := range util.GetPassthroughAnnotations(sandboxConfig.Annotations,
		ociRuntime.PodAnnotations) {
		specOpts = append(specOpts, customopts.WithAnnotation(pKey, pValue))
	}

	for pKey, pValue := range util.GetPassthroughAnnotations(config.Annotations,
		ociRuntime.ContainerAnnotations) {
		specOpts = append(specOpts, customopts.WithAnnotation(pKey, pValue))
	}

	specOpts = append(specOpts, customopts.WithAnnotation(annotations.WindowsHostProcess, strconv.FormatBool(sandboxHpc)))
	specOpts = append(specOpts,
		oci.WithAnnotations(annotations.DefaultCRIAnnotations(sandboxID, containerName, imageName, sandboxConfig, false)),
	)

	if config.Windows != nil {
		specOpts = append(specOpts, customopts.WithWindowsAffinityCPUs(config.Windows))
	}

	return specOpts, nil
}

func (c *criService) buildDarwinSpec(
	sandboxID string,
	containerName string,
	imageName string,
	config *runtime.ContainerConfig,
	sandboxConfig *runtime.PodSandboxConfig,
	imageConfig *imagespec.ImageConfig,
	extraMounts []*runtime.Mount,
	ociRuntime criconfig.Runtime,
) (_ []oci.SpecOpts, retErr error) {
	specOpts := []oci.SpecOpts{
		customopts.WithProcessArgs(config, imageConfig),
	}

	if config.GetWorkingDir() != "" {
		specOpts = append(specOpts, oci.WithProcessCwd(config.GetWorkingDir()))
	} else if imageConfig.WorkingDir != "" {
		specOpts = append(specOpts, oci.WithProcessCwd(imageConfig.WorkingDir))
	}

	if config.GetTty() {
		specOpts = append(specOpts, oci.WithTTY)
	}

	// Apply envs from image config first, so that envs from container config
	// can override them.
	env := append([]string{}, imageConfig.Env...)
	for _, e := range config.GetEnvs() {
		env = append(env, e.GetKey()+"="+string(e.GetValue()))
	}
	specOpts = append(specOpts, oci.WithEnv(env))

	specOpts = append(specOpts, customopts.WithDarwinMounts(c.os, config, extraMounts))

	for pKey, pValue := range util.GetPassthroughAnnotations(sandboxConfig.Annotations,
		ociRuntime.PodAnnotations) {
		specOpts = append(specOpts, customopts.WithAnnotation(pKey, pValue))
	}

	for pKey, pValue := range util.GetPassthroughAnnotations(config.Annotations,
		ociRuntime.ContainerAnnotations) {
		specOpts = append(specOpts, customopts.WithAnnotation(pKey, pValue))
	}

	specOpts = append(specOpts,
		oci.WithAnnotations(annotations.DefaultCRIAnnotations(sandboxID, containerName, imageName, sandboxConfig, false)),
	)

	return specOpts, nil
}

// podNamespacePaths resolves the namespaces a container joins.
//
// A sandbox that lists namespaces in its attachments holds the pod namespaces
// itself. Only a namespace with SCOPE_SANDBOX has a path to join.
// WithPodNamespacePaths turns a namespace without a path into the host
// namespace when the pod asked for it and into an error otherwise.
//
// A sandbox that does not list namespaces is PID-backed (pause). Its process
// is a member of every pod namespace, and the paths are derived from its pid.
// A Sandbox API shim that reports neither a process nor namespaces also gets
// pid-derived paths. VM-based shims ignore CRI-generated paths.
func podNamespacePaths(sandboxPid, targetPid uint32, attachments *apitypes.SandboxAttachments) customopts.PodNamespacePaths {
	namespaces := attachments.GetLinuxNamespaces()
	if len(namespaces) == 0 {
		return customopts.PodNamespacePathsFromPid(sandboxPid, targetPid)
	}
	var paths customopts.PodNamespacePaths
	for _, ns := range namespaces {
		var path string
		if ns.GetScope() == apitypes.LinuxNamespace_SCOPE_SANDBOX {
			path = ns.GetPath()
		}
		switch runtimespec.LinuxNamespaceType(ns.GetType()) {
		case runtimespec.NetworkNamespace:
			paths.Network = path
		case runtimespec.IPCNamespace:
			paths.IPC = path
		case runtimespec.UTSNamespace:
			paths.UTS = path
		case runtimespec.PIDNamespace:
			// With SCOPE_CONTAINER, each container gets a new PID namespace.
			paths.PID = path
			paths.PrivatePID = ns.GetScope() == apitypes.LinuxNamespace_SCOPE_CONTAINER
		case runtimespec.UserNamespace:
			paths.User = path
		}
	}
	// A container targeting another container's PID namespace joins that
	// container, not the sandbox.
	if targetPid != sandboxPid {
		paths.PID = customopts.GetPIDNamespace(targetPid)
	}
	return paths
}

// linuxContainerMounts returns the mounts that the sandbox supplies for each
// container of the pod, such as /etc/hostname, /etc/hosts, /etc/resolv.conf
// and /dev/shm. A mount of the container at the same target takes precedence.
func (c *criService) linuxContainerMounts(config *runtime.ContainerConfig, attachments *apitypes.SandboxAttachments) []*runtime.Mount {
	var mounts []*runtime.Mount
	securityContext := config.GetLinux().GetSecurityContext()
	var uidMappings, gidMappings []*runtime.IDMapping
	if usernsOpts := securityContext.GetNamespaceOptions().GetUsernsOptions(); usernsOpts != nil {
		uidMappings = usernsOpts.GetUids()
		gidMappings = usernsOpts.GetGids()
	}
	hostIPC := securityContext.GetNamespaceOptions().GetIpc() == runtime.NamespaceMode_NODE

	for _, m := range attachments.GetMounts() {
		target := path.Clean(m.GetTarget())
		if m.GetType() != "bind" || !path.IsAbs(m.GetSource()) || !path.IsAbs(target) || isInCRIMounts(target, config.GetMounts()) {
			continue
		}
		// A container in the IPC namespace of the node gets the /dev/shm of
		// the node.
		if target == devShm && hostIPC {
			continue
		}
		podFile := slices.Contains([]string{etcHostname, etcHosts, resolvConfPath, devShm}, target)
		// A sandbox may not have every pod shared file, and a missing bind
		// source would be created as a directory.
		if podFile {
			if _, err := c.os.Stat(m.GetSource()); err != nil {
				continue
			}
		}
		mount := &runtime.Mount{
			ContainerPath: target,
			HostPath:      m.GetSource(),
			Readonly:      securityContext.GetReadonlyRootfs(),
		}
		// The pod shared files belong to the pod: they get its SELinux label
		// and its ID mappings. The sandbox owns the labels and the ownership
		// of any other source.
		if podFile {
			mount.SelinuxRelabel = true
			mount.UidMappings, mount.GidMappings = uidMappings, gidMappings
		}
		if target == devShm {
			mount.Readonly = false
			// XXX: tmpfs support for idmap mounts got merged in
			// Linux 6.3.
			// Our Ubuntu 22.04 CI runs with 5.15 kernels, so
			// disabling idmap mounts for this case makes the CI
			// happy (the other fs used support idmap mounts in 5.15
			// kernels).
			// We can enable this at a later stage, but as this
			// tmpfs mount is exposed empty to the container (no
			// prepopulated files) and using the hostIPC with userns
			// is blocked by k8s, we can just avoid using the
			// mappings and it should work fine.
			mount.UidMappings, mount.GidMappings = nil, nil
		}
		mounts = append(mounts, mount)
	}

	if hostIPC && !isInCRIMounts(devShm, config.GetMounts()) {
		if _, err := c.os.Stat(devShm); err == nil {
			mounts = append(mounts, &runtime.Mount{ContainerPath: devShm, HostPath: devShm})
		}
	}
	return mounts
}

func (c *criService) runtimeInfo(ctx context.Context, id string) (string, typeurl.Any, error) {
	sandboxInfo, err := c.client.SandboxStore().Get(ctx, id)
	if err == nil {
		return sandboxInfo.Runtime.Name, sandboxInfo.Runtime.Options, nil
	}
	sandboxContainer, legacyErr := c.client.ContainerService().Get(ctx, id)
	if legacyErr == nil {
		return sandboxContainer.Runtime.Name, sandboxContainer.Runtime.Options, nil
	}

	return "", nil, err
}

// resolveCgroupnsMode returns the cgroup namespace mode for a container.
//
// When CgroupnsOptions is not specified, cgroupns is used only for
// non-privileged containers on cgroup v2 hosts, for compatibility.
// cgroupns is used for hiding /sys/fs/cgroup from containers.
// https://github.com/containers/libpod/issues/4363
// https://github.com/kubernetes/enhancements/blob/0e409b47497e398b369c281074485c8de129694f/keps/sig-node/20191118-cgroups-v2.md#cgroup-namespace
//
// When CgroupnsOptions is specified, its mode is used as is (KEP-5714).
// Only CONTAINER and NODE are supported.
// NODE cannot be used with user namespaces, consistently with kube-apiserver,
// which rejects `hostCgroupNamespace: true` when `hostUsers` is false.
// https://github.com/kubernetes/enhancements/blob/master/keps/sig-node/5714-cgroupns/README.md
func resolveCgroupnsMode(securityContext *runtime.LinuxContainerSecurityContext, unifiedCgroups bool) (runtime.NamespaceMode, error) {
	nsOpts := securityContext.GetNamespaceOptions()
	cgroupnsOpts := nsOpts.GetCgroupnsOptions()
	if cgroupnsOpts == nil {
		if unifiedCgroups && !securityContext.GetPrivileged() {
			return runtime.NamespaceMode_CONTAINER, nil
		}
		return runtime.NamespaceMode_NODE, nil
	}
	switch mode := cgroupnsOpts.GetMode(); mode {
	case runtime.NamespaceMode_CONTAINER:
		return mode, nil
	case runtime.NamespaceMode_NODE:
		// Note that the zero value of NamespaceMode is POD, while a nil UsernsOptions means NODE.
		if usernsOpts := nsOpts.GetUsernsOptions(); usernsOpts != nil && usernsOpts.GetMode() == runtime.NamespaceMode_POD {
			return 0, errors.New("cgroup namespace mode NODE cannot be used with user namespaces")
		}
		return mode, nil
	default:
		return 0, fmt.Errorf("unsupported cgroup namespace mode: %s", mode)
	}
}

// snapshotOpts returns the options for the container's rootfs snapshot: the
// writable layer size requested through the container annotations, followed
// by any platform specific options.
//
// On Linux an annotation is the only way to size a container's rootfs: the
// CRI API has no equivalent of the Windows-only
// WindowsContainerResources.rootfs_size_in_bytes, which snapshotterOpts
// translates into a snapshot label on Windows.
//
// Only containerd.io/snapshot/max-size is taken, rather than every
// containerd.io/snapshot/ annotation. Other labels under that prefix are
// managed by containerd itself: the user namespace ID mappings, for one, are
// set by snapshotterOpts only when a user namespace is requested, so an
// inherited mapping label would otherwise reach the snapshotter unchallenged
// for a container that has none.
func snapshotOpts(config *runtime.ContainerConfig) ([]snapshots.Opt, error) {
	var opts []snapshots.Opt
	if size, ok := config.GetAnnotations()[snapshots.LabelSnapshotMaxSize]; ok {
		opts = append(opts, snapshots.WithLabels(map[string]string{
			snapshots.LabelSnapshotMaxSize: size,
		}))
	}

	extraOpts, err := snapshotterOpts(config)
	if err != nil {
		return nil, err
	}
	return append(opts, extraOpts...), nil
}
