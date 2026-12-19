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

package images

import (
	"testing"

	"github.com/containerd/errdefs"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLayerIDsClassicImage(t *testing.T) {
	d0 := digest.FromString("layer0")
	d1 := digest.FromString("layer1")
	layers := []ocispec.Descriptor{
		{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString("blob0")},
		{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString("blob1")},
	}

	got, err := LayerIDs(layers, []digest.Digest{d0, d1})
	require.NoError(t, err)
	assert.Equal(t, []digest.Digest{d0, d1}, got)
}

func TestLayerIDsMissingDiffIDErrors(t *testing.T) {
	for _, l := range []ocispec.Descriptor{
		{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString("tar-gzip")},
		{MediaType: ocispec.MediaTypeImageLayer, Digest: digest.FromString("tar")},
		{MediaType: MediaTypeErofs + "+zstd", Digest: digest.FromString("erofs-zstd")},
	} {
		t.Run(l.MediaType, func(t *testing.T) {
			_, err := LayerIDs([]ocispec.Descriptor{l}, nil)
			assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
		})
	}

	// A device layer of a compressed media type needs a DiffID too.
	device := ocispec.Descriptor{
		MediaType:   ocispec.MediaTypeImageLayerZstd,
		Digest:      digest.FromString("device"),
		Annotations: map[string]string{AnnotationErofsRole: ErofsRoleDevice},
	}
	_, err := LayerIDs([]ocispec.Descriptor{device, {MediaType: MediaTypeErofs, Digest: digest.FromString("meta")}}, nil)
	assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
}

func TestLayerIDsTooManyDiffIDsErrors(t *testing.T) {
	layers := []ocispec.Descriptor{
		{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString("blob0")},
	}
	_, err := LayerIDs(layers, []digest.Digest{digest.FromString("a"), digest.FromString("b")})
	require.Error(t, err)
}

func TestLayerIDsAnnotationTakesPrecedence(t *testing.T) {
	uncompressed := digest.FromString("uncompressed-content")
	wrongDiffID := digest.FromString("stale-diff-id-from-config")
	layers := []ocispec.Descriptor{
		{
			MediaType:   MediaTypeErofs + "+zstd",
			Digest:      digest.FromString("compressed-blob"),
			Annotations: map[string]string{AnnotationErofsUncompressedDigest: uncompressed.String()},
		},
	}

	got, err := LayerIDs(layers, []digest.Digest{wrongDiffID})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, uncompressed, got[0])
}

func TestLayerIDsAnnotationOnlyImage(t *testing.T) {
	uncompressed0 := digest.FromString("uncompressed-0")
	uncompressed1 := digest.FromString("uncompressed-1")
	layers := []ocispec.Descriptor{
		{
			MediaType:   MediaTypeErofs + "+zstd",
			Digest:      digest.FromString("compressed-blob-0"),
			Annotations: map[string]string{AnnotationErofsUncompressedDigest: uncompressed0.String()},
		},
		{
			MediaType:   MediaTypeErofs + "+zstd",
			Digest:      digest.FromString("compressed-blob-1"),
			Annotations: map[string]string{AnnotationErofsUncompressedDigest: uncompressed1.String()},
		},
	}

	// rootfs.diff_ids entirely absent, as allowed by the specification when
	// every compressed layer carries the annotation.
	got, err := LayerIDs(layers, nil)
	require.NoError(t, err)
	assert.Equal(t, []digest.Digest{uncompressed0, uncompressed1}, got)
}

func TestLayerIDsInvalidAnnotationErrors(t *testing.T) {
	layers := []ocispec.Descriptor{
		{
			MediaType:   MediaTypeErofs + "+zstd",
			Digest:      digest.FromString("compressed-blob"),
			Annotations: map[string]string{AnnotationErofsUncompressedDigest: "not-a-digest"},
		},
	}
	_, err := LayerIDs(layers, nil)
	require.Error(t, err)
}

func TestLayerIDsRawErofsSelfDigest(t *testing.T) {
	rawDigest := digest.FromString("raw-erofs-blob")
	layers := []ocispec.Descriptor{
		{MediaType: MediaTypeErofs, Digest: rawDigest},
	}

	// No annotation (redundant for raw layers per the spec) and no
	// rootfs.diff_ids: ID falls back to the descriptor (blob) digest.
	got, err := LayerIDs(layers, nil)
	require.NoError(t, err)
	assert.Equal(t, []digest.Digest{rawDigest}, got)

	// Legacy media type behaves the same way.
	layers[0].MediaType = MediaTypeErofsLayer
	got, err = LayerIDs(layers, nil)
	require.NoError(t, err)
	assert.Equal(t, []digest.Digest{rawDigest}, got)
}

