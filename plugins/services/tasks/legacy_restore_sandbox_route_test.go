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

package tasks

import (
	"testing"

	"github.com/containerd/containerd/v2/core/containers"
	ptypes "github.com/containerd/containerd/v2/pkg/protobuf/types"
	"github.com/containerd/containerd/v2/plugins"

	"github.com/containerd/containerd/api/services/tasks/v1"
	"github.com/containerd/containerd/api/types"
)

func vmRestoreSpec(t *testing.T) *ptypes.Any {
	t.Helper()
	// The real annotation pair the historically successful direct-CRI restore
	// carried in its OCI spec (w25-cri-checkpoint-restore-41-r5.log:76-111):
	// a CRI pod-container workload marked for VM restore.
	return &ptypes.Any{TypeUrl: "test.oci.spec", Value: []byte(
		`{"annotations":{"io.kubernetes.cri.container-type":"container","io.containerd.checkpoint.restore":"true"}}`)}
}

func TestLegacyVMRestoreBypassesSandboxShim(t *testing.T) {
	spec := vmRestoreSpec(t)
	if !shouldBypassSandboxShim(&containers.Container{
		ID:        "target",
		Runtime:   containers.RuntimeInfo{Name: "io.containerd.kata.v2"},
		SandboxID: "sbx",
		Spec:      spec,
	}, &tasks.CreateTaskRequest{ContainerID: "target", Checkpoint: &types.Descriptor{
		Annotations: map[string]string{"RestoreFromPath": "/tmp/ckpt"},
	}}) {
		t.Fatal("VM checkpoint restore workload must not reuse the sandbox shim")
	}
}

func TestOrdinaryTasksKeepSandboxRouting(t *testing.T) {
	plainSpec := &ptypes.Any{TypeUrl: "test.oci.spec", Value: []byte(
		`{"annotations":{"io.kubernetes.cri.container-type":"container"}}`)}
	criuSpec := &ptypes.Any{TypeUrl: "test.oci.spec", Value: []byte(
		`{"annotations":{"io.kubernetes.cri.container-type":"container"}}`)}
	cases := []struct {
		name      string
		container *containers.Container
		request   *tasks.CreateTaskRequest
	}{
		{"ordinary workload", &containers.Container{
			SandboxID: "sbx", Spec: plainSpec,
			Runtime: containers.RuntimeInfo{Name: "io.containerd.kata.v2"},
		}, &tasks.CreateTaskRequest{ContainerID: "w"}},
		{"no sandbox id", &containers.Container{
			Spec:    vmRestoreSpec(t),
			Runtime: containers.RuntimeInfo{Name: "io.containerd.kata.v2"},
		}, &tasks.CreateTaskRequest{ContainerID: "w"}},
		{"criu restore without marker", &containers.Container{
			SandboxID: "sbx", Spec: criuSpec,
			Runtime: containers.RuntimeInfo{Name: plugins.RuntimeRuncV2},
		}, &tasks.CreateTaskRequest{ContainerID: "w", Checkpoint: &types.Descriptor{
			Annotations: map[string]string{"RestoreFromPath": "/tmp/criu"},
		}}},
		{"restore marker false", &containers.Container{
			SandboxID: "sbx",
			Runtime:   containers.RuntimeInfo{Name: "io.containerd.kata.v2"},
			Spec: &ptypes.Any{TypeUrl: "s", Value: []byte(
				`{"annotations":{"io.containerd.checkpoint.restore":"false"}}`)},
		}, &tasks.CreateTaskRequest{ContainerID: "w"}},
		{"marker without checkpoint descriptor", &containers.Container{
			SandboxID: "sbx", Spec: vmRestoreSpec(t),
			Runtime: containers.RuntimeInfo{Name: "io.containerd.kata.v2"},
		}, &tasks.CreateTaskRequest{ContainerID: "w"}},
		// A two-phase trusted VM restore advertises its phase in the
		// checkpoint descriptor annotations (client task_opts.go
		// WithTrustedVMRestore); it must keep its sandbox shim adoption
		// dispatch and never be rerouted standalone.
		{"two-phase workload restore keeps adoption", &containers.Container{
			SandboxID: "sbx", Spec: vmRestoreSpec(t),
			Runtime: containers.RuntimeInfo{Name: "io.containerd.kata.v2"},
		}, &tasks.CreateTaskRequest{ContainerID: "w", Checkpoint: &types.Descriptor{
			Annotations: map[string]string{
				"RestoreFromPath":                   "/tmp/ckpt",
				"io.containerd.restore.phase":       "workload",
				"io.containerd.restore.defer-start": "true",
			},
		}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if shouldBypassSandboxShim(tc.container, tc.request) {
				t.Fatal("ordinary task must keep sandbox shim routing")
			}
		})
	}
}
