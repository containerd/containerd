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
	"fmt"
	"os"
	pathpkg "path"
	"slices"
	"sort"
	"strings"

	"github.com/containerd/log"
	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"
)

type tempMountIdentity struct {
	id     int
	parent int
	major  int
	minor  int
	root   string
	fsType string
}

func mountIdentityOf(m *mountinfo.Info) tempMountIdentity {
	return tempMountIdentity{
		id:     m.ID,
		parent: m.Parent,
		major:  m.Major,
		minor:  m.Minor,
		root:   m.Root,
		fsType: m.FSType,
	}
}

func containsMountIdentity(mounts []*mountinfo.Info, id tempMountIdentity) bool {
	for _, m := range mounts {
		if mountIdentityOf(m) == id {
			return true
		}
	}
	return false
}

// visibleMount returns the topmost visible mount among mountinfo entries
// sharing the same mountpoint. Because /proc/self/mountinfo lists mounts in
// creation order rather than stack order, moving an older mount (MS_MOVE) onto
// a newer mount places the visible child earlier than its hidden parent. The
// visible mount is the entry not referenced as a Parent by any other entry at
// the same mountpoint, falling back to the last entry if parent links are
// unavailable or ambiguous.
func visibleMount(mounts []*mountinfo.Info) *mountinfo.Info {
	if len(mounts) == 0 {
		return nil
	}
	if len(mounts) == 1 {
		return mounts[0]
	}
	parentIDs := make(map[int]struct{}, len(mounts))
	for _, m := range mounts {
		if m.Parent != m.ID {
			parentIDs[m.Parent] = struct{}{}
		}
	}
	for _, m := range slices.Backward(mounts) {
		if _, shadowed := parentIDs[m.ID]; !shadowed {
			return m
		}
	}
	return mounts[len(mounts)-1]
}

// tempMountSelfMounts records canonical paths of self-bind mounts created by
// SetTempMountLocation along with their mountinfo identities so path switching
// and shutdown only unmount mounts created by this process and retain entries
// whose unmount previously failed (for example with EBUSY) for later retry.
// Protected by tempMountMu.
var tempMountSelfMounts = make(map[string]tempMountIdentity)

type tempMountOps struct {
	getMounts         func(path string) ([]*mountinfo.Info, error)
	getSubmounts      func(path string) ([]*mountinfo.Info, error)
	getEnclosingMount func(path string) (*mountinfo.Info, error)
	bindMount         func(path string) error
	makeUnb           func(path string) error
	unmount           func(path string) error
	unmountSubmount   func(path string) error
	removeDir         func(path string) error
}

// exactMountpointFilter matches every mountinfo entry for mp without stopping
// early so stacked mounts on the same mountpoint are all returned
// (mountinfo.SingleEntryFilter stops at the first entry).
func exactMountpointFilter(mp string) mountinfo.FilterFunc {
	return func(m *mountinfo.Info) (skip, stop bool) {
		return m.Mountpoint != mp, false
	}
}

// submountFilter matches every mountinfo entry strictly underneath mp.
func submountFilter(mp string) mountinfo.FilterFunc {
	prefix := mountinfo.PrefixFilter(mp)
	return func(m *mountinfo.Info) (skip, stop bool) {
		if m.Mountpoint == mp {
			return true, false
		}
		return prefix(m)
	}
}

func findEnclosingMount(mp string) (*mountinfo.Info, error) {
	mounts, err := mountinfo.GetMounts(func(m *mountinfo.Info) (skip, stop bool) {
		if m.Mountpoint == "/" && mp != "/" {
			return false, false
		}
		if mp != m.Mountpoint && strings.HasPrefix(mp, m.Mountpoint+"/") {
			return false, false
		}
		return true, false
	})
	if err != nil {
		return nil, err
	}
	var deepestMP string
	byMP := make(map[string][]*mountinfo.Info)
	for _, m := range mounts {
		byMP[m.Mountpoint] = append(byMP[m.Mountpoint], m)
		if len(m.Mountpoint) > len(deepestMP) {
			deepestMP = m.Mountpoint
		}
	}
	if deepestMP == "" {
		return nil, nil
	}
	return visibleMount(byMP[deepestMP]), nil
}

func expectedSelfBindRoot(enclosing *mountinfo.Info, mp string) string {
	rel := strings.TrimPrefix(mp, enclosing.Mountpoint)
	rel = strings.TrimPrefix(rel, "/")
	return pathpkg.Join(enclosing.Root, rel)
}

func findCreatedSelfBind(mp string, enclosing *mountinfo.Info, after []*mountinfo.Info) *mountinfo.Info {
	if enclosing == nil {
		if len(after) == 1 {
			return after[0]
		}
		return nil
	}
	expectedRoot := expectedSelfBindRoot(enclosing, mp)
	var match *mountinfo.Info
	for _, m := range after {
		if m.Parent == enclosing.ID &&
			m.Major == enclosing.Major &&
			m.Minor == enclosing.Minor &&
			m.FSType == enclosing.FSType &&
			m.Root == expectedRoot {
			if match != nil {
				return nil
			}
			match = m
		}
	}
	return match
}