func TestLayerIDsStandaloneChunkIndexSelfDigest(t *testing.T) {
	chunkIndexDigest := digest.FromString("chunk-index-blob")
	mainLayerID := digest.FromString("main-layer-id")
	// The chunk-index layer must not be last (§3.8 rule 1), so it is
	// followed by a third, mountable layer here.
	layers := []ocispec.Descriptor{
		{MediaType: MediaTypeErofs + "+zstd", Digest: digest.FromString("compressed-blob")},
		{MediaType: MediaTypeErofsChunkIndex, Digest: chunkIndexDigest},
		{MediaType: MediaTypeErofs, Digest: digest.FromString("top-blob")},
	}

	// diff_ids only covers the first (compressed) layer; the standalone
	// chunk-index layer has no annotation and no diffIDs entry, so it must
	// fall back to its own descriptor digest, and the third layer falls
	// back to its own (raw, self-addressing) descriptor digest too.
	got, err := LayerIDs(layers, []digest.Digest{mainLayerID})
	require.NoError(t, err)
	assert.Equal(t, []digest.Digest{mainLayerID, chunkIndexDigest, layers[2].Digest}, got)
}

func TestLayerIDsTrailingSkippableLayerErrors(t *testing.T) {
	layers := []ocispec.Descriptor{
		{MediaType: MediaTypeErofs, Digest: digest.FromString("bottom-blob")},
		{MediaType: MediaTypeErofsChunkIndex, Digest: digest.FromString("chunk-index-blob")},
	}
	_, err := LayerIDs(layers, nil)
	assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
}

func TestLayerIDsSingleSkippableLayerErrors(t *testing.T) {
	// A single-layer manifest whose only layer is skippable is, trivially,
	// a trailing skippable layer.
	layers := []ocispec.Descriptor{
		{MediaType: MediaTypeErofsChunkIndex, Digest: digest.FromString("chunk-index-blob")},
	}
	_, err := LayerIDs(layers, nil)
	require.Error(t, err)
}

func TestLayerIDsSkippableLayerAgreeingDeclaredValue(t *testing.T) {
	chunkIndexDigest := digest.FromString("chunk-index-blob")
	layers := []ocispec.Descriptor{
		{MediaType: MediaTypeErofs, Digest: digest.FromString("bottom-blob")},
		{
			MediaType:   MediaTypeErofsChunkIndex,
			Digest:      chunkIndexDigest,
			Annotations: map[string]string{AnnotationErofsUncompressedDigest: chunkIndexDigest.String()},
		},
		{MediaType: MediaTypeErofs, Digest: digest.FromString("top-blob")},
	}
	got, err := LayerIDs(layers, nil)
	require.NoError(t, err)
	assert.Equal(t, chunkIndexDigest, got[1])
}

