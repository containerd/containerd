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

// TODO: This package import is kept to prevent merge conflicts while integrating multiple
// branches, specifically because this changes vendoring.
import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/internal/cri/annotations"
	crilabels "github.com/containerd/containerd/v2/internal/cri/labels"
	"github.com/containerd/containerd/v2/internal/cri/restoreintent"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	"github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/containerd/v2/pkg/archive"
	"github.com/containerd/containerd/v2/pkg/protobuf/proto"
	ptypes "github.com/containerd/containerd/v2/pkg/protobuf/types"
	"github.com/containerd/containerd/v2/plugins"
	"github.com/containerd/continuity/fs"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	spec "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/api/types/runc/options"
)

// containerLogFilePerm is the file permission used when saving or restoring
// the container log file to or from a checkpoint.
const containerLogFilePerm os.FileMode = 0o600

// checkpointDirPerm is the directory permission for checkpoint working
// directories created during checkpointing and restoring.
const checkpointDirPerm os.FileMode = 0o700

// checkpointStatusFilePerm is the file permission used when saving the CRI
// container status file into a checkpoint archive.
const checkpointStatusFilePerm os.FileMode = 0o600

// checkpointArchivePerm is the file permission used when creating the
// checkpoint archive file.
const checkpointArchivePerm os.FileMode = 0o600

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
	log.G(ctx).Debugf("checkIfCheckpointOCIImage input: %v", input)
	if input == "" {
		return "", nil
	}
	if info, err := os.Stat(input); err == nil {
		if !info.IsDir() {
			return "", nil
		}
		checkpointPath := filepath.Join(input, crmetadata.CheckpointDirectory)
		if _, err := os.Stat(filepath.Join(checkpointPath, "memory")); err != nil {
			return "", nil
		}
		if _, err := os.Stat(filepath.Join(checkpointPath, "state")); err != nil {
			return "", nil
		}
		log.G(ctx).Infof("Found unpacked Kata checkpoint payload in %v", input)
		return digest.FromString(input).String(), nil
	}

	checkpointImage, err := c.client.GetImage(ctx, input)
	if err != nil {
		// A missing image is not a checkpoint-detection failure. Kubelet
		// addresses images by ID (sha256:...), which GetImage cannot resolve
		// by name; failing here would break every ordinary CreateContainer.
		// The normal create path resolves the image again and reports a real
		// pull error if the image is genuinely absent.
		if errors.Is(err, errdefs.ErrNotFound) {
			return "", nil
		}
		return "", fmt.Errorf("failed to resolve checkpoint image %q: %w", input, err)
	}
	input = checkpointImage.Name()
	imageRecord, err := c.client.ImageService().Get(ctx, input)
	if err != nil {
		return "", fmt.Errorf("failed to get image from containerd %q: %w", input, err)
	}

	rawIndex, err := content.ReadBlob(ctx, c.client.ContentStore(), imageRecord.Target)
	if err != nil {
		return "", fmt.Errorf("failed to read image blob from containerd %q: %w", input, err)
	}

	var index v1.Index
	if err = json.Unmarshal(rawIndex, &index); err != nil {
		return "", fmt.Errorf("failed to unmarshall blob into OCI index: %w", err)
	}

	for _, manifest := range index.Manifests {
		if manifest.MediaType == images.MediaTypeContainerd1Checkpoint {
			log.G(ctx).Infof("Found checkpoint payload in %v", input)
			return checkpointImage.Target().Digest.String(), nil
		}
	}

	return "", nil
}

type checkpointImportData struct {
	path     string
	imageRef string
	runtime  string
	cleanup  func()
}

