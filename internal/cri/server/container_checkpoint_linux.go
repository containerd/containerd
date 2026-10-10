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

package server

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	crmetadata "github.com/checkpoint-restore/checkpointctl/lib"
	criu "github.com/checkpoint-restore/go-criu/v7"
	_ "github.com/checkpoint-restore/go-criu/v7/stats"
	"github.com/checkpoint-restore/go-criu/v7/utils"
	crilabels "github.com/containerd/containerd/v2/internal/cri/labels"
	"github.com/containerd/continuity/fs"
	"github.com/containerd/log"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	spec "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
	"tags.cncf.io/container-device-interface/specs-go"

	"github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/internal/cri/annotations"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	"github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/containerd/v2/pkg/protobuf/proto"
	ptypes "github.com/containerd/containerd/v2/pkg/protobuf/types"
	"github.com/containerd/containerd/v2/plugins"
)

// containerLogFilePerm is the file permission used when restoring the
// container log file from a checkpoint.
const containerLogFilePerm os.FileMode = 0600

// checkpointDirPerm is the directory permission for checkpoint working
// directories created during checkpointing.
const checkpointDirPerm os.FileMode = 0o700

// copyNoFollow copies the regular file at src to dst without following a symlink
// at the final path component of src.
//
// The checkpoint code reads files (container.log, status, stats-dump, dump.log)
// out of the container state directory, which can contain entries unpacked from a
// checkpoint archive or OCI image. Those entries are externally provided, so they
// are read defensively.
//
// src is first lstat'd (which does not follow a final-component symlink) and must
// be a regular file; non-regular entries are rejected before src is ever opened.
// src is then opened with O_NOFOLLOW as a belt-and-suspenders guard in case the
// entry changes type between the lstat and the open.
func copyNoFollow(src, dst string, perm os.FileMode) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("refusing to copy %s: not a regular file", src)
	}

	in, err := os.OpenFile(src, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = io.Copy(out, in)
	return err
}

// checkpointArchiveEntryAllowed reports whether a tar entry from a checkpoint
// archive may be unpacked. Legitimate checkpoint archives contain only regular
// files and directories; other entry types (symlinks, hardlinks, device and fifo
// nodes) are not produced by the checkpoint code and are rejected as a hardening
// measure.
func checkpointArchiveEntryAllowed(hdr *tar.Header) bool {
	switch hdr.Typeflag {
	//nolint:staticcheck // TypeRegA is deprecated but we may still receive an external tar with TypeRegA
	case tar.TypeReg, tar.TypeRegA, tar.TypeDir, tar.TypeXGlobalHeader:
		return true
	default:
		return false
	}
}

// assertCheckpointDirSafe verifies that the populated restore directory contains
// only regular files and directories.
//
// The OCI-image restore path copies checkpoint content into the restore dir with
// fs.CopyDir, which (unlike the tar unpack filter) faithfully recreates any
// symlinks and special files present in the image. Restore-time consumers open
// paths under this directory, so non-regular entries are rejected before they run.
func assertCheckpointDirSafe(root string) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// d.Type() reports the entry type without following symlinks.
		if d.IsDir() || d.Type().IsRegular() {
			return nil
		}
		return fmt.Errorf("refusing to restore checkpoint: %s is not a regular file or directory", path)
	})
}

func (c *criService) checkCriu() error {
	c.checkCriuOnce.Do(func() {
		c.checkCriuErr = c.doCheckCriu()
	})
	return c.checkCriuErr
}

func (c *criService) doCheckCriu() error {
	if c.config.EnableCRIU != nil && !*c.config.EnableCRIU {
		return errors.New("criu support is disabled by configuration")
	}
	path := resolveCriuPath(c.shimPath)
	if path == "" {
		return errors.New("criu binary not found in shim path or system PATH")
	}
	client := criu.MakeCriu()
	client.SetCriuPath(path)
	version, err := client.GetCriuVersion()
	if err != nil {
		return fmt.Errorf("failed to retrieve criu version: %w", err)
	}
	if version < utils.PodCriuVersion {
		return fmt.Errorf("checkpoint/restore requires at least CRIU %d, current version is %d", utils.PodCriuVersion, version)
	}
	return nil
}

