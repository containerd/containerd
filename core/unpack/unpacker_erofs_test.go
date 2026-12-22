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

package unpack

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/imagetest"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/labels"
	"github.com/containerd/containerd/v2/plugins/snapshots/native"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
)

// identityApplier is a diff.Applier stub whose Apply always reports the
// descriptor's own digest as the DiffID, regardless of mounts or content.
// It never writes anything to the provided mounts; it is only used to
// isolate core/unpack's snapshot/chain bookkeeping from any real diff
// application logic.
type identityApplier struct{}

func (identityApplier) Apply(_ context.Context, desc ocispec.Descriptor, _ []mount.Mount, _ ...diff.ApplyOpt) (ocispec.Descriptor, error) {
	return ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    desc.Digest,
		Size:      desc.Size,
	}, nil
}

// testImage builds a synthetic single-manifest image with three layers -
// two ordinary layers with an unused EROFS chunk-index layer in between -
// in the given content store, and
// returns the manifest descriptor along with each component descriptor.
func testImage(tc imagetest.ContentStore) (manifestDesc, configDesc, layer0, layer1, layer2 ocispec.Descriptor) {
	layer0 = tc.Blob(images.MediaTypeErofs, []byte("layer-0-content")).Descriptor
	// A standalone chunk-index layer: its content is opaque to this test
	// (and, per the specification, to any consumer that doesn't implement
	// chunk indexes); it must not receive a snapshot.
	layer1 = tc.Blob(images.MediaTypeErofsChunkIndex, []byte("chunk-index-content")).Descriptor
	layer2 = tc.Blob(images.MediaTypeErofs, []byte("layer-2-content")).Descriptor

	configDesc = tc.JSONObject(ocispec.MediaTypeImageConfig, struct {
		ocispec.Platform
		RootFS ocispec.RootFS `json:"rootfs"`
	}{
		Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
		RootFS: ocispec.RootFS{
			Type:    "layers",
			DiffIDs: []digest.Digest{layer0.Digest, layer1.Digest, layer2.Digest},
		},
	}).Descriptor

	manifestDesc = tc.Manifest(
		imagetest.Content{Descriptor: configDesc},
		imagetest.Content{Descriptor: layer0},
		imagetest.Content{Descriptor: layer1},
		imagetest.Content{Descriptor: layer2},
	).Descriptor
	return
}

// checkSkippedChunkIndexUnpack asserts the invariants that must hold after
// unpacking testImage's three layers, regardless of whether unpack ran
// sequentially or in parallel: the skipped middle layer gets no snapshot, the
// third layer's snapshot is parented directly on the first layer's snapshot,
// and the image's manifest references the final snapshot.
func checkSkippedChunkIndexUnpack(ctx context.Context, t *testing.T, cs content.Store, sn snapshots.Snapshotter, snapshotterKey string, manifestDesc, layer0, layer1, layer2 ocispec.Descriptor) {
	t.Helper()

	names := snapshotNames(t, layer0, layer1, layer2)
	require.Empty(t, names[1])
	require.Equal(t, 2, countSnapshots(ctx, t, sn))

	info0, err := sn.Stat(ctx, names[0])
	require.NoError(t, err)
	require.Empty(t, info0.Parent)

	info2, err := sn.Stat(ctx, names[2])
	require.NoError(t, err)
	require.Equal(t, names[0], info2.Parent)

	minfo, err := cs.Info(ctx, manifestDesc.Digest)
	require.NoError(t, err)
	require.Equal(t, names[2], minfo.Labels["containerd.io/gc.ref.snapshot."+snapshotterKey])
}

func countSnapshots(ctx context.Context, t *testing.T, sn snapshots.Snapshotter) int {
	t.Helper()
	n := 0
	require.NoError(t, sn.Walk(ctx, func(context.Context, snapshots.Info) error {
		n++
		return nil
	}))
	return n
}

