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

package nri

import (
	"testing"

	apitypes "github.com/containerd/containerd/api/types"
	cstore "github.com/containerd/containerd/v2/internal/cri/store/container"
	sstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/nri/pkg/api"
	runtimespec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestCRIPodSandboxGetLinuxNamespaces(t *testing.T) {
	netns := t.TempDir()
	pod := &criPodSandbox{
		spec: &runtimespec.Spec{},
		Sandbox: &sstore.Sandbox{Attachments: &apitypes.SandboxAttachments{
			LinuxNamespaces: []*apitypes.LinuxNamespace{
				{Type: "network", Scope: apitypes.LinuxNamespace_SCOPE_SANDBOX, Path: netns},
				{Type: "ipc", Scope: apitypes.LinuxNamespace_SCOPE_NODE},
				{Type: "pid", Scope: apitypes.LinuxNamespace_SCOPE_CONTAINER},
			},
		}},
	}
	assert.Equal(t, []*api.LinuxNamespace{
		{Type: "network", Path: netns},
		{Type: "pid"},
	}, pod.GetLinuxNamespaces())

	// A sandbox with a spec reports the namespaces of the spec. CRI converts
	// the spec of a sandbox without a process to attachments, which keep
	// only the namespaces that a container joins.
	pod = &criPodSandbox{
		spec: &runtimespec.Spec{Linux: &runtimespec.Linux{
			Namespaces: []runtimespec.LinuxNamespace{
				{Type: runtimespec.IPCNamespace, Path: netns},
				{Type: runtimespec.MountNamespace},
			},
		}},
		Sandbox: &sstore.Sandbox{Attachments: &apitypes.SandboxAttachments{
			LinuxNamespaces: []*apitypes.LinuxNamespace{{Type: "ipc", Scope: apitypes.LinuxNamespace_SCOPE_SANDBOX, Path: netns}},
		}},
	}
	expected := []*api.LinuxNamespace{{Type: "ipc", Path: netns}, {Type: "mount"}}
	assert.Equal(t, expected, pod.GetLinuxNamespaces())
	pod.Attachments = nil
	assert.Equal(t, expected, pod.GetLinuxNamespaces())
}

func TestCRIPodSandboxGetIPs(t *testing.T) {
	testCases := []struct {
		name     string
		pod      *criPodSandbox
		expected []string
	}{
		{
			name: "nil Sandbox",
			pod: &criPodSandbox{
				Sandbox: nil,
			},
			expected: nil,
		},
		{
			name: "empty primary IP",
			pod: &criPodSandbox{
				Sandbox: &sstore.Sandbox{
					Metadata: sstore.Metadata{
						IP: "",
					},
				},
			},
			expected: nil,
		},
		{
			name: "single primary IP",
			pod: &criPodSandbox{
				Sandbox: &sstore.Sandbox{
					Metadata: sstore.Metadata{
						IP: "10.0.0.1",
					},
				},
			},
			expected: []string{"10.0.0.1"},
		},
		{
			name: "primary and additional IPs",
			pod: &criPodSandbox{
				Sandbox: &sstore.Sandbox{
					Metadata: sstore.Metadata{
						IP:            "10.0.0.1",
						AdditionalIPs: []string{"fd00::1"},
					},
				},
			},
			expected: []string{"10.0.0.1", "fd00::1"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ips := tc.pod.GetIPs()
			assert.Equal(t, tc.expected, ips)
		})
	}
}

func TestCRIContainerGetImage(t *testing.T) {
	const (
		imageName   = "registry.k8s.io/pause:3.10"
		indexDigest = "sha256:ee6521f290b2168b6aa9e6bd8ad0e69d78ed9f6a3c0e5aef8ca9d51876a3f2c1"
		configID    = "sha256:873ed75102791e5b0b8a7fcd41606c92fcec98d56d05ead4ac5131650004c136"
	)

	testCases := []struct {
		name     string
		ctr      *criContainer
		expected *api.Image
	}{
		{
			// meta is always set by nriContainer, but GetImage guards against a
			// nil metadata to avoid a panic.
			name:     "nil metadata",
			ctr:      &criContainer{meta: nil},
			expected: nil,
		},
		{
			// No image identity resolved (e.g. a restored/checkpoint container):
			// return no Image rather than an empty one.
			name:     "no image identity",
			ctr:      &criContainer{meta: &cstore.Metadata{}},
			expected: nil,
		},
		{
			name: "only config digest",
			ctr: &criContainer{meta: &cstore.Metadata{
				ImageRef: configID,
			}},
			expected: &api.Image{
				ConfigDigest: configID,
			},
		},
		{
			name: "full image identity",
			ctr: &criContainer{meta: &cstore.Metadata{
				ImageName:   imageName,
				ImageDigest: indexDigest,
				ImageRef:    configID,
			}},
			expected: &api.Image{
				Name:         imageName,
				Digest:       indexDigest,
				ConfigDigest: configID,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, tc.ctr.GetImage())
		})
	}
}

func TestCRIPodSandboxGetAnnotations(t *testing.T) {
	pod := &criPodSandbox{
		spec: &runtimespec.Spec{},
		Sandbox: &sstore.Sandbox{Metadata: sstore.Metadata{
			ID: "sandbox-id",
			Config: &runtime.PodSandboxConfig{
				Metadata: &runtime.PodSandboxMetadata{Name: "name", Namespace: "namespace", Uid: "uid"},
				Annotations: map[string]string{
					"pod":                          "value",
					"io.kubernetes.cri.sandbox-id": "from-pod",
					"io.kubernetes.cri.podsandbox.image-name": "from-pod",
				},
			},
		}},
	}
	// A sandbox without a spec reports the annotations that CRI generates.
	assert.Equal(t, map[string]string{
		"pod":                                     "value",
		"io.kubernetes.cri.container-type":        "sandbox",
		"io.kubernetes.cri.sandbox-id":            "sandbox-id",
		"io.kubernetes.cri.sandbox-name":          "name",
		"io.kubernetes.cri.sandbox-namespace":     "namespace",
		"io.kubernetes.cri.sandbox-uid":           "uid",
		"io.kubernetes.cri.sandbox-log-directory": "",
	}, pod.GetAnnotations())

	// A sandbox with a spec reports the pod annotations and those of the
	// spec, without generated ones.
	pod.spec.Annotations = map[string]string{"io.kubernetes.cri.sandbox-id": "from-spec"}
	assert.Equal(t, map[string]string{
		"pod":                          "value",
		"io.kubernetes.cri.sandbox-id": "from-spec",
		"io.kubernetes.cri.podsandbox.image-name": "from-pod",
	}, pod.GetAnnotations())
}

func TestCRIContainerGetRlimitsNilProcess(t *testing.T) {
	assert.Nil(t, (&criContainer{}).GetRlimits())
	assert.Nil(t, (&criContainer{spec: &runtimespec.Spec{}}).GetRlimits())

	got := (&criContainer{spec: &runtimespec.Spec{
		Process: &runtimespec.Process{
			Rlimits: []runtimespec.POSIXRlimit{{Type: "RLIMIT_NOFILE", Hard: 1024, Soft: 512}},
		},
	}}).GetRlimits()
	assert.Equal(t, []*api.POSIXRlimit{{Type: "RLIMIT_NOFILE", Hard: 1024, Soft: 512}}, got)
}
