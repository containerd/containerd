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

package sandbox

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	api "github.com/containerd/containerd/api/runtime/sandbox/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/containerd/containerd/v2/internal/cri/sandboxfiles"
)

const (
	testID    = "sandbox-id"
	testNetNS = "/var/run/netns/cni-test"
)

func namespace(t specs.LinuxNamespaceType, scope types.LinuxNamespace_Scope) *types.LinuxNamespace {
	return &types.LinuxNamespace{Type: string(t), Scope: scope}
}

const (
	sandboxScope   = types.LinuxNamespace_SCOPE_SANDBOX
	containerScope = types.LinuxNamespace_SCOPE_CONTAINER
	nodeScope      = types.LinuxNamespace_SCOPE_NODE
)

// testSandboxConfig is the config of a pod with its own network, UTS, IPC and
// PID namespaces, as CRI builds it.
func testSandboxConfig() *types.SandboxConfig {
	return &types.SandboxConfig{
		Hostname:  "pod-hostname",
		NetnsPath: testNetNS,
		Dns:       &types.SandboxConfig_DNS{Servers: []string{"10.0.0.10"}},
		Linux: &types.LinuxSandboxConfig{
			HostCgroupParent:    "/kubepods/pod",
			SelinuxProcessLabel: "system_u:system_r:container_t:s0:c1,c2",
			SelinuxMountLabel:   "system_u:object_r:container_file_t:s0:c1,c2",
			Namespaces: []*types.LinuxNamespace{
				namespace(specs.NetworkNamespace, sandboxScope),
				namespace(specs.UTSNamespace, sandboxScope),
				namespace(specs.IPCNamespace, sandboxScope),
				namespace(specs.PIDNamespace, sandboxScope),
			},
		},
	}
}

// setScope sets the scope of a namespace type, adding the entry if needed.
func setScope(sc *types.SandboxConfig, t specs.LinuxNamespaceType, scope types.LinuxNamespace_Scope) {
	for _, ns := range sc.Linux.Namespaces {
		if ns.Type == string(t) {
			ns.Scope = scope
			return
		}
	}
	sc.Linux.Namespaces = append(sc.Linux.Namespaces, namespace(t, scope))
}

func hostNetwork(sc *types.SandboxConfig) {
	sc.Hostname = ""
	sc.NetnsPath = ""
	setScope(sc, specs.NetworkNamespace, nodeScope)
	setScope(sc, specs.UTSNamespace, nodeScope)
}

func createRequest(t *testing.T, sc *types.SandboxConfig, rc *types.RuncSandboxConfig) *api.CreateSandboxRequest {
	t.Helper()
	req := &api.CreateSandboxRequest{
		SandboxID:  testID,
		BundlePath: "/bundle",
		Sandbox:    &types.Sandbox{SandboxID: testID, Config: sc},
	}
	if rc != nil {
		any, err := typeurl.MarshalAnyToProto(rc)
		require.NoError(t, err)
		req.Sandbox.Extensions = map[string]*anypb.Any{runcConfigKey: any}
	}
	return req
}

func sysctls(s map[string]string) *types.RuncSandboxConfig {
	return &types.RuncSandboxConfig{Sysctls: s}
}