// TestUnpackSkipsChunkIndexLayer verifies that a standalone chunk-index layer
// without a role gets no snapshot of its own during a sequential unpack,
// while the snapshot
// committed for the next real layer is parented directly on the last real
// layer's snapshot. The skipped layer takes no part in the snapshot names,
// since containerd does not use chunk indexes.
func TestUnpackSkipsChunkIndexLayer(t *testing.T) {
	ctx := context.Background()
	tc := imagetest.NewContentStore(ctx, t)

	sn, err := native.NewSnapshotter(filepath.Join(t.TempDir(), "snapshots"))
	require.NoError(t, err)
	t.Cleanup(func() { sn.Close() })

	manifestDesc, _, layer0, layer1, layer2 := testImage(tc)

	u, err := NewUnpacker(ctx, tc.Store, WithUnpackPlatform(Platform{
		Platform:       platforms.All,
		SnapshotterKey: "native",
		Snapshotter:    sn,
		Applier:        identityApplier{},
	}))
	require.NoError(t, err)

	handler := u.Unpack(images.ChildrenHandler(tc.Store))
	require.NoError(t, images.Walk(ctx, handler, manifestDesc))

	result, err := u.Wait()
	require.NoError(t, err)
	require.Equal(t, 1, result.Unpacks)

	checkSkippedChunkIndexUnpack(ctx, t, tc.Store, sn, "native", manifestDesc, layer0, layer1, layer2)
}

// TestUnpackSkipsChunkIndexLayerParallel is TestUnpackSkipsChunkIndexLayer
// under parallel unpack (see Unpacker.supportParallel): snapshots are
// Prepared independently (without a parent) and only rebased onto their
// real parent at commit time via snapshots.WithParent. This exercises the
// parentChainID-based commit-time rebase path in core/unpack/unpacker.go,
// as opposed to the Prepare-time parent used sequentially.
func TestUnpackSkipsChunkIndexLayerParallel(t *testing.T) {
	ctx := context.Background()
	tc := imagetest.NewContentStore(ctx, t)

	sn, err := native.NewSnapshotter(filepath.Join(t.TempDir(), "snapshots"))
	require.NoError(t, err)
	t.Cleanup(func() { sn.Close() })

	manifestDesc, _, layer0, layer1, layer2 := testImage(tc)

	u, err := NewUnpacker(ctx, tc.Store,
		WithUnpackLimiter(semaphore.NewWeighted(4)),
		WithUnpackPlatform(Platform{
			Platform:                platforms.All,
			SnapshotterKey:          "native",
			Snapshotter:             sn,
			SnapshotterCapabilities: []string{snapshots.RebaseCap},
			Applier:                 identityApplier{},
		}))
	require.NoError(t, err)

	handler := u.Unpack(images.ChildrenHandler(tc.Store))
	require.NoError(t, images.Walk(ctx, handler, manifestDesc))

	result, err := u.Wait()
	require.NoError(t, err)
	require.Equal(t, 1, result.Unpacks)

	checkSkippedChunkIndexUnpack(ctx, t, tc.Store, sn, "native", manifestDesc, layer0, layer1, layer2)
}

