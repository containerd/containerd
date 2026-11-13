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
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/rootfs"
	"github.com/containerd/containerd/v2/plugins/snapshots/native"
)

// digestApplier is a diff.Applier that writes nothing and reports the blob
// digest as the diff ID.
type digestApplier struct{}

func (digestApplier) Apply(_ context.Context, desc ocispec.Descriptor, _ []mount.Mount, _ ...diff.ApplyOpt) (ocispec.Descriptor, error) {
	return ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: desc.Digest, Size: desc.Size}, nil
}

// TestApplyLayersSkipsChunkIndex verifies that a chunk-index layer gets no
// snapshot, that the next layer is parented on the last layer with one, and
// that the skipped layer is still part of the ChainID.
func TestApplyLayersSkipsChunkIndex(t *testing.T) {
	ctx := context.Background()
	sn, err := native.NewSnapshotter(filepath.Join(t.TempDir(), "snapshots"))
	require.NoError(t, err)
	t.Cleanup(func() { sn.Close() })

	layer := func(mediaType, name string) rootfs.Layer {
		d := digest.FromString(name)
		return rootfs.Layer{
			Diff: ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: d},
			Blob: ocispec.Descriptor{MediaType: mediaType, Digest: d},
		}
	}
	layers := []rootfs.Layer{
		layer(images.MediaTypeErofs, "layer-0"),
		layer(images.MediaTypeErofsChunkIndex, "chunk-index"),
		layer(images.MediaTypeErofs, "layer-1"),
		layer(images.MediaTypeErofs, "layer-2"),
	}
	diffIDs := make([]digest.Digest, len(layers))
	for i, l := range layers {
		diffIDs[i] = l.Diff.Digest
	}
	chainIDs := identity.ChainIDs(append([]digest.Digest(nil), diffIDs...))

	var unpacked []digest.Digest
	record := func(l rootfs.Layer) error {
		unpacked = append(unpacked, l.Diff.Digest)
		return nil
	}

	chain, err := applyLayers(ctx, layers, sn, digestApplier{}, nil, nil, record)
	require.NoError(t, err)
	assert.Equal(t, diffIDs, chain)
	assert.Equal(t, []digest.Digest{diffIDs[0], diffIDs[2], diffIDs[3]}, unpacked)

	_, err = sn.Stat(ctx, chainIDs[1].String())
	assert.True(t, errdefs.IsNotFound(err), "chunk-index layer has a snapshot: %v", err)
	for i, parent := range map[int]string{0: "", 2: chainIDs[0].String(), 3: chainIDs[2].String()} {
		info, err := sn.Stat(ctx, chainIDs[i].String())
		require.NoError(t, err, "layer %d", i)
		assert.Equal(t, parent, info.Parent, "parent of layer %d", i)
	}

	// Applying again finds every snapshot in place.
	unpacked = nil
	_, err = applyLayers(ctx, layers, sn, digestApplier{}, nil, nil, record)
	require.NoError(t, err)
	assert.Empty(t, unpacked)

	_, err = applyLayers(ctx, layers, staleSnapshotStat{sn, chainIDs[2].String()}, digestApplier{}, nil, nil, record)
	require.NoError(t, err)
	assert.Empty(t, unpacked)
	require.NoError(t, sn.Walk(ctx, func(_ context.Context, info snapshots.Info) error {
		assert.Equal(t, snapshots.KindCommitted, info.Kind, info.Name)
		return nil
	}))
}

// staleSnapshotStat simulates another unpack committing name after our existence check.
type staleSnapshotStat struct {
	snapshots.Snapshotter
	name string
}

func (s staleSnapshotStat) Stat(ctx context.Context, name string) (snapshots.Info, error) {
	if name == s.name {
		return snapshots.Info{}, errdefs.ErrNotFound
	}
	return s.Snapshotter.Stat(ctx, name)
}

// recordingApplier is digestApplier, recording the applied blobs by the first
// mount source.
type recordingApplier struct {
	applied map[string][]digest.Digest
}

func (a recordingApplier) Apply(ctx context.Context, desc ocispec.Descriptor, mounts []mount.Mount, opts ...diff.ApplyOpt) (ocispec.Descriptor, error) {
	a.applied[mounts[0].Source] = append(a.applied[mounts[0].Source], desc.Digest)
	return digestApplier{}.Apply(ctx, desc, mounts, opts...)
}

// TestApplyLayersComposesRoleLayers verifies that EROFS device and
// overlay-data layers get no snapshot of their own and are applied into the
// snapshot of the layer after them, before it.
func TestApplyLayersComposesRoleLayers(t *testing.T) {
	ctx := context.Background()
	sn, err := native.NewSnapshotter(filepath.Join(t.TempDir(), "snapshots"))
	require.NoError(t, err)
	t.Cleanup(func() { sn.Close() })

	layer := func(mediaType, role, name string) rootfs.Layer {
		d := digest.FromString(name)
		l := rootfs.Layer{
			Diff: ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: d},
			Blob: ocispec.Descriptor{MediaType: mediaType, Digest: d},
		}
		if role != "" {
			l.Blob.Annotations = map[string]string{images.AnnotationErofsRole: role}
		}
		return l
	}
	layers := []rootfs.Layer{
		layer(images.MediaTypeErofs, "", "base"),
		layer(images.MediaTypeErofs, images.ErofsRoleOverlayData, "data"),
		layer("application/octet-stream", images.ErofsRoleDevice, "device"),
		layer(images.MediaTypeErofs, "", "meta"),
	}
	diffIDs := make([]digest.Digest, len(layers))
	ids := make([]digest.Digest, len(layers))
	for i, l := range layers {
		diffIDs[i] = l.Diff.Digest
		ids[i] = images.RootFSLayerID(l.Blob, l.Diff.Digest)
	}
	chainIDs := identity.ChainIDs(append([]digest.Digest(nil), ids...))

	var unpacked []digest.Digest
	record := func(l rootfs.Layer) error {
		unpacked = append(unpacked, l.Diff.Digest)
		return nil
	}

	// A composed layer whose content does not match its DiffID fails the
	// layer it is composed into.
	bad := append([]rootfs.Layer(nil), layers...)
	bad[2].Diff.Digest = digest.FromString("other")
	_, err = applyLayers(ctx, bad, sn, digestApplier{}, nil, nil, record)
	require.ErrorContains(t, err, "wrong diff id")
	require.NoError(t, sn.Walk(ctx, func(_ context.Context, info snapshots.Info) error {
		assert.Equal(t, snapshots.KindCommitted, info.Kind, info.Name)
		return nil
	}))
	unpacked = nil

	a := recordingApplier{applied: map[string][]digest.Digest{}}
	chain, err := applyLayers(ctx, layers, sn, a, nil, nil, record)
	require.NoError(t, err)
	assert.Equal(t, ids, chain)
	assert.Equal(t, diffIDs[1:], unpacked, "base was already applied by the failed attempt")
	assert.ElementsMatch(t, [][]digest.Digest{diffIDs[1:]}, slices.Collect(maps.Values(a.applied)))

	for _, i := range []int{1, 2} {
		_, err = sn.Stat(ctx, chainIDs[i].String())
		assert.True(t, errdefs.IsNotFound(err), "layer %d has a snapshot: %v", i, err)
	}
	info, err := sn.Stat(ctx, chainIDs[3].String())
	require.NoError(t, err)
	assert.Equal(t, chainIDs[0].String(), info.Parent)
}
