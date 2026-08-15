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

// LayerIDs resolves the per-layer identifier for each of a manifest's root
// filesystem layers (see RootFSLayers). A layer ID is a cryptographic digest which uniquely and securely
// identifies the layer's applied content: traditionally an OCI DiffID (the
// digest of the uncompressed tar), but equally the digest of an
// uncompressed filesystem image, a chunk index, or the layer blob itself,
// depending on the layer's media type. ChainIDs derived from these IDs are
// used as content-derived snapshot keys, so the ID returned for a layer
// MUST always be one that is verified before any snapshot is keyed on it:
//
//   - The blob digest is verified by the content store on ingest (a
//     content.Writer's Commit rejects a digest mismatch).
//   - Any other ID is verified by the unpacker, which compares it against
//     the digest the applier computes over the applied content.
//
// A layer which is never applied (see IsSkippableLayerType) has no applier
// to verify it, so it is always identified by its blob digest - the only
// value verified independently of an applier. If such a layer also
// declares an org.erofs.uncompressed-digest annotation or a rootfs.diff_ids
// entry, that declared value MUST agree with the blob digest: since it can
// never be verified by an applier, a disagreement would mean the ChainID
// computed here differs from the one the image's producer intended, which
// is treated as an error rather than silently accepted or overridden.
//
// Per the EROFS image layer format specification
// (https://github.com/erofs/erofs-image-spec, §5.2), a layer's ID is
// resolved as follows:
//
//   - If an EROFS layer (one with an EROFS media type or an
//     AnnotationErofsRole annotation) carries the
//     AnnotationErofsUncompressedDigest annotation, that value is used,
//     subject to the skippable-layer agreement rule above. The annotation
//     is ignored on any other layer.
//   - Otherwise, the corresponding entry in diffIDs (usually sourced from
//     the image configuration's rootfs.diff_ids) is used, when present,
//     again subject to that rule.
//   - Otherwise, the layer's own descriptor (blob) digest is used. This
//     covers layers that are inherently self-addressing under the
//     specification (a raw, uncompressed EROFS blob, or a standalone
//     chunk-index layer), as well as any other layer for which neither an
//     annotation nor a diffIDs entry is present - such a layer is not
//     rejected outright, since its applier will independently verify the
//     blob digest against the applied content and fail loudly on a
//     mismatch.
//
// A manifest that uses the specification (a layer with one of its media
// types or an AnnotationErofsRole annotation) must follow its role and
// ordering rules (§2.4, §3.8), which are checked before any ID is resolved:
//
//   - A role is one of ErofsRoleDevice, ErofsRoleOverlayLower, or
//     ErofsRoleOverlayData. The two overlay roles require an EROFS media
//     type.
//   - A standalone chunk-index layer is not the first layer.
//   - The last layer is a mountable EROFS layer: an EROFS media type with no
//     role or ErofsRoleOverlayLower. A device, overlay-data, or chunk-index
//     last layer has no snapshot that can be the image's root filesystem.
//
// For manifests that use none of the above EROFS extensions, diffIDs must
// have exactly one entry per layer and is returned unchanged in order,
// preserving the traditional OCI behavior exactly.
func LayerIDs(layers []ocispec.Descriptor, diffIDs []digest.Digest) ([]digest.Digest, error) {
	if len(diffIDs) > len(layers) {
		return nil, fmt.Errorf("number of layers and diffIDs don't match: %d != %d", len(layers), len(diffIDs))
	}
	if err := validateErofsLayers(layers); err != nil {
		return nil, err
	}

	result := make([]digest.Digest, len(layers))
	for i, l := range layers {
		var (
			declared    digest.Digest
			hasDeclared bool
		)
		switch {
		case isErofsLayer(l) && l.Annotations[AnnotationErofsUncompressedDigest] != "":
			d, err := digest.Parse(l.Annotations[AnnotationErofsUncompressedDigest])
			if err != nil {
				return nil, fmt.Errorf("invalid %s annotation on layer %d (%s): %w", AnnotationErofsUncompressedDigest, i, l.Digest, err)
			}
			declared, hasDeclared = d, true
		case i < len(diffIDs):
			declared, hasDeclared = diffIDs[i], true
		}

		if IsSkippableLayerType(l.MediaType) {
			// Never applied, so never verified by an applier: the blob
			// digest - verified by the content store on ingest - is the
			// only value this layer can be safely identified by.
			if hasDeclared && declared != l.Digest {
				return nil, fmt.Errorf("layer %d (%s %s) declares id %s, which disagrees with its own (blob) digest; this layer is never applied, so the declared value can never be verified", i, l.MediaType, l.Digest, declared)
			}
			result[i] = l.Digest
			continue
		}

		if hasDeclared {
			result[i] = declared
		} else {
			result[i] = l.Digest
		}
	}
	return result, nil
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

	for i, l := range layers {
		switch role := l.Annotations[AnnotationErofsRole]; role {
		case "", ErofsRoleDevice:
		case ErofsRoleOverlayLower, ErofsRoleOverlayData:
			if !isErofsImageType(l.MediaType) {
				return fmt.Errorf("layer %d (%s %s) has role %q, which requires an EROFS media type: %w", i, l.MediaType, l.Digest, role, errdefs.ErrInvalidArgument)
			}
		default:
			return fmt.Errorf("layer %d (%s %s) has unsupported role %q: %w", i, l.MediaType, l.Digest, role, errdefs.ErrNotImplemented)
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
