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
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/containerd/platforms"

	"github.com/containerd/containerd/v2/core/transfer"
	"github.com/containerd/containerd/v2/internal/cri/annotations"
	criconfig "github.com/containerd/containerd/v2/internal/cri/config"
	"github.com/containerd/containerd/v2/internal/cri/labels"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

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

func TestSnapshotterFromPodSandboxConfig(t *testing.T) {
	defaultSnapshotter := "native"
	runtimeSnapshotter := "devmapper"
	tests := []struct {
		desc                string
		podSandboxConfig    *runtime.PodSandboxConfig
		runtimeHandler      string
		expectedSnapshotter string
		expectedErr         bool
	}{
		{
			desc:                "should return default snapshotter for nil podSandboxConfig",
			runtimeHandler:      "",
			expectedSnapshotter: defaultSnapshotter,
		},
		{
			desc:                "should return default snapshotter for empty runtimeHandler",
			podSandboxConfig:    &runtime.PodSandboxConfig{},
			runtimeHandler:      "",
			expectedSnapshotter: defaultSnapshotter,
		},
		{
			desc:                "should return default snapshotter for runtime not found",
			podSandboxConfig:    &runtime.PodSandboxConfig{},
			runtimeHandler:      "runtime-not-exists",
			expectedSnapshotter: defaultSnapshotter,
		},
		{
			desc:                "should return snapshotter for existing runtime",
			podSandboxConfig:    &runtime.PodSandboxConfig{},
			runtimeHandler:      "existing-runtime",
			expectedSnapshotter: runtimeSnapshotter,
		},
		{
			desc: "should fall back to annotation when runtimeHandler is empty",
			podSandboxConfig: &runtime.PodSandboxConfig{
				Annotations: map[string]string{
					annotations.RuntimeHandler: "existing-runtime",
				},
			},
			runtimeHandler:      "",
			expectedSnapshotter: runtimeSnapshotter,
		},
		{
			desc: "should prefer runtimeHandler parameter over annotation",
			podSandboxConfig: &runtime.PodSandboxConfig{
				Annotations: map[string]string{
					annotations.RuntimeHandler: "runtime-not-exists",
				},
			},
			runtimeHandler:      "existing-runtime",
			expectedSnapshotter: runtimeSnapshotter,
		},
		{
			desc: "should return default when annotation has unknown runtime and runtimeHandler is empty",
			podSandboxConfig: &runtime.PodSandboxConfig{
				Annotations: map[string]string{
					annotations.RuntimeHandler: "runtime-not-exists",
				},
			},
			runtimeHandler:      "",
			expectedSnapshotter: defaultSnapshotter,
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
			snapshotter, err := cri.snapshotterFromPodSandboxConfig(context.Background(), "test-image", tt.podSandboxConfig, tt.runtimeHandler)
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
			assert.NoError(t, reporter.optionUpdateClient(client))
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
	t.Run("repeated lookups reuse cached transport", func(t *testing.T) {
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

		hostsFn := c.registryHosts(context.Background(), nil, nil)

		first, err := hostsFn("registry-a.example.com")
		require.NoError(t, err)
		require.Len(t, first, 2)

		second, err := hostsFn("registry-a.example.com")
		require.NoError(t, err)
		require.Len(t, second, 2)

		for i := range first {
			tr1, ok := first[i].Client.Transport.(*http.Transport)
			require.True(t, ok)
			tr2, ok := second[i].Client.Transport.(*http.Transport)
			require.True(t, ok)
			assert.Same(t, tr1, tr2)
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

		hostsFn := c.registryHosts(context.Background(), nil, nil)

		localHosts, err := hostsFn("localhost:5000")
		require.NoError(t, err)
		require.Len(t, localHosts, 3)

		remoteHosts, err := hostsFn("registry-a.example.com")
		require.NoError(t, err)
		require.Len(t, remoteHosts, 2)

		otherHosts, err := hostsFn("registry-b.example.com")
		require.NoError(t, err)
		require.Len(t, otherHosts, 1)

		localHTTPMirror, ok := localHosts[0].Client.Transport.(*http.Transport)
		require.True(t, ok)
		localHTTPSMirror, ok := localHosts[1].Client.Transport.(*http.Transport)
		require.True(t, ok)
		localDefault, ok := localHosts[2].Client.Transport.(*http.Transport)
		require.True(t, ok)

		remoteHTTPMirror, ok := remoteHosts[0].Client.Transport.(*http.Transport)
		require.True(t, ok)
		remoteDefault, ok := remoteHosts[1].Client.Transport.(*http.Transport)
		require.True(t, ok)

		otherDefault, ok := otherHosts[0].Client.Transport.(*http.Transport)
		require.True(t, ok)

		// localhost + http sets InsecureSkipVerify; https and non-localhost do not.
		require.NotNil(t, localHTTPMirror.TLSClientConfig)
		assert.True(t, localHTTPMirror.TLSClientConfig.InsecureSkipVerify)
		require.NotNil(t, localDefault.TLSClientConfig)
		assert.True(t, localDefault.TLSClientConfig.InsecureSkipVerify)
		assert.Nil(t, localHTTPSMirror.TLSClientConfig)
		assert.Nil(t, remoteHTTPMirror.TLSClientConfig)
		assert.Nil(t, remoteDefault.TLSClientConfig)
		assert.Nil(t, otherDefault.TLSClientConfig)

		// Every distinct (scheme, host, insecureSkipVerify) gets its own transport.
		all := []*http.Transport{
			localHTTPMirror,
			localHTTPSMirror,
			localDefault,
			remoteHTTPMirror,
			remoteDefault,
			otherDefault,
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

		hostsFn := c.registryHosts(context.Background(), nil, nil)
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
