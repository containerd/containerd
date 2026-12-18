//go:build linux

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

package mount

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/continuity/testutil"
	"github.com/moby/sys/mountinfo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func saveAndRestoreTempMountState(t *testing.T, unmountOnCleanup bool) {
	t.Helper()
	tempMountMu.Lock()
	origLoc := tempMountLocation
	origSelf := maps.Clone(tempMountSelfMounts)
	tempMountSelfMounts = make(map[string]tempMountIdentity)
	tempMountMu.Unlock()

	t.Cleanup(func() {
		if unmountOnCleanup {
			_ = UnmountTempMountLocation()
		}
		tempMountMu.Lock()
		tempMountLocation = origLoc
		tempMountSelfMounts = origSelf
		tempMountMu.Unlock()
	})
}

func makeIndependentSharedBase(t *testing.T) string {
	t.Helper()
	base, err := CanonicalizePath(t.TempDir())
	require.NoError(t, err)

	// Bind-mount base onto itself, detach it from the host root's peer group
	// first (e.g. when "/" is already MS_SHARED on systemd hosts), and then
	// assign an independent shared peer group to mirror a systemd host root.
	require.NoError(t, unix.Mount(base, base, "", unix.MS_BIND, ""))
	t.Cleanup(func() {
		_ = UnmountRecursive(base, unix.MNT_DETACH)
	})
	require.NoError(t, unix.Mount("", base, "", unix.MS_PRIVATE, ""))
	require.NoError(t, unix.Mount("", base, "", unix.MS_SHARED, ""))
	return base
}

func TestIsUnbindableMount(t *testing.T) {
	testCases := []struct {
		optional string
		want     bool
	}{
		{"", false},
		{"shared:1", false},
		{"master:2", false},
		{"shared:1 master:2", false},
		{"unbindable", true},
		{"shared:1 unbindable", true},
		{"myunbindable", false},
		{"unbindable:1", false},
	}

	for _, tc := range testCases {
		assert.Equal(t, tc.want, isUnbindableMount(tc.optional), "optional=%q", tc.optional)
	}
}

