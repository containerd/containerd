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

package erofs

// White-box unit tests for the mounts of layers stored with overlay-data
// layers (see the EROFS image layer format specification,
// https://github.com/erofs/erofs-image-spec). Like
// mount_spec_test.go, they run without root or EROFS kernel support.

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
	"github.com/containerd/containerd/v2/internal/dmverity"
	"github.com/containerd/containerd/v2/internal/erofsutils"
)

// writeData creates n overlay-data layers in snapshot id and returns their
// paths in manifest order.
func writeData(t *testing.T, root, id string, n int) []string {
	t.Helper()
	dir := filepath.Join(root, "snapshots", id)
	var paths []string
	for i := range n {
		p := erofsutils.DataPath(dir, i)
		require.NoError(t, os.WriteFile(p, []byte("x"), 0644))
		paths = append(paths, p)
	}
	return paths
}

// TestMountsOverlayData verifies that the overlay-data layers stored with a
// layer are mounted, each with its own data devices, as data-only lowers after
// the regular lowers, top to bottom, with metacopy enabled. A view of a single
// such layer needs the overlay mount too.
func TestMountsOverlayData(t *testing.T) {
	s, root := snapshotterForMountTest(t)
	metaBlob, devices := writeLayer(t, root, "meta", 1)
	data := writeData(t, root, "meta", 2)
	dataDevice := erofsutils.DataDevicePath(filepath.Join(root, "snapshots", "meta"), 0, 0)
	require.NoError(t, os.WriteFile(dataDevice, []byte("x"), 0644))

	snap := storage.Snapshot{Kind: snapshots.KindView, ID: "view", ParentIDs: []string{"meta"}}
	mounts, err := s.mounts(snap, snapshots.Info{}, make([]snapshots.Info, 1))
	require.NoError(t, err)
	require.Len(t, mounts, 4)
	assert.Equal(t, metaBlob, mounts[0].Source)
	assert.Equal(t, []string{"ro", "loop", "device=" + devices[0]}, mounts[0].Options)
	assert.Equal(t, data[1], mounts[1].Source)
	assert.Equal(t, []string{"ro", "loop"}, mounts[1].Options)
	assert.Equal(t, data[0], mounts[2].Source)
	assert.Equal(t, "erofs", mounts[2].Type)
	assert.Equal(t, []string{"ro", "loop", "device=" + dataDevice}, mounts[2].Options)
	assert.Contains(t, mounts[3].Options, "lowerdir={{ mount 0 }}::{{ mount 1 }}::{{ mount 2 }}")
	assert.Contains(t, mounts[3].Options, "metacopy=on")

	topBlob, _ := writeLayer(t, root, "top", 0)
	snap = storage.Snapshot{Kind: snapshots.KindView, ID: "view", ParentIDs: []string{"top", "meta"}}
	mounts, err = s.mounts(snap, snapshots.Info{}, make([]snapshots.Info, 2))
	require.NoError(t, err)
	require.Len(t, mounts, 5)
	assert.Equal(t, topBlob, mounts[0].Source)
	assert.Equal(t, metaBlob, mounts[1].Source)
	assert.Equal(t, data[1], mounts[2].Source)
	assert.Equal(t, data[0], mounts[3].Source)
	assert.Contains(t, mounts[4].Options, "lowerdir={{ overlay 0 1 }}::{{ mount 2 }}::{{ mount 3 }}")
}

// TestMountsOverlayDataWithoutParents verifies that an active snapshot without
// parents, whose layer and overlay-data layers have been applied, mounts the
// overlay-data layers as data-only lowers of the layer, read-only.
func TestMountsOverlayDataWithoutParents(t *testing.T) {
	s, root := snapshotterForMountTest(t)
	metaBlob, _ := writeLayer(t, root, "active", 0)
	data := writeData(t, root, "active", 1)

	snap := storage.Snapshot{Kind: snapshots.KindActive, ID: "active"}
	mounts, err := s.mounts(snap, snapshots.Info{}, nil)
	require.NoError(t, err)
	require.Len(t, mounts, 3)
	assert.Equal(t, metaBlob, mounts[0].Source)
	assert.Equal(t, data[0], mounts[1].Source)
	assert.Equal(t, "format/mkdir/overlay", mounts[2].Type)
	assert.Contains(t, mounts[2].Options, "lowerdir={{ mount 0 }}::{{ mount 1 }}")
	assert.Contains(t, mounts[2].Options, "metacopy=on")
	for _, o := range mounts[2].Options {
		assert.NotContains(t, o, "upperdir=")
	}
}

