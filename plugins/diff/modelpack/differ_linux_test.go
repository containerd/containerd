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

package modelpack

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/klauspost/compress/zstd"
	modelspec "github.com/modelpack/model-spec/specs-go/v1"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/images/imagetest"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/pkg/testutil"
)

func TestDifferApply(t *testing.T) {
	testutil.RequiresRoot(t)

	ctx := t.Context()
	store := imagetest.NewContentStore(ctx, t)
	d := NewDiffer(store.Store, nil)

	dir := t.TempDir()
	mounts := []mount.Mount{{Type: "bind", Source: dir, Options: []string{"rw", "rbind"}}}
	owner := func(name string) uint32 {
		info, err := os.Stat(filepath.Join(dir, name))
		require.NoError(t, err)
		return info.Sys().(*syscall.Stat_t).Uid
	}

	// The archive and the metadata annotation name an owner which is not applied.
	tarBytes := tarLayer(t, &tar.Header{Typeflag: tar.TypeReg, Name: "config/config.json", Mode: 0o644, Uid: 12345, Gid: 12345}).Bytes()
	var gz, zs bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, err := gw.Write(tarBytes)
	require.NoError(t, err)
	require.NoError(t, gw.Close())
	zw, err := zstd.NewWriter(&zs)
	require.NoError(t, err)
	_, err = zw.Write(tarBytes)
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	for mediaType, blob := range map[string][]byte{
		modelspec.MediaTypeModelWeightConfig:     tarBytes,
		modelspec.MediaTypeModelWeightConfigGzip: gz.Bytes(),
		modelspec.MediaTypeModelWeightConfigZstd: zs.Bytes(),
	} {
		desc := store.Blob(mediaType, blob).Descriptor
		// Annotations do not place tar layers.
		desc.Annotations = map[string]string{modelspec.AnnotationFilepath: "ignored"}

		applied, err := d.Apply(ctx, desc, mounts)
		require.NoError(t, err, mediaType)
		assert.Equal(t, modelspec.MediaTypeModelWeightConfig, applied.MediaType)
		assert.Equal(t, digest.FromBytes(tarBytes), applied.Digest)
		assert.Equal(t, int64(len(tarBytes)), applied.Size)

		got, err := os.ReadFile(filepath.Join(dir, "config", "config.json"))
		require.NoError(t, err)
		assert.Equal(t, "config/config.json", string(got))
		assert.Zero(t, owner("config/config.json"))
		require.NoError(t, os.RemoveAll(filepath.Join(dir, "config")))
	}

	payload := []byte("safetensors-binary-weights-payload")
	meta, err := json.Marshal(modelspec.FileMetadata{Mode: 0o640, Uid: 12345, Gid: 12345})
	require.NoError(t, err)
	desc := store.Blob(modelspec.MediaTypeModelWeightRaw, payload).Descriptor
	desc.Annotations = map[string]string{
		ocispec.AnnotationTitle:          "model.safetensors",
		modelspec.AnnotationFileMetadata: string(meta),
	}
	applied, err := d.Apply(ctx, desc, mounts)
	require.NoError(t, err)
	assert.Equal(t, modelspec.MediaTypeModelWeightRaw, applied.MediaType)
	assert.Equal(t, digest.FromBytes(payload), applied.Digest)

	got, err := os.ReadFile(filepath.Join(dir, "model.safetensors"))
	require.NoError(t, err)
	assert.Equal(t, payload, got)
	assert.Zero(t, owner("model.safetensors"))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}
