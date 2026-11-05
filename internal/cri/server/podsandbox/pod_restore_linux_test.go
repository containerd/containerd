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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/core/snapshots"
	crilabels "github.com/containerd/containerd/v2/internal/cri/labels"
	containerstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	"github.com/containerd/containerd/v2/pkg/labels"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
	ocispec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestPrepareRestoreContainersUsesOnlyOptionDataAndCheckpointFiles(t *testing.T) {
	options, checkpointConfig, restoreConfig := writeRestoreFixture(t)

	containers, err := prepareRestoreContainers(options)
	require.NoError(t, err)
	defer closeRestoreContainers(containers)
	require.Len(t, containers, 1)
	assert.Equal(t, "new-container-id", containers[0].id)
	assert.Equal(t, "app", containers[0].name)
	assert.Equal(t, filepath.Join(options.CheckpointPath, checkpointArchiveName("old-container-id")), containers[0].archive.Name())
	assert.Equal(t, digest.FromString("base-image"), containers[0].imageRef)

	t.Run("container config mismatch", func(t *testing.T) {
		bad := proto.Clone(restoreConfig).(*runtime.ContainerConfig)
		bad.WorkingDir = "/different"
		badAny, err := typeurl.MarshalAny(bad)
		require.NoError(t, err)
		mismatch := options
		mismatch.Containers = append([]sandbox.PodRestoreContainer(nil), options.Containers...)
		mismatch.Containers[0].Config = badAny
		_, err = prepareRestoreContainers(mismatch)
		require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	})

	t.Run("sandbox config mismatch", func(t *testing.T) {
		bad := proto.Clone(checkpointConfig).(*runtime.PodSandboxConfig)
		bad.Linux.Sysctls = map[string]string{"net.ipv4.ip_unprivileged_port_start": "1024"}
		badAny, err := typeurl.MarshalAny(bad)
		require.NoError(t, err)
		mismatch := options
		mismatch.SandboxConfig = badAny
		_, err = prepareRestoreContainers(mismatch)
		require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	})

	t.Run("container identity mismatch", func(t *testing.T) {
		bad := proto.Clone(restoreConfig).(*runtime.ContainerConfig)
		bad.Metadata.Name = "different"
		badAny, err := typeurl.MarshalAny(bad)
		require.NoError(t, err)
		mismatch := options
		mismatch.Containers = append([]sandbox.PodRestoreContainer(nil), options.Containers...)
		mismatch.Containers[0].Config = badAny
		_, err = prepareRestoreContainers(mismatch)
		require.ErrorContains(t, err, "does not match option name")
	})

	t.Run("controller validates its own archive layout", func(t *testing.T) {
		manifest, err := readPodCheckpointManifest(options.CheckpointPath)
		require.NoError(t, err)
		manifest.Containers[0].Archive = "../outside"
		writeJSONFile(t, filepath.Join(options.CheckpointPath, podCheckpointManifestFile), manifest)
		_, err = prepareRestoreContainers(options)
		require.ErrorContains(t, err, "invalid archive name")
	})
}

func TestDecodePodCheckpointManifestIsStrict(t *testing.T) {
	valid, err := json.Marshal(podCheckpointManifest{
		Version:   podCheckpointManifestVersion,
		SandboxID: "sandbox",
		Containers: []podCheckpointManifestContainer{{
			Name:    "app",
			ID:      "container",
			Archive: checkpointArchiveName("container"),
			Config:  json.RawMessage(`{}`),
			Status:  json.RawMessage(`{}`),
		}},
	})
	require.NoError(t, err)

	var manifest podCheckpointManifest
	err = decodeStrictJSON(append(valid, []byte(`{"second":true}`)...), &manifest)
	require.ErrorContains(t, err, "multiple JSON values")

	withUnknown := append(valid[:len(valid)-1], []byte(`,"unknown":true}`)...)
	err = decodeStrictJSON(withUnknown, &manifest)
	require.ErrorContains(t, err, "unknown field")
}

func TestCheckpointRestoreRejectsSymlinkArtifacts(t *testing.T) {
	options, _, _ := writeRestoreFixture(t)
	archive := filepath.Join(options.CheckpointPath, checkpointArchiveName("old-container-id"))
	target := filepath.Join(t.TempDir(), "archive")
	require.NoError(t, os.WriteFile(target, []byte("outside"), 0o600))
	require.NoError(t, os.Remove(archive))
	require.NoError(t, os.Symlink(target, archive))

	_, err := prepareRestoreContainers(options)
	require.Error(t, err)
}

func TestCheckpointRestoreRejectsFIFOArtifacts(t *testing.T) {
	for _, test := range []struct {
		name string
		file string
	}{
		{name: "pod config", file: podCheckpointConfigFile},
		{name: "manifest", file: podCheckpointManifestFile},
		{name: "container archive", file: checkpointArchiveName("old-container-id")},
	} {
		t.Run(test.name, func(t *testing.T) {
			options, _, _ := writeRestoreFixture(t)
			path := filepath.Join(options.CheckpointPath, test.file)
			require.NoError(t, os.Remove(path))
			require.NoError(t, unix.Mkfifo(path, 0o600))

			result := make(chan error, 1)
			go func() {
				containers, err := prepareRestoreContainers(options)
				result <- errors.Join(err, closeRestoreContainers(containers))
			}()

			select {
			case err := <-result:
				require.ErrorContains(t, err, "not a regular file")
			case <-time.After(5 * time.Second):
				// Release a blocking open before failing so no goroutine is left behind.
				fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
				require.NoError(t, err)
				<-result
				require.NoError(t, unix.Close(fd))
				t.Fatal("restore preparation blocked opening a FIFO")
			}
		})
	}
}

func TestPrepareRestoreContainersDoesNotReplayCheckpointCDIDevices(t *testing.T) {
	options, _, _ := writeRestoreFixture(t)
	manifest, err := readPodCheckpointManifest(options.CheckpointPath)
	require.NoError(t, err)
	checkpointConfig := new(runtime.ContainerConfig)
	require.NoError(t, json.Unmarshal(manifest.Containers[0].Config, checkpointConfig))
	checkpointConfig.CDIDevices = []*runtime.CDIDevice{{Name: "vendor.example/device=host-secret"}}
	manifest.Containers[0].Config, err = json.Marshal(checkpointConfig)
	require.NoError(t, err)
	writeJSONFile(t, filepath.Join(options.CheckpointPath, podCheckpointManifestFile), manifest)

	containers, err := prepareRestoreContainers(options)
	require.NoError(t, err)
	defer closeRestoreContainers(containers)
	require.Len(t, containers, 1)
	assert.Empty(t, containers[0].config.GetCDIDevices())
}