func TestConfigFromRequest(t *testing.T) {
	t.Run("the sandbox config is required", func(t *testing.T) {
		_, err := ConfigFromRequest(createRequest(t, nil, nil))
		assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	})

	t.Run("pod namespaces", func(t *testing.T) {
		cfg, err := ConfigFromRequest(createRequest(t, testSandboxConfig(), nil))
		require.NoError(t, err)
		assert.Equal(t, testID, cfg.ID)
		assert.Equal(t, "pod-hostname", cfg.Hostname)
		assert.False(t, cfg.HostNetwork)
		assert.False(t, cfg.HostIPC)
		assert.False(t, cfg.HostPID)
		assert.True(t, cfg.SharedPID)
		assert.False(t, cfg.UserNS)
		assert.Equal(t, testNetNS, cfg.NetNSPath)
		assert.Equal(t, "/kubepods/pod", cfg.CgroupParent)
		assert.Equal(t, []string{"10.0.0.10"}, cfg.DNS.GetServers())
		assert.EqualValues(t, sandboxfiles.DefaultShmSize, cfg.ShmSize)
		assert.Equal(t, initOOMScoreAdj, cfg.OOMScoreAdj)
		assert.Equal(t, "system_u:system_r:container_t:s0:c1,c2", cfg.SelinuxProcessLabel)
		assert.Equal(t, "system_u:object_r:container_file_t:s0:c1,c2", cfg.SelinuxMountLabel)
		assert.Empty(t, cfg.Sysctls, "the caller resolves the defaults")
	})

	t.Run("runc config", func(t *testing.T) {
		oomScoreAdj := int32(-500)
		rc := &types.RuncSandboxConfig{
			Sysctls:     map[string]string{"net.ipv4.ip_unprivileged_port_start": "0"},
			OomScoreAdj: &oomScoreAdj,
		}
		cfg, err := ConfigFromRequest(createRequest(t, testSandboxConfig(), rc))
		require.NoError(t, err)
		assert.Equal(t, rc.Sysctls, cfg.Sysctls)
		assert.Equal(t, -500, cfg.OOMScoreAdj)
	})

	t.Run("shm size", func(t *testing.T) {
		sc := testSandboxConfig()
		size := uint64(1 << 20)
		sc.Linux.DevShmSizeBytes = &size
		cfg, err := ConfigFromRequest(createRequest(t, sc, nil))
		require.NoError(t, err)
		assert.EqualValues(t, 1<<20, cfg.ShmSize)

		size = math.MaxInt64 + 1
		_, err = ConfigFromRequest(createRequest(t, sc, nil))
		assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	})

	t.Run("no linux config", func(t *testing.T) {
		cfg, err := ConfigFromRequest(createRequest(t, &types.SandboxConfig{NetnsPath: testNetNS}, nil))
		require.NoError(t, err)
		assert.EqualValues(t, sandboxfiles.DefaultShmSize, cfg.ShmSize)
		assert.False(t, cfg.HostNetwork || cfg.HostIPC || cfg.HostPID || cfg.SharedPID || cfg.UserNS)
	})

	t.Run("pod network requires a network namespace path", func(t *testing.T) {
		sc := testSandboxConfig()
		sc.NetnsPath = ""
		_, err := ConfigFromRequest(createRequest(t, sc, nil))
		assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	})

	t.Run("host network", func(t *testing.T) {
		sc := testSandboxConfig()
		hostNetwork(sc)
		cfg, err := ConfigFromRequest(createRequest(t, sc, nil))
		require.NoError(t, err)
		assert.True(t, cfg.HostNetwork)
		assert.Empty(t, cfg.NetNSPath)

		_, err = ConfigFromRequest(createRequest(t, sc, sysctls(map[string]string{"net.ipv4.ip_forward": "1"})))
		assert.ErrorIs(t, err, errdefs.ErrInvalidArgument, "a net sysctl would change the host")

		sc.Hostname = "pod-hostname"
		_, err = ConfigFromRequest(createRequest(t, sc, nil))
		assert.ErrorIs(t, err, errdefs.ErrInvalidArgument, "the pod has the hostname of the node")
	})

	t.Run("host ipc", func(t *testing.T) {
		sc := testSandboxConfig()
		setScope(sc, specs.IPCNamespace, nodeScope)
		cfg, err := ConfigFromRequest(createRequest(t, sc, nil))
		require.NoError(t, err)
		assert.True(t, cfg.HostIPC)

		_, err = ConfigFromRequest(createRequest(t, sc, sysctls(map[string]string{"kernel.shm_rmid_forced": "1"})))
		assert.ErrorIs(t, err, errdefs.ErrInvalidArgument, "an IPC sysctl would change the host")
	})

	t.Run("pid namespace", func(t *testing.T) {
		sc := testSandboxConfig()
		setScope(sc, specs.PIDNamespace, nodeScope)
		cfg, err := ConfigFromRequest(createRequest(t, sc, nil))
		require.NoError(t, err)
		assert.True(t, cfg.HostPID)
		assert.False(t, cfg.SharedPID)

		setScope(sc, specs.PIDNamespace, containerScope)
		cfg, err = ConfigFromRequest(createRequest(t, sc, nil))
		require.NoError(t, err)
		assert.False(t, cfg.HostPID)
		assert.False(t, cfg.SharedPID)
	})

	t.Run("unlisted namespaces", func(t *testing.T) {
		sc := testSandboxConfig()
		sc.Linux.Namespaces = nil
		cfg, err := ConfigFromRequest(createRequest(t, sc, nil))
		require.NoError(t, err)
		assert.False(t, cfg.HostNetwork)
		assert.False(t, cfg.HostIPC)
		assert.False(t, cfg.HostPID)
		assert.False(t, cfg.SharedPID, "each container gets its own PID namespace")
		assert.False(t, cfg.UserNS)
	})

	t.Run("invalid namespaces", func(t *testing.T) {
		for name, tc := range map[string]struct {
			ns      *types.LinuxNamespace
			wantErr error
		}{
			"listed twice":             {namespace(specs.IPCNamespace, sandboxScope), errdefs.ErrInvalidArgument},
			"no scope":                 {&types.LinuxNamespace{Type: "user"}, errdefs.ErrInvalidArgument},
			"container user namespace": {namespace(specs.UserNamespace, containerScope), errdefs.ErrInvalidArgument},
			"unknown type":             {namespace(specs.CgroupNamespace, sandboxScope), errdefs.ErrNotImplemented},
			"existing namespace":       {&types.LinuxNamespace{Type: "user", Scope: sandboxScope, Path: "/proc/1/ns/user"}, errdefs.ErrNotImplemented},
		} {
			sc := testSandboxConfig()
			sc.Linux.Namespaces = append(sc.Linux.Namespaces, tc.ns)
			_, err := ConfigFromRequest(createRequest(t, sc, nil))
			assert.ErrorIs(t, err, tc.wantErr, name)
		}

		sc := testSandboxConfig()
		setScope(sc, specs.UTSNamespace, nodeScope)
		_, err := ConfigFromRequest(createRequest(t, sc, nil))
		assert.ErrorIs(t, err, errdefs.ErrNotImplemented, "the UTS namespace follows the network namespace")
	})

	t.Run("sysctls", func(t *testing.T) {
		// kubelet passes sysctl names with either separator through as
		// written; they are classified and kept in dotted form.
		rc := sysctls(map[string]string{"net/ipv4/ping_group_range": "1 1", "kernel/shm_rmid_forced": "1", "fs.mqueue.msg_max": "20"})
		cfg, err := ConfigFromRequest(createRequest(t, testSandboxConfig(), rc))
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"net.ipv4.ping_group_range": "1 1",
			"kernel.shm_rmid_forced":    "1",
			"fs.mqueue.msg_max":         "20",
		}, cfg.Sysctls)

		sc := testSandboxConfig()
		setScope(sc, specs.IPCNamespace, nodeScope)
		_, err = ConfigFromRequest(createRequest(t, sc, rc))
		assert.ErrorIs(t, err, errdefs.ErrInvalidArgument, "an IPC sysctl would change the host, however it is spelled")

		// One sysctl under both spellings does not have a single value to apply.
		rc = sysctls(map[string]string{"net.ipv4.ip_forward": "1", "net/ipv4/ip_forward": "0"})
		_, err = ConfigFromRequest(createRequest(t, testSandboxConfig(), rc))
		assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	})

	t.Run("user namespace", func(t *testing.T) {
		mapping := func(containerID, hostID, size uint32) []*types.LinuxSandboxConfig_IDMapping {
			return []*types.LinuxSandboxConfig_IDMapping{{ContainerID: containerID, HostID: hostID, Size: size}}
		}
		valid := mapping(0, 100000, 65536)
		sc := testSandboxConfig()
		setScope(sc, specs.UserNamespace, sandboxScope)
		sc.Linux.UidMappings, sc.Linux.GidMappings = valid, mapping(0, 200000, 65536)
		cfg, err := ConfigFromRequest(createRequest(t, sc, nil))
		require.NoError(t, err)
		assert.True(t, cfg.UserNS)
		assert.Equal(t, specs.LinuxIDMapping{HostID: 100000, Size: 65536}, cfg.UIDMapping)
		assert.Equal(t, specs.LinuxIDMapping{HostID: 200000, Size: 65536}, cfg.GIDMapping)

		for name, m := range map[string][2][]*types.LinuxSandboxConfig_IDMapping{
			"no mapping":              {},
			"two uid mappings":        {append(mapping(0, 100000, 65536), mapping(65536, 300000, 1)...), valid},
			"no root":                 {mapping(1, 100000, 65536), valid},
			"init user is not mapped": {valid, mapping(0, 100000, 65535)},
		} {
			sc.Linux.UidMappings, sc.Linux.GidMappings = m[0], m[1]
			_, err := ConfigFromRequest(createRequest(t, sc, nil))
			assert.ErrorIs(t, err, errdefs.ErrInvalidArgument, name)
		}

		sc.Linux.UidMappings, sc.Linux.GidMappings = valid, valid
		hostNetwork(sc)
		cfg, err = ConfigFromRequest(createRequest(t, sc, nil))
		require.NoError(t, err)
		assert.True(t, cfg.UserNS, "with the host network")

		setScope(sc, specs.UserNamespace, nodeScope)
		cfg, err = ConfigFromRequest(createRequest(t, sc, nil))
		require.NoError(t, err)
		assert.False(t, cfg.UserNS)
	})

	t.Run("rejected sysctls", func(t *testing.T) {
		for _, key := range []string{"user.max_user_namespaces", "vm.swappiness", "."} {
			_, err := ConfigFromRequest(createRequest(t, testSandboxConfig(), sysctls(map[string]string{key: "10"})))
			assert.ErrorIs(t, err, errdefs.ErrInvalidArgument, key)
		}
	})

	t.Run("hostname defaults to the node hostname", func(t *testing.T) {
		sc := testSandboxConfig()
		sc.Hostname = ""
		cfg, err := ConfigFromRequest(createRequest(t, sc, nil))
		require.NoError(t, err)
		hostname, err := os.Hostname()
		require.NoError(t, err)
		assert.Equal(t, hostname, cfg.Hostname)
	})
}

