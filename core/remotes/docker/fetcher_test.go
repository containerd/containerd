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

package docker

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/containerd/v2/pkg/reference"
	"github.com/containerd/containerd/v2/plugins/content/local"
)

func TestFetchRejectsNegativeSize(t *testing.T) {
	_, err := newHTTPReadSeeker(-2, func(int64) (io.ReadCloser, error) {
		return nil, nil
	})
	assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)

	f := dockerFetcher{&dockerBase{
		hosts: []RegistryHost{{
			Host:         "example.com",
			Scheme:       "https",
			Capabilities: HostCapabilityPull,
		}},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rc, err := f.Fetch(ctx, ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    digest.FromBytes([]byte("layer")),
		Size:      -1,
	})
	require.NoError(t, err)
	assert.NoError(t, rc.Close())

	_, err = f.Fetch(ctx, ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    digest.FromBytes([]byte("layer")),
		Size:      -2,
	})
	assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
}

func TestFetchRejectsOversizedStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const declaredSize = 121
	payload := bytes.Repeat([]byte("A"), declaredSize)
	dgst := digest.FromBytes(payload)

	var streamWrites atomic.Int64
	streamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		chunk := bytes.Repeat([]byte("A"), 1024)
		for {
			n, err := w.Write(chunk)
			streamWrites.Add(int64(n))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if err != nil {
				return
			}
		}
	}))
	defer streamServer.Close()

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer registry.Close()

	resolver := NewResolver(ResolverOptions{PlainHTTP: true})
	fetcher, err := resolver.Fetcher(ctx, strings.TrimPrefix(registry.URL, "http://")+"/image:latest")
	require.NoError(t, err)

	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayerGzip,
		Digest:    dgst,
		Size:      declaredSize,
		URLs:      []string{streamServer.URL + "/layer"},
	}

	t.Run("direct Fetch reader", func(t *testing.T) {
		rc, err := fetcher.Fetch(ctx, desc)
		require.NoError(t, err)
		defer rc.Close()

		_, err = io.Copy(io.Discard, rc)
		require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
	})

	t.Run("remotes.Fetch to content store", func(t *testing.T) {
		store, err := local.NewStore(t.TempDir())
		require.NoError(t, err)

		err = remotes.Fetch(ctx, store, fetcher, desc)
		require.ErrorIs(t, err, errdefs.ErrFailedPrecondition)

		_, err = store.Info(ctx, dgst)
		require.ErrorIs(t, err, errdefs.ErrNotFound)
	})
}

func TestFetcherOpen(t *testing.T) {
	content := make([]byte, 128)
	rand.New(rand.NewSource(1)).Read(content)
	start := 0

	s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if start > 0 {
			rw.Header().Set("content-range", fmt.Sprintf("bytes %d-127/128", start))
		}
		rw.Header().Set("content-length", strconv.Itoa(len(content[start:])))
		_, _ = rw.Write(content[start:])
	}))
	defer s.Close()

	u, err := url.Parse(s.URL)
	if err != nil {
		t.Fatal(err)
	}

	f := dockerFetcher{&dockerBase{
		repository: "nonempty",
	}}

	host := RegistryHost{
		Client: s.Client(),
		Host:   u.Host,
		Scheme: u.Scheme,
		Path:   u.Path,
	}

	ctx := context.Background()

	req := f.request(host, http.MethodGet)

	checkReader := func(o int64) {
		t.Helper()

		rc, err := f.open(ctx, req, "", o)
		if err != nil {
			t.Fatalf("failed to open: %+v", err)
		}
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		expected := content[o:]
		if len(b) != len(expected) {
			t.Errorf("unexpected length %d, expected %d", len(b), len(expected))
			return
		}
		for i, c := range expected {
			if b[i] != c {
				t.Errorf("unexpected byte %x at %d, expected %x", b[i], i, c)
				return
			}
		}

	}

	checkReader(0)

	// Test server ignores content range
	checkReader(25)

	// Use content range on server
	start = 20
	checkReader(20)

	// Check returning just last byte and no bytes
	start = 127
	checkReader(127)
	start = 128
	checkReader(128)

	// Check that server returning a different content range
	// then requested errors
	start = 30
	_, err = f.open(ctx, req, "", 20)
	if err == nil {
		t.Fatal("expected error opening with invalid server response")
	}
}

