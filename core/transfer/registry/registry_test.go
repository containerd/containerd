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

package registry

import (
	"bytes"
	"context"
	"fmt"
	"io"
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
	"github.com/containerd/containerd/v2/core/streaming"
	"github.com/containerd/containerd/v2/internal/netpolicy"
	"github.com/containerd/containerd/v2/internal/netpolicy/netpolicytest"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	netpolicytest.MainWithoutProxy(m)
}

func TestOCIRegistryDestinationPolicy(t *testing.T) {
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`)
	manifestDigest := digest.FromBytes(manifest)

	var plainHits atomic.Int32
	plainTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Add(1)
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
		w.Header().Set("Docker-Content-Digest", manifestDigest.String())
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(manifest)
		}
	}))
	t.Cleanup(plainTarget.Close)

	var redirectTarget atomic.Value
	redirectTarget.Store(plainTarget.URL + "/v2/test/repo/manifests/latest")

	tlsRegistry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := redirectTarget.Load().(string)
		if target == "" {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
			w.Header().Set("Docker-Content-Digest", manifestDigest.String())
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(manifest)
			}
			return
		}
		http.Redirect(w, r, target, http.StatusFound)
	}))
	t.Cleanup(tlsRegistry.Close)

	regURL, err := url.Parse(tlsRegistry.URL)
	require.NoError(t, err)

	hostDir := writeTLSRegistryHostDir(t, regURL.Host)
	ref := regURL.Host + "/test/repo:latest"

	t.Run("default NewOCIRegistry is unscreened", func(t *testing.T) {
		plainHits.Store(0)
		redirectTarget.Store(plainTarget.URL + "/v2/test/repo/manifests/latest")

		reg, err := NewOCIRegistry(t.Context(), ref, WithHostDir(hostDir))
		require.NoError(t, err)

		_, desc, err := reg.Resolve(t.Context())
		require.NoError(t, err)
		assert.Equal(t, manifestDigest, desc.Digest)
		assert.GreaterOrEqual(t, plainHits.Load(), int32(1))

		plainHits.Store(0)
		fetcher, err := reg.Fetcher(t.Context(), ref)
		require.NoError(t, err)
		rc, err := fetcher.Fetch(t.Context(), ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageLayerGzip,
			Digest:    manifestDigest,
			Size:      int64(len(manifest)),
			URLs:      []string{plainTarget.URL + "/layer"},
		})
		require.NoError(t, err)
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		require.NoError(t, err)
		assert.Equal(t, manifest, got)
		assert.Equal(t, int32(1), plainHits.Load())
	})

	t.Run("NewOCIRegistry applies enforce and report-only modes from ctx", func(t *testing.T) {
		plainHits.Store(0)
		redirectTarget.Store(plainTarget.URL + "/v2/test/repo/manifests/latest")

		enforceCtx := netpolicy.WithMode(t.Context(), netpolicy.ModeEnforce)
		enforceReg, err := NewOCIRegistry(enforceCtx, ref, WithHostDir(hostDir))
		require.NoError(t, err)

		_, _, err = enforceReg.Resolve(t.Context())
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
		assert.Equal(t, int32(0), plainHits.Load())

		redirectTarget.Store("https://169.254.169.254/latest/meta-data/")
		_, _, err = enforceReg.Resolve(t.Context())
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)

		fetcher, err := enforceReg.Fetcher(t.Context(), ref)
		require.NoError(t, err)
		rc1, err := fetcher.Fetch(t.Context(), ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageLayerGzip,
			Digest:    manifestDigest,
			Size:      int64(len(manifest)),
			URLs:      []string{plainTarget.URL + "/layer"},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = rc1.Close() })
		_, err = io.ReadAll(rc1)
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
		assert.Equal(t, int32(0), plainHits.Load())

		redirectTarget.Store(plainTarget.URL + "/v2/test/repo/manifests/latest")
		reportCtx, hook := netpolicytest.WithCapturedLog(netpolicy.WithMode(t.Context(), netpolicy.ModeReportOnly))
		reportReg, err := NewOCIRegistry(reportCtx, ref, WithHostDir(hostDir))
		require.NoError(t, err)

		_, desc, err := reportReg.Resolve(reportCtx)
		require.NoError(t, err)
		assert.Equal(t, manifestDigest, desc.Digest)
		assert.GreaterOrEqual(t, plainHits.Load(), int32(1))
		assertWarnReason(t, hook, callscreen.ReasonScheme.String())

		hook.Reset()
		plainHits.Store(0)
		fetcher, err = reportReg.Fetcher(reportCtx, ref)
		require.NoError(t, err)
		rc2, err := fetcher.Fetch(reportCtx, ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageLayerGzip,
			Digest:    manifestDigest,
			Size:      int64(len(manifest)),
			URLs:      []string{plainTarget.URL + "/layer"},
		})
		require.NoError(t, err)
		got, err := io.ReadAll(rc2)
		_ = rc2.Close()
		require.NoError(t, err)
		assert.Equal(t, manifest, got)
		assert.Equal(t, int32(1), plainHits.Load())
		assertWarnReason(t, hook, callscreen.ReasonScheme.String())
	})

	t.Run("NewOCIRegistry with HTTP debug supports context policy mode", func(t *testing.T) {
		plainHits.Store(0)
		redirectTarget.Store(plainTarget.URL + "/v2/test/repo/manifests/latest")

		debugBuf := &syncBuffer{}
		enforceCtx := netpolicy.WithMode(t.Context(), netpolicy.ModeEnforce)
		enforceReg, err := NewOCIRegistry(enforceCtx, ref,
			WithHostDir(hostDir),
			WithHTTPDebug(),
			WithClientStream(debugBuf),
		)
		require.NoError(t, err)

		_, _, err = enforceReg.Resolve(t.Context())
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
		assert.Equal(t, int32(0), plainHits.Load())
		assert.Contains(t, debugBuf.String(), "/v2/test/repo/manifests/latest")

		reportCtx, hook := netpolicytest.WithCapturedLog(netpolicy.WithMode(t.Context(), netpolicy.ModeReportOnly))
		reportReg, err := NewOCIRegistry(reportCtx, ref,
			WithHostDir(hostDir),
			WithHTTPDebug(),
			WithClientStream(&syncBuffer{}),
		)
		require.NoError(t, err)

		_, desc, err := reportReg.Resolve(reportCtx)
		require.NoError(t, err)
		assert.Equal(t, manifestDigest, desc.Digest)
		assert.GreaterOrEqual(t, plainHits.Load(), int32(1))
		assertWarnReason(t, hook, callscreen.ReasonScheme.String())
	})
}

func TestOCIRegistryMarshalUnmarshalAnyDestinationPolicy(t *testing.T) {
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`)
	manifestDigest := digest.FromBytes(manifest)
	blob := []byte("layer-bytes")
	blobDigest := digest.FromBytes(blob)

	var (
		plainManifestHits atomic.Int32
		plainUploadHits   atomic.Int32
	)
	plainServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest":
			plainManifestHits.Add(1)
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
			w.Header().Set("Docker-Content-Digest", manifestDigest.String())
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(manifest)
			}
		case "/upload":
			plainUploadHits.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Docker-Content-Digest", blobDigest.String())
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(plainServer.Close)

	var seenCustomHeader atomic.Bool
	tlsRegistry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Header") == "present" {
			seenCustomHeader.Store(true)
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "testuser" || pass != "testsecret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/v2/test/repo/manifests/latest":
			http.Redirect(w, r, plainServer.URL+"/manifest", http.StatusFound)
		case r.Method == http.MethodHead && r.URL.Path == "/v2/test/repo/blobs/"+blobDigest.String():
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/test/repo/blobs/uploads/":
			w.Header().Set("Location", plainServer.URL+"/upload")
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(tlsRegistry.Close)

	regURL, err := url.Parse(tlsRegistry.URL)
	require.NoError(t, err)

	hostDir := writeTLSRegistryHostDir(t, regURL.Host)
	ref := regURL.Host + "/test/repo:latest"

	hdrs := http.Header{}
	hdrs.Set("X-Test-Header", "present")
	creds := staticCredentials{username: "testuser", secret: "testsecret"}

	t.Run("UnmarshalAny defaults to unscreened", func(t *testing.T) {
		plainManifestHits.Store(0)

		clientReg, err := NewOCIRegistry(t.Context(), ref,
			WithHostDir(hostDir),
			WithCredentials(creds),
		)
		require.NoError(t, err)

		streams := newTestStreamManager(t)
		anyVal, err := clientReg.MarshalAny(t.Context(), streams)
		require.NoError(t, err)

		var serverReg OCIRegistry
		err = serverReg.UnmarshalAny(t.Context(), streams, anyVal)
		require.NoError(t, err)

		_, desc, err := serverReg.Resolve(t.Context())
		require.NoError(t, err)
		assert.Equal(t, manifestDigest, desc.Digest)
		assert.GreaterOrEqual(t, plainManifestHits.Load(), int32(1))
	})

	t.Run("UnmarshalAny applies enforce and report-only on pull and push", func(t *testing.T) {
		plainManifestHits.Store(0)
		plainUploadHits.Store(0)
		seenCustomHeader.Store(false)

		clientReg, err := NewOCIRegistry(t.Context(), ref,
			WithHostDir(hostDir),
			WithHeaders(hdrs),
			WithCredentials(creds),
		)
		require.NoError(t, err)

		streams := newTestStreamManager(t)
		anyVal, err := clientReg.MarshalAny(t.Context(), streams)
		require.NoError(t, err)

		enforceCtx := netpolicy.WithMode(t.Context(), netpolicy.ModeEnforce)
		var enforceReg OCIRegistry
		err = enforceReg.UnmarshalAny(enforceCtx, streams, anyVal)
		require.NoError(t, err)

		_, _, err = enforceReg.Resolve(t.Context())
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
		assert.Equal(t, int32(0), plainManifestHits.Load())
		assert.True(t, seenCustomHeader.Load())

		blobDesc := ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageLayerGzip,
			Digest:    blobDigest,
			Size:      int64(len(blob)),
		}
		pusher, err := enforceReg.Pusher(t.Context(), blobDesc)
		require.NoError(t, err)
		cw1, err := pusher.Push(t.Context(), blobDesc)
		if err == nil {
			t.Cleanup(func() {
				_ = cw1.Close()
			})
			_, err = cw1.Write(blob)
			if err == nil {
				err = cw1.Commit(t.Context(), int64(len(blob)), blobDigest)
			}
		}
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
		assert.Equal(t, int32(0), plainUploadHits.Load())

		// Unmarshaling with report-only mode allows both pull resolution and
		// push uploads while retaining headers and streamed credentials.
		streams2 := newTestStreamManager(t)
		anyVal2, err := clientReg.MarshalAny(t.Context(), streams2)
		require.NoError(t, err)

		reportCtx, hook := netpolicytest.WithCapturedLog(netpolicy.WithMode(t.Context(), netpolicy.ModeReportOnly))
		seenCustomHeader.Store(false)

		var reportReg OCIRegistry
		err = reportReg.UnmarshalAny(reportCtx, streams2, anyVal2)
		require.NoError(t, err)

		_, desc, err := reportReg.Resolve(reportCtx)
		require.NoError(t, err)
		assert.Equal(t, manifestDigest, desc.Digest)
		assert.True(t, seenCustomHeader.Load())
		assert.GreaterOrEqual(t, plainManifestHits.Load(), int32(1))
		assertWarnReason(t, hook, callscreen.ReasonScheme.String())

		hook.Reset()
		pusher, err = reportReg.Pusher(reportCtx, blobDesc)
		require.NoError(t, err)
		cw2, err := pusher.Push(reportCtx, blobDesc)
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = cw2.Close()
		})
		_, err = cw2.Write(blob)
		require.NoError(t, err)
		err = cw2.Commit(reportCtx, int64(len(blob)), blobDigest)
		require.NoError(t, err)
		assert.Equal(t, int32(1), plainUploadHits.Load())
		assertWarnReason(t, hook, callscreen.ReasonScheme.String())
	})
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Close() error {
	return nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func assertWarnReason(t *testing.T, hook *netpolicytest.LogCaptureHook, wantReason string) {
	t.Helper()
	for _, entry := range hook.Entries() {
		if entry.Level == logrus.WarnLevel && entry.Data["reason"] == wantReason {
			return
		}
	}
	assert.Failf(t, "missing report-only warning log", "expected warn log entry with reason %q", wantReason)
}

func writeTLSRegistryHostDir(t *testing.T, hostPort string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "_default")
	require.NoError(t, os.MkdirAll(dir, 0o755))

	hostsTOML := fmt.Sprintf("server = %q\nskip_verify = true\n", "https://"+hostPort)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hosts.toml"), []byte(hostsTOML), 0o644))
	return root
}

