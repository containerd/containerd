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

package compression

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"

	"github.com/containerd/log"
	"golang.org/x/sys/unix"
)

const (
	// unprivilegedIDEnv sets the user and group ID for external decompression
	// programs. If it is 0, the programs run with the privileges of containerd.
	unprivilegedIDEnv = "CONTAINERD_DECOMPRESS_ID"

	// defaultUnprivilegedID is the default user and group ID for external
	// decompression programs.
	//
	// It is not the ID of "nobody" (65534): another service that runs as this
	// user could use ptrace to change the output of the program. systemd
	// documents the IDs from 65520 to 65533 as unused, and they are usually
	// mapped in rootless mode; see https://systemd.io/UIDS-GIDS/
	defaultUnprivilegedID = 65533
)

func unprivilegedID() uint32 {
	value := os.Getenv(unprivilegedIDEnv)
	if value == "" {
		return defaultUnprivilegedID
	}
	id, err := strconv.ParseUint(value, 10, 32)
	if err != nil || uint32(id) == ^uint32(0) {
		log.L.Warnf("could not parse %s: %s, using %d", unprivilegedIDEnv, value, defaultUnprivilegedID)
		return defaultUnprivilegedID
	}
	return uint32(id)
}

// unprivilegedStart returns a function that starts cmd as an unprivileged user,
// and in new IPC, network, and PID namespaces. The program can't get privileges
// with a set-user-ID executable or with file capabilities.
//
// It returns nil if the current process is not root, or if this is turned off.
func unprivilegedStart(cmd *exec.Cmd) func() error {
	if os.Geteuid() != 0 {
		return nil
	}
	id := unprivilegedID()
	if id == 0 {
		return nil
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: id, Gid: id},
		Cloneflags: syscall.CLONE_NEWIPC | syscall.CLONE_NEWNET | syscall.CLONE_NEWPID,
	}
	return func() error {
		errCh := make(chan error, 1)
		go startRestricted(cmd, errCh)
		return <-errCh
	}
}

// startRestricted starts cmd from a thread without the ability to get
// privileges, and sends the result to errCh. It must run in its own goroutine.
func startRestricted(cmd *exec.Cmd, errCh chan<- error) {
	// The attributes of the thread can't be restored. The goroutine does not
	// unlock the thread, so the Go runtime terminates it.
	runtime.LockOSThread()

	if unix.Gettid() == unix.Getpid() {
		// The runtime can't terminate the main thread, and /proc/<pid> shows
		// its attributes for the whole process. While this goroutine holds it,
		// a new goroutine runs on another thread.
		defer runtime.UnlockOSThread()
		done := make(chan struct{})
		go func() {
			defer close(done)
			startRestricted(cmd, errCh)
		}()
		<-done
		return
	}

	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		errCh <- fmt.Errorf("failed to set no_new_privs: %w", err)
		return
	}
	// The program has no capabilities, and can't get any with no_new_privs. The
	// bounding set is a second barrier, so an error is not a reason to run the
	// program as root.
	for c := uintptr(0); ; c++ {
		// This also fails for the first capability that the kernel does not know.
		if err := unix.Prctl(unix.PR_CAPBSET_DROP, c, 0, 0, 0); err != nil {
			break
		}
	}
	errCh <- cmd.Start()
}