func TestReadPodCheckpointMetadataIsBoundedAndNoFollow(t *testing.T) {
	t.Run("manifest symlink", func(t *testing.T) {
		checkpointDir := t.TempDir()
		target := filepath.Join(t.TempDir(), "manifest")
		require.NoError(t, os.WriteFile(target, []byte("{}"), 0o600))
		require.NoError(t, os.Symlink(target, filepath.Join(checkpointDir, podCheckpointManifestFile)))

		_, err := readPodCheckpointManifest(checkpointDir)
		require.Error(t, err)
	})

	t.Run("oversized config", func(t *testing.T) {
		checkpointDir := t.TempDir()
		config := filepath.Join(checkpointDir, podCheckpointConfigFile)
		file, err := os.OpenFile(config, os.O_CREATE|os.O_WRONLY, 0o600)
		require.NoError(t, err)
		require.NoError(t, file.Truncate(maxPodCheckpointConfigSize+1))
		require.NoError(t, file.Close())

		_, err = readPodCheckpointConfig(checkpointDir)
		require.ErrorContains(t, err, "exceeds limit")
	})

	t.Run("config with a field from a newer CRI API", func(t *testing.T) {
		checkpointDir := t.TempDir()
		data := []byte(`{"hostname":"pod","fieldFromNewerCRIAPI":true}`)
		require.NoError(t, os.WriteFile(filepath.Join(checkpointDir, podCheckpointConfigFile), data, 0o600))

		config, err := readPodCheckpointConfig(checkpointDir)
		require.NoError(t, err)
		assert.Equal(t, "pod", config.GetHostname())
	})

	t.Run("config with trailing data", func(t *testing.T) {
		checkpointDir := t.TempDir()
		data := []byte(`{"hostname":"pod"}{}`)
		require.NoError(t, os.WriteFile(filepath.Join(checkpointDir, podCheckpointConfigFile), data, 0o600))

		_, err := readPodCheckpointConfig(checkpointDir)
		require.Error(t, err)
	})
}

func TestValidateCheckpointIndex(t *testing.T) {
	validIndex := func() imagespec.Index {
		descriptor := func(mediaType string) imagespec.Descriptor {
			return imagespec.Descriptor{MediaType: mediaType, Digest: digest.FromString(mediaType), Size: 1}
		}
		return imagespec.Index{
			Versioned: specs.Versioned{SchemaVersion: 2},
			Annotations: map[string]string{
				imagespec.AnnotationRefName: "base-image",
				checkpointRuntimeNameLabel:  "io.containerd.runc.v2",
				checkpointSnapshotterLabel:  "overlayfs",
			},
			Manifests: []imagespec.Descriptor{
				descriptor(images.MediaTypeContainerd1Checkpoint),
				descriptor(images.MediaTypeContainerd1CheckpointConfig),
				descriptor(images.MediaTypeContainerd1CheckpointOptions),
				descriptor(images.MediaTypeContainerd1CheckpointRuntimeOptions),
				descriptor(imagespec.MediaTypeImageLayerGzip),
			},
		}
	}

	index := validIndex()
	rw, err := validateCheckpointIndex(&index)
	require.NoError(t, err)
	assert.Equal(t, imagespec.MediaTypeImageLayerGzip, rw.MediaType)

	t.Run("task host path annotation", func(t *testing.T) {
		index := validIndex()
		index.Manifests[0].Annotations = map[string]string{"RestoreFromPath": "/host"}
		_, err := validateCheckpointIndex(&index)
		require.ErrorContains(t, err, "forbidden annotations")
	})

	t.Run("layer uncompressed annotation", func(t *testing.T) {
		index := validIndex()
		index.Manifests[4].Annotations = map[string]string{labels.LabelUncompressed: digest.FromString("layer").String()}
		_, err := validateCheckpointIndex(&index)
		require.NoError(t, err)
	})

	t.Run("layer control annotation", func(t *testing.T) {
		index := validIndex()
		index.Manifests[4].Annotations = map[string]string{"RestoreFromPath": "/host"}
		_, err := validateCheckpointIndex(&index)
		require.ErrorContains(t, err, "forbidden annotations")
	})

	t.Run("duplicate task descriptor", func(t *testing.T) {
		index := validIndex()
		index.Manifests = append(index.Manifests, index.Manifests[0])
		_, err := validateCheckpointIndex(&index)
		require.ErrorContains(t, err, "too many")
	})

	t.Run("unknown descriptor", func(t *testing.T) {
		index := validIndex()
		index.Manifests = append(index.Manifests, imagespec.Descriptor{
			MediaType: "application/vnd.example.host-control",
			Digest:    digest.FromString("unknown"),
			Size:      1,
		})
		_, err := validateCheckpointIndex(&index)
		require.ErrorContains(t, err, "unsupported descriptor")
	})

	t.Run("oversized metadata", func(t *testing.T) {
		index := validIndex()
		index.Manifests[1].Size = maxPodCheckpointManifestSize + 1
		_, err := validateCheckpointIndex(&index)
		require.ErrorContains(t, err, "outside the allowed range")
	})
}

func TestCheckpointArchiveNamesAreNeverImported(t *testing.T) {
	targetDigest := digest.FromString("checkpoint-index")
	index := &imagespec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []imagespec.Descriptor{{
			MediaType: imagespec.MediaTypeImageIndex,
			Digest:    targetDigest,
			Size:      42,
			Annotations: map[string]string{
				images.AnnotationImageName:  "registry.example/victim:latest",
				imagespec.AnnotationRefName: "victim:latest",
			},
		}},
	}
	target, err := checkpointTargetFromIndex(index)
	require.NoError(t, err)
	assert.Equal(t, targetDigest, target.Digest)
	assert.Empty(t, target.Annotations)

	t.Run("multiple image records", func(t *testing.T) {
		index := *index
		index.Manifests = append(append([]imagespec.Descriptor(nil), index.Manifests...), index.Manifests[0])
		_, err := checkpointTargetFromIndex(&index)
		require.ErrorContains(t, err, "instead of exactly one")
	})

	t.Run("control annotation", func(t *testing.T) {
		index := *index
		index.Manifests = append([]imagespec.Descriptor(nil), index.Manifests...)
		index.Manifests[0].Annotations = map[string]string{"RestoreFromPath": "/host"}
		_, err := checkpointTargetFromIndex(&index)
		require.ErrorContains(t, err, "unsupported annotation")
	})
}

func TestValidateRestoreImageConfigUsesImmutableDigest(t *testing.T) {
	checkpoint := digest.FromString("checkpoint-image-config")
	require.NoError(t, validateRestoreImageConfig(checkpoint, checkpoint))

	err := validateRestoreImageConfig(checkpoint, digest.FromString("different-image-config"))
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	require.ErrorContains(t, err, "does not match checkpoint digest")
}