// TestUnpackFetchesSkippedLayers verifies that a skippable layer's blob is
// still fetched, and that the unpack does not return before those fetches
// finish.
func TestUnpackFetchesSkippedLayers(t *testing.T) {
	ctx := context.Background()
	tc := imagetest.NewContentStore(ctx, t)

	sn, err := native.NewSnapshotter(filepath.Join(t.TempDir(), "snapshots"))
	require.NoError(t, err)
	t.Cleanup(func() { sn.Close() })

	layer0 := tc.Blob(images.MediaTypeErofs, []byte("layer-0-content")).Descriptor
	chunk0 := tc.Blob(images.MediaTypeErofsChunkIndex, []byte("chunk-index-0")).Descriptor
	layer1 := tc.Blob(images.MediaTypeErofs, []byte("layer-1-content")).Descriptor
	chunk1 := tc.Blob(images.MediaTypeErofsChunkIndex, []byte("chunk-index-1")).Descriptor
	layer2 := tc.Blob(images.MediaTypeErofs, []byte("layer-2-content")).Descriptor
	configDesc := tc.JSONObject(ocispec.MediaTypeImageConfig, struct {
		ocispec.Platform
		RootFS ocispec.RootFS `json:"rootfs"`
	}{
		Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
		RootFS: ocispec.RootFS{
			Type:    "layers",
			DiffIDs: []digest.Digest{layer0.Digest, chunk0.Digest, layer1.Digest, chunk1.Digest, layer2.Digest},
		},
	}).Descriptor
	manifestDesc := tc.Manifest(
		imagetest.Content{Descriptor: configDesc},
		imagetest.Content{Descriptor: layer0},
		imagetest.Content{Descriptor: chunk0},
		imagetest.Content{Descriptor: layer1},
		imagetest.Content{Descriptor: chunk1},
		imagetest.Content{Descriptor: layer2},
	).Descriptor

	var (
		mu      sync.Mutex
		fetched = map[digest.Digest]bool{}
	)
	fetch := images.HandlerFunc(func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		if desc.MediaType == images.MediaTypeErofsChunkIndex {
			// Finish after the real layers have been unpacked, so a fetch
			// that nothing waits for is canceled when the unpack returns.
			select {
			case <-time.After(50 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			mu.Lock()
			fetched[desc.Digest] = true
			mu.Unlock()
		}
		return nil, nil
	})

	u, err := NewUnpacker(ctx, tc.Store, WithUnpackPlatform(Platform{
		Platform:       platforms.All,
		SnapshotterKey: "native",
		Snapshotter:    sn,
		Applier:        identityApplier{},
	}))
	require.NoError(t, err)

	handler := u.Unpack(images.Handlers(fetch, images.ChildrenHandler(tc.Store)))
	require.NoError(t, images.Walk(ctx, handler, manifestDesc))

	result, err := u.Wait()
	require.NoError(t, err)
	require.Equal(t, 1, result.Unpacks)

	mu.Lock()
	defer mu.Unlock()
	require.True(t, fetched[chunk0.Digest], "first chunk-index layer was not fetched")
	require.True(t, fetched[chunk1.Digest], "second chunk-index layer was not fetched")
}

// recordingApplier is identityApplier, recording each applied layer and the
// first mount source it was applied to.
type recordingApplier struct {
	mu      sync.Mutex
	applied []recordedApply
}

type recordedApply struct {
	digest digest.Digest
	source string
}

func (a *recordingApplier) Apply(ctx context.Context, desc ocispec.Descriptor, mounts []mount.Mount, opts ...diff.ApplyOpt) (ocispec.Descriptor, error) {
	a.mu.Lock()
	a.applied = append(a.applied, recordedApply{desc.Digest, mounts[0].Source})
	a.mu.Unlock()
	return identityApplier{}.Apply(ctx, desc, mounts, opts...)
}

// TestUnpackComposedLayers verifies that EROFS device and overlay-data layers
// get no snapshot of their own. They are applied, in manifest order, into the
// snapshot of the layer after them, before that layer. A device layer may use
// any media type.
func TestUnpackComposedLayers(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		t.Run(fmt.Sprintf("parallel=%t", parallel), func(t *testing.T) {
			ctx := context.Background()
			tc := imagetest.NewContentStore(ctx, t)

			sn, err := native.NewSnapshotter(filepath.Join(t.TempDir(), "snapshots"))
			require.NoError(t, err)
			t.Cleanup(func() { sn.Close() })

			layers := []ocispec.Descriptor{
				withRole(tc.Blob(images.MediaTypeErofs, []byte("data")).Descriptor, images.ErofsRoleOverlayData),
				// A chunk index between the composed layers is skipped.
				tc.Blob(images.MediaTypeErofsChunkIndex, []byte("chunk-index")).Descriptor,
				withRole(tc.Blob("application/octet-stream", []byte("device")).Descriptor, images.ErofsRoleDevice),
				tc.Blob(images.MediaTypeErofs, []byte("meta")).Descriptor,
				tc.Blob(images.MediaTypeErofs, []byte("top")).Descriptor,
			}
			diffIDs := make([]digest.Digest, len(layers))
			contents := []imagetest.Content{{}}
			for i, l := range layers {
				diffIDs[i] = l.Digest
				contents = append(contents, imagetest.Content{Descriptor: l})
			}
			contents[0].Descriptor = tc.JSONObject(ocispec.MediaTypeImageConfig, struct {
				ocispec.Platform
				RootFS ocispec.RootFS `json:"rootfs"`
			}{
				Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
				RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: diffIDs},
			}).Descriptor
			manifestDesc := tc.Manifest(contents[0], contents[1:]...).Descriptor

			a := &recordingApplier{}
			platform := Platform{
				Platform:       platforms.All,
				SnapshotterKey: "native",
				Snapshotter:    sn,
				Applier:        a,
			}
			opts := []UnpackerOpt{}
			if parallel {
				platform.SnapshotterCapabilities = []string{snapshots.RebaseCap}
				opts = append(opts, WithUnpackLimiter(semaphore.NewWeighted(4)))
			}
			u, err := NewUnpacker(ctx, tc.Store, append(opts, WithUnpackPlatform(platform))...)
			require.NoError(t, err)

			handler := u.Unpack(images.ChildrenHandler(tc.Store))
			require.NoError(t, images.Walk(ctx, handler, manifestDesc))
			result, err := u.Wait()
			require.NoError(t, err)
			require.Equal(t, 1, result.Unpacks)

			names := snapshotNames(t, layers...)
			require.Equal(t, 2, countSnapshots(ctx, t, sn))
			meta, err := sn.Stat(ctx, names[3])
			require.NoError(t, err)
			require.Empty(t, meta.Parent)
			require.NotContains(t, meta.Labels, snapshots.LabelSnapshotDiffID)
			top, err := sn.Stat(ctx, names[4])
			require.NoError(t, err)
			require.Equal(t, names[3], top.Parent)
			require.NotContains(t, top.Labels, snapshots.LabelSnapshotDiffID)

			sources := map[string][]digest.Digest{}
			for _, r := range a.applied {
				sources[r.source] = append(sources[r.source], r.digest)
			}
			require.ElementsMatch(t, [][]digest.Digest{
				{layers[0].Digest, layers[2].Digest, layers[3].Digest},
				{layers[4].Digest},
			}, slices.Collect(maps.Values(sources)))

			info, err := tc.Store.Info(ctx, layers[0].Digest)
			require.NoError(t, err)
			require.Equal(t, diffIDs[0].String(), info.Labels[labels.LabelUncompressed])
			// A device does not set the uncompressed label of its blob.
			info, err = tc.Store.Info(ctx, layers[2].Digest)
			require.NoError(t, err)
			require.NotContains(t, info.Labels, labels.LabelUncompressed)
		})
	}
}

