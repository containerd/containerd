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
	"fmt"

	"github.com/containerd/errdefs"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// LayerIDs validates the root filesystem layers and returns their DiffIDs in order.
// On EROFS layers the uncompressed-digest annotation takes precedence over diffIDs.
// Only uncompressed EROFS and chunk-index layers may omit both, using the blob digest.
// The applier verifies each resolved ID, except for skipped chunk indexes, whose IDs
// must match their blob digests here.
func LayerIDs(layers []ocispec.Descriptor, diffIDs []digest.Digest) ([]digest.Digest, error) {
	if len(diffIDs) > len(layers) {
		return nil, fmt.Errorf("number of layers and diffIDs don't match: %d != %d", len(layers), len(diffIDs))
	}
	if err := validateErofsLayers(layers); err != nil {
		return nil, err
	}

	result := make([]digest.Digest, len(layers))
	for i, l := range layers {
		id := l.Digest
		switch {
		case isErofsLayer(l) && l.Annotations[AnnotationErofsUncompressedDigest] != "":
			d, err := digest.Parse(l.Annotations[AnnotationErofsUncompressedDigest])
			if err != nil {
				return nil, fmt.Errorf("invalid %s annotation on layer %d (%s): %w", AnnotationErofsUncompressedDigest, i, l.Digest, err)
			}
			id = d
		case i < len(diffIDs):
			id = diffIDs[i]
		case l.MediaType != MediaTypeErofs && l.MediaType != MediaTypeErofsLayer && !IsSkippableLayerType(l.MediaType):
			return nil, fmt.Errorf("layer %d (%s %s) has no DiffID: %w", i, l.MediaType, l.Digest, errdefs.ErrInvalidArgument)
		}

		if IsSkippableLayerType(l.MediaType) && id != l.Digest {
			return nil, fmt.Errorf("chunk-index layer %d: declared ID %s disagrees with blob digest %s", i, id, l.Digest)
		}
		result[i] = id
	}
	return result, nil
}

// RootFSLayerID returns the ID a layer with the given DiffID contributes to
// the identifier of an image's root filesystem (see Image.RootFSID) and to the
// identifiers of the snapshots that hold it. An EROFS device or overlay-data
// layer is applied into the snapshot of a later layer instead of stacked
// (§3.8), so its ID is the digest of its role and DiffID. A snapshot holding
// it never has the identifier of a snapshot holding the same blob as a
// regular layer. Every other layer contributes its DiffID.
func RootFSLayerID(desc ocispec.Descriptor, diffID digest.Digest) digest.Digest {
	switch role := desc.Annotations[AnnotationErofsRole]; role {
	case ErofsRoleDevice, ErofsRoleOverlayData:
		return digest.FromString(role + " " + diffID.String())
	}
	return diffID
}

// isErofsLayer returns true if l is a layer defined by the EROFS image layer
// format specification, or containerd's legacy EROFS layer.
func isErofsLayer(l ocispec.Descriptor) bool {
	return isErofsImageType(l.MediaType) || IsSkippableLayerType(l.MediaType) || l.Annotations[AnnotationErofsRole] != ""
}

// validateErofsLayers checks the role and ordering rules of the EROFS image
// layer format specification (§2.4, §3.8) on a manifest's root filesystem
// layers. A manifest with none of the specification's media types or roles
// is not checked.
func validateErofsLayers(layers []ocispec.Descriptor) error {
	usesSpec := false
	for _, l := range layers {
		base, _ := parseMediaTypes(l.MediaType)
		if base == MediaTypeErofs || base == MediaTypeErofsChunkIndex || l.Annotations[AnnotationErofsRole] != "" {
			usesSpec = true
			break
		}
	}
	if !usesSpec {
		return nil
	}

	// composed is set while device and overlay-data layers wait for the
	// layer they are composed into.
	composed := false
	for i, l := range layers {
		role := l.Annotations[AnnotationErofsRole]
		switch role {
		case "", ErofsRoleDevice:
		case ErofsRoleOverlayLower, ErofsRoleOverlayData:
			if !isErofsImageType(l.MediaType) {
				return fmt.Errorf("layer %d (%s %s) has role %q, which requires an EROFS media type: %w", i, l.MediaType, l.Digest, role, errdefs.ErrInvalidArgument)
			}
		default:
			return fmt.Errorf("layer %d (%s %s) has unsupported role %q: %w", i, l.MediaType, l.Digest, role, errdefs.ErrNotImplemented)
		}
		switch {
		case role == ErofsRoleDevice || role == ErofsRoleOverlayData:
			composed = true
		case IsSkippableLayerType(l.MediaType):
		case composed && !isErofsImageType(l.MediaType):
			return fmt.Errorf("layer %d (%s %s) follows a device or overlay-data layer and must be an EROFS layer: %w", i, l.MediaType, l.Digest, errdefs.ErrInvalidArgument)
		default:
			composed = false
		}
	}
	if IsSkippableLayerType(layers[0].MediaType) {
		return fmt.Errorf("first layer (%s %s) must not be a chunk-index layer: %w", layers[0].MediaType, layers[0].Digest, errdefs.ErrInvalidArgument)
	}
	last := layers[len(layers)-1]
	if role := last.Annotations[AnnotationErofsRole]; !isErofsImageType(last.MediaType) || (role != "" && role != ErofsRoleOverlayLower) {
		return fmt.Errorf("last layer (%s %s) must be an EROFS layer with no role or role %q: %w", last.MediaType, last.Digest, ErofsRoleOverlayLower, errdefs.ErrInvalidArgument)
	}
	return nil
}