func resolveCriuPath(customPath string) string {
	if customPath != "" {
		// This logic is Linux-specific. If CRIU is ever supported on other
		// operating systems, path lookup will need to respect that OS's
		// conventions.
		for _, dir := range filepath.SplitList(customPath) {
			if !filepath.IsAbs(dir) {
				continue
			}
			criuPath := filepath.Join(dir, "criu")
			if fi, err := os.Stat(criuPath); err == nil && fi.Mode().IsRegular() && fi.Mode()&0111 != 0 {
				return criuPath
			}
		}
		return ""
	}
	if criuPath, err := exec.LookPath("criu"); err == nil {
		if absPath, err := filepath.Abs(criuPath); err == nil {
			return absPath
		}
		return criuPath
	}
	return ""
}

// checkIfCheckpointOCIImage returns checks if the input refers to a checkpoint image.
// It returns the StorageImageID of the image the input resolves to, nil otherwise.
func (c *criService) checkIfCheckpointOCIImage(ctx context.Context, input string) (string, error) {
	log.G(ctx).Infof("checkIfCheckpointOCIImage input: %v", input)
	if input == "" {
		return "", nil
	}
	if _, err := os.Stat(input); err == nil {
		log.G(ctx).Errorf("checkIfCheckpointOCIImage Stat image %q: %v", input, err)
		return "", nil
	}

	image, err := c.LocalResolve(input)
	if err != nil {
		return "", fmt.Errorf("failed to resolve image %q: %w", input, err)
	}
	containerdImage, err := c.toContainerdImage(ctx, image)
	if err != nil {
		return "", fmt.Errorf("failed to get image from containerd %q: %w", input, err)
	}
	input = containerdImage.Name()
	images, err := c.client.ImageService().Get(ctx, input)
	if err != nil {
		return "", fmt.Errorf("failed to get image from containerd %q: %w", input, err)
	}

	rawIndex, err := content.ReadBlob(ctx, c.client.ContentStore(), images.Target)
	if err != nil {
		return "", fmt.Errorf("failed to read image blob from containerd %q: %w", input, err)
	}

	var index v1.Index
	if err = json.Unmarshal(rawIndex, &index); err != nil {
		return "", fmt.Errorf("failed to unmarshall blob into OCI index: %w", err)
	}

	if index.Annotations == nil {
		log.G(ctx).Infof("checkIfCheckpointOCIImage index.Annotations is nil")
		return "", nil
	}

	ann, ok := index.Annotations[crmetadata.CheckpointAnnotationName]
	if !ok {
		log.G(ctx).Errorf("checkIfCheckpointOCIImage failed to get ann: %v", index.Annotations)
		return "", nil
	}

	log.G(ctx).Infof("Found checkpoint of container %v in %v", ann, input)

	return image.ID, nil
}

