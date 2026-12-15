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
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	apitypes "github.com/containerd/containerd/api/types"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
)

func sandboxNamespace(typ string, scope apitypes.LinuxNamespace_Scope) *apitypes.LinuxNamespace {
	return &apitypes.LinuxNamespace{Type: typ, Scope: scope}
}

func TestBuildSandboxConfig(t *testing.T) {
	const (
		sandboxScope   = apitypes.LinuxNamespace_SCOPE_SANDBOX
		containerScope = apitypes.LinuxNamespace_SCOPE_CONTAINER
		nodeScope      = apitypes.LinuxNamespace_SCOPE_NODE
	)
	cpuLimit, memoryLimit, cpuShares := uint64(1500), uint64(1<<30), uint64(512)

	for name, tc := range map[string]struct {
		config       *runtime.PodSandboxConfig
		netns        string
		processLabel string
		mountLabel   string
		notLinux     bool
		expected     *apitypes.SandboxConfig
	}{
		"a pod with its own namespaces": {
			config: &runtime.PodSandboxConfig{
				Hostname: "pod",
				DnsConfig: &runtime.DNSConfig{
					Servers:  []string{"10.0.0.10"},
					Searches: []string{"svc.cluster.local"},
					Options:  []string{"ndots:5"},
				},
				Linux: &runtime.LinuxPodSandboxConfig{
					CgroupParent: "/kubepods/pod1",
					Resources: &runtime.LinuxContainerResources{
						CpuQuota:           150000,
						CpuPeriod:          100000,
						MemoryLimitInBytes: 1 << 30,
						CpuShares:          512,
					},
					SecurityContext: &runtime.LinuxSandboxSecurityContext{
						// CONTAINER applies to the PID namespace only.
						NamespaceOptions: &runtime.NamespaceOption{
							Pid: runtime.NamespaceMode_CONTAINER,
							Ipc: runtime.NamespaceMode_CONTAINER,
						},
					},
				},
			},
			netns:        "/var/run/netns/cni-1",
			processLabel: "system_u:system_r:container_t:s0:c1,c2",
			mountLabel:   "system_u:object_r:container_file_t:s0:c1,c2",
			expected: &apitypes.SandboxConfig{
				Hostname: "pod",
				Dns: &apitypes.SandboxConfig_DNS{
					Servers:  []string{"10.0.0.10"},
					Searches: []string{"svc.cluster.local"},
					Options:  []string{"ndots:5"},
				},
				Resources: &apitypes.SandboxConfig_Resources{
					CpuLimitMillis:   &cpuLimit,
					MemoryLimitBytes: &memoryLimit,
					CpuShares:        &cpuShares,
				},
				NetnsPath: "/var/run/netns/cni-1",
				Linux: &apitypes.LinuxSandboxConfig{
					HostCgroupParent:    "/kubepods/pod1",
					SelinuxProcessLabel: "system_u:system_r:container_t:s0:c1,c2",
					SelinuxMountLabel:   "system_u:object_r:container_file_t:s0:c1,c2",
					Namespaces: []*apitypes.LinuxNamespace{
						sandboxNamespace("network", sandboxScope),
						sandboxNamespace("uts", sandboxScope),
						sandboxNamespace("ipc", sandboxScope),
						sandboxNamespace("pid", containerScope),
					},
				},
			},
		},
		"a pod in the namespaces of the node": {
			config: &runtime.PodSandboxConfig{
				Linux: &runtime.LinuxPodSandboxConfig{
					SecurityContext: &runtime.LinuxSandboxSecurityContext{
						NamespaceOptions: &runtime.NamespaceOption{
							Network: runtime.NamespaceMode_NODE,
							Pid:     runtime.NamespaceMode_NODE,
							Ipc:     runtime.NamespaceMode_NODE,
						},
					},
				},
			},
			expected: &apitypes.SandboxConfig{
				Linux: &apitypes.LinuxSandboxConfig{
					Namespaces: []*apitypes.LinuxNamespace{
						sandboxNamespace("network", nodeScope),
						sandboxNamespace("uts", nodeScope),
						sandboxNamespace("ipc", nodeScope),
						sandboxNamespace("pid", nodeScope),
					},
				},
			},
		},
		"a pod with a shared pid namespace and a user namespace": {
			config: &runtime.PodSandboxConfig{
				Linux: &runtime.LinuxPodSandboxConfig{
					SecurityContext: &runtime.LinuxSandboxSecurityContext{
						NamespaceOptions: &runtime.NamespaceOption{
							Pid: runtime.NamespaceMode_POD,
							UsernsOptions: &runtime.UserNamespace{
								Mode: runtime.NamespaceMode_POD,
								Uids: []*runtime.IDMapping{{ContainerId: 0, HostId: 65536, Length: 65536}},
								Gids: []*runtime.IDMapping{{ContainerId: 0, HostId: 131072, Length: 65536}},
							},
						},
					},
				},
			},
			netns: "/var/run/netns/cni-1",
			expected: &apitypes.SandboxConfig{
				NetnsPath: "/var/run/netns/cni-1",
				Linux: &apitypes.LinuxSandboxConfig{
					Namespaces: []*apitypes.LinuxNamespace{
						sandboxNamespace("network", sandboxScope),
						sandboxNamespace("uts", sandboxScope),
						sandboxNamespace("ipc", sandboxScope),
						sandboxNamespace("pid", sandboxScope),
						sandboxNamespace("user", sandboxScope),
					},
					UidMappings: []*apitypes.LinuxSandboxConfig_IDMapping{{ContainerID: 0, HostID: 65536, Size: 65536}},
					GidMappings: []*apitypes.LinuxSandboxConfig_IDMapping{{ContainerID: 0, HostID: 131072, Size: 65536}},
				},
			},
		},
		"a user namespace of the node and a target pid namespace are not listed": {
			config: &runtime.PodSandboxConfig{
				Linux: &runtime.LinuxPodSandboxConfig{
					SecurityContext: &runtime.LinuxSandboxSecurityContext{
						NamespaceOptions: &runtime.NamespaceOption{
							Pid:           runtime.NamespaceMode_TARGET,
							UsernsOptions: &runtime.UserNamespace{Mode: runtime.NamespaceMode_NODE},
						},
					},
				},
			},
			expected: &apitypes.SandboxConfig{
				Linux: &apitypes.LinuxSandboxConfig{
					Namespaces: []*apitypes.LinuxNamespace{
						sandboxNamespace("network", sandboxScope),
						sandboxNamespace("uts", sandboxScope),
						sandboxNamespace("ipc", sandboxScope),
					},
				},
			},
		},
		"a privileged pod does not get a process label": {
			config: &runtime.PodSandboxConfig{
				Linux: &runtime.LinuxPodSandboxConfig{
					SecurityContext: &runtime.LinuxSandboxSecurityContext{Privileged: true},
				},
			},
			processLabel: "system_u:system_r:container_t:s0:c1,c2",
			mountLabel:   "system_u:object_r:container_file_t:s0:c1,c2",
			expected: &apitypes.SandboxConfig{
				Linux: &apitypes.LinuxSandboxConfig{
					SelinuxMountLabel: "system_u:object_r:container_file_t:s0:c1,c2",
					Namespaces: []*apitypes.LinuxNamespace{
						sandboxNamespace("network", sandboxScope),
						sandboxNamespace("uts", sandboxScope),
						sandboxNamespace("ipc", sandboxScope),
						sandboxNamespace("pid", sandboxScope),
					},
				},
			},
		},
		"a pod that is not on linux does not get a linux config": {
			config:   &runtime.PodSandboxConfig{Hostname: "pod"},
			netns:    "ns-guid",
			notLinux: true,
			expected: &apitypes.SandboxConfig{Hostname: "pod", NetnsPath: "ns-guid"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			meta := &sandboxstore.Metadata{Config: tc.config, NetNSPath: tc.netns, ProcessLabel: tc.processLabel}
			got := buildSandboxConfig(meta, tc.mountLabel, !tc.notLinux)
			assert.True(t, proto.Equal(tc.expected, got), "expected %v, got %v", tc.expected, got)
		})
	}
}