// TestUnpackComposedLayerSnapshotNames verifies that a snapshot holding a
// device layer does not have the name of a snapshot holding the same blob as
// a regular layer, whichever image is unpacked first.
func TestUnpackComposedLayerSnapshotNames(t *testing.T) {
	ctx := context.Background()
	tc := imagetest.NewContentStore(ctx, t)
	sn, err := native.NewSnapshotter(filepath.Join(t.TempDir(), "snapshots"))
	require.NoError(t, err)
	t.Cleanup(func() { sn.Close() })

	base := tc.Blob(images.MediaTypeErofs, []byte("base")).Descriptor
	meta := tc.Blob(images.MediaTypeErofs, []byte("meta")).Descriptor
	device := base
	device.Annotations = map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice}

	unpackImage := func(layers ...ocispec.Descriptor) {
		t.Helper()
		config := tc.JSONObject(ocispec.MediaTypeImageConfig, struct {
			ocispec.Platform
			RootFS ocispec.RootFS `json:"rootfs"`
		}{
			Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
			RootFS:   ocispec.RootFS{Type: "layers"},
		}).Descriptor
		var contents []imagetest.Content
		for _, l := range layers {
			contents = append(contents, imagetest.Content{Descriptor: l})
		}
		manifestDesc := tc.Manifest(imagetest.Content{Descriptor: config}, contents...).Descriptor

		u, err := NewUnpacker(ctx, tc.Store, WithUnpackPlatform(Platform{
			Platform:       platforms.All,
			SnapshotterKey: "native",
			Snapshotter:    sn,
			Applier:        identityApplier{},
		}))
		require.NoError(t, err)
		require.NoError(t, images.Walk(ctx, u.Unpack(images.ChildrenHandler(tc.Store)), manifestDesc))
		_, err = u.Wait()
		require.NoError(t, err)
	}

	unpackImage(device, meta)
	unpackImage(base, meta)

	stacked := snapshotNames(t, base, meta)
	info, err := sn.Stat(ctx, stacked[1])
	require.NoError(t, err)
	require.Equal(t, stacked[0], info.Parent, "regular image reused the composed snapshot")

	composed := snapshotNames(t, device, meta)
	info, err = sn.Stat(ctx, composed[1])
	require.NoError(t, err)
	require.Empty(t, info.Parent)
}

