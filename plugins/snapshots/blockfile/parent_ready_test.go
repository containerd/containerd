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

package blockfile

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeSyntheticExt4Image(t *testing.T, dir, name string, incompat uint32) string {
	t.Helper()
	buf := make([]byte, 4096)
	binary.LittleEndian.PutUint16(buf[ext4SuperblockOffset+ext4SuperMagicOffset:], ext4SuperMagic)
	binary.LittleEndian.PutUint32(buf[ext4SuperblockOffset+ext4FeatureIncompatOffset:], incompat)
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, buf, 0600))
	return p
}

func setExt4NeedsRecoveryFlag(t *testing.T, path string, dirty bool) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	defer f.Close()

	var raw [4]byte
	_, err = f.ReadAt(raw[:], ext4SuperblockOffset+ext4FeatureIncompatOffset)
	require.NoError(t, err)
	val := binary.LittleEndian.Uint32(raw[:])
	if dirty {
		val |= ext4FeatureIncompatRecover
	} else {
		val &^= ext4FeatureIncompatRecover
	}
	binary.LittleEndian.PutUint32(raw[:], val)
	_, err = f.WriteAt(raw[:], ext4SuperblockOffset+ext4FeatureIncompatOffset)
	require.NoError(t, err)
}

func newTestBlockfileSnapshotter(t *testing.T, fsType string, scratch string) *snapshotter {
	t.Helper()
	root := filepath.Join(t.TempDir(), "root")
	sn, err := NewSnapshotter(root,
		WithScratchFile(scratch),
		WithFSType(fsType),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = sn.Close()
	})
	bf := sn.(*snapshotter)
	bf.parentReadyTimeout = 150 * time.Millisecond
	bf.parentReadyPollInterval = 10 * time.Millisecond
	return bf
}

func blockFilePathForKey(t *testing.T, bf *snapshotter, key string) string {
	t.Helper()
	var id string
	err := bf.ms.WithTransaction(context.Background(), false, func(ctx context.Context) error {
		var err error
		id, _, _, err = storage.GetInfo(ctx, key)
		return err
	})
	require.NoError(t, err)
	return bf.getBlockFile(id)
}

func TestExt4NeedsRecovery(t *testing.T) {
	dir := t.TempDir()

	t.Run("clean ext4 superblock", func(t *testing.T) {
		p := makeSyntheticExt4Image(t, dir, "clean.img", 0x02c2)
		f, err := os.Open(p)
		require.NoError(t, err)
		defer f.Close()
		dirty, err := ext4NeedsRecovery(f)
		require.NoError(t, err)
		assert.False(t, dirty)
	})

	t.Run("dirty ext4 superblock with needs_recovery", func(t *testing.T) {
		p := makeSyntheticExt4Image(t, dir, "dirty.img", 0x02c2|ext4FeatureIncompatRecover)
		f, err := os.Open(p)
		require.NoError(t, err)
		defer f.Close()
		dirty, err := ext4NeedsRecovery(f)
		require.NoError(t, err)
		assert.True(t, dirty)
	})

	t.Run("non-ext4 magic is ignored", func(t *testing.T) {
		p := filepath.Join(dir, "other.img")
		buf := make([]byte, 4096)
		binary.LittleEndian.PutUint32(buf[ext4SuperblockOffset+ext4FeatureIncompatOffset:], ext4FeatureIncompatRecover)
		require.NoError(t, os.WriteFile(p, buf, 0600))
		f, err := os.Open(p)
		require.NoError(t, err)
		defer f.Close()
		dirty, err := ext4NeedsRecovery(f)
		require.NoError(t, err)
		assert.False(t, dirty)
	})

	t.Run("short file is ignored", func(t *testing.T) {
		p := filepath.Join(dir, "short.img")
		require.NoError(t, os.WriteFile(p, []byte("small"), 0600))
		f, err := os.Open(p)
		require.NoError(t, err)
		defer f.Close()
		dirty, err := ext4NeedsRecovery(f)
		require.NoError(t, err)
		assert.False(t, dirty)
	})
}

func TestPrepareRejectsDirtyExt4Parent(t *testing.T) {
	ctx := context.Background()
	scratch := makeSyntheticExt4Image(t, t.TempDir(), "scratch.img", 0x02c2)
	bf := newTestBlockfileSnapshotter(t, "ext4", scratch)

	_, err := bf.Prepare(ctx, "p1-active", "")
	require.NoError(t, err)
	require.NoError(t, bf.Commit(ctx, "p1", "p1-active"))

	parentFile := blockFilePathForKey(t, bf, "p1")
	setExt4NeedsRecoveryFlag(t, parentFile, true)

	beforeEntries, err := os.ReadDir(filepath.Join(bf.root, "snapshots"))
	require.NoError(t, err)

	_, err = bf.Prepare(ctx, "child-1", "p1")
	require.Error(t, err)
	assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)

	afterEntries, err := os.ReadDir(filepath.Join(bf.root, "snapshots"))
	require.NoError(t, err)
	assert.Len(t, afterEntries, len(beforeEntries), "failed Prepare must not leave an orphaned child block file")

	// Clearing needs_recovery allows Prepare to succeed cleanly.
	setExt4NeedsRecoveryFlag(t, parentFile, false)
	mounts, err := bf.Prepare(ctx, "child-1", "p1")
	require.NoError(t, err)
	require.Len(t, mounts, 1)
}

func TestPrepareNonExt4SkipsExt4SuperblockCheck(t *testing.T) {
	ctx := context.Background()
	scratch := makeSyntheticExt4Image(t, t.TempDir(), "scratch.img", ext4FeatureIncompatRecover)
	bf := newTestBlockfileSnapshotter(t, "xfs", scratch)

	_, err := bf.Prepare(ctx, "p1-active", "")
	require.NoError(t, err)
	require.NoError(t, bf.Commit(ctx, "p1", "p1-active"))

	mounts, err := bf.Prepare(ctx, "child-1", "p1")
	require.NoError(t, err)
	require.Len(t, mounts, 1)
}

func TestPrepareInvalidParentsPreserveMetadataErrors(t *testing.T) {
	ctx := context.Background()
	scratch := makeSyntheticExt4Image(t, t.TempDir(), "scratch.img", 0x02c2)
	bf := newTestBlockfileSnapshotter(t, "ext4", scratch)

	_, err := bf.Prepare(ctx, "child-missing", "does-not-exist")
	require.Error(t, err)
	assert.ErrorIs(t, err, errdefs.ErrNotFound)

	_, err = bf.Prepare(ctx, "active-parent", "")
	require.NoError(t, err)
	_, err = bf.Prepare(ctx, "child-of-active", "active-parent")
	require.Error(t, err)
	assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)

	// View on a clean committed parent continues to work normally.
	require.NoError(t, bf.Commit(ctx, "committed-parent", "active-parent"))
	mounts, err := bf.View(ctx, "view-1", "committed-parent")
	require.NoError(t, err)
	require.Len(t, mounts, 1)
	assert.Contains(t, mounts[0].Options, "ro")

	info, err := bf.Stat(ctx, "view-1")
	require.NoError(t, err)
	assert.Equal(t, snapshots.KindView, info.Kind)
}
