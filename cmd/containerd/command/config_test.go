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

package command

import (
	"testing"

	"github.com/containerd/containerd/v2/core/images"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStreamProcessorsDecryptEncryptedLayers(t *testing.T) {
	// The IDs must match imgcrypt's PayloadToolIDs, which only passes the
	// decryption payload to processors with these IDs.
	for _, tc := range []struct {
		id      string
		accepts string
		returns string
	}{
		{
			id:      "io.containerd.ocicrypt.decoder.v1.tar",
			accepts: images.MediaTypeImageLayerEncrypted,
			returns: ocispec.MediaTypeImageLayer,
		},
		{
			id:      "io.containerd.ocicrypt.decoder.v1.tar.gzip",
			accepts: images.MediaTypeImageLayerGzipEncrypted,
			returns: ocispec.MediaTypeImageLayerGzip,
		},
		{
			id:      "io.containerd.ocicrypt.decoder.v1.tar.zstd",
			accepts: images.MediaTypeImageLayerZstdEncrypted,
			returns: ocispec.MediaTypeImageLayerZstd,
		},
	} {
		t.Run(tc.id, func(t *testing.T) {
			p, ok := streamProcessors()[tc.id]
			require.True(t, ok, "missing stream processor %s", tc.id)
			assert.Equal(t, []string{tc.accepts}, p.Accepts)
			assert.Equal(t, tc.returns, p.Returns)
			assert.Equal(t, "ctd-decoder", p.Path)
		})
	}
}