func (c *criService) CRImportCheckpoint(
	ctx context.Context,
	meta *containerstore.Metadata,
	sandbox *sandbox.Sandbox,
	sandboxConfig *runtime.PodSandboxConfig,
) (ctrID string, retErr error) {
	if !c.config.EnableExperimentalRestoreViaCreate {
		return "", errors.New("checkpoint restore via CreateContainer is disabled by configuration")
	}
	if err := c.checkCriu(); err != nil {
		return "", fmt.Errorf("checkpoint restore is not enabled: %w", err)
	}

	var mountPoint string
	start := time.Now()
	// Ensure that the image to restore the checkpoint from has been provided.
	if meta.Config.Image == nil || meta.Config.Image.Image == "" {
		return "", errors.New(`attribute "image" missing from container definition`)
	}

	inputImage := meta.Config.Image.Image
	createAnnotations := meta.Config.Annotations
	createLabels := meta.Config.Labels

	mountPoint = inputImage
	log.G(ctx).Infof("CRImportCheckpoint mountPoint: %v", mountPoint)

	// Load spec.dump from temporary directory
	dumpSpec := new(spec.Spec)
	if _, err := crmetadata.ReadJSONFile(dumpSpec, mountPoint, crmetadata.SpecDumpFile); err != nil {
		log.G(ctx).Errorf("CRImportCheckpoint failed to read %q: %v", crmetadata.SpecDumpFile, err)
		return "", fmt.Errorf("failed to read %q: %w", crmetadata.SpecDumpFile, err)
	}

	// Load config.dump from temporary directory
	config := new(crmetadata.ContainerConfig)
	if _, err := crmetadata.ReadJSONFile(config, mountPoint, crmetadata.ConfigDumpFile); err != nil {
		log.G(ctx).Errorf("CRImportCheckpoint failed to read %q: %v", crmetadata.SpecDumpFile, err)
		return "", fmt.Errorf("failed to read %q: %w", crmetadata.ConfigDumpFile, err)
	}

	// Load status.dump from temporary directory
	containerStatus := new(runtime.ContainerStatus)
	if _, err := crmetadata.ReadJSONFile(containerStatus, mountPoint, crmetadata.StatusDumpFile); err != nil {
		log.G(ctx).Errorf("CRImportCheckpoint failed to read %q: %v", crmetadata.SpecDumpFile, err)
		return "", fmt.Errorf("failed to read %q: %w", crmetadata.StatusDumpFile, err)
	}

	if meta.SandboxID == "" {
		// restore into previous sandbox
		meta.SandboxID = dumpSpec.Annotations[annotations.SandboxID]
		ctrID = config.ID
	} else {
		ctrID = ""
	}

	ctrMetadata := runtime.ContainerMetadata{}

	if meta.Config.Metadata != nil && meta.Config.Metadata.Name != "" {
		ctrMetadata.Name = containerStatus.GetMetadata().GetName()
	}

	originalAnnotations := containerStatus.GetAnnotations()
	if originalAnnotations == nil {
		originalAnnotations = make(map[string]string)
	}
	originalLabels := containerStatus.GetLabels()

	sandboxUID := sandboxConfig.GetMetadata().GetUid()

	if sandboxUID != "" {
		if _, ok := originalLabels[crilabels.KubernetesPodUIDLabel]; ok {
			originalLabels[crilabels.KubernetesPodUIDLabel] = sandboxUID
		}
		if _, ok := originalAnnotations[crilabels.KubernetesPodUIDLabel]; ok {
			originalAnnotations[crilabels.KubernetesPodUIDLabel] = sandboxUID
		}
	}

	if createLabels != nil {
		fixupLabels := []string{
			// Update the container name. It has already been update in metadata.Name.
			// It also needs to be updated in the container labels.
			crilabels.KubernetesContainerNameLabel,
			// Update pod name in the labels.
			crilabels.KubernetesPodNameLabel,
			// Also update namespace.
			crilabels.KubernetesPodNamespaceLabel,
		}

		for _, annotation := range fixupLabels {
			_, ok1 := createLabels[annotation]
			_, ok2 := originalLabels[annotation]

			// If the value is not set in the original container or
			// if it is not set in the new container, just skip
			// the step of updating metadata.
			if ok1 && ok2 {
				originalLabels[annotation] = createLabels[annotation]
			}
		}
	}

	originalAnnotations = filterAndMergeAnnotations(
		ctx,
		originalAnnotations,
		createAnnotations,
	)

	image, err := c.LocalResolve(config.RootfsImageRef)
	if err != nil {
		log.G(ctx).Errorf("CRImportCheckpoint failed to LocalResolve err: %v", err)
		return "", fmt.Errorf("failed to LocalResolve err : %w", err)
	}
	containerdImage, err := c.toContainerdImage(ctx, image)
	if err != nil {
		log.G(ctx).Errorf("CRImportCheckpoint failed to toContainerdImage err: %v", err)
		return "", fmt.Errorf("failed to toContainerdImage err : %w", err)
	}

	imageConfig := image.ImageSpec.Config
	env := append([]string{}, imageConfig.Env...)
	for _, e := range meta.Config.GetEnvs() {
		env = append(env, e.GetKey()+"="+string(e.GetValue()))
	}
	imageConfig.Env = append(imageConfig.Env, env...)

	originalAnnotations["restored"] = "true"
	originalAnnotations["checkpointedAt"] = config.CheckpointedAt.Format(time.RFC3339Nano)
	originalAnnotations["checkpointImage"] = meta.Config.Image.GetUserSpecifiedImage()

	meta.Config.Annotations = originalAnnotations

	// Remove the checkpoint image name and show the base image name in the metadata.
	// The checkpoint image name is still available in the annotations.
	meta.Config.Image.Image = containerStatus.Image.GetImage()
	meta.Config.Image.UserSpecifiedImage = containerStatus.Image.GetUserSpecifiedImage()

	cstatus, err := c.sandboxService.SandboxStatus(ctx, sandbox.Sandboxer, sandbox.ID, false)
	if err != nil {
		log.G(ctx).Errorf("CRImportCheckpoint createContainer failed to get controller status: %v", err)
		return "", fmt.Errorf("failed to get controller status: %w", err)
	}

	containerRootDir, err := c.createContainer(
		&createContainerRequest{
			ctx:                   ctx,
			containerID:           meta.ID,
			sandbox:               sandbox,
			sandboxID:             meta.SandboxID,
			imageID:               image.ID,
			containerConfig:       meta.Config,
			imageConfig:           &imageConfig,
			podSandboxConfig:      sandboxConfig,
			sandboxRuntimeHandler: sandbox.Metadata.RuntimeHandler,
			sandboxPid:            cstatus.Pid,
			NetNSPath:             sandbox.NetNSPath,
			containerName:         containerName,
			containerdImage:       &containerdImage,
			meta:                  meta,
			restore:               true,
			start:                 start,
		},
	)
	if err != nil {
		log.G(ctx).Errorf("CRImportCheckpoint createContainer failed: %v", err)
		return "", err
	}

	if err := fs.CopyDir(containerRootDir, mountPoint, fs.WithXAttrExclude("system.nfs4_acl")); err != nil {
		log.G(ctx).Errorf("CRImportCheckpoint CopyDir containerRootDir: %s failed: %v", containerRootDir, err)
		return "", err
	}

	log.G(ctx).Infof("Unpacked checkpoint in %s", containerRootDir)

	// Restore container log file (if it exists)
	containerLog := filepath.Join(containerRootDir, "container.log")
	_, err = c.os.Stat(containerLog)
	if err == nil {
		if err := c.os.CopyFile(containerLog, meta.LogPath, containerLogFilePerm); err != nil {
			return "", fmt.Errorf("restoring container log file %s failed: %w", containerLog, err)
		}
	}
	return meta.ID, nil
}

