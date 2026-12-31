//go:build windows || linux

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

package server

// CRIU checkpoint/restore state annotation values shared by the CRI server and
// the live-migration control path. Kept platform-neutral because
// container_update_resources.go is built on windows as well.
const (
	criuStateKey         = "io.isulad.cri.criu-state"
	criuStateFirstCheck  = "FIRST_CKPT"
	criuStateIncremental = "INC_CKPT"
	criuStateLastCheck   = "LAST_CKPT"
)