func TestFetcherDescURLsDoesNotForwardResolverHeaders(t *testing.T) {
	body := []byte("ok")

	headersCh := make(chan http.Header, 1)
	s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		headersCh <- r.Header.Clone()
		rw.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = rw.Write(body)
	}))
	defer s.Close()

	refspec, err := reference.Parse("example.com/library/test:latest")
	require.NoError(t, err)

	f := dockerFetcher{&dockerBase{
		refspec:    refspec,
		repository: "library/test",
		header: http.Header{
			"Authorization":       {"Bearer should-strip"},
			"Proxy-Authorization": {"Basic should-strip"},
			"Cookie":              {"a=b"},
			"Cookie2":             {"c=d"},
			"X-Test":              {"should-stay"},
		},
		hosts: []RegistryHost{{
			Host:         "example.com",
			Scheme:       "https",
			Capabilities: HostCapabilityPull,
		}},
	}}

	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Size:      int64(len(body)),
		URLs:      []string{s.URL},
	}

	rc, err := f.Fetch(context.Background(), desc)
	require.NoError(t, err)
	_, err = io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	select {
	case hdr := <-headersCh:
		assert.Empty(t, hdr.Get("Authorization"))
		assert.Empty(t, hdr.Get("Proxy-Authorization"))
		assert.Empty(t, hdr.Get("Cookie"))
		assert.Empty(t, hdr.Get("Cookie2"))
		assert.Equal(t, "should-stay", hdr.Get("X-Test"))
	case <-time.After(time.Second):
		t.Fatal("descriptor URL server did not receive a request")
	}
}