func ParseLocation(location string) (string, int, string, string, error) {
	targetParams := strings.Split(location, ";")
	maxTargetParamsLen := 3
	if len(targetParams) < maxTargetParamsLen {
		return "", 0, "", "", fmt.Errorf("invalid target path format")
	}

	targetPath := targetParams[0]
	var round int
	if _, err := fmt.Sscanf(targetParams[1], "index=%d", &round); err != nil {
		return targetPath, 0, "", "", fmt.Errorf("invalid index: %w", err)
	}

	var pageServer string
	if _, err := fmt.Sscanf(targetParams[2], "pageServer=%d", &pageServer); err != nil {
		return targetPath, round, "", "", fmt.Errorf("invalid page server: %w", err)
	}

	checkpointImagePath := filepath.Join(targetPath, "checkpoint", strconv.Itoa(round))
	var correctMode os.FileMode = 0755
	if err := os.MkdirAll(checkpointImagePath, correctMode); err != nil {
		return targetPath, round, pageServer, "", fmt.Errorf("failed to create checkpoint dir: %w", err)
	}

	return targetPath, round, checkpointImagePath, pageServer, nil
}

const (
	criuStateKey         = "io.isulad.cri.criu-state"
	criuStateFirstCheck  = "FIRST_CKPT"
	criuStateIncremental = "INC_CKPT"
	criuStateLastCheck   = "LAST_CKPT"
)