type staticCredentials struct {
	username string
	secret   string
}

func (s staticCredentials) GetCredentials(_ context.Context, _, host string) (Credentials, error) {
	return Credentials{
		Host:     host,
		Username: s.username,
		Secret:   s.secret,
	}, nil
}

type testStreamManager struct {
	mu      sync.Mutex
	getters map[string]streaming.Stream
}

func newTestStreamManager(t *testing.T) *testStreamManager {
	t.Helper()
	sm := &testStreamManager{
		getters: make(map[string]streaming.Stream),
	}
	t.Cleanup(sm.closeAll)
	return sm
}

func (sm *testStreamManager) Create(_ context.Context, id string) (streaming.Stream, error) {
	clientSide, serverSide := newPipeStreamPair()
	sm.mu.Lock()
	sm.getters[id] = serverSide
	sm.mu.Unlock()
	return clientSide, nil
}

func (sm *testStreamManager) Get(_ context.Context, id string) (streaming.Stream, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	s, ok := sm.getters[id]
	if !ok {
		return nil, os.ErrNotExist
	}
	return s, nil
}

func (sm *testStreamManager) closeAll() {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for _, s := range sm.getters {
		_ = s.Close()
	}
}

type pipeStream struct {
	send   chan<- typeurl.Any
	recv   <-chan typeurl.Any
	closer chan struct{}
	remote <-chan struct{}
}