// TestUnpackChunkIndexDevice verifies that a chunk-index blob with the device
// role is applied as a device and takes part in the snapshot name, while the
// same blob without a role is skipped.
func TestUnpackChunkIndexDevice(t *testing.T) {
	ctx := context.Background()
	tc := imagetest.NewContentStore(ctx, t)
	sn, err := native.NewSnapshotter(filepath.Join(t.TempDir(), "snapshots"))
	require.NoError(t, err)
	t.Cleanup(func() { sn.Close() })

	lower := tc.Blob(images.MediaTypeErofs, []byte("lower")).Descriptor
	meta := tc.Blob(images.MediaTypeErofs, []byte("meta")).Descriptor
	chunkIndex := tc.Blob(images.MediaTypeErofsChunkIndex, []byte("chunk-index")).Descriptor
	device := chunkIndex
	device.Annotations = map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice}

	names := map[string]bool{}
	for _, tt := range []struct {
		name    string
		layer   ocispec.Descriptor
		applied bool
	}{
		{"device", device, true},
		{"no role", chunkIndex, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			layers := []ocispec.Descriptor{lower, tt.layer, meta}
			config := tc.JSONObject(ocispec.MediaTypeImageConfig, struct {
				ocispec.Platform
				RootFS ocispec.RootFS `json:"rootfs"`
			}{
				Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
				RootFS:   ocispec.RootFS{Type: "layers"},
			}).Descriptor
			var contents []imagetest.Content
			for _, l := range layers {
				contents = append(contents, imagetest.Content{Descriptor: l})
			}
			manifestDesc := tc.Manifest(imagetest.Content{Descriptor: config}, contents...).Descriptor

			a := &recordingApplier{}
			u, err := NewUnpacker(ctx, tc.Store, WithUnpackPlatform(Platform{
				Platform:       platforms.All,
				SnapshotterKey: "native",
				Snapshotter:    sn,
				Applier:        a,
			}))
			require.NoError(t, err)
			require.NoError(t, images.Walk(ctx, u.Unpack(images.ChildrenHandler(tc.Store)), manifestDesc))
			_, err = u.Wait()
			require.NoError(t, err)

			layerNames := snapshotNames(t, layers...)
			info, err := sn.Stat(ctx, layerNames[2])
			require.NoError(t, err)
			require.Equal(t, layerNames[0], info.Parent)
			names[layerNames[2]] = true

			// The lower layer's snapshot exists after the first image, so
			// only the layers of the top snapshot are applied.
			var applied []digest.Digest
			for _, r := range a.applied {
				if r.digest != lower.Digest {
					applied = append(applied, r.digest)
				}
			}
			if tt.applied {
				require.Equal(t, []digest.Digest{chunkIndex.Digest, meta.Digest}, applied)
			} else {
				require.Equal(t, []digest.Digest{meta.Digest}, applied)
			}
		})
	}
	require.Len(t, names, 2, "the two images share a snapshot")
}

// TestUnpackDeviceDecodingSnapshotNames verifies that two images with the same
// device blob, one stored as it is and one decompressed according to its
// media type, do not share a snapshot.
func TestUnpackDeviceDecodingSnapshotNames(t *testing.T) {
	ctx := context.Background()
	tc := imagetest.NewContentStore(ctx, t)
	sn, err := native.NewSnapshotter(filepath.Join(t.TempDir(), "snapshots"))
	require.NoError(t, err)
	t.Cleanup(func() { sn.Close() })

	meta := tc.Blob(images.MediaTypeErofs, []byte("meta")).Descriptor
	raw := tc.Blob("application/octet-stream", []byte("device")).Descriptor
	raw.Annotations = map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice}
	zstd := raw
	zstd.MediaType += "+zstd"

	applier := &recordingApplier{}
	for _, device := range []ocispec.Descriptor{raw, zstd} {
		config := tc.JSONObject(ocispec.MediaTypeImageConfig, struct {
			ocispec.Platform
			RootFS ocispec.RootFS `json:"rootfs"`
		}{
			Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
			RootFS:   ocispec.RootFS{Type: "layers"},
		}).Descriptor
		manifestDesc := tc.Manifest(imagetest.Content{Descriptor: config}, imagetest.Content{Descriptor: device}, imagetest.Content{Descriptor: meta}).Descriptor

		u, err := NewUnpacker(ctx, tc.Store, WithUnpackPlatform(Platform{
			Platform:       platforms.All,
			SnapshotterKey: "native",
			Snapshotter:    sn,
			Applier:        applier,
		}))
		require.NoError(t, err)
		require.NoError(t, images.Walk(ctx, u.Unpack(images.ChildrenHandler(tc.Store)), manifestDesc))
		_, err = u.Wait()
		require.NoError(t, err)
	}

	rawName := snapshotNames(t, raw, meta)[1]
	zstdName := snapshotNames(t, zstd, meta)[1]
	require.NotEqual(t, rawName, zstdName)
	for _, name := range []string{rawName, zstdName} {
		_, err := sn.Stat(ctx, name)
		require.NoError(t, err)
	}
	// Both devices were applied: the second image did not reuse the snapshot
	// of the first.
	devices := 0
	for _, a := range applier.applied {
		if a.digest == raw.Digest {
			devices++
		}
	}
	require.Equal(t, 2, devices)
}

