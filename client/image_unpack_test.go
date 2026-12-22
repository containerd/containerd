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

package client

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/imagetest"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/unpack"
	"github.com/containerd/containerd/v2/plugins/snapshots/native"
)

// digestApplier is a diff.Applier that writes nothing and reports the blob
// digest as the diff ID.
type digestApplier struct{}

func (digestApplier) Apply(_ context.Context, desc ocispec.Descriptor, _ []mount.Mount, _ ...diff.ApplyOpt) (ocispec.Descriptor, error) {
	return ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: desc.Digest, Size: desc.Size}, nil
}

// TestUnpackManifest verifies that an image that does not use the legacy
// ChainID is unpacked by core/unpack, which records its snapshot on the
// manifest, where images.Image.RootFSSnapshot finds it.
func TestUnpackManifest(t *testing.T) {
	ctx := context.Background()
	tc := imagetest.NewContentStore(ctx, t)
	sn, err := native.NewSnapshotter(filepath.Join(t.TempDir(), "snapshots"))
	require.NoError(t, err)
	t.Cleanup(func() { sn.Close() })

	device := tc.Blob("application/octet-stream", []byte("device")).Descriptor
	device.Annotations = map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice}
	config := tc.JSONObject(ocispec.MediaTypeImageConfig, ocispec.Image{
		Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
	})
	manifest := tc.Manifest(config,
		imagetest.Content{Descriptor: device},
		tc.Blob(images.MediaTypeErofs, []byte("meta")),
		tc.Blob(images.MediaTypeErofsChunkIndex, []byte("chunk-index")),
		tc.Blob(images.MediaTypeErofs, []byte("top")),
	)
	img := images.Image{Name: "test", Target: manifest.Descriptor}

	_, err = img.RootFSSnapshot(ctx, tc.Store, platforms.All, "native")
	require.ErrorIs(t, err, errdefs.ErrNotFound)

	require.NoError(t, unpackManifest(ctx, tc.Store, manifest.Descriptor, unpack.Platform{
		Platform:       platforms.All,
		SnapshotterKey: "native",
		Snapshotter:    sn,
		Applier:        digestApplier{},
	}, UnpackConfig{}))

	name, err := img.RootFSSnapshot(ctx, tc.Store, platforms.All, "native")
	require.NoError(t, err)
	top, err := sn.Stat(ctx, name)
	require.NoError(t, err)
	base, err := sn.Stat(ctx, top.Parent)
	require.NoError(t, err)
	assert.Empty(t, base.Parent)
	assert.NotContains(t, base.Labels, snapshots.LabelSnapshotDiffID)
}
