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

package integration

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"testing"

	"github.com/containerd/cgroups/v3"
	runtimespec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestPodSandboxWithoutNetwork(t *testing.T) {
	sbConfig := PodSandboxConfig(t.Name(), "network-isolated")
	sbConfig.PodNetwork = runtime.PodNetwork_POD_NETWORK_ISOLATED

	sb, err := runtimeService.RunPodSandbox(sbConfig, *runtimeHandler)
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, runtimeService.StopPodSandbox(sb))
		assert.NoError(t, runtimeService.RemovePodSandbox(sb))
	}()

	status, info, err := SandboxInfo(sb)
	require.NoError(t, err)
	assert.Empty(t, status.GetNetwork().GetIp())
	assert.Empty(t, status.GetNetwork().GetAdditionalIps())
	assert.Nil(t, info.CNIResult, "network-isolated sandbox must not have a CNI result")

	var netNSPath string
	if info.RuntimeSpec != nil && info.RuntimeSpec.Linux != nil {
		for _, ns := range info.RuntimeSpec.Linux.Namespaces {
			if ns.Type == runtimespec.NetworkNamespace {
				netNSPath = ns.Path
				break
			}
		}
	}
	if netNSPath == "" {
		client, conn, err := RawRuntimeClient()
		require.NoError(t, err)
		defer conn.Close()
		resp, err := client.PodSandboxStatus(context.Background(), &runtime.PodSandboxStatusRequest{
			PodSandboxId: sb,
			Verbose:      true,
		})
		require.NoError(t, err)
		netNSPath = resp.GetInfo()["containerd-shim-sandboxed-runc-v2/netns"]
	}
	require.NotEmpty(t, netNSPath, "network-isolated sandbox must have its own network namespace")

	ns, err := netns.GetFromPath(netNSPath)
	require.NoError(t, err)
	defer ns.Close()

	h, err := netlink.NewHandleAt(ns)
	require.NoError(t, err)
	defer h.Close()

	loopback, err := h.LinkByName("lo")
	require.NoError(t, err)
	assert.NotZero(t, loopback.Attrs().Flags&net.FlagUp, "loopback must be brought up")
	_, err = h.LinkByName("eth0")
	assert.Error(t, err, "network-isolated sandbox must not have a CNI-provided eth0")
}

func TestPodSandboxWithoutNetworkStats(t *testing.T) {
	sbConfig := PodSandboxConfig(t.Name(), "network-isolated")
	if cgroups.Mode() != cgroups.Unified && sbConfig.Linux.CgroupParent == defaultCgroupSystemdParent {
		t.Skip("cgroup with systemd use not existing default CgroupParent")
	}
	sbConfig.PodNetwork = runtime.PodNetwork_POD_NETWORK_ISOLATED
	if sbConfig.Linux.CgroupParent == "" {
		sbConfig.Linux.CgroupParent = "/" + Randomize("network-isolated-stats")
	}

	sb, err := runtimeService.RunPodSandbox(sbConfig, *runtimeHandler)
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, runtimeService.StopPodSandbox(sb))
		assert.NoError(t, runtimeService.RemovePodSandbox(sb))
	}()

	client, conn, err := RawRuntimeClient()
	require.NoError(t, err)
	defer conn.Close()

	assertNetwork := func(t *testing.T, stats *runtime.PodSandboxStats) {
		t.Helper()
		require.NotNil(t, stats)
		network := stats.GetLinux().GetNetwork()
		if network == nil {
			return
		}
		assert.NotNil(t, network.GetDefaultInterface(),
			"Linux.Network is set without a DefaultInterface (interfaces: %v)", network.GetInterfaces())
	}

	t.Run("PodSandboxStats", func(t *testing.T) {
		resp, err := client.PodSandboxStats(context.Background(), &runtime.PodSandboxStatsRequest{PodSandboxId: sb})
		require.NoError(t, err)
		assertNetwork(t, resp.GetStats())
	})

	t.Run("ListPodSandboxStats", func(t *testing.T) {
		resp, err := client.ListPodSandboxStats(context.Background(), &runtime.ListPodSandboxStatsRequest{
			Filter: &runtime.PodSandboxStatsFilter{Id: sb},
		})
		require.NoError(t, err)
		require.Len(t, resp.GetStats(), 1)
		assertNetwork(t, resp.GetStats()[0])
	})
}

func TestPodSandboxWithoutNetworkSkipsCNI(t *testing.T) {
	sbConfig := PodSandboxConfig(t.Name(), "network-isolated")
	sbConfig.PodNetwork = runtime.PodNetwork_POD_NETWORK_ISOLATED
	conf := &failpointConf{
		Add: "1*error(unexpected-cni-add)",
		Del: "1*error(unexpected-cni-del)",
	}
	injectCNIFailpoint(t, sbConfig, conf)
	assertCNIUnused := func() {
		t.Helper()
		data, err := os.ReadFile(sbConfig.Annotations[failpointCNIConfPathKey])
		require.NoError(t, err)
		var remaining failpointConf
		require.NoError(t, json.Unmarshal(data, &remaining))
		assert.Equal(t, *conf, remaining, "CNI ADD and DEL must not consume any failpoints")
	}

	sb, err := runtimeService.RunPodSandbox(sbConfig, cniFailpointRuntimeHandler)
	if sb != "" {
		t.Cleanup(func() {
			assert.NoError(t, runtimeService.StopPodSandbox(sb))
			assert.NoError(t, runtimeService.RemovePodSandbox(sb))
		})
	}
	require.NoError(t, err, "isolated sandbox must start without calling CNI ADD")
	assertCNIUnused()

	status, info, err := SandboxInfo(sb)
	require.NoError(t, err)
	assert.Empty(t, status.GetNetwork().GetIp())
	assert.Empty(t, status.GetNetwork().GetAdditionalIps())
	assert.Nil(t, info.CNIResult)

	require.NoError(t, runtimeService.StopPodSandbox(sb))
	// Checking success alone is insufficient: CRI can ignore CNI DEL errors
	// when there is no CNI result. Verify the failpoint was not invoked.
	assertCNIUnused()
	status, err = runtimeService.PodSandboxStatus(sb)
	require.NoError(t, err)
	assert.Empty(t, status.GetNetwork().GetIp())
	assert.Empty(t, status.GetNetwork().GetAdditionalIps())

	require.NoError(t, runtimeService.RemovePodSandbox(sb))
	assertCNIUnused()
}