func TestIsolateTempMountLocationOps(t *testing.T) {
	t.Run("fresh mount binds marks unbindable and unmounts cleanly", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var bindCalls, unbCalls, unmountCalls int
		mounted := map[string][]*mountinfo.Info{}
		ops := tempMountOps{
			getMounts: func(p string) ([]*mountinfo.Info, error) { return mounted[p], nil },
			bindMount: func(p string) error {
				bindCalls++
				mounted[p] = []*mountinfo.Info{{ID: 101, Mountpoint: p, Optional: "shared:1"}}
				return nil
			},
			makeUnb: func(p string) error {
				unbCalls++
				mounted[p][len(mounted[p])-1].Optional = "unbindable"
				return nil
			},
			unmount: func(p string) error {
				unmountCalls++
				delete(mounted, p)
				return nil
			},
		}

		tempMountMu.Lock()
		tempMountLocation = "/var/lib/containerd/tmpmounts"
		isolateTempMountLocationWithOps(tempMountLocation, ops)
		assert.Contains(t, tempMountSelfMounts, tempMountLocation)
		assert.Equal(t, 101, tempMountSelfMounts[tempMountLocation].id)
		err := unmountTempMountLocationWithOps(ops)
		assert.NoError(t, err)
		assert.Empty(t, tempMountSelfMounts)
		tempMountMu.Unlock()

		assert.Equal(t, 1, bindCalls)
		assert.Equal(t, 1, unbCalls)
		assert.Equal(t, 1, unmountCalls)
	})

	t.Run("already mounted and unbindable is idempotent", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var bindCalls, unbCalls, unmountCalls int
		info := &mountinfo.Info{ID: 102, Mountpoint: "/var/lib/containerd/tmpmounts", Optional: "unbindable"}
		ops := tempMountOps{
			getMounts: func(p string) ([]*mountinfo.Info, error) {
				return []*mountinfo.Info{info}, nil
			},
			bindMount: func(string) error { bindCalls++; return nil },
			makeUnb:   func(string) error { unbCalls++; return nil },
			unmount:   func(string) error { unmountCalls++; return nil },
		}

		tempMountMu.Lock()
		tempMountLocation = "/var/lib/containerd/tmpmounts"
		tempMountSelfMounts[tempMountLocation] = mountIdentityOf(info)
		isolateTempMountLocationWithOps(tempMountLocation, ops)
		assert.Equal(t, mountIdentityOf(info), tempMountSelfMounts[tempMountLocation])
		tempMountMu.Unlock()

		assert.Equal(t, 0, bindCalls)
		assert.Equal(t, 0, unbCalls)
		assert.Equal(t, 0, unmountCalls)
	})

	t.Run("stacked shared mount over unbindable marks topmost unbindable without restacking", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var bindCalls, unbCalls, unmountCalls int
		own := &mountinfo.Info{ID: 103, Mountpoint: "/var/lib/containerd/tmpmounts", Optional: "unbindable"}
		ext := &mountinfo.Info{ID: 203, Mountpoint: "/var/lib/containerd/tmpmounts", Optional: "shared:1"}
		ops := tempMountOps{
			getMounts: func(p string) ([]*mountinfo.Info, error) {
				return []*mountinfo.Info{own, ext}, nil
			},
			bindMount: func(string) error { bindCalls++; return nil },
			makeUnb:   func(string) error { unbCalls++; return nil },
			unmount:   func(string) error { unmountCalls++; return nil },
		}

		tempMountMu.Lock()
		tempMountLocation = "/var/lib/containerd/tmpmounts"
		tempMountSelfMounts[tempMountLocation] = mountIdentityOf(own)
		isolateTempMountLocationWithOps(tempMountLocation, ops)
		err := unmountTempMountLocationWithOps(ops)
		assert.NoError(t, err)
		tempMountMu.Unlock()

		assert.Equal(t, 0, bindCalls)
		assert.Equal(t, 1, unbCalls)
		assert.Equal(t, 0, unmountCalls)
	})

	t.Run("stack-then-shutdown does not unmount external mount stacked after setter", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var unmountCalls int
		mounted := map[string][]*mountinfo.Info{}
		ops := tempMountOps{
			getMounts: func(p string) ([]*mountinfo.Info, error) { return mounted[p], nil },
			bindMount: func(p string) error {
				mounted[p] = []*mountinfo.Info{{ID: 104, Mountpoint: p, Optional: "shared:1"}}
				return nil
			},
			makeUnb: func(p string) error {
				mounted[p][len(mounted[p])-1].Optional = "unbindable"
				return nil
			},
			unmount: func(p string) error {
				unmountCalls++
				mounted[p] = mounted[p][:len(mounted[p])-1]
				return nil
			},
		}

		const p = "/var/lib/containerd/tmpmounts"
		tempMountMu.Lock()
		tempMountLocation = p
		isolateTempMountLocationWithOps(p, ops)
		// Stack an external mount without any intervening SetTempMountLocation call.
		mounted[p] = append(mounted[p], &mountinfo.Info{ID: 204, Mountpoint: p, Optional: "shared:1", FSType: "tmpfs"})

		assert.NoError(t, unmountTempMountLocationWithOps(ops))
		assert.Equal(t, 0, unmountCalls, "shutdown must not unmount externally stacked mount")
		assert.Len(t, mounted[p], 2)

		// Once the external mount is removed, shutdown cleanly reclaims the owned self-bind.
		mounted[p] = mounted[p][:1]
		assert.NoError(t, unmountTempMountLocationWithOps(ops))
		assert.Equal(t, 1, unmountCalls)
		assert.Empty(t, mounted[p])
		assert.Empty(t, tempMountSelfMounts)
		tempMountMu.Unlock()
	})

	t.Run("stack-then-switch does not unmount external mount stacked after setter", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var unmountedPaths []string
		nextID := 110
		mounted := map[string][]*mountinfo.Info{}
		ops := tempMountOps{
			getMounts: func(p string) ([]*mountinfo.Info, error) { return mounted[p], nil },
			bindMount: func(p string) error {
				nextID++
				mounted[p] = append(mounted[p], &mountinfo.Info{ID: nextID, Mountpoint: p, Optional: "shared:1"})
				return nil
			},
			makeUnb: func(p string) error {
				mounted[p][len(mounted[p])-1].Optional = "unbindable"
				return nil
			},
			unmount: func(p string) error {
				unmountedPaths = append(unmountedPaths, p)
				mounted[p] = mounted[p][:len(mounted[p])-1]
				return nil
			},
		}

		tempMountMu.Lock()
		tempMountLocation = "/tmp/tmpmounts-a"
		isolateTempMountLocationWithOps("/tmp/tmpmounts-a", ops)
		// External mount stacked on top of path A before switching to path B.
		mounted["/tmp/tmpmounts-a"] = append(mounted["/tmp/tmpmounts-a"], &mountinfo.Info{ID: 999, Mountpoint: "/tmp/tmpmounts-a", FSType: "tmpfs"})

		tempMountLocation = "/tmp/tmpmounts-b"
		isolateTempMountLocationWithOps("/tmp/tmpmounts-b", ops)
		assert.Empty(t, unmountedPaths, "switching path must not unmount externally stacked mount on previous path")
		assert.Len(t, mounted["/tmp/tmpmounts-a"], 2)
		assert.Len(t, mounted["/tmp/tmpmounts-b"], 1)
		tempMountMu.Unlock()
	})

	t.Run("pre-existing shared mount is marked unbindable without stacking or unmounting", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var bindCalls, unbCalls, unmountCalls int
		ops := tempMountOps{
			getMounts: func(p string) ([]*mountinfo.Info, error) {
				return []*mountinfo.Info{{ID: 105, Mountpoint: p, Optional: "shared:1"}}, nil
			},
			bindMount: func(string) error { bindCalls++; return nil },
			makeUnb:   func(string) error { unbCalls++; return nil },
			unmount:   func(string) error { unmountCalls++; return nil },
		}

		tempMountMu.Lock()
		tempMountLocation = "/var/lib/containerd/tmpmounts"
		isolateTempMountLocationWithOps(tempMountLocation, ops)
		assert.Empty(t, tempMountSelfMounts)
		err := unmountTempMountLocationWithOps(ops)
		assert.NoError(t, err)
		tempMountMu.Unlock()

		assert.Equal(t, 0, bindCalls)
		assert.Equal(t, 1, unbCalls)
		assert.Equal(t, 0, unmountCalls)
	})

	t.Run("pre-existing mount EPERM degrades gracefully", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var bindCalls, unbCalls, unmountCalls int
		ops := tempMountOps{
			getMounts: func(p string) ([]*mountinfo.Info, error) {
				return []*mountinfo.Info{{ID: 106, Mountpoint: p, Optional: "shared:1"}}, nil
			},
			bindMount: func(string) error { bindCalls++; return nil },
			makeUnb:   func(string) error { unbCalls++; return unix.EPERM },
			unmount:   func(string) error { unmountCalls++; return nil },
		}

		tempMountMu.Lock()
		tempMountLocation = "/tmp"
		isolateTempMountLocationWithOps(tempMountLocation, ops)
		assert.Empty(t, tempMountSelfMounts)
		tempMountMu.Unlock()

		assert.Equal(t, 0, bindCalls)
		assert.Equal(t, 1, unbCalls)
		assert.Equal(t, 0, unmountCalls)
	})

	t.Run("switching temp mount location unmounts previous self-bind mount", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var unmountedPaths []string
		var boundPaths []string
		nextID := 200
		mounted := map[string][]*mountinfo.Info{}
		ops := tempMountOps{
			getMounts: func(p string) ([]*mountinfo.Info, error) { return mounted[p], nil },
			bindMount: func(p string) error {
				nextID++
				boundPaths = append(boundPaths, p)
				mounted[p] = []*mountinfo.Info{{ID: nextID, Mountpoint: p}}
				return nil
			},
			makeUnb: func(p string) error {
				mounted[p][len(mounted[p])-1].Optional = "unbindable"
				return nil
			},
			unmount: func(p string) error {
				unmountedPaths = append(unmountedPaths, p)
				delete(mounted, p)
				return nil
			},
		}

		tempMountMu.Lock()
		tempMountLocation = "/tmp/tmpmounts-a"
		isolateTempMountLocationWithOps("/tmp/tmpmounts-a", ops)
		assert.Contains(t, tempMountSelfMounts, "/tmp/tmpmounts-a")

		tempMountLocation = "/tmp/tmpmounts-b"
		isolateTempMountLocationWithOps("/tmp/tmpmounts-b", ops)
		assert.NotContains(t, tempMountSelfMounts, "/tmp/tmpmounts-a")
		assert.Contains(t, tempMountSelfMounts, "/tmp/tmpmounts-b")
		tempMountMu.Unlock()

		assert.Equal(t, []string{"/tmp/tmpmounts-a", "/tmp/tmpmounts-b"}, boundPaths)
		assert.Equal(t, []string{"/tmp/tmpmounts-a"}, unmountedPaths)
	})

	t.Run("failed unmount during path switch preserves ownership for retry", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		busyA := true
		nextID := 300
		mounted := map[string][]*mountinfo.Info{}
		var unmountedPaths []string
		ops := tempMountOps{
			getMounts: func(p string) ([]*mountinfo.Info, error) { return mounted[p], nil },
			bindMount: func(p string) error {
				nextID++
				mounted[p] = []*mountinfo.Info{{ID: nextID, Mountpoint: p}}
				return nil
			},
			makeUnb: func(p string) error {
				mounted[p][len(mounted[p])-1].Optional = "unbindable"
				return nil
			},
			unmount: func(p string) error {
				if p == "/tmp/tmpmounts-a" && busyA {
					return unix.EBUSY
				}
				unmountedPaths = append(unmountedPaths, p)
				delete(mounted, p)
				return nil
			},
		}

		tempMountMu.Lock()
		tempMountLocation = "/tmp/tmpmounts-a"
		isolateTempMountLocationWithOps("/tmp/tmpmounts-a", ops)

		tempMountLocation = "/tmp/tmpmounts-b"
		isolateTempMountLocationWithOps("/tmp/tmpmounts-b", ops)
		assert.Contains(t, tempMountSelfMounts, "/tmp/tmpmounts-a", "EBUSY must preserve previous self-bind ownership for retry")
		assert.Contains(t, tempMountSelfMounts, "/tmp/tmpmounts-b")

		busyA = false
		assert.NoError(t, unmountTempMountLocationWithOps(ops))
		assert.Empty(t, tempMountSelfMounts)
		tempMountMu.Unlock()

		assert.Equal(t, []string{"/tmp/tmpmounts-a", "/tmp/tmpmounts-b"}, unmountedPaths)
	})

	t.Run("pre-existing submounts are cleaned deepest-first before installing self-bind", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var actions []string
		mounted := map[string][]*mountinfo.Info{}
		ops := tempMountOps{
			getMounts: func(p string) ([]*mountinfo.Info, error) { return mounted[p], nil },
			getSubmounts: func(p string) ([]*mountinfo.Info, error) {
				return []*mountinfo.Info{
					{ID: 401, Mountpoint: p + "/a"},
					{ID: 402, Mountpoint: p + "/a/nested"},
					{ID: 403, Mountpoint: p + "/a/nested"},
				}, nil
			},
			unmountSubmount: func(mp string) error {
				actions = append(actions, "unmount-sub:"+mp)
				return nil
			},
			removeDir: func(mp string) error {
				actions = append(actions, "remove:"+mp)
				return nil
			},
			bindMount: func(p string) error {
				actions = append(actions, "bind:"+p)
				mounted[p] = []*mountinfo.Info{{ID: 410, Mountpoint: p}}
				return nil
			},
			makeUnb: func(p string) error {
				actions = append(actions, "unb:"+p)
				mounted[p][0].Optional = "unbindable"
				return nil
			},
			unmount: func(string) error { return nil },
		}

		const p = "/var/lib/containerd/tmpmounts"
		tempMountMu.Lock()
		tempMountLocation = p
		isolateTempMountLocationWithOps(p, ops)
		assert.Contains(t, tempMountSelfMounts, p)
		tempMountMu.Unlock()

		assert.Equal(t, []string{
			"unmount-sub:" + p + "/a/nested",
			"remove:" + p + "/a/nested",
			"unmount-sub:" + p + "/a",
			"remove:" + p + "/a",
			"bind:" + p,
			"unb:" + p,
		}, actions)
	})

	t.Run("failed pre-existing submount cleanup skips self-bind to avoid shadowing", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var bindCalls, removeCalls int
		ops := tempMountOps{
			getMounts: func(string) ([]*mountinfo.Info, error) { return nil, nil },
			getSubmounts: func(p string) ([]*mountinfo.Info, error) {
				return []*mountinfo.Info{{ID: 501, Mountpoint: p + "/busy"}}, nil
			},
			unmountSubmount: func(string) error { return unix.EBUSY },
			removeDir:       func(string) error { removeCalls++; return nil },
			bindMount:       func(string) error { bindCalls++; return nil },
			makeUnb:         func(string) error { return nil },
			unmount:         func(string) error { return nil },
		}

		tempMountMu.Lock()
		tempMountLocation = "/var/lib/containerd/tmpmounts"
		isolateTempMountLocationWithOps(tempMountLocation, ops)
		assert.Empty(t, tempMountSelfMounts)
		tempMountMu.Unlock()

		assert.Equal(t, 0, removeCalls)
		assert.Equal(t, 0, bindCalls, "must not install self-bind when an underlying submount could not be unmounted")
	})

	t.Run("unprivileged EPERM degrades gracefully", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var bindCalls, unbCalls, unmountCalls int
		ops := tempMountOps{
			getMounts: func(string) ([]*mountinfo.Info, error) { return nil, nil },
			bindMount: func(string) error { bindCalls++; return unix.EPERM },
			makeUnb:   func(string) error { unbCalls++; return nil },
			unmount:   func(string) error { unmountCalls++; return nil },
		}

		tempMountMu.Lock()
		tempMountLocation = "/tmp/tmpmounts"
		isolateTempMountLocationWithOps(tempMountLocation, ops)
		assert.Empty(t, tempMountSelfMounts)
		tempMountMu.Unlock()

		assert.Equal(t, 1, bindCalls)
		assert.Equal(t, 0, unbCalls)
		assert.Equal(t, 0, unmountCalls)
	})

	t.Run("failed make-unbindable rolls back newly created bind mount", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var bindCalls, unbCalls, unmountCalls int
		mounted := map[string][]*mountinfo.Info{}
		ops := tempMountOps{
			getMounts: func(p string) ([]*mountinfo.Info, error) { return mounted[p], nil },
			bindMount: func(p string) error {
				bindCalls++
				mounted[p] = []*mountinfo.Info{{ID: 601, Mountpoint: p, Optional: "shared:1"}}
				return nil
			},
			makeUnb: func(string) error { unbCalls++; return errors.New("boom") },
			unmount: func(p string) error {
				unmountCalls++
				delete(mounted, p)
				return nil
			},
		}

		tempMountMu.Lock()
		tempMountLocation = "/tmp/tmpmounts"
		isolateTempMountLocationWithOps(tempMountLocation, ops)
		assert.Empty(t, tempMountSelfMounts)
		tempMountMu.Unlock()

		assert.Equal(t, 1, bindCalls)
		assert.Equal(t, 1, unbCalls)
		assert.Equal(t, 1, unmountCalls)
	})

	t.Run("failed make-unbindable with EBUSY rollback retains ownership for retry", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		busy := true
		var unmountCalls int
		mounted := map[string][]*mountinfo.Info{}
		ops := tempMountOps{
			getMounts: func(p string) ([]*mountinfo.Info, error) { return mounted[p], nil },
			bindMount: func(p string) error {
				mounted[p] = []*mountinfo.Info{{ID: 602, Mountpoint: p, Optional: "shared:1"}}
				return nil
			},
			makeUnb: func(string) error { return errors.New("boom") },
			unmount: func(p string) error {
				unmountCalls++
				if busy {
					return unix.EBUSY
				}
				delete(mounted, p)
				return nil
			},
		}

		const p = "/tmp/tmpmounts-rollback-busy"
		tempMountMu.Lock()
		tempMountLocation = p
		isolateTempMountLocationWithOps(p, ops)
		assert.Contains(t, tempMountSelfMounts, p, "failed rollback must retain self-bind ownership for later retry")
		assert.Equal(t, 602, tempMountSelfMounts[p].id)

		busy = false
		assert.NoError(t, unmountTempMountLocationWithOps(ops))
		assert.Empty(t, tempMountSelfMounts)
		assert.Empty(t, mounted[p])
		tempMountMu.Unlock()

		assert.Equal(t, 2, unmountCalls)
	})

	t.Run("pre-existing unbindable self-bind is left unowned", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var bindCalls, unbCalls, unmountCalls int
		const p = "/var/lib/containerd/tmpmounts"
		preExisting := &mountinfo.Info{ID: 55, Parent: 1, Major: 8, Minor: 1, Root: p, Mountpoint: p, FSType: "ext4", Optional: "unbindable"}
		ops := tempMountOps{
			getMounts: func(string) ([]*mountinfo.Info, error) { return []*mountinfo.Info{preExisting}, nil },
			bindMount: func(string) error { bindCalls++; return nil },
			makeUnb:   func(string) error { unbCalls++; return nil },
			unmount:   func(string) error { unmountCalls++; return nil },
		}

		tempMountMu.Lock()
		tempMountLocation = p
		isolateTempMountLocationWithOps(p, ops)
		assert.Empty(t, tempMountSelfMounts)
		assert.NoError(t, unmountTempMountLocationWithOps(ops))
		tempMountMu.Unlock()

		assert.Equal(t, 0, bindCalls)
		assert.Equal(t, 0, unbCalls)
		assert.Equal(t, 0, unmountCalls)
	})

	t.Run("older external mount listed before self-bind is resolved as visible mount", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var bindCalls, unbCalls, unmountCalls int
		const p = "/var/lib/containerd/tmpmounts"
		// Simulate MS_MOVE of an older mount (ID 50) onto our newer self-bind (ID 100):
		// mountinfo lists ID 50 before ID 100, with ID 50's Parent pointing to ID 100.
		ext := &mountinfo.Info{ID: 50, Parent: 100, Mountpoint: p, FSType: "tmpfs", Optional: "shared:1"}
		own := &mountinfo.Info{ID: 100, Parent: 1, Mountpoint: p, FSType: "ext4", Optional: "unbindable"}
		ops := tempMountOps{
			getMounts: func(string) ([]*mountinfo.Info, error) {
				return []*mountinfo.Info{ext, own}, nil
			},
			bindMount: func(string) error { bindCalls++; return nil },
			makeUnb: func(string) error {
				unbCalls++
				ext.Optional = "unbindable"
				return nil
			},
			unmount: func(string) error { unmountCalls++; return nil },
		}

		tempMountMu.Lock()
		tempMountLocation = p
		tempMountSelfMounts[p] = mountIdentityOf(own)

		// Shutdown must see ext as visible and refuse to unmount it.
		assert.NoError(t, unmountTempMountLocationWithOps(ops))
		assert.Equal(t, 0, unmountCalls)
		assert.Contains(t, tempMountSelfMounts, p)

		// Re-running isolation must see ext (shared:1) as visible and mark it unbindable.
		isolateTempMountLocationWithOps(p, ops)
		assert.Equal(t, 0, bindCalls)
		assert.Equal(t, 1, unbCalls)
		assert.Equal(t, "unbindable", ext.Optional)
		tempMountMu.Unlock()
	})

	t.Run("external mount stacked before post-bind mountinfo read is not claimed or unmounted", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var unbCalls, unmountCalls int
		const p = "/var/lib/containerd/tmpmounts"
		enclosing := &mountinfo.Info{
			ID:         1,
			Parent:     0,
			Major:      8,
			Minor:      1,
			Root:       "/",
			Mountpoint: "/var/lib",
			FSType:     "ext4",
		}
		mounted := map[string][]*mountinfo.Info{}
		ops := tempMountOps{
			getMounts: func(path string) ([]*mountinfo.Info, error) { return mounted[path], nil },
			getEnclosingMount: func(string) (*mountinfo.Info, error) {
				return enclosing, nil
			},
			bindMount: func(path string) error {
				selfBind := &mountinfo.Info{
					ID:         101,
					Parent:     1,
					Major:      8,
					Minor:      1,
					Root:       "/containerd/tmpmounts",
					Mountpoint: path,
					FSType:     "ext4",
					Optional:   "shared:1",
				}
				ext := &mountinfo.Info{
					ID:         201,
					Parent:     101,
					Major:      0,
					Minor:      99,
					Root:       "/",
					Mountpoint: path,
					FSType:     "tmpfs",
					Optional:   "shared:2",
				}
				mounted[path] = []*mountinfo.Info{selfBind, ext}
				return nil
			},
			makeUnb: func(string) error { unbCalls++; return nil },
			unmount: func(path string) error {
				unmountCalls++
				mounted[path] = nil
				return nil
			},
		}

		tempMountMu.Lock()
		tempMountLocation = p
		isolateTempMountLocationWithOps(p, ops)
		assert.Contains(t, tempMountSelfMounts, p)
		assert.Equal(t, 101, tempMountSelfMounts[p].id, "must record created self-bind ID rather than stacked external mount")
		assert.Equal(t, 0, unbCalls, "must not mutate externally stacked mount")
		assert.Equal(t, 0, unmountCalls)

		// Shutdown must not unmount the stacked external mount.
		assert.NoError(t, unmountTempMountLocationWithOps(ops))
		assert.Equal(t, 0, unmountCalls)
		assert.Len(t, mounted[p], 2)

		// Removing the external mount exposes our self-bind again so shutdown reclaims it.
		mounted[p] = mounted[p][:1]
		assert.NoError(t, unmountTempMountLocationWithOps(ops))
		assert.Equal(t, 1, unmountCalls)
		assert.Empty(t, mounted[p])
		assert.Empty(t, tempMountSelfMounts)
		tempMountMu.Unlock()
	})

	t.Run("post-bind mountinfo failure skips makeUnb and unconditional unmount", func(t *testing.T) {
		saveAndRestoreTempMountState(t, false)
		var unbCalls, unmountCalls int
		const p = "/var/lib/containerd/tmpmounts"
		reads := 0
		ops := tempMountOps{
			getMounts: func(string) ([]*mountinfo.Info, error) {
				reads++
				if reads == 1 {
					return nil, nil
				}
				return nil, errors.New("mountinfo read failed")
			},
			bindMount: func(string) error { return nil },
			makeUnb:   func(string) error { unbCalls++; return nil },
			unmount:   func(string) error { unmountCalls++; return nil },
		}

		tempMountMu.Lock()
		tempMountLocation = p
		isolateTempMountLocationWithOps(p, ops)
		assert.Empty(t, tempMountSelfMounts)
		tempMountMu.Unlock()

		assert.Equal(t, 0, unbCalls)
		assert.Equal(t, 0, unmountCalls)
	})
}

