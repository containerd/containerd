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

package images_test

import (
	"context"
	"testing"

	"github.com/containerd/platforms"
	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/imagetest"
)

func TestImageRootFSID(t *testing.T) {
	ctx := context.Background()
	tc := imagetest.NewContentStore(ctx, t)

	image := func(diffIDs []digest.Digest, layers ...ocispec.Descriptor) images.Image {
		config := tc.JSONObject(ocispec.MediaTypeImageConfig, ocispec.Image{
			Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
			RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: diffIDs},
		})
		var contents []imagetest.Content
		for _, l := range layers {
			contents = append(contents, imagetest.Content{Descriptor: l})
		}
		return images.Image{Target: tc.Manifest(config, contents...).Descriptor}
	}

	// A tar image has the ChainID of its rootfs.diff_ids.
	tar0 := tc.Blob(ocispec.MediaTypeImageLayerGzip, []byte("tar-0")).Descriptor
	tar1 := tc.Blob(ocispec.MediaTypeImageLayerGzip, []byte("tar-1")).Descriptor
	diffIDs := []digest.Digest{digest.FromString("diff-0"), digest.FromString("diff-1")}
	tarImage := image(diffIDs, tar0, tar1)
	chainID, err := tarImage.RootFSID(ctx, tc.Store, platforms.All)
	require.NoError(t, err)
	assert.Equal(t, identity.ChainID(diffIDs), chainID)

	// The same EROFS blobs, stacked or with the base as a device, have
	// different ChainIDs.
	base := tc.Blob(images.MediaTypeErofs, []byte("base")).Descriptor
	meta := tc.Blob(images.MediaTypeErofs, []byte("meta")).Descriptor
	device := base
	device.Annotations = map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice}

	stackedImage := image(nil, base, meta)
	stacked, err := stackedImage.RootFSID(ctx, tc.Store, platforms.All)
	require.NoError(t, err)
	assert.Equal(t, identity.ChainID([]digest.Digest{base.Digest, meta.Digest}), stacked)

	composedImage := image(nil, device, meta)
	composed, err := composedImage.RootFSID(ctx, tc.Store, platforms.All)
	require.NoError(t, err)
	assert.Equal(t, identity.ChainID([]digest.Digest{images.RootFSLayerID(device, base.Digest), meta.Digest}), composed)
	assert.NotEqual(t, stacked, composed)
}