// TestUnpackDeviceKeepsDiffID verifies that unpacking a device layer that is
// applied as it is stored does not set the uncompressed label of its blob. A
// gzip tar layer with the same digest keeps its DiffID.
func TestUnpackDeviceKeepsDiffID(t *testing.T) {
	ctx := context.Background()
	tc := imagetest.NewContentStore(ctx, t)
	sn, err := native.NewSnapshotter(filepath.Join(t.TempDir(), "snapshots"))
	require.NoError(t, err)
	t.Cleanup(func() { sn.Close() })

	tar := []byte("uncompressed tar")
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, err = gz.Write(tar)
	require.NoError(t, err)
	require.NoError(t, gz.Close())

	layer := tc.Blob(ocispec.MediaTypeImageLayerGzip, buf.Bytes()).Descriptor
	device := layer
	device.MediaType = "application/octet-stream"
	device.Annotations = map[string]string{images.AnnotationErofsRole: images.ErofsRoleDevice}
	meta := tc.Blob(images.MediaTypeErofs, []byte("meta")).Descriptor
	config := tc.JSONObject(ocispec.MediaTypeImageConfig, struct {
		ocispec.Platform
		RootFS ocispec.RootFS `json:"rootfs"`
	}{
		Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
		RootFS:   ocispec.RootFS{Type: "layers"},
	}).Descriptor
	manifestDesc := tc.Manifest(imagetest.Content{Descriptor: config}, imagetest.Content{Descriptor: device}, imagetest.Content{Descriptor: meta}).Descriptor

	// The applier reports the blob digest, as the EROFS differ does for a
	// device without a "+suffix".
	applier := &recordingApplier{}
	u, err := NewUnpacker(ctx, tc.Store, WithUnpackPlatform(Platform{
		Platform:       platforms.All,
		SnapshotterKey: "native",
		Snapshotter:    sn,
		Applier:        applier,
	}))
	require.NoError(t, err)
	require.NoError(t, images.Walk(ctx, u.Unpack(images.ChildrenHandler(tc.Store)), manifestDesc))
	_, err = u.Wait()
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(applier.applied, func(a recordedApply) bool { return a.digest == device.Digest }), "device was applied")

	diffID, err := images.GetDiffID(ctx, tc.Store, layer)
	require.NoError(t, err)
	require.Equal(t, digest.FromBytes(tar), diffID)
}

// decompressingApplier stands in for an applier of compressed layers: it
// reports a digest that differs from the blob digest.
type decompressingApplier struct{}

func (decompressingApplier) Apply(_ context.Context, desc ocispec.Descriptor, _ []mount.Mount, _ ...diff.ApplyOpt) (ocispec.Descriptor, error) {
	return ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: uncompressedDigest(desc)}, nil
}

func uncompressedDigest(desc ocispec.Descriptor) digest.Digest {
	return digest.FromString("uncompressed " + desc.Digest.String())
}

