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
	"fmt"
	"math"
	"os"
	"strings"

	api "github.com/containerd/containerd/api/runtime/sandbox/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/errdefs"
	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/containerd/containerd/v2/internal/cri/sandboxfiles"
)

// Config is what the sandbox shim needs to know about a pod. It is derived
// from the SandboxConfig and the RuncSandboxConfig of the create request.
type Config struct {
	// ID is the sandbox id.
	ID string
	// Hostname is the pod hostname, the node hostname when the pod sets none.
	Hostname string
	// HostNetwork means the pod uses the host network and UTS namespaces; the
	// sandbox then holds neither and NetNSPath is empty.
	HostNetwork bool
	// HostIPC means the pod uses the host IPC namespace and the host /dev/shm.
	HostIPC bool
	// HostPID means the containers of the pod use the host PID namespace.
	HostPID bool
	// SharedPID means the pod asked for one PID namespace shared by its
	// containers (shareProcessNamespace); containerd-sandbox-init is then
	// run as its PID 1 (see initProcess).
	SharedPID bool
	// NetNSPath is the network namespace CRI created for the pod.
	NetNSPath string
	// UserNS means the pod has a user namespace. CRI creates it as the owner
	// of NetNSPath, and runc creates it for a pod that uses the host network.
	UserNS bool
	// UIDMapping and GIDMapping are the ID mappings of the pod user namespace.
	UIDMapping specs.LinuxIDMapping
	GIDMapping specs.LinuxIDMapping
	// Sysctls are the namespaced sysctls to apply, as resolved by the caller.
	Sysctls map[string]string
	// OOMScoreAdj is the oom_score_adj of the setup runc container.
	OOMScoreAdj int
	// SelinuxProcessLabel and SelinuxMountLabel are the SELinux labels of the
	// setup runc container. The process label is empty for a privileged pod.
	SelinuxProcessLabel string
	SelinuxMountLabel   string
	// CgroupParent is the pod cgroup as a cgroup v2 group path. The sandbox
	// reports its metrics and places the setup runc container under it.
	// kubelet spells it that way with both cgroup drivers: the systemd
	// driver hands over the expanded slice path, which CRI shortens to its
	// base for runc.
	CgroupParent string
	// DNS is the pod DNS configuration; nil means the host resolv.conf.
	DNS *types.SandboxConfig_DNS
	// ShmSize is the size of the pod /dev/shm tmpfs.
	ShmSize int64
}

// runcConfigKey is the key of a RuncSandboxConfig in Sandbox.extensions.
const runcConfigKey = "containerd.types.RuncSandboxConfig"

// ConfigFromRequest derives the sandbox configuration from the SandboxConfig
// and the RuncSandboxConfig of a create request. It rejects what this shim
// does not support yet with ErrNotImplemented so the error is explicit rather
// than a pod that silently lacks isolation.
func ConfigFromRequest(r *api.CreateSandboxRequest) (*Config, error) {
	id := r.GetSandboxID()
	sc := r.GetSandbox().GetConfig()
	if sc == nil {
		return nil, fmt.Errorf("sandbox %q: no sandbox config; %s needs a containerd that sends it: %w", id, BinaryName, errdefs.ErrInvalidArgument)
	}
	// A caller without sysctls or an OOM score to set can leave the
	// extension out.
	var rc types.RuncSandboxConfig
	if ext := r.GetSandbox().GetExtensions()[runcConfigKey]; ext != nil {
		if err := ext.UnmarshalTo(&rc); err != nil {
			return nil, fmt.Errorf("sandbox %q: extension %s is not a RuncSandboxConfig: %v: %w", id, runcConfigKey, err, errdefs.ErrInvalidArgument)
		}
	}
	return buildConfig(id, sc, &rc)
}