func TestSandboxAttachments(t *testing.T) {
	pins := Pins{IPC: "/bundle/ns/ipc", UTS: "/bundle/ns/uts"}
	ns := func(t specs.LinuxNamespaceType, scope types.LinuxNamespace_Scope, path string) *types.LinuxNamespace {
		return &types.LinuxNamespace{Type: string(t), Scope: scope, Path: path}
	}
	for name, tc := range map[string]struct {
		cfg      *Config
		pins     Pins
		expected []*types.LinuxNamespace
	}{
		"pod namespaces": {
			cfg:  &Config{NetNSPath: testNetNS},
			pins: pins,
			expected: []*types.LinuxNamespace{
				ns(specs.NetworkNamespace, sandboxScope, testNetNS),
				ns(specs.IPCNamespace, sandboxScope, pins.IPC),
				ns(specs.UTSNamespace, sandboxScope, pins.UTS),
				ns(specs.UserNamespace, nodeScope, ""),
				ns(specs.PIDNamespace, containerScope, ""),
			},
		},
		"shared PID and user namespaces": {
			cfg:  &Config{NetNSPath: testNetNS, SharedPID: true, UserNS: true},
			pins: Pins{IPC: pins.IPC, UTS: pins.UTS, PID: "/proc/42/ns/pid", User: "/bundle/ns/user"},
			expected: []*types.LinuxNamespace{
				ns(specs.NetworkNamespace, sandboxScope, testNetNS),
				ns(specs.IPCNamespace, sandboxScope, pins.IPC),
				ns(specs.UTSNamespace, sandboxScope, pins.UTS),
				ns(specs.UserNamespace, sandboxScope, "/bundle/ns/user"),
				ns(specs.PIDNamespace, sandboxScope, "/proc/42/ns/pid"),
			},
		},
		"host network": {
			cfg:  &Config{HostNetwork: true},
			pins: Pins{IPC: pins.IPC},
			expected: []*types.LinuxNamespace{
				ns(specs.NetworkNamespace, nodeScope, ""),
				ns(specs.IPCNamespace, sandboxScope, pins.IPC),
				ns(specs.UTSNamespace, nodeScope, ""),
				ns(specs.UserNamespace, nodeScope, ""),
				ns(specs.PIDNamespace, containerScope, ""),
			},
		},
		"host IPC": {
			cfg:  &Config{NetNSPath: testNetNS, HostIPC: true},
			pins: Pins{UTS: pins.UTS},
			expected: []*types.LinuxNamespace{
				ns(specs.NetworkNamespace, sandboxScope, testNetNS),
				ns(specs.IPCNamespace, nodeScope, ""),
				ns(specs.UTSNamespace, sandboxScope, pins.UTS),
				ns(specs.UserNamespace, nodeScope, ""),
				ns(specs.PIDNamespace, containerScope, ""),
			},
		},
		"user namespace with a PID namespace for each container": {
			cfg:  &Config{NetNSPath: testNetNS, UserNS: true},
			pins: Pins{IPC: pins.IPC, UTS: pins.UTS, User: "/bundle/ns/user"},
			expected: []*types.LinuxNamespace{
				ns(specs.NetworkNamespace, sandboxScope, testNetNS),
				ns(specs.IPCNamespace, sandboxScope, pins.IPC),
				ns(specs.UTSNamespace, sandboxScope, pins.UTS),
				ns(specs.UserNamespace, sandboxScope, "/bundle/ns/user"),
				ns(specs.PIDNamespace, containerScope, ""),
			},
		},
		"namespaces of the node": {
			cfg: &Config{HostNetwork: true, HostIPC: true, HostPID: true},
			expected: []*types.LinuxNamespace{
				ns(specs.NetworkNamespace, nodeScope, ""),
				ns(specs.IPCNamespace, nodeScope, ""),
				ns(specs.UTSNamespace, nodeScope, ""),
				ns(specs.UserNamespace, nodeScope, ""),
				ns(specs.PIDNamespace, nodeScope, ""),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			mounts := []*types.Mount{{Type: "bind", Source: "/bundle/hosts", Target: "/etc/hosts"}}
			got := sandboxAttachments(tc.cfg, tc.pins, mounts)
			expected := &types.SandboxAttachments{Mounts: mounts, LinuxNamespaces: tc.expected}
			assert.True(t, proto.Equal(expected, got), "expected %v, got %v", expected, got)
		})
	}
}

