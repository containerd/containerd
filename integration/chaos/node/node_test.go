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

package node

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLeaksString(t *testing.T) {
	require.Equal(t, "no leaks", Leaks(nil).String())

	leaks := Leaks{
		{Kind: "cgroup", Target: "/chaos-1/pods/aaa"},
		{Kind: "shim socket", Target: "/run/chaos-1/sock1"},
		{Kind: "cgroup", Target: "/chaos-1/pods/bbb"},
	}
	expected := "found 3 leaks:\n" +
		"  cgroup (2):\n" +
		"    - /chaos-1/pods/aaa\n" +
		"    - /chaos-1/pods/bbb\n" +
		"  shim socket (1):\n" +
		"    - /run/chaos-1/sock1"
	require.Equal(t, expected, leaks.String())
}

func TestRenderTemplates(t *testing.T) {
	values := map[string]any{
		"DaemonCgroup":   "/chaos-1/daemon",
		"ShimSockets":    "/run/chaos-1",
		"PauseImage":     "pause:test",
		"CNIConfDir":     "/tmp/cni",
		"Shim":           "/usr/local/bin/containerd-shim-runc-fp-v1",
		"PodAnnotations": []string{"io.containerd.runtime.v2.shim.failpoint.*"},
		"ShimCgroup":     "/chaos-1/shims",
		"RuncRoot":       "/tmp/runc",
		"Network":        cniNetwork,
		"Plugin":         "cni-bridge-fp",
		"IPAMDir":        "/tmp/ipam",
	}

	tomlData, err := render(containerdTOML, values)
	require.NoError(t, err)
	require.Contains(t, string(tomlData), `socket_dir = "/run/chaos-1"`)
	require.Contains(t, string(tomlData), `pod_annotations = ["io.containerd.runtime.v2.shim.failpoint.*"]`)

	cniData, err := render(cniConflist, values)
	require.NoError(t, err)
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(cniData, &parsed))
	require.Equal(t, cniNetwork, parsed["name"])
}
