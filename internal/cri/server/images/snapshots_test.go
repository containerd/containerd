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
	"errors"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/mount"
	snapshot "github.com/containerd/containerd/v2/core/snapshots"
	snapshotstore "github.com/containerd/containerd/v2/internal/cri/store/snapshot"
)

// fakeSnapshotter is a minimal snapshotter for the syncer tests. It holds a
// fixed set of committed snapshots with fixed usage. When walkErr is set,
// Walk fails with it.
type fakeSnapshotter struct {
	snapshots map[string]snapshot.Usage
	walkErr   error
}

func (f *fakeSnapshotter) Stat(ctx context.Context, key string) (snapshot.Info, error) {
	if _, ok := f.snapshots[key]; !ok {
		return snapshot.Info{}, errdefs.ErrNotFound
	}
	return snapshot.Info{Name: key, Kind: snapshot.KindCommitted}, nil
}

func (f *fakeSnapshotter) Update(ctx context.Context, info snapshot.Info, fieldpaths ...string) (snapshot.Info, error) {
	return snapshot.Info{}, errdefs.ErrNotImplemented
}

func (f *fakeSnapshotter) Usage(ctx context.Context, key string) (snapshot.Usage, error) {
	u, ok := f.snapshots[key]
	if !ok {
		return snapshot.Usage{}, errdefs.ErrNotFound
	}
	return u, nil
}

func (f *fakeSnapshotter) Mounts(ctx context.Context, key string) ([]mount.Mount, error) {
	return nil, errdefs.ErrNotImplemented
}

func (f *fakeSnapshotter) Prepare(ctx context.Context, key, parent string, opts ...snapshot.Opt) ([]mount.Mount, error) {
	return nil, errdefs.ErrNotImplemented
}

func (f *fakeSnapshotter) View(ctx context.Context, key, parent string, opts ...snapshot.Opt) ([]mount.Mount, error) {
	return nil, errdefs.ErrNotImplemented
}

func (f *fakeSnapshotter) Commit(ctx context.Context, name, key string, opts ...snapshot.Opt) error {
	return errdefs.ErrNotImplemented
}

func (f *fakeSnapshotter) Remove(ctx context.Context, key string) error {
	return errdefs.ErrNotImplemented
}