func newPipeStreamPair() (streaming.Stream, streaming.Stream) {
	aToB := make(chan typeurl.Any, 4)
	bToA := make(chan typeurl.Any, 4)
	closeA := make(chan struct{})
	closeB := make(chan struct{})
	a := &pipeStream{send: aToB, recv: bToA, closer: closeA, remote: closeB}
	b := &pipeStream{send: bToA, recv: aToB, closer: closeB, remote: closeA}
	return a, b
}

func (ps *pipeStream) Send(a typeurl.Any) error {
	select {
	case <-ps.closer:
		return io.ErrClosedPipe
	case <-ps.remote:
		return io.ErrClosedPipe
	case ps.send <- a:
		return nil
	}
}

func (ps *pipeStream) Recv() (typeurl.Any, error) {
	select {
	case <-ps.closer:
		return nil, io.EOF
	case <-ps.remote:
		return nil, io.EOF
	case a := <-ps.recv:
		return a, nil
	}
}

func (ps *pipeStream) Close() error {
	select {
	case <-ps.closer:
	default:
		close(ps.closer)
	}
	return nil
}

func TestNewOCIRegistryUnscreenedPreservesMirrorOriginDescriptorURL(t *testing.T) {
	payload := []byte("mirror-layer-payload")
	dgst := digest.FromBytes(payload)

	var (
		mirrorDescHits atomic.Int32
		seenAuth       atomic.Pointer[string]
	)
	mirrorSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ext/mirror-layer" {
			mirrorDescHits.Add(1)
			auth := r.Header.Get("Authorization")
			seenAuth.Store(&auth)
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(mirrorSrv.Close)

	hostsDir := t.TempDir()
	defaultDir := filepath.Join(hostsDir, "_default")
	require.NoError(t, os.MkdirAll(defaultDir, 0o755))
	hostsTOML := fmt.Sprintf(`
server = "https://upstream.example.invalid"

[host.%q]
  capabilities = ["pull", "resolve"]
  skip_verify = true
`, mirrorSrv.URL)
	require.NoError(t, os.WriteFile(filepath.Join(defaultDir, "hosts.toml"), []byte(hostsTOML), 0o600))

	// Leave destination policy mode unset on ctx to match a third-party library caller.
	reg, err := NewOCIRegistry(
		t.Context(),
		"upstream.example.invalid/repo:latest",
		WithHostDir(hostsDir),
		WithHeaders(http.Header{"Authorization": {"Bearer lib-caller"}}),
	)
	require.NoError(t, err)

	fetcher, err := reg.Fetcher(t.Context(), "upstream.example.invalid/repo:latest")
	require.NoError(t, err)
	rc, err := fetcher.Fetch(t.Context(), ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    dgst,
		Size:      int64(len(payload)),
		URLs:      []string{mirrorSrv.URL + "/ext/mirror-layer"},
	})
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	require.NoError(t, err)
	assert.Equal(t, payload, got)
	assert.Equal(t, int32(1), mirrorDescHits.Load(), "unscreened OCIRegistry must keep mirror-origin layer URL on mirror client")
	require.NotNil(t, seenAuth.Load())
	assert.Equal(t, "Bearer lib-caller", *seenAuth.Load())
}

