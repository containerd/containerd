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

package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"
	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"

	"github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/core/streaming"
	"github.com/containerd/containerd/v2/core/transfer"
	transferimage "github.com/containerd/containerd/v2/core/transfer/image"
	"github.com/containerd/containerd/v2/core/transfer/proxy"
	transferregistry "github.com/containerd/containerd/v2/core/transfer/registry"
	"github.com/containerd/containerd/v2/internal/netpolicy"
	"github.com/containerd/containerd/v2/internal/netpolicy/netpolicytest"
	"github.com/containerd/containerd/v2/internal/unpackerr"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins"
	contentlocal "github.com/containerd/containerd/v2/plugins/content/local"
	_ "github.com/containerd/containerd/v2/plugins/transfer"
)

func TestMain(m *testing.M) {
	netpolicytest.MainWithoutProxy(m)
}

func TestTransferServiceGRPCDescriptorURLDestinationPolicy(t *testing.T) {
	layerBytes := []byte("layer-content-from-registry")
	layerDgst := digest.FromBytes(layerBytes)
	configBytes := []byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`)
	configDgst := digest.FromBytes(configBytes)

	var (
		forbiddenHits atomic.Int32
		blobHits      atomic.Int32
	)
	forbiddenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forbiddenHits.Add(1)
		w.Header().Set("Content-Type", ocispec.MediaTypeImageLayer)
		w.Header().Set("Content-Length", strconv.Itoa(len(layerBytes)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(layerBytes)
	}))
	t.Cleanup(forbiddenSrv.Close)

	manifest := ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config: ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageConfig,
			Digest:    configDgst,
			Size:      int64(len(configBytes)),
		},
		Layers: []ocispec.Descriptor{{
			MediaType: ocispec.MediaTypeImageLayer,
			Digest:    layerDgst,
			Size:      int64(len(layerBytes)),
			URLs:      []string{forbiddenSrv.URL + "/layer"},
		}},
	}
	manifestBytes, err := json.Marshal(manifest)
	require.NoError(t, err)
	manifestDgst := digest.FromBytes(manifestBytes)

	regSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/repo/manifests/latest", "/v2/repo/manifests/" + manifestDgst.String():
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", manifestDgst.String())
			w.Header().Set("Content-Length", strconv.Itoa(len(manifestBytes)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(manifestBytes)
			}
		case "/v2/repo/blobs/" + configDgst.String():
			w.Header().Set("Content-Type", ocispec.MediaTypeImageConfig)
			w.Header().Set("Content-Length", strconv.Itoa(len(configBytes)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(configBytes)
			}
		case "/v2/repo/blobs/" + layerDgst.String():
			blobHits.Add(1)
			w.Header().Set("Content-Type", ocispec.MediaTypeImageLayer)
			w.Header().Set("Content-Length", strconv.Itoa(len(layerBytes)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(layerBytes)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(regSrv.Close)

	regHost := strings.TrimPrefix(regSrv.URL, "https://")
	hostsDir := t.TempDir()
	defaultDir := filepath.Join(hostsDir, "_default")
	require.NoError(t, os.MkdirAll(defaultDir, 0o755))
	hostsTOML := fmt.Sprintf("server = %q\nskip_verify = true\n", regSrv.URL)
	require.NoError(t, os.WriteFile(filepath.Join(defaultDir, "hosts.toml"), []byte(hostsTOML), 0o600))

	for _, tc := range []struct {
		name              string
		tomlCfg           string
		wantMode          netpolicy.Mode
		wantForbiddenHits int32
		wantBlobHitsMin   int32
	}{
		{
			name:              "enforce",
			tomlCfg:           "unpack_config = []\n",
			wantMode:          netpolicy.ModeEnforce,
			wantForbiddenHits: 0,
			wantBlobHitsMin:   1,
		},
		{
			name:              "report_only",
			tomlCfg:           "unpack_config = []\nenforce_destination_policy = false\n",
			wantMode:          netpolicy.ModeReportOnly,
			wantForbiddenHits: 1,
			wantBlobHitsMin:   0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forbiddenHits.Store(0)
			blobHits.Store(0)

			// Build the io.containerd.transfer.v1.local plugin through its registration
			// and put the gRPC transfer service handler in front of it.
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
			require.NoError(t, ps.Add((&plugin.Registration{
				Type: plugins.StreamingPlugin,
				ID:   "manager",
				InitFn: func(*plugin.InitContext) (any, error) {
					return stubStreamManager{}, nil
				},
			}).Init(baseIC)))

			var localReg *plugin.Registration
			for _, r := range registry.Graph(func(*plugin.Registration) bool { return false }) {
				if r.Type == plugins.TransferPlugin && r.ID == "local" {
					rc := r
					localReg = &rc
					break
				}
			}
			require.NotNil(t, localReg, "local transfer plugin registration not found")

			// Disable unpack configs so pull tests content transfer without a snapshotter.
			cfgVal := reflect.New(reflect.TypeOf(localReg.Config).Elem())
			cfgVal.Elem().Set(reflect.ValueOf(localReg.Config).Elem())
			// Clone the pointer so decoding does not mutate localReg.Config's shared default.
			if f := cfgVal.Elem().FieldByName("EnforceDestinationPolicy"); f.IsValid() && !f.IsNil() {
				v := f.Elem().Bool()
				f.Set(reflect.ValueOf(&v))
			}
			localCfg := cfgVal.Interface()
			require.NoError(t, toml.Unmarshal([]byte(tc.tomlCfg), localCfg))
			localIC := plugin.NewContext(t.Context(), ps, nil)
			localIC.Config = localCfg
			require.NoError(t, ps.Add(localReg.Init(localIC)))

			svcInst, err := newService(plugin.NewContext(t.Context(), ps, nil))
			require.NoError(t, err)
			svc := svcInst.(*service)
			assert.Equal(t, tc.wantMode, svc.policyMode)

			// proxy.NewTransferrer marshals OCIRegistry on the client side and unmarshals
			// it in the gRPC handler with the local transfer plugin's policy mode on ctx.
			tr := proxy.NewTransferrer(svc, nil)

			imgRef := regHost + "/repo:latest"
			ctx := namespaces.WithNamespace(t.Context(), "test")
			src, err := transferregistry.NewOCIRegistry(ctx, imgRef, transferregistry.WithHostDir(hostsDir))
			require.NoError(t, err)
			dst := transferimage.NewStore(imgRef)

			err = tr.Transfer(ctx, src, dst)
			require.NoError(t, err)
			assert.Equal(t, tc.wantForbiddenHits, forbiddenHits.Load())
			assert.GreaterOrEqual(t, blobHits.Load(), tc.wantBlobHitsMin)
		})
	}
}

type stubStreamManager struct {
	streaming.StreamManager
}

type failingTransferrer struct{}

func (failingTransferrer) Transfer(context.Context, any, any, ...transfer.Opt) error {
	return errors.Join(unpackerr.New(errors.New("open /srv/a")), unpackerr.New(errors.New("stat /srv/b")))
}

func TestTransferUnpackFailure(t *testing.T) {
	svc := &service{transferrers: []transfer.Transferrer{failingTransferrer{}}}
	tr := proxy.NewTransferrer(svc, nil)
	src, err := transferregistry.NewOCIRegistry(t.Context(), "example.org/repo:latest")
	require.NoError(t, err)
	err = tr.Transfer(t.Context(), src, transferimage.NewStore("example.org/repo:latest"))
	require.EqualError(t, err, "unpack failed\nunpack failed")
}