func TestMatchingRegistryHost(t *testing.T) {
	tests := []struct {
		name           string
		refHost        string
		descriptorURL  string
		registryHost   RegistryHost
		excludeMirrors bool
		want           bool
	}{
		{
			name:           "https implicit and explicit default port",
			refHost:        "example.com:443",
			descriptorURL:  "https://example.com/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "example.com:443"},
			excludeMirrors: true,
			want:           true,
		},
		{
			name:           "https explicit and implicit default port",
			refHost:        "example.com",
			descriptorURL:  "https://example.com:443/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "example.com"},
			excludeMirrors: true,
			want:           true,
		},
		{
			name:           "http implicit and explicit default port",
			refHost:        "example.com:80",
			descriptorURL:  "http://example.com/layer",
			registryHost:   RegistryHost{Scheme: "http", Host: "example.com:80"},
			excludeMirrors: true,
			want:           true,
		},
		{
			name:           "matching non-default port",
			refHost:        "example.com:8443",
			descriptorURL:  "https://example.com:8443/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "example.com:8443"},
			excludeMirrors: true,
			want:           true,
		},
		{
			name:           "different non-default port",
			refHost:        "example.com",
			descriptorURL:  "https://example.com:8443/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "example.com"},
			excludeMirrors: true,
			want:           false,
		},
		{
			name:           "different scheme",
			refHost:        "example.com",
			descriptorURL:  "http://example.com/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "example.com"},
			excludeMirrors: true,
			want:           false,
		},
		{
			name:           "different hostname",
			refHost:        "example.com",
			descriptorURL:  "https://cdn.example.com/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "example.com"},
			excludeMirrors: true,
			want:           false,
		},
		{
			name:           "ref without port matches registry host with default https port",
			refHost:        "example.com",
			descriptorURL:  "https://example.com/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "example.com:443"},
			excludeMirrors: true,
			want:           true,
		},
		{
			name:           "ref with default https port matches registry host without port",
			refHost:        "example.com:443",
			descriptorURL:  "https://example.com:443/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "example.com"},
			excludeMirrors: true,
			want:           true,
		},
		{
			name:           "docker.io canonical registry-1.docker.io",
			refHost:        "docker.io",
			descriptorURL:  "https://registry-1.docker.io/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "registry-1.docker.io"},
			excludeMirrors: true,
			want:           true,
		},
		{
			name:           "ASCII case-insensitive hostname match",
			refHost:        "example.com",
			descriptorURL:  "https://EXAMPLE.COM/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "example.com"},
			excludeMirrors: true,
			want:           true,
		},
		{
			name:           "proxy mirror excluded from same-origin matching when excludeMirrors is true",
			refHost:        "upstream.example.com",
			descriptorURL:  "https://mirror.internal/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "mirror.internal"},
			excludeMirrors: true,
			want:           false,
		},
		{
			name:           "proxy mirror included in same-origin matching when excludeMirrors is false",
			refHost:        "upstream.example.com",
			descriptorURL:  "https://mirror.internal/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "mirror.internal"},
			excludeMirrors: false,
			want:           true,
		},
		{
			name:           "Unicode Kelvin sign does not fold to ASCII k",
			refHost:        "my_host_k",
			descriptorURL:  "https://my_host_\u212a/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "my_host_k"},
			excludeMirrors: true,
			want:           false,
		},
		{
			name:           "Unicode long-s does not fold to ASCII s",
			refHost:        "my_host_s",
			descriptorURL:  "https://my_host_\u017f/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "my_host_s"},
			excludeMirrors: true,
			want:           false,
		},
		{
			name:           "trailing dot on hostname does not match",
			refHost:        "example.com",
			descriptorURL:  "https://example.com./layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "example.com"},
			excludeMirrors: true,
			want:           false,
		},
		{
			name:           "userinfo on matching origin",
			refHost:        "example.com",
			descriptorURL:  "https://user:pass@example.com/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "example.com"},
			excludeMirrors: true,
			want:           true,
		},
		{
			name:           "IPv6 literal matching non-default port",
			refHost:        "[::1]:5000",
			descriptorURL:  "https://[::1]:5000/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "[::1]:5000"},
			excludeMirrors: true,
			want:           true,
		},
		{
			name:           "IPv6 literal implicit and explicit default port",
			refHost:        "[2001:db8::1]",
			descriptorURL:  "https://[2001:db8::1]:443/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "[2001:db8::1]"},
			excludeMirrors: true,
			want:           true,
		},
		{
			name:           "IPv6 literal different port",
			refHost:        "[::1]:5000",
			descriptorURL:  "https://[::1]:5001/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "[::1]:5000"},
			excludeMirrors: true,
			want:           false,
		},
		{
			name:           "https URL with http default port 80 does not match https registry",
			refHost:        "example.com",
			descriptorURL:  "https://example.com:80/layer",
			registryHost:   RegistryHost{Scheme: "https", Host: "example.com"},
			excludeMirrors: true,
			want:           false,
		},
		{
			name:           "http URL with https default port 443 does not match http registry",
			refHost:        "example.com",
			descriptorURL:  "http://example.com:443/layer",
			registryHost:   RegistryHost{Scheme: "http", Host: "example.com"},
			excludeMirrors: true,
			want:           false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			u, err := url.Parse(test.descriptorURL)
			require.NoError(t, err)
			_, got := matchingRegistryHost(u, test.refHost, []RegistryHost{test.registryHost}, test.excludeMirrors)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestFetcherDescURLsForwardsResolverHeadersToRegistryOrigin(t *testing.T) {
	body := []byte("ok")

	headersCh := make(chan http.Header, 1)
	s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		headersCh <- r.Header.Clone()
		rw.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = rw.Write(body)
	}))
	defer s.Close()

	u, err := url.Parse(s.URL)
	require.NoError(t, err)
	refspec, err := reference.Parse("example.com/library/test:latest")
	require.NoError(t, err)

	f := dockerFetcher{&dockerBase{
		refspec:    refspec,
		repository: "library/test",
		header: http.Header{
			"Authorization":       {"Bearer should-stay"},
			"Proxy-Authorization": {"Basic should-stay"},
			"Cookie":              {"a=b"},
			"Cookie2":             {"c=d"},
			"X-Test":              {"should-stay"},
		},
		hosts: []RegistryHost{{
			Host:         u.Host,
			Scheme:       u.Scheme,
			Capabilities: HostCapabilityPull,
		}},
	}}

	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Size:      int64(len(body)),
		URLs:      []string{s.URL},
	}

	rc, err := f.Fetch(context.Background(), desc)
	require.NoError(t, err)
	_, err = io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	select {
	case hdr := <-headersCh:
		assert.Equal(t, "Bearer should-stay", hdr.Get("Authorization"))
		assert.Equal(t, "Basic should-stay", hdr.Get("Proxy-Authorization"))
		assert.Equal(t, "a=b", hdr.Get("Cookie"))
		assert.Equal(t, "c=d", hdr.Get("Cookie2"))
		assert.Equal(t, "should-stay", hdr.Get("X-Test"))
	case <-time.After(time.Second):
		t.Fatal("descriptor URL server did not receive a request")
	}
}

