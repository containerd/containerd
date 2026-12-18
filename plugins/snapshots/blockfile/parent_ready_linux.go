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

// acquireReadLease places a Linux read lease (F_RDLCK) on f so callers can
// probe for existing writable openers and block or detect concurrent writable
// opens while inspecting and copying the parent block file.
//
// Multiple concurrent readers (such as read-only View mounts or concurrent
// child Preparations) are permitted under F_RDLCK; active writable openers
// cause EAGAIN. When leases are supported and nil is returned, the caller must
// release the lease via releaseReadLease(f).
func acquireReadLease(f *os.File) (supported bool, err error) {
	defer runtime.KeepAlive(f)
	_, err = unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_RDLCK)
	if err == nil {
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

func releaseReadLease(f *os.File) {
	defer runtime.KeepAlive(f)
	_, _ = unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_UNLCK)
}

// checkReadLeaseIntact verifies that f still holds an unbroken F_RDLCK lease.
// On Linux, F_GETLEASE returns F_UNLCK if a concurrent writer initiated a
// lease break or if the lease expired while copying.
func checkReadLeaseIntact(f *os.File) error {
	defer runtime.KeepAlive(f)
	lease, err := unix.FcntlInt(f.Fd(), unix.F_GETLEASE, 0)
	if err != nil {
		return fmt.Errorf("failed to verify file lease: %w", err)
	}
	if lease != unix.F_RDLCK {
		return fmt.Errorf("parent block file read lease broken during copy: %w", errdefs.ErrUnavailable)
	}
	return nil
}
