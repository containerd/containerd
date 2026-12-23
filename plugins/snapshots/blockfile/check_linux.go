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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/containerd/errdefs"
)

const (
	sysBlockLoopGlob = "/sys/block/loop*/loop/backing_file"
	devDir           = "/dev"
)

func checkWritableLoopAttachment(path string) error {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return fmt.Errorf("failed to stat block file %s: %w", path, err)
	}

	entries, _ := filepath.Glob(sysBlockLoopGlob)
	for _, entry := range entries {
		loopName := filepath.Base(filepath.Dir(filepath.Dir(entry)))
		loopDev := filepath.Join(devDir, loopName)
		if attached, ro := inspectLoopDevice(loopDev, filepath.Join("/sys/block", loopName, "ro"), uint64(st.Dev), st.Ino); attached && !ro {
			return fmt.Errorf("block file %s is still attached to writable loop device %s: %w", path, loopDev, errdefs.ErrFailedPrecondition)
		}
	}

	return nil
}

func inspectLoopDevice(loopDev, sysfsROPath string, targetDev, targetIno uint64) (attached bool, readOnly bool) {
	f, err := os.Open(loopDev)
	if err != nil {
		return false, false
	}
	defer f.Close()

	info, err := unix.IoctlLoopGetStatus64(int(f.Fd()))
	if err != nil {
		return false, false
	}

	if info.Device != targetDev || info.Inode != targetIno {
		return false, false
	}

	if info.Flags&unix.LO_FLAGS_READ_ONLY != 0 {
		return true, true
	}

	if roBytes, err := os.ReadFile(sysfsROPath); err == nil && strings.TrimSpace(string(roBytes)) == "1" {
		return true, true
	}

	return true, false
}
