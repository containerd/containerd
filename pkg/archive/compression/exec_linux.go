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
	"syscall"
)

// unprivilegedID is the user and group ID for external decompression programs.
//
// It is not the ID of "nobody" (65534): another service that runs as this user
// could use ptrace to change the output of the program. systemd documents the
// IDs from 65520 to 65533 as unused, and they are usually mapped in rootless
// mode; see https://systemd.io/UIDS-GIDS/
const unprivilegedID = 65533

// dropPrivileges makes cmd run as an unprivileged user, and in new IPC, network,
// and PID namespaces. It returns false if the current process is not root, and
// the command is not changed.
func dropPrivileges(cmd *exec.Cmd) bool {
	if os.Geteuid() != 0 {
		return false
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: unprivilegedID, Gid: unprivilegedID},
		Cloneflags: syscall.CLONE_NEWIPC | syscall.CLONE_NEWNET | syscall.CLONE_NEWPID,
	}
	return true
}
