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

import (
	"os"
	"testing"

	apitypes "github.com/containerd/containerd/api/types"
	"github.com/containerd/typeurl/v2"
	runtimespec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/core/sandbox"
	customopts "github.com/containerd/containerd/v2/internal/cri/opts"
	ostesting "github.com/containerd/containerd/v2/pkg/os/testing"
)

// pathBackedSandboxSpec is what a sandbox without a process returns on start:
// the namespaces it holds and the pod shared files it owns.
func pathBackedSandboxSpec() *runtimespec.Spec {
	return &runtimespec.Spec{
		Linux: &runtimespec.Linux{
			Namespaces: []runtimespec.LinuxNamespace{
				{Type: runtimespec.NetworkNamespace, Path: "/var/run/netns/cni-1"},
				{Type: runtimespec.IPCNamespace, Path: "/run/sandbox/ns/ipc"},
				{Type: runtimespec.UTSNamespace, Path: "/run/sandbox/ns/uts"},
			},
		},
		Mounts: []runtimespec.Mount{
			{Destination: "/etc/hostname", Type: "bind", Source: "/run/sandbox/hostname"},
			{Destination: "/etc/hosts", Type: "bind", Source: "/run/sandbox/hosts"},
			{Destination: "/etc/resolv.conf", Type: "bind", Source: "/run/sandbox/resolv.conf"},
			{Destination: "/dev/shm", Type: "bind", Source: "/run/sandbox/shm"},
		},
	}
}

func TestPodNamespacePaths(t *testing.T) {
	spec := pathBackedSandboxSpec()
	for name, tc := range map[string]struct {
		sandboxPid, targetPid uint32
		spec                  *runtimespec.Spec
		expected              customopts.PodNamespacePaths
	}{
		"a sandbox process wins over the spec": {
			sandboxPid: 42, targetPid: 42, spec: spec,
			expected: customopts.PodNamespacePathsFromPid(42, 42),
		},
		"no process and no spec is a legacy sandbox api shim": {
			expected: customopts.PodNamespacePathsFromPid(0, 0),
		},
		"no process and a spec without a linux section is legacy too": {
			spec:     &runtimespec.Spec{},
			expected: customopts.PodNamespacePathsFromPid(0, 0),
		},
		"no process and a spec with namespaces is path backed": {
			spec: spec,
			expected: customopts.PodNamespacePaths{
				Network: "/var/run/netns/cni-1",
				IPC:     "/run/sandbox/ns/ipc",
				UTS:     "/run/sandbox/ns/uts",
			},
		},
		"a path backed sandbox in the host namespaces provides none": {
			spec:     &runtimespec.Spec{Linux: &runtimespec.Linux{}},
			expected: customopts.PodNamespacePaths{},
		},
		"a pid namespace entry without a path declares private pid namespaces": {
			spec: &runtimespec.Spec{Linux: &runtimespec.Linux{Namespaces: []runtimespec.LinuxNamespace{
				{Type: runtimespec.NetworkNamespace, Path: "/var/run/netns/cni-1"},
				{Type: runtimespec.PIDNamespace},
			}}},
			expected: customopts.PodNamespacePaths{Network: "/var/run/netns/cni-1", PrivatePID: true},
		},
		"a target container pid namespace is joined by pid": {
			targetPid: 7, spec: spec,
			expected: customopts.PodNamespacePaths{
				Network: "/var/run/netns/cni-1",
				IPC:     "/run/sandbox/ns/ipc",
				UTS:     "/run/sandbox/ns/uts",
				PID:     "/proc/7/ns/pid",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var info sandbox.Sandbox
			if tc.spec != nil {
				spec, err := typeurl.MarshalAny(tc.spec)
				require.NoError(t, err)
				info.Spec = spec
			}
			attachments, err := sandboxAttachments(info, tc.sandboxPid)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, podNamespacePaths(tc.sandboxPid, tc.targetPid, attachments))
		})
	}
}