func TestFetcherBlobEndpointForwardsResolverHeaders(t *testing.T) {
	body := []byte("ok")

	headersCh := make(chan http.Header, 1)
	s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		headersCh <- r.Header.Clone()
		rw.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = rw.Write(body)
	}))
	defer s.Close()

	u, err := url.Parse(s.URL)
	require.NoError(t, err)
	refspec, err := reference.Parse("example.com/library/test:latest")
	require.NoError(t, err)

	f := dockerFetcher{&dockerBase{
		refspec:    refspec,
		repository: "library/test",
		header: http.Header{
			"Authorization":       {"Bearer should-stay"},
			"Proxy-Authorization": {"Basic should-stay"},
			"Cookie":              {"a=b"},
			"Cookie2":             {"c=d"},
			"X-Test":              {"should-stay"},
		},
		hosts: []RegistryHost{{
			Client:       s.Client(),
			Host:         u.Host,
			Scheme:       u.Scheme,
			Capabilities: HostCapabilityPull,
		}},
	}}

	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Size:      int64(len(body)),
	}

	rc, err := f.Fetch(context.Background(), desc)
	require.NoError(t, err)
	_, err = io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	select {
	case hdr := <-headersCh:
		assert.Equal(t, "Bearer should-stay", hdr.Get("Authorization"))
		assert.Equal(t, "Basic should-stay", hdr.Get("Proxy-Authorization"))
		assert.Equal(t, "a=b", hdr.Get("Cookie"))
		assert.Equal(t, "c=d", hdr.Get("Cookie2"))
		assert.Equal(t, "should-stay", hdr.Get("X-Test"))
	case <-time.After(time.Second):
		t.Fatal("blob server did not receive a request")
	}
}

