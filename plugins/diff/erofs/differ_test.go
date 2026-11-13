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

package erofs

import (
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/errdefs"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/internal/dmverity"
	"github.com/containerd/containerd/v2/internal/erofsutils"
	"github.com/containerd/containerd/v2/pkg/archive/compression"
	"github.com/containerd/containerd/v2/plugins/content/local"
)

// TestApplyReadOnlyMounts covers the differ's refusal to apply into a snapshot
// the snapshotter has already populated, for example from a layer content
// cache. The snapshotter says so by handing out read-only mounts.
//
// The error must be ErrFailedPrecondition and never ErrNotImplemented:
// plugins/services/diff/local.go treats ErrNotImplemented as the signal to try
// the next differ.
func TestApplyReadOnlyMounts(t *testing.T) {
	ctx := context.Background()
	d := erofsDiff{}

	// All erofs mounts are read-only.
	erofsMount := mount.Mount{
		Type:    "erofs",
		Source:  "/var/lib/containerd/snapshots/1/layer.erofs",
		Options: []string{"ro", "loop"},
	}
	// These mounts are a populated snapshot stacked over its parents. Without
	// an upperdir the overlay is read-only.
	overlayMounts := []mount.Mount{
		erofsMount,
		{Type: "erofs", Source: "/var/lib/containerd/snapshots/2/layer.erofs", Options: []string{"ro", "loop"}},
		{
			Type:    "format/mkdir/overlay",
			Source:  "overlay",
			Options: []string{"lowerdir={{ overlay 0 1 }}", "ro"},
		},
	}

	for _, tc := range []struct {
		name   string
		mounts []mount.Mount
	}{
		{name: "erofs layer", mounts: []mount.Mount{erofsMount}},
		{name: "read-only overlay", mounts: overlayMounts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip}
			_, err := d.Apply(ctx, desc, tc.mounts)
			require.Error(t, err)
			assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
			assert.NotErrorIs(t, err, errdefs.ErrNotImplemented,
				"must not fall through to the next differ")
		})
	}

	// A writable snapshot is applied normally. The read-only guard does not
	// fire. Apply reaches the media type check and fails there.
	t.Run("writable mounts are not refused", func(t *testing.T) {
		mounts := []mount.Mount{{
			Type:    "bind",
			Source:  "/var/lib/containerd/snapshots/3/fs",
			Options: []string{"rw", "rbind"},
		}}
		desc := ocispec.Descriptor{MediaType: "application/vnd.oci.image.layer.v1.tar+unsupported"}
		_, err := d.Apply(ctx, desc, mounts)
		require.Error(t, err)
		assert.NotErrorIs(t, err, errdefs.ErrFailedPrecondition)
	})
}

// erofsLayerMounts returns bind mounts pointing at a fresh EROFS-snapshotter
// style layer directory (with the ".erofslayer" marker erofsutils.MountsToLayer
// requires), suitable for passing to erofsDiff.Apply in tests.
func erofsLayerMounts(t *testing.T) []mount.Mount {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".erofslayer"), nil, 0644))
	fs := filepath.Join(dir, "fs")
	require.NoError(t, os.Mkdir(fs, 0755))
	return []mount.Mount{{Type: "bind", Source: fs, Options: []string{"rbind"}}}
}

func newTestContentStore(t *testing.T) content.Store {
	t.Helper()
	cs, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	return cs
}

func writeTestBlob(t *testing.T, cs content.Store, mt string, b []byte, annotations map[string]string) ocispec.Descriptor {
	t.Helper()
	desc := ocispec.Descriptor{
		MediaType:   mt,
		Digest:      digest.FromBytes(b),
		Size:        int64(len(b)),
		Annotations: annotations,
	}
	require.NoError(t, content.WriteBlob(context.Background(), cs, desc.Digest.String(), bytes.NewReader(b), desc))
	return desc
}

func TestApplyRejectsInvalidRole(t *testing.T) {
	d := erofsDiff{}
	ctx := context.Background()
	mounts := erofsLayerMounts(t)

	desc := ocispec.Descriptor{
		MediaType:   images.MediaTypeErofs,
		Digest:      digest.FromString("test"),
		Annotations: map[string]string{images.AnnotationErofsRole: "some-future-role"},
	}
	_, err := d.Apply(ctx, desc, mounts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "some-future-role")
}

func TestApplyAcceptsOverlayLowerRole(t *testing.T) {
	ctx := context.Background()
	mounts := erofsLayerMounts(t)
	cs := newTestContentStore(t)

	// An empty raw EROFS blob is a degenerate but valid input for the
	// fastcopy path; this only exercises that the "overlay-lower" role
	// (and no role at all) are treated as regular mountable EROFS layers.
	desc := writeTestBlob(t, cs, images.MediaTypeErofs, nil, map[string]string{images.AnnotationErofsRole: "overlay-lower"})
	d := erofsDiff{store: cs}

	_, err := d.Apply(ctx, desc, mounts)
	require.NoError(t, err)

	_, err = os.Stat(filepath.Join(filepath.Dir(mounts[0].Source), "layer.erofs"))
	require.NoError(t, err)
}