func TestSysctlKey(t *testing.T) {
	// Either separator, as in sysctl.d(5): the first one separates the
	// components. The dotted form is what runc applies.
	for key, want := range map[string]string{
		"net.ipv4.ip_unprivileged_port_start": "net.ipv4.ip_unprivileged_port_start",
		"net/ipv4/ip_unprivileged_port_start": "net.ipv4.ip_unprivileged_port_start",
		"kernel/shm_rmid_forced":              "kernel.shm_rmid_forced",
	} {
		dotted, err := sysctlKey(key)
		require.NoError(t, err, "key %q", key)
		assert.Equal(t, want, dotted, "key %q", key)
	}

	// A name containing the other character, such as a VLAN interface,
	// would make runc set the wrong file.
	for _, key := range []string{"net.ipv4.conf.eth0/100.rp_filter", "net/ipv4/conf/eth0.100/rp_filter"} {
		_, err := sysctlKey(key)
		assert.ErrorIs(t, err, errdefs.ErrNotImplemented, "key %q", key)
	}

	// No component may be empty, "." or "..", nor hold a NUL byte.
	for _, key := range []string{"", ".", "..", "/", "net.", ".net.ipv4.ip_forward", "net..ipv4.ip_forward", "net/../kernel/shm_rmid_forced", "net.\x00"} {
		_, err := sysctlKey(key)
		assert.ErrorIs(t, err, errdefs.ErrInvalidArgument, "key %q", key)
	}
}

