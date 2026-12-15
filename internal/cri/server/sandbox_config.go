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
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/containerd/typeurl/v2"
	runtimespec "github.com/opencontainers/runtime-spec/specs-go"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	apitypes "github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/core/sandbox"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
)

// buildSandboxConfig converts the CRI metadata of a pod into the config of
// its sandbox. linux reports whether the pod runs on Linux.
func buildSandboxConfig(meta *sandboxstore.Metadata, mountLabel string, linux bool) *apitypes.SandboxConfig {
	config := meta.Config
	sc := &apitypes.SandboxConfig{
		Hostname:  config.GetHostname(),
		NetnsPath: meta.NetNSPath,
	}
	if dns := config.GetDnsConfig(); dns != nil {
		sc.Dns = &apitypes.SandboxConfig_DNS{
			Servers:  dns.GetServers(),
			Searches: dns.GetSearches(),
			Options:  dns.GetOptions(),
		}
	}
	if linux {
		sc.Resources = sandboxResources(config.GetLinux().GetResources())

		nsOpts := config.GetLinux().GetSecurityContext().GetNamespaceOptions()
		// Only the PID namespace can be per container. The pod has its own
		// network and IPC namespaces unless it uses those of the node.
		podScope := func(mode runtime.NamespaceMode) apitypes.LinuxNamespace_Scope {
			if mode == runtime.NamespaceMode_NODE {
				return apitypes.LinuxNamespace_SCOPE_NODE
			}
			return apitypes.LinuxNamespace_SCOPE_SANDBOX
		}
		// A pod on the host network also uses the UTS namespace of the node.
		network := podScope(nsOpts.GetNetwork())
		// A privileged sandbox runs without an SELinux process label.
		processLabel := meta.ProcessLabel
		if config.GetLinux().GetSecurityContext().GetPrivileged() {
			processLabel = ""
		}
		lc := &apitypes.LinuxSandboxConfig{
			HostCgroupParent:    config.GetLinux().GetCgroupParent(),
			SelinuxProcessLabel: processLabel,
			SelinuxMountLabel:   mountLabel,
			Namespaces: []*apitypes.LinuxNamespace{
				{Type: string(runtimespec.NetworkNamespace), Scope: network},
				{Type: string(runtimespec.UTSNamespace), Scope: network},
				{Type: string(runtimespec.IPCNamespace), Scope: podScope(nsOpts.GetIpc())},
			},
		}
		// TARGET shares the PID namespace of another container. It does not
		// apply to a pod.
		if pid := nsOpts.GetPid(); pid != runtime.NamespaceMode_TARGET {
			lc.Namespaces = append(lc.Namespaces, &apitypes.LinuxNamespace{
				Type:  string(runtimespec.PIDNamespace),
				Scope: namespaceScope(pid),
			})
		}
		if userns := nsOpts.GetUsernsOptions(); userns != nil && userns.GetMode() == runtime.NamespaceMode_POD {
			lc.Namespaces = append(lc.Namespaces, &apitypes.LinuxNamespace{
				Type:  string(runtimespec.UserNamespace),
				Scope: apitypes.LinuxNamespace_SCOPE_SANDBOX,
			})
			lc.UidMappings = sandboxIDMappings(userns.GetUids())
			lc.GidMappings = sandboxIDMappings(userns.GetGids())
		}
		sc.Linux = lc
	}
	return sc
}

// runcSandboxConfigKey is the key of a RuncSandboxConfig in the extensions of
// a sandbox.
const runcSandboxConfigKey = "containerd.types.RuncSandboxConfig"

// sandboxOOMScoreAdj is the oom_score_adj of a pod sandbox.
const sandboxOOMScoreAdj = -998

// buildRuncSandboxConfig resolves the sysctls and the oom_score_adj of a pod
// sandbox. inUserNS reports whether containerd runs in a user namespace.
func buildRuncSandboxConfig(config *runtime.PodSandboxConfig, criConfig *criconfig.Config, inUserNS bool, oomScoreAdj int32) *apitypes.RuncSandboxConfig {
	sysctls := make(map[string]string)
	maps.Copy(sysctls, config.GetLinux().GetSysctls())
	nsOptions := config.GetLinux().GetSecurityContext().GetNamespaceOptions()
	if nsOptions.GetNetwork() != runtime.NamespaceMode_NODE {
		// A pod can spell a sysctl with dots or with slashes.
		set := func(dotted string) bool {
			_, ok := sysctls[dotted]
			_, okSlash := sysctls[strings.ReplaceAll(dotted, ".", "/")]
			return ok || okSlash
		}
		if !set("net.ipv4.ip_unprivileged_port_start") && criConfig.EnableUnprivilegedPorts {
			sysctls["net.ipv4.ip_unprivileged_port_start"] = "0"
		}
		usernsOpts := nsOptions.GetUsernsOptions()
		podUserNS := usernsOpts != nil && usernsOpts.GetMode() == runtime.NamespaceMode_POD
		if !set("net.ipv4.ping_group_range") && criConfig.EnableUnprivilegedICMP && !inUserNS && !podUserNS {
			sysctls["net.ipv4.ping_group_range"] = "0 2147483647"
		}
	}
	return &apitypes.RuncSandboxConfig{Sysctls: sysctls, OomScoreAdj: &oomScoreAdj}
}