var defaultTempMountOps = tempMountOps{
	getMounts: func(path string) ([]*mountinfo.Info, error) {
		return mountinfo.GetMounts(exactMountpointFilter(path))
	},
	getSubmounts: func(path string) ([]*mountinfo.Info, error) {
		return mountinfo.GetMounts(submountFilter(path))
	},
	getEnclosingMount: findEnclosingMount,
	bindMount: func(path string) error {
		return unix.Mount(path, path, "", unix.MS_BIND, "")
	},
	makeUnb: func(path string) error {
		return unix.Mount("", path, "", unix.MS_UNBINDABLE, "")
	},
	unmount: func(path string) error {
		return unix.Unmount(path, 0)
	},
	unmountSubmount: func(path string) error {
		return UnmountAll(path, 0)
	},
	removeDir: os.Remove,
}

func sortedSelfMountPaths() []string {
	paths := make([]string, 0, len(tempMountSelfMounts))
	for p := range tempMountSelfMounts {
		paths = append(paths, p)
	}
	sort.Slice(paths, func(i, j int) bool {
		if len(paths[i]) != len(paths[j]) {
			return len(paths[i]) > len(paths[j])
		}
		return paths[i] < paths[j]
	})
	return paths
}

// tryUnmountOwnedTempMount unmounts path only when the currently visible
// topmost mount at path still matches expected. Ownership is removed once the
// owned mount is confirmed gone, and retained if unmounting fails (e.g. EBUSY)
// or while an external mount is stacked on top of it.
//
// Callers must hold tempMountMu.
func tryUnmountOwnedTempMount(path string, expected tempMountIdentity, ops tempMountOps) error {
	mounts, err := ops.getMounts(path)
	if err != nil {
		return fmt.Errorf("failed to inspect mountinfo for temp mount location %s: %w", path, err)
	}
	if len(mounts) == 0 {
		delete(tempMountSelfMounts, path)
		return nil
	}
	top := visibleMount(mounts)
	if mountIdentityOf(top) != expected {
		if !containsMountIdentity(mounts, expected) {
			log.L.WithFields(log.Fields{
				"path":     path,
				"expected": expected.id,
				"top":      top.ID,
			}).Debug("skipping unmount of temp mount location: owned self-bind mount is no longer present")
			delete(tempMountSelfMounts, path)
		} else {
			log.L.WithFields(log.Fields{
				"path":     path,
				"expected": expected.id,
				"top":      top.ID,
			}).Debug("skipping unmount of temp mount location: external mount is stacked above self-bind mount")
		}
		return nil
	}
	if err := ops.unmount(path); err != nil {
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) {
			delete(tempMountSelfMounts, path)
			return nil
		}
		return fmt.Errorf("failed to unmount temp mount location %s: %w", path, err)
	}
	delete(tempMountSelfMounts, path)
	return nil
}

// cleanupPreExistingSubmounts unmounts and removes any leftover submounts
// strictly underneath path before a new non-recursive self-bind mount is
// installed on path. Returning false means at least one submount could not be
// inspected or unmounted, so installing a self-bind must be skipped to avoid
// hiding those underlying mounts from subsequent cleanup.
func cleanupPreExistingSubmounts(path string, ops tempMountOps) bool {
	if ops.getSubmounts == nil {
		return true
	}
	submounts, err := ops.getSubmounts(path)
	if err != nil {
		log.L.WithError(err).WithField("path", path).Warn("failed to inspect existing submounts under temp mount location")
		return false
	}
	if len(submounts) == 0 {
		return true
	}

	paths := make([]string, 0, len(submounts))
	seen := make(map[string]struct{}, len(submounts))
	for _, m := range submounts {
		if m.Mountpoint == path {
			continue
		}
		if _, dup := seen[m.Mountpoint]; dup {
			continue
		}
		seen[m.Mountpoint] = struct{}{}
		paths = append(paths, m.Mountpoint)
	}
	sort.Slice(paths, func(i, j int) bool {
		if len(paths[i]) != len(paths[j]) {
			return len(paths[i]) > len(paths[j])
		}
		return paths[i] > paths[j]
	})

	allCleaned := true
	for _, mp := range paths {
		if err := ops.unmountSubmount(mp); err != nil {
			allCleaned = false
			if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
				log.L.WithError(err).WithField("path", mp).Debug("skipping cleanup of pre-existing temp submount due to insufficient privileges")
				continue
			}
			log.L.WithError(err).WithField("path", mp).Warn("failed to unmount pre-existing temp submount before isolating temp mount location")
			continue
		}
		if ops.removeDir != nil {
			if err := ops.removeDir(mp); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.L.WithError(err).WithField("path", mp).Warn("failed to remove pre-existing temp submount directory")
			}
		}
	}
	return allCleaned
}

