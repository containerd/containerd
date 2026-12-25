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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/callscreen"
	"github.com/containerd/errdefs"
	"github.com/containerd/log/logtest"
	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/containerd/containerd/v2/internal/netpolicy"
	"github.com/containerd/containerd/v2/internal/netpolicy/netpolicytest"
	"github.com/containerd/containerd/v2/pkg/httpdbg"
)

func TestMain(m *testing.M) {
	netpolicytest.MainWithoutProxy(m)
}

func TestResolverWithHostsDir(t *testing.T) {
	tests := []struct {
		name         string
		enableMirror bool
		enableServer bool
	}{
		{"enable both mirror and server", true, true},
		{"enable mirror only", true, false},
		{"enable server only", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testResolverWithHostsDir(t, "testname", tt.enableMirror, tt.enableServer)
		})
	}
}

// testResolverWithHostsDir tests the resolver with a hosts.toml file in the host directory.
// The hosts.toml has a server and mirror.
// It bootstraps 4 httptest servers: upstream, mirror, server, and token.
// It can test the following scenarios:
// 1. Both mirror and server are enabled -> requests are handled by mirror
// 2. Only mirror is enabled -> requests are handled by mirror
// 3. Only server is enabled -> requests are handled by server
//
// The test ensures the following:
// 1. No requests are sent to upstream server (since `server` is specified)
// 2. Requests are handled (only) by expected http server
// 3. Requests (only) contain the expected header overrides from the hosts.toml
// e.g., mirror header overrides are not applied to server requests, and vice versa
// 4. Header overrides are applied to both registry and token server.
func testResolverWithHostsDir(t *testing.T, name string, enableMirror, enableServer bool) {
	const hostTOMLTemplate = `
server = "%s"
[header]
  User-Agent = "server"
  x-server-custom-1 = "custom server header"

[host."%s".header]
  User-Agent = "mirror"
  x-mirror-custom-1 = "custom mirror header"
`

	mirrorOnlyHeader := func(t *testing.T, r *http.Request) {
		assert.Equal(t, "mirror", r.Header.Get("User-Agent"))
		assert.Equal(t, "custom mirror header", r.Header.Get("x-mirror-custom-1"))
		assert.Empty(t, r.Header.Get("x-server-custom-1")) // no header override from server
	}

	serverOnlyHeader := func(t *testing.T, r *http.Request) {
		assert.Equal(t, "server", r.Header.Get("User-Agent"))
		assert.Empty(t, r.Header.Get("x-mirror-custom-1")) // no header override from mirror
		assert.Equal(t, "custom server header", r.Header.Get("x-server-custom-1"))
	}

	dir := t.TempDir()
	var mirrorTriggered, serverTriggered atomic.Bool

	testFn := func(h http.Handler) (string, docker.ResolverOptions, func()) {
		tokenHandler := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			// ensure token request has the correct headers
			switch {
			case enableMirror:
				mirrorOnlyHeader(t, r)
			case enableServer:
				serverOnlyHeader(t, r)
			}
			if r.Method != http.MethodGet {
				rw.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusOK)
			rw.Write([]byte(`{"access_token":"perfectlyvalidopaquetoken"}`))
		})
		tokenServer, tokenCert := newTLSServer(tokenHandler)
		tokenBase := tokenServer.URL + "/token"

		// Wrap with token auth
		tokenWrapped := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			auth := strings.ToLower(r.Header.Get("Authorization"))
			if auth != "bearer perfectlyvalidopaquetoken" {
				authHeader := fmt.Sprintf("Bearer realm=%q,service=registry,scope=\"repository:testname:pull,pull\"", tokenBase)
				if strings.HasPrefix(auth, "bearer ") {
					authHeader = authHeader + ",error=" + auth[7:]
				}
				rw.Header().Set("WWW-Authenticate", authHeader)
				rw.WriteHeader(http.StatusUnauthorized)
				return
			}
			h.ServeHTTP(rw, r)
		})

		upstream, upstreamCert := newTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			t.Fatal("upstream server shouldn't be called, given server is specified in hosts.toml")
		}))
		base := upstream.URL[8:] // strip "https://"
		mirror, mirrorCert := newTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			mirrorTriggered.Store(true)
			mirrorOnlyHeader(t, r)
			tokenWrapped.ServeHTTP(rw, r)
		}))
		server, serverCert := newTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			serverTriggered.Store(true)
			serverOnlyHeader(t, r)
		}))

		capool := x509.NewCertPool()
		for _, cert := range []*x509.Certificate{tokenCert, upstreamCert, mirrorCert, serverCert} {
			capool.AddCert(cert)
		}

		hostTOML := fmt.Sprintf(hostTOMLTemplate, server.URL, mirror.URL)
		var hostDir, hostFilePath string
		if runtime.GOOS == "windows" {
			hostDir = filepath.Join(dir, strings.ReplaceAll(hostDirectory(base), ":", ""))
		} else {
			hostDir = filepath.Join(dir, hostDirectory(base))
		}
		hostFilePath = filepath.Join(hostDir, "hosts.toml")

		err := os.MkdirAll(hostDir, 0755)
		assert.NoError(t, err)
		err = os.WriteFile(hostFilePath, []byte(hostTOML), 0644)
		assert.NoError(t, err)

		hostOptions := HostOptions{
			HostDir: HostDirFromRoot(dir),
			DefaultTLS: &tls.Config{
				RootCAs: capool,
			},
		}

		options := docker.ResolverOptions{
			Hosts: ConfigureHosts(context.TODO(), hostOptions),
		}

		if !enableMirror {
			mirror.Close()
		}
		if !enableServer {
			server.Close()
		}
		closer := func() {
			tokenServer.Close()
			upstream.Close()
			if enableMirror {
				mirror.Close()
			}
			if enableServer {
				server.Close()
			}
		}

		return base, options, closer
	}

	runBasicTest(t, name, testFn)

	switch {
	case enableMirror:
		assert.True(t, mirrorTriggered.Load())
		assert.False(t, serverTriggered.Load())
	case enableServer:
		assert.False(t, mirrorTriggered.Load())
		assert.True(t, serverTriggered.Load())
	default:
		assert.False(t, mirrorTriggered.Load())
		assert.False(t, serverTriggered.Load())
	}
}

func runBasicTest(t *testing.T, name string, sf func(h http.Handler) (string, docker.ResolverOptions, func())) {
	var (
		ctx = context.Background()
		tag = "latest"
		r   = http.NewServeMux()
	)

	m := newManifest(
		newContent(ocispec.MediaTypeImageConfig, []byte("1")),
		newContent(ocispec.MediaTypeImageLayerGzip, []byte("2")),
	)
	mc := newContent(ocispec.MediaTypeImageManifest, m.OCIManifest())
	m.RegisterHandler(r, name)
	r.Handle(fmt.Sprintf("/v2/%s/manifests/%s", name, tag), mc)
	r.Handle(fmt.Sprintf("/v2/%s/manifests/%s", name, mc.Digest()), mc)

	base, ro, close := sf(r)
	defer close()

	resolver := docker.NewResolver(ro)
	image := fmt.Sprintf("%s/%s:%s", base, name, tag)

	_, _, err := resolver.Resolve(ctx, image)
	if err != nil {
		t.Fatal(err)
	}
}

func newTLSServer(h http.Handler) (*httptest.Server, *x509.Certificate) {
	s := httptest.NewUnstartedServer(h)
	s.StartTLS()
	cert, _ := x509.ParseCertificate(s.TLS.Certificates[0].Certificate[0])

	return s, cert
}

// below helpers are copied from core/remotes/docker/resolver_test.go
// to avoid circle dependencies
// TODO(djdongjin): move to a testutil package

type testContent struct {
	mediaType string
	content   []byte
}

func newContent(mediaType string, b []byte) testContent {
	return testContent{
		mediaType: mediaType,
		content:   b,
	}
}

func (tc testContent) Descriptor() ocispec.Descriptor {
	return ocispec.Descriptor{
		MediaType: tc.mediaType,
		Digest:    digest.FromBytes(tc.content),
		Size:      int64(len(tc.content)),
	}
}