// sandboxResources converts the CRI resources of a pod. It returns nil when
// the pod does not set a CPU limit, CPU shares or a memory limit.
func sandboxResources(r *runtime.LinuxContainerResources) *apitypes.SandboxConfig_Resources {
	var resources apitypes.SandboxConfig_Resources
	if r.GetCpuQuota() > 0 {
		period := r.GetCpuPeriod()
		if period <= 0 {
			// An unset period is the default of the kernel, 100ms.
			period = 100000
		}
		millis := uint64(r.GetCpuQuota()) * 1000 / uint64(period)
		resources.CpuLimitMillis = &millis
	}
	if r.GetMemoryLimitInBytes() > 0 {
		limit := uint64(r.GetMemoryLimitInBytes())
		resources.MemoryLimitBytes = &limit
	}
	if r.GetCpuShares() > 0 {
		shares := uint64(r.GetCpuShares())
		resources.CpuShares = &shares
	}
	if resources.CpuLimitMillis == nil && resources.MemoryLimitBytes == nil && resources.CpuShares == nil {
		return nil
	}
	return &resources
}

func namespaceScope(mode runtime.NamespaceMode) apitypes.LinuxNamespace_Scope {
	switch mode {
	case runtime.NamespaceMode_NODE:
		return apitypes.LinuxNamespace_SCOPE_NODE
	case runtime.NamespaceMode_CONTAINER:
		return apitypes.LinuxNamespace_SCOPE_CONTAINER
	default:
		return apitypes.LinuxNamespace_SCOPE_SANDBOX
	}
}

func sandboxIDMappings(mappings []*runtime.IDMapping) []*apitypes.LinuxSandboxConfig_IDMapping {
	var out []*apitypes.LinuxSandboxConfig_IDMapping
	for _, m := range mappings {
		out = append(out, &apitypes.LinuxSandboxConfig_IDMapping{
			ContainerID: m.GetContainerId(),
			HostID:      m.GetHostId(),
			Size:        m.GetLength(),
		})
	}
	return out
}

// sandboxAttachments returns the attachments of a started sandbox, or nil
// when it has none. pid is the pid of the sandbox process.
func sandboxAttachments(info sandbox.Sandbox, pid uint32) (*apitypes.SandboxAttachments, error) {
	if info.Attachments != nil {
		return info.Attachments, nil
	}
	// The pid check applies to the OCI spec only. A controller that does not
	// return attachments can return a spec. The spec lists the namespaces and
	// files of the sandbox only when the sandbox does not have a process (pid 0).
	//
	// MarshalProto turns a nil *anypb.Any in the Spec interface into nil.
	pbSpec := typeurl.MarshalProto(info.Spec)
	if pid != 0 || pbSpec == nil {
		return nil, nil
	}
	var spec runtimespec.Spec
	if err := typeurl.UnmarshalTo(pbSpec, &spec); err != nil {
		return nil, fmt.Errorf("failed to unmarshal spec of sandbox %q: %w", info.ID, err)
	}
	return specAttachments(&spec), nil
}

// specAttachments converts the OCI spec of a started sandbox into
// attachments. In a spec with a Linux section, a namespace with a path
// belongs to the sandbox, a namespace without a path is created for each
// container, and a missing namespace is the node's. A spec without a Linux
// section does not describe namespaces.
//
// TODO: revisit this conversion when the podsandbox controller is removed.
// Keep it while CRI supports controllers that return a spec and no
// attachments.
func specAttachments(spec *runtimespec.Spec) *apitypes.SandboxAttachments {
	attachments := &apitypes.SandboxAttachments{}
	for _, m := range spec.Mounts {
		// CRI reads only the pod shared files from a spec.
		if !slices.Contains([]string{etcHostname, etcHosts, resolvConfPath, devShm}, m.Destination) {
			continue
		}
		attachments.Mounts = append(attachments.Mounts, &apitypes.Mount{
			Type:   "bind",
			Source: m.Source,
			Target: m.Destination,
		})
	}
	if spec.Linux == nil {
		return attachments
	}
	for _, typ := range []runtimespec.LinuxNamespaceType{
		runtimespec.NetworkNamespace,
		runtimespec.IPCNamespace,
		runtimespec.UTSNamespace,
		runtimespec.PIDNamespace,
		runtimespec.UserNamespace,
	} {
		ns := &apitypes.LinuxNamespace{Type: string(typ), Scope: apitypes.LinuxNamespace_SCOPE_NODE}
		for _, n := range spec.Linux.Namespaces {
			if n.Type != typ {
				continue
			}
			ns.Scope, ns.Path = apitypes.LinuxNamespace_SCOPE_SANDBOX, n.Path
			if n.Path == "" {
				ns.Scope = apitypes.LinuxNamespace_SCOPE_CONTAINER
			}
		}
		attachments.LinuxNamespaces = append(attachments.LinuxNamespaces, ns)
	}
	return attachments
}