// TestUnpackErofsManifestsSharingConfig verifies that two manifests of the
// EROFS image layer format specification are each unpacked, and each
// reference their own snapshot, even though they share a configuration.
func TestUnpackErofsManifestsSharingConfig(t *testing.T) {
	ctx := context.Background()
	tc := imagetest.NewContentStore(ctx, t)
	sn, err := native.NewSnapshotter(filepath.Join(t.TempDir(), "snapshots"))
	require.NoError(t, err)
	t.Cleanup(func() { sn.Close() })

	config := tc.JSONObject(ocispec.MediaTypeImageConfig, ocispec.Image{
		Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
	})
	layerA := tc.Blob(images.MediaTypeErofs, []byte("a"))
	layerB := tc.Blob(images.MediaTypeErofs, []byte("b"))
	manifestA := tc.Manifest(config, layerA)
	manifestB := tc.Manifest(config, layerB)
	index := tc.Index(manifestA, manifestB)

	u, err := NewUnpacker(ctx, tc.Store, WithUnpackPlatform(Platform{
		Platform:       platforms.All,
		SnapshotterKey: "native",
		Snapshotter:    sn,
		Applier:        identityApplier{},
	}))
	require.NoError(t, err)
	require.NoError(t, images.Walk(ctx, u.Unpack(images.ChildrenHandler(tc.Store)), index.Descriptor))
	result, err := u.Wait()
	require.NoError(t, err)
	assert.Equal(t, 2, result.Unpacks)

	for _, m := range []struct{ manifest, layer imagetest.Content }{{manifestA, layerA}, {manifestB, layerB}} {
		name := snapshotNames(t, m.layer.Descriptor)[0]
		_, err := sn.Stat(ctx, name)
		require.NoError(t, err)
		info, err := tc.Store.Info(ctx, m.manifest.Descriptor.Digest)
		require.NoError(t, err)
		assert.Equal(t, name, info.Labels["containerd.io/gc.ref.snapshot.native"])
	}
	info, err := tc.Store.Info(ctx, config.Descriptor.Digest)
	require.NoError(t, err)
	assert.Empty(t, info.Labels["containerd.io/gc.ref.snapshot.native"])
}

// TestUnpackErofsLayerVerification verifies how the layers of an image of the
// EROFS image layer format specification are checked when they are applied. A
// layer without an uncompressed-digest annotation is named after its blob
// digest, which the content store checked. An annotated layer must apply to
// its annotation. The snapshots are never labeled with a DiffID.
func TestUnpackErofsLayerVerification(t *testing.T) {
	ctx := context.Background()
	tc := imagetest.NewContentStore(ctx, t)
	sn, err := native.NewSnapshotter(filepath.Join(t.TempDir(), "snapshots"))
	require.NoError(t, err)
	t.Cleanup(func() { sn.Close() })

	unpackImage := func(layer ocispec.Descriptor) error {
		config := tc.JSONObject(ocispec.MediaTypeImageConfig, ocispec.Image{
			Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
		})
		manifest := tc.Manifest(config, imagetest.Content{Descriptor: layer})
		u, err := NewUnpacker(ctx, tc.Store, WithUnpackPlatform(Platform{
			Platform:       platforms.All,
			SnapshotterKey: "native",
			Snapshotter:    sn,
			Applier:        decompressingApplier{},
		}))
		require.NoError(t, err)
		if err := images.Walk(ctx, u.Unpack(images.ChildrenHandler(tc.Store)), manifest.Descriptor); err != nil {
			return err
		}
		_, err = u.Wait()
		return err
	}

	layer := tc.Blob(images.MediaTypeErofs+"+zstd", []byte("compressed")).Descriptor
	require.NoError(t, unpackImage(layer))
	info, err := sn.Stat(ctx, snapshotNames(t, layer)[0])
	require.NoError(t, err)
	assert.NotContains(t, info.Labels, snapshots.LabelSnapshotDiffID)
	cinfo, err := tc.Store.Info(ctx, layer.Digest)
	require.NoError(t, err)
	assert.Equal(t, uncompressedDigest(layer).String(), cinfo.Labels[labels.LabelUncompressed])

	raw := tc.Blob(images.MediaTypeErofs, []byte("raw")).Descriptor
	require.NoError(t, unpackImage(raw))
	info, err = sn.Stat(ctx, snapshotNames(t, raw)[0])
	require.NoError(t, err)
	assert.NotContains(t, info.Labels, snapshots.LabelSnapshotDiffID)

	annotated := tc.Blob(images.MediaTypeErofs+"+zstd", []byte("annotated")).Descriptor
	annotated.Annotations = map[string]string{images.AnnotationErofsUncompressedDigest: uncompressedDigest(annotated).String()}
	require.NoError(t, unpackImage(annotated))
	info, err = sn.Stat(ctx, snapshotNames(t, annotated)[0])
	require.NoError(t, err)
	assert.NotContains(t, info.Labels, snapshots.LabelSnapshotDiffID)

	wrong := tc.Blob(images.MediaTypeErofs+"+zstd", []byte("wrong")).Descriptor
	wrong.Annotations = map[string]string{images.AnnotationErofsUncompressedDigest: digest.FromString("other").String()}
	assert.ErrorContains(t, unpackImage(wrong), "wrong layer id")

	// A declared uncompressed digest is checked even when it is the digest
	// of the compressed blob.
	packed := tc.Blob(images.MediaTypeErofs+"+zstd", []byte("packed")).Descriptor
	packed.Annotations = map[string]string{images.AnnotationErofsUncompressedDigest: packed.Digest.String()}
	assert.ErrorContains(t, unpackImage(packed), "wrong layer id")
	_, err = sn.Stat(ctx, snapshotNames(t, packed)[0])
	assert.True(t, errdefs.IsNotFound(err), "expected no snapshot for the rejected layer, got: %v", err)

	// A raw layer that declares its own digest as its uncompressed digest
	// holds the same content, and shares the snapshot.
	identified := raw
	identified.Annotations = map[string]string{images.AnnotationErofsUncompressedDigest: raw.Digest.String()}
	assert.Equal(t, snapshotNames(t, raw), snapshotNames(t, identified))
}