func (tc testContent) Digest() digest.Digest {
	return digest.FromBytes(tc.content)
}

func (tc testContent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Content-Type", tc.mediaType)
	w.Header().Add("Content-Length", strconv.Itoa(len(tc.content)))
	w.Header().Add("Docker-Content-Digest", tc.Digest().String())
	w.WriteHeader(http.StatusOK)
	w.Write(tc.content)
}

type testManifest struct {
	config     testContent
	references []testContent
}

func newManifest(config testContent, refs ...testContent) testManifest {
	return testManifest{
		config:     config,
		references: refs,
	}
}

func (m testManifest) OCIManifest() []byte {
	manifest := ocispec.Manifest{
		Versioned: specs.Versioned{
			SchemaVersion: 1,
		},
		Config: m.config.Descriptor(),
		Layers: make([]ocispec.Descriptor, len(m.references)),
	}
	for i, c := range m.references {
		manifest.Layers[i] = c.Descriptor()
	}
	b, _ := json.Marshal(manifest)
	return b
}

func (m testManifest) RegisterHandler(r *http.ServeMux, name string) {
	for _, c := range append(m.references, m.config) {
		r.Handle(fmt.Sprintf("/v2/%s/blobs/%s", name, c.Digest()), c)
	}
}

func TestConfigureHostsDestinationPolicyDefaultAndModes(t *testing.T) {
	ctx := logtest.WithT(context.Background(), t)

	t.Run("default mode is disabled and leaves *http.Transport unwrapped", func(t *testing.T) {
		hostsFn := ConfigureHosts(ctx, HostOptions{})
		hosts, err := hostsFn("example.invalid")
		require.NoError(t, err)
		require.Len(t, hosts, 1)
		_, ok := hosts[0].Client.Transport.(*http.Transport)
		assert.True(t, ok, "default ConfigureHosts must leave Client.Transport as *http.Transport")
	})

	t.Run("unscreened ConfigureHosts returns distinct *http.Transport pointers across calls", func(t *testing.T) {
		hostsFn := ConfigureHosts(ctx, HostOptions{})
		h1, err := hostsFn("example.invalid")
		require.NoError(t, err)
		require.Len(t, h1, 1)
		tr1, ok := h1[0].Client.Transport.(*http.Transport)
		require.True(t, ok)

		h2, err := hostsFn("example.invalid")
		require.NoError(t, err)
		require.Len(t, h2, 1)
		tr2, ok := h2[0].Client.Transport.(*http.Transport)
		require.True(t, ok)
		assert.NotSame(t, tr1, tr2)
	})

	t.Run("unscreened ConfigureHosts shares authorizer without overrides and splits with overrides", func(t *testing.T) {
		dir := t.TempDir()
		hostDir := testConfigHostDir(dir, "example.invalid")
		require.NoError(t, os.MkdirAll(hostDir, 0o755))
		hostsTOML := `
server = "https://example.invalid"

[host."https://mirror-a.invalid"]
  capabilities = ["pull"]

[host."https://mirror-b.invalid"]
  capabilities = ["pull"]

[host."https://mirror-override.invalid"]
  capabilities = ["pull"]
  [host."https://mirror-override.invalid".header]
    X-Custom = "val"
`
		require.NoError(t, os.WriteFile(filepath.Join(hostDir, "hosts.toml"), []byte(hostsTOML), 0o600))

		hostsFn := ConfigureHosts(ctx, HostOptions{
			HostDir: HostDirFromRoot(dir),
		})
		hosts, err := hostsFn("example.invalid")
		require.NoError(t, err)
		require.Len(t, hosts, 4)

		// Entries without per-host overrides (mirror-a, mirror-b, and root server) share one client and authorizer.
		assert.Same(t, hosts[0].Client, hosts[1].Client)
		assert.Same(t, hosts[0].Authorizer, hosts[1].Authorizer)
		assert.Same(t, hosts[0].Client, hosts[3].Client)
		assert.Same(t, hosts[0].Authorizer, hosts[3].Authorizer)

		// Entry with per-host header override gets a distinct client and authorizer.
		assert.NotSame(t, hosts[0].Client, hosts[2].Client)
		assert.NotSame(t, hosts[0].Authorizer, hosts[2].Authorizer)
	})

	for _, tc := range []struct {
		name string
		mode netpolicy.Mode
	}{
		{name: "enforce", mode: netpolicy.ModeEnforce},
		{name: "report-only", mode: netpolicy.ModeReportOnly},
	} {
		t.Run(tc.name+" wraps and caches transport and enforces UpdateClient Unwrap contract", func(t *testing.T) {
			modeCtx := netpolicy.WithMode(ctx, tc.mode)
			// httpdbg.DumpRequests + DumpTraces implement Unwrap() and succeed.
			hostsFn := ConfigureHosts(modeCtx, HostOptions{
				UpdateClient: func(c *http.Client) error {
					httpdbg.DumpRequests(ctx, c, io.Discard)
					httpdbg.DumpTraces(ctx, c)
					return nil
				},
			})
			hosts1, err := hostsFn("example.invalid")
			require.NoError(t, err)
			require.Len(t, hosts1, 1)
			base1 := unwrapBaseRoundTripper(hosts1[0].Client.Transport)
			_, isPlainTr := base1.(*http.Transport)
			assert.False(t, isPlainTr, "screened host must wrap *http.Transport")

			// Screened ConfigureHosts caches *netpolicy.ScreenedTransport across calls.
			hosts2, err := hostsFn("example.invalid")
			require.NoError(t, err)
			require.Len(t, hosts2, 1)
			base2 := unwrapBaseRoundTripper(hosts2[0].Client.Transport)
			assert.Same(t, base1, base2)

			// Replacing Client.Transport without Unwrap() returns an error in both modes.
			badHostsFn := ConfigureHosts(modeCtx, HostOptions{
				UpdateClient: func(c *http.Client) error {
					c.Transport = &http.Transport{}
					return nil
				},
			})
			_, err = badHostsFn("example.invalid")
			assert.Error(t, err)
		})
	}
}

func unwrapBaseRoundTripper(rt http.RoundTripper) http.RoundTripper {
	for {
		u, ok := rt.(interface{ Unwrap() http.RoundTripper })
		if !ok {
			return rt
		}
		rt = u.Unwrap()
	}
}