func TestFetcherSkipsHostsWithoutPull(t *testing.T) {
	body := []byte("ok")
	dgst := digest.FromBytes(body)

	var pushRequests atomic.Int32
	pushServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		pushRequests.Add(1)
		rw.WriteHeader(http.StatusNotFound)
	}))
	defer pushServer.Close()

	// manifestOnly exists only under the manifests endpoint, so
	// FetchByDigest falls back to it.
	manifestOnly := digest.FromString("manifest only")
	pullServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/blobs/"+manifestOnly.String()) {
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		rw.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method == http.MethodGet {
			_, _ = rw.Write(body)
		}
	}))
	defer pullServer.Close()

	refspec, err := reference.Parse("example.com/library/test:latest")
	require.NoError(t, err)

	var hosts []RegistryHost
	for _, h := range []struct {
		s    *httptest.Server
		caps HostCapabilities
	}{
		{pushServer, HostCapabilityPush},
		{pullServer, HostCapabilityPull},
	} {
		u, err := url.Parse(h.s.URL)
		require.NoError(t, err)
		hosts = append(hosts, RegistryHost{
			Client:       h.s.Client(),
			Host:         u.Host,
			Scheme:       u.Scheme,
			Capabilities: h.caps,
		})
	}
	f := dockerFetcher{&dockerBase{
		refspec:    refspec,
		repository: "library/test",
		hosts:      hosts,
	}}

	for _, tc := range []struct {
		name  string
		fetch func(context.Context) (io.ReadCloser, error)
	}{
		{"Fetch blob", func(ctx context.Context) (io.ReadCloser, error) {
			return f.Fetch(ctx, ocispec.Descriptor{MediaType: "application/octet-stream", Digest: dgst, Size: int64(len(body))})
		}},
		{"Fetch manifest", func(ctx context.Context) (io.ReadCloser, error) {
			return f.Fetch(ctx, ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: dgst, Size: int64(len(body))})
		}},
		{"FetchByDigest blob", func(ctx context.Context) (io.ReadCloser, error) {
			rc, _, err := f.FetchByDigest(ctx, dgst)
			return rc, err
		}},
		{"FetchByDigest manifest", func(ctx context.Context) (io.ReadCloser, error) {
			rc, _, err := f.FetchByDigest(ctx, manifestOnly)
			return rc, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pushRequests.Store(0)
			rc, err := tc.fetch(context.Background())
			require.NoError(t, err)
			got, err := io.ReadAll(rc)
			require.NoError(t, err)
			require.NoError(t, rc.Close())
			assert.Equal(t, body, got)
			assert.Zero(t, pushRequests.Load(), "requests sent to push-only host")
		})
	}
}

func TestContentEncoding(t *testing.T) {
	t.Parallel()

	zstdEncode := func(in []byte) []byte {
		var b bytes.Buffer
		zw, err := zstd.NewWriter(&b)
		if err != nil {
			t.Fatal(err)
		}
		_, err = zw.Write(in)
		if err != nil {
			t.Fatal()
		}
		err = zw.Close()
		if err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	gzipEncode := func(in []byte) []byte {
		var b bytes.Buffer
		gw := gzip.NewWriter(&b)
		_, err := gw.Write(in)
		if err != nil {
			t.Fatal(err)
		}
		err = gw.Close()
		if err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	flateEncode := func(in []byte) []byte {
		var b bytes.Buffer
		dw, err := flate.NewWriter(&b, -1)
		if err != nil {
			t.Fatal(err)
		}
		_, err = dw.Write(in)
		if err != nil {
			t.Fatal(err)
		}
		err = dw.Close()
		if err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}

	tests := []struct {
		encodingFuncs  []func([]byte) []byte
		encodingHeader string
	}{
		{
			encodingFuncs:  []func([]byte) []byte{},
			encodingHeader: "",
		},
		{
			encodingFuncs:  []func([]byte) []byte{zstdEncode},
			encodingHeader: "zstd",
		},
		{
			encodingFuncs:  []func([]byte) []byte{gzipEncode},
			encodingHeader: "gzip",
		},
		{
			encodingFuncs:  []func([]byte) []byte{flateEncode},
			encodingHeader: "deflate",
		},
		{
			encodingFuncs:  []func([]byte) []byte{zstdEncode, gzipEncode},
			encodingHeader: "zstd,gzip",
		},
		{
			encodingFuncs:  []func([]byte) []byte{gzipEncode, flateEncode},
			encodingHeader: "gzip,deflate",
		},
		{
			encodingFuncs:  []func([]byte) []byte{gzipEncode, zstdEncode},
			encodingHeader: "gzip,zstd",
		},
		{
			encodingFuncs:  []func([]byte) []byte{gzipEncode, zstdEncode, flateEncode},
			encodingHeader: "gzip,zstd,deflate",
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.encodingHeader, func(t *testing.T) {
			t.Parallel()
			content := make([]byte, 128)
			rand.New(rand.NewSource(1)).Read(content)

			s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				compressedContent := content
				for _, enc := range tc.encodingFuncs {
					compressedContent = enc(compressedContent)
				}
				rw.Header().Set("content-length", fmt.Sprintf("%d", len(compressedContent)))
				rw.Header().Set("Content-Encoding", tc.encodingHeader)
				rw.Write(compressedContent)
			}))
			defer s.Close()

			u, err := url.Parse(s.URL)
			if err != nil {
				t.Fatal(err)
			}

			f := dockerFetcher{&dockerBase{
				repository: "nonempty",
			}}

			host := RegistryHost{
				Client: s.Client(),
				Host:   u.Host,
				Scheme: u.Scheme,
				Path:   u.Path,
			}

			req := f.request(host, http.MethodGet)

			rc, err := f.open(context.Background(), req, "", 0)
			if err != nil {
				t.Fatalf("failed to open for encoding %s: %+v", tc.encodingHeader, err)
			}
			b, err := io.ReadAll(rc)
			if err != nil {
				t.Fatal(err)
			}
			expected := content
			if len(b) != len(expected) {
				t.Errorf("unexpected length %d, expected %d", len(b), len(expected))
				return
			}
			for i, c := range expected {
				if b[i] != c {
					t.Errorf("unexpected byte %x at %d, expected %x", b[i], i, c)
					return
				}
			}
		})
	}
}