func GetSpecCriuState(ctx context.Context, annotations map[string]string, checkpointIndex int) (string, int) {
	if annotations == nil {
		log.G(ctx).Warnf("GetCriuState annotations is nil")
		return "", -1
	}

	value, exists := annotations[criuStateKey]
	var criuStatePos int
	if !exists {
		criuStatePos = -1
	} else {
		criuStatePos = 0
	}

	log.G(ctx).Infof("GetCriuState value: %s, checkpointIndex:%d criuStatePos: %d", value, checkpointIndex, criuStatePos)

	if checkpointIndex == 1 {
		return criuStateFirstCheck, 0
	} else if criuStatePos == -1 && checkpointIndex != 1 {
		log.G(ctx).Infof("GetCriuState Invalid criu index:%d in checkpoint operation", checkpointIndex)
		return "", -1
	} else {
		if value == criuStateIncremental || value == criuStateFirstCheck {
			return criuStateIncremental, 0
		} else if value == criuStateLastCheck {
			return criuStateLastCheck, 0
		} else {
			log.G(ctx).Errorf(" GetCriuState Invalid criu state:%s in checkpoint operation", value)
			return "", -1
		}
	}
}

type Spec = specs.Spec

func ReadSpec(configPath string) (*Spec, error) {
	data, err := ioutil.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read file %s: %w", configPath, err)
	}
	var spec Spec
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil, fmt.Errorf("failed to unmarshal spec: %w", err)
	}
	return &spec, nil
}

func WriteSpec(configPath string, spec *Spec) error {
	data, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal spec: %w", err)
	}
	var confFileMode os.FileMode = 0644
	if err := ioutil.WriteFile(configPath, data, confFileMode); err != nil {
		return fmt.Errorf("failed to write file %s: %w", configPath, err)
	}
	return nil
}

func SetCriuState(ctx context.Context, configPath, criuState string) error {
	log.G(ctx).Infof("SetCriuState enter, configPath: %s", configPath)
	spec, err := ReadSpec(configPath)
	if err != nil {
		log.G(ctx).Errorf("SetCriuState Error read spec: %v", err)
		return fmt.Errorf("error reading spec: %w", err)
	}

	if spec.Annotations == nil {
		spec.Annotations = make(map[string]string)
	}

	if existing, ok := spec.Annotations[criuStateKey]; ok {
		log.G(ctx).Infof("SetCriuState criu-state exist with value %s, update to %s", existing, criuState)
	} else {
		log.G(ctx).Infof("SetCriuState criu-state does not exist, adding it with value %s", criuState)
	}
	spec.Annotations[criuStateKey] = criuState

	if err := WriteSpec(configPath, spec); err != nil {
		log.G(ctx).Errorf("SetCriuState Error updated spec: %v", err)
		return fmt.Errorf("SetCriuState Error updated spec: %w", err)
	}

	log.G(ctx).Infof("SetCriuState successfully")
	return nil
}