// isolateTempMountLocation ensures path is an unbindable mount point so
// transient mounts created underneath it cannot propagate to peer or slave
// mount namespaces and are skipped by recursive bind mounts of ancestor paths
// (for example, containers starting with a hostPath covering /var/lib).
//
// Callers must hold tempMountMu.
func isolateTempMountLocation(path string) {
	isolateTempMountLocationWithOps(path, defaultTempMountOps)
}

func isolateTempMountLocationWithOps(path string, ops tempMountOps) {
	// If SetTempMountLocation previously self-mounted any other directory,
	// attempt to unmount those earlier self-bind mounts before switching paths.
	// Failed unmounts (e.g. EBUSY) keep their ownership entry for later retry.
	for _, prev := range sortedSelfMountPaths() {
		if prev == path {
			continue
		}
		if err := tryUnmountOwnedTempMount(prev, tempMountSelfMounts[prev], ops); err != nil {
			log.L.WithError(err).WithField("path", prev).Warn("failed to unmount previous temp mount location")
		}
	}

	mounts, err := ops.getMounts(path)
	if err != nil {
		log.L.WithError(err).WithField("path", path).Warn("failed to inspect mountinfo for temp mount location")
		return
	}

	if len(mounts) > 0 {
		// Already a mount point; avoid stacking another bind mount.
		if expected, ok := tempMountSelfMounts[path]; ok && !containsMountIdentity(mounts, expected) {
			delete(tempMountSelfMounts, path)
		}
		top := visibleMount(mounts)
		if isUnbindableMount(top.Optional) {
			return
		}
		if err := ops.makeUnb(path); err != nil {
			if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
				log.L.WithError(err).WithField("path", path).Debug("skipping temp mount location isolation due to insufficient privileges")
				return
			}
			log.L.WithError(err).WithField("path", path).Warn("failed to mark temp mount location unbindable")
		}
		return
	}

	delete(tempMountSelfMounts, path)

	// Clean up any pre-existing child mounts before installing a non-recursive
	// self-bind mount so leftover unpack mounts are never shadowed underneath.
	if !cleanupPreExistingSubmounts(path, ops) {
		return
	}

	var enclosing *mountinfo.Info
	if ops.getEnclosingMount != nil {
		enclosing, err = ops.getEnclosingMount(path)
		if err != nil {
			log.L.WithError(err).WithField("path", path).Warn("failed to inspect enclosing mount for temp mount location")
			return
		}
	}

	if err := ops.bindMount(path); err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
			log.L.WithError(err).WithField("path", path).Debug("skipping temp mount location isolation due to insufficient privileges")
			return
		}
		log.L.WithError(err).WithField("path", path).Warn("failed to bind-mount temp mount location")
		return
	}

	// Identify the self-bind mount we just created and record ownership
	// immediately so a failed rollback below (for example EBUSY) retains
	// ownership for later retry without ever claiming a stacked external mount.
	after, err := ops.getMounts(path)
	if err != nil {
		log.L.WithError(err).WithField("path", path).Warn("failed to inspect newly mounted temp mount location")
		return
	}
	selfBind := findCreatedSelfBind(path, enclosing, after)
	if selfBind == nil {
		log.L.WithField("path", path).Warn("could not uniquely identify newly created temp mount location self-bind mount")
		return
	}
	expected := mountIdentityOf(selfBind)
	tempMountSelfMounts[path] = expected

	top := visibleMount(after)
	if top == nil || mountIdentityOf(top) != expected {
		log.L.WithField("path", path).Debug("skipping unbindable setup on temp mount location: external mount stacked above self-bind mount")
		return
	}

	if err := ops.makeUnb(path); err != nil {
		log.L.WithError(err).WithField("path", path).Warn("failed to mark temp mount location unbindable")
		if uerr := tryUnmountOwnedTempMount(path, expected, ops); uerr != nil {
			log.L.WithError(uerr).WithField("path", path).Warn("failed to roll back temp mount location bind mount")
		}
		return
	}
}

// unmountTempMountLocation unmounts any self-bind mounts created by
// isolateTempMountLocation. Callers must hold tempMountMu.
func unmountTempMountLocation() error {
	return unmountTempMountLocationWithOps(defaultTempMountOps)
}

func unmountTempMountLocationWithOps(ops tempMountOps) error {
	var errs []error
	for _, p := range sortedSelfMountPaths() {
		if err := tryUnmountOwnedTempMount(p, tempMountSelfMounts[p], ops); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func isUnbindableMount(optional string) bool {
	return slices.Contains(strings.Fields(optional), "unbindable")
}