// TestOCIRegistryHostDirRoots ensures that a hosts.toml stored in the second
// root of a host directory list is honored by the registry resolver, both when
// the registry is created directly and when it is decoded from its serialized
// form. This matches the CRI default config_path, a list like
// "/etc/containerd/certs.d:/etc/docker/certs.d".
func TestOCIRegistryHostDirRoots(t *testing.T) {
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`)
	manifestDigest := digest.FromBytes(manifest)

	newServer := func(triggered *atomic.Bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			triggered.Store(true)
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
			w.Header().Set("Docker-Content-Digest", manifestDigest.String())
			w.WriteHeader(http.StatusOK)
			w.Write(manifest)
		}))
	}

	var upstreamHits, mirrorHits atomic.Bool
	upstream := newServer(&upstreamHits)
	defer upstream.Close()
	mirror := newServer(&mirrorHits)
	defer mirror.Close()

	base := strings.TrimPrefix(upstream.URL, "http://")
	ref := base + "/testname:latest"

	// host configuration only in the second root; use the underscore form of
	// the host directory name so the test also runs on Windows
	roots := []string{t.TempDir(), t.TempDir()}
	hostDirectory := base
	if idx := strings.LastIndex(base, ":"); idx > 0 {
		hostDirectory = base[:idx] + "_" + base[idx+1:] + "_"
	}
	hostDir := filepath.Join(roots[1], hostDirectory)
	require.NoError(t, os.MkdirAll(hostDir, 0o755))
	hostTOML := fmt.Sprintf(`
server = "%s"

[host."%s"]
  capabilities = ["pull", "resolve"]
`, upstream.URL, mirror.URL)
	require.NoError(t, os.WriteFile(filepath.Join(hostDir, "hosts.toml"), []byte(hostTOML), 0o600))

	reg, err := NewOCIRegistry(t.Context(), ref, WithHostDir(strings.Join(roots, string(filepath.ListSeparator))))
	require.NoError(t, err)

	_, desc, err := reg.resolver.Resolve(t.Context(), ref)
	require.NoError(t, err, "resolver should honor hosts.toml from the second root")
	assert.Equal(t, manifestDigest, desc.Digest)
	assert.True(t, mirrorHits.Load(), "mirror from the second root should have been used")
	assert.False(t, upstreamHits.Load(), "upstream should not have been contacted")

	// the host directory list must survive the serialization round trip
	any, err := reg.MarshalAny(t.Context(), nil)
	require.NoError(t, err)
	decoded := &OCIRegistry{}
	require.NoError(t, decoded.UnmarshalAny(t.Context(), nil, any))

	_, _, err = decoded.resolver.Resolve(t.Context(), ref)
	require.NoError(t, err, "resolver should honor hosts.toml from the second root after round trip")
	assert.True(t, mirrorHits.Load(), "mirror from the second root should have been used after round trip")
	assert.False(t, upstreamHits.Load(), "upstream should not have been contacted after round trip")
}