func (c *criService) CheckpointContainer(ctx context.Context, r *runtime.CheckpointContainerRequest) (*runtime.CheckpointContainerResponse, error) {
	start := time.Now()
	if err := c.checkCriu(); err != nil {
		log.G(ctx).WithError(err).Errorf("Failed to checkpoint container %q", r.GetContainerId())
		return nil, fmt.Errorf("failed to checkpoint container %q: %w", r.GetContainerId(), err)
	}

	criContainerStatus, err := c.ContainerStatus(ctx, &runtime.ContainerStatusRequest{
		ContainerId: r.GetContainerId(),
	})
	if err != nil {
		return nil, fmt.Errorf("an error occurred when trying to find container the container status %q: %w", r.GetContainerId(), err)
	}

	container, err := c.containerStore.Get(r.GetContainerId())
	if err != nil {
		return nil, fmt.Errorf("an error occurred when trying to find container %q: %w", r.GetContainerId(), err)
	}

	state := container.Status.Get().State()
	if state != runtime.ContainerState_CONTAINER_RUNNING {
		return nil, fmt.Errorf(
			"container %q is in %s state. only %s containers can be checkpointed",
			container.ID,
			criContainerStateToString(state),
			criContainerStateToString(runtime.ContainerState_CONTAINER_RUNNING),
		)
	}

	i, err := container.Container.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("get container info: %w", err)
	}

	configJSON, err := json.Marshal(&crmetadata.ContainerConfig{
		ID:              container.ID,
		Name:            container.Name,
		RootfsImageName: criContainerStatus.GetStatus().GetImage().GetImage(),
		RootfsImageRef:  criContainerStatus.GetStatus().GetImageRef(),
		OCIRuntime:      i.Runtime.Name,
		RootfsImage:     criContainerStatus.GetStatus().GetImage().GetImage(),
		CheckpointedAt:  time.Now(),
		CreatedTime:     i.CreatedAt,
	})
	if err != nil {
		return nil, fmt.Errorf("generating container config JSON failed: %w", err)
	}

	log.G(ctx).Infof("criService Checkpointcontainer, id: %s, Location: %s", r.GetContainerId(), r.GetLocation())
	targetPath, checkpointIndex, checkpointImagePath, pageServer, parseErr := ParseLocation(r.GetLocation())
	if parseErr != nil {
		log.G(ctx).Debugf("failed to parse location %q: %v", r.GetLocation(), parseErr)
	}
	log.G(ctx).Infof("criService Checkpointcontainer, target_path: %s, checkpoint_index: %d, checkpointImagePath: %s, pageServer: %s", targetPath, checkpointIndex, checkpointImagePath, pageServer)

	task, err := container.Container.Task(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get task for container %q: %w", container.ID, err)
	}

	// 首次checkpoint时，目录checkpointPath下还没有spec文件，不需要读取
	criuState := criuStateFirstCheck
	specFile := filepath.Join(c.getContainerRootDir(r.GetContainerId()), "config.json")
	parentPath := ""
	if checkpointIndex > 1 {
		parentPath = fmt.Sprintf("../%d/", checkpointIndex-1)

		var pos int
		spec, err := ReadSpec(specFile)
		if err != nil {
			log.G(ctx).Errorf("checkpoint container ReadSpec failed: %v", err)
			return nil, fmt.Errorf("ReadSpec failed: %w", err)
		}

		criuState, pos = GetSpecCriuState(ctx, spec.Annotations, checkpointIndex)
		if pos == -1 {
			log.G(ctx).Errorf("checkpoint container GetCriuState failed")
			return nil, fmt.Errorf("GetCriuState failed: %w", err)
		}
	}

	log.G(ctx).Infof("criService Checkpointcontainer, checkpointIndex: %d, criuState: %s, specFile: %s", checkpointIndex, criuState, specFile)

	img, err := task.Checkpoint(ctx, []client.CheckpointTaskOpts{withCheckpointOpts(i.Runtime.Name, c.getContainerRootDir(r.GetContainerId()), checkpointImagePath, parentPath, criuState)}...)
	if err != nil {
		return nil, fmt.Errorf("checkpointing container %q failed: %w", container.ID, err)
	}

	// the checkpoint image has been provided as an index with manifests representing the tar of criu data, the rw layer, and the config
	var (
		index        v1.Index
		rawIndex     []byte
		targetDesc   = img.Target()
		contentStore = img.ContentStore()
	)

	// Once all content from the checkpoint image has been saved, the
	// checkpoint image can be remove from the local image store.
	defer c.client.ImageService().Delete(ctx, img.Metadata().Name)

	if criuState != criuStateFirstCheck {
		log.G(ctx).Infof("criService Checkpointcontainer, checkpointIndex: %d, criuState: %s, specFile: %s", checkpointIndex, criuState, specFile)
		err = SetCriuState(ctx, specFile, criuState)
		if err != nil {
			log.G(ctx).Errorf("checkpoint container SetCriuState err: %v", err)
			return nil, err
		}
		return &runtime.CheckpointContainerResponse{}, nil
	}

	rawIndex, err = content.ReadBlob(ctx, contentStore, targetDesc)
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve checkpoint index blob from content store: %w", err)
	}
	if err = json.Unmarshal(rawIndex, &index); err != nil {
		return nil, fmt.Errorf("failed to unmarshall blob into checkpoint data OCI index: %w", err)
	}

	cpPath := targetPath
	if err := os.MkdirAll(cpPath, checkpointDirPerm); err != nil {
		return nil, err
	}

	log.G(ctx).Infof("criService Checkpointcontainer4, cpPath: %s", cpPath)

	if err := os.WriteFile(filepath.Join(cpPath, crmetadata.ConfigDumpFile), configJSON, 0o600); err != nil {
		return nil, err
	}

	containerStatus, err := json.Marshal(criContainerStatus.GetStatus())
	if err != nil {
		return nil, fmt.Errorf("failed to marshal container status: %w", err)
	}

	if err := os.WriteFile(filepath.Join(cpPath, crmetadata.StatusDumpFile), containerStatus, 0o600); err != nil {
		return nil, err
	}

	// walk the manifests and pull out the blobs that we need to save in the checkpoint tarball:
	// - the checkpoint criu data
	// - the rw diff tarball
	// - the spec blob
	for _, manifest := range index.Manifests {
		switch manifest.MediaType {
		case images.MediaTypeContainerd1Checkpoint:
			if err := writeCriuCheckpointData(ctx, contentStore, manifest, cpPath); err != nil {
				return nil, fmt.Errorf("failed to copy CRIU checkpoint blob to checkpoint dir: %w", err)
			}
		case v1.MediaTypeImageLayerGzip:
			if err := writeRootFsDiffTar(ctx, contentStore, manifest, cpPath); err != nil {
				return nil, fmt.Errorf("failed to copy rw filesystem layer blob to checkpoint dir: %w", err)
			}
		case images.MediaTypeContainerd1CheckpointConfig:
			if err := writeSpecDumpFile(ctx, contentStore, manifest, cpPath); err != nil {
				return nil, fmt.Errorf("failed to copy container spec blob to checkpoint dir: %w", err)
			}
		default:
		}
	}

	containerCheckpointTimer.WithValues(i.Runtime.Name).UpdateSince(start)

	var targetFileMode os.FileMode = 0644
	if err = c.os.CopyFile(filepath.Join(targetPath, crmetadata.StatusDumpFile), filepath.Join(c.getContainerRootDir(r.GetContainerId()), "config.json"), targetFileMode); err != nil {
		log.G(ctx).Errorf("checkpoint container CopyFile err: %v", err)
		return nil, err
	}
	err = SetCriuState(ctx, specFile, criuState)
	if err != nil {
		log.G(ctx).Errorf("checkpoint container SetCriuState err: %v", err)
		return nil, err
	}

	log.G(ctx).Infof("checkpoint container successful for %s", r.GetContainerId())

	return &runtime.CheckpointContainerResponse{}, nil
}

