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

package image

import (
	"context"
	"testing"

	"github.com/containerd/platforms"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/imagetest"
)

// TestID verifies that an image that uses the EROFS image layer format
// specification is identified by the selected platform's manifest, and any
// other image by its configuration.
func TestID(t *testing.T) {
	ctx := context.Background()
	tc := imagetest.NewContentStore(ctx, t)

	config := func(arch string) imagetest.Content {
		return tc.JSONObject(ocispec.MediaTypeImageConfig, ocispec.Image{
			Platform: ocispec.Platform{OS: "linux", Architecture: arch},
		})
	}
	index := func(manifests ...imagetest.Content) images.Image {
		var idx ocispec.Index
		for _, m := range manifests {
			idx.Manifests = append(idx.Manifests, m.Descriptor)
		}
		return images.Image{Target: tc.JSONObject(ocispec.MediaTypeImageIndex, idx).Descriptor}
	}
	withPlatform := func(m imagetest.Content, arch string) imagetest.Content {
		m.Descriptor.Platform = &ocispec.Platform{OS: "linux", Architecture: arch}
		return m
	}
	amd64 := platforms.Only(ocispec.Platform{OS: "linux", Architecture: "amd64"})
	arm64 := platforms.Only(ocispec.Platform{OS: "linux", Architecture: "arm64"})

	tar := tc.Blob(ocispec.MediaTypeImageLayerGzip, []byte("tar"))
	tarAMD64, tarARM64 := config("amd64"), config("arm64")
	tarImage := index(
		withPlatform(tc.Manifest(tarAMD64, tar), "amd64"),
		withPlatform(tc.Manifest(tarARM64, tar), "arm64"),
	)
	for _, c := range []struct {
		platform platforms.MatchComparer
		want     imagetest.Content
	}{{amd64, tarAMD64}, {arm64, tarARM64}} {
		id, err := ID(ctx, tc.Store, tarImage, c.platform)
		require.NoError(t, err)
		assert.Equal(t, c.want.Descriptor.Digest.String(), id)
	}

	erofs := tc.Blob(images.MediaTypeErofs, []byte("erofs"))
	specAMD64 := withPlatform(tc.Manifest(config("amd64"), erofs), "amd64")
	specARM64 := withPlatform(tc.Manifest(config("arm64"), erofs), "arm64")
	spec := index(specAMD64, specARM64)
	for _, c := range []struct {
		platform platforms.MatchComparer
		want     imagetest.Content
	}{{amd64, specAMD64}, {arm64, specARM64}} {
		id, err := ID(ctx, tc.Store, spec, c.platform)
		require.NoError(t, err)
		assert.Equal(t, c.want.Descriptor.Digest.String(), id)
	}

	// Two images of the specification that share a configuration have
	// different IDs.
	other := tc.Manifest(config("amd64"), tc.Blob(images.MediaTypeErofs, []byte("other")))
	id, err := ID(ctx, tc.Store, images.Image{Target: other.Descriptor}, amd64)
	require.NoError(t, err)
	assert.Equal(t, other.Descriptor.Digest.String(), id)
	assert.NotEqual(t, specAMD64.Descriptor.Digest.String(), id)
}