func TestRestoreContainerImageConfigDigestUsesCRIMetadata(t *testing.T) {
	expected := digest.FromString("resolved-image-config")
	metadataData, err := json.Marshal(&containerstore.Metadata{
		ID:       "new-container",
		ImageRef: expected.String(),
	})
	require.NoError(t, err)
	info := containers.Container{
		Extensions: map[string]typeurl.Any{
			crilabels.ContainerMetadataExtension: &anypb.Any{Value: metadataData},
		},
	}

	actual, err := restoreContainerImageConfigDigest(info, "new-container")
	require.NoError(t, err)
	assert.Equal(t, expected, actual)

	_, err = restoreContainerImageConfigDigest(info, "different-container")
	require.ErrorContains(t, err, "does not match container ID")
}

func TestImportContainerCheckpointRetainsContentUntilImageDeletion(t *testing.T) {
	ctx := namespaces.WithNamespace(t.Context(), "k8s.io")
	root := t.TempDir()
	blobs, err := local.NewStore(filepath.Join(root, "content"))
	require.NoError(t, err)
	bdb, err := bolt.Open(filepath.Join(root, "metadata.db"), 0o600, nil)
	require.NoError(t, err)
	db := metadata.NewDB(bdb, blobs, nil)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	require.NoError(t, db.Init(ctx))

	baseDigest := digest.FromString("base-image")
	containerID := "restored-container"
	metadataData, err := json.Marshal(&containerstore.Metadata{
		ID:       containerID,
		ImageRef: baseDigest.String(),
	})
	require.NoError(t, err)
	containerService := metadata.NewContainerStore(db)
	restoreSpec, err := typeurl.MarshalAny(&ocispec.Spec{Process: &ocispec.Process{}, Linux: &ocispec.Linux{}})
	require.NoError(t, err)
	_, err = containerService.Create(ctx, containers.Container{
		ID:          containerID,
		SandboxID:   "restored-sandbox",
		Runtime:     containers.RuntimeInfo{Name: "io.containerd.runc.v2"},
		Spec:        restoreSpec,
		Snapshotter: "test",
		SnapshotKey: "restored-rootfs",
		Extensions: map[string]typeurl.Any{
			crilabels.ContainerMetadataExtension: &anypb.Any{Value: metadataData},
		},
	})
	require.NoError(t, err)
	taskClient := &checkpointRecoveryTaskClient{}
	leaseManager := &checkpointImportLeaseManager{Manager: metadata.NewLeaseManager(db)}
	c, err := client.New("", client.WithServices(
		client.WithContentStore(db.ContentStore()),
		client.WithImageStore(metadata.NewImageStore(db)),
		client.WithLeasesService(leaseManager),
		client.WithContainerStore(containerService),
		client.WithSnapshotters(map[string]snapshots.Snapshotter{"test": checkpointImportSnapshotter{}}),
		client.WithDiffService(checkpointImportDiffer{}),
		client.WithTaskClient(taskClient),
	))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, c.Close()) })

	tarData := func(files map[string][]byte) []byte {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		if _, ok := files[imagespec.ImageLayoutFile]; ok {
			for _, name := range []string{"blobs/", "blobs/sha256/"} {
				require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755}))
			}
		}
		for name, data := range files {
			require.NoError(t, tw.WriteHeader(&tar.Header{
				Name: name, Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg,
			}))
			_, err := tw.Write(data)
			require.NoError(t, err)
		}
		require.NoError(t, tw.Close())
		return buf.Bytes()
	}
	files := map[string][]byte{"oci-layout": []byte(`{"imageLayoutVersion":"1.0.0"}`)}
	addBlob := func(mediaType string, data []byte) imagespec.Descriptor {
		desc := imagespec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(data),
			Size:      int64(len(data)),
		}
		files["blobs/sha256/"+desc.Digest.Encoded()] = data
		return desc
	}
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	_, err = zw.Write(tarData(map[string][]byte{"restored.txt": []byte("restored data")}))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	configData, err := proto.Marshal(typeurl.MarshalProto(restoreSpec))
	require.NoError(t, err)
	index := imagespec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Annotations: map[string]string{
			checkpointRuntimeNameLabel: "io.containerd.runc.v2",
			checkpointSnapshotterLabel: "test",
		},
		Manifests: []imagespec.Descriptor{
			addBlob(images.MediaTypeContainerd1Checkpoint, tarData(map[string][]byte{"inventory.img": []byte("checkpoint data")})),
			addBlob(images.MediaTypeContainerd1CheckpointConfig, configData),
			addBlob(images.MediaTypeContainerd1CheckpointOptions, []byte("checkpoint options")),
			addBlob(images.MediaTypeContainerd1CheckpointRuntimeOptions, []byte("runtime options")),
			addBlob(imagespec.MediaTypeImageLayerGzip, compressed.Bytes()),
		},
	}
	indexData, err := json.Marshal(index)
	require.NoError(t, err)
	target := addBlob(imagespec.MediaTypeImageIndex, indexData)
	files["index.json"], err = json.Marshal(imagespec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []imagespec.Descriptor{target},
	})
	require.NoError(t, err)
	archivePath := filepath.Join(root, "checkpoint.tar")
	require.NoError(t, os.WriteFile(archivePath, tarData(files), 0o600))
	archive, err := os.Open(archivePath)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, archive.Close()) })

	const imageName = "localhost/checkpoint:restore"
	service := &CheckpointService{client: c, rootDir: root}
	input := restoreContainer{id: containerID, name: "app", archive: archive, imageRef: baseDigest}
	err = service.importContainerCheckpoint(ctx, "other-sandbox", input, imageName)
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument, "the container must belong to the restored sandbox")
	taskClient.existingID = containerID
	err = service.importContainerCheckpoint(ctx, "restored-sandbox", input, imageName)
	require.ErrorIs(t, err, errdefs.ErrFailedPrecondition, "a container with a task must not be overwritten")
	taskClient.existingID = ""
	for _, tc := range []struct {
		name   string
		change func(*ocispec.Spec)
		field  string
	}{
		{name: "resolved seccomp policy changed", field: "seccomp", change: func(spec *ocispec.Spec) { spec.Linux.Seccomp = &ocispec.LinuxSeccomp{DefaultAction: ocispec.ActErrno} }},
		{name: "resolved uid changed", field: "credentials", change: func(spec *ocispec.Spec) { spec.Process.User.UID = 1000 }},
		{name: "resolved gid changed", field: "credentials", change: func(spec *ocispec.Spec) { spec.Process.User.GID = 1000 }},
		{name: "resolved groups changed", field: "credentials", change: func(spec *ocispec.Spec) { spec.Process.User.AdditionalGids = []uint32{1234} }},
		{name: "resolved capabilities changed", field: "capabilities", change: func(spec *ocispec.Spec) {
			spec.Process.Capabilities = &ocispec.LinuxCapabilities{Bounding: []string{"CAP_CHOWN"}}
		}},
		{name: "resolved device changed", field: "devices", change: func(spec *ocispec.Spec) {
			spec.Linux.Devices = []ocispec.LinuxDevice{{Path: "/dev/checkpoint-test", Type: "c", Major: 1, Minor: 3}}
		}},
		{name: "resolved device access changed", field: "device access", change: func(spec *ocispec.Spec) {
			spec.Linux.Resources = &ocispec.LinuxResources{Devices: []ocispec.LinuxDeviceCgroup{{Allow: true, Type: "c", Access: "rw"}}}
		}},
		{name: "resolved resource limits changed", field: "resource limits", change: func(spec *ocispec.Spec) {
			spec.Process.Rlimits = []ocispec.POSIXRlimit{{Type: "RLIMIT_NOFILE", Hard: 4096, Soft: 1024}}
		}},
		{name: "resolved no_new_privs changed", field: "no_new_privs", change: func(spec *ocispec.Spec) { spec.Process.NoNewPrivileges = true }},
		{name: "resolved AppArmor changed", field: "AppArmor", change: func(spec *ocispec.Spec) { spec.Process.ApparmorProfile = "current-profile" }},
		{name: "resolved SELinux changed", field: "SELinux", change: func(spec *ocispec.Spec) { spec.Process.SelinuxLabel = "system_u:system_r:container_t:s0:c1,c2" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Node defaults and profile contents may change with identical CRI settings.
			info, err := containerService.Get(ctx, containerID)
			require.NoError(t, err)
			originalSpec := info.Spec
			destinationSpec := &ocispec.Spec{Process: &ocispec.Process{}, Linux: &ocispec.Linux{}}
			tc.change(destinationSpec)
			info.Spec, err = typeurl.MarshalAny(destinationSpec)
			require.NoError(t, err)
			_, err = containerService.Update(ctx, info, "spec")
			require.NoError(t, err)
			defer func() {
				info.Spec = originalSpec
				_, err := containerService.Update(ctx, info, "spec")
				require.NoError(t, err)
			}()
			err = service.importContainerCheckpoint(ctx, "restored-sandbox", input, imageName)
			require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
			require.ErrorContains(t, err, tc.field)
			_, err = c.GetImage(ctx, imageName)
			require.ErrorIs(t, err, errdefs.ErrNotFound, "a rejected restore must not retain its imported image")
		})
	}
	t.Run("cancellation releases import lease", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		leaseManager.cancel = cancel
		defer func() { leaseManager.cancel = nil }()
		err := service.importContainerCheckpoint(canceledCtx, "restored-sandbox", input, imageName)
		require.ErrorIs(t, err, context.Canceled)
		active, err := leaseManager.List(ctx)
		require.NoError(t, err)
		require.Empty(t, active, "cancellation must not retain the import lease")
	})
	t.Run("lease cleanup failure is returned", func(t *testing.T) {
		cleanupErr := errors.New("lease deletion failed")
		leaseManager.deleteErr = cleanupErr
		err := service.importContainerCheckpoint(ctx, "restored-sandbox", input, imageName)
		leaseManager.deleteErr = nil
		require.ErrorIs(t, err, cleanupErr)
		active, err := leaseManager.List(ctx)
		require.NoError(t, err)
		for _, lease := range active {
			require.NoError(t, leaseManager.Delete(ctx, lease))
		}
	})
	t.Run("caller lease is preserved", func(t *testing.T) {
		lease, err := leaseManager.Create(ctx, leases.WithID("caller-owned"))
		require.NoError(t, err)
		defer func() { require.NoError(t, leaseManager.Delete(ctx, lease)) }()
		require.NoError(t, service.importContainerCheckpoint(leases.WithLease(ctx, lease.ID), "restored-sandbox", input, imageName))
		active, err := leaseManager.List(ctx)
		require.NoError(t, err)
		require.Len(t, active, 1)
		require.Equal(t, lease.ID, active[0].ID)
		require.NoError(t, c.ImageService().Delete(ctx, imageName, images.SynchronousDelete()))
	})
	t.Run("archive content already cached", func(t *testing.T) {
		cachedImage := imageName + "-cached"
		require.NoError(t, service.importContainerCheckpoint(ctx, "restored-sandbox", input, cachedImage))
		// Retain the first image while importing a second one, so every blob
		// already exists even if image deletion runs synchronous GC.
		require.NoError(t, service.importContainerCheckpoint(ctx, "restored-sandbox", input, imageName))
		require.NoError(t, c.ImageService().Delete(ctx, cachedImage, images.SynchronousDelete()))
		require.NoError(t, c.ImageService().Delete(ctx, imageName, images.SynchronousDelete()))
	})
	t.Run("missing layer must not use cached content", func(t *testing.T) {
		layer := index.Manifests[len(index.Manifests)-1]
		layerPath := "blobs/sha256/" + layer.Digest.Encoded()
		layerData := files[layerPath]
		require.NoError(t, content.WriteBlob(ctx, c.ContentStore(), "cached-layer", bytes.NewReader(layerData), layer))
		delete(files, layerPath)
		require.NoError(t, os.WriteFile(archivePath, tarData(files), 0o600))
		err := service.importContainerCheckpoint(ctx, "restored-sandbox", input, imageName)
		require.ErrorContains(t, err, "not included in checkpoint archive")
		files[layerPath] = layerData
		require.NoError(t, os.WriteFile(archivePath, tarData(files), 0o600))
	})
	descriptors := append([]imagespec.Descriptor{target}, index.Manifests...)
	for _, owner := range []string{"image", "container"} {
		t.Run(owner+" deletion", func(t *testing.T) {
			require.NoError(t, service.importContainerCheckpoint(ctx, "restored-sandbox", input, imageName))
			leases, err := c.LeasesService().List(ctx)
			require.NoError(t, err)
			require.Empty(t, leases, "the import lease must be released before testing image retention")

			_, err = db.GarbageCollect(ctx)
			require.NoError(t, err)
			for _, desc := range descriptors {
				data, err := content.ReadBlob(ctx, c.ContentStore(), desc)
				require.NoError(t, err, "%s must survive GC until the checkpoint image is consumed", desc.MediaType)
				assert.Equal(t, files["blobs/sha256/"+desc.Digest.Encoded()], data)
			}

			if owner == "image" {
				require.NoError(t, c.ImageService().Delete(ctx, imageName))
			} else {
				// Simulate removal after a crash before CRI saved the image name.
				require.NoError(t, containerService.Delete(ctx, containerID))
			}
			_, err = db.GarbageCollect(ctx)
			require.NoError(t, err)
			_, err = c.ImageService().Get(ctx, imageName)
			require.ErrorIs(t, err, errdefs.ErrNotFound)
			for _, desc := range descriptors {
				_, err := c.ContentStore().Info(ctx, desc.Digest)
				require.ErrorIs(t, err, errdefs.ErrNotFound, "%s must be collectible after owner deletion", desc.MediaType)
			}
		})
	}
}