// TestUnpackErofsManifestsSharingConfigFetch verifies that the layers of
// every manifest of the EROFS image layer format specification sharing a
// config are fetched even when their snapshots exist. Two differently
// compressed copies of a layer declaring the same uncompressed digest have
// the same snapshot name but are distinct blobs.
func TestUnpackErofsManifestsSharingConfigFetch(t *testing.T) {
	ctx := context.Background()
	cs := imagetest.NewContentStore(ctx, t)

	configContent := cs.JSONObject(ocispec.MediaTypeImageConfig, ocispec.Image{
		Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
	})
	config := configContent.Descriptor
	// A compressed layer declaring its uncompressed digest, and the same
	// layer uncompressed.
	uncompressed := digest.FromString("uncompressed")
	layerA := ocispec.Descriptor{
		MediaType:   images.MediaTypeErofs + "+zstd",
		Digest:      digest.FromString("a"),
		Size:        1,
		Annotations: map[string]string{images.AnnotationErofsUncompressedDigest: uncompressed.String()},
	}
	layerB := ocispec.Descriptor{MediaType: images.MediaTypeErofs, Digest: uncompressed, Size: 1}
	require.Equal(t, snapshotNames(t, layerA), snapshotNames(t, layerB))
	// The manifests are stored, as unpack labels them; the layers are not.
	manifestA := cs.Manifest(configContent, imagetest.Content{Descriptor: layerA}).Descriptor
	manifestB := cs.Manifest(configContent, imagetest.Content{Descriptor: layerB}).Descriptor
	children := map[digest.Digest][]ocispec.Descriptor{
		manifestA.Digest: {config, layerA},
		manifestB.Digest: {config, layerB},
	}

	for _, tc := range []struct {
		name        string
		order       []ocispec.Descriptor
		wantFetched []ocispec.Descriptor
		wantUnpacks int
	}{
		{
			name:        "config after both manifests",
			order:       []ocispec.Descriptor{manifestA, manifestB, config, config},
			wantFetched: []ocispec.Descriptor{manifestA, manifestB, config, layerA, layerB},
			wantUnpacks: 2,
		},
		{
			name:        "config between the manifests",
			order:       []ocispec.Descriptor{manifestA, config, manifestB, config},
			wantFetched: []ocispec.Descriptor{manifestA, manifestB, config, layerA, layerB},
			wantUnpacks: 2,
		},
		{
			name:        "lone manifest with existing snapshots",
			order:       []ocispec.Descriptor{manifestA, config},
			wantFetched: []ocispec.Descriptor{manifestA, config},
			wantUnpacks: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			fetched := map[digest.Digest]struct{}{}
			h := images.HandlerFunc(func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
				mu.Lock()
				fetched[desc.Digest] = struct{}{}
				mu.Unlock()
				return children[desc.Digest], nil
			})

			u, err := NewUnpacker(ctx, cs.Store, WithUnpackPlatform(Platform{
				Platform:    platforms.All,
				Snapshotter: alreadyExistsSnapshotter{},
				Applier:     failApplier{t},
			}))
			require.NoError(t, err)

			wrapped := u.Unpack(h)
			for _, desc := range tc.order {
				_, err := wrapped.Handle(ctx, desc)
				require.NoError(t, err)
			}
			res, err := u.Wait()
			require.NoError(t, err)

			want := map[digest.Digest]struct{}{}
			for _, desc := range tc.wantFetched {
				want[desc.Digest] = struct{}{}
			}
			assert.Equal(t, want, fetched)
			assert.Equal(t, tc.wantUnpacks, res.Unpacks)
		})
	}
}
