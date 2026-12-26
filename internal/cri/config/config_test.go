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

package config

import (
	"context"
	"encoding/json"
	"runtime"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	criruntime "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/containerd/v2/internal/cri/opts"
	"github.com/containerd/containerd/v2/internal/netpolicy"
	"github.com/containerd/containerd/v2/pkg/deprecation"
)

func TestValidateConfig(t *testing.T) {
	for desc, test := range map[string]struct {
		runtimeConfig      *RuntimeConfig
		runtimeExpectedErr string
		runtimeExpected    *RuntimeConfig
		imageConfig        *ImageConfig
		imageExpectedErr   string
		imageExpected      *ImageConfig
		serverConfig       *ServerConfig
		serverExpectedErr  string
		serverExpected     *ServerConfig
		warnings           []deprecation.Warning
	}{
		"no default_runtime_name": {
			runtimeConfig:      &RuntimeConfig{},
			runtimeExpectedErr: "`default_runtime_name` is empty",
		},
		"no runtime[default_runtime_name]": {
			runtimeConfig: &RuntimeConfig{
				ContainerdConfig: ContainerdConfig{
					DefaultRuntimeName: RuntimeDefault,
				},
			},
			runtimeExpectedErr: "no corresponding runtime configured in `containerd.runtimes` for `containerd` `default_runtime_name = \"default\"",
		},
		"cni.bin_dirs": {
			runtimeConfig: &RuntimeConfig{
				ContainerdConfig: ContainerdConfig{
					DefaultRuntimeName: RuntimeDefault,
					Runtimes: map[string]Runtime{
						RuntimeDefault: {},
					},
				},
				CniConfig: CniConfig{
					NetworkPluginBinDirs: []string{"/opt/mycni/bin"},
				},
			},
			runtimeExpected: &RuntimeConfig{
				ContainerdConfig: ContainerdConfig{
					DefaultRuntimeName: RuntimeDefault,
					Runtimes: map[string]Runtime{
						RuntimeDefault: {
							Sandboxer: string(ModePodSandbox),
						},
					},
				},
				CniConfig: CniConfig{
					NetworkPluginBinDirs: []string{"/opt/mycni/bin"},
				},
			},
		},
		"deprecated auths": {
			runtimeConfig: &RuntimeConfig{
				ContainerdConfig: ContainerdConfig{
					DefaultRuntimeName: RuntimeDefault,
					Runtimes: map[string]Runtime{
						RuntimeDefault: {},
					},
				},
			},
			runtimeExpected: &RuntimeConfig{
				ContainerdConfig: ContainerdConfig{
					DefaultRuntimeName: RuntimeDefault,
					Runtimes: map[string]Runtime{
						RuntimeDefault: {
							Sandboxer: string(ModePodSandbox),
						},
					},
				},
			},
			imageConfig: &ImageConfig{
				Registry: Registry{
					Auths: map[string]AuthConfig{
						"https://gcr.io": {Username: "test"},
					},
				},
			},
			imageExpected: &ImageConfig{
				Registry: Registry{
					Configs: map[string]RegistryConfig{
						"gcr.io": {
							Auth: &AuthConfig{
								Username: "test",
							},
						},
					},
					Auths: map[string]AuthConfig{
						"https://gcr.io": {Username: "test"},
					},
				},
			},
			warnings: []deprecation.Warning{deprecation.CRIRegistryAuths},
		},
		"invalid stream_idle_timeout": {
			serverConfig: &ServerConfig{
				StreamIdleTimeout: "invalid",
			},
			serverExpectedErr: "invalid stream idle timeout",
		},
		"conflicting mirror registry config": {
			imageConfig: &ImageConfig{
				Registry: Registry{
					ConfigPath: "/etc/containerd/conf.d",
					Mirrors: map[string]Mirror{
						"something.io": {},
					},
				},
			},
			imageExpectedErr: "`mirrors` cannot be set when `config_path` is provided",
		},
		"deprecated mirrors": {
			runtimeConfig: &RuntimeConfig{
				ContainerdConfig: ContainerdConfig{
					DefaultRuntimeName: RuntimeDefault,
					Runtimes: map[string]Runtime{
						RuntimeDefault: {},
					},
				},
			},
			imageConfig: &ImageConfig{
				Registry: Registry{
					Mirrors: map[string]Mirror{
						"example.com": {},
					},
				},
			},
			runtimeExpected: &RuntimeConfig{
				ContainerdConfig: ContainerdConfig{
					DefaultRuntimeName: RuntimeDefault,
					Runtimes: map[string]Runtime{
						RuntimeDefault: {
							Sandboxer: string(ModePodSandbox),
						},
					},
				},
			},
			imageExpected: &ImageConfig{
				Registry: Registry{
					Mirrors: map[string]Mirror{
						"example.com": {},
					},
				},
			},
			warnings: []deprecation.Warning{deprecation.CRIRegistryMirrors},
		},
		"deprecated configs": {
			runtimeConfig: &RuntimeConfig{
				ContainerdConfig: ContainerdConfig{
					DefaultRuntimeName: RuntimeDefault,
					Runtimes: map[string]Runtime{
						RuntimeDefault: {},
					},
				},
			},
			imageConfig: &ImageConfig{
				Registry: Registry{
					Configs: map[string]RegistryConfig{
						"gcr.io": {
							Auth: &AuthConfig{
								Username: "test",
							},
						},
					},
				},
			},
			runtimeExpected: &RuntimeConfig{
				ContainerdConfig: ContainerdConfig{
					DefaultRuntimeName: RuntimeDefault,
					Runtimes: map[string]Runtime{
						RuntimeDefault: {
							Sandboxer: string(ModePodSandbox),
						},
					},
				},
			},
			imageExpected: &ImageConfig{
				Registry: Registry{
					Configs: map[string]RegistryConfig{
						"gcr.io": {
							Auth: &AuthConfig{
								Username: "test",
							},
						},
					},
				},
			},
			warnings: []deprecation.Warning{deprecation.CRIRegistryConfigs},
		},
		"cgroup_writable enabled": {
			runtimeConfig: &RuntimeConfig{
				ContainerdConfig: ContainerdConfig{
					DefaultRuntimeName: RuntimeDefault,
					Runtimes: map[string]Runtime{
						RuntimeDefault: {
							CgroupWritable: true,
						},
					},
				},
			},
			runtimeExpectedErr: func() string {
				if !opts.IsCgroup2UnifiedMode() {
					return "`cgroup_writable` is only supported on cgroup v2"
				}
				return ""
			}(),
			runtimeExpected: func() *RuntimeConfig {
				if !opts.IsCgroup2UnifiedMode() {
					return nil
				}
				return &RuntimeConfig{
					ContainerdConfig: ContainerdConfig{
						DefaultRuntimeName: RuntimeDefault,
						Runtimes: map[string]Runtime{
							RuntimeDefault: {
								CgroupWritable: true,
								Sandboxer:      string(ModePodSandbox),
							},
						},
					},
				}
			}(),
		},
		"privileged_without_host_devices_all_devices_allowed without privileged_without_host_devices": {
			runtimeConfig: &RuntimeConfig{
				ContainerdConfig: ContainerdConfig{
					DefaultRuntimeName: RuntimeDefault,
					Runtimes: map[string]Runtime{
						RuntimeDefault: {
							PrivilegedWithoutHostDevices:                  false,
							PrivilegedWithoutHostDevicesAllDevicesAllowed: true,
							Type: "default",
						},
					},
				},
			},
			runtimeExpectedErr: "`privileged_without_host_devices_all_devices_allowed` requires `privileged_without_host_devices` to be enabled",
		},
		"invalid drain_exec_sync_io_timeout input": {
			runtimeConfig: &RuntimeConfig{
				ContainerdConfig: ContainerdConfig{
					DefaultRuntimeName: RuntimeDefault,
					Runtimes: map[string]Runtime{
						RuntimeDefault: {
							Type: "default",
						},
					},
				},
				DrainExecSyncIOTimeout: "10",
			},
			runtimeExpectedErr: "invalid `drain_exec_sync_io_timeout`",
		},
	} {
		t.Run(desc, func(t *testing.T) {
			var warnings []deprecation.Warning
			if test.runtimeConfig != nil {
				w, err := ValidateRuntimeConfig(context.Background(), test.runtimeConfig)
				if test.runtimeExpectedErr != "" {
					assert.Error(t, err)
					assert.Contains(t, err.Error(), test.runtimeExpectedErr)
				} else {
					assert.NoError(t, err)
					assert.Equal(t, test.runtimeExpected, test.runtimeConfig)
				}
				warnings = append(warnings, w...)
			}
			if test.imageConfig != nil {
				w, err := ValidateImageConfig(context.Background(), test.imageConfig)
				if test.imageExpectedErr != "" {
					assert.Contains(t, err.Error(), test.imageExpectedErr)
				} else {
					assert.NoError(t, err)
					assert.Equal(t, test.imageExpected, test.imageConfig)
				}
				warnings = append(warnings, w...)
			}
			if test.serverConfig != nil {
				w, err := ValidateServerConfig(context.Background(), test.serverConfig)
				if test.serverExpectedErr != "" {
					assert.Contains(t, err.Error(), test.serverExpectedErr)
				} else {
					assert.NoError(t, err)
					assert.Equal(t, test.serverExpected, test.serverConfig)
				}
				warnings = append(warnings, w...)
			}

			if len(test.warnings) > 0 {
				assert.ElementsMatch(t, test.warnings, warnings)
			} else {
				assert.Len(t, warnings, 0)
			}
		})
	}
}

