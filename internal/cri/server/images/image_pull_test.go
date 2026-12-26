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
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containerd/callscreen"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/containerd/plugin"
	pluginregistry "github.com/containerd/plugin/registry"
	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pelletier/go-toml/v2"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	introspectionapi "github.com/containerd/containerd/api/services/introspection/v1"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/diff"
	ctrdimages "github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/transfer"
	transferimage "github.com/containerd/containerd/v2/core/transfer/image"
	"github.com/containerd/containerd/v2/core/transfer/registry"
	"github.com/containerd/containerd/v2/internal/cri/annotations"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	"github.com/containerd/containerd/v2/internal/cri/labels"
	"github.com/containerd/containerd/v2/internal/kmutex"
	"github.com/containerd/containerd/v2/internal/netpolicy"
	"github.com/containerd/containerd/v2/internal/netpolicy/netpolicytest"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins"
	contentlocal "github.com/containerd/containerd/v2/plugins/content/local"
	_ "github.com/containerd/containerd/v2/plugins/transfer"
)

func TestMain(m *testing.M) {
	netpolicytest.MainWithoutProxy(m)
}

func TestParseAuth(t *testing.T) {
	testUser := "username"
	testPasswd := "password"
	testAuthLen := base64.StdEncoding.EncodedLen(len(testUser + ":" + testPasswd))
	testAuth := make([]byte, testAuthLen)
	base64.StdEncoding.Encode(testAuth, []byte(testUser+":"+testPasswd))
	invalidAuth := make([]byte, testAuthLen)
	base64.StdEncoding.Encode(invalidAuth, []byte(testUser+"@"+testPasswd))
	for _, test := range []struct {
		desc           string
		auth           *runtime.AuthConfig
		host           string
		expectedUser   string
		expectedSecret string
		expectErr      bool
	}{
		{
			desc: "should not return error if auth config is nil",
		},
		{
			desc:      "should not return error if empty auth is provided for access to anonymous registry",
			auth:      &runtime.AuthConfig{},
			expectErr: false,
		},
		{
			desc:           "should support identity token",
			auth:           &runtime.AuthConfig{IdentityToken: "abcd"},
			expectedSecret: "abcd",
		},
		{
			desc: "should support username and password",
			auth: &runtime.AuthConfig{
				Username: testUser,
				Password: testPasswd,
			},
			expectedUser:   testUser,
			expectedSecret: testPasswd,
		},
		{
			desc:           "should support auth",
			auth:           &runtime.AuthConfig{Auth: string(testAuth)},
			expectedUser:   testUser,
			expectedSecret: testPasswd,
		},
		{
			desc:      "should return error for invalid auth",
			auth:      &runtime.AuthConfig{Auth: string(invalidAuth)},
			expectErr: true,
		},
		{
			desc: "should return empty auth if server address doesn't match",
			auth: &runtime.AuthConfig{
				Username:      testUser,
				Password:      testPasswd,
				ServerAddress: "https://registry-1.io",
			},
			host:           "registry-2.io",
			expectedUser:   "",
			expectedSecret: "",
		},
		{
			desc: "should return auth if server address matches",
			auth: &runtime.AuthConfig{
				Username:      testUser,
				Password:      testPasswd,
				ServerAddress: "https://registry-1.io",
			},
			host:           "registry-1.io",
			expectedUser:   testUser,
			expectedSecret: testPasswd,
		},
		{
			desc: "should return auth if server address is not specified",
			auth: &runtime.AuthConfig{
				Username: testUser,
				Password: testPasswd,
			},
			host:           "registry-1.io",
			expectedUser:   testUser,
			expectedSecret: testPasswd,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			u, s, err := ParseAuth(test.auth, test.host)
			assert.Equal(t, test.expectErr, err != nil)
			assert.Equal(t, test.expectedUser, u)
			assert.Equal(t, test.expectedSecret, s)
		})
	}
}

func TestRegistryEndpoints(t *testing.T) {
	for _, test := range []struct {
		desc     string
		mirrors  map[string]criconfig.Mirror
		host     string
		expected []string
	}{
		{
			desc: "no mirror configured",
			mirrors: map[string]criconfig.Mirror{
				"registry-1.io": {
					Endpoints: []string{
						"https://registry-1.io",
						"https://registry-2.io",
					},
				},
			},
			host: "registry-3.io",
			expected: []string{
				"https://registry-3.io",
			},
		},
		{
			desc: "mirror configured",
			mirrors: map[string]criconfig.Mirror{
				"registry-3.io": {
					Endpoints: []string{
						"https://registry-1.io",
						"https://registry-2.io",
					},
				},
			},
			host: "registry-3.io",
			expected: []string{
				"https://registry-1.io",
				"https://registry-2.io",
				"https://registry-3.io",
			},
		},
		{
			desc: "wildcard mirror configured",
			mirrors: map[string]criconfig.Mirror{
				"*": {
					Endpoints: []string{
						"https://registry-1.io",
						"https://registry-2.io",
					},
				},
			},
			host: "registry-3.io",
			expected: []string{
				"https://registry-1.io",
				"https://registry-2.io",
				"https://registry-3.io",
			},
		},
		{
			desc: "host should take precedence if both host and wildcard mirrors are configured",
			mirrors: map[string]criconfig.Mirror{
				"*": {
					Endpoints: []string{
						"https://registry-1.io",
					},
				},
				"registry-3.io": {
					Endpoints: []string{
						"https://registry-2.io",
					},
				},
			},
			host: "registry-3.io",
			expected: []string{
				"https://registry-2.io",
				"https://registry-3.io",
			},
		},
		{
			desc: "default endpoint in list with http",
			mirrors: map[string]criconfig.Mirror{
				"registry-3.io": {
					Endpoints: []string{
						"https://registry-1.io",
						"https://registry-2.io",
						"http://registry-3.io",
					},
				},
			},
			host: "registry-3.io",
			expected: []string{
				"https://registry-1.io",
				"https://registry-2.io",
				"http://registry-3.io",
			},
		},
		{
			desc: "default endpoint in list with https",
			mirrors: map[string]criconfig.Mirror{
				"registry-3.io": {
					Endpoints: []string{
						"https://registry-1.io",
						"https://registry-2.io",
						"https://registry-3.io",
					},
				},
			},
			host: "registry-3.io",
			expected: []string{
				"https://registry-1.io",
				"https://registry-2.io",
				"https://registry-3.io",
			},
		},
		{
			desc: "default endpoint in list with path",
			mirrors: map[string]criconfig.Mirror{
				"registry-3.io": {
					Endpoints: []string{
						"https://registry-1.io",
						"https://registry-2.io",
						"https://registry-3.io/path",
					},
				},
			},
			host: "registry-3.io",
			expected: []string{
				"https://registry-1.io",
				"https://registry-2.io",
				"https://registry-3.io/path",
			},
		},
		{
			desc: "miss scheme endpoint in list with path",
			mirrors: map[string]criconfig.Mirror{
				"registry-3.io": {
					Endpoints: []string{
						"https://registry-3.io",
						"registry-1.io",
						"127.0.0.1:1234",
					},
				},
			},
			host: "registry-3.io",
			expected: []string{
				"https://registry-3.io",
				"https://registry-1.io",
				"http://127.0.0.1:1234",
			},
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			c, _ := newTestCRIService()
			c.config.Registry.Mirrors = test.mirrors
			got, err := c.registryEndpoints(test.host)
			assert.NoError(t, err)
			assert.Equal(t, test.expected, got)
		})
	}
}

func TestRegistryEndpointsConcurrent(t *testing.T) {
	configured := make([]string, 1, 2)
	configured[0] = "mirror.example.com"
	c, _ := newTestCRIService()
	c.config.Registry.Mirrors = map[string]criconfig.Mirror{
		"registry-a.example.com": {
			Endpoints: configured,
		},
	}

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				got, err := c.registryEndpoints("registry-a.example.com")
				assert.NoError(t, err)
				assert.Equal(t, []string{
					"https://mirror.example.com",
					"https://registry-a.example.com",
				}, got)
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, []string{"mirror.example.com"}, configured)
	assert.Empty(t, configured[:cap(configured)][1])
}

func TestDefaultScheme(t *testing.T) {
	for _, test := range []struct {
		desc     string
		host     string
		expected string
	}{
		{
			desc:     "should use http by default for localhost",
			host:     "localhost",
			expected: "http",
		},
		{
			desc:     "should use http by default for localhost with port",
			host:     "localhost:8080",
			expected: "http",
		},
		{
			desc:     "should use http by default for 127.0.0.1",
			host:     "127.0.0.1",
			expected: "http",
		},
		{
			desc:     "should use http by default for 127.0.0.1 with port",
			host:     "127.0.0.1:8080",
			expected: "http",
		},
		{
			desc:     "should use http by default for ::1",
			host:     "::1",
			expected: "http",
		},
		{
			desc:     "should use http by default for ::1 with port",
			host:     "[::1]:8080",
			expected: "http",
		},
		{
			desc:     "should use https by default for remote host",
			host:     "remote",
			expected: "https",
		},
		{
			desc:     "should use https by default for remote host with port",
			host:     "remote:8080",
			expected: "https",
		},
		{
			desc:     "should use https by default for remote ip",
			host:     "8.8.8.8",
			expected: "https",
		},
		{
			desc:     "should use https by default for remote ip with port",
			host:     "8.8.8.8:8080",
			expected: "https",
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			got := defaultScheme(test.host)
			assert.Equal(t, test.expected, got)
		})
	}
}

