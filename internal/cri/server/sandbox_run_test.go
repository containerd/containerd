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
	"context"
	"errors"
	"maps"
	"net"
	goruntime "runtime"
	"testing"

	apitypes "github.com/containerd/containerd/api/types"
	"github.com/containerd/errdefs"
	"github.com/containerd/go-cni"
	"github.com/containerd/typeurl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/sandbox"
	"github.com/containerd/containerd/v2/internal/cri/annotations"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	imagestore "github.com/containerd/containerd/v2/internal/cri/store/image"
)

func TestToCNIPortMappings(t *testing.T) {
	for _, test := range []struct {
		desc            string
		criPortMappings []*runtime.PortMapping
		cniPortMappings []cni.PortMapping
	}{
		{
			desc: "empty CRI port mapping should map to empty CNI port mapping",
		},
		{
			desc: "CRI port mapping should be converted to CNI port mapping properly",
			criPortMappings: []*runtime.PortMapping{
				{
					Protocol:      runtime.Protocol_UDP,
					ContainerPort: 1234,
					HostPort:      5678,
					HostIp:        "123.124.125.126",
				},
				{
					Protocol:      runtime.Protocol_TCP,
					ContainerPort: 4321,
					HostPort:      8765,
					HostIp:        "126.125.124.123",
				},
				{
					Protocol:      runtime.Protocol_SCTP,
					ContainerPort: 1234,
					HostPort:      5678,
					HostIp:        "123.124.125.126",
				},
			},
			cniPortMappings: []cni.PortMapping{
				{
					HostPort:      5678,
					ContainerPort: 1234,
					Protocol:      "udp",
					HostIP:        "123.124.125.126",
				},
				{
					HostPort:      8765,
					ContainerPort: 4321,
					Protocol:      "tcp",
					HostIP:        "126.125.124.123",
				},
				{
					HostPort:      5678,
					ContainerPort: 1234,
					Protocol:      "sctp",
					HostIP:        "123.124.125.126",
				},
			},
		},
		{
			desc: "CRI port mapping without host port should be skipped",
			criPortMappings: []*runtime.PortMapping{
				{
					Protocol:      runtime.Protocol_UDP,
					ContainerPort: 1234,
					HostIp:        "123.124.125.126",
				},
				{
					Protocol:      runtime.Protocol_TCP,
					ContainerPort: 4321,
					HostPort:      8765,
					HostIp:        "126.125.124.123",
				},
			},
			cniPortMappings: []cni.PortMapping{
				{
					HostPort:      8765,
					ContainerPort: 4321,
					Protocol:      "tcp",
					HostIP:        "126.125.124.123",
				},
			},
		},
		{
			desc: "CRI port mapping with unsupported protocol should be skipped",
			criPortMappings: []*runtime.PortMapping{
				{
					Protocol:      runtime.Protocol_TCP,
					ContainerPort: 4321,
					HostPort:      8765,
					HostIp:        "126.125.124.123",
				},
			},
			cniPortMappings: []cni.PortMapping{
				{
					HostPort:      8765,
					ContainerPort: 4321,
					Protocol:      "tcp",
					HostIP:        "126.125.124.123",
				},
			},
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			assert.Equal(t, test.cniPortMappings, toCNIPortMappings(test.criPortMappings))
		})
	}
}

func TestSelectPodIP(t *testing.T) {
	for _, test := range []struct {
		desc                  string
		ips                   []string
		expectedIP            string
		expectedAdditionalIPs []string
		pref                  string
	}{
		{
			desc:                  "ipv4 should be picked even if ipv6 comes first",
			ips:                   []string{"2001:db8:85a3::8a2e:370:7334", "192.168.17.43"},
			expectedIP:            "192.168.17.43",
			expectedAdditionalIPs: []string{"2001:db8:85a3::8a2e:370:7334"},
		},
		{
			desc:                  "ipv6 should be picked even if ipv4 comes first",
			ips:                   []string{"192.168.17.43", "2001:db8:85a3::8a2e:370:7334"},
			expectedIP:            "2001:db8:85a3::8a2e:370:7334",
			expectedAdditionalIPs: []string{"192.168.17.43"},
			pref:                  "ipv6",
		},
		{
			desc:                  "order should reflect ip selection",
			ips:                   []string{"2001:db8:85a3::8a2e:370:7334", "192.168.17.43"},
			expectedIP:            "2001:db8:85a3::8a2e:370:7334",
			expectedAdditionalIPs: []string{"192.168.17.43"},
			pref:                  "cni",
		},
		{
			desc:                  "ipv4 should be picked when there is only ipv4",
			ips:                   []string{"192.168.17.43"},
			expectedIP:            "192.168.17.43",
			expectedAdditionalIPs: nil,
		},
		{
			desc:                  "ipv6 should be picked when there is no ipv4",
			ips:                   []string{"2001:db8:85a3::8a2e:370:7334"},
			expectedIP:            "2001:db8:85a3::8a2e:370:7334",
			expectedAdditionalIPs: nil,
		},
		{
			desc:                  "the first ipv4 should be picked when there are multiple ipv4", // unlikely to happen
			ips:                   []string{"2001:db8:85a3::8a2e:370:7334", "192.168.17.43", "2001:db8:85a3::8a2e:370:7335", "192.168.17.45"},
			expectedIP:            "192.168.17.43",
			expectedAdditionalIPs: []string{"2001:db8:85a3::8a2e:370:7334", "2001:db8:85a3::8a2e:370:7335", "192.168.17.45"},
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			var ipConfigs []*cni.IPConfig
			for _, ip := range test.ips {
				ipConfigs = append(ipConfigs, &cni.IPConfig{
					IP: net.ParseIP(ip),
				})
			}
			ip, additionalIPs := selectPodIPs(context.Background(), ipConfigs, test.pref)
			assert.Equal(t, test.expectedIP, ip)
			assert.Equal(t, test.expectedAdditionalIPs, additionalIPs)
		})
	}
}