func TestHostAccessingSandbox(t *testing.T) {
	privilegedContext := &criruntime.PodSandboxConfig{
		Linux: &criruntime.LinuxPodSandboxConfig{
			SecurityContext: &criruntime.LinuxSandboxSecurityContext{
				Privileged: true,
			},
		},
	}
	nonPrivilegedContext := &criruntime.PodSandboxConfig{
		Linux: &criruntime.LinuxPodSandboxConfig{
			SecurityContext: &criruntime.LinuxSandboxSecurityContext{
				Privileged: false,
			},
		},
	}
	hostNamespace := &criruntime.PodSandboxConfig{
		Linux: &criruntime.LinuxPodSandboxConfig{
			SecurityContext: &criruntime.LinuxSandboxSecurityContext{
				Privileged: false,
				NamespaceOptions: &criruntime.NamespaceOption{
					Network: criruntime.NamespaceMode_NODE,
					Pid:     criruntime.NamespaceMode_NODE,
					Ipc:     criruntime.NamespaceMode_NODE,
				},
			},
		},
	}
	tests := []struct {
		name   string
		config *criruntime.PodSandboxConfig
		want   bool
	}{
		{"Security Context is nil", nil, false},
		{"Security Context is privileged", privilegedContext, false},
		{"Security Context is not privileged", nonPrivilegedContext, false},
		{"Security Context namespace host access", hostNamespace, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hostAccessingSandbox(tt.config); got != tt.want {
				t.Errorf("hostAccessingSandbox() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidateImagePullTimeout(t *testing.T) {
	testCases := []struct {
		name        string
		imageConfig ImageConfig
		expectErr   bool
	}{
		{
			name:        "zero timeout rejected with transfer service",
			imageConfig: ImageConfig{UseLocalImagePull: false, ImagePullProgressTimeout: "0s"},
			expectErr:   true,
		},
		{
			name:        "zero duration in another unit rejected with transfer service",
			imageConfig: ImageConfig{UseLocalImagePull: false, ImagePullProgressTimeout: "0ms"},
			expectErr:   true,
		},
		{
			name:        "zero timeout allowed with local image pull",
			imageConfig: ImageConfig{UseLocalImagePull: true, ImagePullProgressTimeout: "0s"},
			expectErr:   false,
		},
		{
			name:        "non-zero timeout allowed with transfer service",
			imageConfig: ImageConfig{UseLocalImagePull: false, ImagePullProgressTimeout: "5m"},
			expectErr:   false,
		},
		{
			name:        "empty timeout allowed",
			imageConfig: ImageConfig{UseLocalImagePull: false, ImagePullProgressTimeout: ""},
			expectErr:   false,
		},
		{
			name:        "invalid timeout rejected with transfer service",
			imageConfig: ImageConfig{UseLocalImagePull: false, ImagePullProgressTimeout: "abc"},
			expectErr:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateImagePullTimeout(&tc.imageConfig)
			if tc.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCheckLocalImagePullConfigs(t *testing.T) {
	testCases := []struct {
		name            string
		imageConfigFn   func(*ImageConfig)
		expectLocalPull bool
	}{
		{
			name: "already using local pull",
			imageConfigFn: func(ic *ImageConfig) {
				ic.UseLocalImagePull = true
			},
			expectLocalPull: true,
		},
		{
			name: "no conflicting configs",
			imageConfigFn: func(ic *ImageConfig) {
				ic.Snapshotter = "overlayfs"
				ic.ImagePullProgressTimeout = "5m"
				ic.StatsCollectPeriod = 10
			},
			expectLocalPull: false,
		},
		{
			name: "DisableSnapshotAnnotations triggers local pull",
			imageConfigFn: func(ic *ImageConfig) {
				if runtime.GOOS == "windows" {
					ic.DisableSnapshotAnnotations = true
				} else {
					ic.DisableSnapshotAnnotations = false
				}
			},
			expectLocalPull: true,
		},
		{
			name: "DiscardUnpackedLayers triggers local pull",
			imageConfigFn: func(ic *ImageConfig) {
				ic.DiscardUnpackedLayers = true
			},
			expectLocalPull: true,
		},
		{
			name: "Registry.Mirrors triggers local pull",
			imageConfigFn: func(ic *ImageConfig) {
				ic.Registry.Mirrors = map[string]Mirror{
					"docker.io": {
						Endpoints: []string{"https://mirror.example.com"},
					},
				}
			},
			expectLocalPull: true,
		},
		{
			name: "Registry.Configs triggers local pull",
			imageConfigFn: func(ic *ImageConfig) {
				ic.Registry.Configs = map[string]RegistryConfig{
					"docker.io": {
						Auth: &AuthConfig{
							Username: "user",
							Password: "pass",
						},
					},
				}
			},
			expectLocalPull: true,
		},
		{
			name: "Registry.Auths triggers local pull",
			imageConfigFn: func(ic *ImageConfig) {
				ic.Registry.Auths = map[string]AuthConfig{
					"https://docker.io": {
						Username: "user",
						Password: "pass",
					},
				}
			},
			expectLocalPull: true,
		},
		{
			name: "MaxConcurrentDownloads triggers local pull",
			imageConfigFn: func(ic *ImageConfig) {
				ic.MaxConcurrentDownloads = 5
			},
			expectLocalPull: true,
		},
		{
			name: "MaxConcurrentDownloads when set to 3 don't trigger local pull",
			imageConfigFn: func(ic *ImageConfig) {
				ic.MaxConcurrentDownloads = 3
			},
			expectLocalPull: false,
		},
		{
			name: "IgnoreDescriptorURLs triggers local pull",
			imageConfigFn: func(ic *ImageConfig) {
				ic.IgnoreDescriptorURLs = true
			},
			expectLocalPull: true,
		},
		{
			name: "ImagePullWithSyncFs doesn't trigger local pull",
			imageConfigFn: func(ic *ImageConfig) {
				ic.ImagePullWithSyncFs = true
			},
			expectLocalPull: false,
		},
		{
			name: "Registry.ConfigPath and Headers don't trigger local pull",
			imageConfigFn: func(ic *ImageConfig) {
				ic.Registry.ConfigPath = "/etc/containerd/certs.d"
				ic.Registry.Headers = map[string][]string{
					"User-Agent": {"containerd/2.x"},
				}
			},
			expectLocalPull: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			config := DefaultImageConfig()
			imageConfig := &config
			tc.imageConfigFn(imageConfig)
			CheckLocalImagePullConfigs(ctx, imageConfig)
			assert.Equal(t, tc.expectLocalPull, imageConfig.UseLocalImagePull)
		})
	}
}

func TestEnforceLocalPullDestinationPolicyDefaultAndParse(t *testing.T) {
	defaultCfg := DefaultImageConfig()
	require.NotNil(t, defaultCfg.EnforceLocalPullDestinationPolicy)
	assert.True(t, *defaultCfg.EnforceLocalPullDestinationPolicy)

	var zeroCfg ImageConfig
	assert.Nil(t, zeroCfg.EnforceLocalPullDestinationPolicy)
	assert.True(t, netpolicy.EnforceBool(zeroCfg.EnforceLocalPullDestinationPolicy))

	for _, tc := range []struct {
		name     string
		tomlData string
		expected bool
	}{
		{
			name: "omitted keeps default true",
			tomlData: `
use_local_image_pull = true
`,
			expected: true,
		},
		{
			name: "explicit false",
			tomlData: `
enforce_local_pull_destination_policy = false
`,
			expected: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultImageConfig()
			require.NoError(t, toml.Unmarshal([]byte(tc.tomlData), &cfg))
			require.NotNil(t, cfg.EnforceLocalPullDestinationPolicy)
			assert.Equal(t, tc.expected, *cfg.EnforceLocalPullDestinationPolicy)
		})
	}

	jsonCfg := DefaultImageConfig()
	require.NoError(t, json.Unmarshal([]byte(`{"enforceLocalPullDestinationPolicy":false}`), &jsonCfg))
	require.NotNil(t, jsonCfg.EnforceLocalPullDestinationPolicy)
	assert.False(t, *jsonCfg.EnforceLocalPullDestinationPolicy)

	marshaled, err := json.Marshal(jsonCfg)
	require.NoError(t, err)
	assert.Contains(t, string(marshaled), `"enforceLocalPullDestinationPolicy":false`)
}

func TestDefaultConfigEnableCRIU(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only supported on Linux")
	}
	cfg := DefaultRuntimeConfig()
	assert.NotNil(t, cfg.EnableCRIU)
	assert.True(t, *cfg.EnableCRIU)
}
