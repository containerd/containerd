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