func TestSetTempMountLocationUnprivileged(t *testing.T) {
	saveAndRestoreTempMountState(t, true)

	dir := filepath.Join(t.TempDir(), "tmpmounts")
	require.NoError(t, SetTempMountLocation(dir))

	canonical, err := CanonicalizePath(dir)
	require.NoError(t, err)
	assert.Equal(t, canonical, getTempMountLocation())

	require.NoError(t, UnmountTempMountLocation())
}

func TestSetTempMountLocationUnderHostRoot(t *testing.T) {
	testutil.RequiresRoot(t)
	saveAndRestoreTempMountState(t, true)

	// Directly create tmpmounts under the host root filesystem (which is
	// MS_SHARED on typical systemd hosts) without an intermediate bind mount.
	tmpMountsDir, err := CanonicalizePath(t.TempDir())
	require.NoError(t, err)
	tmpMountsDir = filepath.Join(tmpMountsDir, "tmpmounts")

	require.NoError(t, SetTempMountLocation(tmpMountsDir))
	entries, err := mountinfo.GetMounts(exactMountpointFilter(tmpMountsDir))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.True(t, isUnbindableMount(entries[0].Optional), "expected unbindable mount, got optional=%q", entries[0].Optional)

	// Idempotent second call must not stack another bind mount.
	require.NoError(t, SetTempMountLocation(tmpMountsDir))
	entries, err = mountinfo.GetMounts(exactMountpointFilter(tmpMountsDir))
	require.NoError(t, err)
	require.Len(t, entries, 1)

	// Transient submount cleanup preserves the isolated unbindable root.
	subMount := filepath.Join(tmpMountsDir, "containerd-mount-sub")
	require.NoError(t, os.MkdirAll(subMount, 0700))
	require.NoError(t, unix.Mount("tmpfs", subMount, "tmpfs", 0, ""))

	warnings, err := CleanupTempMounts(0)
	require.NoError(t, err)
	assert.Empty(t, warnings)
	_, statErr := os.Stat(subMount)
	assert.True(t, os.IsNotExist(statErr))

	entries, err = mountinfo.GetMounts(exactMountpointFilter(tmpMountsDir))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.True(t, isUnbindableMount(entries[0].Optional))

	require.NoError(t, UnmountTempMountLocation())
	entries, err = mountinfo.GetMounts(exactMountpointFilter(tmpMountsDir))
	require.NoError(t, err)
	assert.Empty(t, entries)
	require.NoError(t, os.Remove(tmpMountsDir))
}

