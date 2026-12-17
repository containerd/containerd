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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"testing"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	modelspec "github.com/modelpack/model-spec/specs-go/v1"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelPackMediaTypes(t *testing.T) {
	rawLayers := []string{
		modelspec.MediaTypeModelWeightRaw,
		modelspec.MediaTypeModelWeightConfigRaw,
		modelspec.MediaTypeModelDocRaw,
		modelspec.MediaTypeModelCodeRaw,
		modelspec.MediaTypeModelDatasetRaw,
	}
	tarLayers := []string{
		modelspec.MediaTypeModelWeight, modelspec.MediaTypeModelWeightGzip, modelspec.MediaTypeModelWeightZstd,
		modelspec.MediaTypeModelWeightConfig, modelspec.MediaTypeModelWeightConfigGzip, modelspec.MediaTypeModelWeightConfigZstd,
		modelspec.MediaTypeModelDoc, modelspec.MediaTypeModelDocGzip, modelspec.MediaTypeModelDocZstd,
		modelspec.MediaTypeModelCode, modelspec.MediaTypeModelCodeGzip, modelspec.MediaTypeModelCodeZstd,
		modelspec.MediaTypeModelDataset, modelspec.MediaTypeModelDatasetGzip, modelspec.MediaTypeModelDatasetZstd,
	}

	ctx := context.Background()

	for _, mt := range rawLayers {
		assert.True(t, IsLayerType(mt), "IsLayerType(%s)", mt)
		assert.True(t, IsModelPackRawLayerType(mt), "IsModelPackRawLayerType(%s)", mt)
		assert.False(t, IsModelPackTarLayerType(mt), "IsModelPackTarLayerType(%s)", mt)
		_, err := DiffCompression(ctx, mt)
		assert.ErrorIs(t, err, errdefs.ErrNotImplemented, "DiffCompression(%s)", mt)
		assert.Equal(t, []string{"containerd.io/gc.ref.content.l."}, ChildGCLabels(ocispec.Descriptor{MediaType: mt}))
	}

	for _, mt := range tarLayers {
		assert.True(t, IsLayerType(mt), "IsLayerType(%s)", mt)
		assert.False(t, IsModelPackRawLayerType(mt), "IsModelPackRawLayerType(%s)", mt)
		assert.True(t, IsModelPackTarLayerType(mt), "IsModelPackTarLayerType(%s)", mt)
		// ModelPack layers are extracted by the modelpack differ, not as
		// container image layers.
		_, err := DiffCompression(ctx, mt)
		assert.ErrorIs(t, err, errdefs.ErrNotImplemented, "DiffCompression(%s)", mt)
		assert.Equal(t, []string{"containerd.io/gc.ref.content.l."}, ChildGCLabels(ocispec.Descriptor{MediaType: mt}))
	}

	// ModelPack config is a known config (for GC & fetch) but NOT an OCI container config.
	assert.True(t, IsModelPackConfigType(modelspec.MediaTypeModelConfig))
	assert.True(t, IsKnownConfig(modelspec.MediaTypeModelConfig))
	assert.False(t, IsConfigType(modelspec.MediaTypeModelConfig))
	assert.Equal(t, []string{"containerd.io/gc.ref.content.config"}, ChildGCLabels(ocispec.Descriptor{MediaType: modelspec.MediaTypeModelConfig}))

	// Unknown suffix on ModelPack tar layer should be rejected.
	assert.False(t, IsLayerType(modelspec.MediaTypeModelWeight+"+lz4"))
}

type memProvider map[digest.Digest][]byte

type bytesReaderAt struct {
	*bytes.Reader
}

func (b bytesReaderAt) Close() error { return nil }

func (m memProvider) ReaderAt(_ context.Context, desc ocispec.Descriptor) (content.ReaderAt, error) {
	b, ok := m[desc.Digest]
	if !ok {
		return nil, errdefs.ErrNotFound
	}
	return bytesReaderAt{bytes.NewReader(b)}, nil
}

var _ io.ReaderAt = bytesReaderAt{}

func TestModelPackRootFSAndConfigPlatform(t *testing.T) {
	ctx := context.Background()
	d1 := digest.FromString("layer-1")
	d2 := digest.FromString("layer-2")

	cfgBytes, err := json.Marshal(modelspec.Model{
		Descriptor: modelspec.ModelDescriptor{Name: "demo-model"},
		ModelFS: modelspec.ModelFS{
			Type:    "layers",
			DiffIDs: []digest.Digest{d1, d2},
		},
		Config: modelspec.ModelConfig{Format: "safetensors"},
	})
	require.NoError(t, err)

	cfgDesc := ocispec.Descriptor{
		MediaType: modelspec.MediaTypeModelConfig,
		Digest:    digest.FromBytes(cfgBytes),
		Size:      int64(len(cfgBytes)),
	}
	provider := memProvider{cfgDesc.Digest: cfgBytes}

	diffIDs, err := RootFS(ctx, provider, cfgDesc)
	require.NoError(t, err)
	assert.Equal(t, []digest.Digest{d1, d2}, diffIDs)

	plat, err := ConfigPlatform(ctx, provider, cfgDesc)
	require.NoError(t, err)
	assert.Equal(t, platforms.DefaultSpec(), plat)

	// Invalid modelfs.type must fail.
	badCfg, err := json.Marshal(modelspec.Model{
		ModelFS: modelspec.ModelFS{
			Type:    "invalid",
			DiffIDs: []digest.Digest{d1},
		},
	})
	require.NoError(t, err)
	badDesc := ocispec.Descriptor{
		MediaType: modelspec.MediaTypeModelConfig,
		Digest:    digest.FromBytes(badCfg),
		Size:      int64(len(badCfg)),
	}
	provider[badDesc.Digest] = badCfg
	_, err = RootFS(ctx, provider, badDesc)
	assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
}