func TestConfigureHostsMirrorAndUpstreamPolicyIsolation(t *testing.T) {
	ctx := logtest.WithT(context.Background(), t)
	manifestBytes := []byte(`{"schemaVersion":2}`)
	manifestDgst := digest.FromBytes(manifestBytes)
	blobBytes := []byte("mirror-blob-payload")
	blobDgst := digest.FromBytes(blobBytes)
	missingDgst := digest.FromString("not-present-on-mirror")

	var (
		extHits            atomic.Int32
		mirrorDescURLHits  atomic.Int32
		redirectToMetadata atomic.Bool
	)
	extLoopbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ext-should-be-blocked"))
	}))
	t.Cleanup(extLoopbackSrv.Close)

	mirrorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if redirectToMetadata.Load() {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
			return
		}
		switch r.URL.Path {
		case "/v2/repo/manifests/latest":
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", manifestDgst.String())
			w.Header().Set("Content-Length", strconv.Itoa(len(manifestBytes)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(manifestBytes)
			}
		case "/v2/repo/blobs/" + blobDgst.String():
			w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(blobBytes)
		case "/v2/mirror-desc-url":
			mirrorDescURLHits.Add(1)
			w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(blobBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(mirrorSrv.Close)

	// Local TLS upstream avoids live DNS lookups for the canonical registry host.
	upstreamSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(upstreamSrv.Close)
	upstreamHost := strings.TrimPrefix(upstreamSrv.URL, "https://")

	dir := t.TempDir()
	hostDir := testConfigHostDir(dir, upstreamHost)
	require.NoError(t, os.MkdirAll(hostDir, 0o755))
	hostsTOML := fmt.Sprintf(`
server = %q
capabilities = ["push"]

[host.%q]
  capabilities = ["pull", "resolve"]
  [host.%q.header]
    X-Mirror-Secret = "mirror-only"
`, upstreamSrv.URL, mirrorSrv.URL, mirrorSrv.URL)
	require.NoError(t, os.WriteFile(filepath.Join(hostDir, "hosts.toml"), []byte(hostsTOML), 0o600))

	upstreamPool := x509.NewCertPool()
	upstreamPool.AddCert(upstreamSrv.Certificate())

	descClient, err := netpolicy.DescriptorURLClient(true)
	require.NoError(t, err)

	resolver := docker.NewResolver(docker.ResolverOptions{
		Hosts: ConfigureHosts(netpolicy.WithMode(ctx, netpolicy.ModeEnforce), HostOptions{
			HostDir:    HostDirFromRoot(dir),
			DefaultTLS: &tls.Config{RootCAs: upstreamPool},
		}),
		DescriptorURLClient: descClient,
	})

	// Loopback HTTP mirror succeeds under its own policy.
	_, desc, err := resolver.Resolve(ctx, upstreamHost+"/repo:latest")
	require.NoError(t, err)
	assert.Equal(t, manifestDgst, desc.Digest)

	fetcher, err := resolver.Fetcher(ctx, upstreamHost+"/repo:latest")
	require.NoError(t, err)
	got, err := fetchAllBytes(ctx, fetcher, ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    blobDgst,
		Size:      int64(len(blobBytes)),
	})
	require.NoError(t, err)
	assert.Equal(t, blobBytes, got)

	// Mirror origin in Descriptor.URLs is off-origin, routed via
	// DescriptorURLClient (which enforces the public HTTPS-only policy and
	// denies loopback HTTP), and falls back to /blobs/ on the mirror.
	gotFallback, err := fetchAllBytes(ctx, fetcher, ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    blobDgst,
		Size:      int64(len(blobBytes)),
		URLs:      []string{mirrorSrv.URL + "/v2/mirror-desc-url"},
	})
	require.NoError(t, err)
	assert.Equal(t, blobBytes, gotFallback)
	assert.Equal(t, int32(0), mirrorDescURLHits.Load(), "mirror Descriptor.URL must not bypass DescriptorURLClient")

	// External loopback HTTP URL is denied and fallback 404 returns ErrNotFound.
	_, err = fetchAllBytes(ctx, fetcher, ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    missingDgst,
		Size:      int64(len(blobBytes)),
		URLs:      []string{extLoopbackSrv.URL + "/layer"},
	})
	assert.ErrorIs(t, err, errdefs.ErrNotFound)
	assert.Equal(t, int32(0), extHits.Load())

	// Redirect from mirror to link-local metadata IP is blocked by mirror's policy.
	redirectToMetadata.Store(true)
	_, _, err = resolver.Resolve(ctx, upstreamHost+"/repo:latest")
	assert.ErrorIs(t, err, callscreen.ErrDenied)
}

