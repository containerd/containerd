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

package blockfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/containerd/errdefs"
)

const (
	sysBlockDir = "/sys/block"
	devDir      = "/dev"
)

func checkWritableLoopAttachment(path string) error {
	return checkWritableLoopAttachmentIn(path, sysBlockDir, devDir)
}

func checkWritableLoopAttachmentIn(path, sysBlockPath, devPath string) error {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return fmt.Errorf("failed to stat block file %s: %w", path, err)
	}
	// Stat_t.Dev is uint32 on Linux MIPS architectures.
	targetDev := uint64(st.Dev) //nolint:unconvert
	targetIno := st.Ino

	loopNames, fromSysfs, err := enumerateLoopDevices(sysBlockPath, devPath)
	if err != nil {
		return err
	}

	for _, loopName := range loopNames {
		loopDev := filepath.Join(devPath, loopName)
		sysfsBase := filepath.Join(sysBlockPath, loopName)
		backingPath := filepath.Join(sysfsBase, "loop", "backing_file")
		roPath := filepath.Join(sysfsBase, "ro")

		if fromSysfs {
			if _, err := os.Stat(backingPath); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return fmt.Errorf("failed to stat %s: %w", backingPath, err)
			}
		}

		attached, ro, err := inspectLoopDevice(loopDev, roPath, backingPath, fromSysfs, targetDev, targetIno)
		if err != nil {
			return err
		}
		if attached && !ro {
			return fmt.Errorf("block file %s is still attached to writable loop device %s: %w", path, loopDev, errdefs.ErrFailedPrecondition)
		}
	}

	return nil
}

func enumerateLoopDevices(sysBlockPath, devPath string) ([]string, bool, error) {
	entries, sysErr := os.ReadDir(sysBlockPath)
	if sysErr == nil {
		return filterLoopDeviceNames(entries), true, nil
	}

	devEntries, devErr := os.ReadDir(devPath)
	if devErr != nil {
		return nil, false, fmt.Errorf("failed to enumerate loop devices from %s (%v) and %s: %w", sysBlockPath, sysErr, devPath, devErr)
	}
	return filterLoopDeviceNames(devEntries), false, nil
}

func filterLoopDeviceNames(entries []os.DirEntry) []string {
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if isLoopDeviceName(name) {
			names = append(names, name)
		}
	}
	return names
}

func isLoopDeviceName(name string) bool {
	if len(name) <= len("loop") || !strings.HasPrefix(name, "loop") {
		return false
	}
	for i := len("loop"); i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	return true
}

func inspectLoopDevice(loopDev, sysfsROPath, sysfsBackingPath string, fromSysfs bool, targetDev, targetIno uint64) (bool, bool, error) {
	f, err := os.Open(loopDev)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if !fromSysfs {
				return false, false, nil
			}
			// Only ignore a missing /dev node if the sysfs backing_file also disappeared concurrently.
			if _, statErr := os.Stat(sysfsBackingPath); errors.Is(statErr, os.ErrNotExist) {
				return false, false, nil
			}
		}
		if (errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission)) && fromSysfs {
			if definitelyDifferent, checkErr := isLoopBackedByDifferentFile(sysfsBackingPath, targetDev, targetIno); checkErr == nil && definitelyDifferent {
				return false, false, nil
			}
			if isSysfsLoopReadOnly(sysfsROPath) {
				return false, false, nil
			}
		}
		return false, false, fmt.Errorf("failed to open loop device %s: %w", loopDev, err)
	}
	defer f.Close()

	info, err := unix.IoctlLoopGetStatus64(int(f.Fd()))
	if err != nil {
		if errors.Is(err, unix.ENXIO) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("failed to inspect loop device %s: %w", loopDev, err)
	}

	return inspectLoopInfo(loopDev, info, sysfsROPath, sysfsBackingPath, fromSysfs, targetDev, targetIno)
}

func inspectLoopInfo(loopDev string, info *unix.LoopInfo64, sysfsROPath, sysfsBackingPath string, fromSysfs bool, targetDev, targetIno uint64) (bool, bool, error) {
	if info.Device == 0 && info.Inode == 0 {
		// Kernel could not stat the backing file; only skip if provably read-only
		// or backed by a different live file in sysfs. Otherwise fail closed.
		if info.Flags&unix.LO_FLAGS_READ_ONLY != 0 || isSysfsLoopReadOnly(sysfsROPath) {
			return false, true, nil
		}
		if fromSysfs {
			if definitelyDifferent, checkErr := isLoopBackedByDifferentFile(sysfsBackingPath, targetDev, targetIno); checkErr == nil && definitelyDifferent {
				return false, false, nil
			}
		}
		return false, false, fmt.Errorf("loop device %s has unknown backing file identity: %w", loopDev, errdefs.ErrFailedPrecondition)
	}

	if info.Device != targetDev || info.Inode != targetIno {
		return false, false, nil
	}

	if info.Flags&unix.LO_FLAGS_READ_ONLY != 0 {
		return true, true, nil
	}

	if isSysfsLoopReadOnly(sysfsROPath) {
		return true, true, nil
	}

	return true, false, nil
}

// isLoopBackedByDifferentFile checks the kernel sysfs backing_file path when a non-root caller
// gets EACCES opening /dev/loopN. It returns (true, nil) only when backing_file names an existing,
// non-deleted file whose (dev, ino) differs from the target block file; otherwise it fails closed.
func isLoopBackedByDifferentFile(sysfsBackingPath string, targetDev, targetIno uint64) (bool, error) {
	data, err := os.ReadFile(sysfsBackingPath)
	if err != nil {
		return false, err
	}
	backingFile := strings.TrimSpace(string(data))
	if backingFile == "" || strings.HasSuffix(backingFile, " (deleted)") {
		return false, nil
	}
	var st unix.Stat_t
	if err := unix.Stat(backingFile, &st); err != nil {
		return false, err
	}
	// Stat_t.Dev is uint32 on Linux MIPS architectures.
	return uint64(st.Dev) != targetDev || st.Ino != targetIno, nil //nolint:unconvert
}

func isSysfsLoopReadOnly(sysfsROPath string) bool {
	roBytes, err := os.ReadFile(sysfsROPath)
	return err == nil && strings.TrimSpace(string(roBytes)) == "1"
}
