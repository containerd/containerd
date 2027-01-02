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

package images

import (
	"bytes"
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/containerd/platforms"
	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"
	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"

	"github.com/containerd/containerd/v2/core/metadata"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	"github.com/containerd/containerd/v2/internal/netpolicy"
	"github.com/containerd/containerd/v2/plugins"
	contentlocal "github.com/containerd/containerd/v2/plugins/content/local"
	_ "github.com/containerd/containerd/v2/plugins/transfer"
)

func TestSandboxImageConfigMigration(t *testing.T) {
	image := "rancher/mirrored-pause:3.10.2-amd64"
	grpcCri := map[string]any{
		"sandbox_image": image,
	}
	pluginConfigs := map[string]any{
		string(plugins.GRPCPlugin) + ".cri": grpcCri,
	}
	configMigration(context.Background(), 2, pluginConfigs)
	v, ok := pluginConfigs[string(plugins.CRIServicePlugin)+".images"]
	images := v.(map[string]any)
	require.True(t, ok)
	v, ok = images["pinned_images"]
	require.True(t, ok)
	pinnedImages := v.(map[string]any)
	v, ok = pinnedImages["sandbox"]
	require.True(t, ok)
	sandbox := v.(string)
	assert.Equal(t, image, sandbox)
}

func TestRegistryConfigMigration(t *testing.T) {
	path := "/etc/containerd/certs.d"

	t.Run("omitted enforce_local_pull_destination_policy defaults to true", func(t *testing.T) {
		grpcCri := map[string]any{
			"registry": map[string]any{
				"config_path": path,
			},
		}
		pluginConfigs := map[string]any{
			string(plugins.GRPCPlugin) + ".cri": grpcCri,
		}
		require.NoError(t, configMigration(context.Background(), 2, pluginConfigs))
		v, ok := pluginConfigs[string(plugins.CRIServicePlugin)+".images"]
		require.True(t, ok)
		images := v.(map[string]any)
		v, ok = images["registry"]
		require.True(t, ok)
		registry := v.(map[string]any)
		v, ok = registry["config_path"]
		require.True(t, ok)
		configPath := v.(string)
		assert.Equal(t, path, configPath)
		_, ok = images["enforce_local_pull_destination_policy"]
		assert.False(t, ok)

		raw, err := toml.Marshal(images)
		require.NoError(t, err)
		cfg := criconfig.DefaultImageConfig()
		require.NoError(t, toml.NewDecoder(bytes.NewReader(raw)).DisallowUnknownFields().Decode(&cfg))
		assert.Equal(t, path, cfg.Registry.ConfigPath)
		require.NotNil(t, cfg.EnforceLocalPullDestinationPolicy)
		assert.True(t, *cfg.EnforceLocalPullDestinationPolicy)
	})
}

func TestContainerdImageConfigMigration(t *testing.T) {
	for name, runtimes := range map[string]map[string]any{
		"missing runtimes": nil,
		"empty runtimes":   {},
	} {
		t.Run(name, func(t *testing.T) {
			containerd := map[string]any{
				"snapshotter":                  "zfs",
				"disable_snapshot_annotations": false,
				"discard_unpacked_layers":      true,
			}
			if runtimes != nil {
				containerd["runtimes"] = runtimes
			}
			pluginConfigs := map[string]any{
				string(plugins.GRPCPlugin) + ".cri": map[string]any{"containerd": containerd},
			}
			require.NoError(t, configMigration(t.Context(), 2, pluginConfigs))

			images, ok := pluginConfigs[string(plugins.CRIServicePlugin)+".images"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, "zfs", images["snapshotter"])
			assert.Equal(t, false, images["disable_snapshot_annotations"])
			assert.Equal(t, true, images["discard_unpacked_layers"])
			assert.NotContains(t, images, "runtime_platforms")
		})
	}
}