func fetchAllBytes(ctx context.Context, fetcher remotes.Fetcher, desc ocispec.Descriptor) ([]byte, error) {
	rc, err := fetcher.Fetch(ctx, desc)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func testConfigHostDir(root, host string) string {
	sub := hostDirectory(host)
	if runtime.GOOS == "windows" {
		sub = strings.ReplaceAll(sub, ":", "")
	}
	return filepath.Join(root, sub)
}

func startCountingTCPListener(t *testing.T) (port string, conns *atomic.Int32) {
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

func TestConfigureHostsSkipsMalformedMirrorEntries(t *testing.T) {
	manifestBytes := []byte(`{"schemaVersion":2}`)
	manifestDgst := digest.FromBytes(manifestBytes)

	upstreamSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/repo/manifests/latest" {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", manifestDgst.String())
			w.Header().Set("Content-Length", strconv.Itoa(len(manifestBytes)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(manifestBytes)
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(upstreamSrv.Close)
	upstreamHost := strings.TrimPrefix(upstreamSrv.URL, "https://")
	upstreamPool := x509.NewCertPool()
	upstreamPool.AddCert(upstreamSrv.Certificate())

	skippedPort, skippedConns := startCountingTCPListener(t)

	cases := []struct {
		name      string
		malformed string
	}{
		{
			name:      "empty hostname",
			malformed: "http://:" + skippedPort,
		},
		{
			name:      "non-http scheme",
			malformed: "httpx://127.0.0.1:" + skippedPort,
		},
	}

	modes := []struct {
		name string
		mode netpolicy.Mode
	}{
		{name: "enforce", mode: netpolicy.ModeEnforce},
		{name: "report-only", mode: netpolicy.ModeReportOnly},
	}

	for _, tc := range cases {
		for _, m := range modes {
			t.Run(tc.name+"/"+m.name, func(t *testing.T) {
				skippedConns.Store(0)

				dir := t.TempDir()
				hostDir := testConfigHostDir(dir, upstreamHost)
				require.NoError(t, os.MkdirAll(hostDir, 0o755))
				hostsTOML := fmt.Sprintf(`
server = %q

[host.%q]
  capabilities = ["pull", "resolve"]
`, upstreamSrv.URL, tc.malformed)
				require.NoError(t, os.WriteFile(filepath.Join(hostDir, "hosts.toml"), []byte(hostsTOML), 0o600))

				ctx, hook := netpolicytest.WithCapturedLog(netpolicy.WithMode(context.Background(), m.mode))
				hostsFn := ConfigureHosts(ctx, HostOptions{
					HostDir:    HostDirFromRoot(dir),
					DefaultTLS: &tls.Config{RootCAs: upstreamPool},
				})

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
				_, desc, err := resolver.Resolve(ctx, upstreamHost+"/repo:latest")
				require.NoError(t, err)
				assert.Equal(t, manifestDgst, desc.Digest)
				assert.Equal(t, int32(0), skippedConns.Load(), "skipped mirror target must receive 0 connections")
			})
		}
	}
}

func TestConfigureHostsTokenDestinationPolicy(t *testing.T) {
	var tokenHits atomic.Int32
	forbiddenTokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"should-not-be-fetched"}`))
	}))
	t.Cleanup(forbiddenTokenSrv.Close)

	registrySrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(
			`Bearer realm=%q,service="reg",scope="repository:repo:pull"`,
			forbiddenTokenSrv.URL+"/token",
		))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(registrySrv.Close)

	regHost := strings.TrimPrefix(registrySrv.URL, "https://")
	regPool := x509.NewCertPool()
	regPool.AddCert(registrySrv.Certificate())

	caPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: registrySrv.Certificate().Raw,
	})

	for _, tc := range []struct {
		name             string
		withHostOverride bool
	}{
		{name: "without host override", withHostOverride: false},
		{name: "with host override", withHostOverride: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tokenHits.Store(0)

			var opts HostOptions
			if tc.withHostOverride {
				dir := t.TempDir()
				hostDir := testConfigHostDir(dir, regHost)
				require.NoError(t, os.MkdirAll(hostDir, 0o755))
				caPath := filepath.Join(hostDir, "ca.pem")
				require.NoError(t, os.WriteFile(caPath, caPEM, 0o600))
				hostsTOML := fmt.Sprintf("server = %q\nca = %q\n\n[header]\n  X-Test = \"1\"\n",
					registrySrv.URL, caPath)
				require.NoError(t, os.WriteFile(filepath.Join(hostDir, "hosts.toml"), []byte(hostsTOML), 0o600))
				opts = HostOptions{
					HostDir: HostDirFromRoot(dir),
				}
			} else {
				opts = HostOptions{
					DefaultTLS:    &tls.Config{RootCAs: regPool},
					DefaultScheme: "https",
				}
			}

			ctx := netpolicy.WithMode(logtest.WithT(t.Context(), t), netpolicy.ModeEnforce)
			resolver := docker.NewResolver(docker.ResolverOptions{
				Hosts: ConfigureHosts(ctx, opts),
			})

			_, _, err := resolver.Resolve(ctx, regHost+"/repo:latest")
			require.Error(t, err)
			assert.ErrorIs(t, err, callscreen.ErrDenied)
			assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
			assert.Contains(t, err.Error(), "destination policy")
			assert.Contains(t, err.Error(), "REDACTED")
			assert.NotContains(t, err.Error(), "repository:repo:pull")
			assert.NotContains(t, err.Error(), "service=reg")
			assert.Equal(t, int32(0), tokenHits.Load())
		})
	}
}

func TestConfigureHostsUpdateHostClient(t *testing.T) {
	ctx := logtest.WithT(t.Context(), t)

	t.Run("receives pre-fallback scheme and host, runs before UpdateClient and HTTP fallback, and uses per-host client and authorizer", func(t *testing.T) {
		var (
			order       []string
			seenSchemes []string
			seenHosts   []string
			seenDialers []*net.Dialer
			seenTransp  []*http.Transport
		)

		hostsFn := ConfigureHosts(ctx, HostOptions{
			UpdateHostClient: func(info HostClientInfo, client *http.Client) error {
				order = append(order, "UpdateHostClient:"+info.Host)
				seenSchemes = append(seenSchemes, info.Scheme)
				seenHosts = append(seenHosts, info.Host)
				seenDialers = append(seenDialers, info.Dialer)
				tr, ok := client.Transport.(*http.Transport)
				require.True(t, ok, "UpdateHostClient must receive *http.Transport before UpdateClient and HTTP fallback")
				seenTransp = append(seenTransp, tr)
				// Wrap transport so UpdateClient can observe UpdateHostClient ran first.
				client.Transport = &taggedRoundTripper{inner: tr, tag: info.Host}
				return nil
			},
			UpdateClient: func(client *http.Client) error {
				tagged, ok := client.Transport.(*taggedRoundTripper)
				require.True(t, ok, "UpdateClient must run after UpdateHostClient")
				order = append(order, "UpdateClient:"+tagged.tag)
				return nil
			},
		})

		// localhost:5000 has pre-fallback scheme "http" with skipVerify=true, which
		// ConfigureHosts later switches to scheme "https" with docker.NewHTTPFallback.
		hosts, err := hostsFn("localhost:5000")
		require.NoError(t, err)
		require.Len(t, hosts, 1)

		assert.Equal(t, []string{"http"}, seenSchemes, "UpdateHostClient must see pre-fallback scheme")
		assert.Equal(t, []string{"localhost:5000"}, seenHosts)
		assert.Equal(t, []string{"UpdateHostClient:localhost:5000", "UpdateClient:localhost:5000"}, order)
		assert.Equal(t, "https", hosts[0].Scheme)
		_, isTagged := hosts[0].Client.Transport.(*taggedRoundTripper)
		assert.False(t, isTagged, "NewHTTPFallback must wrap transport after UpdateHostClient and UpdateClient")
		require.Len(t, seenTransp, 1)
		assert.True(t, seenTransp[0].TLSClientConfig.InsecureSkipVerify)
		require.Len(t, seenDialers, 1)
		require.NotNil(t, seenDialers[0])
		assert.Equal(t, 30*time.Second, seenDialers[0].Timeout)
		assert.Equal(t, 30*time.Second, seenDialers[0].KeepAlive)
		assert.Equal(t, 300*time.Millisecond, seenDialers[0].FallbackDelay)
	})

	t.Run("gives each host its own client, transport, and authorizer", func(t *testing.T) {
		dir := t.TempDir()
		hostDir := testConfigHostDir(dir, "example.invalid")
		require.NoError(t, os.MkdirAll(hostDir, 0o755))
		hostsTOML := `
server = "https://example.invalid"

[host."https://mirror-a.invalid"]
  capabilities = ["pull"]

[host."https://mirror-b.invalid"]
  capabilities = ["pull"]
`
		require.NoError(t, os.WriteFile(filepath.Join(hostDir, "hosts.toml"), []byte(hostsTOML), 0o600))

		var (
			seenTransports []*http.Transport
			seenHosts      []string
		)
		hostsFn := ConfigureHosts(ctx, HostOptions{
			HostDir: HostDirFromRoot(dir),
			UpdateHostClient: func(info HostClientInfo, client *http.Client) error {
				tr, ok := client.Transport.(*http.Transport)
				require.True(t, ok)
				seenTransports = append(seenTransports, tr)
				seenHosts = append(seenHosts, info.Scheme+"://"+info.Host)
				return nil
			},
		})

		hosts, err := hostsFn("example.invalid")
		require.NoError(t, err)
		require.Len(t, hosts, 3)
		assert.Equal(t, []string{
			"https://mirror-a.invalid",
			"https://mirror-b.invalid",
			"https://example.invalid",
		}, seenHosts)
		assert.NotSame(t, hosts[0].Client, hosts[1].Client)
		assert.NotSame(t, hosts[1].Client, hosts[2].Client)
		assert.NotSame(t, hosts[0].Authorizer, hosts[1].Authorizer)
		assert.NotSame(t, hosts[1].Authorizer, hosts[2].Authorizer)
		assert.NotSame(t, seenTransports[0], seenTransports[1])
		assert.NotSame(t, seenTransports[1], seenTransports[2])
	})

	t.Run("populates dialer with defaults and hosts.toml dial_timeout overrides", func(t *testing.T) {
		dir := t.TempDir()
		hostDir := testConfigHostDir(dir, "example.invalid")
		require.NoError(t, os.MkdirAll(hostDir, 0o755))
		hostsTOML := `
server = "https://example.invalid"

[host."https://mirror-2s.invalid"]
  capabilities = ["pull"]
  dial_timeout = "2s"

[host."https://mirror-0s.invalid"]
  capabilities = ["pull"]
  dial_timeout = "0s"
`
		require.NoError(t, os.WriteFile(filepath.Join(hostDir, "hosts.toml"), []byte(hostsTOML), 0o600))

		seen := make(map[string]*net.Dialer)
		hostsFn := ConfigureHosts(ctx, HostOptions{
			HostDir: HostDirFromRoot(dir),
			UpdateHostClient: func(info HostClientInfo, client *http.Client) error {
				seen[info.Host] = info.Dialer
				return nil
			},
		})

		hosts, err := hostsFn("example.invalid")
		require.NoError(t, err)
		require.Len(t, hosts, 3)

		wantTimeouts := map[string]time.Duration{
			"example.invalid":   30 * time.Second,
			"mirror-2s.invalid": 2 * time.Second,
			"mirror-0s.invalid": 0,
		}
		for host, wantTimeout := range wantTimeouts {
			d := seen[host]
			require.NotNil(t, d, "host %s must receive non-nil dialer", host)
			assert.Equal(t, wantTimeout, d.Timeout, "host %s timeout", host)
			assert.Equal(t, 30*time.Second, d.KeepAlive, "host %s keepalive", host)
			assert.Equal(t, 300*time.Millisecond, d.FallbackDelay, "host %s fallback delay", host)
		}
	})
}

type taggedRoundTripper struct {
	inner http.RoundTripper
	tag   string
}

func (t *taggedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.inner.RoundTrip(req)
}

func TestConfigureHostsScreenedClientCloseIdleConnections(t *testing.T) {
	var newConns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	srvHost := strings.TrimPrefix(srv.URL, "http://")
	ctx := netpolicy.WithMode(logtest.WithT(t.Context(), t), netpolicy.ModeEnforce)
	hostsFn := ConfigureHosts(ctx, HostOptions{
		DefaultScheme: "http",
	})

	hosts, err := hostsFn(srvHost)
	require.NoError(t, err)
	require.Len(t, hosts, 1)

	// Each request after CloseIdleConnections opens a new connection.
	for want := int32(1); want <= 2; want++ {
		resp, err := hosts[0].Client.Get(srv.URL + "/ping")
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, want, newConns.Load(), "connections opened on the server")
		hosts[0].Client.CloseIdleConnections()
	}
}

func TestConfigureHostsTransportCacheKeyTLS(t *testing.T) {
	writeCertPEM := func(t *testing.T, dir, name string, der []byte) string {
		t.Helper()
		p := filepath.Join(dir, name)
		b := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		require.NoError(t, os.WriteFile(p, b, 0o600))
		return p
	}

	generateSelfSignedCert := func(t *testing.T, cn string, isCA bool) (*x509.Certificate, *ecdsa.PrivateKey, []byte, []byte) {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: cn},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
			BasicConstraintsValid: true,
			IsCA:                  isCA,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		require.NoError(t, err)
		cert, err := x509.ParseCertificate(der)
		require.NoError(t, err)
		keyDER, err := x509.MarshalECPrivateKey(key)
		require.NoError(t, err)
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
		return cert, key, certPEM, keyPEM
	}

	t.Run("distinct CA certificates for same endpoint get separate TLS configs", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(srv.Close)

		certsDir := t.TempDir()
		rightCAPath := writeCertPEM(t, certsDir, "right-ca.pem", srv.Certificate().Raw)
		wrongCert, _, _, _ := generateSelfSignedCert(t, "wrong-ca", true)
		wrongCAPath := writeCertPEM(t, certsDir, "wrong-ca.pem", wrongCert.Raw)

		hostsRoot := t.TempDir()
		writeHostsTOML := func(namespace, caPath string) {
			nsDir := filepath.Join(hostsRoot, namespace)
			require.NoError(t, os.MkdirAll(nsDir, 0o755))
			content := fmt.Sprintf("[host.%q]\n  capabilities = [\"pull\", \"resolve\"]\n  ca = %q\n", srv.URL, caPath)
			require.NoError(t, os.WriteFile(filepath.Join(nsDir, "hosts.toml"), []byte(content), 0o600))
		}
		writeHostsTOML("wrong-ca.invalid", wrongCAPath)
		writeHostsTOML("right-ca.invalid", rightCAPath)

		ctx := netpolicy.WithMode(logtest.WithT(t.Context(), t), netpolicy.ModeEnforce)
		hostsFn := ConfigureHosts(ctx, HostOptions{
			HostDir: HostDirFromRoot(hostsRoot),
		})

		wrongHosts, err := hostsFn("wrong-ca.invalid")
		require.NoError(t, err)
		require.NotEmpty(t, wrongHosts)
		t.Cleanup(wrongHosts[0].Client.CloseIdleConnections)

		resp, err := wrongHosts[0].Client.Get(srv.URL + "/v2/")
		if resp != nil {
			resp.Body.Close()
		}
		require.Error(t, err, "wrong CA must fail TLS verification")

		rightHosts, err := hostsFn("right-ca.invalid")
		require.NoError(t, err)
		require.NotEmpty(t, rightHosts)
		t.Cleanup(rightHosts[0].Client.CloseIdleConnections)

		assert.NotSame(t, wrongHosts[0].Client.Transport, rightHosts[0].Client.Transport)

		resp, err = rightHosts[0].Client.Get(srv.URL + "/v2/")
		require.NoError(t, err, "right CA must succeed with its own TLS config")
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		rightHostsAgain, err := hostsFn("right-ca.invalid")
		require.NoError(t, err)
		require.NotEmpty(t, rightHostsAgain)
		assert.Same(t, rightHosts[0].Client.Transport, rightHostsAgain[0].Client.Transport)
	})

	t.Run("distinct client certificates for same endpoint get separate TLS configs", func(t *testing.T) {
		clientACert, _, clientACertPEM, clientAKeyPEM := generateSelfSignedCert(t, "client-a", false)
		clientBCert, _, clientBCertPEM, clientBKeyPEM := generateSelfSignedCert(t, "client-b", false)
		clientPool := x509.NewCertPool()
		clientPool.AddCert(clientACert)
		clientPool.AddCert(clientBCert)

		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(r.TLS.PeerCertificates[0].Subject.CommonName))
		}))
		srv.TLS = &tls.Config{
			ClientAuth: tls.RequireAndVerifyClientCert,
			ClientCAs:  clientPool,
		}
		srv.StartTLS()
		t.Cleanup(srv.Close)

		certsDir := t.TempDir()
		serverCAPath := writeCertPEM(t, certsDir, "server-ca.pem", srv.Certificate().Raw)
		certAPath := filepath.Join(certsDir, "client-a.crt")
		keyAPath := filepath.Join(certsDir, "client-a.key")
		certBPath := filepath.Join(certsDir, "client-b.crt")
		keyBPath := filepath.Join(certsDir, "client-b.key")
		require.NoError(t, os.WriteFile(certAPath, clientACertPEM, 0o600))
		require.NoError(t, os.WriteFile(keyAPath, clientAKeyPEM, 0o600))
		require.NoError(t, os.WriteFile(certBPath, clientBCertPEM, 0o600))
		require.NoError(t, os.WriteFile(keyBPath, clientBKeyPEM, 0o600))

		hostsRoot := t.TempDir()
		writeHostsTOML := func(namespace, certPath, keyPath string) {
			nsDir := filepath.Join(hostsRoot, namespace)
			require.NoError(t, os.MkdirAll(nsDir, 0o755))
			content := fmt.Sprintf("[host.%q]\n  capabilities = [\"pull\", \"resolve\"]\n  ca = %q\n  client = [[%q, %q]]\n", srv.URL, serverCAPath, certPath, keyPath)
			require.NoError(t, os.WriteFile(filepath.Join(nsDir, "hosts.toml"), []byte(content), 0o600))
		}
		writeHostsTOML("client-a.invalid", certAPath, keyAPath)
		writeHostsTOML("client-b.invalid", certBPath, keyBPath)

		ctx := netpolicy.WithMode(logtest.WithT(t.Context(), t), netpolicy.ModeEnforce)
		hostsFn := ConfigureHosts(ctx, HostOptions{
			HostDir: HostDirFromRoot(hostsRoot),
		})

		hostsA, err := hostsFn("client-a.invalid")
		require.NoError(t, err)
		require.NotEmpty(t, hostsA)
		t.Cleanup(hostsA[0].Client.CloseIdleConnections)

		respA, err := hostsA[0].Client.Get(srv.URL + "/v2/")
		require.NoError(t, err)
		bodyA, err := io.ReadAll(respA.Body)
		require.NoError(t, respA.Body.Close())
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, respA.StatusCode)
		assert.Equal(t, "client-a", string(bodyA))

		hostsB, err := hostsFn("client-b.invalid")
		require.NoError(t, err)
		require.NotEmpty(t, hostsB)
		t.Cleanup(hostsB[0].Client.CloseIdleConnections)

		assert.NotSame(t, hostsA[0].Client.Transport, hostsB[0].Client.Transport)

		respB, err := hostsB[0].Client.Get(srv.URL + "/v2/")
		require.NoError(t, err)
		bodyB, err := io.ReadAll(respB.Body)
		require.NoError(t, respB.Body.Close())
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, respB.StatusCode)
		assert.Equal(t, "client-b", string(bodyB))
	})
}

func TestConfigureHostsAuthClientPrecedence(t *testing.T) {
	var tokenHits atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"unexpected-token"}`))
	}))
	t.Cleanup(tokenSrv.Close)

	registrySrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(
			`Bearer realm=%q,service="reg",scope="repository:repo:pull"`,
			tokenSrv.URL+"/token",
		))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(registrySrv.Close)

	regHost := strings.TrimPrefix(registrySrv.URL, "https://")
	regPool := x509.NewCertPool()
	regPool.AddCert(registrySrv.Certificate())

	t.Run("netpolicy mode prevents AuthorizerOpts WithAuthClient override without host override", func(t *testing.T) {
		tokenHits.Store(0)
		unscreenedClient := &http.Client{}
		ctx := netpolicy.WithMode(logtest.WithT(t.Context(), t), netpolicy.ModeEnforce)
		resolver := docker.NewResolver(docker.ResolverOptions{
			Hosts: ConfigureHosts(ctx, HostOptions{
				DefaultTLS:     &tls.Config{RootCAs: regPool},
				DefaultScheme:  "https",
				AuthorizerOpts: []docker.AuthorizerOpt{docker.WithAuthClient(unscreenedClient)},
			}),
		})

		_, _, err := resolver.Resolve(ctx, regHost+"/repo:latest")
		require.Error(t, err)
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.Equal(t, int32(0), tokenHits.Load())
	})

	t.Run("UpdateHostClient prevents AuthorizerOpts WithAuthClient override without host override", func(t *testing.T) {
		tokenHits.Store(0)
		var hostClientTokenHits atomic.Int32
		unscreenedClient := &http.Client{}
		ctx := logtest.WithT(t.Context(), t)
		resolver := docker.NewResolver(docker.ResolverOptions{
			Hosts: ConfigureHosts(ctx, HostOptions{
				DefaultTLS:     &tls.Config{RootCAs: regPool},
				DefaultScheme:  "https",
				AuthorizerOpts: []docker.AuthorizerOpt{docker.WithAuthClient(unscreenedClient)},
				UpdateHostClient: func(_ HostClientInfo, client *http.Client) error {
					inner := client.Transport
					client.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						if req.URL.Path == "/token" {
							hostClientTokenHits.Add(1)
							return nil, fmt.Errorf("blocked by host client")
						}
						return inner.RoundTrip(req)
					})
					return nil
				},
			}),
		})

		_, _, err := resolver.Resolve(ctx, regHost+"/repo:latest")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "blocked by host client")
		assert.Equal(t, int32(1), hostClientTokenHits.Load())
		assert.Equal(t, int32(0), tokenHits.Load())
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestHostClientInfoURL(t *testing.T) {
	assert.Equal(t, "http://[::1]", HostClientInfo{Scheme: "http", Host: "::1"}.URL())

	dir := t.TempDir()
	hostDir := testConfigHostDir(dir, "example.invalid")
	require.NoError(t, os.MkdirAll(hostDir, 0o755))
	hostsTOML := "server = \"http://[fe80::1%25eth0]:5000\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(hostDir, "hosts.toml"), []byte(hostsTOML), 0o600))

	var got string
	hostsFn := ConfigureHosts(logtest.WithT(t.Context(), t), HostOptions{
		HostDir: HostDirFromRoot(dir),
		UpdateHostClient: func(info HostClientInfo, _ *http.Client) error {
			got = info.URL()
			_, err := callscreen.New(callscreen.WithTarget(got))
			return err
		},
	})

	_, err := hostsFn("example.invalid")
	require.NoError(t, err)
	assert.Equal(t, "http://[fe80::1%25eth0]:5000", got)
}

