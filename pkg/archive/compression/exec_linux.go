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
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"github.com/containerd/log"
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

// dropPrivileges makes cmd run as an unprivileged user, and in new IPC, network,
// and PID namespaces. It returns false and does not change the command if the
// current process is not root, or if this is turned off.
func dropPrivileges(cmd *exec.Cmd) bool {
	if os.Geteuid() != 0 {
		return false
	}
	id := unprivilegedID()
	if id == 0 {
		return false
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: id, Gid: id},
		Cloneflags: syscall.CLONE_NEWIPC | syscall.CLONE_NEWNET | syscall.CLONE_NEWPID,
	}
	return true
}
