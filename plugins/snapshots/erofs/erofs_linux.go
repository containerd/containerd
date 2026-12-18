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

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/containerd/continuity/fs"
	"github.com/containerd/log"
	"github.com/containerd/plugin"
	"github.com/moby/sys/userns"
	"golang.org/x/sys/unix"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/internal/erofsutils"
	"github.com/containerd/containerd/v2/plugins/snapshots/overlay/overlayutils"
)

// defaultWritableSize is set to 0 for Linux to match the default behavior of
// other snapshotters available on Linux.
const defaultWritableSize = 0

// check if EROFS kernel filesystem is registered or not
func FindErofs() bool {
	fs, err := os.ReadFile("/proc/filesystems")
	if err != nil {
		return false
	}
	return bytes.Contains(fs, []byte("\terofs\n"))
}

func checkCompatibility(root string) error {
	supportsDType, err := fs.SupportsDType(root)
	if err != nil {
		return err
	}
	if !supportsDType {
		return fmt.Errorf("%s does not support d_type. If the backing filesystem is xfs, please reformat with ftype=1 to enable d_type support", root)
	}

	if userns.RunningInUserNS() {
		return checkFUSECompatibility()
	}

	if !FindErofs() {
		return fmt.Errorf("EROFS unsupported, please `modprobe erofs`: %w", plugin.ErrSkipPlugin)
	}

	return nil
}

// checkFUSECompatibility checks that EROFS layers can be mounted in a user
// namespace. The kernel does not allow mounting EROFS there, so the EROFS mount
// handler mounts the layers with erofsfuse instead.
func checkFUSECompatibility() error {
	if _, err := exec.LookPath("erofsfuse"); err != nil {
		return fmt.Errorf("EROFS in a user namespace requires erofsfuse (erofs-utils): %w: %w", err, plugin.ErrSkipPlugin)
	}
	f, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("EROFS in a user namespace requires /dev/fuse: %w: %w", err, plugin.ErrSkipPlugin)
	}
	return f.Close()
}

// checkUserNS rejects options that cannot work in a user namespace.
func checkUserNS(config SnapshotterConfig) error {
	if !userns.RunningInUserNS() {
		return nil
	}
	if config.defaultSize > 0 {
		return errors.New("default_size is not supported in a user namespace: the writable layer needs a loop device")
	}
	return nil
}

// platformOvlOptions returns the overlayfs mount options that the platform
// needs. In a user namespace overlayfs is mounted with "userxattr", as it
// cannot use trusted.overlay.* xattrs there.
func platformOvlOptions(root string) ([]string, error) {
	userxattr, err := overlayutils.NeedsUserXAttr(root)
	if err != nil {
		return nil, fmt.Errorf("failed to check whether overlayfs needs userxattr: %w", err)
	}
	if userxattr {
		return []string{"userxattr"}, nil
	}
	return nil, nil
}

func setImmutable(path string, enable bool) error {
	//nolint:revive,staticcheck	// silence "don't use ALL_CAPS in Go names; use CamelCase"
	const (
		FS_IMMUTABLE_FL = 0x10
	)
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("failed to open: %w", err)
	}
	defer f.Close()

	oldattr, err := unix.IoctlGetInt(int(f.Fd()), unix.FS_IOC_GETFLAGS)
	if err != nil {
		return fmt.Errorf("error getting inode flags: %w", err)
	}
	newattr := oldattr | FS_IMMUTABLE_FL
	if !enable {
		newattr ^= FS_IMMUTABLE_FL
	}
	if newattr == oldattr {
		return nil
	}
	return unix.IoctlSetPointerInt(int(f.Fd()), unix.FS_IOC_SETFLAGS, newattr)
}

func cleanupUpper(upper string) error {
	if err := mount.UnmountAll(upper, 0); err != nil {
		return fmt.Errorf("failed to unmount EROFS mount on %v: %w", upper, err)
	}
	return nil
}

func convertDirToErofs(ctx context.Context, layerBlob, upperDir string) error {
	err := erofsutils.ConvertErofs(ctx, layerBlob, upperDir)
	if err != nil {
		return err
	}

	// Remove all sub-directories in the overlayfs upperdir.  Leave the
	// overlayfs upperdir itself since it's used for Lchown.
	fd, err := os.Open(upperDir)
	if err != nil {
		return err
	}
	defer fd.Close()

	dirs, err := fd.Readdirnames(0)
	if err != nil {
		return err
	}

	for _, d := range dirs {
		dir := filepath.Join(upperDir, d)
		if err := os.RemoveAll(dir); err != nil {
			log.G(ctx).WithError(err).WithField("path", dir).Warn("failed to remove directory")
		}
	}
	return nil
}

func getParentOwnership(parentPath string) (uid, gid int, err error) {
	st, err := os.Stat(parentPath)
	if err != nil {
		return -1, -1, fmt.Errorf("failed to stat parent: %w", err)
	}

	stat := st.Sys().(*syscall.Stat_t)
	return int(stat.Uid), int(stat.Gid), nil
}