func TestDisablePauseImagePullConfig(t *testing.T) {
	for _, test := range []struct {
		desc                  string
		sandboxer             string
		DisablePauseImagePull bool
	}{
		{
			desc:                  "Podsandbox sandboxer should pull pause image when DisablePauseImagePull is false",
			sandboxer:             "podsandbox",
			DisablePauseImagePull: false,
		},
		{
			desc:                  "Shim sandboxer should skip pause image pull when DisablePauseImagePull is true",
			sandboxer:             "shim",
			DisablePauseImagePull: true,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			cfg := criconfig.Config{
				RuntimeConfig: criconfig.RuntimeConfig{
					ContainerdConfig: criconfig.ContainerdConfig{
						DefaultRuntimeName: "test-runtime",
						Runtimes: map[string]criconfig.Runtime{
							"test-runtime": {
								Type:                  "io.containerd.runc.v2",
								Sandboxer:             test.sandboxer,
								DisablePauseImagePull: test.DisablePauseImagePull,
							},
						},
					},
				},
			}

			ociRuntime, err := cfg.GetSandboxRuntime(&runtime.PodSandboxConfig{
				Metadata: &runtime.PodSandboxMetadata{Name: "test", Namespace: "default"},
			}, "")
			require.NoError(t, err)
			assert.Equal(t, test.DisablePauseImagePull, ociRuntime.DisablePauseImagePull)
		})
	}
}

func TestRunPodSandboxCgroupnsOptions(t *testing.T) {
	for _, mode := range []runtime.NamespaceMode{runtime.NamespaceMode_POD, runtime.NamespaceMode_CONTAINER, runtime.NamespaceMode_NODE, runtime.NamespaceMode_TARGET} {
		t.Run(mode.String(), func(t *testing.T) {
			c := newTestCRIService()
			_, err := c.RunPodSandbox(context.Background(), &runtime.RunPodSandboxRequest{
				Config: &runtime.PodSandboxConfig{
					Metadata: &runtime.PodSandboxMetadata{Name: "name", Uid: "uid", Namespace: "ns"},
					Linux: &runtime.LinuxPodSandboxConfig{
						SecurityContext: &runtime.LinuxSandboxSecurityContext{
							NamespaceOptions: &runtime.NamespaceOption{
								CgroupnsOptions: &runtime.CgroupNamespace{Mode: mode},
							},
						},
					},
				},
			})
			assert.ErrorContains(t, err, "cgroup namespace options must not be set for sandbox")
		})
	}
}

func TestRunPodSandboxTargetPIDNamespace(t *testing.T) {
	c := newTestCRIService()
	_, err := c.RunPodSandbox(context.Background(), &runtime.RunPodSandboxRequest{
		Config: &runtime.PodSandboxConfig{
			Metadata: &runtime.PodSandboxMetadata{Name: "name", Uid: "uid", Namespace: "ns"},
			Linux: &runtime.LinuxPodSandboxConfig{
				SecurityContext: &runtime.LinuxSandboxSecurityContext{
					NamespaceOptions: &runtime.NamespaceOption{Pid: runtime.NamespaceMode_TARGET},
				},
			},
		},
	})
	require.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	assert.ErrorContains(t, err, "unsupported PID namespace mode")
}