func buildConfig(id string, sc *types.SandboxConfig, rc *types.RuncSandboxConfig) (*Config, error) {
	lc := sc.GetLinux()
	scopes, err := namespaceScopes(lc.GetNamespaces())
	if err != nil {
		return nil, fmt.Errorf("sandbox %q: %w", id, err)
	}
	cfg := &Config{
		ID:           id,
		Hostname:     sc.GetHostname(),
		HostNetwork:  scopes[specs.NetworkNamespace] == types.LinuxNamespace_SCOPE_NODE,
		HostIPC:      scopes[specs.IPCNamespace] == types.LinuxNamespace_SCOPE_NODE,
		HostPID:      scopes[specs.PIDNamespace] == types.LinuxNamespace_SCOPE_NODE,
		SharedPID:    scopes[specs.PIDNamespace] == types.LinuxNamespace_SCOPE_SANDBOX,
		NetNSPath:    sc.GetNetnsPath(),
		CgroupParent: lc.GetHostCgroupParent(),
		DNS:          sc.GetDns(),
		ShmSize:      sandboxfiles.DefaultShmSize,
		OOMScoreAdj:  initOOMScoreAdj,

		SelinuxProcessLabel: lc.GetSelinuxProcessLabel(),
		SelinuxMountLabel:   lc.GetSelinuxMountLabel(),
	}
	if lc != nil && lc.DevShmSizeBytes != nil {
		if lc.GetDevShmSizeBytes() > math.MaxInt64 {
			return nil, fmt.Errorf("sandbox %q: /dev/shm size %d is too large: %w", id, lc.GetDevShmSizeBytes(), errdefs.ErrInvalidArgument)
		}
		cfg.ShmSize = int64(lc.GetDevShmSizeBytes())
	}
	if rc.OomScoreAdj != nil {
		cfg.OOMScoreAdj = int(rc.GetOomScoreAdj())
	}

	if scopes[specs.UserNamespace] == types.LinuxNamespace_SCOPE_SANDBOX {
		if cfg.UIDMapping, err = podIDMapping(lc.GetUidMappings()); err != nil {
			return nil, fmt.Errorf("sandbox %q: uid mapping of the user namespace: %w", id, err)
		}
		if cfg.GIDMapping, err = podIDMapping(lc.GetGidMappings()); err != nil {
			return nil, fmt.Errorf("sandbox %q: gid mapping of the user namespace: %w", id, err)
		}
		cfg.UserNS = true
	}

	if cfg.HostNetwork {
		cfg.NetNSPath = ""
	} else if cfg.NetNSPath == "" {
		return nil, fmt.Errorf("sandbox %q: no network namespace path for a pod with its own network namespace: %w", id, errdefs.ErrInvalidArgument)
	}

	if cfg.HostNetwork && cfg.Hostname != "" {
		// A pod in the host network also uses the UTS namespace of the node.
		return nil, fmt.Errorf("sandbox %q: hostname %q for a pod in the host network: %w", id, cfg.Hostname, errdefs.ErrInvalidArgument)
	}
	if cfg.Hostname == "" {
		hostname, err := os.Hostname()
		if err != nil {
			return nil, fmt.Errorf("sandbox %q: failed to get the node hostname: %w", id, err)
		}
		cfg.Hostname = hostname
	}

	if cfg.Sysctls, err = validateSysctls(rc.GetSysctls(), cfg.HostNetwork, cfg.HostIPC, cfg.UserNS); err != nil {
		return nil, fmt.Errorf("sandbox %q: %w", id, err)
	}
	return cfg, nil
}