func (f *fakeSnapshotter) Walk(ctx context.Context, fn snapshot.WalkFunc, filters ...string) error {
	if f.walkErr != nil {
		return f.walkErr
	}
	for key := range f.snapshots {
		if err := fn(ctx, snapshot.Info{Name: key, Kind: snapshot.KindCommitted}); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeSnapshotter) Close() error {
	return nil
}

// fakeCacheSnapshotter is a fakeSnapshotter that also reports cache usage.
type fakeCacheSnapshotter struct {
	fakeSnapshotter
	cacheUsage snapshot.Usage
	cacheErr   error
	calls      int
}

func (f *fakeCacheSnapshotter) CacheUsage(ctx context.Context) (snapshot.Usage, error) {
	f.calls++
	if f.cacheErr != nil {
		return snapshot.Usage{}, f.cacheErr
	}
	return f.cacheUsage, nil
}

func TestSnapshotsSyncerCacheUsage(t *testing.T) {
	plain := &fakeSnapshotter{snapshots: map[string]snapshot.Usage{
		"plain-1": {Size: 10, Inodes: 1},
	}}
	cached := &fakeCacheSnapshotter{
		fakeSnapshotter: fakeSnapshotter{snapshots: map[string]snapshot.Usage{
			"cached-1": {Size: 20, Inodes: 2},
		}},
		cacheUsage: snapshot.Usage{Size: 4096, Inodes: 7},
	}
	snapshotters := map[string]snapshot.Snapshotter{
		"overlayfs": plain,
		"lazy":      cached,
	}

	t.Run("enabled", func(t *testing.T) {
		store := snapshotstore.NewStore()
		syncer := newSnapshotsSyncer(store, snapshotters, 10*time.Second, true)
		before := time.Now().UnixNano()
		require.NoError(t, syncer.sync())

		// Snapshot stats are unchanged by the feature.
		sn, err := store.Get(snapshotstore.Key{Key: "cached-1", Snapshotter: "lazy"})
		require.NoError(t, err)
		assert.Equal(t, uint64(20), sn.Size)

		usages := store.ListCacheUsage()
		require.Len(t, usages, 1)
		cu, ok := usages["lazy"]
		require.True(t, ok, "cache usage should be recorded for the snapshotter that reports it")
		assert.Equal(t, uint64(4096), cu.Size)
		assert.Equal(t, uint64(7), cu.Inodes)
		assert.GreaterOrEqual(t, cu.Timestamp, before)
		assert.Equal(t, 1, cached.calls)

		// A transient error keeps the previous value.
		cached.cacheErr = errors.New("cache directory busy")
		require.NoError(t, syncer.sync())
		usages = store.ListCacheUsage()
		require.Len(t, usages, 1)
		assert.Equal(t, uint64(4096), usages["lazy"].Size)

		// A snapshotter that stops reporting is dropped.
		cached.cacheErr = errdefs.ErrNotImplemented
		require.NoError(t, syncer.sync())
		assert.Empty(t, store.ListCacheUsage())
		cached.cacheErr = nil
	})

	t.Run("disabled", func(t *testing.T) {
		store := snapshotstore.NewStore()
		// A stale value, for example from a config reload, is removed.
		store.SetCacheUsage("lazy", snapshotstore.CacheUsage{Size: 1})
		syncer := newSnapshotsSyncer(store, snapshotters, 10*time.Second, false)
		calls := cached.calls
		require.NoError(t, syncer.sync())
		assert.Empty(t, store.ListCacheUsage())
		assert.Equal(t, calls, cached.calls, "CacheUsage should not be called when disabled")

		// Snapshot stats are still collected.
		sn, err := store.Get(snapshotstore.Key{Key: "plain-1", Snapshotter: "overlayfs"})
		require.NoError(t, err)
		assert.Equal(t, uint64(10), sn.Size)
	})
}

// waitForClockTick returns once time.Now() has moved past every timestamp
// written so far. The syncer treats an entry as stale when its timestamp is
// older than the start of the current sync, so two syncs within one tick of
// a coarse clock, as on Windows, would otherwise look like a single one.
func waitForClockTick() {
	last := time.Now().UnixNano()
	for time.Now().UnixNano() <= last {
		time.Sleep(time.Millisecond)
	}
}

func TestSnapshotsSyncerIsolatesSnapshotterFailures(t *testing.T) {
	healthy := &fakeSnapshotter{snapshots: map[string]snapshot.Usage{
		"healthy-1": {Size: 10, Inodes: 1},
		"healthy-2": {Size: 20, Inodes: 2},
	}}
	broken := &fakeSnapshotter{snapshots: map[string]snapshot.Usage{
		"broken-1": {Size: 30, Inodes: 3},
	}}
	store := snapshotstore.NewStore()
	syncer := newSnapshotsSyncer(store, map[string]snapshot.Snapshotter{
		"overlayfs": healthy,
		"remote":    broken,
	}, 10*time.Second, false)

	// Both snapshotters are healthy: everything is recorded.
	require.NoError(t, syncer.sync())
	assert.Len(t, store.List(), 3)

	// A snapshot of the healthy snapshotter goes away while the other
	// snapshotter cannot be walked: the stale entry is removed, the broken
	// snapshotter's previous stats are kept, and the error is reported.
	delete(healthy.snapshots, "healthy-2")
	broken.walkErr = errors.New("snapshotter unavailable")
	waitForClockTick()
	err := syncer.sync()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `walk all snapshots for "remote" failed`)

	_, err = store.Get(snapshotstore.Key{Key: "healthy-2", Snapshotter: "overlayfs"})
	assert.True(t, errdefs.IsNotFound(err), "stale entry of the healthy snapshotter should be removed")
	_, err = store.Get(snapshotstore.Key{Key: "healthy-1", Snapshotter: "overlayfs"})
	assert.NoError(t, err)
	kept, err := store.Get(snapshotstore.Key{Key: "broken-1", Snapshotter: "remote"})
	require.NoError(t, err, "the broken snapshotter's previous stats should be kept")
	assert.Equal(t, uint64(30), kept.Size)

	// Once the snapshotter is back, its stats are refreshed and stale ones go.
	broken.walkErr = nil
	delete(broken.snapshots, "broken-1")
	broken.snapshots["broken-2"] = snapshot.Usage{Size: 40, Inodes: 4}
	waitForClockTick()
	require.NoError(t, syncer.sync())
	_, err = store.Get(snapshotstore.Key{Key: "broken-1", Snapshotter: "remote"})
	assert.True(t, errdefs.IsNotFound(err))
	_, err = store.Get(snapshotstore.Key{Key: "broken-2", Snapshotter: "remote"})
	assert.NoError(t, err)
}