// newCheckpointImportDir creates the scratch directory a checkpoint payload is
// unpacked into before it is copied into the container root.
//
// It deliberately lands under RootDir (the persistent containerd root), NOT
// StateDir (the volatile state directory, conventionally a small tmpfs under
// /run). A VM rootfs diff is a sparse block-device image whose apparent size is
// the whole disk — e.g. 10GiB each for drive_0 and drive_1 — and the generic
// tar extraction path (archive.Apply/applyNaive) fills the holes, materialising
// the full size on disk. Unpacking that into a tmpfs exhausts it and fails
// CreateContainer with ENOSPC even though the source artifact on RootDir is only
// a few hundred MiB. RootDir is the same filesystem that holds the restore
// artifacts and has room for the materialised payload.
func (c *criService) newCheckpointImportDir() (string, error) {
	return os.MkdirTemp(c.config.RootDir, "cri-checkpoint-import-")
}

func (c *criService) checkpointImportPath(ctx context.Context, input string, skipBlockImages bool) (checkpointImportData, error) {
	if info, err := c.os.Stat(input); err == nil && info.IsDir() {
		return checkpointImportData{path: input}, nil
	}

	checkpointImage, err := c.client.GetImage(ctx, input)
	if err != nil {
		return checkpointImportData{}, fmt.Errorf("resolve checkpoint image %q: %w", input, err)
	}
	target, err := c.client.ImageService().Get(ctx, checkpointImage.Name())
	if err != nil {
		return checkpointImportData{}, fmt.Errorf("get checkpoint image target %q: %w", input, err)
	}
	raw, err := content.ReadBlob(ctx, c.client.ContentStore(), target.Target)
	if err != nil {
		return checkpointImportData{}, fmt.Errorf("read checkpoint image index %q: %w", input, err)
	}
	var index v1.Index
	if err := json.Unmarshal(raw, &index); err != nil {
		return checkpointImportData{}, fmt.Errorf("decode checkpoint image index %q: %w", input, err)
	}
	var checkpoint *v1.Descriptor
	for i := range index.Manifests {
		if index.Manifests[i].MediaType == images.MediaTypeContainerd1Checkpoint {
			checkpoint = &index.Manifests[i]
			break
		}
	}
	if checkpoint == nil {
		return checkpointImportData{}, fmt.Errorf("checkpoint image has no live checkpoint payload")
	}

	path, err := c.newCheckpointImportDir()
	if err != nil {
		return checkpointImportData{}, fmt.Errorf("create checkpoint import directory: %w", err)
	}
	cleanup := func() {
		if err := os.RemoveAll(path); err != nil {
			log.G(ctx).WithError(err).Warn("failed to remove temporary checkpoint import directory")
		}
	}
	reader, err := c.client.ContentStore().ReaderAt(ctx, *checkpoint)
	if err != nil {
		cleanup()
		return checkpointImportData{}, fmt.Errorf("open checkpoint payload: %w", err)
	}
	// A trusted VM restore consumes the block images (memory + rootfs diffs)
	// from the separately published artifact directory (restoreintent.Resolve),
	// not from this import directory. Materialising them here would stream and
	// write the full logical payload -- ~1.5 GiB memory plus two ~10 GiB sparse
	// diffs -- purely to satisfy legacy consumers that never read them. On that
	// path extract only the small metadata members by random access and skip
	// the block images by offset. The legacy direct-CRI path, whose shim does
	// read containerRootDir/checkpoint, keeps the full archive.Apply.
	var applyErr error
	if skipBlockImages {
		_, applyErr = extractTarMembersRandom(reader, reader.Size(), path, maxInlineCheckpointMember)
	} else {
		_, applyErr = archive.Apply(ctx, path, content.NewReader(reader))
	}
	closeErr := reader.Close()
	if applyErr != nil {
		cleanup()
		return checkpointImportData{}, fmt.Errorf("unpack checkpoint payload: %w", applyErr)
	}
	if closeErr != nil {
		cleanup()
		return checkpointImportData{}, fmt.Errorf("close checkpoint payload: %w", closeErr)
	}
	return checkpointImportData{
		path:     path,
		imageRef: index.Annotations[v1.AnnotationRefName],
		runtime:  index.Annotations["io.containerd.checkpoint.runtime"],
		cleanup:  cleanup,
	}, nil
}

