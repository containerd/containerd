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
	"context"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiffCompression(t *testing.T) {
	for _, tc := range []struct {
		mediaType string
		expected  string
	}{
		{ocispec.MediaTypeImageLayer, ""},
		{ocispec.MediaTypeImageLayerGzip, "gzip"},
		{ocispec.MediaTypeImageLayerZstd, "zstd"},
		{MediaTypeImageLayerEncrypted, ""},
		// The outermost suffix is "encrypted", so the blob must be
		// decrypted before any decompression can happen. Reporting
		// "gzip" here would send the encrypted bytes straight to the
		// decompressor.
		{MediaTypeImageLayerGzipEncrypted, ""},
		{ocispec.MediaTypeImageLayerZstd + "+encrypted", ""},
		{MediaTypeDockerSchema2LayerGzip, "gzip"},
		{MediaTypeDockerSchema2LayerGzip + "+encrypted", ""},
	} {
		got, err := DiffCompression(context.Background(), tc.mediaType)
		require.NoError(t, err, tc.mediaType)
		assert.Equal(t, tc.expected, got, tc.mediaType)
	}
}
