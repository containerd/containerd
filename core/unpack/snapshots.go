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
	"strings"

	"github.com/containerd/errdefs"
	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/internal/erofsutils"
)

// snapshotPlan describes how the layers of a manifest are unpacked into
// snapshots. Every slice has one entry per layer, in manifest order, and
// refers to layers by their index in the manifest's layers.
type snapshotPlan struct {
	// names holds the name of a layer's snapshot, or "" if the layer has no
	// snapshot of its own.
	names []string
	// parents holds the name of the snapshot below a layer's snapshot, or ""
	// for the first snapshot.
	parents []string
	// composed holds, for a layer with a snapshot, the indexes of the device
	// and overlay-data layers applied into that snapshot before the layer.
	composed [][]int
	// groupStart holds the index of the first layer after the previous
	// snapshot's layer. A layer's snapshot needs the blobs from there on.
	groupStart []int
	// verify holds the digest the applier must calculate for a layer, or ""
	// if the content store verified everything the layer's snapshot is
	// named after.
	verify []digest.Digest
	// diffIDs holds a layer's DiffID from the image configuration, or "" if
	// the layer is not identified by one.
	diffIDs []digest.Digest
}

// planSnapshots plans the snapshots of a manifest's root filesystem layers.
//
// An image that uses the legacy ChainID (see images.UseLegacyChainID) gets a
// snapshot for every layer, named after the ChainID of configDiffIDs, its
// configuration's DiffIDs, which each layer is verified against.
//
// The snapshots of any other image are named after the layer descriptors
// alone (see snapshotName). A chunk-index layer gets no snapshot, and a device
// or overlay-data layer is applied into the snapshot of the next layer that
// gets one.
func planSnapshots(layers []ocispec.Descriptor, configDiffIDs []digest.Digest) (*snapshotPlan, error) {
	p := &snapshotPlan{
		names:      make([]string, len(layers)),
		parents:    make([]string, len(layers)),
		composed:   make([][]int, len(layers)),
		groupStart: make([]int, len(layers)),
		verify:     make([]digest.Digest, len(layers)),
		diffIDs:    make([]digest.Digest, len(layers)),
	}

	if images.UseLegacyChainID(layers) {
		if len(configDiffIDs) != len(layers) {
			return nil, fmt.Errorf("number of layers and diffIDs don't match: %d != %d", len(layers), len(configDiffIDs))
		}
		chainIDs := identity.ChainIDs(append([]digest.Digest(nil), configDiffIDs...))
		for i := range layers {
			p.names[i] = chainIDs[i].String()
			if i > 0 {
				p.parents[i] = p.names[i-1]
			}
			p.groupStart[i] = i
			p.verify[i] = configDiffIDs[i]
			p.diffIDs[i] = configDiffIDs[i]
		}
		return p, nil
	}

	if err := validateLayers(layers); err != nil {
		return nil, err
	}
	var (
		parent  string
		pending []int
		start   int
	)
	for i, l := range layers {
		p.groupStart[i] = start
		switch role := l.Annotations[images.AnnotationErofsRole]; {
		case isUnusedChunkIndex(l):
		case role == images.ErofsRoleDevice || role == images.ErofsRoleOverlayData:
			pending = append(pending, i)
		default:
			lines := make([]string, 0, len(pending)+2)
			if parent != "" {
				lines = append(lines, "parent "+parent)
			}
			for _, j := range append(pending, i) {
				role := layers[j].Annotations[images.AnnotationErofsRole]
				if j == i {
					role = "layer"
				}
				line, verify, err := snapshotLine(role, layers[j])
				if err != nil {
					return nil, fmt.Errorf("layer %d (%s): %w", j, layers[j].Digest, err)
				}
				lines = append(lines, line)
				p.verify[j] = verify
			}
			p.names[i] = snapshotName(lines)
			p.parents[i] = parent
			p.composed[i] = pending
			parent, pending, start = p.names[i], nil, i+1
		}
	}
	return p, nil
}

// snapshotName returns the name of a snapshot of an image that does not use
// the legacy ChainID, the digest of these lines, each ending in a newline:
//
//	parent <name of the snapshot before it, omitted for the first snapshot>
//	<role> <media type> <digest>    (each device and overlay-data layer)
//	layer <media type> <digest>
//
// The device and overlay-data layers are listed in manifest order, which sets
// how they are attached, and every line names the content the snapshot holds
// and the digest that was verified for it (see snapshotLine). A change to how
// a snapshot is built from its layers has to change these lines.
func snapshotName(lines []string) string {
	return digest.FromString(strings.Join(lines, "\n") + "\n").String()
}