// namespaceScopes returns the scope of each namespace type that a pod lists.
// A type that is not listed gets the default in buildConfig: a network or
// IPC namespace is the pod's own, a UTS namespace follows the network
// namespace, each container gets its own PID namespace and a user namespace
// is the node's.
func namespaceScopes(namespaces []*types.LinuxNamespace) (map[specs.LinuxNamespaceType]types.LinuxNamespace_Scope, error) {
	scopes := make(map[specs.LinuxNamespaceType]types.LinuxNamespace_Scope)
	for _, ns := range namespaces {
		t := specs.LinuxNamespaceType(ns.GetType())
		switch t {
		case specs.NetworkNamespace, specs.UTSNamespace, specs.IPCNamespace, specs.PIDNamespace, specs.UserNamespace:
		default:
			return nil, fmt.Errorf("namespace type %q is not supported by %s: %w", t, BinaryName, errdefs.ErrNotImplemented)
		}
		if _, ok := scopes[t]; ok {
			return nil, fmt.Errorf("namespace %q is listed more than once: %w", t, errdefs.ErrInvalidArgument)
		}
		switch ns.GetScope() {
		case types.LinuxNamespace_SCOPE_SANDBOX, types.LinuxNamespace_SCOPE_NODE:
		case types.LinuxNamespace_SCOPE_CONTAINER:
			if t != specs.PIDNamespace {
				return nil, fmt.Errorf("scope %s of namespace %q is not valid for a pod sandbox: %w", ns.GetScope(), t, errdefs.ErrInvalidArgument)
			}
		default:
			return nil, fmt.Errorf("namespace %q does not have a scope: %w", t, errdefs.ErrInvalidArgument)
		}
		if ns.GetPath() != "" {
			return nil, fmt.Errorf("joining the existing %q namespace %s is not supported by %s: %w", t, ns.GetPath(), BinaryName, errdefs.ErrNotImplemented)
		}
		scopes[t] = ns.GetScope()
	}
	node := types.LinuxNamespace_SCOPE_NODE
	if uts, ok := scopes[specs.UTSNamespace]; ok && (uts == node) != (scopes[specs.NetworkNamespace] == node) {
		return nil, fmt.Errorf("a UTS namespace with a scope other than the network namespace's is not supported by %s: %w", BinaryName, errdefs.ErrNotImplemented)
	}
	return scopes, nil
}

// ipcSysctls are the IPC namespace sysctls runc accepts, besides fs.mqueue.*.
var ipcSysctls = map[string]bool{
	"kernel.msgmax":          true,
	"kernel.msgmnb":          true,
	"kernel.msgmni":          true,
	"kernel.sem":             true,
	"kernel.shmall":          true,
	"kernel.shmmax":          true,
	"kernel.shmmni":          true,
	"kernel.shm_rmid_forced": true,
}

// validateSysctl accepts the sysctls runc applies to the setup runc container
// (see runcSpec) and rejects the rest before runc runs so that the pod gets a
// clear error. It follows runc's rules: net.* needs the pod network
// namespace, the IPC sysctls runc lists need the pod IPC namespace, and
// kernel.domainname needs the pod UTS namespace. user.* needs the pod user
// namespace and runc 1.4 or newer. kernel.hostname conflicts with the pod
// hostname, and runc rejects any other sysctl as not namespaced. It returns
// the key in dotted form (see sysctlKey).
func validateSysctl(key string, hostNetwork, hostIPC, userNS bool) (string, error) {
	dotted, err := sysctlKey(key)
	if err != nil {
		return "", err
	}
	switch {
	case strings.HasPrefix(dotted, "net."):
		if hostNetwork {
			return "", fmt.Errorf("sysctl %q is not allowed for a pod using the host network: %w", key, errdefs.ErrInvalidArgument)
		}
	case ipcSysctls[dotted], strings.HasPrefix(dotted, "fs.mqueue."):
		if hostIPC {
			return "", fmt.Errorf("sysctl %q is not allowed for a pod using the host IPC namespace: %w", key, errdefs.ErrInvalidArgument)
		}
	case dotted == "kernel.domainname":
		if hostNetwork {
			return "", fmt.Errorf("sysctl %q is not allowed for a pod using the host network (and UTS) namespace: %w", key, errdefs.ErrInvalidArgument)
		}
	case dotted == "kernel.hostname":
		return "", fmt.Errorf("sysctl %q is not allowed: the pod hostname sets it: %w", key, errdefs.ErrInvalidArgument)
	case strings.HasPrefix(dotted, "user."):
		if !userNS {
			return "", fmt.Errorf("sysctl %q is not allowed for a pod using the host user namespace: %w", key, errdefs.ErrInvalidArgument)
		}
	default:
		return "", fmt.Errorf("sysctl %q cannot be set for a pod: it is not namespaced, or runc does not allow it: %w", key, errdefs.ErrInvalidArgument)
	}
	return dotted, nil
}

