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

	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/imagetest"
)

func TestImageRootFSSnapshot(t *testing.T) {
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

	// A tar image's snapshot has the ChainID of its rootfs.diff_ids, in any
	// snapshotter, whether or not it is unpacked.
	tar0 := tc.Blob(ocispec.MediaTypeImageLayerGzip, []byte("tar-0")).Descriptor
	tar1 := tc.Blob(ocispec.MediaTypeImageLayerGzip, []byte("tar-1")).Descriptor
	diffIDs := []digest.Digest{digest.FromString("diff-0"), digest.FromString("diff-1")}
	tarImage := image(diffIDs, tar0, tar1)
	name, err := tarImage.RootFSSnapshot(ctx, tc.Store, platforms.All, "overlayfs")
	require.NoError(t, err)
	assert.Equal(t, identity.ChainID(diffIDs).String(), name)

	// So does an image with a layer type that only an unpacker configured
	// for it selects.
	custom := tc.Blob("application/vnd.example.layer", []byte("custom")).Descriptor
	customImage := image(diffIDs, tar0, custom)
	name, err = customImage.RootFSSnapshot(ctx, tc.Store, platforms.All, "overlayfs")
	require.NoError(t, err)
	assert.Equal(t, identity.ChainID(diffIDs).String(), name)

	// Any other image's snapshot is the one its manifest references for
	// the snapshotter.
	erofsImage := image(nil, tc.Blob(images.MediaTypeErofs, []byte("erofs")).Descriptor)
	_, err = erofsImage.RootFSSnapshot(ctx, tc.Store, platforms.All, "erofs")
	assert.ErrorIs(t, err, errdefs.ErrNotFound)

	_, err = tc.Store.Update(ctx, content.Info{
		Digest: erofsImage.Target.Digest,
		Labels: map[string]string{"containerd.io/gc.ref.snapshot.erofs": "unpacked"},
	}, "labels.containerd.io/gc.ref.snapshot.erofs")
	require.NoError(t, err)
	name, err = erofsImage.RootFSSnapshot(ctx, tc.Store, platforms.All, "erofs")
	require.NoError(t, err)
	assert.Equal(t, "unpacked", name)
	_, err = erofsImage.RootFSSnapshot(ctx, tc.Store, platforms.All, "overlayfs")
	assert.ErrorIs(t, err, errdefs.ErrNotFound)
}
