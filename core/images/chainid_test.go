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

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
)

func TestUseLegacyChainID(t *testing.T) {
	for _, tc := range []struct {
		layer ocispec.Descriptor
		want  bool
	}{
		{ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip}, true},
		{ocispec.Descriptor{MediaType: MediaTypeErofsLayer + "+zstd"}, true},
		{ocispec.Descriptor{MediaType: MediaTypeErofs}, false},
		{ocispec.Descriptor{MediaType: MediaTypeErofs + "+zstd"}, false},
		{ocispec.Descriptor{MediaType: MediaTypeErofsChunkIndex}, false},
		{ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip, Annotations: map[string]string{AnnotationErofsRole: ErofsRoleDevice}}, false},
	} {
		tar := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer}
		assert.Equal(t, tc.want, UseLegacyChainID([]ocispec.Descriptor{tar, tc.layer}), "%+v", tc.layer)
	}
}