// podIDMapping returns the ID mapping of a pod user namespace. The setup
// runc container runs as initUser, so the mapping must start at container ID
// 0 and include initUser. CRI accepts a single mapping.
func podIDMapping(m []*types.LinuxSandboxConfig_IDMapping) (specs.LinuxIDMapping, error) {
	if len(m) != 1 || m[0].GetContainerID() != 0 || m[0].GetSize() <= initUser {
		return specs.LinuxIDMapping{}, fmt.Errorf("need a single mapping of container ids 0 to %d or more, got %v: %w", initUser, m, errdefs.ErrInvalidArgument)
	}
	return specs.LinuxIDMapping{HostID: m[0].GetHostID(), Size: m[0].GetSize()}, nil
}

// validateSysctls validates the sysctls of a pod. The keys of the result are
// in dotted form. A sysctl under two spellings does not have a single value
// and is rejected.
func validateSysctls(sysctls map[string]string, hostNetwork, hostIPC, userNS bool) (map[string]string, error) {
	out := make(map[string]string, len(sysctls))
	for k, v := range sysctls {
		dotted, err := validateSysctl(k, hostNetwork, hostIPC, userNS)
		if err != nil {
			return nil, err
		}
		if _, ok := out[dotted]; ok {
			return nil, fmt.Errorf("sysctl %q is set more than once: %w", dotted, errdefs.ErrInvalidArgument)
		}
		out[dotted] = v
	}
	return out, nil
}

// sysctlKey returns a sysctl key, spelled as in sysctl.d(5) with either
// separator, in dotted form. A name containing the other separator (the VLAN
// interface of net/ipv4/conf/eth0.100/rp_filter) is rejected: runc maps every
// "." to "/", as it does for a pause sandbox.
func sysctlKey(key string) (string, error) {
	sep := "."
	if i := strings.IndexAny(key, "./"); i >= 0 && key[i] == '/' {
		sep = "/"
	}
	parts := strings.Split(key, sep)
	for _, c := range parts {
		if c == "" || c == "." || c == ".." || strings.ContainsRune(c, 0) {
			return "", fmt.Errorf("invalid sysctl key %q: %w", key, errdefs.ErrInvalidArgument)
		}
		if strings.ContainsAny(c, "./") {
			return "", fmt.Errorf("sysctl %q: a name containing %q is not supported, runc would set the wrong file: %w", key, c, errdefs.ErrNotImplemented)
		}
	}
	return strings.Join(parts, "."), nil
}

// sandboxAttachments are the shared files and the namespaces of the pod that
// CRI uses for each container. Every namespace type is listed: one that the
// sandbox holds with its path, one that the pod shares with the node, and
// the PID namespace of a pod that gives each container its own.
func sandboxAttachments(cfg *Config, pins Pins, mounts []*types.Mount) *types.SandboxAttachments {
	namespaces := []*types.LinuxNamespace{
		{Type: string(specs.NetworkNamespace), Path: cfg.NetNSPath},
		{Type: string(specs.IPCNamespace), Path: pins.IPC},
		{Type: string(specs.UTSNamespace), Path: pins.UTS},
		{Type: string(specs.UserNamespace), Path: pins.User},
		{Type: string(specs.PIDNamespace), Path: pins.PID},
	}
	for _, ns := range namespaces {
		switch {
		case ns.Path != "":
			ns.Scope = types.LinuxNamespace_SCOPE_SANDBOX
		case ns.Type == string(specs.PIDNamespace) && !cfg.HostPID:
			ns.Scope = types.LinuxNamespace_SCOPE_CONTAINER
		default:
			ns.Scope = types.LinuxNamespace_SCOPE_NODE
		}
	}
	return &types.SandboxAttachments{Mounts: mounts, LinuxNamespaces: namespaces}
}