func TestBuildRuncSandboxConfig(t *testing.T) {
	enabled := &criconfig.Config{}
	enabled.EnableUnprivilegedPorts = true
	enabled.EnableUnprivilegedICMP = true
	pod := func(network runtime.NamespaceMode, userns bool, sysctls map[string]string) *runtime.PodSandboxConfig {
		ns := &runtime.NamespaceOption{Network: network}
		if userns {
			ns.UsernsOptions = &runtime.UserNamespace{Mode: runtime.NamespaceMode_POD}
		}
		return &runtime.PodSandboxConfig{Linux: &runtime.LinuxPodSandboxConfig{
			Sysctls:         sysctls,
			SecurityContext: &runtime.LinuxSandboxSecurityContext{NamespaceOptions: ns},
		}}
	}
	const ports, ping = "net.ipv4.ip_unprivileged_port_start", "net.ipv4.ping_group_range"

	for name, tc := range map[string]struct {
		config    *runtime.PodSandboxConfig
		criConfig *criconfig.Config
		inUserNS  bool
		expected  map[string]string
	}{
		"defaults are added to a pod with its own network": {
			config:    pod(runtime.NamespaceMode_POD, false, map[string]string{"kernel.shm_rmid_forced": "1"}),
			criConfig: enabled,
			expected:  map[string]string{"kernel.shm_rmid_forced": "1", ports: "0", ping: "0 2147483647"},
		},
		"the sysctls of the pod win over the defaults": {
			config:    pod(runtime.NamespaceMode_POD, false, map[string]string{ports: "1024", ping: "1 0"}),
			criConfig: enabled,
			expected:  map[string]string{ports: "1024", ping: "1 0"},
		},
		"a sysctl spelled with slashes wins over the defaults": {
			config:    pod(runtime.NamespaceMode_POD, false, map[string]string{"net/ipv4/ip_unprivileged_port_start": "1024", "net/ipv4/ping_group_range": "1 0"}),
			criConfig: enabled,
			expected:  map[string]string{"net/ipv4/ip_unprivileged_port_start": "1024", "net/ipv4/ping_group_range": "1 0"},
		},
		"defaults are not added to a host network pod": {
			config:    pod(runtime.NamespaceMode_NODE, false, nil),
			criConfig: enabled,
			expected:  map[string]string{},
		},
		"defaults are not added when they are disabled": {
			config:    pod(runtime.NamespaceMode_POD, false, nil),
			criConfig: &criconfig.Config{},
			expected:  map[string]string{},
		},
		"the ping range is not added to a pod with a user namespace": {
			config:    pod(runtime.NamespaceMode_POD, true, nil),
			criConfig: enabled,
			expected:  map[string]string{ports: "0"},
		},
		"the ping range is not added when containerd runs in a user namespace": {
			config:    pod(runtime.NamespaceMode_POD, false, nil),
			criConfig: enabled,
			inUserNS:  true,
			expected:  map[string]string{ports: "0"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := buildRuncSandboxConfig(tc.config, tc.criConfig, tc.inUserNS, -998)
			assert.Equal(t, tc.expected, got.GetSysctls())
			assert.Equal(t, int32(-998), got.GetOomScoreAdj())
		})
	}
}

func TestSandboxResources(t *testing.T) {
	shares, halfCPU := uint64(2), uint64(500)
	for name, tc := range map[string]struct {
		resources *runtime.LinuxContainerResources
		expected  *apitypes.SandboxConfig_Resources
	}{
		"no resources": {},
		"unset values": {resources: &runtime.LinuxContainerResources{}},
		"a quota without a period": {
			resources: &runtime.LinuxContainerResources{CpuQuota: 50000},
			expected:  &apitypes.SandboxConfig_Resources{CpuLimitMillis: &halfCPU},
		},
		"an unlimited quota": {resources: &runtime.LinuxContainerResources{CpuQuota: -1, CpuPeriod: 100000}},
		"shares only": {
			resources: &runtime.LinuxContainerResources{CpuShares: 2},
			expected:  &apitypes.SandboxConfig_Resources{CpuShares: &shares},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := sandboxResources(tc.resources)
			assert.True(t, proto.Equal(tc.expected, got), "expected %v, got %v", tc.expected, got)
		})
	}
}