// snapshotLine returns the line a layer adds to the name of the snapshot it is
// applied into, and the digest the applier must calculate for it, if any. A
// layer with an uncompressed-digest annotation is named after its content
// once decompressed: the media type without its compression and the
// annotation, which the applier must calculate. Any other layer is named
// after its media type and blob digest, which the content store verified.
func snapshotLine(role string, desc ocispec.Descriptor) (string, digest.Digest, error) {
	a := desc.Annotations[images.AnnotationErofsUncompressedDigest]
	if a == "" {
		return role + " " + desc.MediaType + " " + desc.Digest.String(), "", nil
	}
	d, err := digest.Parse(a)
	if err != nil {
		return "", "", fmt.Errorf("invalid %s annotation: %w", images.AnnotationErofsUncompressedDigest, err)
	}
	return role + " " + uncompressedMediaType(desc.MediaType) + " " + d.String(), d, nil
}

// isUnusedChunkIndex returns true for a standalone chunk-index layer, whose
// chunk index containerd does not use. A layer with the device role is a
// device, whatever its media type.
func isUnusedChunkIndex(desc ocispec.Descriptor) bool {
	return desc.MediaType == images.MediaTypeErofsChunkIndex && desc.Annotations[images.AnnotationErofsRole] == ""
}

// uncompressedMediaType returns the media type of a layer's content once the
// applier has decompressed it: without a "+gzip" or "+zstd" suffix, or the
// uncompressed Docker layer type.
func uncompressedMediaType(mt string) string {
	switch mt {
	case images.MediaTypeDockerSchema2LayerGzip, images.MediaTypeDockerSchema2LayerZstd:
		return images.MediaTypeDockerSchema2Layer
	case images.MediaTypeDockerSchema2LayerForeignGzip:
		return images.MediaTypeDockerSchema2LayerForeign
	}
	if base, suffix, ok := strings.CutLast(mt, "+"); ok && (suffix == "gzip" || suffix == "zstd") {
		return base
	}
	return mt
}

// validateLayers checks the role and ordering rules of the EROFS image
// layer format specification on the root filesystem layers of a manifest that
// uses it.
func validateLayers(layers []ocispec.Descriptor) error {
	// composed is set while device and overlay-data layers wait for the
	// layer they are composed into.
	composed := false
	for i, l := range layers {
		role := l.Annotations[images.AnnotationErofsRole]
		switch role {
		case "", images.ErofsRoleDevice:
		case images.ErofsRoleOverlayLower, images.ErofsRoleOverlayData:
			if !erofsutils.IsErofsMediaType(l.MediaType) {
				return fmt.Errorf("layer %d (%s %s) has role %q, which requires an EROFS media type: %w", i, l.MediaType, l.Digest, role, errdefs.ErrInvalidArgument)
			}
		default:
			return fmt.Errorf("layer %d (%s %s) has unsupported role %q: %w", i, l.MediaType, l.Digest, role, errdefs.ErrNotImplemented)
		}
		switch {
		case role == images.ErofsRoleDevice || role == images.ErofsRoleOverlayData:
			composed = true
		case isUnusedChunkIndex(l):
		case composed && !erofsutils.IsErofsMediaType(l.MediaType):
			return fmt.Errorf("layer %d (%s %s) follows a device or overlay-data layer and must be an EROFS layer: %w", i, l.MediaType, l.Digest, errdefs.ErrInvalidArgument)
		default:
			composed = false
		}
	}
	if isUnusedChunkIndex(layers[0]) {
		return fmt.Errorf("first layer (%s %s) must not be a chunk-index layer: %w", layers[0].MediaType, layers[0].Digest, errdefs.ErrInvalidArgument)
	}
	last := layers[len(layers)-1]
	if role := last.Annotations[images.AnnotationErofsRole]; !erofsutils.IsErofsMediaType(last.MediaType) || (role != "" && role != images.ErofsRoleOverlayLower) {
		return fmt.Errorf("last layer (%s %s) must be an EROFS layer with no role or role %q: %w", last.MediaType, last.Digest, images.ErofsRoleOverlayLower, errdefs.ErrInvalidArgument)
	}
	return nil
}
