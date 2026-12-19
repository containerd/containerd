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

package unpack_test

import (
	"context"
	"errors"
	"testing"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/imagetest"
	"github.com/containerd/containerd/v2/core/unpack"
	"github.com/containerd/platforms"
	modelspec "github.com/modelpack/model-spec/specs-go/v1"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnpackerModelPackArtifact(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	store := imagetest.NewContentStore(ctx, t)
	weight := store.Blob(modelspec.MediaTypeModelWeightRaw, []byte("fake-safetensors-weights-bytes")).Descriptor
	weight.Annotations = map[string]string{modelspec.AnnotationFilepath: "weights/model.safetensors"}

	doc := store.Blob(modelspec.MediaTypeModelDocRaw, []byte("# Model README\n")).Descriptor
	doc.Annotations = map[string]string{ocispec.AnnotationTitle: "README.md"}

	config := store.JSONObject(modelspec.MediaTypeModelConfig, modelspec.Model{
		Descriptor: modelspec.ModelDescriptor{Name: "qwen-test"},
		ModelFS: modelspec.ModelFS{
			Type:    "layers",
			DiffIDs: []digest.Digest{weight.Digest, doc.Digest},
		},
		Config: modelspec.ModelConfig{Format: "safetensors"},
	}).Descriptor

	manifest := store.JSONObject(ocispec.MediaTypeImageManifest, ocispec.Manifest{
		MediaType:    ocispec.MediaTypeImageManifest,
		ArtifactType: modelspec.ArtifactTypeModelManifest,
		Config:       config,
		Layers:       []ocispec.Descriptor{weight, doc},
	}).Descriptor

	for name, configType := range map[string]string{
		"platform for any config type":       "",
		"platform for ModelPack config type": modelspec.MediaTypeModelConfig,
	} {
		t.Run(name, func(t *testing.T) {
			sn := &testSnapshotter{existing: make(map[string]bool)}
			var applied []digest.Digest

			// Restrict platform matcher to a fixed platform to verify platform-agnostic
			// ModelPack artifacts (unset OS/Arch) still match and unpack.
			platform := unpack.Platform{
				Platform:       platforms.Only(ocispec.Platform{OS: "linux", Architecture: "arm64"}),
				SnapshotterKey: "test",
				Snapshotter:    sn,
				Applier: testApplier(func(_ context.Context, desc ocispec.Descriptor) (ocispec.Descriptor, error) {
					applied = append(applied, desc.Digest)
					return ocispec.Descriptor{MediaType: desc.MediaType, Digest: desc.Digest, Size: desc.Size}, nil
				}),
			}
			opts := []unpack.UnpackerOpt{unpack.WithUnpackPlatform(platform)}
			if configType != "" {
				// The platform for the config type is used, even though the
				// one for any config type comes first and matches too.
				first := platform
				first.Applier = testApplier(func(context.Context, ocispec.Descriptor) (ocispec.Descriptor, error) {
					return ocispec.Descriptor{}, errors.New("applied by the platform for any config type")
				})
				platform.ConfigType = configType
				opts = []unpack.UnpackerOpt{unpack.WithUnpackPlatform(first), unpack.WithUnpackPlatform(platform)}
			}
			u, err := unpack.NewUnpacker(ctx, store.Store, opts...)
			require.NoError(t, err)

			require.NoError(t, images.Walk(ctx, u.Unpack(images.ChildrenHandler(store.Store)), manifest))
			res, err := u.Wait()
			require.NoError(t, err)
			assert.Equal(t, 1, res.Unpacks)
			assert.Equal(t, []digest.Digest{weight.Digest, doc.Digest}, applied)

			expectedChainID := identity.ChainID([]digest.Digest{weight.Digest, doc.Digest}).String()
			_, err = sn.Stat(ctx, expectedChainID)
			require.NoError(t, err)
		})
	}
}