// Snapshot mounts and layer application are outside the content retention test.
type checkpointImportSnapshotter struct{ snapshots.Snapshotter }

type checkpointImportLeaseManager struct {
	leases.Manager
	cancel    context.CancelFunc
	deleteErr error
}

func (m *checkpointImportLeaseManager) Create(ctx context.Context, opts ...leases.Opt) (leases.Lease, error) {
	lease, err := m.Manager.Create(ctx, opts...)
	if err == nil && m.cancel != nil {
		m.cancel()
	}
	return lease, err
}

func (m *checkpointImportLeaseManager) Delete(ctx context.Context, lease leases.Lease, opts ...leases.DeleteOpt) error {
	// Match the cancellation behavior of the daemon's remote lease service.
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.deleteErr != nil {
		return m.deleteErr
	}
	return m.Manager.Delete(ctx, lease, opts...)
}

func (checkpointImportSnapshotter) Mounts(context.Context, string) ([]mount.Mount, error) {
	return nil, nil
}

type checkpointImportDiffer struct{ client.DiffService }

func (checkpointImportDiffer) Apply(_ context.Context, desc imagespec.Descriptor, _ []mount.Mount, _ ...diff.ApplyOpt) (imagespec.Descriptor, error) {
	return desc, nil
}

func writeRestoreFixture(t *testing.T) (sandbox.PodRestoreOptions, *runtime.PodSandboxConfig, *runtime.ContainerConfig) {
	t.Helper()
	checkpointDir := t.TempDir()
	sandboxConfig := &runtime.PodSandboxConfig{
		Metadata: &runtime.PodSandboxMetadata{Name: "pod", Namespace: "default", Uid: "old-uid", Attempt: 1},
		Hostname: "pod-hostname",
		Linux: &runtime.LinuxPodSandboxConfig{
			CgroupParent: "/old-cgroup",
			SecurityContext: &runtime.LinuxSandboxSecurityContext{
				NamespaceOptions: &runtime.NamespaceOption{},
			},
			Sysctls: map[string]string{"net.ipv4.ip_unprivileged_port_start": "0"},
		},
	}
	containerConfig := &runtime.ContainerConfig{
		Metadata:   &runtime.ContainerMetadata{Name: "app", Attempt: 1},
		Image:      &runtime.ImageSpec{Image: "registry.example/app:latest"},
		Command:    []string{"/app"},
		Args:       []string{"serve"},
		WorkingDir: "/work",
		Envs:       []*runtime.KeyValue{{Key: "MODE", Value: []byte("test")}},
		Linux: &runtime.LinuxContainerConfig{
			SecurityContext: &runtime.LinuxContainerSecurityContext{},
		},
	}
	status := &runtime.ContainerStatus{
		Id:       "old-container-id",
		Metadata: containerConfig.Metadata,
		State:    runtime.ContainerState_CONTAINER_RUNNING,
		ImageRef: digest.FromString("base-image").String(),
	}
	configData, err := json.Marshal(containerConfig)
	require.NoError(t, err)
	statusData, err := json.Marshal(status)
	require.NoError(t, err)
	writeJSONFile(t, filepath.Join(checkpointDir, podCheckpointConfigFile), sandboxConfig)
	writeJSONFile(t, filepath.Join(checkpointDir, podCheckpointManifestFile), podCheckpointManifest{
		Version:   podCheckpointManifestVersion,
		SandboxID: "old-sandbox-id",
		Containers: []podCheckpointManifestContainer{{
			Name:    "app",
			ID:      "old-container-id",
			Archive: checkpointArchiveName("old-container-id"),
			Config:  configData,
			Status:  statusData,
		}},
	})
	require.NoError(t, os.WriteFile(
		filepath.Join(checkpointDir, checkpointArchiveName("old-container-id")),
		[]byte("OCI checkpoint archive"),
		0o600,
	))

	restoreSandboxConfig := proto.Clone(sandboxConfig).(*runtime.PodSandboxConfig)
	restoreSandboxConfig.Metadata.Uid = "new-uid"
	restoreSandboxConfig.Metadata.Attempt++
	restoreSandboxConfig.Linux.CgroupParent = "/new-cgroup"
	sandboxAny, err := typeurl.MarshalAny(restoreSandboxConfig)
	require.NoError(t, err)
	containerAny, err := typeurl.MarshalAny(containerConfig)
	require.NoError(t, err)
	return sandbox.PodRestoreOptions{
		CheckpointPath: checkpointDir,
		SandboxConfig:  sandboxAny,
		Containers: []sandbox.PodRestoreContainer{{
			ID:     "new-container-id",
			Name:   "app",
			Config: containerAny,
		}},
	}, sandboxConfig, containerConfig
}