// TestApplyChunkIndexNotHandled verifies that the differ refuses a
// standalone application/vnd.erofs.chunk-index.v1 layer with a clear error.
// core/unpack skips chunk-index layers before ever calling into a differ
// (see images.IsSkippableLayerType and core/unpack's parentChainIDsForLayers),
// so in practice this only matters for callers that bypass core/unpack, such
// as pkg/rootfs.ApplyLayerWithOpts (used by client.Image.Unpack).
func TestApplyChunkIndexNotHandled(t *testing.T) {
	d := erofsDiff{}
	ctx := context.Background()
	mounts := erofsLayerMounts(t)

	desc := ocispec.Descriptor{
		MediaType: images.MediaTypeErofsChunkIndex,
		Digest:    digest.FromString("fake-chunk-index-payload"),
		Size:      64,
	}
	_, err := d.Apply(ctx, desc, mounts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), string(images.MediaTypeErofsChunkIndex))
}

func TestApplyUnsupportedErofsSuffix(t *testing.T) {
	d := erofsDiff{}
	ctx := context.Background()
	mounts := erofsLayerMounts(t)

	desc := ocispec.Descriptor{
		MediaType: images.MediaTypeErofs + "+gzip",
		Digest:    digest.FromString("test"),
	}
	_, err := d.Apply(ctx, desc, mounts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported media type")
}

// TestApplyOverlayDataRole verifies that overlay-data layers are written, in
// order, next to the layer applied after them into the same snapshot.
func TestApplyOverlayDataRole(t *testing.T) {
	ctx := context.Background()
	mounts := erofsLayerMounts(t)
	dir := filepath.Dir(mounts[0].Source)
	cs := newTestContentStore(t)
	d := erofsDiff{store: cs}

	for i, b := range []string{"data-0", "data-1", "meta"} {
		var annotations map[string]string
		if i < 2 {
			annotations = map[string]string{images.AnnotationErofsRole: images.ErofsRoleOverlayData}
		}
		desc := writeTestBlob(t, cs, images.MediaTypeErofs, []byte(b), annotations)
		diff, err := d.Apply(ctx, desc, mounts)
		require.NoError(t, err)
		// A raw EROFS blob's DiffID is its own descriptor digest.
		assert.Equal(t, desc.Digest, diff.Digest)
	}

	for path, want := range map[string]string{
		erofsutils.DataPath(dir, 0):       "data-0",
		erofsutils.DataPath(dir, 1):       "data-1",
		filepath.Join(dir, "layer.erofs"): "meta",
	} {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, want, string(got))
	}
}

// TestApplyDevicesClaimedByOverlayData verifies that device layers are
// attached to the next overlay-data or metadata layer applied after them
// (§3.8), together with their dm-verity metadata.
func TestApplyDevicesClaimedByOverlayData(t *testing.T) {
	ctx := context.Background()
	mounts := erofsLayerMounts(t)
	dir := filepath.Dir(mounts[0].Source)
	cs := newTestContentStore(t)
	d := erofsDiff{store: cs}

	apply := func(mt, role, content string) {
		t.Helper()
		var annotations map[string]string
		if role != "" {
			annotations = map[string]string{images.AnnotationErofsRole: role}
		}
		desc := writeTestBlob(t, cs, mt, []byte(content), annotations)
		_, err := d.Apply(ctx, desc, mounts)
		require.NoError(t, err)
	}
	apply("application/octet-stream", images.ErofsRoleDevice, "dev-a")
	apply("application/octet-stream", images.ErofsRoleDevice, "dev-b")
	// Stands in for the dm-verity metadata of a formatted device.
	require.NoError(t, os.WriteFile(dmverity.MetadataPath(erofsutils.DevicePath(dir, 1)), []byte("{}"), 0644))
	apply(images.MediaTypeErofs, images.ErofsRoleOverlayData, "data-0")
	apply(images.MediaTypeErofs, images.ErofsRoleOverlayData, "data-1")
	apply("application/octet-stream", images.ErofsRoleDevice, "dev-c")
	apply(images.MediaTypeErofs, "", "meta")

	for path, want := range map[string]string{
		erofsutils.DataDevicePath(dir, 0, 0): "dev-a",
		erofsutils.DataDevicePath(dir, 0, 1): "dev-b",
		erofsutils.DataPath(dir, 0):          "data-0",
		erofsutils.DataPath(dir, 1):          "data-1",
		erofsutils.DevicePath(dir, 0):        "dev-c",
		filepath.Join(dir, "layer.erofs"):    "meta",
	} {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, want, string(got), path)
	}
	_, err := os.Stat(dmverity.MetadataPath(erofsutils.DataDevicePath(dir, 0, 1)))
	assert.NoError(t, err, "dm-verity metadata moves with its device")

	for k, want := range []int{2, 0} {
		devices, err := erofsutils.DataDevices(dir, k)
		require.NoError(t, err)
		assert.Len(t, devices, want, "devices of overlay-data layer %d", k)
	}
	devices, err := erofsutils.LayerDevices(dir)
	require.NoError(t, err)
	assert.Len(t, devices, 1)
}