// New set of tests to test new error cases
func TestDockerFetcherOpen(t *testing.T) {
	tests := []struct {
		name                   string
		mockedStatus           int
		mockedErr              error
		want                   io.ReadCloser
		wantErr                bool
		wantServerMessageError bool
		wantPlainError         bool
		retries                int
	}{
		{
			name:         "should return status and error.message if it exists if the registry request fails",
			mockedStatus: 500,
			mockedErr: Errors{Error{
				Code:    ErrorCodeUnknown,
				Message: "Test Error",
			}},
			want:                   nil,
			wantErr:                true,
			wantServerMessageError: true,
		},
		{
			name:           "should return just status if the registry request fails and does not return a docker error",
			mockedStatus:   500,
			mockedErr:      errors.New("Non-docker error"),
			want:           nil,
			wantErr:        true,
			wantPlainError: true,
		}, {
			name:           "should return StatusRequestTimeout after 5 retries",
			mockedStatus:   http.StatusRequestTimeout,
			mockedErr:      errors.New(http.StatusText(http.StatusRequestTimeout)),
			want:           nil,
			wantErr:        true,
			wantPlainError: true,
			retries:        5,
		}, {
			name:           "should return StatusTooManyRequests after 5 retries",
			mockedStatus:   http.StatusTooManyRequests,
			mockedErr:      errors.New(http.StatusText(http.StatusTooManyRequests)),
			want:           nil,
			wantErr:        true,
			wantPlainError: true,
			retries:        5,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				if tt.retries > 0 {
					tt.retries--
				}
				rw.WriteHeader(tt.mockedStatus)
				bytes, _ := json.Marshal(tt.mockedErr)
				rw.Write(bytes)
			}))
			defer s.Close()

			u, err := url.Parse(s.URL)
			if err != nil {
				t.Fatal(err)
			}

			f := dockerFetcher{&dockerBase{
				repository: "ns",
			}}

			host := RegistryHost{
				Client: s.Client(),
				Host:   u.Host,
				Scheme: u.Scheme,
				Path:   u.Path,
			}

			req := f.request(host, http.MethodGet)

			got, err := f.open(context.TODO(), req, "", 0)
			assert.Equal(t, tt.wantErr, err != nil)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.retries, 0)
			if tt.wantErr {
				var expectedError error
				if tt.wantServerMessageError {
					expectedError = fmt.Errorf("unexpected status code %v/ns: %v %s - Server message: %s", s.URL, tt.mockedStatus, http.StatusText(tt.mockedStatus), tt.mockedErr.Error())
				} else if tt.wantPlainError {
					expectedError = fmt.Errorf("unexpected status code %v/ns: %v %s", s.URL, tt.mockedStatus, http.StatusText(tt.mockedStatus))
				}
				assert.Equal(t, expectedError.Error(), err.Error())

			}

		})
	}
}