// shortSockPath returns a path for a Unix socket. t.TempDir embeds the test
// name, which can exceed the 104-byte socket path limit on macOS, so the path
// is kept short.
func shortSockPath(t *testing.T, name string) string {
	dir, err := os.MkdirTemp("", "uds")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, name)
}

// countingRoundTripper counts the requests for host and for other hosts.
type countingRoundTripper struct {
	inner              http.RoundTripper
	host               string
	forHost, forOthers *atomic.Int32
}

func (c *countingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.EqualFold(req.URL.Hostname(), c.host) {
		c.forHost.Add(1)
	} else {
		c.forOthers.Add(1)
	}
	return c.inner.RoundTrip(req)
}

func (c *countingRoundTripper) Unwrap() http.RoundTripper {
	return c.inner
}

func TestResolverDialAddrUnixSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("dial_addr is not supported on Windows")
	}
	// The host name does not resolve, so requests for it can only succeed
	// over the socket.
	const base = "dial-addr.registry.invalid"

	// Requests served over the socket and by loopback TCP servers, and
	// requests seen by countingClientHook. Each row starts them at zero.
	var socketHits, tcpHits, hookHostRequests, hookOtherRequests atomic.Int32
	counting := func(n *atomic.Int32, h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			h.ServeHTTP(w, r)
		})
	}

	// Screen like ctr does. The hook only governs requests for other hosts,
	// so the socket keeps working and a loopback TCP token realm is denied.
	callscreenHostHook := HostOptions{UpdateHostClient: func(info HostClientInfo, client *http.Client) error {
		policy, err := callscreen.New(callscreen.WithTarget(info.URL()), callscreen.WithDialer(info.Dialer))
		if err != nil {
			return err
		}
		rt, err := policy.Wrap(client.Transport)
		if err != nil {
			return err
		}
		client.Transport = rt
		return nil
	}}
	// Wrap in UpdateClient, as docs/destination-policy.md describes for a
	// policy shared by every host. It screens requests for other hosts, and
	// leaves the socket transport alone because it is not an *http.Transport.
	callscreenClientHook := HostOptions{UpdateClient: func(client *http.Client) error {
		tr, ok := client.Transport.(*http.Transport)
		if !ok {
			return nil
		}
		policy, err := callscreen.New(callscreen.WithDialer(&net.Dialer{}))
		if err != nil {
			return err
		}
		rt, err := policy.Wrap(tr)
		if err != nil {
			return err
		}
		client.Transport = rt
		return nil
	}}
	// Replacing the socket transport instead of wrapping it would dial TCP,
	// so it must fail.
	replaceClientHook := HostOptions{UpdateClient: func(client *http.Client) error {
		client.Transport = http.DefaultTransport.(*http.Transport).Clone()
		return nil
	}}
	// pkg/httpdbg wraps the transport and exposes it through Unwrap, so the
	// socket is still used.
	httpdbgClientHook := HostOptions{UpdateClient: func(client *http.Client) error {
		httpdbg.DumpRequests(context.Background(), client, io.Discard)
		return nil
	}}
	// Count the requests that pass through a wrapper added by UpdateClient.
	countingClientHook := HostOptions{UpdateClient: func(client *http.Client) error {
		client.Transport = &countingRoundTripper{
			inner:     client.Transport,
			host:      base,
			forHost:   &hookHostRequests,
			forOthers: &hookOtherRequests,
		}
		return nil
	}}
	insecureDefaultTLS := HostOptions{DefaultTLS: &tls.Config{InsecureSkipVerify: true}}

	// serve serves h on a Unix socket and returns the socket's path.
	serve := func(t *testing.T, h http.Handler, useTLS bool) string {
		sock := shortSockPath(t, "reg.sock")
		l, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		s := httptest.NewUnstartedServer(counting(&socketHits, h))
		s.Listener = l
		if useTLS {
			s.StartTLS()
		} else {
			s.Start()
		}
		t.Cleanup(s.Close)
		return sock
	}
	// onlyBase serves h only for requests for base, so a request for another
	// host that wrongly reaches the socket fails.
	onlyBase := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != base {
				http.Error(w, "wrong host on socket: "+r.Host, http.StatusMisdirectedRequest)
				return
			}
			h.ServeHTTP(w, r)
		})
	}
	tcpServer := func(t *testing.T, h http.Handler) *httptest.Server {
		s := httptest.NewServer(counting(&tcpHits, h))
		t.Cleanup(s.Close)
		return s
	}
	// redirectToTCP redirects every request to a loopback TCP server that
	// serves the registry, so Resolve succeeds only if the redirect goes over
	// TCP.
	redirectToTCP := func(t *testing.T, h http.Handler) http.Handler {
		s := tcpServer(t, h)
		return onlyBase(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, s.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}))
	}
	// requireToken asks for a bearer token from realm, and serves the token.
	requireToken := func(h http.Handler, realm string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"token":"test-token"}`)
				return
			}
			if r.Header.Get("Authorization") != "Bearer test-token" {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer realm=%q,service=%q", realm, "registry"))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			h.ServeHTTP(w, r)
		})
	}
	// tokenRealmOnTCP serves the token realm only from a loopback TCP server.
	tokenRealmOnTCP := func(t *testing.T, h http.Handler) http.Handler {
		s := tcpServer(t, requireToken(http.NotFoundHandler(), ""))
		return onlyBase(requireToken(h, s.URL+"/token"))
	}
	// tokenRealmOnSocket serves the token realm from the dial_addr host itself.
	tokenRealmOnSocket := func(t *testing.T, h http.Handler) http.Handler {
		return onlyBase(requireToken(h, "http://"+base+"/token"))
	}
	// tokenRealmOtherSpelling names the dial_addr host in another case and
	// with its default port.
	tokenRealmOtherSpelling := func(t *testing.T, h http.Handler) http.Handler {
		return requireToken(onlyBase(h), "http://"+strings.ToUpper(base)+":80/token")
	}

	type testCase struct {
		description   string
		mode          netpolicy.Mode
		opts          HostOptions
		handler       func(*testing.T, http.Handler) http.Handler // serves the socket, given the registry handler
		hostConfig    string                                      // extra hosts.toml line for the host
		useTLS        bool                                        // the host is https and the socket serves TLS
		hostEntry     bool                                        // dial_addr is on a [host] entry, tried before a server that serves the registry over TCP
		missingSocket bool
		countRequests bool   // opts is countingClientHook, which must see each request once
		expected      bool   // Resolve succeeds
		expectedErr   string // substring of the Resolve error when expected is false
		expectedTCP   bool   // a loopback TCP server is reached
	}
	// resolverOptions serves the registry and writes the hosts.toml for tc.
	// By default dial_addr is on server, the only host.
	resolverOptions := func(t *testing.T, tc testCase, registry http.Handler) docker.ResolverOptions {
		sock := shortSockPath(t, "missing.sock")
		if !tc.missingSocket {
			h := onlyBase(registry)
			if tc.handler != nil {
				h = tc.handler(t, registry)
			}
			sock = serve(t, h, tc.useTLS)
		}
		host := "http://" + base
		if tc.useTLS {
			host = "https://" + base
		}
		hostsTOML := fmt.Sprintf("server = %q\ndial_addr = \"unix://%s\"\n%s\n", host, sock, tc.hostConfig)
		if tc.hostEntry {
			hostsTOML = fmt.Sprintf("server = %q\n\n[host.%q]\n  capabilities = [\"pull\", \"resolve\"]\n  dial_addr = \"unix://%s\"\n  %s\n",
				tcpServer(t, registry).URL, host, sock, tc.hostConfig)
		}
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, base), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, base, "hosts.toml"), []byte(hostsTOML), 0644); err != nil {
			t.Fatal(err)
		}
		opts := tc.opts
		opts.HostDir = HostDirFromRoot(dir)
		return docker.ResolverOptions{Hosts: ConfigureHosts(netpolicy.WithMode(context.Background(), tc.mode), opts)}
	}

	for _, tc := range []testCase{
		{description: "unscreened", mode: netpolicy.ModeDisabled, expected: true},
		{description: "screening enforced does not screen socket", mode: netpolicy.ModeEnforce, expected: true},
		{description: "screening report-only does not screen socket", mode: netpolicy.ModeReportOnly, expected: true},
		{description: "host entry uses socket and not server", mode: netpolicy.ModeDisabled, hostEntry: true, expected: true},
		{description: "host entry with nonexistent socket falls back to server over TCP", mode: netpolicy.ModeDisabled, hostEntry: true, missingSocket: true, expected: true, expectedTCP: true},
		{description: "token realm on socket host uses socket", mode: netpolicy.ModeDisabled, handler: tokenRealmOnSocket, expected: true},
		{description: "token realm on socket host uses socket when screened", mode: netpolicy.ModeEnforce, handler: tokenRealmOnSocket, expected: true},
		{description: "token realm on socket host spelled differently uses socket", mode: netpolicy.ModeDisabled, handler: tokenRealmOtherSpelling, expected: true},
		{description: "HTTPS host uses TLS over socket", mode: netpolicy.ModeDisabled, useTLS: true, hostConfig: "skip_verify = true", expected: true},
		{description: "HTTPS host uses TLS over socket when screened", mode: netpolicy.ModeEnforce, useTLS: true, hostConfig: "skip_verify = true", expected: true},
		{description: "HTTPS host uses default TLS configuration over socket", mode: netpolicy.ModeDisabled, opts: insecureDefaultTLS, useTLS: true, expected: true},
		{description: "HTTPS host verifies certificate served on socket", mode: netpolicy.ModeDisabled, useTLS: true, expectedErr: "x509"},
		{description: "HTTPS-to-HTTP fallback uses socket", mode: netpolicy.ModeDisabled, hostConfig: "skip_verify = true", expected: true},
		{description: "HTTPS-to-HTTP fallback uses socket when screened", mode: netpolicy.ModeEnforce, hostConfig: "skip_verify = true", expected: true},
		{description: "token realm on other host uses TCP", mode: netpolicy.ModeDisabled, handler: tokenRealmOnTCP, expected: true, expectedTCP: true},
		{description: "token realm on other host uses TCP when report-only", mode: netpolicy.ModeReportOnly, handler: tokenRealmOnTCP, expected: true, expectedTCP: true},
		{description: "token realm on other host screened by policy", mode: netpolicy.ModeEnforce, handler: tokenRealmOnTCP, expectedErr: "destination policy"},
		{description: "redirect to other host uses TCP", mode: netpolicy.ModeDisabled, handler: redirectToTCP, expected: true, expectedTCP: true},
		{description: "redirect to other host uses TCP when report-only", mode: netpolicy.ModeReportOnly, handler: redirectToTCP, expected: true, expectedTCP: true},
		{description: "redirect to other host screened by policy", mode: netpolicy.ModeEnforce, handler: redirectToTCP, expectedErr: "destination policy"},
		{description: "callscreen UpdateHostClient keeps socket", mode: netpolicy.ModeDisabled, opts: callscreenHostHook, expected: true},
		{description: "callscreen UpdateHostClient screens token realm", mode: netpolicy.ModeDisabled, opts: callscreenHostHook, handler: tokenRealmOnTCP, expectedErr: "callscreen: blocked"},
		{description: "httpdbg UpdateClient keeps socket", mode: netpolicy.ModeDisabled, opts: httpdbgClientHook, expected: true},
		{description: "httpdbg UpdateClient keeps socket when screened", mode: netpolicy.ModeEnforce, opts: httpdbgClientHook, expected: true},
		{description: "httpdbg UpdateClient with token realm on TCP", mode: netpolicy.ModeDisabled, opts: httpdbgClientHook, handler: tokenRealmOnTCP, expected: true, expectedTCP: true},
		{description: "UpdateClient wrapper sees socket requests once", mode: netpolicy.ModeDisabled, opts: countingClientHook, countRequests: true, expected: true},
		{description: "UpdateClient wrapper sees socket requests once when screened", mode: netpolicy.ModeEnforce, opts: countingClientHook, countRequests: true, expected: true},
		{description: "UpdateClient wrapper sees token realm requests once", mode: netpolicy.ModeDisabled, opts: countingClientHook, handler: tokenRealmOnTCP, countRequests: true, expected: true, expectedTCP: true},
		{description: "UpdateClient wrapper sees token realm requests once when report-only", mode: netpolicy.ModeReportOnly, opts: countingClientHook, handler: tokenRealmOnTCP, countRequests: true, expected: true, expectedTCP: true},
		{description: "callscreen UpdateClient leaves socket transport", mode: netpolicy.ModeDisabled, opts: callscreenClientHook, expected: true},
		{description: "callscreen UpdateClient leaves socket transport when screened", mode: netpolicy.ModeEnforce, opts: callscreenClientHook, expected: true},
		{description: "callscreen UpdateClient screens token realm", mode: netpolicy.ModeDisabled, opts: callscreenClientHook, handler: tokenRealmOnTCP, expectedErr: "callscreen: blocked"},
		{description: "UpdateClient replacing transport rejected", mode: netpolicy.ModeDisabled, opts: replaceClientHook, expectedErr: "replaced the Unix socket transport"},
		{description: "UpdateClient replacing transport rejected when screened", mode: netpolicy.ModeEnforce, opts: replaceClientHook, expectedErr: "replaced screened transport"},
		{description: "unscreened nonexistent socket", mode: netpolicy.ModeDisabled, missingSocket: true, expectedErr: "dial unix"},
		{description: "screening enforced nonexistent socket", mode: netpolicy.ModeEnforce, missingSocket: true, expectedErr: "dial unix"},
		{description: "screening report-only nonexistent socket", mode: netpolicy.ModeReportOnly, missingSocket: true, expectedErr: "dial unix"},
		{description: "callscreen UpdateHostClient nonexistent socket", mode: netpolicy.ModeDisabled, opts: callscreenHostHook, missingSocket: true, expectedErr: "dial unix"},
	} {
		t.Run(tc.description, func(t *testing.T) {
			for _, n := range []*atomic.Int32{&socketHits, &tcpHits, &hookHostRequests, &hookOtherRequests} {
				n.Store(0)
			}
			if tc.expected {
				runBasicTest(t, "testname", func(h http.Handler) (string, docker.ResolverOptions, func()) {
					return base, resolverOptions(t, tc, h), func() {}
				})
			} else {
				resolver := docker.NewResolver(resolverOptions(t, tc, http.NotFoundHandler()))
				_, _, err := resolver.Resolve(context.Background(), base+"/testname:latest")
				if err == nil || !strings.Contains(err.Error(), tc.expectedErr) {
					t.Fatalf("Resolve error = %v, expected an error containing %q", err, tc.expectedErr)
				}
			}
			if overTCP := tcpHits.Load() > 0; overTCP != tc.expectedTCP {
				t.Fatalf("%d requests served over TCP, expected TCP to be reached: %t", tcpHits.Load(), tc.expectedTCP)
			}
			if tc.countRequests {
				if n := socketHits.Load(); n == 0 || hookHostRequests.Load() != n {
					t.Fatalf("UpdateClient wrapper saw %d requests for the host, the socket served %d", hookHostRequests.Load(), n)
				}
				if n := tcpHits.Load(); hookOtherRequests.Load() != n {
					t.Fatalf("UpdateClient wrapper saw %d requests for other hosts, TCP servers served %d", hookOtherRequests.Load(), n)
				}
			}
		})
	}
}

// httpdbgUpdateClient wraps the client's transport in a pkg/httpdbg transport,
// which does not have a CloseIdleConnections method.
func httpdbgUpdateClient(c *http.Client) error {
	httpdbg.DumpRequests(context.Background(), c, io.Discard)
	return nil
}

// TestConfigureHostsDialAddrCloseIdleConnections checks that
// http.Client.CloseIdleConnections reaches the socket transport.
func TestConfigureHostsDialAddrCloseIdleConnections(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("dial_addr is not supported on Windows")
	}
	const base = "dial-addr.registry.invalid"

	for _, tc := range []struct {
		description  string
		mode         netpolicy.Mode
		updateClient func(*http.Client) error
		closeIdle    bool
		expected     int32 // connections opened on the socket by two requests
	}{
		{description: "idle connection reused", mode: netpolicy.ModeDisabled, expected: 1},
		{description: "closed", mode: netpolicy.ModeDisabled, closeIdle: true, expected: 2},
		{description: "closed when screened", mode: netpolicy.ModeEnforce, closeIdle: true, expected: 2},
		{description: "closed through httpdbg wrapper", mode: netpolicy.ModeDisabled, updateClient: httpdbgUpdateClient, closeIdle: true, expected: 2},
		{description: "closed through httpdbg wrapper when screened", mode: netpolicy.ModeEnforce, updateClient: httpdbgUpdateClient, closeIdle: true, expected: 2},
	} {
		t.Run(tc.description, func(t *testing.T) {
			var newConns atomic.Int32
			sock := shortSockPath(t, "reg.sock")
			l, err := net.Listen("unix", sock)
			require.NoError(t, err)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("ok"))
			}))
			srv.Listener = l
			srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					newConns.Add(1)
				}
			}
			srv.Start()
			t.Cleanup(srv.Close)

			dir := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(dir, base), 0755))
			hostsTOML := fmt.Sprintf("server = \"http://%s\"\ndial_addr = \"unix://%s\"\n", base, sock)
			require.NoError(t, os.WriteFile(filepath.Join(dir, base, "hosts.toml"), []byte(hostsTOML), 0644))
			hosts, err := ConfigureHosts(netpolicy.WithMode(context.Background(), tc.mode), HostOptions{HostDir: HostDirFromRoot(dir), UpdateClient: tc.updateClient})(base)
			require.NoError(t, err)
			require.Len(t, hosts, 1)

			for range 2 {
				resp, err := hosts[0].Client.Get("http://" + base + "/ping")
				require.NoError(t, err)
				_, err = io.Copy(io.Discard, resp.Body)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				if tc.closeIdle {
					hosts[0].Client.CloseIdleConnections()
				}
			}
			assert.Equal(t, tc.expected, newConns.Load(), "connections opened on the socket")
		})
	}
}

// TestConfigureHostsInvalidDialAddr checks that a hosts.toml that sets
// dial_addr and does not decode fails the lookup. Other hosts.toml errors fall
// back to the default host, which would reach the registry over TCP.
func TestConfigureHostsInvalidDialAddr(t *testing.T) {
	var hits atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer s.Close()
	refHost := s.Listener.Addr().String()

	for _, tc := range []struct {
		description string
		hostsTOML   string
		expected    bool // lookup fails without contacting the registry over TCP
	}{
		{description: "abstract socket", hostsTOML: `dial_addr = "unix://@registry"`, expected: true},
		{description: "relative path", hostsTOML: `dial_addr = "unix://run/registry.sock"`, expected: true},
		{description: "trailing slash", hostsTOML: `dial_addr = "unix:///run/registry.sock/"`, expected: true},
		{description: "tcp scheme", hostsTOML: `dial_addr = "tcp://127.0.0.1:5000"`, expected: true},
		{description: "wrong type", hostsTOML: `dial_addr = 5000`, expected: true},
		{description: "missing quotes", hostsTOML: `dial_addr = unix:///run/registry.sock`, expected: true},
		{description: "invalid dial_timeout with dial_addr", hostsTOML: "dial_addr = \"unix:///run/registry.sock\"\ndial_timeout = \"bogus\"", expected: true},
		{description: "invalid host entry with dial_addr on server", hostsTOML: "dial_addr = \"unix:///run/registry.sock\"\n[host.\"https://mirror.example\"]\n  capabilities = [\"bogus\"]", expected: true},
		{description: "empty value", hostsTOML: `dial_addr = ""`, expected: true},
		{description: "empty value on host entry", hostsTOML: "[host.\"https://mirror.example\"]\n  dial_addr = \"\"", expected: true},
		{description: "escaped key", hostsTOML: `"dial\u005faddr" = "unix://@registry"`, expected: true},
		{description: "dial_addr in invalid TOML", hostsTOML: "# dial_addr\n[[[", expected: true},
		{description: "invalid dial_timeout still falls back", hostsTOML: `dial_timeout = "bogus"`, expected: false},
		{description: "dial_addr in a comment falls back", hostsTOML: "# dial_addr = \"unix:///run/registry.sock\"\ndial_timeout = \"bogus\"", expected: false},
		{description: "dial_addr in a value falls back", hostsTOML: `capabilities = ["dial_addr"]`, expected: false},
	} {
		t.Run(tc.description, func(t *testing.T) {
			hits.Store(0)
			dir := t.TempDir()
			hostDir := filepath.Join(dir, hostDirectory(refHost))
			require.NoError(t, os.MkdirAll(hostDir, 0755))
			hostsTOML := fmt.Sprintf("server = \"http://%s\"\n%s\n", refHost, tc.hostsTOML)
			require.NoError(t, os.WriteFile(filepath.Join(hostDir, "hosts.toml"), []byte(hostsTOML), 0644))

			resolver := docker.NewResolver(docker.ResolverOptions{
				Hosts: ConfigureHosts(context.Background(), HostOptions{HostDir: HostDirFromRoot(dir)}),
			})
			_, _, err := resolver.Resolve(context.Background(), refHost+"/testname:latest")
			require.Error(t, err)
			if tc.expected {
				assert.Contains(t, err.Error(), "failed to decode")
				assert.Zero(t, hits.Load(), "registry contacted over TCP")
			} else {
				assert.NotZero(t, hits.Load(), "expected fallback to the registry over TCP")
			}
		})
	}
}
