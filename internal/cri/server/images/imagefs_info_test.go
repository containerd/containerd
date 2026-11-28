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
	"context"
	"testing"

	snapshot "github.com/containerd/containerd/v2/core/snapshots"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	snapshotstore "github.com/containerd/containerd/v2/internal/cri/store/snapshot"
)

func TestImageFsInfo(t *testing.T) {
	c, g := newTestCRIService()
	snapshots := []snapshotstore.Snapshot{
		{
			Key: snapshotstore.Key{
				Key:         "key1",
				Snapshotter: "overlayfs",
			},
			Kind:      snapshot.KindActive,
			Size:      10,
			Inodes:    100,
			Timestamp: 234567,
		},
		{
			Key: snapshotstore.Key{
				Key:         "key2",
				Snapshotter: "overlayfs",
			},
			Kind:      snapshot.KindCommitted,
			Size:      20,
			Inodes:    200,
			Timestamp: 123456,
		},
		{
			Key: snapshotstore.Key{
				Key:         "key3",
				Snapshotter: "overlayfs",
			},
			Kind:      snapshot.KindView,
			Size:      0,
			Inodes:    0,
			Timestamp: 345678,
		},
	}
	expected := &runtime.FilesystemUsage{
		Timestamp:  123456,
		FsId:       &runtime.FilesystemIdentifier{Mountpoint: testImageFSPath},
		UsedBytes:  &runtime.UInt64Value{Value: 30},
		InodesUsed: &runtime.UInt64Value{Value: 300},
	}
	for _, sn := range snapshots {
		c.snapshotStore.Add(sn)
	}
	resp, err := g.ImageFsInfo(context.Background(), &runtime.ImageFsInfoRequest{})
	require.NoError(t, err)
	stats := resp.GetImageFilesystems()
	// stats[0] is for default snapshotter, stats[1] is for `overlayfs`
	assert.Len(t, stats, 2)
	assert.Equal(t, expected, stats[1])
}

func TestImageFsInfoWithSnapshotterCacheUsage(t *testing.T) {
	c, g := newTestCRIService()
	c.imageFSPaths["lazy"] = "/test/image/fs/lazy"
	c.snapshotStore.Add(snapshotstore.Snapshot{
		Key: snapshotstore.Key{
			Key:         "key1",
			Snapshotter: "overlayfs",
		},
		Kind:      snapshot.KindCommitted,
		Size:      30,
		Inodes:    300,
		Timestamp: 123456,
	})
	c.snapshotStore.Add(snapshotstore.Snapshot{
		Key: snapshotstore.Key{
			Key:         "key2",
			Snapshotter: "lazy",
		},
		Kind:      snapshot.KindCommitted,
		Size:      5,
		Inodes:    50,
		Timestamp: 234567,
	})
	// The lazy snapshotter keeps 4096 bytes of cache outside its snapshots.
	c.snapshotStore.SetCacheUsage("lazy", snapshotstore.CacheUsage{
		Size:      4096,
		Inodes:    7,
		Timestamp: 345678,
	})

	resp, err := g.ImageFsInfo(context.Background(), &runtime.ImageFsInfoRequest{})
	require.NoError(t, err)
	byMountpoint := map[string]*runtime.FilesystemUsage{}
	for _, fs := range resp.GetImageFilesystems() {
		byMountpoint[fs.GetFsId().GetMountpoint()] = fs
	}

	// Snapshotters without cache usage are unchanged.
	require.Contains(t, byMountpoint, testImageFSPath)
	assert.Equal(t, uint64(30), byMountpoint[testImageFSPath].GetUsedBytes().GetValue())
	assert.Equal(t, uint64(300), byMountpoint[testImageFSPath].GetInodesUsed().GetValue())

	// The cache is added to the entry of the snapshotter that holds it, with
	// the older snapshot timestamp kept.
	require.Contains(t, byMountpoint, "/test/image/fs/lazy")
	lazy := byMountpoint["/test/image/fs/lazy"]
	assert.Equal(t, uint64(5+4096), lazy.GetUsedBytes().GetValue())
	assert.Equal(t, uint64(50+7), lazy.GetInodesUsed().GetValue())
	assert.Equal(t, int64(234567), lazy.GetTimestamp())

	// A cache reading retained from an earlier sync (the last call failed)
	// is older than the snapshots: the entry must carry its timestamp.
	c.snapshotStore.SetCacheUsage("lazy", snapshotstore.CacheUsage{
		Size:      4096,
		Inodes:    7,
		Timestamp: 111111,
	})
	resp, err = g.ImageFsInfo(context.Background(), &runtime.ImageFsInfoRequest{})
	require.NoError(t, err)
	for _, fs := range resp.GetImageFilesystems() {
		if fs.GetFsId().GetMountpoint() == "/test/image/fs/lazy" {
			assert.Equal(t, int64(111111), fs.GetTimestamp())
			assert.Equal(t, uint64(5+4096), fs.GetUsedBytes().GetValue())
		}
	}
}

func TestImageFsInfoCacheUsageWithoutSnapshots(t *testing.T) {
	c, g := newTestCRIService()
	c.imageFSPaths["lazy"] = "/test/image/fs/lazy"
	// No snapshot of the lazy snapshotter is left, but its cache is still on
	// disk: it must still be reported.
	c.snapshotStore.SetCacheUsage("lazy", snapshotstore.CacheUsage{
		Size:      4096,
		Inodes:    7,
		Timestamp: 345678,
	})

	resp, err := g.ImageFsInfo(context.Background(), &runtime.ImageFsInfoRequest{})
	require.NoError(t, err)
	var lazy *runtime.FilesystemUsage
	for _, fs := range resp.GetImageFilesystems() {
		if fs.GetFsId().GetMountpoint() == "/test/image/fs/lazy" {
			lazy = fs
		}
	}
	require.NotNil(t, lazy)
	assert.Equal(t, uint64(4096), lazy.GetUsedBytes().GetValue())
	assert.Equal(t, uint64(7), lazy.GetInodesUsed().GetValue())
	assert.Equal(t, int64(345678), lazy.GetTimestamp())
}