// Temporarily remove for v2 upgrade
func TestEncryptedImagePullOpts(t *testing.T) {
	for _, test := range []struct {
		desc         string
		keyModel     string
		expectedOpts int
	}{
		{
			desc:         "node key model should return one unpack opt",
			keyModel:     criconfig.KeyModelNode,
			expectedOpts: 1,
		},
		{
			desc:         "no key model selected should default to node key model",
			keyModel:     "",
			expectedOpts: 0,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			c, _ := newTestCRIService()
			c.config.ImageDecryption.KeyModel = test.keyModel
			got := len(c.encryptedImagesPullOpts())
			assert.Equal(t, test.expectedOpts, got)
		})
	}
}

func TestResolveRequestRuntimeHandler(t *testing.T) {
	defaultSnapshotter := "native"
	runtimeSnapshotter := "devmapper"
	runtimePlatform := ocispec.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}
	tests := []struct {
		desc                string
		podSandboxConfig    *runtime.PodSandboxConfig
		runtimeHandler      string
		defaultRuntimeName  string
		expectedSnapshotter string
		expectedPlatform    *ocispec.Platform
		expectedErr         bool
	}{
		{
			desc:                "should use default runtime handler for nil podSandboxConfig",
			expectedSnapshotter: defaultSnapshotter,
		},
		{
			desc:                "should use default runtime handler for empty runtimeHandler",
			podSandboxConfig:    &runtime.PodSandboxConfig{},
			expectedSnapshotter: defaultSnapshotter,
		},
		{
			desc:                "should use snapshotter for existing runtime",
			podSandboxConfig:    &runtime.PodSandboxConfig{},
			runtimeHandler:      "existing-runtime",
			expectedSnapshotter: runtimeSnapshotter,
		},
		{
			desc:                "should honor explicit runtime handler with nil podSandboxConfig",
			runtimeHandler:      "existing-runtime",
			expectedSnapshotter: runtimeSnapshotter,
		},
		{
			desc:                "should use platform configured for the runtime handler",
			runtimeHandler:      "platform-runtime",
			expectedSnapshotter: runtimeSnapshotter,
			expectedPlatform:    &runtimePlatform,
		},
		{
			desc:                "should resolve default runtime handler without configured platform",
			podSandboxConfig:    &runtime.PodSandboxConfig{},
			defaultRuntimeName:  "existing-runtime",
			expectedSnapshotter: runtimeSnapshotter,
		},
		{
			desc:                "should resolve default runtime handler with configured platform",
			podSandboxConfig:    &runtime.PodSandboxConfig{},
			defaultRuntimeName:  "platform-runtime",
			expectedSnapshotter: runtimeSnapshotter,
			expectedPlatform:    &runtimePlatform,
		},
		{
			desc:             "should reject unknown runtime handler",
			podSandboxConfig: &runtime.PodSandboxConfig{},
			runtimeHandler:   "runtime-not-exists",
			expectedErr:      true,
		},
		{
			desc: "should fall back to annotation when runtimeHandler is empty",
			podSandboxConfig: &runtime.PodSandboxConfig{
				Annotations: map[string]string{
					annotations.RuntimeHandler: "existing-runtime",
				},
			},
			expectedSnapshotter: runtimeSnapshotter,
		},
		{
			desc: "should ignore unknown runtime handler from annotation",
			podSandboxConfig: &runtime.PodSandboxConfig{
				Annotations: map[string]string{
					annotations.RuntimeHandler: "runtime-not-exists",
				},
			},
			expectedSnapshotter: defaultSnapshotter,
		},
		{
			desc:           "should prefer runtimeHandler parameter over annotation",
			runtimeHandler: "platform-runtime",
			podSandboxConfig: &runtime.PodSandboxConfig{
				Annotations: map[string]string{
					annotations.RuntimeHandler: "runtime-not-exists",
				},
			},
			expectedSnapshotter: runtimeSnapshotter,
			expectedPlatform:    &runtimePlatform,
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			cri, _ := newTestCRIService()
			cri.config.Snapshotter = defaultSnapshotter
			cri.UpdateDefaultRuntimeName(tt.defaultRuntimeName)
			cri.runtimePlatforms["existing-runtime"] = &ImagePlatform{
				Snapshotter: runtimeSnapshotter,
			}
			cri.runtimePlatforms["platform-runtime"] = &ImagePlatform{
				Platform:    &runtimePlatform,
				Snapshotter: runtimeSnapshotter,
			}
			h, err := cri.resolveRequestRuntimeHandler(context.Background(), tt.podSandboxConfig, tt.runtimeHandler)
			if tt.expectedErr {
				assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedSnapshotter, h.Snapshotter)
			assert.Equal(t, tt.expectedPlatform, h.Platform)
		})
	}
}

func TestPullImageRuntimeHandler(t *testing.T) {
	cri, _ := newTestCRIService()

	_, err := cri.PullImage(context.Background(), "test-image", nil, nil, "runtime-not-exists")
	assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
}

func TestRuntimeHandlerPullBackends(t *testing.T) {
	platform := ocispec.Platform{
		OS:           "windows",
		Architecture: "amd64",
		OSVersion:    "10.0.20348",
		OSFeatures:   []string{"win32k"},
	}

	t.Run("local pull", func(t *testing.T) {
		client := &pullTestClient{
			pull: func(_ context.Context, _ string, opts ...containerd.RemoteOpt) (containerd.Image, error) {
				remote := &containerd.RemoteContext{}
				for _, opt := range opts {
					require.NoError(t, opt(nil, remote))
				}
				require.Equal(t, "native", remote.Snapshotter)
				require.True(t, remote.PlatformMatcher.Match(platform))
				return nil, errdefs.ErrUnavailable
			},
		}
		c := &CRIImageService{
			client: client,
			config: criconfig.ImageConfig{DisableSnapshotAnnotations: true},
		}

		_, _, err := c.pullImageWithLocalPull(context.Background(), "example.com/test:latest", nil, "native", &platform, nil, time.Minute)
		require.ErrorIs(t, err, errdefs.ErrUnavailable)
	})

	t.Run("transfer pull", func(t *testing.T) {
		transferrer := &pullTestTransferrer{
			transfer: func(_ context.Context, _, destination any, _ ...transfer.Opt) error {
				store := destination.(*transferimage.Store)
				require.Equal(t, []ocispec.Platform{platform}, store.Platforms())
				require.Equal(t, platform, store.UnpackPlatforms()[0].Platform)
				require.Equal(t, "native", store.UnpackPlatforms()[0].Snapshotter)
				return nil
			},
		}
		client := &pullTestClient{
			getImageWithPlatform: func(_ context.Context, ref string, matcher platforms.MatchComparer) (containerd.Image, error) {
				require.True(t, matcher.Match(platform))
				return containerd.NewImageWithPlatform(&containerd.Client{}, ctrdimages.Image{Name: ref}, matcher), nil
			},
		}
		c := &CRIImageService{client: client, transferrer: transferrer}

		image, _, err := c.pullImageWithTransferService(context.Background(), "example.com/test:latest", nil, "native", &platform, nil, time.Minute)
		require.NoError(t, err)
		require.True(t, image.Platform().Match(platform))
	})

	t.Run("unsupported unpack", func(t *testing.T) {
		localCalled := false
		client := &pullTestClient{
			pull: func(_ context.Context, _ string, opts ...containerd.RemoteOpt) (containerd.Image, error) {
				localCalled = true
				remote := &containerd.RemoteContext{}
				for _, opt := range opts {
					require.NoError(t, opt(nil, remote))
				}
				require.Equal(t, platforms.FormatAll(platform), remote.Labels[labels.ImagePlatformLabelKey])
				return nil, errdefs.ErrUnavailable
			},
		}
		transferrer := &pullTestTransferrer{
			supportsUnpack: func(p ocispec.Platform, snapshotter string) bool {
				require.Equal(t, platform, p)
				require.Equal(t, "native", snapshotter)
				return false
			},
			transfer: func(context.Context, any, any, ...transfer.Opt) error {
				t.Fatal("transfer should not be called")
				return nil
			},
		}
		c := &CRIImageService{
			client:           client,
			transferrer:      transferrer,
			runtimePlatforms: map[string]*ImagePlatform{"native": {Snapshotter: "native", Platform: &platform}},
			config:           criconfig.ImageConfig{ImagePullProgressTimeout: "1m", DisableSnapshotAnnotations: true},
		}

		_, err := c.PullImage(context.Background(), "example.com/test:latest", nil, nil, "native")
		require.ErrorIs(t, err, errdefs.ErrUnavailable)
		require.True(t, localCalled)
	})
}

