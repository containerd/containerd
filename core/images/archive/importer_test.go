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

package archive

import (
	"archive/tar"
	"bytes"
	_ "crypto/sha256" // register SHA256 for go-digest
	"encoding/json"
	"fmt"
	"testing"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/plugins/content/local"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

func TestImportIndexDockerSymlinkEntry(t *testing.T) {
	layer := make([]byte, 1024) // An empty tar layer.
	layerDigest := digest.FromBytes(layer)
	config := []byte(fmt.Sprintf(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[%q,%q,%q]}}`, layerDigest, layerDigest, layerDigest))

	ctx := t.Context()
	store, err := local.NewStore(t.TempDir())
	require.NoError(t, err)

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range []struct {
		name string
		data []byte
	}{
		{"manifest.json", []byte(`[{"Config":"config.json","Layers":["alias/layer.tar","./alias/layer.tar","other/layer.tar"]}]`)},
		{"config.json", config},
		{"layer.tar", layer},
		{"other/layer.tar", layer},
		{"other-target.tar", make([]byte, 1536)},
	} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: entry.name, Mode: 0o644, Size: int64(len(entry.data))}))
		_, err := tw.Write(entry.data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "./alias/layer.tar", Typeflag: tar.TypeSymlink, Linkname: "../layer.tar",
	}))
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "./other/layer.tar", Typeflag: tar.TypeSymlink, Linkname: "../other-target.tar",
	}))
	require.NoError(t, tw.Close())

	indexDesc, err := ImportIndex(ctx, store, &buf)
	require.NoError(t, err)

	var index ocispec.Index
	indexBlob, err := content.ReadBlob(ctx, store, indexDesc)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(indexBlob, &index))
	require.Len(t, index.Manifests, 1)

	var imported ocispec.Manifest
	manifestBlob, err := content.ReadBlob(ctx, store, index.Manifests[0])
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(manifestBlob, &imported))
	require.Len(t, imported.Layers, 3)
	for _, layer := range imported.Layers {
		require.Equal(t, layerDigest, layer.Digest)
	}
}