func TestSetTempMountLocationIsolation(t *testing.T) {
	testutil.RequiresRoot(t)
	saveAndRestoreTempMountState(t, true)

	base := makeIndependentSharedBase(t)

	hostDir := filepath.Join(base, "varlib")
	tmpMountsDir := filepath.Join(hostDir, "tmpmounts")
	podTarget := filepath.Join(base, "pod-hostpath")
	require.NoError(t, os.MkdirAll(hostDir, 0700))
	require.NoError(t, os.MkdirAll(podTarget, 0700))

	// First call: binds onto itself and marks unbindable.
	require.NoError(t, SetTempMountLocation(tmpMountsDir))
	entries, err := mountinfo.GetMounts(exactMountpointFilter(tmpMountsDir))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.True(t, isUnbindableMount(entries[0].Optional), "expected unbindable mount, got optional=%q", entries[0].Optional)

	// Second call: idempotent, must not stack another bind mount.
	require.NoError(t, SetTempMountLocation(tmpMountsDir))
	entries, err = mountinfo.GetMounts(exactMountpointFilter(tmpMountsDir))
	require.NoError(t, err)
	require.Len(t, entries, 1)

	// Create a transient submount inside tmpmounts (like layer unpack).
	subMount := filepath.Join(tmpMountsDir, "containerd-mount-sub")
	require.NoError(t, os.MkdirAll(subMount, 0700))
	require.NoError(t, unix.Mount("tmpfs", subMount, "tmpfs", 0, ""))

	// Simulate a pod starting with hostPath=/var/lib and mountPropagation=None
	// (recursive bind mount followed by recursive private).
	require.NoError(t, unix.Mount(hostDir, podTarget, "", unix.MS_BIND|unix.MS_REC, ""))
	t.Cleanup(func() {
		_ = UnmountRecursive(podTarget, 0)
	})
	require.NoError(t, unix.Mount("", podTarget, "", unix.MS_PRIVATE|unix.MS_REC, ""))

	// Neither tmpmounts nor its active submount should have been cloned into podTarget.
	cloned, err := mountinfo.GetMounts(mountinfo.PrefixFilter(podTarget))
	require.NoError(t, err)
	for _, m := range cloned {
		assert.Equal(t, podTarget, m.Mountpoint, "unexpected cloned submount inside pod hostPath: %s", m.Mountpoint)
	}

	// CleanupTempMounts must unmount and remove subMount while keeping tmpMountsDir isolated.
	warnings, err := CleanupTempMounts(0)
	require.NoError(t, err)
	assert.Empty(t, warnings)
	_, statErr := os.Stat(subMount)
	assert.True(t, os.IsNotExist(statErr), "expected subMount directory to be removed")

	entries, err = mountinfo.GetMounts(exactMountpointFilter(tmpMountsDir))
	require.NoError(t, err)
	require.Len(t, entries, 1, "CleanupTempMounts must not unmount tmpmounts root")
	assert.True(t, isUnbindableMount(entries[0].Optional))

	// Switching SetTempMountLocation to another path cleanly unmounts the earlier self-bind mount.
	otherDir := filepath.Join(base, "other-tmpmounts")
	require.NoError(t, SetTempMountLocation(otherDir))
	entries, err = mountinfo.GetMounts(exactMountpointFilter(tmpMountsDir))
	require.NoError(t, err)
	assert.Empty(t, entries, "switching location must unmount previous self-bind mount")
	require.NoError(t, os.Remove(tmpMountsDir))

	entries, err = mountinfo.GetMounts(exactMountpointFilter(otherDir))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.True(t, isUnbindableMount(entries[0].Optional))

	// UnmountTempMountLocation cleanly tears down the self-bind mount so removal works.
	require.NoError(t, UnmountTempMountLocation())
	entries, err = mountinfo.GetMounts(exactMountpointFilter(otherDir))
	require.NoError(t, err)
	assert.Empty(t, entries)
	require.NoError(t, os.Remove(otherDir))

	// Stacked mount scenario: a non-unbindable (shared) mount stacked on top of an
	// existing unbindable mount must be detected on the topmost entry and upgraded
	// to MS_UNBINDABLE without stacking a third mount.
	stackedDir := filepath.Join(base, "stacked-tmpmounts")
	require.NoError(t, SetTempMountLocation(stackedDir))
	t.Cleanup(func() {
		_ = UnmountAll(stackedDir, 0)
	})
	require.NoError(t, unix.Mount("tmpfs", stackedDir, "tmpfs", 0, ""))
	require.NoError(t, unix.Mount("", stackedDir, "", unix.MS_SHARED, ""))

	entries, err = mountinfo.GetMounts(exactMountpointFilter(stackedDir))
	require.NoError(t, err)
	require.Len(t, entries, 2, "expected bottom self-bind mount and top tmpfs mount")
	assert.True(t, isUnbindableMount(entries[0].Optional))
	assert.False(t, isUnbindableMount(entries[1].Optional), "topmost stacked tmpfs should start non-unbindable")

	require.NoError(t, SetTempMountLocation(stackedDir))
	entries, err = mountinfo.GetMounts(exactMountpointFilter(stackedDir))
	require.NoError(t, err)
	require.Len(t, entries, 2, "must not stack a third mount on top of stacked mounts")
	assert.True(t, isUnbindableMount(entries[1].Optional), "topmost stacked mount must be upgraded to unbindable, got optional=%q", entries[1].Optional)

	// UnmountTempMountLocation must not unmount the externally stacked top mount.
	require.NoError(t, UnmountTempMountLocation())
	entries, err = mountinfo.GetMounts(exactMountpointFilter(stackedDir))
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.NoError(t, UnmountAll(stackedDir, 0))

	// Pre-existing mount point at tmpmounts: must be marked unbindable without stacking
	// and must not be unmounted by UnmountTempMountLocation.
	preMounted := filepath.Join(base, "premounted-tmpmounts")
	require.NoError(t, os.MkdirAll(preMounted, 0700))
	require.NoError(t, unix.Mount("tmpfs", preMounted, "tmpfs", 0, ""))
	t.Cleanup(func() {
		_ = unix.Unmount(preMounted, 0)
	})

	require.NoError(t, SetTempMountLocation(preMounted))
	entries, err = mountinfo.GetMounts(exactMountpointFilter(preMounted))
	require.NoError(t, err)
	require.Len(t, entries, 1, "must not stack bind mount on pre-existing mount point")
	assert.True(t, isUnbindableMount(entries[0].Optional))

	require.NoError(t, UnmountTempMountLocation())
	entries, err = mountinfo.GetMounts(exactMountpointFilter(preMounted))
	require.NoError(t, err)
	require.Len(t, entries, 1, "must not unmount pre-existing mount point")
}