func TestRuntimePlatformsConfigMigration(t *testing.T) {
	snapshotter := "devmapper"
	grpcCri := map[string]any{
		"containerd": map[string]any{
			"runtimes": map[string]any{
				"kata": map[string]any{
					// Old per-runtime snapshotter key is "snapshotter", not "snapshot".
					"snapshotter": snapshotter,
				},
				// Runtime with no snapshotter should not appear in runtime_platforms.
				"runc": map[string]any{},
			},
		},
	}
	pluginConfigs := map[string]any{
		string(plugins.GRPCPlugin) + ".cri": grpcCri,
	}
	configMigration(context.Background(), 2, pluginConfigs)

	v, ok := pluginConfigs[string(plugins.CRIServicePlugin)+".images"]
	require.True(t, ok)
	images := v.(map[string]any)

	// The destination key is "runtime_platforms" (plural), matching the TOML
	// tag on ImageConfig.RuntimePlatforms.
	v, ok = images["runtime_platforms"]
	require.True(t, ok, "runtime_platforms key must be present after migration")
	runtimePlatforms := v.(map[string]any)

	kata, ok := runtimePlatforms["kata"]
	require.True(t, ok, "kata runtime must be present in runtime_platforms")
	kataConf := kata.(map[string]any)
	assert.Equal(t, platforms.DefaultString(), kataConf["platform"])
	assert.Equal(t, snapshotter, kataConf["snapshotter"])

	_, ok = runtimePlatforms["runc"]
	assert.False(t, ok, "runc has no snapshotter and must not appear in runtime_platforms")
}

func TestTransferDestinationPolicyMode(t *testing.T) {
	var localReg *plugin.Registration
	for _, r := range registry.Graph(func(*plugin.Registration) bool { return false }) {
		if r.Type == plugins.TransferPlugin && r.ID == "local" {
			rc := r
			localReg = &rc
			break
		}
	}
	require.NotNil(t, localReg, "local transfer plugin registration not found")

	for _, tc := range []struct {
		name     string
		tomlCfg  string
		wantMode netpolicy.Mode
	}{
		{
			name:     "default enforce",
			tomlCfg:  "unpack_config = []\n",
			wantMode: netpolicy.ModeEnforce,
		},
		{
			name:     "explicit report-only",
			tomlCfg:  "unpack_config = []\nenforce_destination_policy = false\n",
			wantMode: netpolicy.ModeReportOnly,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, err := contentlocal.NewStore(t.TempDir())
			require.NoError(t, err)
			bdb, err := bolt.Open(filepath.Join(t.TempDir(), "metadata.db"), 0o644, nil)
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, bdb.Close())
			})
			db := metadata.NewDB(bdb, cs, nil)

			ps := plugin.NewPluginSet()
			baseIC := plugin.NewContext(t.Context(), ps, nil)
			require.NoError(t, ps.Add((&plugin.Registration{
				Type: plugins.LeasePlugin,
				ID:   "manager",
				InitFn: func(*plugin.InitContext) (any, error) {
					return metadata.NewLeaseManager(db), nil
				},
			}).Init(baseIC)))
			require.NoError(t, ps.Add((&plugin.Registration{
				Type: plugins.MetadataPlugin,
				ID:   "bolt",
				InitFn: func(*plugin.InitContext) (any, error) {
					return db, nil
				},
			}).Init(baseIC)))

			cfgVal := reflect.New(reflect.TypeOf(localReg.Config).Elem())
			cfgVal.Elem().Set(reflect.ValueOf(localReg.Config).Elem())
			if f := cfgVal.Elem().FieldByName("EnforceDestinationPolicy"); f.IsValid() && !f.IsNil() {
				v := f.Elem().Bool()
				f.Set(reflect.ValueOf(&v))
			}
			localCfg := cfgVal.Interface()
			require.NoError(t, toml.Unmarshal([]byte(tc.tomlCfg), localCfg))

			localIC := plugin.NewContext(t.Context(), ps, nil)
			localIC.Config = localCfg
			require.NoError(t, ps.Add(localReg.Init(localIC)))

			criIC := plugin.NewContext(t.Context(), ps, nil)
			assert.Equal(t, tc.wantMode, transferDestinationPolicyMode(criIC))
		})
	}

	t.Run("no export returns disabled", func(t *testing.T) {
		ps := plugin.NewPluginSet()
		ic := plugin.NewContext(t.Context(), ps, nil)
		require.NoError(t, ps.Add((&plugin.Registration{
			Type: plugins.TransferPlugin,
			ID:   "custom",
			InitFn: func(*plugin.InitContext) (any, error) {
				return struct{}{}, nil
			},
		}).Init(ic)))
		assert.Equal(t, netpolicy.ModeDisabled, transferDestinationPolicyMode(plugin.NewContext(t.Context(), ps, nil)))
	})
}
