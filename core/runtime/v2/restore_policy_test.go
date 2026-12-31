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

package v2

import (
	"testing"

	"github.com/containerd/containerd/v2/core/runtime"
)

func TestShouldAutoStartRestore(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts runtime.CreateOpts
		want bool
	}{
		{"ordinary restore", runtime.CreateOpts{RestoreFromPath: true}, true},
		{"deferred sandbox", runtime.CreateOpts{RestoreFromPath: true, RestorePhase: runtime.RestorePhaseSandbox, DeferStart: true}, false},
		{"deferred workload", runtime.CreateOpts{RestoreFromPath: true, RestorePhase: runtime.RestorePhaseWorkload, DeferStart: true}, false},
		{"invalid phase", runtime.CreateOpts{RestoreFromPath: true, RestorePhase: "invalid", DeferStart: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldAutoStartRestore(tc.opts); got != tc.want {
				t.Fatalf("shouldAutoStartRestore() = %v, want %v", got, tc.want)
			}
		})
	}
}