func TestSetTempMountLocationCleansPreExistingSubmounts(t *testing.T) {
	testutil.RequiresRoot(t)
	saveAndRestoreTempMountState(t, true)

	base := makeIndependentSharedBase(t)

	// Simulate leftover unpack submounts from a prior crash before containerd
	// runs SetTempMountLocation + CleanupTempMounts on startup.
	tmpMountsDir := filepath.Join(base, "tmpmounts")
	leftover := filepath.Join(tmpMountsDir, "containerd-mount-leftover")
	nested := filepath.Join(leftover, "nested")
	require.NoError(t, os.MkdirAll(leftover, 0700))
	require.NoError(t, unix.Mount("tmpfs", leftover, "tmpfs", 0, ""))
	t.Cleanup(func() {
		_ = UnmountRecursive(tmpMountsDir, unix.MNT_DETACH)
	})
	require.NoError(t, os.MkdirAll(nested, 0700))
	require.NoError(t, unix.Mount("tmpfs", nested, "tmpfs", 0, ""))

	require.NoError(t, SetTempMountLocation(tmpMountsDir))
	warnings, err := CleanupTempMounts(0)
	require.NoError(t, err)
	assert.Empty(t, warnings)

	// Neither leftover nor nested may remain hidden beneath the new self-bind.
	allMounts, err := mountinfo.GetMounts(mountinfo.PrefixFilter(tmpMountsDir))
	require.NoError(t, err)
	require.Len(t, allMounts, 1)
	assert.Equal(t, tmpMountsDir, allMounts[0].Mountpoint)
	assert.True(t, isUnbindableMount(allMounts[0].Optional))

	_, statErr := os.Stat(leftover)
	assert.True(t, os.IsNotExist(statErr), "expected leftover submount directory to be removed")

	require.NoError(t, UnmountTempMountLocation())
	allMounts, err = mountinfo.GetMounts(mountinfo.PrefixFilter(tmpMountsDir))
	require.NoError(t, err)
	assert.Empty(t, allMounts)

	// If a pre-existing submount is busy and cannot be unmounted, SetTempMountLocation
	// must skip installing a self-bind so the busy submount is not shadowed.
	busyRoot := filepath.Join(base, "tmpmounts-busy")
	busySub := filepath.Join(busyRoot, "containerd-mount-busy")
	require.NoError(t, os.MkdirAll(busySub, 0700))
	require.NoError(t, unix.Mount("tmpfs", busySub, "tmpfs", 0, ""))
	t.Cleanup(func() {
		_ = UnmountRecursive(busyRoot, unix.MNT_DETACH)
	})
	holder, err := os.Create(filepath.Join(busySub, "hold"))
	require.NoError(t, err)
	defer func() {
		if holder != nil {
			_ = holder.Close()
		}
	}()

	require.NoError(t, SetTempMountLocation(busyRoot))
	rootEntries, err := mountinfo.GetMounts(exactMountpointFilter(busyRoot))
	require.NoError(t, err)
	assert.Empty(t, rootEntries, "must not shadow busy pre-existing submount with a self-bind")

	require.NoError(t, holder.Close())
	holder = nil

	warnings, err = CleanupTempMounts(0)
	require.NoError(t, err)
	assert.Empty(t, warnings)

	require.NoError(t, SetTempMountLocation(busyRoot))
	rootEntries, err = mountinfo.GetMounts(exactMountpointFilter(busyRoot))
	require.NoError(t, err)
	require.Len(t, rootEntries, 1)
	assert.True(t, isUnbindableMount(rootEntries[0].Optional))
}

