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
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// UseLegacyChainID returns true if the IDs of an image's root filesystem
// layers are the DiffIDs in the image configuration, so that the ChainID of
// the root filesystem is computed from the configuration, and the digest of
// the configuration identifies the image.
//
// It returns false if any layer uses a media type or role of the EROFS image
// layer format specification: MediaTypeErofs, MediaTypeErofsChunkIndex, or an
// AnnotationErofsRole annotation. The unpacker then names the image's
// snapshots after the layer descriptors alone, and the image's manifest
// identifies it (see Image.RootFSSnapshot).
func UseLegacyChainID(layers []ocispec.Descriptor) bool {
	for _, l := range layers {
		base, _ := parseMediaTypes(l.MediaType)
		if base == MediaTypeErofs || base == MediaTypeErofsChunkIndex || l.Annotations[AnnotationErofsRole] != "" {
			return false
		}
	}
	return true
}
