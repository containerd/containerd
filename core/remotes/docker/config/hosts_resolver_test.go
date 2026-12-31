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
	"crypto/ed25519"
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

func TestConfigureHostsAuthCacheCARotation(t *testing.T) {
	dir := t.TempDir()
	const host = "registry.example"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hosts.toml"), []byte("server = \"https://registry.example\"\nca = \"ca.pem\"\n"), 0644))
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	writeCA := func(serial int64) {
		t.Helper()
		ca := &x509.Certificate{
			SerialNumber:          big.NewInt(serial),
			Subject:               pkix.Name{CommonName: "test registry CA"},
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign,
		}
		der, err := x509.CreateCertificate(rand.Reader, ca, ca, public, private)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644))
	}
	load := ConfigureHosts(t.Context(), HostOptions{
		HostDir:   func(string) (string, error) { return dir, nil },
		AuthCache: docker.NewAuthCache(),
	})
	lookup := func() docker.RegistryHost {
		t.Helper()
		hosts, err := load(host)
		require.NoError(t, err)
		require.Len(t, hosts, 1)
		return hosts[0]
	}

	writeCA(1)
	first, second := lookup(), lookup()
	assert.NotSame(t, first.Client, second.Client)
	assert.NotSame(t, first.Authorizer, second.Authorizer)
	assert.Same(t, first.Client.Transport, second.Client.Transport)
	writeCA(2)
	rotated := lookup()
	assert.NotSame(t, first.Client.Transport, rotated.Client.Transport)
	firstCA := first.Client.Transport.(*http.Transport).TLSClientConfig.RootCAs
	rotatedCA := rotated.Client.Transport.(*http.Transport).TLSClientConfig.RootCAs
	assert.False(t, firstCA.Equal(rotatedCA))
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

func TestConfigureHostsScreenedPolicyPerOperation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	for _, ns := range []string{"one.example", "two.example"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ns), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ns, "hosts.toml"), []byte(fmt.Sprintf("server = %q\n", srv.URL)), 0o600))
	}
	ctx := netpolicy.WithMode(t.Context(), netpolicy.ModeReportOnly)
	cache := docker.NewAuthCache()
	hostsFn := ConfigureHosts(ctx, HostOptions{
		HostDir:   HostDirFromRoot(dir),
		AuthCache: cache,
	})
	first, err := hostsFn("one.example")
	require.NoError(t, err)
	again, err := hostsFn("one.example")
	require.NoError(t, err)
	assert.Same(t, first[0].Client.Transport, again[0].Client.Transport, "one operation reuses its screened transport")
	other, err := hostsFn("two.example")
	require.NoError(t, err)
	assert.NotSame(t, first[0].Client.Transport, other[0].Client.Transport, "namespaces must not share screened transports")
	// A new operation must get fresh policy state even with the same auth cache.
	hostsFn2 := ConfigureHosts(ctx, HostOptions{
		HostDir:   HostDirFromRoot(dir),
		AuthCache: cache,
	})
	fresh, err := hostsFn2("one.example")
	require.NoError(t, err)
	assert.NotSame(t, first[0].Client.Transport, fresh[0].Client.Transport, "screened policy state must stay per-operation")
}

func TestConfigureHostsWrapTransportNotStackedOnSharedClient(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hosts.toml"), []byte(`[host."https://mirror-one.example"]
  capabilities = ["pull", "resolve"]
[host."https://mirror-two.example"]
  capabilities = ["pull", "resolve"]
`), 0o600))
	var wraps atomic.Int32
	hostsFn := ConfigureHosts(t.Context(), HostOptions{
		HostDir: func(string) (string, error) { return dir, nil },
		WrapTransport: func(rt http.RoundTripper) http.RoundTripper {
			wraps.Add(1)
			return rt
		},
	})
	for range 2 {
		hosts, err := hostsFn("registry.example")
		require.NoError(t, err)
		require.Len(t, hosts, 3)
	}
	assert.EqualValues(t, 6, wraps.Load(), "each host client must be wrapped exactly once per lookup")
}