func TestRunPodSandboxNetworkIsolation(t *testing.T) {
	for _, test := range []struct {
		name        string
		podNetwork  runtime.PodNetwork
		hostNetwork bool
	}{
		{
			name:       "isolated pod network",
			podNetwork: runtime.PodNetwork_POD_NETWORK_ISOLATED,
		},
		{
			name:       "default pod network",
			podNetwork: runtime.PodNetwork_POD_NETWORK_DEFAULT,
		},
		{
			name:        "isolated host network",
			podNetwork:  runtime.PodNetwork_POD_NETWORK_ISOLATED,
			hostNetwork: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			networkMode := runtime.NamespaceMode_POD
			if test.hostNetwork {
				networkMode = runtime.NamespaceMode_NODE
			}
			c := newTestCRIService()
			resp, err := c.RunPodSandbox(context.Background(), &runtime.RunPodSandboxRequest{
				Config: &runtime.PodSandboxConfig{
					Metadata:   &runtime.PodSandboxMetadata{Name: "name", Uid: "uid", Namespace: "ns"},
					PodNetwork: test.podNetwork,
					Linux: &runtime.LinuxPodSandboxConfig{
						SecurityContext: &runtime.LinuxSandboxSecurityContext{
							NamespaceOptions: &runtime.NamespaceOption{
								Network: networkMode,
								// Stop at the next validation instead of allocating sandbox resources.
								CgroupnsOptions: &runtime.CgroupNamespace{Mode: runtime.NamespaceMode_POD},
							},
						},
					},
					Windows: &runtime.WindowsPodSandboxConfig{
						SecurityContext: &runtime.WindowsSandboxSecurityContext{
							HostProcess: test.hostNetwork,
						},
					},
				},
			})
			require.Nil(t, resp)
			// Darwin treats all sandboxes as host-network sandboxes.
			if goruntime.GOOS != "linux" && goruntime.GOOS != "darwin" &&
				test.podNetwork == runtime.PodNetwork_POD_NETWORK_ISOLATED && !test.hostNetwork {
				require.ErrorIs(t, err, errdefs.ErrNotImplemented)
				assert.ErrorContains(t, err, "network-isolated pod sandboxes are not supported on "+goruntime.GOOS)
			} else {
				assert.ErrorContains(t, err, "cgroup namespace options must not be set for sandbox")
			}
		})
	}
}

type fakeLeasesManager struct {
	leases.Manager
}

func (f *fakeLeasesManager) Create(context.Context, ...leases.Opt) (leases.Lease, error) {
	return leases.Lease{ID: "test-lease"}, nil
}

func (f *fakeLeasesManager) Delete(context.Context, leases.Lease, ...leases.DeleteOpt) error {
	return nil
}

func TestSandboxAnnotations(t *testing.T) {
	client, err := containerd.New("", containerd.WithServices(
		containerd.WithLeasesService(&fakeLeasesManager{}),
		containerd.WithSandboxStore(&fakeSandboxStore{}),
	))
	require.NoError(t, err)
	defer client.Close()

	config := &runtime.PodSandboxConfig{
		Metadata: &runtime.PodSandboxMetadata{
			Name:      "test-name",
			Uid:       "test-uid",
			Namespace: "test-ns",
		},
		LogDirectory: "/var/log/pods/test",
		Annotations: map[string]string{
			"dev.example.allowed":        "a",
			"io.other.not-allowed":       "b",
			annotations.SandboxID:        "spoofed-id",
			annotations.SandboxImageName: "spoofed-image",
			annotations.ContainerType:    annotations.ContainerTypeContainer,
		},
		// Use host networking to avoid setting up a network namespace.
		Linux: &runtime.LinuxPodSandboxConfig{
			SecurityContext: &runtime.LinuxSandboxSecurityContext{
				NamespaceOptions: &runtime.NamespaceOption{Network: runtime.NamespaceMode_NODE},
			},
		},
		Windows: &runtime.WindowsPodSandboxConfig{
			SecurityContext: &runtime.WindowsSandboxSecurityContext{HostProcess: true},
		},
	}
	original := maps.Clone(config.Annotations)
	criAnnotations := map[string]string{
		annotations.ContainerType:    annotations.ContainerTypeSandbox,
		annotations.SandboxNamespace: "test-ns",
		annotations.SandboxUID:       "test-uid",
		annotations.SandboxName:      "test-name",
		annotations.SandboxLogDir:    "/var/log/pods/test",
	}

	for _, test := range []struct {
		desc           string
		podAnnotations []string
		wantPod        map[string]string
	}{
		{
			desc: "only CRI annotations are passed without pod_annotations",
		},
		{
			desc:           "pod annotations matching pod_annotations are passed",
			podAnnotations: []string{"dev.example.*"},
			wantPod:        map[string]string{"dev.example.allowed": "a"},
		},
		{
			desc:           "pod annotations cannot replace CRI annotations",
			podAnnotations: []string{"*"},
			wantPod: map[string]string{
				"dev.example.allowed":  "a",
				"io.other.not-allowed": "b",
			},
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			// Stop at CreateSandbox, before starting the sandbox.
			service := &recordSandboxService{returnErr: errdefs.ErrNotImplemented}
			c := newTestCRIService()
			c.client = client
			c.sandboxService = service
			c.config.Runtimes = map[string]criconfig.Runtime{
				"test": {Type: "runc", Sandboxer: "shim", PodAnnotations: test.podAnnotations, DisablePauseImagePull: true},
			}
			_, err := c.RunPodSandbox(t.Context(), &runtime.RunPodSandboxRequest{Config: config, RuntimeHandler: "test"})
			require.ErrorIs(t, err, errdefs.ErrNotImplemented)
			require.NotEmpty(t, service.calledID)

			expected := maps.Clone(criAnnotations)
			expected[annotations.SandboxID] = service.calledID
			maps.Copy(expected, test.wantPod)
			assert.Equal(t, expected, service.createOpts.Annotations)

			var podConfig runtime.PodSandboxConfig
			require.NotNil(t, service.createOpts.Options)
			require.NoError(t, typeurl.UnmarshalTo(service.createOpts.Options, &podConfig))
			assert.Equal(t, original, podConfig.Annotations)

			if goruntime.GOOS == "linux" {
				var runcConfig apitypes.RuncSandboxConfig
				require.NoError(t, service.created.GetExtension(runcSandboxConfigKey, &runcConfig))
				assert.NotNil(t, runcConfig.OomScoreAdj)
			}
		})
	}
}