func writeJSONFile(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func TestInvalidRestoreInput(t *testing.T) {
	err := invalidRestoreInput(errors.New("bad manifest"))
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	require.ErrorContains(t, err, "bad manifest")

	notFound := fmt.Errorf("missing archive: %w", errdefs.ErrNotFound)
	require.Equal(t, notFound, invalidRestoreInput(notFound), "classified errors keep their class")
}

func TestRestoreAllowsPinnedImageAndNewPodName(t *testing.T) {
	options, sandboxConfig, containerConfig := writeRestoreFixture(t)
	// Kubelet records the source tag as a digest in the captured Pod template.
	// The resolved config digest remains the authoritative image identity.
	containerConfig.Image = &runtime.ImageSpec{
		Image:              "registry.example/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		UserSpecifiedImage: "registry.example/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	config, err := typeurl.MarshalAny(containerConfig)
	require.NoError(t, err)
	options.Containers[0].Config = config
	sandboxConfig.Metadata.Name = "restored-pod"
	sandboxConfig.Metadata.Uid = "restored-uid"
	sandboxConfig.Hostname = "restored-pod"
	options.SandboxConfig, err = typeurl.MarshalAny(sandboxConfig)
	require.NoError(t, err)
	containers, err := prepareRestoreContainers(options)
	require.NoError(t, err)
	defer closeRestoreContainers(containers)
	require.Len(t, containers, 1)
	require.Equal(t, digest.FromString("base-image"), containers[0].imageRef)
}

func TestRestoreStillRequiresProcessCredentials(t *testing.T) {
	checkpoint := &runtime.ContainerConfig{Linux: &runtime.LinuxContainerConfig{
		SecurityContext: &runtime.LinuxContainerSecurityContext{RunAsUser: &runtime.Int64Value{Value: 1000}},
	}}
	restore := proto.Clone(checkpoint).(*runtime.ContainerConfig)
	require.NoError(t, validateRestoreContainerConfig(checkpoint, restore))
	restore.Linux.SecurityContext.RunAsUser = nil
	require.ErrorIs(t, validateRestoreContainerConfig(checkpoint, restore), errdefs.ErrFailedPrecondition)
	restore.Linux.SecurityContext.RunAsUser = &runtime.Int64Value{Value: 0}
	require.ErrorIs(t, validateRestoreContainerConfig(checkpoint, restore), errdefs.ErrFailedPrecondition)
}

func TestRestoreRequiresResolvedSeccompPolicy(t *testing.T) {
	profile := &ocispec.LinuxSeccomp{DefaultAction: ocispec.ActAllow, Syscalls: []ocispec.LinuxSyscall{{
		Names: []string{"mkdir", "mkdirat"}, Action: ocispec.ActErrno,
	}}}
	for _, tc := range []struct {
		name       string
		checkpoint *ocispec.Linux
		restore    *ocispec.Linux
		allowed    bool
	}{
		{name: "unconfined", checkpoint: &ocispec.Linux{}, restore: &ocispec.Linux{}, allowed: true},
		{name: "same filter", checkpoint: &ocispec.Linux{Seccomp: profile}, restore: &ocispec.Linux{Seccomp: profile}, allowed: true},
		{name: "new filter", checkpoint: &ocispec.Linux{}, restore: &ocispec.Linux{Seccomp: profile}},
		{name: "removed filter", checkpoint: &ocispec.Linux{Seccomp: profile}, restore: &ocispec.Linux{}},
		{name: "changed syscall rules", checkpoint: &ocispec.Linux{Seccomp: &ocispec.LinuxSeccomp{DefaultAction: ocispec.ActAllow}}, restore: &ocispec.Linux{Seccomp: profile}},
		{name: "changed default action", checkpoint: &ocispec.Linux{Seccomp: profile}, restore: &ocispec.Linux{Seccomp: &ocispec.LinuxSeccomp{DefaultAction: ocispec.ActErrno}}},
		{name: "missing checkpoint settings", restore: &ocispec.Linux{}},
		{name: "missing destination settings", checkpoint: &ocispec.Linux{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateRestoreSecuritySpec(&ocispec.Spec{Process: &ocispec.Process{}, Linux: tc.checkpoint}, &ocispec.Spec{Process: &ocispec.Process{}, Linux: tc.restore})
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
			}
		})
	}
	for _, sourceMissing := range []bool{true, false} {
		t.Run(fmt.Sprintf("missing process/source=%t", sourceMissing), func(t *testing.T) {
			checkpoint := &ocispec.Spec{Linux: &ocispec.Linux{}, Process: &ocispec.Process{}}
			restore := &ocispec.Spec{Linux: &ocispec.Linux{}, Process: &ocispec.Process{}}
			if sourceMissing {
				checkpoint.Process = nil
			} else {
				restore.Process = nil
			}
			beforeCheckpoint, err := json.Marshal(checkpoint)
			require.NoError(t, err)
			beforeRestore, err := json.Marshal(restore)
			require.NoError(t, err)
			require.ErrorIs(t, validateRestoreSecuritySpec(checkpoint, restore), errdefs.ErrFailedPrecondition)
			afterCheckpoint, err := json.Marshal(checkpoint)
			require.NoError(t, err)
			afterRestore, err := json.Marshal(restore)
			require.NoError(t, err)
			require.Equal(t, beforeCheckpoint, afterCheckpoint)
			require.Equal(t, beforeRestore, afterRestore)
		})
	}
}

func TestRestoreSecuritySpecTreatsGroupsAndCapabilitiesAsSets(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source *ocispec.LinuxCapabilities
		target *ocispec.LinuxCapabilities
	}{
		{name: "nil and empty", target: &ocispec.LinuxCapabilities{}},
		{name: "empty and nil", source: &ocispec.LinuxCapabilities{Bounding: []string{}}},
		{name: "reordered and repeated grants", source: &ocispec.LinuxCapabilities{
			Bounding: []string{"CAP_KILL", "CAP_CHOWN", "CAP_KILL"}, Effective: []string{"CAP_KILL", "CAP_CHOWN"},
			Inheritable: []string{"CAP_KILL", "CAP_CHOWN"}, Permitted: []string{"CAP_KILL", "CAP_CHOWN"}, Ambient: []string{"CAP_KILL", "CAP_CHOWN"},
		}, target: &ocispec.LinuxCapabilities{
			Bounding: []string{"CAP_CHOWN", "CAP_KILL"}, Effective: []string{"CAP_CHOWN", "CAP_KILL"},
			Inheritable: []string{"CAP_CHOWN", "CAP_KILL"}, Permitted: []string{"CAP_CHOWN", "CAP_KILL"}, Ambient: []string{"CAP_CHOWN", "CAP_KILL"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkpoint := &ocispec.Spec{Linux: &ocispec.Linux{}, Process: &ocispec.Process{
				User: ocispec.User{UID: 1000, GID: 1000, AdditionalGids: []uint32{42, 7, 42}}, Capabilities: tc.source,
			}}
			restore := &ocispec.Spec{Linux: &ocispec.Linux{}, Process: &ocispec.Process{
				User: ocispec.User{UID: 1000, GID: 1000, AdditionalGids: []uint32{7, 42}}, Capabilities: tc.target,
			}}
			beforeCheckpoint, err := json.Marshal(checkpoint)
			require.NoError(t, err)
			beforeRestore, err := json.Marshal(restore)
			require.NoError(t, err)
			require.NoError(t, validateRestoreSecuritySpec(checkpoint, restore))
			afterCheckpoint, err := json.Marshal(checkpoint)
			require.NoError(t, err)
			afterRestore, err := json.Marshal(restore)
			require.NoError(t, err)
			require.Equal(t, beforeCheckpoint, afterCheckpoint, "validation must not normalize the saved metadata in place")
			require.Equal(t, beforeRestore, afterRestore, "validation must not normalize the destination metadata in place")
		})
	}
}

func TestRestoreAllowsDestinationResolvedProcessConfig(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*runtime.ContainerConfig)
	}{
		{name: "command", change: func(config *runtime.ContainerConfig) { config.Command = []string{"/different"} }},
		{name: "args", change: func(config *runtime.ContainerConfig) { config.Args = []string{"restored-pod"} }},
		{name: "environment", change: func(config *runtime.ContainerConfig) { config.Envs[0].Value = []byte("new-pod-uid") }},
		{name: "missing environment", change: func(config *runtime.ContainerConfig) { config.Envs = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			options, _, source := writeRestoreFixture(t)
			destination := proto.Clone(source).(*runtime.ContainerConfig)
			test.change(destination)
			var err error
			options.Containers[0].Config, err = typeurl.MarshalAny(destination)
			require.NoError(t, err)
			containers, err := prepareRestoreContainers(options)
			require.NoError(t, err)
			defer closeRestoreContainers(containers)
			require.Len(t, containers, 1)
			var captured runtime.ContainerConfig
			require.NoError(t, json.Unmarshal(containers[0].manifest.Config, &captured))
			require.True(t, proto.Equal(source, &captured), "destination resolution must not change captured process configuration")
			require.True(t, proto.Equal(destination, containers[0].config), "destination configuration must remain available for resource binding")
		})
	}
}

