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
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/containerd/callscreen"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	introspectionapi "github.com/containerd/containerd/api/services/introspection/v1"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/internal/cri/annotations"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	"github.com/containerd/containerd/v2/internal/cri/labels"
	imagestore "github.com/containerd/containerd/v2/internal/cri/store/image"
	"github.com/containerd/containerd/v2/internal/kmutex"
	"github.com/containerd/containerd/v2/internal/netpolicy/netpolicytest"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins"
	contentlocal "github.com/containerd/containerd/v2/plugins/content/local"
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
		test := test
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
		test := test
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
		test := test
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
		test := test
		t.Run(test.desc, func(t *testing.T) {
			c, _ := newTestCRIService()
			c.config.ImageDecryption.KeyModel = test.keyModel
			got := len(c.encryptedImagesPullOpts())
			assert.Equal(t, test.expectedOpts, got)
		})
	}
}

func TestSnapshotterFromPodSandboxConfig(t *testing.T) {
	defaultSnapshotter := "native"
	runtimeSnapshotter := "devmapper"
	tests := []struct {
		desc                string
		podSandboxConfig    *runtime.PodSandboxConfig
		expectedSnapshotter string
		expectedErr         bool
	}{
		{
			desc:                "should return default snapshotter for nil podSandboxConfig",
			expectedSnapshotter: defaultSnapshotter,
		},
		{
			desc:                "should return default snapshotter for nil podSandboxConfig.Annotations",
			podSandboxConfig:    &runtime.PodSandboxConfig{},
			expectedSnapshotter: defaultSnapshotter,
		},
		{
			desc: "should return default snapshotter for empty podSandboxConfig.Annotations",
			podSandboxConfig: &runtime.PodSandboxConfig{
				Annotations: make(map[string]string),
			},
			expectedSnapshotter: defaultSnapshotter,
		},
		{
			desc: "should return default snapshotter for runtime not found",
			podSandboxConfig: &runtime.PodSandboxConfig{
				Annotations: map[string]string{
					annotations.RuntimeHandler: "runtime-not-exists",
				},
			},
			expectedSnapshotter: defaultSnapshotter,
		},
		{
			desc: "should return snapshotter provided in podSandboxConfig.Annotations",
			podSandboxConfig: &runtime.PodSandboxConfig{
				Annotations: map[string]string{
					annotations.RuntimeHandler: "existing-runtime",
				},
			},
			expectedSnapshotter: runtimeSnapshotter,
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			cri, _ := newTestCRIService()
			cri.config.Snapshotter = defaultSnapshotter
			cri.runtimePlatforms["existing-runtime"] = ImagePlatform{
				Platform:    platforms.DefaultSpec(),
				Snapshotter: runtimeSnapshotter,
			}
			snapshotter, err := cri.snapshotterFromPodSandboxConfig(context.Background(), "test-image", tt.podSandboxConfig)
			assert.Equal(t, tt.expectedSnapshotter, snapshotter)
			if tt.expectedErr {
				assert.Error(t, err)
			}
		})
	}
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
			pinnedImages:  map[string]string{"sandbox": "k8s.gcr.io/pause:3.10"},
			pullImageName: "k8s.gcr.io/pause:3.10",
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

		hostsFn := c.registryHosts(t.Context(), nil, nil)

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

		hostsFn := c.registryHosts(t.Context(), nil, nil)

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

		hostsFn := c.registryHosts(t.Context(), nil, nil)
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

		c := newTestPullService(t, criconfig.ImageConfig{
			Registry: criconfig.Registry{
				Mirrors: map[string]criconfig.Mirror{
					mirrorURL.Host: {
						Endpoints: []string{mirror.URL},
					},
				},
			},
		})

		ctx := namespaces.WithNamespace(t.Context(), "k8s.io")
		ref := mirrorURL.Host + "/test/repo:latest"
		_, err = c.PullImage(ctx, ref, nil, nil, "")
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

		c := newTestPullService(t, criconfig.ImageConfig{
			Registry: criconfig.Registry{
				Mirrors: map[string]criconfig.Mirror{
					mirrorURL.Host: {
						Endpoints: []string{mirror.URL},
					},
				},
			},
		})

		ctx := namespaces.WithNamespace(t.Context(), "k8s.io")
		ref := mirrorURL.Host + "/repo:latest"
		_, err = c.PullImage(ctx, ref, nil, nil, "")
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

		c := newTestPullService(t, criconfig.ImageConfig{
			EnforceLocalPullDestinationPolicy: new(false),
			Registry: criconfig.Registry{
				Mirrors: map[string]criconfig.Mirror{
					"registry.example.invalid": {
						Endpoints: []string{mirror.URL},
					},
				},
			},
		})

		reportCtx, hook := netpolicytest.WithCapturedLog(namespaces.WithNamespace(t.Context(), "k8s.io"))
		imageID, err := c.PullImage(reportCtx, "registry.example.invalid/test/repo:latest", nil, nil, "")
		require.NoError(t, err)
		assert.Equal(t, img.configDesc.Digest.String(), imageID)
		pulled, err := c.images.Get(reportCtx, imageID)
		require.NoError(t, err)
		assert.Equal(t, img.manifestDesc.Digest, pulled.Target.Digest)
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

			c := newTestPullService(t, criconfig.ImageConfig{
				EnforceLocalPullDestinationPolicy: tc.enforce,
				Registry: criconfig.Registry{
					ConfigPath: configDir,
				},
			})

			ctx, hook := netpolicytest.WithCapturedLog(namespaces.WithNamespace(t.Context(), "k8s.io"))
			imageID, err := c.PullImage(ctx, ref, nil, nil, "")
			require.NoError(t, err)
			assert.Equal(t, img.configDesc.Digest.String(), imageID)
			pulled, err := c.images.Get(ctx, imageID)
			require.NoError(t, err)
			assert.Equal(t, img.manifestDesc.Digest, pulled.Target.Digest)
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

		c := newTestPullService(t, criconfig.ImageConfig{
			Registry: criconfig.Registry{
				ConfigPath: writeCRITLSRegistryHostDir(t, redirectURL.Host),
			},
		})

		ctx := namespaces.WithNamespace(t.Context(), "k8s.io")
		_, err = c.PullImage(ctx, redirectURL.Host+"/test/repo:latest", nil, nil, "")
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.Positive(t, registryHits.Load())
		assert.Equal(t, int32(0), forbiddenHits.Load())
	})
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

func newTestPullService(t *testing.T, cfg criconfig.ImageConfig) *CRIImageService {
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
	imgStore := metadata.NewImageStore(db)
	cli, err := containerd.New("", containerd.WithServices(
		containerd.WithContentStore(db.ContentStore()),
		containerd.WithImageStore(imgStore),
		containerd.WithLeasesService(metadata.NewLeaseManager(db)),
		containerd.WithSnapshotters(map[string]snapshots.Snapshotter{"test": sn}),
		containerd.WithDiffService(memDiffService{}),
		containerd.WithIntrospectionService(memIntrospectionService{}),
	))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, cli.Close())
	})

	if cfg.Snapshotter == "" {
		cfg.Snapshotter = "test"
	}
	if cfg.ImagePullProgressTimeout == "" {
		cfg.ImagePullProgressTimeout = "0s"
	}
	return &CRIImageService{
		config:                      cfg,
		images:                      imgStore,
		imageStore:                  imagestore.NewStore(imgStore, db.ContentStore(), platforms.Default()),
		client:                      cli,
		unpackDuplicationSuppressor: kmutex.New(),
	}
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
				hostsFn := c.registryHosts(ctx, nil, reporter.optionUpdateClient)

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