func TestLinuxContainerMountsFromSandboxSpec(t *testing.T) {
	const testSandboxID = "test-sandbox-id"
	config := &runtime.ContainerConfig{
		Metadata: &runtime.ContainerMetadata{Name: "test-name", Attempt: 1},
		Linux: &runtime.LinuxContainerConfig{
			SecurityContext: &runtime.LinuxContainerSecurityContext{},
		},
	}
	exists := func(paths ...string) func(string) (os.FileInfo, error) {
		set := make(map[string]struct{}, len(paths))
		for _, p := range paths {
			set[p] = struct{}{}
		}
		return func(p string) (os.FileInfo, error) {
			if _, ok := set[p]; ok {
				return nil, nil
			}
			return nil, os.ErrNotExist
		}
	}
	sharedMount := func(containerPath, hostPath string) *runtime.Mount {
		return &runtime.Mount{ContainerPath: containerPath, HostPath: hostPath, SelinuxRelabel: true}
	}

	t.Run("the sandbox spec provides the pod shared files", func(t *testing.T) {
		c := newTestCRIService()
		c.os.(*ostesting.FakeOS).StatFn = exists("/run/sandbox/hostname", "/run/sandbox/hosts", "/run/sandbox/resolv.conf", "/run/sandbox/shm")
		assert.Equal(t, []*runtime.Mount{
			sharedMount(etcHostname, "/run/sandbox/hostname"),
			sharedMount(etcHosts, "/run/sandbox/hosts"),
			sharedMount(resolvConfPath, "/run/sandbox/resolv.conf"),
			sharedMount(devShm, "/run/sandbox/shm"),
		}, c.linuxContainerMounts(config, specAttachments(pathBackedSandboxSpec())))
	})

	t.Run("a spec source that does not exist is not mounted", func(t *testing.T) {
		c := newTestCRIService()
		c.os.(*ostesting.FakeOS).StatFn = exists()
		assert.Empty(t, c.linuxContainerMounts(config, specAttachments(pathBackedSandboxSpec())))
	})

	t.Run("host ipc uses the host shm", func(t *testing.T) {
		c := newTestCRIService()
		c.os.(*ostesting.FakeOS).StatFn = exists(devShm, "/run/sandbox/shm")
		hostIPC := &runtime.ContainerConfig{
			Metadata: config.Metadata,
			Linux: &runtime.LinuxContainerConfig{
				SecurityContext: &runtime.LinuxContainerSecurityContext{
					NamespaceOptions: &runtime.NamespaceOption{Ipc: runtime.NamespaceMode_NODE},
				},
			},
		}
		assert.Equal(t, []*runtime.Mount{
			{ContainerPath: devShm, HostPath: devShm, SelinuxRelabel: false},
		}, c.linuxContainerMounts(hostIPC, specAttachments(pathBackedSandboxSpec())))
	})

	t.Run("other attachment mounts are added without a relabel unless the container mounts the target", func(t *testing.T) {
		c := newTestCRIService()
		// Only the pod shared files are skipped when the source is missing.
		c.os.(*ostesting.FakeOS).StatFn = exists()
		attachments := &apitypes.SandboxAttachments{Mounts: []*apitypes.Mount{
			{Type: "bind", Source: "/run/sandbox/data", Target: "/data"},
			{Type: "bind", Source: "/run/sandbox/cache", Target: "/cache"},
			{Type: "tmpfs", Source: "tmpfs", Target: "/scratch"},
			{Type: "bind", Source: "/run/sandbox/data", Target: "relative"},
			{Type: "bind", Source: "run/sandbox/data", Target: "/relative-source"},
		}}
		withMount := &runtime.ContainerConfig{
			Metadata: config.Metadata,
			Linux:    config.Linux,
			Mounts:   []*runtime.Mount{{ContainerPath: "/cache", HostPath: "/host/cache"}},
		}
		assert.Equal(t, []*runtime.Mount{
			{ContainerPath: "/data", HostPath: "/run/sandbox/data"},
		}, c.linuxContainerMounts(withMount, attachments))
	})
}