func TestCheckpointArchiveIndexRejectsActualSizeMismatch(t *testing.T) {
	store, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	index := imagespec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []imagespec.Descriptor{{
			MediaType: imagespec.MediaTypeImageIndex,
			Digest:    digest.FromString("checkpoint-index"),
			Size:      42,
		}},
	}
	data, err := json.Marshal(index)
	require.NoError(t, err)
	declaredSize := int64(len(data))
	data = append(data, bytes.Repeat([]byte(" "), maxCheckpointIndexSize)...)
	desc := imagespec.Descriptor{MediaType: imagespec.MediaTypeImageIndex, Digest: digest.FromBytes(data), Size: int64(len(data))}
	require.NoError(t, content.WriteBlob(t.Context(), store, "oversized-index", bytes.NewReader(data), desc))
	desc.Size = declaredSize
	_, err = checkpointTargetFromArchiveIndex(t.Context(), store, desc)
	require.ErrorContains(t, err, "does not match descriptor size")
}

func sparseCheckpointArchive(t *testing.T, name string, expandedSize int64) []byte {
	t.Helper()
	// archive/tar does not write sparse entries. Encode a PAX header as an
	// ordinary entry, then change its type and checksum to describe a file
	// whose entire contents are holes.
	var pax bytes.Buffer
	for _, field := range []string{
		"GNU.sparse.major=0\n",
		"GNU.sparse.minor=1\n",
		"GNU.sparse.numblocks=0\n",
		fmt.Sprintf("GNU.sparse.size=%d\n", expandedSize),
	} {
		size := len(field) + 2
		for {
			record := fmt.Sprintf("%d %s", size, field)
			if len(record) == size {
				pax.WriteString(record)
				break
			}
			size = len(record)
		}
	}
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "PaxHeaders/sparse", Size: int64(pax.Len()), Typeflag: tar.TypeReg}))
	_, err := tw.Write(pax.Bytes())
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg}))
	require.NoError(t, tw.Close())
	data := archive.Bytes()
	data[156] = tar.TypeXHeader
	for i := 148; i < 156; i++ {
		data[i] = ' '
	}
	checksum := 0
	for _, b := range data[:512] {
		checksum += int(b)
	}
	copy(data[148:156], fmt.Sprintf("%06o\x00 ", checksum))
	return data
}