func TestLayerIDsSkippableLayerDisagreeingAnnotationErrors(t *testing.T) {
	layers := []ocispec.Descriptor{
		{MediaType: MediaTypeErofs, Digest: digest.FromString("bottom-blob")},
		{
			MediaType:   MediaTypeErofsChunkIndex,
			Digest:      digest.FromString("chunk-index-blob"),
			Annotations: map[string]string{AnnotationErofsUncompressedDigest: digest.FromString("attacker-chosen").String()},
		},
		{MediaType: MediaTypeErofs, Digest: digest.FromString("top-blob")},
	}
	_, err := LayerIDs(layers, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disagrees")
}

func TestLayerIDsSkippableLayerDisagreeingDiffIDErrors(t *testing.T) {
	layers := []ocispec.Descriptor{
		{MediaType: MediaTypeErofs, Digest: digest.FromString("bottom-blob")},
		{MediaType: MediaTypeErofsChunkIndex, Digest: digest.FromString("chunk-index-blob")},
		{MediaType: MediaTypeErofs, Digest: digest.FromString("top-blob")},
	}
	diffIDs := []digest.Digest{digest.FromString("bottom-blob"), digest.FromString("attacker-chosen"), digest.FromString("top-blob")}
	_, err := LayerIDs(layers, diffIDs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disagrees")
}

func TestLayerIDsAnnotationIgnoredOnNonErofsLayer(t *testing.T) {
	diffID := digest.FromString("diff-id")
	layers := []ocispec.Descriptor{
		{
			MediaType:   ocispec.MediaTypeImageLayerGzip,
			Digest:      digest.FromString("blob"),
			Annotations: map[string]string{AnnotationErofsUncompressedDigest: digest.FromString("stale").String()},
		},
	}
	got, err := LayerIDs(layers, []digest.Digest{diffID})
	require.NoError(t, err)
	assert.Equal(t, []digest.Digest{diffID}, got)
}

func TestLayerIDsDeviceLayer(t *testing.T) {
	uncompressed := digest.FromString("device-content")
	layers := []ocispec.Descriptor{
		{
			MediaType: ocispec.MediaTypeImageLayerZstd,
			Digest:    digest.FromString("device-blob"),
			Annotations: map[string]string{
				AnnotationErofsRole:               ErofsRoleDevice,
				AnnotationErofsUncompressedDigest: uncompressed.String(),
			},
		},
		{MediaType: MediaTypeErofs, Digest: digest.FromString("meta-blob")},
	}
	got, err := LayerIDs(layers, nil)
	require.NoError(t, err)
	assert.Equal(t, []digest.Digest{uncompressed, layers[1].Digest}, got)
}

func TestLayerIDsRejectsInvalidLayers(t *testing.T) {
	erofsLayer := ocispec.Descriptor{MediaType: MediaTypeErofs, Digest: digest.FromString("erofs")}
	withRole := func(d ocispec.Descriptor, role string) ocispec.Descriptor {
		d.Annotations = map[string]string{AnnotationErofsRole: role}
		return d
	}
	tarLayer := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: digest.FromString("tar")}
	chunkIndex := ocispec.Descriptor{MediaType: MediaTypeErofsChunkIndex, Digest: digest.FromString("chunk-index")}

	for _, tc := range []struct {
		name   string
		layers []ocispec.Descriptor
		err    error
	}{
		{"device last", []ocispec.Descriptor{erofsLayer, withRole(tarLayer, ErofsRoleDevice)}, errdefs.ErrInvalidArgument},
		{"overlay-data last", []ocispec.Descriptor{erofsLayer, withRole(erofsLayer, ErofsRoleOverlayData)}, errdefs.ErrInvalidArgument},
		{"tar last", []ocispec.Descriptor{erofsLayer, tarLayer}, errdefs.ErrInvalidArgument},
		{"chunk-index first", []ocispec.Descriptor{chunkIndex, erofsLayer}, errdefs.ErrInvalidArgument},
		{"overlay-lower tar", []ocispec.Descriptor{withRole(tarLayer, ErofsRoleOverlayLower), erofsLayer}, errdefs.ErrInvalidArgument},
		{"overlay-data tar", []ocispec.Descriptor{withRole(tarLayer, ErofsRoleOverlayData), erofsLayer}, errdefs.ErrInvalidArgument},
		{"unknown role", []ocispec.Descriptor{withRole(erofsLayer, "future-role"), erofsLayer}, errdefs.ErrNotImplemented},
		{"device consumed by tar", []ocispec.Descriptor{withRole(tarLayer, ErofsRoleDevice), chunkIndex, tarLayer, erofsLayer}, errdefs.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LayerIDs(tc.layers, nil)
			assert.ErrorIs(t, err, tc.err)
		})
	}

	// The rules do not apply to images that do not use the specification.
	_, err := LayerIDs([]ocispec.Descriptor{tarLayer}, []digest.Digest{tarLayer.Digest})
	assert.NoError(t, err)
	legacy := ocispec.Descriptor{MediaType: MediaTypeErofsLayer, Digest: digest.FromString("legacy")}
	_, err = LayerIDs([]ocispec.Descriptor{legacy, tarLayer}, []digest.Digest{legacy.Digest, tarLayer.Digest})
	assert.NoError(t, err)

	// A device layer may sit between an overlay-data layer and the metadata
	// layer which consumes both (§3.8).
	_, err = LayerIDs([]ocispec.Descriptor{withRole(erofsLayer, ErofsRoleOverlayData), withRole(tarLayer, ErofsRoleDevice), erofsLayer}, []digest.Digest{erofsLayer.Digest, tarLayer.Digest, erofsLayer.Digest})
	assert.NoError(t, err)
}

func TestRootFSLayers(t *testing.T) {
	layer := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString("layer")}
	device := ocispec.Descriptor{
		MediaType:   "application/octet-stream",
		Digest:      digest.FromString("device"),
		Annotations: map[string]string{AnnotationErofsRole: ErofsRoleDevice},
	}
	artifact := ocispec.Descriptor{MediaType: "application/vnd.example.artifact", Digest: digest.FromString("artifact")}

	assert.Equal(t, []ocispec.Descriptor{layer, device}, RootFSLayers([]ocispec.Descriptor{layer, artifact, device}))

	for _, tc := range []struct {
		role string
		want error
	}{
		{ErofsRoleOverlayLower, errdefs.ErrInvalidArgument},
		{ErofsRoleOverlayData, errdefs.ErrInvalidArgument},
		{"unknown", errdefs.ErrNotImplemented},
	} {
		t.Run(tc.role, func(t *testing.T) {
			invalid := artifact
			invalid.Annotations = map[string]string{AnnotationErofsRole: tc.role}
			_, err := LayerIDs(RootFSLayers([]ocispec.Descriptor{invalid, {MediaType: MediaTypeErofs}}), nil)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestRootFSLayerID(t *testing.T) {
	diffID := digest.FromString("layer")
	withRole := func(role string) ocispec.Descriptor {
		return ocispec.Descriptor{MediaType: MediaTypeErofs, Annotations: map[string]string{AnnotationErofsRole: role}}
	}

	assert.Equal(t, diffID, RootFSLayerID(ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip}, diffID))
	assert.Equal(t, diffID, RootFSLayerID(withRole(ErofsRoleOverlayLower), diffID))
	assert.Equal(t, diffID, RootFSLayerID(ocispec.Descriptor{MediaType: MediaTypeErofsChunkIndex}, diffID))

	device := RootFSLayerID(withRole(ErofsRoleDevice), diffID)
	data := RootFSLayerID(withRole(ErofsRoleOverlayData), diffID)
	assert.Equal(t, digest.FromString("device "+diffID.String()), device)
	assert.Equal(t, digest.FromString("overlay-data "+diffID.String()), data)
	assert.NotEqual(t, device, data)
}