type fakeSandboxRecordStore struct {
	sandbox.Store
	records map[string]sandbox.Sandbox
}

func (f *fakeSandboxRecordStore) Create(_ context.Context, sb sandbox.Sandbox) (sandbox.Sandbox, error) {
	f.records[sb.ID] = sb
	return sb, nil
}

func (f *fakeSandboxRecordStore) Delete(_ context.Context, id string) error {
	delete(f.records, id)
	return nil
}

// liveSandboxService tracks the sandboxes that were created and not shut down.
type liveSandboxService struct {
	fakeSandboxService
	live map[string]struct{}
}

func (f *liveSandboxService) CreateSandbox(_ context.Context, info sandbox.Sandbox, _ ...sandbox.CreateOpt) error {
	f.live[info.ID] = struct{}{}
	return nil
}

func (f *liveSandboxService) ShutdownSandbox(_ context.Context, _ string, id string) error {
	delete(f.live, id)
	return nil
}

type failingPullImageService struct {
	fakeImageService
	err error
}

func (f *failingPullImageService) LocalResolve(string) (imagestore.Image, error) {
	return imagestore.Image{}, errdefs.ErrNotFound
}

func (f *failingPullImageService) PullImage(context.Context, string, func(string) (string, string, error), *runtime.PodSandboxConfig, string) (string, error) {
	return "", f.err
}

// TestRunPodSandboxPauseImagePullFailure checks that a failed pause image pull
// does not leave a sandbox behind in the controller. CRI keeps no record of the
// failed pod, so nothing would shut that sandbox down later.
func TestRunPodSandboxPauseImagePullFailure(t *testing.T) {
	store := &fakeSandboxRecordStore{records: map[string]sandbox.Sandbox{}}
	client, err := containerd.New("", containerd.WithServices(
		containerd.WithLeasesService(&fakeLeasesManager{}),
		containerd.WithSandboxStore(store),
	))
	require.NoError(t, err)
	defer client.Close()

	pullErr := errors.New("registry unavailable")
	sandboxes := &liveSandboxService{live: map[string]struct{}{}}
	c := newTestCRIService()
	c.client = client
	c.sandboxService = sandboxes
	c.ImageService = &failingPullImageService{err: pullErr}

	_, err = c.RunPodSandbox(t.Context(), &runtime.RunPodSandboxRequest{
		Config: &runtime.PodSandboxConfig{
			Metadata: &runtime.PodSandboxMetadata{Name: "name", Uid: "uid", Namespace: "ns"},
			Linux: &runtime.LinuxPodSandboxConfig{
				SecurityContext: &runtime.LinuxSandboxSecurityContext{
					NamespaceOptions: &runtime.NamespaceOption{Network: runtime.NamespaceMode_NODE},
				},
			},
			Windows: &runtime.WindowsPodSandboxConfig{
				SecurityContext: &runtime.WindowsSandboxSecurityContext{HostProcess: true},
			},
		},
	})
	require.ErrorIs(t, err, pullErr)
	assert.Empty(t, sandboxes.live, "sandbox left running in the controller")
	assert.Empty(t, store.records, "sandbox record left in the store")
	assert.Empty(t, c.sandboxStore.List(), "failed sandbox added to the CRI store")
}
