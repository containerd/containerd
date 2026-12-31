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

package unpack

import (
	"fmt"
	"testing"

	"github.com/containerd/errdefs"
	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/images"
)

// snapshotNames returns the names planSnapshots gives the snapshots of an
// image that does not use the legacy ChainID.
func snapshotNames(t *testing.T, layers ...ocispec.Descriptor) []string {
	t.Helper()
	p, err := planSnapshots(layers, nil)
	require.NoError(t, err)
	return p.names
}

func withRole(d ocispec.Descriptor, role string) ocispec.Descriptor {
	d.Annotations = map[string]string{images.AnnotationErofsRole: role}
	return d
}

func withUncompressed(d ocispec.Descriptor, uncompressed digest.Digest) ocispec.Descriptor {
	d.Annotations = map[string]string{images.AnnotationErofsUncompressedDigest: uncompressed.String()}
	return d
}

// TestSnapshotNameFormat pins the format of snapshot names. Changing it
// renames the snapshots of every unpacked image that does not use the
// legacy ChainID.
func TestSnapshotNameFormat(t *testing.T) {
	raw := ocispec.Descriptor{MediaType: images.MediaTypeErofs, Digest: digest.FromString("raw")}
	uncompressed := digest.FromString("uncompressed")
	zstd := withUncompressed(ocispec.Descriptor{MediaType: images.MediaTypeErofs + "+zstd", Digest: digest.FromString("zstd")}, uncompressed)
	device := withRole(ocispec.Descriptor{MediaType: "application/octet-stream", Digest: digest.FromString("device")}, images.ErofsRoleDevice)

	names := snapshotNames(t, raw, device, zstd)
	assert.Equal(t, []string{
		digest.FromString("layer application/vnd.erofs " + raw.Digest.String() + "\n").String(),
		"",
		digest.FromString("parent " + names[0] + "\n" +
			"device application/octet-stream " + device.Digest.String() + "\n" +
			"layer application/vnd.erofs " + uncompressed.String() + "\n").String(),
	}, names)
}

// TestPlanSnapshotsNames verifies which layer properties a snapshot's name
// depends on.
func TestPlanSnapshotsNames(t *testing.T) {
	data := []byte("erofs")
	raw := ocispec.Descriptor{MediaType: images.MediaTypeErofs, Digest: digest.FromBytes(data)}
	zstd := ocispec.Descriptor{MediaType: images.MediaTypeErofs + "+zstd", Digest: digest.FromString("compressed")}
	top := ocispec.Descriptor{MediaType: images.MediaTypeErofs, Digest: digest.FromString("top")}
	chunkIndex := ocispec.Descriptor{MediaType: images.MediaTypeErofsChunkIndex, Digest: digest.FromString("chunk-index")}

	name := func(layers ...ocispec.Descriptor) string {
		names := snapshotNames(t, layers...)
		return names[len(names)-1]
	}

	// A compressed layer declaring its uncompressed digest shares the
	// snapshot of the same uncompressed layer; without the annotation it is
	// named after its blob.
	assert.Equal(t, name(raw, top), name(withUncompressed(zstd, raw.Digest), top))
	assert.NotEqual(t, name(raw, top), name(zstd, top))

	// A layer's role changes the snapshot, as does the order of the layers
	// composed into it.
	device := withRole(raw, images.ErofsRoleDevice)
	data2 := withRole(ocispec.Descriptor{MediaType: images.MediaTypeErofs, Digest: digest.FromString("data")}, images.ErofsRoleOverlayData)
	assert.NotEqual(t, name(raw, top), name(device, top))
	assert.NotEqual(t, name(device, top), name(withRole(raw, images.ErofsRoleOverlayData), top))
	assert.NotEqual(t, name(device, data2, top), name(data2, device, top))

	// The overlay-lower role and no role are applied the same way.
	assert.Equal(t, name(raw, top), name(withRole(raw, images.ErofsRoleOverlayLower), top))

	// A chunk-index layer takes no part.
	assert.Equal(t, name(raw, top), name(raw, chunkIndex, top))

	// The names never collide with ChainIDs.
	assert.NotEqual(t, identity.ChainID([]digest.Digest{raw.Digest, top.Digest}).String(), name(raw, top))
}