func TestCheckpointArchiveRejectsSparseExpansion(t *testing.T) {
	data := sparseCheckpointArchive(t, "sparse", maxCheckpointArchiveSize+1)
	header, err := tar.NewReader(bytes.NewReader(data)).Next()
	require.NoError(t, err)
	require.EqualValues(t, maxCheckpointArchiveSize+1, header.Size)
	require.Less(t, len(data), 4096)
	store, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	bounded := &checkpointImportStore{Store: store, blobs: make(map[digest.Digest]int64)}
	_, err = importCheckpointArchive(t.Context(), bounded, bytes.NewReader(data))
	require.ErrorContains(t, err, "expanded checkpoint archive exceeds limit")
}

type checkpointCancelPayloadWriter struct {
	cancel            context.CancelFunc
	canceled          bool
	afterCancellation int
}

func (w *checkpointCancelPayloadWriter) Write(data []byte) (int, error) {
	if w.canceled {
		w.afterCancellation += len(data)
	} else if len(data) > 512 {
		// Header writes are at most one tar block; cancel on the first body chunk.
		w.canceled = true
		w.cancel()
	}
	return len(data), nil
}

func TestCheckpointArchiveStopsSparseBodyOnCancellation(t *testing.T) {
	data := sparseCheckpointArchive(t, "blobs/sha256/"+digest.FromString("sparse").Encoded(), 4<<20)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	destination := &checkpointCancelPayloadWriter{cancel: cancel}
	err := copyCheckpointArchive(ctx, destination, bytes.NewReader(data))
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, destination.canceled, "the test must cancel during the logical sparse body")
	require.Zero(t, destination.afterCancellation, "sparse holes must not continue expanding after cancellation")
}

func TestCheckpointArchiveRejectsUnsupportedHeaders(t *testing.T) {
	for _, test := range []struct {
		name   string
		header tar.Header
	}{
		{name: "symlink", header: tar.Header{Name: "alias", Typeflag: tar.TypeSymlink, Linkname: "index.json"}},
		{name: "hardlink", header: tar.Header{Name: "alias", Typeflag: tar.TypeLink, Linkname: "index.json"}},
		{name: "fifo", header: tar.Header{Name: "fifo", Typeflag: tar.TypeFifo}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var archive bytes.Buffer
			writer := tar.NewWriter(&archive)
			require.NoError(t, writer.WriteHeader(&test.header))
			for name, data := range map[string][]byte{
				imagespec.ImageLayoutFile: []byte(`{"imageLayoutVersion":"1.0.0"}`),
				imagespec.ImageIndexFile:  []byte(`{}`),
			} {
				require.NoError(t, writer.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(data))}))
				_, err := writer.Write(data)
				require.NoError(t, err)
			}
			require.NoError(t, writer.Close())
			store, err := local.NewStore(t.TempDir())
			require.NoError(t, err)
			_, err = importCheckpointArchive(t.Context(), store, &archive)
			require.ErrorContains(t, err, "unsupported type")
		})
	}
}

func TestCheckpointArchiveBoundsMetadataEntries(t *testing.T) {
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	layout := []byte(`{"imageLayoutVersion":"1.0.0"}`)
	for range maxCheckpointArchiveEntries + 1 {
		require.NoError(t, writer.WriteHeader(&tar.Header{Name: imagespec.ImageLayoutFile, Typeflag: tar.TypeReg, Size: int64(len(layout))}))
		_, err := writer.Write(layout)
		require.NoError(t, err)
	}
	require.NoError(t, writer.WriteHeader(&tar.Header{Name: imagespec.ImageIndexFile, Typeflag: tar.TypeReg, Size: 2}))
	_, err := writer.Write([]byte(`{}`))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	store, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	_, err = importCheckpointArchive(t.Context(), store, &archive)
	require.ErrorContains(t, err, "more than 32 entries")
}

func TestCheckpointArchiveStopsOnCancellationAndImportError(t *testing.T) {
	store, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = importCheckpointArchive(ctx, store, bytes.NewReader(nil))
	require.ErrorIs(t, err, context.Canceled)

	// The generic importer rejects this JSON while the producer still has
	// tar data to write. It must close the pipe and wait for the producer.
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	require.NoError(t, writer.WriteHeader(&tar.Header{Name: imagespec.ImageLayoutFile, Typeflag: tar.TypeReg, Size: 2}))
	_, err = writer.Write([]byte("xx"))
	require.NoError(t, err)
	require.NoError(t, writer.WriteHeader(&tar.Header{Name: "blobs/sha256/" + digest.FromString("data").Encoded(), Typeflag: tar.TypeReg}))
	require.NoError(t, writer.Close())
	_, err = importCheckpointArchive(t.Context(), store, &archive)
	require.ErrorContains(t, err, "untar oci layout")
}