func TestRegistryBearerTokenCache(t *testing.T) {
	const (
		host     = "registry.example"
		ref      = host + "/test:latest"
		manifest = `{"schemaVersion":2}`
	)
	var tokens, challenges atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wantToken := "token-" + r.Header.Get("X-Tenant")
		if r.URL.Path == "/token" {
			tokens.Add(1)
			fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600}`, wantToken)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+wantToken {
			challenges.Add(1)
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="http://%s/token",service="test",scope="repository:test:pull"`, r.Host))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Docker-Content-Digest", digest.FromString(manifest).String())
		w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
		if r.Method == http.MethodGet {
			io.WriteString(w, manifest)
		}
	}))
	defer server.Close()

	root := t.TempDir()
	dir := filepath.Join(root, host)
	require.NoError(t, os.Mkdir(dir, 0755))
	writeHosts := func(tenant string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "hosts.toml"), []byte(fmt.Sprintf("server = %q\n[header]\nX-Tenant = %q\n", server.URL, tenant)), 0644))
	}
	writeHosts("one")

	fetchManifest := func(ctx context.Context, f transfer.Fetcher, desc ocispec.Descriptor) {
		t.Helper()
		rc, err := f.Fetch(ctx, desc)
		require.NoError(t, err)
		defer rc.Close()
		data, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.Equal(t, manifest, string(data))
	}
	image := containerd.NewImage(&containerd.Client{}, ctrdimages.Image{Name: ref})
	c := &CRIImageService{
		config: criconfig.ImageConfig{Registry: criconfig.Registry{
			ConfigPath: t.TempDir() + string(os.PathListSeparator) + root,
		}},
		authCache: docker.NewAuthCache(),
		client: &pullTestClient{
			pull: func(ctx context.Context, ref string, opts ...containerd.RemoteOpt) (containerd.Image, error) {
				remote := &containerd.RemoteContext{}
				for _, opt := range opts {
					require.NoError(t, opt(nil, remote))
				}
				name, desc, err := remote.Resolver.Resolve(ctx, ref)
				require.NoError(t, err)
				f, err := remote.Resolver.Fetcher(ctx, name)
				require.NoError(t, err)
				fetchManifest(ctx, f, desc)
				return image, nil
			},
			getImage: func(context.Context, string) (containerd.Image, error) { return image, nil },
		},
		transferrer: &pullTestTransferrer{
			transfer: func(ctx context.Context, source, _ any, _ ...transfer.Opt) error {
				reg := source.(*registry.OCIRegistry)
				name, desc, err := reg.Resolve(ctx)
				require.NoError(t, err)
				f, err := reg.Fetcher(ctx, name)
				require.NoError(t, err)
				fetchManifest(ctx, f, desc)
				return nil
			},
		},
	}
	credentials := func(string) (string, string, error) { return "test-user", "test-secret", nil }
	pullLocal := func(wantTokens, wantChallenges int32) uint64 {
		t.Helper()
		_, n, err := c.pullImageWithLocalPull(t.Context(), ref, credentials, "native", nil, nil, time.Minute)
		require.NoError(t, err)
		assert.Equal(t, wantTokens, tokens.Load())
		assert.Equal(t, wantChallenges, challenges.Load())
		return n
	}
	pullTransfer := func(wantTokens, wantChallenges int32) {
		t.Helper()
		_, _, err := c.pullImageWithTransferService(t.Context(), ref, credentials, "native", nil, nil, time.Minute)
		require.NoError(t, err)
		assert.Equal(t, wantTokens, tokens.Load())
		assert.Equal(t, wantChallenges, challenges.Load())
	}

	pullLocal(1, 1)
	pullTransfer(1, 1)
	assert.Equal(t, uint64(len(manifest)), pullLocal(1, 1))
	writeHosts("two")
	pullTransfer(2, 2)
	assert.Equal(t, uint64(len(manifest)), pullLocal(2, 2))
}