func TestSetTempMountLocationSwitchBusyRetry(t *testing.T) {
	testutil.RequiresRoot(t)
	saveAndRestoreTempMountState(t, true)

	base := makeIndependentSharedBase(t)
	dirA := filepath.Join(base, "tmpmounts-a")
	dirB := filepath.Join(base, "tmpmounts-b")

	require.NoError(t, SetTempMountLocation(dirA))
	subA := filepath.Join(dirA, "active-sub")
	require.NoError(t, os.MkdirAll(subA, 0700))
	require.NoError(t, unix.Mount("tmpfs", subA, "tmpfs", 0, ""))
	t.Cleanup(func() {
		_ = UnmountRecursive(dirA, unix.MNT_DETACH)
	})

	// Switching away while dirA has an active submount fails to unmount dirA
	// with EBUSY, but must retain ownership so later teardown reclaims it.
	require.NoError(t, SetTempMountLocation(dirB))

	entriesA, err := mountinfo.GetMounts(exactMountpointFilter(dirA))
	require.NoError(t, err)
	require.Len(t, entriesA, 1)
	entriesB, err := mountinfo.GetMounts(exactMountpointFilter(dirB))
	require.NoError(t, err)
	require.Len(t, entriesB, 1)
	assert.True(t, isUnbindableMount(entriesB[0].Optional))

	// Release subA and verify UnmountTempMountLocation reclaims both dirA and dirB.
	require.NoError(t, unix.Unmount(subA, 0))
	require.NoError(t, os.Remove(subA))
	require.NoError(t, UnmountTempMountLocation())

	entriesA, err = mountinfo.GetMounts(exactMountpointFilter(dirA))
	require.NoError(t, err)
	assert.Empty(t, entriesA, "retained self-bind on dirA must be reclaimed once no longer busy")
	entriesB, err = mountinfo.GetMounts(exactMountpointFilter(dirB))
	require.NoError(t, err)
	assert.Empty(t, entriesB)

	require.NoError(t, os.Remove(dirA))
	require.NoError(t, os.Remove(dirB))
}

