//go:build !windows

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
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/internal/userns"
	"github.com/containerd/containerd/v2/pkg/testutil"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"
)

// TestChownHardlinks verifies that walking a rootfs with chown does not fail on a
// hard-linked file: filepath.Walk visits the same inode through each of its paths, and
// by the second visit the file is already in the host ID range, so re-running it
// through idMap.ToHost must not be attempted again. This requires root to actually
// chown files.
func TestChownHardlinks(t *testing.T) {
	testutil.RequiresRoot(t)

	dir := t.TempDir()
	original := filepath.Join(dir, "original")
	hardlink := filepath.Join(dir, "hardlink")
	require.NoError(t, os.WriteFile(original, []byte("hello"), 0o644))
	require.NoError(t, os.Link(original, hardlink))

	idMap := userns.IDMap{
		UidMap: []specs.LinuxIDMapping{{ContainerID: 0, HostID: 100000, Size: 65536}},
		GidMap: []specs.LinuxIDMapping{{ContainerID: 0, HostID: 100000, Size: 65536}},
	}

	err := filepath.Walk(dir, chown(context.Background(), idMap, make(map[inode]struct{})))
	require.NoError(t, err)

	for _, p := range []string{original, hardlink} {
		info, err := os.Lstat(p)
		require.NoError(t, err)
		stat := info.Sys().(*syscall.Stat_t)
		require.Equal(t, uint32(100000), stat.Uid, "path %s", p)
		require.Equal(t, uint32(100000), stat.Gid, "path %s", p)
	}
}

// fakeHardlinkInfo is a minimal os.FileInfo for a regular file backed by a given
// syscall.Stat_t, letting the dedup logic in chown be exercised without a real file.
type fakeHardlinkInfo struct {
	stat syscall.Stat_t
}

func (f fakeHardlinkInfo) Name() string       { return "fake" }
func (f fakeHardlinkInfo) Size() int64        { return 0 }
func (f fakeHardlinkInfo) Mode() os.FileMode  { return 0o644 }
func (f fakeHardlinkInfo) ModTime() time.Time { return time.Time{} }
func (f fakeHardlinkInfo) IsDir() bool        { return false }
func (f fakeHardlinkInfo) Sys() any           { return &f.stat }

// TestChownSkipsAlreadySeenHardlink is a root-independent unit test for the dedup
// logic itself: once an inode has been remapped, chown must return immediately for
// any later path to the same inode, without calling idMap.ToHost (which would reject
// a uid/gid already in the host range) or touching the filesystem at all.
func TestChownSkipsAlreadySeenHardlink(t *testing.T) {
	stat := syscall.Stat_t{}
	stat.Ino = 42
	stat.Nlink = 2
	stat.Uid = 100000 // already host-range; a real idMap.ToHost call on this would fail
	stat.Gid = 100000
	info := fakeHardlinkInfo{stat: stat}

	seen := map[inode]struct{}{{ino: 42}: {}}
	// An idMap with no mappings at all: if the dedup check did not short-circuit,
	// idMap.ToHost would be reached and return an error for any uid/gid.
	idMap := userns.IDMap{}

	err := chown(context.Background(), idMap, seen)("/does/not/exist", info, nil)
	require.NoError(t, err)
}