func TestPlanSnapshots(t *testing.T) {
	layer := func(kind byte, i int) ocispec.Descriptor {
		d := ocispec.Descriptor{MediaType: images.MediaTypeErofs, Digest: digest.FromString(fmt.Sprint(i))}
		switch kind {
		case 's':
			d.MediaType = images.MediaTypeErofsChunkIndex
		case 'd':
			d.MediaType = "application/octet-stream"
			return withRole(d, images.ErofsRoleDevice)
		case 'o':
			return withRole(d, images.ErofsRoleOverlayData)
		}
		return d
	}

	// Layers are r (has a snapshot), s (chunk index), d (device) and o
	// (overlay-data). parents holds the index of each parent snapshot's
	// layer, or -1 for none.
	for _, tc := range []struct {
		layers     string
		parents    []int
		composed   [][]int
		groupStart []int
	}{
		{"rrr", []int{-1, 0, 1}, [][]int{nil, nil, nil}, []int{0, 1, 2}},
		{"rssr", []int{-1, -1, -1, 0}, [][]int{nil, nil, nil, nil}, []int{0, 1, 1, 1}},
		{"rdsor", []int{-1, -1, -1, -1, 0}, [][]int{nil, nil, nil, nil, {1, 3}}, []int{0, 1, 1, 1, 1}},
		{"drdr", []int{-1, -1, -1, 1}, [][]int{nil, {0}, nil, {2}}, []int{0, 0, 2, 2}},
	} {
		t.Run(tc.layers, func(t *testing.T) {
			layers := make([]ocispec.Descriptor, len(tc.layers))
			for i := range tc.layers {
				layers[i] = layer(tc.layers[i], i)
			}
			p, err := planSnapshots(layers, nil)
			require.NoError(t, err)
			for i := range layers {
				assert.Equal(t, tc.layers[i] == 'r', p.names[i] != "", "layer %d has a snapshot", i)
				if tc.parents[i] >= 0 {
					assert.Equal(t, p.names[tc.parents[i]], p.parents[i], "parent of layer %d", i)
				} else {
					assert.Empty(t, p.parents[i], "parent of layer %d", i)
				}
			}
			assert.Equal(t, tc.composed, p.composed, "composed")
			assert.Equal(t, tc.groupStart, p.groupStart, "groupStart")
		})
	}
}

// TestPlanSnapshotsVerify verifies which digest each layer is checked
// against when applied, and that only a DiffID from the image configuration
// labels a snapshot.
func TestPlanSnapshotsVerify(t *testing.T) {
	uncompressed := digest.FromString("uncompressed")
	raw := ocispec.Descriptor{MediaType: images.MediaTypeErofs, Digest: digest.FromString("raw")}
	zstd := ocispec.Descriptor{MediaType: images.MediaTypeErofs + "+zstd", Digest: digest.FromString("zstd")}
	device := withRole(ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString("device")}, images.ErofsRoleDevice)
	device.Annotations[images.AnnotationErofsUncompressedDigest] = uncompressed.String()

	p, err := planSnapshots([]ocispec.Descriptor{raw, zstd, device, withUncompressed(zstd, uncompressed)}, nil)
	require.NoError(t, err)
	assert.Equal(t, []digest.Digest{"", "", uncompressed, uncompressed}, p.verify)
	assert.Equal(t, []digest.Digest{"", "", "", ""}, p.diffIDs)

	// An image using the legacy ChainID is named after, and verified
	// against, its configuration's DiffIDs.
	tar := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString("tar")}
	diffIDs := []digest.Digest{digest.FromString("diff-0"), digest.FromString("diff-1")}
	p, err = planSnapshots([]ocispec.Descriptor{tar, tar}, diffIDs)
	require.NoError(t, err)
	chainIDs := identity.ChainIDs(append([]digest.Digest(nil), diffIDs...))
	assert.Equal(t, []string{chainIDs[0].String(), chainIDs[1].String()}, p.names)
	assert.Equal(t, []string{"", chainIDs[0].String()}, p.parents)
	assert.Equal(t, diffIDs, p.verify)
	assert.Equal(t, diffIDs, p.diffIDs)
	_, err = planSnapshots([]ocispec.Descriptor{tar, tar}, diffIDs[:1])
	assert.Error(t, err)

	_, err = planSnapshots([]ocispec.Descriptor{withUncompressed(zstd, "not-a-digest")}, nil)
	assert.Error(t, err)
}