func withCheckpointOpts(rt, rootDir, imagePath, parentPath, criuState string) client.CheckpointTaskOpts {
	return func(r *client.CheckpointTaskInfo) error {
		// Kubernetes currently supports checkpointing of container
		// as part of the Forensic Container Checkpointing KEP.
		// This implies that the container is never stopped
		leaveRunning := true
		r.ParentCheckpoint = digest.Digest(parentPath)
		r.CritState = criuState

		if criuState == criuStateFirstCheck {
			leaveRunning = false
		}

		switch rt {
		case plugins.RuntimeRuncV2:
			if r.Options == nil {
				r.Options = &options.CheckpointOptions{}
			}
			opts, _ := r.Options.(*options.CheckpointOptions)

			opts.Exit = !leaveRunning
			opts.WorkPath = rootDir
			opts.ImagePath = imagePath
			opts.ParentPath = parentPath
		}
		return nil
	}
}

func writeCriuCheckpointData(ctx context.Context, store content.Store, desc v1.Descriptor, cpPath string) error {
	ra, err := store.ReaderAt(ctx, desc)
	if err != nil {
		return err
	}
	defer ra.Close()

	checkpointDirectory := filepath.Join(cpPath, crmetadata.CheckpointDirectory)
	// This is the criu data tarball. Let's unpack it
	// and put it into the crmetadata.CheckpointDirectory directory.
	if err := os.MkdirAll(checkpointDirectory, 0o700); err != nil {
		return err
	}
	tr := tar.NewReader(content.NewReader(ra))
	for {
		header, err := tr.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
		if strings.Contains(header.Name, "..") {
			return fmt.Errorf("found illegal string '..' in checkpoint archive")
		}
		destFile, err := os.Create(filepath.Join(checkpointDirectory, header.Name))
		if err != nil {
			return err
		}
		defer destFile.Close()

		_, err = io.CopyN(destFile, tr, header.Size)
		if err != nil {
			return err
		}
	}
	return nil
}