// FuzzSysctlKey checks that an accepted key names a plain path under
// /proc/sys once runc maps its dots to slashes.
func FuzzSysctlKey(f *testing.F) {
	for _, key := range []string{"net.ipv4.ip_forward", "net/ipv4/ip_forward", "net/ipv4/conf/eth0.100/rp_filter", "net./../kernel.shm_rmid_forced", "kernel.shm_rmid_forced"} {
		f.Add(key)
	}
	f.Fuzz(func(t *testing.T, key string) {
		dotted, err := sysctlKey(key)
		if err != nil {
			return
		}
		p := "/proc/sys/" + strings.ReplaceAll(dotted, ".", "/")
		if filepath.Clean(p) != p || strings.ContainsRune(p, 0) {
			t.Fatalf("key %q is accepted as %q, which names %q", key, dotted, p)
		}
	})
}

func TestValidateSysctl(t *testing.T) {
	for _, tc := range []struct {
		key                          string
		hostNetwork, hostIPC, userNS bool
		dotted                       string
	}{
		{key: "net.ipv4.ip_forward", dotted: "net.ipv4.ip_forward"},
		{key: "kernel.shm_rmid_forced", dotted: "kernel.shm_rmid_forced"},
		{key: "kernel.sem", dotted: "kernel.sem"},
		{key: "fs.mqueue.msg_max", dotted: "fs.mqueue.msg_max"},
		{key: "kernel.msgmax", dotted: "kernel.msgmax"},
		{key: "kernel.shmmax", dotted: "kernel.shmmax"},
		{key: "kernel.domainname", dotted: "kernel.domainname"},
		{key: "kernel/shm_rmid_forced", dotted: "kernel.shm_rmid_forced"},
		// IPC sysctls are fine with the host network, net sysctls with the
		// host IPC namespace.
		{key: "kernel.shm_rmid_forced", hostNetwork: true, dotted: "kernel.shm_rmid_forced"},
		{key: "net.ipv4.ip_forward", hostIPC: true, dotted: "net.ipv4.ip_forward"},
		{key: "user.max_user_namespaces", userNS: true, dotted: "user.max_user_namespaces"},
	} {
		dotted, err := validateSysctl(tc.key, tc.hostNetwork, tc.hostIPC, tc.userNS)
		require.NoError(t, err, "key %q", tc.key)
		assert.Equal(t, tc.dotted, dotted, "key %q", tc.key)
	}

	for _, tc := range []struct {
		key                  string
		hostNetwork, hostIPC bool
		wantErr              error
	}{
		{key: "net.ipv4.ip_forward", hostNetwork: true, wantErr: errdefs.ErrInvalidArgument},
		{key: "net/ipv4/ip_forward", hostNetwork: true, wantErr: errdefs.ErrInvalidArgument},
		// The UTS namespace is shared with the host along with the network one.
		{key: "kernel.domainname", hostNetwork: true, wantErr: errdefs.ErrInvalidArgument},
		// The pod hostname sets it; runc rejects the sysctl as conflicting.
		{key: "kernel.hostname", wantErr: errdefs.ErrInvalidArgument},
		{key: "kernel.shm_rmid_forced", hostIPC: true, wantErr: errdefs.ErrInvalidArgument},
		{key: "kernel/shm_rmid_forced", hostIPC: true, wantErr: errdefs.ErrInvalidArgument},
		{key: "kernel.msgmax", hostIPC: true, wantErr: errdefs.ErrInvalidArgument},
		{key: "fs.mqueue.msg_max", hostIPC: true, wantErr: errdefs.ErrInvalidArgument},
		// Only the IPC sysctls runc lists are accepted.
		{key: "kernel.sem_next_id", wantErr: errdefs.ErrInvalidArgument},
		{key: "kernel.shm_next_id", wantErr: errdefs.ErrInvalidArgument},
		{key: "kernel.msg_next_id", wantErr: errdefs.ErrInvalidArgument},
		{key: "net/ipv4/conf/eth0.100/rp_filter", wantErr: errdefs.ErrNotImplemented},
		{key: "user.max_user_namespaces", wantErr: errdefs.ErrInvalidArgument},
		{key: "vm.swappiness", wantErr: errdefs.ErrInvalidArgument},
		{key: "net.\x00", wantErr: errdefs.ErrInvalidArgument},
	} {
		_, err := validateSysctl(tc.key, tc.hostNetwork, tc.hostIPC, false)
		assert.ErrorIs(t, err, tc.wantErr, "key %q, host network %v, host IPC %v", tc.key, tc.hostNetwork, tc.hostIPC)
	}
}