func TestUncompressedMediaType(t *testing.T) {
	for mt, want := range map[string]string{
		images.MediaTypeErofs + "+zstd":          images.MediaTypeErofs,
		images.MediaTypeErofs:                    images.MediaTypeErofs,
		ocispec.MediaTypeImageLayerGzip:          ocispec.MediaTypeImageLayer,
		ocispec.MediaTypeImageLayerZstd:          ocispec.MediaTypeImageLayer,
		images.MediaTypeDockerSchema2LayerGzip:   images.MediaTypeDockerSchema2Layer,
		images.MediaTypeDockerSchema2LayerZstd:   images.MediaTypeDockerSchema2Layer,
		"application/octet-stream":               "application/octet-stream",
		"application/vnd.example+encrypted+gzip": "application/vnd.example+encrypted",
	} {
		assert.Equal(t, want, uncompressedMediaType(mt), mt)
	}
}

func TestValidateLayers(t *testing.T) {
	erofsLayer := ocispec.Descriptor{MediaType: images.MediaTypeErofs, Digest: digest.FromString("erofs")}
	tarLayer := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: digest.FromString("tar")}
	chunkIndex := ocispec.Descriptor{MediaType: images.MediaTypeErofsChunkIndex, Digest: digest.FromString("chunk-index")}

	for _, tc := range []struct {
		name   string
		layers []ocispec.Descriptor
		err    error
	}{
		{"device last", []ocispec.Descriptor{erofsLayer, withRole(tarLayer, images.ErofsRoleDevice)}, errdefs.ErrInvalidArgument},
		{"overlay-data last", []ocispec.Descriptor{erofsLayer, withRole(erofsLayer, images.ErofsRoleOverlayData)}, errdefs.ErrInvalidArgument},
		{"tar last", []ocispec.Descriptor{erofsLayer, tarLayer}, errdefs.ErrInvalidArgument},
		{"chunk-index first", []ocispec.Descriptor{chunkIndex, erofsLayer}, errdefs.ErrInvalidArgument},
		{"overlay-lower tar", []ocispec.Descriptor{withRole(tarLayer, images.ErofsRoleOverlayLower), erofsLayer}, errdefs.ErrInvalidArgument},
		{"overlay-data tar", []ocispec.Descriptor{withRole(tarLayer, images.ErofsRoleOverlayData), erofsLayer}, errdefs.ErrInvalidArgument},
		{"unknown role", []ocispec.Descriptor{withRole(erofsLayer, "future-role"), erofsLayer}, errdefs.ErrNotImplemented},
		{"unknown role on another media type", []ocispec.Descriptor{withRole(ocispec.Descriptor{MediaType: "application/vnd.example.artifact"}, "future-role"), erofsLayer}, errdefs.ErrNotImplemented},
		{"device consumed by tar", []ocispec.Descriptor{withRole(tarLayer, images.ErofsRoleDevice), chunkIndex, tarLayer, erofsLayer}, errdefs.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateLayers(tc.layers)
			assert.ErrorIs(t, err, tc.err)
		})
	}

	// The rules do not apply to images that use the legacy ChainID.
	layerV1 := ocispec.Descriptor{MediaType: images.MediaTypeErofsLayer, Digest: digest.FromString("layer-v1")}
	_, err := planSnapshots([]ocispec.Descriptor{layerV1, tarLayer}, []digest.Digest{layerV1.Digest, tarLayer.Digest})
	assert.NoError(t, err)

	// A device layer may sit between an overlay-data layer and the metadata
	// layer which consumes both.
	err = validateLayers([]ocispec.Descriptor{withRole(erofsLayer, images.ErofsRoleOverlayData), withRole(tarLayer, images.ErofsRoleDevice), erofsLayer})
	assert.NoError(t, err)

	// A chunk-index layer must not be the first or last layer.
	for _, layers := range [][]ocispec.Descriptor{{erofsLayer, chunkIndex}, {chunkIndex}} {
		err = validateLayers(layers)
		assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	}
}