func writeRootFsDiffTar(ctx context.Context, store content.Store, desc v1.Descriptor, cpPath string) error {
	ra, err := store.ReaderAt(ctx, desc)
	if err != nil {
		return err
	}
	defer ra.Close()

	// the rw layer tarball
	f, err := os.Create(filepath.Join(cpPath, crmetadata.RootFsDiffTar))
	if err != nil {
		return err
	}
	defer f.Close()

	_, err = io.Copy(f, content.NewReader(ra))
	if err != nil {
		return err
	}

	return nil
}

func writeSpecDumpFile(ctx context.Context, store content.Store, desc v1.Descriptor, cpPath string) error {
	// this is the container spec
	f, err := os.Create(filepath.Join(cpPath, crmetadata.SpecDumpFile))
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := content.ReadBlob(ctx, store, desc)
	if err != nil {
		return err
	}
	var any ptypes.Any
	if err := proto.Unmarshal(data, &any); err != nil {
		return err
	}
	_, err = f.Write(any.Value)
	if err != nil {
		return err
	}

	return nil
}

func filterAndMergeAnnotations(
	ctx context.Context,
	checkpointAnnotations map[string]string,
	createAnnotations map[string]string,
) map[string]string {
	result := make(map[string]string)

	for k, v := range checkpointAnnotations {
		if strings.HasPrefix(k, "cdi.k8s.io/") || k == "cdi.k8s.io" {
			log.G(ctx).Warnf("Denying annotation %q in checkpoint restore", k)
			continue
		}
		result[k] = v
	}

	// The hash also needs to be update or Kubernetes thinks the container needs to be restarted
	_, ok1 := createAnnotations["io.kubernetes.container.hash"]
	_, ok2 := result["io.kubernetes.container.hash"]

	if ok1 && ok2 {
		result["io.kubernetes.container.hash"] = createAnnotations["io.kubernetes.container.hash"]
	}

	// The restart count also needs to be correctly updated
	_, ok1 = createAnnotations["io.kubernetes.container.restartCount"]
	_, ok2 = result["io.kubernetes.container.restartCount"]

	if ok1 && ok2 {
		result["io.kubernetes.container.restartCount"] = createAnnotations["io.kubernetes.container.restartCount"]
	}

	return result
}