// trustedRestorePhase reports the restore-phase marker a checkpoint-imported
// workload spec must carry. Only a sandbox that stored the manifest digest is
// a trusted two-phase restore target; its phase-two workload runs inside the
// restored sandbox's shim (the shim's StartShim routing needs the marker on
// the spec to know that). The legacy direct-CRI restore keeps no marker and
// stays standalone.
func trustedRestorePhase(sandbox *sandbox.Sandbox) string {
	if _, ok := sandbox.Config.GetAnnotations()[restoreintent.ManifestAnnotation]; !ok {
		return ""
	}
	return string(client.RestorePhaseWorkload)
}

func checkpointFileExists(path string) bool {
	if _, err := os.Stat(path); err != nil {
		return false
	}
	return true
}

func (c *criService) CRImportCheckpoint(
	ctx context.Context,
	meta *containerstore.Metadata,
	sandbox *sandbox.Sandbox,
	sandboxConfig *runtime.PodSandboxConfig,
) (ctrID string, retErr error) {
	start := time.Now()
	// Ensure that the image to restore the checkpoint from has been provided.
	if meta.Config.Image == nil || meta.Config.Image.Image == "" {
		return "", errors.New(`attribute "image" missing from container definition`)
	}

	inputImage := meta.Config.Image.Image
	createAnnotations := meta.Config.Annotations
	createLabels := meta.Config.Labels

	// A trusted two-phase VM restore (sandbox carries the manifest digest) binds
	// its kata restore to the artifact directory resolved by restoreintent, not
	// to this import payload. Only the legacy direct-CRI path reads the exported
	// block images from containerRootDir/checkpoint, so only that path must
	// materialise them here.
	_, trustedVMRestore := sandbox.Config.GetAnnotations()[restoreintent.ManifestAnnotation]
	checkpoint, err := c.checkpointImportPath(ctx, inputImage, trustedVMRestore)
	if err != nil {
		return "", err
	}
	if checkpoint.cleanup != nil {
		defer checkpoint.cleanup()
	}
	mountPoint := checkpoint.path
	log.G(ctx).Infof("CRImportCheckpoint mountPoint: %v", mountPoint)
	payloadPath := mountPoint
	if info, err := c.os.Stat(filepath.Join(mountPoint, crmetadata.CheckpointDirectory)); err == nil && info.IsDir() {
		payloadPath = filepath.Join(mountPoint, crmetadata.CheckpointDirectory)
	}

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
	if originalLabels == nil {
		originalLabels = make(map[string]string)
	}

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

	rootfsImageRef := config.RootfsImageRef
	if rootfsImageRef == "" {
		rootfsImageRef = checkpoint.imageRef
	}
	if rootfsImageRef == "" {
		rootfsImageRef = containerStatus.GetImage().GetImage()
	}
	image, err := c.LocalResolve(rootfsImageRef)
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
	// Never trust the reserved marker from checkpoint annotations. CRI emits it
	// only after independently identifying a VM checkpoint below.
	delete(originalAnnotations, restoreintent.RuntimeAnnotation)
	delete(originalAnnotations, restoreintent.PhaseAnnotation)
	hasMemory := checkpointFileExists(filepath.Join(payloadPath, "memory"))
	hasState := checkpointFileExists(filepath.Join(payloadPath, "state"))
	// On a trusted VM restore the import directory only holds the small
	// metadata members (the memory block image was skipped by
	// checkpointImportPath), so reliance on "memory exists" would misclassify
	// the payload. A stored restore manifest is a VM restore by definition.
	kataVMCheckpoint := trustedVMRestore || strings.HasPrefix(checkpoint.runtime, "io.containerd.kata") || hasMemory && hasState
	if kataVMCheckpoint {
		originalAnnotations[restoreintent.RuntimeAnnotation] = "true"
		// A VM checkpoint image has no OCI config, and the API forbids
		// overriding the process for a restore (the captured process runs in
		// the restored VM). The workload container spec still must carry a
		// non-empty process for OCI spec generation, so seed a harmless
		// placeholder; the shim resumes the real workload from the snapshot and
		// never execs this command.
		if len(imageConfig.Cmd) == 0 && len(imageConfig.Entrypoint) == 0 && len(meta.Config.GetCommand()) == 0 && len(meta.Config.GetArgs()) == 0 {
			imageConfig.Entrypoint = []string{"tail", "-f", "/dev/null"}
		}
	}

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
			restorePhase:          trustedRestorePhase(sandbox),
			start:                 start,
		},
	)
	if err != nil {
		log.G(ctx).Errorf("CRImportCheckpoint createContainer failed: %v", err)
		return "", err
	}

	// Confine all checkpoint content to a dedicated subdirectory of the container
	// state dir instead of unpacking it directly into the state dir, so it cannot
	// collide with containerd's own files there. Create it fresh; RemoveAll unlinks
	// any pre-existing entry without following it.
	destination := containerRootDir
	if kataVMCheckpoint {
		destination = filepath.Join(containerRootDir, crmetadata.CheckpointDirectory)
	}
	// The VM checkpoint payload carries the exported writable rootfs diffs
	// (rootfs-diff.drive_0/1): sparse block images whose apparent size is the
	// whole multi-GB disk but whose data extents are only tens of MB. The
	// generic fs.CopyDir uses io.Copy and materialises every zero block,
	// writing the full logical size again — this is the second of the three
	// times the diff is copied during a restore and dominated its cost.
	// Preserve holes here so the payload stays sparse into containerRootDir.
	if err := copyCheckpointPayload(destination, payloadPath, kataVMCheckpoint); err != nil {
		return "", fmt.Errorf("copy checkpoint payload: %w", err)
	}
	if err := assertCheckpointDirSafe(destination); err != nil {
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

// copyCheckpointPayload copies the unpacked checkpoint payload (payloadPath)
// into destination. For a VM (kata) checkpoint the payload contains sparse
// block images (rootfs diffs); use a hole-preserving copy so they are not
// materialised. Non-VM checkpoints are small and use the generic fs.CopyDir.
func copyCheckpointPayload(destination, payloadPath string, sparse bool) error {
	if !sparse {
		return fs.CopyDir(destination, payloadPath, fs.WithXAttrExclude("system.nfs4_acl"))
	}
	if err := os.MkdirAll(destination, 0755); err != nil {
		return err
	}
	err := filepath.WalkDir(payloadPath, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(payloadPath, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(destination, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return os.MkdirAll(target, info.Mode().Perm())
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case info.Mode().IsRegular():
			if err := copyFileSparse(target, path, info.Mode().Perm(), info.Size()); err != nil {
				return err
			}
			return os.Chtimes(target, time.Now(), info.ModTime())
		default:
			// Devices/fifos/sockets do not appear in a checkpoint payload.
			return nil
		}
	})
	return err
}

// copyFileSparse copies src to dst, seeking past all-zero buffers so holes in
// a sparse source stay holes, then truncating to size. Regular-file copy that
// keeps the on-disk footprint of sparse block images (e.g. a VM rootfs diff)
// small instead of writing the full logical size.
func copyFileSparse(dst, src string, perm os.FileMode, size int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	buf := make([]byte, 256*1024)
	var offset int64
	for {
		nr, rerr := in.Read(buf)
		if nr > 0 {
			chunk := buf[:nr]
			if allZero(chunk) {
				offset += int64(nr)
			} else {
				if _, err := out.Seek(offset, io.SeekStart); err != nil {
					out.Close()
					return err
				}
				if _, err := out.Write(chunk); err != nil {
					out.Close()
					return err
				}
				offset += int64(nr)
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				break
			}
			out.Close()
			return rerr
		}
	}
	// Pin to the source's logical size so a trailing hole is preserved.
	if size > offset {
		offset = size
	}
	if err := out.Truncate(offset); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// allZero reports whether b is entirely zero bytes.
func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return len(b) > 0
}

func ParseLocation(location string) (string, int, string, string, error) {
	targetParams := strings.Split(location, ";")
	targetPath := targetParams[0]
	if strings.TrimSpace(targetPath) == "" {
		return "", 0, "", "", fmt.Errorf("checkpoint location must not be empty")
	}
	if len(targetParams) == 1 {
		return targetPath, 1, "", "", nil
	}
	const extendedLocationFields = 3
	if len(targetParams) != extendedLocationFields {
		return "", 0, "", "", fmt.Errorf("invalid target path format")
	}

	index, ok := strings.CutPrefix(targetParams[1], "index=")
	if !ok {
		return targetPath, 0, "", "", fmt.Errorf("missing checkpoint index")
	}
	round, err := strconv.Atoi(index)
	if err != nil || round <= 0 {
		return targetPath, 0, "", "", fmt.Errorf("invalid checkpoint index %q", index)
	}

	pageServer, ok := strings.CutPrefix(targetParams[2], "pageServer=")
	if !ok {
		return targetPath, round, "", "", fmt.Errorf("invalid page server parameter")
	}

	checkpointImagePath := filepath.Join(targetPath, "checkpoint", strconv.Itoa(round))
	var correctMode os.FileMode = 0755
	if err := os.MkdirAll(checkpointImagePath, correctMode); err != nil {
		return targetPath, round, pageServer, "", fmt.Errorf("failed to create checkpoint dir: %w", err)
	}

	return targetPath, round, checkpointImagePath, pageServer, nil
}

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

type Spec = spec.Spec

func ReadSpec(configPath string) (*Spec, error) {
	data, err := os.ReadFile(configPath)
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
	if err := os.WriteFile(configPath, data, confFileMode); err != nil {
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

	// Kata checkpoints the VM through the hypervisor rather than CRIU.
	if !strings.HasPrefix(i.Runtime.Name, "io.containerd.kata") {
		if err := utils.CheckForCriu(utils.PodCriuVersion); err != nil {
			errorMessage := fmt.Sprintf(
				"CRIU binary not found or too old (<%d). Failed to checkpoint container %q",
				utils.PodCriuVersion,
				r.GetContainerId(),
			)
			log.G(ctx).WithError(err).Error(errorMessage)
			return nil, fmt.Errorf("%s: %w", errorMessage, err)
		}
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
		return nil, fmt.Errorf("invalid checkpoint location %q: %w", r.GetLocation(), parseErr)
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
			return nil, fmt.Errorf("checkpoint container has an invalid criu state for index %d", checkpointIndex)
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

		if rt == plugins.RuntimeRuncV2 || strings.HasPrefix(rt, "io.containerd.kata") {
			if r.Options == nil {
				r.Options = &options.CheckpointOptions{}
			}
			opts, _ := r.Options.(*options.CheckpointOptions)

			opts.Exit = rt == plugins.RuntimeRuncV2 && !leaveRunning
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

	// The hash must match what kubelet sent for this pod/container or
	// Kubernetes thinks the container definition changed and restarts it
	// (observed: kubelet StopContainer ~0.5s after a successful restore
	// Start, then "Container sandbox definition changed"). A VM checkpoint
	// image's saved container status carries only io.kubernetes.cri.* keys,
	// not the io.kubernetes.container.hash annotation, so the previous
	// "only update when both sides already have it" rule left the restored
	// container without kubelet's hash. Adopt kubelet's value whenever it
	// is present, adding the annotation if the checkpoint lacked it.
	if v, ok := createAnnotations["io.kubernetes.container.hash"]; ok {
		result["io.kubernetes.container.hash"] = v
	}

	// The restart count must likewise follow kubelet's current value.
	if v, ok := createAnnotations["io.kubernetes.container.restartCount"]; ok {
		result["io.kubernetes.container.restartCount"] = v
	}

	return result
}
