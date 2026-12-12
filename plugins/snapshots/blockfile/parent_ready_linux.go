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
	"runtime"

	"github.com/containerd/errdefs"
	"golang.org/x/sys/unix"
)

// checkNoActiveWriters probes whether any opener (including a read-write loop
// device attached from another mount namespace) holds f open for writing by
// briefly placing and releasing a read lease (F_RDLCK).
//
// Multiple concurrent readers (such as read-only View mounts or concurrent
// child Preparations) are permitted under F_RDLCK; only writable openers cause
// EAGAIN.
func checkNoActiveWriters(f *os.File) (supported bool, err error) {
	defer runtime.KeepAlive(f)
	_, err = unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_RDLCK)
	if err == nil {
		_, _ = unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_UNLCK)
		return true, nil
	}

	if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
		return true, fmt.Errorf("%w: %w", errdefs.ErrUnavailable, err)
	}

	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
		return false, nil
	}

	return false, fmt.Errorf("failed to probe file lease: %w", err)
}