func TestSetTempMountLocationStackedExternalMountProtection(t *testing.T) {
	testutil.RequiresRoot(t)

	t.Run("stack-then-shutdown", func(t *testing.T) {
		saveAndRestoreTempMountState(t, true)
		base := makeIndependentSharedBase(t)
		dir := filepath.Join(base, "tmpmounts-shutdown")

		require.NoError(t, SetTempMountLocation(dir))
		t.Cleanup(func() {
			_ = UnmountAll(dir, unix.MNT_DETACH)
		})

		// Stack an external mount directly after SetTempMountLocation without
		// any intervening SetTempMountLocation call on dir.
		require.NoError(t, unix.Mount("tmpfs", dir, "tmpfs", 0, ""))

		require.NoError(t, UnmountTempMountLocation())
		entries, err := mountinfo.GetMounts(exactMountpointFilter(dir))
		require.NoError(t, err)
		require.Len(t, entries, 2, "shutdown must not unmount externally stacked mount")
		assert.Equal(t, "tmpfs", entries[1].FSType)

		// Removing the external mount exposes our self-bind again so shutdown reclaims it.
		require.NoError(t, unix.Unmount(dir, 0))
		require.NoError(t, UnmountTempMountLocation())
		entries, err = mountinfo.GetMounts(exactMountpointFilter(dir))
		require.NoError(t, err)
		assert.Empty(t, entries)
		require.NoError(t, os.Remove(dir))
	})

	t.Run("stack-then-switch", func(t *testing.T) {
		saveAndRestoreTempMountState(t, true)
		base := makeIndependentSharedBase(t)
		dirA := filepath.Join(base, "tmpmounts-switch-a")
		dirB := filepath.Join(base, "tmpmounts-switch-b")

		require.NoError(t, SetTempMountLocation(dirA))
		t.Cleanup(func() {
			_ = UnmountAll(dirA, unix.MNT_DETACH)
		})

		// Stack an external mount directly on dirA, then switch to dirB without
		// calling SetTempMountLocation(dirA) again.
		require.NoError(t, unix.Mount("tmpfs", dirA, "tmpfs", 0, ""))
		require.NoError(t, SetTempMountLocation(dirB))

		entriesA, err := mountinfo.GetMounts(exactMountpointFilter(dirA))
		require.NoError(t, err)
		require.Len(t, entriesA, 2, "path switch must not unmount externally stacked mount on previous path")
		assert.Equal(t, "tmpfs", entriesA[1].FSType)

		entriesB, err := mountinfo.GetMounts(exactMountpointFilter(dirB))
		require.NoError(t, err)
		require.Len(t, entriesB, 1)
		assert.True(t, isUnbindableMount(entriesB[0].Optional))

		// Clean up external tmpfs on dirA, then UnmountTempMountLocation reclaims both self-binds.
		require.NoError(t, unix.Unmount(dirA, 0))
		require.NoError(t, UnmountTempMountLocation())

		entriesA, err = mountinfo.GetMounts(exactMountpointFilter(dirA))
		require.NoError(t, err)
		assert.Empty(t, entriesA)
		entriesB, err = mountinfo.GetMounts(exactMountpointFilter(dirB))
		require.NoError(t, err)
		assert.Empty(t, entriesB)
	})

	t.Run("move-older-external-mount", func(t *testing.T) {
		saveAndRestoreTempMountState(t, true)
		base := makeIndependentSharedBase(t)

		// Create an older tmpfs under a private parent so it can be MS_MOVE'd
		// onto the newer self-bind mount, placing it earlier in mountinfo.
		privParent := filepath.Join(base, "priv-src")
		extSrc := filepath.Join(privParent, "older-tmpfs")
		dir := filepath.Join(base, "tmpmounts-moved")
		require.NoError(t, os.MkdirAll(extSrc, 0700))
		require.NoError(t, unix.Mount(privParent, privParent, "", unix.MS_BIND, ""))
		t.Cleanup(func() {
			_ = UnmountRecursive(privParent, unix.MNT_DETACH)
		})
		require.NoError(t, unix.Mount("", privParent, "", unix.MS_PRIVATE, ""))
		require.NoError(t, unix.Mount("tmpfs", extSrc, "tmpfs", 0, ""))

		require.NoError(t, SetTempMountLocation(dir))
		t.Cleanup(func() {
			_ = UnmountAll(dir, unix.MNT_DETACH)
		})

		require.NoError(t, unix.Mount(extSrc, dir, "", unix.MS_MOVE, ""))

		entries, err := mountinfo.GetMounts(exactMountpointFilter(dir))
		require.NoError(t, err)
		require.Len(t, entries, 2)
		top := visibleMount(entries)
		require.NotNil(t, top)
		assert.Equal(t, "tmpfs", top.FSType)

		// Shutdown must not unmount the moved external tmpfs.
		require.NoError(t, UnmountTempMountLocation())
		entries, err = mountinfo.GetMounts(exactMountpointFilter(dir))
		require.NoError(t, err)
		require.Len(t, entries, 2)

		// Removing the moved tmpfs exposes our self-bind again so shutdown reclaims it.
		require.NoError(t, unix.Unmount(dir, 0))
		require.NoError(t, UnmountTempMountLocation())
		entries, err = mountinfo.GetMounts(exactMountpointFilter(dir))
		require.NoError(t, err)
		assert.Empty(t, entries)
	})
}
