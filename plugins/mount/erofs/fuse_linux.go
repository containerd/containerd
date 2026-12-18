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
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/moby/sys/userns"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/internal/dmverity"
)

// erofsfuseBinary is the FUSE implementation of EROFS from erofs-utils.
const erofsfuseBinary = "erofsfuse"

// useFUSE reports whether EROFS has to be mounted with erofsfuse instead of
// the kernel. The kernel does not allow mounting EROFS in a user namespace
// (EROFS is not FS_USERNS_MOUNT), while FUSE is allowed there.
var useFUSE = userns.RunningInUserNS

// erofsfuseArgs returns the arguments of erofsfuse to mount m at mp.
//
// Options that only matter to a kernel mount ("ro", "loop") are dropped and the
// data devices are passed as --device. dm-verity cannot be set up in a user
// namespace, so a mount that asks for it is refused rather than mounted
// without verification. Any other option is refused too, so that no option a
// snapshotter asked for is silently ignored.
func erofsfuseArgs(m mount.Mount, mp string) ([]string, error) {
	// The kernel enforces the permissions recorded in the image
	// (default_permissions), and they apply to every user of the namespace,
	// not only to the user that mounted the layer (allow_other).
	args := []string{"-o", "ro,allow_other,default_permissions"}
	for _, o := range m.Options {
		switch {
		case o == "ro" || o == "loop":
		case strings.HasPrefix(o, "device="):
			args = append(args, "--device="+strings.TrimPrefix(o, "device="))
		case strings.HasPrefix(o, dmverity.MountOption), strings.HasPrefix(o, dmverity.DeviceMountOption):
			return nil, fmt.Errorf("dm-verity is not supported when mounting EROFS with %s in a user namespace: %w", erofsfuseBinary, errdefs.ErrFailedPrecondition)
		default:
			return nil, fmt.Errorf("mount option %q is not supported when mounting EROFS with %s: %w", o, erofsfuseBinary, errdefs.ErrFailedPrecondition)
		}
	}
	return append(args, m.Source, mp), nil
}

// mountFUSE mounts m at mp with erofsfuse.
//
// erofsfuse daemonizes once the mount is in place, so it outlives this call
// and keeps serving the mount until it is unmounted. Unmounting ends the FUSE
// connection, which makes erofsfuse exit.
func mountFUSE(ctx context.Context, m mount.Mount, mp string) (mount.ActiveMount, error) {
	args, err := erofsfuseArgs(m, mp)
	if err != nil {
		return mount.ActiveMount{}, err
	}
	bin, err := exec.LookPath(erofsfuseBinary)
	if err != nil {
		return mount.ActiveMount{}, fmt.Errorf("mounting EROFS in a user namespace requires %s (erofs-utils): %w", erofsfuseBinary, err)
	}
	if err := os.MkdirAll(mp, 0700); err != nil {
		return mount.ActiveMount{}, err
	}

	// Bound to ctx, so that a stalled start does not outlive the request. Only
	// the foreground process is killed on cancellation: the daemon it forks
	// once the mount is in place keeps serving the mount after this returns.
	cmd := exec.CommandContext(ctx, bin, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	// The daemon redirects its stdio before the foreground process exits. In
	// case it does not, Wait must not block on a pipe the daemon holds.
	cmd.WaitDelay = 10 * time.Second
	err = cmd.Run()
	if err == nil {
		// erofsfuse may exit successfully without mounting: it does when
		// the FUSE session fails to mount or to daemonize. An empty
		// directory left in place of the layer would go unnoticed, so the
		// mount is checked.
		err = checkFUSEMounted(mp)
	} else if checkFUSEMounted(mp) == nil {
		// The mount may be in place already when the start fails, e.g., when
		// it is canceled while erofsfuse daemonizes. The mount manager does
		// not record a failed mount, so nothing else would unmount it.
		if uerr := mount.Unmount(mp, 0); uerr != nil {
			log.G(ctx).WithError(uerr).WithField("target", mp).Warn("failed to unmount erofsfuse after a failed start")
		}
	}
	if err != nil {
		return mount.ActiveMount{}, fmt.Errorf("failed to mount %s on %s with %s: %w: %s", m.Source, mp, erofsfuseBinary, err, strings.TrimSpace(out.String()))
	}
	log.G(ctx).WithFields(log.Fields{
		"source": m.Source,
		"target": mp,
	}).Debug("mounted erofs with erofsfuse")

	t := time.Now()
	return mount.ActiveMount{
		Mount:      m,
		MountedAt:  &t,
		MountPoint: mp,
	}, nil
}

// checkFUSEMounted returns an error unless a FUSE filesystem is mounted at mp
// itself, not only on a directory that contains mp.
func checkFUSEMounted(mp string) error {
	resolved, err := mount.CanonicalizePath(mp)
	if err != nil {
		return err
	}
	info, err := mount.Lookup(resolved)
	if err != nil {
		return err
	}
	return checkFUSEMountInfo(info, resolved)
}

// checkFUSEMountInfo returns an error unless info, the mount that contains
// the canonical path mp, is a FUSE filesystem mounted at mp.
func checkFUSEMountInfo(info mount.Info, mp string) error {
	if info.Mountpoint != mp {
		return fmt.Errorf("nothing is mounted on %s: %w", mp, errdefs.ErrUnavailable)
	}
	if info.FSType != "fuse" && !strings.HasPrefix(info.FSType, "fuse.") {
		return fmt.Errorf("%s is mounted on %s, not FUSE: %w", info.FSType, mp, errdefs.ErrUnavailable)
	}
	return nil
}