// TestMountsOverlayDataMetacopyConflict verifies that a layer with overlay-data
// layers is refused when a configured overlayfs option conflicts with the
// metacopy=on its data-only lowers need, and mounted otherwise.
func TestMountsOverlayDataMetacopyConflict(t *testing.T) {
	s, root := snapshotterForMountTest(t)
	writeLayer(t, root, "meta", 0)
	writeData(t, root, "meta", 1)
	snap := storage.Snapshot{Kind: snapshots.KindView, ID: "view", ParentIDs: []string{"meta"}}

	for _, opts := range [][]string{
		{"redirect_dir=off"},
		{"redirect_dir=follow"},
		{"index=off,nfs_export=on"},
		{"metacopy=off"},
		{"userxattr"},
	} {
		s.ovlOptions = opts
		_, err := s.mounts(snap, snapshots.Info{}, make([]snapshots.Info, 1))
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition, "options %q", opts)
	}

	for _, opts := range [][]string{nil, {"index=off"}, {"redirect_dir=on", "nfs_export=off"}} {
		s.ovlOptions = opts
		mounts, err := s.mounts(snap, snapshots.Info{}, make([]snapshots.Info, 1))
		require.NoError(t, err, "options %q", opts)
		assert.Contains(t, mounts[len(mounts)-1].Options, "metacopy=on")
	}
}

// TestMountsOverlayDataDmverity verifies that an overlay-data layer and its
// data devices get the dm-verity policy of any other layer blob.
func TestMountsOverlayDataDmverity(t *testing.T) {
	s, root := snapshotterForMountTest(t)
	s.dmverityMode = "auto"
	writeLayer(t, root, "meta", 0)
	data := writeData(t, root, "meta", 1)
	require.NoError(t, os.WriteFile(dmverity.MetadataPath(data[0]), []byte("{}"), 0644))
	device := erofsutils.DataDevicePath(filepath.Join(root, "snapshots", "meta"), 0, 0)
	require.NoError(t, os.WriteFile(device, []byte("x"), 0644))
	require.NoError(t, os.WriteFile(dmverity.MetadataPath(device), []byte("{}"), 0644))

	snap := storage.Snapshot{Kind: snapshots.KindView, ID: "view", ParentIDs: []string{"meta"}}
	mounts, err := s.mounts(snap, snapshots.Info{}, make([]snapshots.Info, 1))
	require.NoError(t, err)
	require.Len(t, mounts, 3)
	assert.Equal(t, []string{
		"ro", "loop",
		dmverity.MountOption + dmverity.MetadataPath(data[0]),
		"device=" + device,
		dmverity.DeviceMountOption + "0=" + dmverity.MetadataPath(device),
	}, mounts[1].Options)
}

// TestMountsOverlayDataBlockMode verifies the data-only lowers follow the
// writable block image and the regular lowers in block mode.
func TestMountsOverlayDataBlockMode(t *testing.T) {
	s, root := snapshotterForMountTest(t)
	s.blockMode = true
	s.defaultWritable = 1 << 20
	writeLayer(t, root, "meta", 0)
	data := writeData(t, root, "meta", 1)
	writeLayer(t, root, "base", 0)

	snap := storage.Snapshot{Kind: snapshots.KindActive, ID: "active", ParentIDs: []string{"meta", "base"}}
	mounts, err := s.mounts(snap, snapshots.Info{}, make([]snapshots.Info, 2))
	require.NoError(t, err)
	require.Len(t, mounts, 5)
	assert.Equal(t, "mkfs/ext4", mounts[0].Type)
	assert.Equal(t, data[0], mounts[3].Source)
	assert.Contains(t, mounts[4].Options, "lowerdir={{ overlay 1 2 }}::{{ mount 3 }}")
}

// TestMountsMergedFsmetaSkippedForOverlayData verifies that a merged fsmeta is
// not used when a layer it covers is stored with overlay-data layers.
func TestMountsMergedFsmetaSkippedForOverlayData(t *testing.T) {
	s, root := snapshotterForMountTest(t)
	metaBlob, _ := writeLayer(t, root, "meta", 0)
	data := writeData(t, root, "meta", 1)
	writeLayer(t, root, "base", 0)
	require.NoError(t, os.WriteFile(s.fsMetaPath("meta"), []byte("merged"), 0644))

	snap := storage.Snapshot{Kind: snapshots.KindView, ID: "view", ParentIDs: []string{"meta", "base"}}
	mounts, err := s.mounts(snap, snapshots.Info{}, make([]snapshots.Info, 2))
	require.NoError(t, err)
	require.Len(t, mounts, 4)
	assert.Equal(t, metaBlob, mounts[0].Source)
	assert.Equal(t, data[0], mounts[2].Source)
}

// TestLookupCacheNeedsDiffID verifies that the layer content cache, which is
// keyed by DiffID, is only used for a layer labeled with one. A layer of an
// image that uses the EROFS image layer format specification has no DiffID
// label.
func TestLookupCacheNeedsDiffID(t *testing.T) {
	cacheDir := t.TempDir()
	s := &snapshotter{root: t.TempDir(), layerContentCaches: []string{cacheDir}}
	diffID := digest.FromString("layer")
	blob := erofsutils.CacheBlobPath(cacheDir, diffID)
	require.NoError(t, os.MkdirAll(filepath.Dir(blob), 0755))
	require.NoError(t, os.WriteFile(blob, []byte("x"), 0644))

	labels := map[string]string{
		snapshots.LabelSnapshotRef:    "target",
		snapshots.LabelSnapshotDiffID: diffID.String(),
	}
	assert.Equal(t, blob, s.lookupCache(context.Background(), snapshots.WithLabels(labels)))

	delete(labels, snapshots.LabelSnapshotDiffID)
	assert.Empty(t, s.lookupCache(context.Background(), snapshots.WithLabels(labels)))
}
