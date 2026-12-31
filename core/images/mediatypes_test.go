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

	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
)

func TestIsLayerTypeErofs(t *testing.T) {
	cases := []struct {
		mt   string
		want bool
	}{
		{MediaTypeErofsLayer, true},
		{MediaTypeErofsLayer + "+zstd", true},
		{MediaTypeErofs, true},
		{MediaTypeErofs + "+zstd", true},
		{MediaTypeErofsChunkIndex, true},
		{"application/vnd.erofs.unknown", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, IsLayerType(c.mt), c.mt)
	}
}

func TestRootFSLayers(t *testing.T) {
	layer := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString("layer")}
	device := ocispec.Descriptor{
		MediaType:   "application/octet-stream",
		Digest:      digest.FromString("device"),
		Annotations: map[string]string{AnnotationErofsRole: ErofsRoleDevice},
	}
	artifact := ocispec.Descriptor{MediaType: "application/vnd.example.artifact", Digest: digest.FromString("artifact")}
	// A descriptor with any role is selected, so that the unpacker can reject
	// a role it does not support.
	unknown := ocispec.Descriptor{
		MediaType:   "application/vnd.example.artifact",
		Digest:      digest.FromString("unknown"),
		Annotations: map[string]string{AnnotationErofsRole: "unknown"},
	}

	assert.Equal(t, []ocispec.Descriptor{layer, device, unknown}, RootFSLayers([]ocispec.Descriptor{layer, artifact, device, unknown}))
}