func TestTransferRegistryHostDirs(t *testing.T) {
	const host = "127.0.0.1"
	manifest := `{"schemaVersion":2}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v2/test/manifests/latest", r.URL.Path)
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Docker-Content-Digest", digest.FromString(manifest).String())
		w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
	}))
	defer server.Close()

	root := t.TempDir()
	dir := filepath.Join(root, host)
	require.NoError(t, os.Mkdir(dir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hosts.toml"), []byte(fmt.Sprintf("server = %q\n", server.URL)), 0644))
	src, err := registry.NewOCIRegistry(t.Context(), host+"/test:latest", registry.WithHostDir(t.TempDir()+string(os.PathListSeparator)+root))
	require.NoError(t, err)
	a, err := src.MarshalAny(t.Context(), nil)
	require.NoError(t, err)
	var dst registry.OCIRegistry
	require.NoError(t, dst.UnmarshalAny(t.Context(), nil, a))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, desc, err := dst.Resolve(ctx)
	require.NoError(t, err)
	assert.Equal(t, digest.FromString(manifest), desc.Digest)
}

func TestPersistedImagePlatform(t *testing.T) {
	platform := ocispec.Platform{
		OS:           "windows",
		Architecture: "amd64",
		OSVersion:    "10.0.20348",
		OSFeatures:   []string{"win32k"},
	}
	ref := "example.com/test:latest"
	image := containerd.NewImage(&containerd.Client{}, ctrdimages.Image{
		Name:   ref,
		Labels: map[string]string{labels.ImagePlatformLabelKey: platforms.FormatAll(platform)},
	})

	t.Run("event update", func(t *testing.T) {
		client := &pullTestClient{
			getImage: func(context.Context, string) (containerd.Image, error) {
				return image, nil
			},
			getImageWithPlatform: func(_ context.Context, _ string, matcher platforms.MatchComparer) (containerd.Image, error) {
				require.True(t, matcher.Match(platform))
				return nil, errdefs.ErrUnavailable
			},
		}
		c := &CRIImageService{client: client}
		require.ErrorIs(t, c.UpdateImage(context.Background(), ref), errdefs.ErrUnavailable)
	})

	t.Run("recovery", func(t *testing.T) {
		called := false
		client := &pullTestClient{
			listImages: func(context.Context, ...string) ([]containerd.Image, error) {
				return []containerd.Image{image}, nil
			},
			getImageWithPlatform: func(_ context.Context, _ string, matcher platforms.MatchComparer) (containerd.Image, error) {
				called = true
				require.True(t, matcher.Match(platform))
				return nil, errdefs.ErrUnavailable
			},
		}
		c := &CRIImageService{client: client}
		require.NoError(t, c.CheckImages(context.Background()))
		require.True(t, called)
	})
}

func TestImageGetLabels(t *testing.T) {

	criService, _ := newTestCRIService()

	tests := []struct {
		name          string
		expectedLabel map[string]string
		pinnedImages  map[string]string
		pullImageName string
	}{
		{
			name:          "pinned image labels should get added on sandbox image",
			expectedLabel: map[string]string{labels.ImageLabelKey: labels.ImageLabelValue, labels.PinnedImageLabelKey: labels.PinnedImageLabelValue},
			pinnedImages:  map[string]string{"sandbox": "registry.k8s.io/pause:3.10.2"},
			pullImageName: "registry.k8s.io/pause:3.10.2",
		},
		{
			name:          "pinned image labels should get added on sandbox image without tag",
			expectedLabel: map[string]string{labels.ImageLabelKey: labels.ImageLabelValue, labels.PinnedImageLabelKey: labels.PinnedImageLabelValue},
			pinnedImages:  map[string]string{"sandboxnotag": "k8s.gcr.io/pause", "sandbox": "k8s.gcr.io/pause:latest"},
			pullImageName: "k8s.gcr.io/pause:latest",
		},
		{
			name:          "pinned image labels should get added on sandbox image specified with tag and digest both",
			expectedLabel: map[string]string{labels.ImageLabelKey: labels.ImageLabelValue, labels.PinnedImageLabelKey: labels.PinnedImageLabelValue},
			pinnedImages: map[string]string{
				"sandboxtagdigest": "k8s.gcr.io/pause:3.9@sha256:45b23dee08af5e43a7fea6c4cf9c25ccf269ee113168c19722f87876677c5cb2",
				"sandbox":          "k8s.gcr.io/pause@sha256:45b23dee08af5e43a7fea6c4cf9c25ccf269ee113168c19722f87876677c5cb2",
			},
			pullImageName: "k8s.gcr.io/pause@sha256:45b23dee08af5e43a7fea6c4cf9c25ccf269ee113168c19722f87876677c5cb2",
		},

		{
			name:          "pinned image labels should get added on sandbox image specified with digest",
			expectedLabel: map[string]string{labels.ImageLabelKey: labels.ImageLabelValue, labels.PinnedImageLabelKey: labels.PinnedImageLabelValue},
			pinnedImages:  map[string]string{"sandbox": "k8s.gcr.io/pause@sha256:45b23dee08af5e43a7fea6c4cf9c25ccf269ee113168c19722f87876677c5cb2"},
			pullImageName: "k8s.gcr.io/pause@sha256:45b23dee08af5e43a7fea6c4cf9c25ccf269ee113168c19722f87876677c5cb2",
		},

		{
			name:          "pinned image labels should not get added on other image",
			expectedLabel: map[string]string{labels.ImageLabelKey: labels.ImageLabelValue},
			pinnedImages:  map[string]string{"sandbox": "k8s.gcr.io/pause:3.9"},
			pullImageName: "k8s.gcr.io/random:latest",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			criService.config.PinnedImages = tt.pinnedImages
			labels := criService.getLabels(context.Background(), tt.pullImageName)
			assert.Equal(t, tt.expectedLabel, labels)

		})
	}
}

func TestTransferProgressReporter(t *testing.T) {

	tests := []struct {
		name     string
		setup    func(*transferProgressReporter) chan struct{}
		progress []transfer.Progress
		check    func(*testing.T, *transferProgressReporter, <-chan struct{})
	}{
		{
			name: "PullImageWithCompleteEvent",
			progress: []transfer.Progress{
				{
					Name: "layer1",
					Desc: &ocispec.Descriptor{
						MediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
						Digest:    "sha256:abcdef",
						Size:      1000,
					},
					Total:    1000,
					Progress: 500,
					Event:    "downloading",
				},
				{
					Name: "layer1",
					Desc: &ocispec.Descriptor{
						MediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
						Digest:    "sha256:abcdef",
						Size:      1000,
					},
					Total:    1000,
					Progress: 1000,
					Event:    "complete",
				},
			},
			check: func(t *testing.T, r *transferProgressReporter, cancelCalled <-chan struct{}) {
				activeReqs, totalBytesRead, _ := r.reqReporter.status()
				assert.Equal(t, int32(0), activeReqs, "Expected 0 active requests")
				assert.Equal(t, uint64(1000), totalBytesRead, "Expected 1000 bytes read")
			},
		},
		{
			name: "FinishedDownloadingWithNoCompleteEvent",
			progress: []transfer.Progress{
				{
					Name: "layer1",
					Desc: &ocispec.Descriptor{
						MediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
						Digest:    "sha256:abcdef",
						Size:      1000,
					},
					Total:    1000,
					Progress: 500,
					Event:    "downloading",
				},
				{
					Name: "layer1",
					Desc: &ocispec.Descriptor{
						MediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
						Digest:    "sha256:abcdef",
						Size:      1000,
					},
					Total:    1000,
					Progress: 1000,
					Event:    "downloading",
				},
			},
			check: func(t *testing.T, r *transferProgressReporter, cancelCalled <-chan struct{}) {
				activeReqs, totalBytesRead, _ := r.reqReporter.status()
				assert.Equal(t, int32(0), activeReqs, "Expected 0 active requests")
				assert.Equal(t, uint64(1000), totalBytesRead, "Expected 1000 bytes read")
			},
		},
		{
			name: "NilDescriptorInProgressNode",
			progress: []transfer.Progress{
				{
					Name:     "layer1",
					Total:    1000,
					Progress: 500,
					Event:    "downloading",
				},
			},
			check: func(t *testing.T, r *transferProgressReporter, cancelCalled <-chan struct{}) {
				assert.Equal(t, int32(0), r.reqReporter.activeReqs.Load(), "Expected zero active request")
				assert.Equal(t, uint64(0), r.reqReporter.totalBytesRead.Load(), "Expected zero bytes read")
			},
		},
		{
			name: "EmptyTotalInProgressNode",
			progress: []transfer.Progress{
				{
					Name: "layer1",
					Desc: &ocispec.Descriptor{
						MediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
						Digest:    "sha256:abcdef",
						Size:      1000,
					},
					Total:    0,
					Progress: 500,
					Event:    "downloading",
				},
			},
			check: func(t *testing.T, r *transferProgressReporter, cancelCalled <-chan struct{}) {
				activeReqs, totalBytesRead, _ := r.reqReporter.status()
				assert.Equal(t, int32(0), activeReqs, "Expected zero active request")
				assert.Equal(t, uint64(0), totalBytesRead, "Expected zero bytes read")
			},
		},
		{
			name: "TimeoutDuringPull",
			setup: func(r *transferProgressReporter) chan struct{} {
				r.timeout = 100 * time.Millisecond

				cancelCalled := make(chan struct{})
				originalCancel := r.cancel
				r.cancel = func() {
					originalCancel()
					close(cancelCalled)
				}

				return cancelCalled
			},
			progress: []transfer.Progress{
				{
					Name: "layer1",
					Desc: &ocispec.Descriptor{
						MediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
						Digest:    "sha256:abcdef",
						Size:      1000,
					},
					Total:    1000,
					Progress: 500,
					Event:    "downloading",
				},
				{
					Name: "layer1",
					Desc: &ocispec.Descriptor{
						MediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
						Digest:    "sha256:abcdef",
						Size:      1000,
					},
					Total:    1000,
					Progress: 500,
					Event:    "downloading",
				},
				{
					Name: "layer1",
					Desc: &ocispec.Descriptor{
						MediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
						Digest:    "sha256:abcdef",
						Size:      1000,
					},
					Total:    1000,
					Progress: 500,
					Event:    "downloading",
				},
			},
			check: func(t *testing.T, r *transferProgressReporter, cancelCalled <-chan struct{}) {
				select {
				case <-cancelCalled:
					// Expected behavior: cancel was called
				case <-time.After(150 * time.Millisecond):
					t.Error("Cancel function was not called within the expected timeframe")
				}
			},
		},
		{
			name: "MultipleRequests",
			progress: []transfer.Progress{
				{
					Name: "layer1",
					Desc: &ocispec.Descriptor{
						MediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
						Digest:    "sha256:abcdef1",
						Size:      1000,
					},
					Total:    1000,
					Progress: 500,
					Event:    "downloading",
				},
				{
					Name: "layer2",
					Desc: &ocispec.Descriptor{
						MediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
						Digest:    "sha256:abcdef2",
						Size:      2000,
					},
					Total:    2000,
					Progress: 1000,
					Event:    "downloading",
				},
				{
					Name: "layer1",
					Desc: &ocispec.Descriptor{
						MediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
						Digest:    "sha256:abcdef1",
						Size:      1000,
					},
					Total:    1000,
					Progress: 1000,
					Event:    "complete",
				},
			},
			check: func(t *testing.T, r *transferProgressReporter, cancelCalled <-chan struct{}) {
				activeReqs, totalBytesRead, _ := r.reqReporter.status()
				assert.Equal(t, int32(1), activeReqs, "Expected one active request")
				assert.Equal(t, uint64(2000), totalBytesRead, "Expected 2000 bytes read")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			reporter := &transferProgressReporter{
				reqReporter: pullRequestReporter{},
				pc:          make(chan transfer.Progress),
				statuses:    make(map[string]*transfer.Progress),
				ref:         "test-image:latest",
				timeout:     30 * time.Second,
				cancel:      cancel,
			}

			var cancelCalled chan struct{}
			if tt.setup != nil {
				cancelCalled = tt.setup(reporter)
			}

			go reporter.start(ctx)

			for _, progress := range tt.progress {
				reporter.pc <- progress
				time.Sleep(50 * time.Millisecond) // Allow some time for processing
			}

			if tt.check != nil {
				tt.check(t, reporter, cancelCalled)
			}
		})
	}
}

// TestPullProgressReporter covers the core no-progress cancellation
// behavior of pullProgressReporter: a stuck request (active, no bytes)
// is eventually cancelled, while a progressing request is not.
func TestPullProgressReporter(t *testing.T) {
	t.Run("StuckRequestStillGetsCancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		cancelCalled := make(chan struct{})
		reporter := newPullProgressReporter("test-image:latest", func() {
			select {
			case <-cancelCalled:
			default:
				close(cancelCalled)
			}
		}, 200*time.Millisecond)

		// Start a request immediately (no idle period) and never produce
		// bytes. The reporter must cancel after timeout elapses.
		reporter.reqReporter.incRequest()
		reporter.start(ctx)

		select {
		case <-cancelCalled:
		case <-time.After(2 * time.Second):
			t.Fatal("stuck request was not cancelled")
		}
	})

	t.Run("ProgressingRequestIsNotCancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		cancelCalled := make(chan struct{})
		reporter := newPullProgressReporter("test-image:latest", func() {
			select {
			case <-cancelCalled:
			default:
				close(cancelCalled)
			}
		}, 200*time.Millisecond)

		reporter.reqReporter.incRequest()
		reporter.start(ctx)

		// Advance bytes faster than timeout so the reporter keeps
		// refreshing lastSeenBytesRead.
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(50 * time.Millisecond)
			defer ticker.Stop()
			for i := 0; i < 10; i++ {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					reporter.reqReporter.incByteRead(1024)
				}
			}
		}()

		select {
		case <-cancelCalled:
			t.Fatal("pull was cancelled despite making byte progress")
		case <-done:
		}
	})

	t.Run("ZeroBodyResponseFollowedByRequestIsNotCancelled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			cancelCalled := make(chan struct{})
			reporter := newPullProgressReporter("test-image:latest", func() {
				select {
				case <-cancelCalled:
				default:
					close(cancelCalled)
				}
			}, 200*time.Millisecond)

			client := &http.Client{
				Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/token":
						time.Sleep(190 * time.Millisecond)
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       io.NopCloser(strings.NewReader("token")),
						}, nil
					case "/v2/test/manifests/latest":
						time.Sleep(160 * time.Millisecond)
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       http.NoBody,
						}, nil
					case "/v2/test/manifests/sha256:1234":
						time.Sleep(160 * time.Millisecond)
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       io.NopCloser(strings.NewReader("manifest")),
						}, nil
					default:
						t.Fatalf("unexpected request path: %s", req.URL.Path)
						return nil, nil
					}
				}),
			}
			client.Transport = reporter.wrapTransport(client.Transport)
			reporter.start(ctx)

			doReq := func(method, url string) {
				req, err := http.NewRequestWithContext(ctx, method, url, nil)
				require.NoError(t, err)
				resp, err := client.Do(req)
				require.NoError(t, err)
				_, err = io.Copy(io.Discard, resp.Body)
				assert.NoError(t, err)
				assert.NoError(t, resp.Body.Close())
			}

			doReq(http.MethodGet, "https://example.com/token")
			doReq(http.MethodHead, "https://example.com/v2/test/manifests/latest")
			doReq(http.MethodGet, "https://example.com/v2/test/manifests/sha256:1234")

			select {
			case <-cancelCalled:
				t.Fatal("pull was cancelled during active GET following a 0-byte HEAD response")
			default:
			}
		})
	})

	t.Run("RequestAfterMissedIdleTransitionIsNotCancelled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			cancelCalled := make(chan struct{})
			reporter := newPullProgressReporter("test-image:latest", func() {
				select {
				case <-cancelCalled:
				default:
					close(cancelCalled)
				}
			}, 200*time.Millisecond)

			// With a 200ms timeout, the reporter ticks every 100ms. Each
			// request finishes within 200ms, and the idle periods fall
			// between ticks.
			reporter.reqReporter.incRequest()
			reporter.reqReporter.incByteRead(1024)
			reporter.start(ctx)

			time.Sleep(120 * time.Millisecond)
			reporter.reqReporter.decRequest()

			time.Sleep(60 * time.Millisecond)
			reporter.reqReporter.incRequest()
			time.Sleep(90 * time.Millisecond)
			reporter.reqReporter.decRequest()

			time.Sleep(20 * time.Millisecond)
			reporter.reqReporter.incRequest()

			select {
			case <-cancelCalled:
				t.Fatal("pull was cancelled before any request exceeded timeout")
			case <-time.After(130 * time.Millisecond):
			}
		})
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type pullTestClient struct {
	listImages           func(context.Context, ...string) ([]containerd.Image, error)
	getImage             func(context.Context, string) (containerd.Image, error)
	pull                 func(context.Context, string, ...containerd.RemoteOpt) (containerd.Image, error)
	getImageWithPlatform func(context.Context, string, platforms.MatchComparer) (containerd.Image, error)
}

func (c *pullTestClient) ListImages(ctx context.Context, filters ...string) ([]containerd.Image, error) {
	if c.listImages != nil {
		return c.listImages(ctx, filters...)
	}
	return nil, nil
}

func (c *pullTestClient) GetImage(ctx context.Context, ref string) (containerd.Image, error) {
	if c.getImage != nil {
		return c.getImage(ctx, ref)
	}
	return nil, errdefs.ErrNotImplemented
}

func (c *pullTestClient) GetImageWithPlatform(ctx context.Context, ref string, platform platforms.MatchComparer) (containerd.Image, error) {
	return c.getImageWithPlatform(ctx, ref, platform)
}

func (c *pullTestClient) Pull(ctx context.Context, ref string, opts ...containerd.RemoteOpt) (containerd.Image, error) {
	return c.pull(ctx, ref, opts...)
}

type pullTestTransferrer struct {
	transfer       func(context.Context, any, any, ...transfer.Opt) error
	supportsUnpack func(ocispec.Platform, string) bool
}

func (t *pullTestTransferrer) Transfer(ctx context.Context, source, destination any, opts ...transfer.Opt) error {
	return t.transfer(ctx, source, destination, opts...)
}

func (t *pullTestTransferrer) SupportsUnpack(_ context.Context, platform ocispec.Platform, snapshotter string) bool {
	return t.supportsUnpack(platform, snapshotter)
}

// fakeObserver records every Observe call so tests can assert both the
// presence and the value of observations without touching the real histogram.
type fakeObserver struct {
	samples []float64
}

func (f *fakeObserver) Observe(v float64) {
	f.samples = append(f.samples, v)
}

func TestRecordImagePullThroughput(t *testing.T) {
	for _, tc := range []struct {
		name        string
		bytesPulled uint64
		duration    time.Duration
		wantSamples int
		wantValue   float64 // only checked when wantSamples == 1
	}{
		{
			name:        "fully cached pull is not observed",
			bytesPulled: 0,
			duration:    2 * time.Second,
			wantSamples: 0,
		},
		{
			name:        "zero duration is not observed",
			bytesPulled: 10 * mibToByte,
			duration:    0,
			wantSamples: 0,
		},
		{
			name:        "cold pull observes MiB/s from fetched bytes",
			bytesPulled: 10 * mibToByte,
			duration:    2 * time.Second,
			wantSamples: 1,
			wantValue:   5.0,
		},
		{
			name: "partial cache hit observes only fetched bytes",
			// 200 MiB image, 150 MiB cached, 50 MiB actually fetched over 1s.
			bytesPulled: 50 * mibToByte,
			duration:    1 * time.Second,
			wantSamples: 1,
			wantValue:   50.0,
		},
		{
			name:        "sub-second pull observes correctly",
			bytesPulled: 25 * mibToByte,
			duration:    500 * time.Millisecond,
			wantSamples: 1,
			wantValue:   50.0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs := &fakeObserver{}
			recordImagePullThroughput(obs, tc.bytesPulled, tc.duration)
			if assert.Len(t, obs.samples, tc.wantSamples) && tc.wantSamples == 1 {
				assert.InDelta(t, tc.wantValue, obs.samples[0], 0.001)
			}
		})
	}
}

func TestRegistryHostsTransportCache(t *testing.T) {
	t.Run("repeated lookups reuse cached screened transport", func(t *testing.T) {
		c := &CRIImageService{
			config: criconfig.ImageConfig{
				Registry: criconfig.Registry{
					Mirrors: map[string]criconfig.Mirror{
						"registry-a.example.com": {
							Endpoints: []string{"https://mirror.example.com"},
						},
					},
				},
			},
		}

		hostsFn := c.registryHosts(t.Context(), nil, nil, nil)

		first, err := hostsFn("registry-a.example.com")
		require.NoError(t, err)
		require.Len(t, first, 2)

		second, err := hostsFn("registry-a.example.com")
		require.NoError(t, err)
		require.Len(t, second, 2)

		for i := range first {
			require.NotNil(t, first[i].Client.Transport)
			_, isPlain := first[i].Client.Transport.(*http.Transport)
			assert.False(t, isPlain)
			assert.Same(t, first[i].Client.Transport, second[i].Client.Transport)
		}
	})

	t.Run("distinct hosts schemes and TLS settings get distinct transports", func(t *testing.T) {
		c := &CRIImageService{
			config: criconfig.ImageConfig{
				Registry: criconfig.Registry{
					Mirrors: map[string]criconfig.Mirror{
						"localhost:5000": {
							Endpoints: []string{
								"http://mirror.example.com",
								"https://mirror.example.com",
							},
						},
						"registry-a.example.com": {
							Endpoints: []string{
								"http://mirror.example.com",
							},
						},
					},
				},
			},
		}

		hostsFn := c.registryHosts(t.Context(), nil, nil, nil)

		localHosts, err := hostsFn("localhost:5000")
		require.NoError(t, err)
		require.Len(t, localHosts, 3)

		remoteHosts, err := hostsFn("registry-a.example.com")
		require.NoError(t, err)
		require.Len(t, remoteHosts, 2)

		otherHosts, err := hostsFn("registry-b.example.com")
		require.NoError(t, err)
		require.Len(t, otherHosts, 1)

		unwrapScreened := func(h docker.RegistryHost) http.RoundTripper {
			require.NotNil(t, h.Client.Transport)
			return h.Client.Transport
		}

		// Every distinct (scheme, host, insecureSkipVerify) gets its own transport.
		all := []http.RoundTripper{
			unwrapScreened(localHosts[0]),
			unwrapScreened(localHosts[1]),
			unwrapScreened(localHosts[2]),
			unwrapScreened(remoteHosts[0]),
			unwrapScreened(remoteHosts[1]),
			unwrapScreened(otherHosts[0]),
		}
		for i := range all {
			for j := i + 1; j < len(all); j++ {
				assert.NotSame(t, all[i], all[j])
			}
		}
	})

	t.Run("concurrent lookups are race-free", func(t *testing.T) {
		c := &CRIImageService{
			config: criconfig.ImageConfig{
				Registry: criconfig.Registry{
					Mirrors: map[string]criconfig.Mirror{
						"registry-a.example.com": {
							Endpoints: []string{"mirror.example.com"},
						},
						"localhost:5000": {
							Endpoints: []string{"http://mirror.example.com"},
						},
						"*": {
							Endpoints: []string{"wildcard.example.com"},
						},
					},
				},
			},
		}

		hostsFn := c.registryHosts(t.Context(), nil, nil, nil)
		targets := []string{
			"registry-a.example.com",
			"registry-b.example.com",
			"localhost:5000",
		}

		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 20 {
					for _, host := range targets {
						hosts, err := hostsFn(host)
						assert.NoError(t, err)
						assert.NotEmpty(t, hosts)
					}
				}
			}()
		}
		wg.Wait()
	})
}

func TestLegacyRegistryHostsDestinationPolicy(t *testing.T) {
	t.Run("default enforces cross-class redirect", func(t *testing.T) {
		mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		}))
		t.Cleanup(mirror.Close)

		mirrorURL, err := url.Parse(mirror.URL)
		require.NoError(t, err)

		_, cli := newTestPullEnv(t)
		c := &CRIImageService{
			client:                      cli,
			unpackDuplicationSuppressor: kmutex.New(),
			config: criconfig.ImageConfig{
				Registry: criconfig.Registry{
					Mirrors: map[string]criconfig.Mirror{
						mirrorURL.Host: {
							Endpoints: []string{mirror.URL},
						},
					},
				},
			},
		}

		ctx := namespaces.WithNamespace(t.Context(), "k8s.io")
		ref := mirrorURL.Host + "/test/repo:latest"
		_, _, err = c.pullImageWithLocalPull(ctx, ref, nil, "test", nil, nil, 0)
		require.Error(t, err)
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	})

	t.Run("default denies token request to forbidden destination", func(t *testing.T) {
		mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://169.254.169.254/token",service="reg",scope="repository:repo:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(mirror.Close)

		mirrorURL, err := url.Parse(mirror.URL)
		require.NoError(t, err)

		_, cli := newTestPullEnv(t)
		c := &CRIImageService{
			client:                      cli,
			unpackDuplicationSuppressor: kmutex.New(),
			config: criconfig.ImageConfig{
				Registry: criconfig.Registry{
					Mirrors: map[string]criconfig.Mirror{
						mirrorURL.Host: {
							Endpoints: []string{mirror.URL},
						},
					},
				},
			},
		}

		ctx := namespaces.WithNamespace(t.Context(), "k8s.io")
		ref := mirrorURL.Host + "/repo:latest"
		_, _, err = c.pullImageWithLocalPull(ctx, ref, nil, "test", nil, nil, 0)
		require.Error(t, err)
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
		assert.Contains(t, err.Error(), "destination policy")
		assert.Contains(t, err.Error(), "REDACTED")
		assert.NotContains(t, err.Error(), "repository:repo:pull")
		assert.NotContains(t, err.Error(), "service=reg")
	})

	t.Run("false selects report-only mode", func(t *testing.T) {
		var plainHits atomic.Int32
		var img testOCIImage
		plainServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			plainHits.Add(1)
			w.Header().Set("Content-Type", ocispec.MediaTypeImageLayer)
			w.Header().Set("Content-Length", strconv.Itoa(len(img.layerBytes)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(img.layerBytes)
		}))
		t.Cleanup(plainServer.Close)

		img = buildTestOCIImage(t, []string{plainServer.URL + "/layer"})

		mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			img.serveRegistry(w, r, nil)
		}))
		t.Cleanup(mirror.Close)

		_, cli := newTestPullEnv(t)
		c := &CRIImageService{
			client:                      cli,
			unpackDuplicationSuppressor: kmutex.New(),
			config: criconfig.ImageConfig{
				EnforceLocalPullDestinationPolicy: new(false),
				Registry: criconfig.Registry{
					Mirrors: map[string]criconfig.Mirror{
						"registry.example.invalid": {
							Endpoints: []string{mirror.URL},
						},
					},
				},
			},
		}

		reportCtx, hook := netpolicytest.WithCapturedLog(namespaces.WithNamespace(t.Context(), "k8s.io"))
		pulled, _, err := c.pullImageWithLocalPull(reportCtx, "registry.example.invalid/test/repo:latest", nil, "test", nil, nil, 0)
		require.NoError(t, err)
		require.NotNil(t, pulled)
		assert.Equal(t, img.manifestDesc.Digest, pulled.Target().Digest)
		assert.Equal(t, int32(1), plainHits.Load())
		assertCRIWarnReason(t, hook, callscreen.ReasonScheme.String())
	})
}

func TestLocalPullConfigPathDestinationPolicy(t *testing.T) {
	var (
		forbiddenHits atomic.Int32
		blobHits      atomic.Int32
		img           testOCIImage
	)
	forbiddenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forbiddenHits.Add(1)
		w.Header().Set("Content-Type", ocispec.MediaTypeImageLayer)
		w.Header().Set("Content-Length", strconv.Itoa(len(img.layerBytes)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(img.layerBytes)
	}))
	t.Cleanup(forbiddenSrv.Close)

	img = buildTestOCIImage(t, []string{forbiddenSrv.URL + "/layer"})

	tlsRegistry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		img.serveRegistry(w, r, &blobHits)
	}))
	t.Cleanup(tlsRegistry.Close)

	regURL, err := url.Parse(tlsRegistry.URL)
	require.NoError(t, err)

	configDir := writeCRITLSRegistryHostDir(t, regURL.Host)
	ref := regURL.Host + "/test/repo:latest"

	for _, tc := range []struct {
		name              string
		enforce           *bool
		expectForbidden   int32
		expectBlobMinHits int32
		expectReportWarn  bool
	}{
		{
			name:              "nil defaults to enforce and falls back to registry blobs",
			enforce:           nil,
			expectForbidden:   0,
			expectBlobMinHits: 1,
		},
		{
			name:              "explicit true enforces and falls back to registry blobs",
			enforce:           new(true),
			expectForbidden:   0,
			expectBlobMinHits: 1,
		},
		{
			name:             "explicit false allows off-origin layer URL in report-only mode",
			enforce:          new(false),
			expectForbidden:  1,
			expectReportWarn: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forbiddenHits.Store(0)
			blobHits.Store(0)

			_, cli := newTestPullEnv(t)
			c := &CRIImageService{
				client:                      cli,
				unpackDuplicationSuppressor: kmutex.New(),
				config: criconfig.ImageConfig{
					EnforceLocalPullDestinationPolicy: tc.enforce,
					Registry: criconfig.Registry{
						ConfigPath: configDir,
					},
				},
			}

			ctx, hook := netpolicytest.WithCapturedLog(namespaces.WithNamespace(t.Context(), "k8s.io"))
			pulled, _, err := c.pullImageWithLocalPull(ctx, ref, nil, "test", nil, nil, 0)
			require.NoError(t, err)
			require.NotNil(t, pulled)
			assert.Equal(t, img.manifestDesc.Digest, pulled.Target().Digest)
			assert.Equal(t, tc.expectForbidden, forbiddenHits.Load())
			if tc.expectBlobMinHits > 0 {
				assert.GreaterOrEqual(t, blobHits.Load(), tc.expectBlobMinHits)
			}
			if tc.expectReportWarn {
				assertCRIWarnReason(t, hook, callscreen.ReasonScheme.String())
			}
		})
	}

	t.Run("denies a registry redirect to plain HTTP", func(t *testing.T) {
		forbiddenHits.Store(0)

		var registryHits atomic.Int32
		redirectRegistry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			registryHits.Add(1)
			http.Redirect(w, r, forbiddenSrv.URL+r.URL.Path, http.StatusFound)
		}))
		t.Cleanup(redirectRegistry.Close)

		redirectURL, err := url.Parse(redirectRegistry.URL)
		require.NoError(t, err)

		_, cli := newTestPullEnv(t)
		c := &CRIImageService{
			client:                      cli,
			unpackDuplicationSuppressor: kmutex.New(),
			config: criconfig.ImageConfig{
				Registry: criconfig.Registry{
					ConfigPath: writeCRITLSRegistryHostDir(t, redirectURL.Host),
				},
			},
		}

		ctx := namespaces.WithNamespace(t.Context(), "k8s.io")
		_, _, err = c.pullImageWithLocalPull(ctx, redirectURL.Host+"/test/repo:latest", nil, "test", nil, nil, 0)
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.Positive(t, registryHits.Load())
		assert.Equal(t, int32(0), forbiddenHits.Load())
	})
}

func TestTransferPullDestinationPolicy(t *testing.T) {
	img := buildTestOCIImage(t, nil)

	var forbiddenHits atomic.Int32
	forbiddenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forbiddenHits.Add(1)
		img.serveRegistry(w, r, nil)
	}))
	t.Cleanup(forbiddenSrv.Close)

	tlsRegistry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.URL.Path == "/v2/test/repo/manifests/latest" {
			// Resolve succeeds on the HTTPS registry.
			w.Header().Set("Content-Type", img.manifestDesc.MediaType)
			w.Header().Set("Docker-Content-Digest", img.manifestDesc.Digest.String())
			w.Header().Set("Content-Length", strconv.Itoa(len(img.manifestBytes)))
			w.WriteHeader(http.StatusOK)
			return
		}
		// Post-resolve manifest and blob fetches redirect to the forbidden HTTP server.
		http.Redirect(w, r, forbiddenSrv.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(tlsRegistry.Close)

	regURL, err := url.Parse(tlsRegistry.URL)
	require.NoError(t, err)

	configDir := writeCRITLSRegistryHostDir(t, regURL.Host)
	ref := regURL.Host + "/test/repo:latest"

	for _, tc := range []struct {
		name                  string
		criLocalPullEnforce   *bool
		transferPluginEnforce bool
		expectDenied          bool
	}{
		{
			name:                  "transfer plugin true enforces even when CRI local pull policy is false",
			criLocalPullEnforce:   new(false),
			transferPluginEnforce: true,
			expectDenied:          true,
		},
		{
			name:                  "transfer plugin true enforces with default CRI config",
			criLocalPullEnforce:   nil,
			transferPluginEnforce: true,
			expectDenied:          true,
		},
		{
			name:                  "transfer plugin false selects report-only even when CRI local pull policy is true",
			criLocalPullEnforce:   new(true),
			transferPluginEnforce: false,
			expectDenied:          false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forbiddenHits.Store(0)
			db, cli := newTestPullEnv(t)
			tr, policyMode := newRealTransferService(t, db, tc.transferPluginEnforce)

			c := &CRIImageService{
				client:             cli,
				transferrer:        tr,
				transferPolicyMode: policyMode,
				config: criconfig.ImageConfig{
					EnforceLocalPullDestinationPolicy: tc.criLocalPullEnforce,
					Registry: criconfig.Registry{
						ConfigPath: configDir,
					},
				},
			}

			ctx, hook := netpolicytest.WithCapturedLog(namespaces.WithNamespace(t.Context(), "k8s.io"))
			pulled, _, err := c.pullImageWithTransferService(ctx, ref, nil, "test", nil, nil, time.Minute)
			if tc.expectDenied {
				require.Error(t, err)
				assert.ErrorIs(t, err, callscreen.ErrDenied)
				assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
				assert.Equal(t, int32(0), forbiddenHits.Load())
				return
			}
			require.NoError(t, err)
			require.NotNil(t, pulled)
			assert.Equal(t, img.manifestDesc.Digest, pulled.Target().Digest)
			assert.GreaterOrEqual(t, forbiddenHits.Load(), int32(1))
			assertCRIWarnReason(t, hook, callscreen.ReasonScheme.String())
		})
	}
}

type testOCIImage struct {
	layerBytes    []byte
	layerDesc     ocispec.Descriptor
	configBytes   []byte
	configDesc    ocispec.Descriptor
	manifestBytes []byte
	manifestDesc  ocispec.Descriptor
}

func buildTestOCIImage(t *testing.T, layerURLs []string) testOCIImage {
	t.Helper()
	layerBytes := []byte("test-layer-payload")
	layerDigest := digest.FromBytes(layerBytes)
	layerDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    layerDigest,
		Size:      int64(len(layerBytes)),
		URLs:      layerURLs,
	}

	p := platforms.DefaultSpec()
	cfg := ocispec.Image{
		Platform: p,
		RootFS: ocispec.RootFS{
			Type:    "layers",
			DiffIDs: []digest.Digest{layerDigest},
		},
	}
	configBytes, err := json.Marshal(cfg)
	require.NoError(t, err)
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(configBytes),
		Size:      int64(len(configBytes)),
	}

	manifest := ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{layerDesc},
	}
	manifestBytes, err := json.Marshal(manifest)
	require.NoError(t, err)
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestBytes),
		Size:      int64(len(manifestBytes)),
	}

	return testOCIImage{
		layerBytes:    layerBytes,
		layerDesc:     layerDesc,
		configBytes:   configBytes,
		configDesc:    configDesc,
		manifestBytes: manifestBytes,
		manifestDesc:  manifestDesc,
	}
}

func (img testOCIImage) serveRegistry(w http.ResponseWriter, r *http.Request, layerBlobHits *atomic.Int32) {
	switch r.URL.Path {
	case "/v2/test/repo/manifests/latest", "/v2/test/repo/manifests/" + img.manifestDesc.Digest.String():
		w.Header().Set("Content-Type", img.manifestDesc.MediaType)
		w.Header().Set("Docker-Content-Digest", img.manifestDesc.Digest.String())
		w.Header().Set("Content-Length", strconv.Itoa(len(img.manifestBytes)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(img.manifestBytes)
		}
	case "/v2/test/repo/blobs/" + img.configDesc.Digest.String():
		w.Header().Set("Content-Type", img.configDesc.MediaType)
		w.Header().Set("Content-Length", strconv.Itoa(len(img.configBytes)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(img.configBytes)
		}
	case "/v2/test/repo/blobs/" + img.layerDesc.Digest.String():
		if layerBlobHits != nil {
			layerBlobHits.Add(1)
		}
		w.Header().Set("Content-Type", img.layerDesc.MediaType)
		w.Header().Set("Content-Length", strconv.Itoa(len(img.layerBytes)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(img.layerBytes)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newTestPullEnv(t *testing.T) (*metadata.DB, imageClient) {
	t.Helper()
	cs, err := contentlocal.NewStore(t.TempDir())
	require.NoError(t, err)

	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "metadata.db"), 0o644, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, bdb.Close())
	})

	sn := newMemSnapshotter()
	db := metadata.NewDB(bdb, cs, map[string]snapshots.Snapshotter{"test": sn})
	cli, err := containerd.New("", containerd.WithServices(
		containerd.WithContentStore(db.ContentStore()),
		containerd.WithImageStore(metadata.NewImageStore(db)),
		containerd.WithLeasesService(metadata.NewLeaseManager(db)),
		containerd.WithSnapshotters(map[string]snapshots.Snapshotter{"test": sn}),
		containerd.WithDiffService(memDiffService{}),
		containerd.WithIntrospectionService(memIntrospectionService{}),
	))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, cli.Close())
	})
	return db, &platformImageClient{Client: cli}
}

func newRealTransferService(t *testing.T, db *metadata.DB, enforce bool) (transfer.Transferrer, netpolicy.Mode) {
	t.Helper()
	var transferReg *plugin.Registration
	for _, r := range pluginregistry.Graph(func(*plugin.Registration) bool { return false }) {
		if r.Type == plugins.TransferPlugin && r.ID == "local" {
			regCopy := r
			transferReg = &regCopy
			break
		}
	}
	require.NotNil(t, transferReg, "local transfer plugin registration not found")

	ps := plugin.NewPluginSet()
	baseCtx := plugin.NewContext(t.Context(), ps, nil)
	require.NoError(t, ps.Add((&plugin.Registration{
		Type: plugins.MetadataPlugin,
		ID:   "bolt",
		InitFn: func(*plugin.InitContext) (any, error) {
			return db, nil
		},
	}).Init(baseCtx)))
	require.NoError(t, ps.Add((&plugin.Registration{
		Type: plugins.LeasePlugin,
		ID:   "manager",
		InitFn: func(*plugin.InitContext) (any, error) {
			return metadata.NewLeaseManager(db), nil
		},
	}).Init(baseCtx)))
	require.NoError(t, ps.Add((&plugin.Registration{
		Type: plugins.SnapshotPlugin,
		ID:   "test",
		InitFn: func(*plugin.InitContext) (any, error) {
			return db.Snapshotter("test"), nil
		},
	}).Init(baseCtx)))
	require.NoError(t, ps.Add((&plugin.Registration{
		Type: plugins.DiffPlugin,
		ID:   "memdiff",
		InitFn: func(ic *plugin.InitContext) (any, error) {
			ic.Meta.Platforms = []ocispec.Platform{platforms.DefaultSpec()}
			return memDiffService{}, nil
		},
	}).Init(baseCtx)))

	cfgVal := reflect.New(reflect.TypeOf(transferReg.Config).Elem())
	cfgVal.Elem().Set(reflect.ValueOf(transferReg.Config).Elem())
	// Clear the pointer shared with the registered config so that decoding allocates a new value.
	cfgVal.Elem().FieldByName("EnforceDestinationPolicy").SetZero()
	cfg := cfgVal.Interface()
	cfgTOML := fmt.Sprintf("enforce_destination_policy = %t\n[[unpack_config]]\n  platform = %q\n  snapshotter = \"test\"\n",
		enforce, platforms.Format(platforms.DefaultSpec()))
	require.NoError(t, toml.Unmarshal([]byte(cfgTOML), cfg))

	ic := plugin.NewContext(t.Context(), ps, nil)
	ic.Config = cfg
	inst, err := transferReg.InitFn(ic)
	require.NoError(t, err)
	tr, ok := inst.(transfer.Transferrer)
	require.True(t, ok)
	return tr, netpolicy.ParseMode(ic.Meta.Exports[netpolicy.ExportKey])
}

type memIntrospectionService struct{}

func (memIntrospectionService) Plugins(_ context.Context, _ ...string) (*introspectionapi.PluginsResponse, error) {
	return &introspectionapi.PluginsResponse{
		Plugins: []*introspectionapi.Plugin{
			{
				Type: string(plugins.SnapshotPlugin),
				ID:   "test",
			},
		},
	}, nil
}

func (memIntrospectionService) Server(_ context.Context) (*introspectionapi.ServerResponse, error) {
	return &introspectionapi.ServerResponse{}, nil
}

func (memIntrospectionService) PluginInfo(_ context.Context, _, _ string, _ any) (*introspectionapi.PluginInfoResponse, error) {
	return &introspectionapi.PluginInfoResponse{}, nil
}

type memDiffService struct{}

func (memDiffService) Apply(_ context.Context, desc ocispec.Descriptor, _ []mount.Mount, _ ...diff.ApplyOpt) (ocispec.Descriptor, error) {
	return ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    desc.Digest,
		Size:      desc.Size,
	}, nil
}

func (memDiffService) Compare(_ context.Context, _, _ []mount.Mount, _ ...diff.Opt) (ocispec.Descriptor, error) {
	return ocispec.Descriptor{}, errdefs.ErrNotImplemented
}

type memSnapshotter struct {
	mu    sync.Mutex
	infos map[string]snapshots.Info
}

func newMemSnapshotter() *memSnapshotter {
	return &memSnapshotter{infos: make(map[string]snapshots.Info)}
}

func (s *memSnapshotter) Stat(_ context.Context, key string) (snapshots.Info, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, ok := s.infos[key]
	if !ok {
		return snapshots.Info{}, errdefs.ErrNotFound
	}
	return info, nil
}

func (s *memSnapshotter) Update(_ context.Context, info snapshots.Info, _ ...string) (snapshots.Info, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.infos[info.Name]; !ok {
		return snapshots.Info{}, errdefs.ErrNotFound
	}
	s.infos[info.Name] = info
	return info, nil
}

func (s *memSnapshotter) Usage(_ context.Context, key string) (snapshots.Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.infos[key]; !ok {
		return snapshots.Usage{}, errdefs.ErrNotFound
	}
	return snapshots.Usage{}, nil
}

func (s *memSnapshotter) Mounts(_ context.Context, key string) ([]mount.Mount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.infos[key]; !ok {
		return nil, errdefs.ErrNotFound
	}
	return nil, nil
}

func (s *memSnapshotter) Prepare(_ context.Context, key, parent string, opts ...snapshots.Opt) ([]mount.Mount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.infos[key]; ok {
		return nil, errdefs.ErrAlreadyExists
	}
	var base snapshots.Info
	for _, opt := range opts {
		if err := opt(&base); err != nil {
			return nil, err
		}
	}
	base.Name = key
	base.Parent = parent
	base.Kind = snapshots.KindActive
	s.infos[key] = base
	return nil, nil
}

func (s *memSnapshotter) View(_ context.Context, key, parent string, opts ...snapshots.Opt) ([]mount.Mount, error) {
	return s.Prepare(context.Background(), key, parent, opts...)
}

func (s *memSnapshotter) Commit(_ context.Context, name, key string, opts ...snapshots.Opt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.infos[name]; ok {
		return errdefs.ErrAlreadyExists
	}
	active, ok := s.infos[key]
	if !ok {
		return errdefs.ErrNotFound
	}
	delete(s.infos, key)
	active.Name = name
	active.Kind = snapshots.KindCommitted
	for _, opt := range opts {
		if err := opt(&active); err != nil {
			return err
		}
	}
	s.infos[name] = active
	return nil
}

func (s *memSnapshotter) Remove(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.infos, key)
	return nil
}

func (s *memSnapshotter) Walk(_ context.Context, fn snapshots.WalkFunc, _ ...string) error {
	s.mu.Lock()
	snapshotInfos := make([]snapshots.Info, 0, len(s.infos))
	for _, info := range s.infos {
		snapshotInfos = append(snapshotInfos, info)
	}
	s.mu.Unlock()
	for _, info := range snapshotInfos {
		if err := fn(context.Background(), info); err != nil {
			return err
		}
	}
	return nil
}

func (s *memSnapshotter) Close() error {
	return nil
}

func assertCRIWarnReason(t *testing.T, hook *netpolicytest.LogCaptureHook, wantReason string) {
	t.Helper()
	for _, entry := range hook.Entries() {
		if entry.Level == logrus.WarnLevel && entry.Data["reason"] == wantReason {
			return
		}
	}
	assert.Failf(t, "missing report-only warning log", "expected warn log entry with reason %q", wantReason)
}

func writeCRITLSRegistryHostDir(t *testing.T, hostPort string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "_default")
	require.NoError(t, os.MkdirAll(dir, 0o755))

	hostsTOML := fmt.Sprintf("server = %q\nskip_verify = true\n", "https://"+hostPort)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hosts.toml"), []byte(hostsTOML), 0o644))
	return root
}

func startCRICountingTCPListener(t *testing.T) (port string, conns *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	var count atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			count.Add(1)
			_ = c.Close()
		}
	}()

	_, port, err = net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	return port, &count
}

func TestLegacyRegistryMirrorsSkipsMalformedEntries(t *testing.T) {
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`)
	manifestDigest := digest.FromBytes(manifest)

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/test/repo/manifests/latest" {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
			w.Header().Set("Docker-Content-Digest", manifestDigest.String())
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(manifest)
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(upstreamSrv.Close)
	upstreamHost := strings.TrimPrefix(upstreamSrv.URL, "http://")

	skippedPort, skippedConns := startCRICountingTCPListener(t)

	cases := []struct {
		name      string
		malformed string
	}{
		{
			name:      "empty hostname",
			malformed: "http://:" + skippedPort,
		},
		{
			name:      "non-http scheme httpx",
			malformed: "httpx://127.0.0.1:" + skippedPort,
		},
		{
			name:      "non-http scheme ftp",
			malformed: "ftp://mirror.example.com",
		},
	}

	modes := []struct {
		name    string
		enforce *bool
	}{
		{name: "enforce", enforce: new(true)},
		{name: "report-only", enforce: new(false)},
	}

	for _, tc := range cases {
		for _, m := range modes {
			t.Run(tc.name+"/"+m.name, func(t *testing.T) {
				skippedConns.Store(0)

				c := &CRIImageService{
					config: criconfig.ImageConfig{
						EnforceLocalPullDestinationPolicy: m.enforce,
						Registry: criconfig.Registry{
							Mirrors: map[string]criconfig.Mirror{
								upstreamHost: {
									Endpoints: []string{tc.malformed},
								},
							},
						},
					},
				}

				ctx, hook := netpolicytest.WithCapturedLog(t.Context())
				reporter := newPullProgressReporter(upstreamHost+"/test/repo:latest", func() {}, 0)
				hostsFn := c.registryHosts(ctx, nil, reporter.optionUpdateClient, nil)

				gotHosts, err := hostsFn(upstreamHost)
				require.NoError(t, err)
				require.Len(t, gotHosts, 1)
				assert.Equal(t, upstreamHost, gotHosts[0].Host)

				var warnEntries []*logrus.Entry
				for _, e := range hook.Entries() {
					if e.Level == logrus.WarnLevel {
						warnEntries = append(warnEntries, e)
					}
				}
				require.Len(t, warnEntries, 1)
				assert.Contains(t, warnEntries[0].Message, tc.malformed)
				assert.Contains(t, warnEntries[0].Message, upstreamHost)

				resolver := docker.NewResolver(docker.ResolverOptions{
					Hosts: hostsFn,
				})
				_, desc, err := resolver.Resolve(ctx, upstreamHost+"/test/repo:latest")
				require.NoError(t, err)
				assert.Equal(t, manifestDigest, desc.Digest)
				if strings.Contains(tc.malformed, skippedPort) {
					assert.Equal(t, int32(0), skippedConns.Load(), "skipped mirror target must receive 0 connections")
				}
			})
		}
	}
}