func TestApplyOverlayRolesRejectNonErofsMediaType(t *testing.T) {
	for _, role := range []string{images.ErofsRoleOverlayLower, images.ErofsRoleOverlayData} {
		t.Run(role, func(t *testing.T) {
			ctx := context.Background()
			mounts := erofsLayerMounts(t)
			cs := newTestContentStore(t)

			desc := writeTestBlob(t, cs, ocispec.MediaTypeImageLayerGzip, []byte("not-erofs"), map[string]string{images.AnnotationErofsRole: role})
			d := erofsDiff{store: cs}

			_, err := d.Apply(ctx, desc, mounts)
			require.Error(t, err)
			assert.Contains(t, err.Error(), role)
		})
	}
}

// TestApplyDeviceRoleTarGzip verifies that a device-role layer carried as a
// gzip-compressed tar (the same carrier mkfs.erofs --tar=i itself would
// reference as a data device) is decompressed to a data device, with its
// DiffID computed over the decompressed tar bytes, matching normal OCI
// DiffID semantics for that media type (§5.2, "Device-role layers of other
// media types ... DiffID follows the rules of that media type's
// specification").
func TestApplyDeviceRoleTarGzip(t *testing.T) {
	ctx := context.Background()
	mounts := erofsLayerMounts(t)
	cs := newTestContentStore(t)

	tarBytes := []byte("pretend-this-is-a-tar-stream")
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, err := gw.Write(tarBytes)
	require.NoError(t, err)
	require.NoError(t, gw.Close())

	desc := writeTestBlob(t, cs, ocispec.MediaTypeImageLayerGzip, gz.Bytes(), map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice})
	d := erofsDiff{store: cs}

	diff, err := d.Apply(ctx, desc, mounts)
	require.NoError(t, err)
	assert.Equal(t, digest.FromBytes(tarBytes), diff.Digest)
	assert.Equal(t, int64(len(tarBytes)), diff.Size)

	got, err := os.ReadFile(erofsutils.DevicePath(filepath.Dir(mounts[0].Source), 0))
	require.NoError(t, err)
	assert.Equal(t, tarBytes, got)
}

// TestApplyDeviceRoleRaw verifies that a device-role layer with no "+suffix"
// (e.g. application/octet-stream, or a custom media type) is copied
// verbatim, with its own descriptor digest as its DiffID, and that device
// layers become data devices in the order they are applied.
func TestApplyDeviceRoleRaw(t *testing.T) {
	ctx := context.Background()
	mounts := erofsLayerMounts(t)
	cs := newTestContentStore(t)
	d := erofsDiff{store: cs}

	for _, raw := range []string{"device-0", "device-1"} {
		desc := writeTestBlob(t, cs, "application/octet-stream", []byte(raw), map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice})
		diff, err := d.Apply(ctx, desc, mounts)
		require.NoError(t, err)
		assert.Equal(t, desc.Digest, diff.Digest)
	}

	devices, err := erofsutils.LayerDevices(filepath.Dir(mounts[0].Source))
	require.NoError(t, err)
	require.Len(t, devices, 2)
	for i, want := range []string{"device-0", "device-1"} {
		got, err := os.ReadFile(devices[i])
		require.NoError(t, err)
		assert.Equal(t, want, string(got))
	}
}

func TestApplyDeviceRoleUnsupportedSuffix(t *testing.T) {
	ctx := context.Background()
	mounts := erofsLayerMounts(t)
	cs := newTestContentStore(t)

	desc := writeTestBlob(t, cs, "application/octet-stream+bzip2", []byte("x"), map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice})
	d := erofsDiff{store: cs}

	_, err := d.Apply(ctx, desc, mounts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported device layer suffix")
}

// TestApplyDeviceRoleCompressionMismatch verifies that a device layer's
// content must use the compression its media type declares.
func TestApplyDeviceRoleCompressionMismatch(t *testing.T) {
	ctx := context.Background()
	mounts := erofsLayerMounts(t)
	cs := newTestContentStore(t)

	var zst bytes.Buffer
	zw, err := compression.CompressStream(&zst, compression.Zstd)
	require.NoError(t, err)
	_, err = zw.Write([]byte("device-content"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	desc := writeTestBlob(t, cs, ocispec.MediaTypeImageLayerGzip, zst.Bytes(), map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice})
	d := erofsDiff{store: cs}

	_, err = d.Apply(ctx, desc, mounts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not gzip compressed")
}