func readPodCheckpointManifest(checkpointDir string) (podCheckpointManifest, error) {
	dir, err := openCheckpointDirectory(checkpointDir)
	if err != nil {
		return podCheckpointManifest{}, err
	}
	defer dir.Close()
	return readPodCheckpointManifestAt(dir)
}

func readPodCheckpointConfig(checkpointDir string) (*runtime.PodSandboxConfig, error) {
	dir, err := openCheckpointDirectory(checkpointDir)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return readPodCheckpointConfigAt(dir)
}

func TestRestoreSecuritySpecResourceLimits(t *testing.T) {
	baseline := []ocispec.POSIXRlimit{{Type: "RLIMIT_NOFILE", Hard: 4096, Soft: 1024}, {Type: "RLIMIT_NPROC", Hard: 128, Soft: 64}}
	for _, tc := range []struct {
		name    string
		source  []ocispec.POSIXRlimit
		target  []ocispec.POSIXRlimit
		allowed bool
	}{
		{name: "same limits", source: baseline, target: baseline, allowed: true},
		{name: "reordered limits", source: baseline, target: []ocispec.POSIXRlimit{baseline[1], baseline[0]}, allowed: true},
		{name: "unspecified and empty", target: []ocispec.POSIXRlimit{}, allowed: true},
		{name: "tightened hard limit", source: baseline, target: []ocispec.POSIXRlimit{{Type: "RLIMIT_NOFILE", Hard: 2048, Soft: 1024}, baseline[1]}},
		{name: "tightened soft limit", source: baseline, target: []ocispec.POSIXRlimit{{Type: "RLIMIT_NOFILE", Hard: 4096, Soft: 512}, baseline[1]}},
		{name: "different limit type", source: baseline, target: []ocispec.POSIXRlimit{{Type: "RLIMIT_CORE", Hard: 4096, Soft: 1024}, baseline[1]}},
		{name: "missing limit", source: baseline, target: baseline[:1]},
		{name: "ambiguous duplicate types", source: []ocispec.POSIXRlimit{baseline[0], {Type: "RLIMIT_NOFILE", Hard: 2048, Soft: 1024}}, target: []ocispec.POSIXRlimit{{Type: "RLIMIT_NOFILE", Hard: 2048, Soft: 1024}, baseline[0]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkpoint := &ocispec.Spec{Linux: &ocispec.Linux{}, Process: &ocispec.Process{Rlimits: tc.source}}
			restore := &ocispec.Spec{Linux: &ocispec.Linux{}, Process: &ocispec.Process{Rlimits: tc.target}}
			beforeCheckpoint, err := json.Marshal(checkpoint)
			require.NoError(t, err)
			beforeRestore, err := json.Marshal(restore)
			require.NoError(t, err)
			err = validateRestoreSecuritySpec(checkpoint, restore)
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
				require.ErrorContains(t, err, "resource limits")
			}
			afterCheckpoint, err := json.Marshal(checkpoint)
			require.NoError(t, err)
			afterRestore, err := json.Marshal(restore)
			require.NoError(t, err)
			require.Equal(t, beforeCheckpoint, afterCheckpoint)
			require.Equal(t, beforeRestore, afterRestore)
		})
	}
}

func TestRestoreSecuritySpecDeviceConstraints(t *testing.T) {
	major, minor := int64(1), int64(3)
	device := ocispec.LinuxDevice{Path: "/dev/checkpoint-test", Type: "c", Major: major, Minor: minor}
	deny := ocispec.LinuxDeviceCgroup{Allow: false, Type: "a", Access: "rwm"}
	allow := ocispec.LinuxDeviceCgroup{Allow: true, Type: "c", Major: &major, Minor: &minor, Access: "rw"}
	for _, tc := range []struct {
		name    string
		source  *ocispec.Linux
		target  *ocispec.Linux
		allowed bool
	}{
		{name: "matching declarations and rules", source: &ocispec.Linux{Devices: []ocispec.LinuxDevice{device}, Resources: &ocispec.LinuxResources{Devices: []ocispec.LinuxDeviceCgroup{deny, allow}}}, target: &ocispec.Linux{Devices: []ocispec.LinuxDevice{device}, Resources: &ocispec.LinuxResources{Devices: []ocispec.LinuxDeviceCgroup{deny, allow}}}, allowed: true},
		{name: "nil resources and empty rules", source: &ocispec.Linux{}, target: &ocispec.Linux{Resources: &ocispec.LinuxResources{Devices: []ocispec.LinuxDeviceCgroup{}}}, allowed: true},
		{name: "different CPU allocation", source: &ocispec.Linux{Resources: &ocispec.LinuxResources{Devices: []ocispec.LinuxDeviceCgroup{deny}, CPU: &ocispec.LinuxCPU{Cpus: "0"}}}, target: &ocispec.Linux{Resources: &ocispec.LinuxResources{Devices: []ocispec.LinuxDeviceCgroup{deny}, CPU: &ocispec.LinuxCPU{Cpus: "1"}}}, allowed: true},
		{name: "device declaration removed", source: &ocispec.Linux{Devices: []ocispec.LinuxDevice{device}}, target: &ocispec.Linux{}},
		{name: "device identity changed", source: &ocispec.Linux{Devices: []ocispec.LinuxDevice{device}}, target: &ocispec.Linux{Devices: []ocispec.LinuxDevice{{Path: device.Path, Type: device.Type, Major: major, Minor: minor + 1}}}},
		{name: "device access removed", source: &ocispec.Linux{Resources: &ocispec.LinuxResources{Devices: []ocispec.LinuxDeviceCgroup{deny, allow}}}, target: &ocispec.Linux{Resources: &ocispec.LinuxResources{Devices: []ocispec.LinuxDeviceCgroup{deny}}}},
		{name: "device access reordered", source: &ocispec.Linux{Resources: &ocispec.LinuxResources{Devices: []ocispec.LinuxDeviceCgroup{deny, allow}}}, target: &ocispec.Linux{Resources: &ocispec.LinuxResources{Devices: []ocispec.LinuxDeviceCgroup{allow, deny}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkpoint := &ocispec.Spec{Linux: tc.source, Process: &ocispec.Process{}}
			restore := &ocispec.Spec{Linux: tc.target, Process: &ocispec.Process{}}
			beforeCheckpoint, err := json.Marshal(checkpoint)
			require.NoError(t, err)
			beforeRestore, err := json.Marshal(restore)
			require.NoError(t, err)
			err = validateRestoreSecuritySpec(checkpoint, restore)
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
				require.ErrorContains(t, err, "device")
			}
			afterCheckpoint, err := json.Marshal(checkpoint)
			require.NoError(t, err)
			afterRestore, err := json.Marshal(restore)
			require.NoError(t, err)
			require.Equal(t, beforeCheckpoint, afterCheckpoint)
			require.Equal(t, beforeRestore, afterRestore)
		})
	}
}
