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
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/containerd/callscreen"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/containerd/v2/internal/netpolicy"
	"github.com/containerd/containerd/v2/internal/netpolicy/netpolicytest"
)

func TestMain(m *testing.M) {
	netpolicytest.MainWithoutProxy(m)
}

func TestDestinationPolicyDefaultAndModes(t *testing.T) {
	payload := []byte("opt-in-blob")
	dgst := digest.FromBytes(payload)
	extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	t.Cleanup(extSrv.Close)

	regSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(regSrv.Close)
	regHost := strings.TrimPrefix(regSrv.URL, "https://")

	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    dgst,
		Size:      int64(len(payload)),
		URLs:      []string{extSrv.URL + "/layer"},
	}

	httpsHosts := func(host string) ([]RegistryHost, error) {
		return []RegistryHost{{
			Client:       regSrv.Client(),
			Host:         regHost,
			Scheme:       "https",
			Path:         "/v2",
			Capabilities: HostCapabilityPull | HostCapabilityResolve,
		}}, nil
	}

	baseTransport := regSrv.Client().Transport.(*http.Transport).Clone()
	newScreenedHosts := func(t *testing.T, enforce bool) RegistryHosts {
		t.Helper()
		screener := netpolicy.NewScreener(enforce)
		client := &http.Client{}
		st, err := screener.WrapTransport(baseTransport.Clone(), "https", regHost, nil)
		require.NoError(t, err)
		require.NoError(t, st.Attach(client, nil))
		return func(host string) ([]RegistryHost, error) {
			return []RegistryHost{{
				Client:       client,
				Host:         regHost,
				Scheme:       "https",
				Path:         "/v2",
				Capabilities: HostCapabilityPull | HostCapabilityResolve,
			}}, nil
		}
	}

	t.Run("default resolver is unscreened", func(t *testing.T) {
		r := NewResolver(ResolverOptions{
			Hosts: httpsHosts,
		})
		f, err := r.Fetcher(context.Background(), regHost+"/repo:latest")
		require.NoError(t, err)
		got, err := readAllFetch(context.Background(), f, desc)
		require.NoError(t, err)
		assert.Equal(t, payload, got)
	})

	t.Run("enforce denies HTTP downgrade on external URL and falls back to 404", func(t *testing.T) {
		descClient, err := netpolicy.DescriptorURLClient(true)
		require.NoError(t, err)
		r := NewResolver(ResolverOptions{
			Hosts:               newScreenedHosts(t, true),
			DescriptorURLClient: descClient,
		})
		f, err := r.Fetcher(context.Background(), regHost+"/repo:latest")
		require.NoError(t, err)
		_, err = readAllFetch(context.Background(), f, desc)
		assert.ErrorIs(t, err, errdefs.ErrNotFound)
	})

	t.Run("report-only allows HTTP downgrade on external URL and logs warning", func(t *testing.T) {
		ctx, hook := netpolicytest.NewCapturedLogContext()
		descClient, err := netpolicy.DescriptorURLClient(false)
		require.NoError(t, err)
		r := NewResolver(ResolverOptions{
			Hosts:               newScreenedHosts(t, false),
			DescriptorURLClient: descClient,
		})
		f, err := r.Fetcher(ctx, regHost+"/repo:latest")
		require.NoError(t, err)
		got, err := readAllFetch(ctx, f, desc)
		require.NoError(t, err)
		assert.Equal(t, payload, got)

		var sawWarn bool
		for _, e := range hook.Entries() {
			if e.Level == logrus.WarnLevel {
				sawWarn = true
			}
		}
		assert.True(t, sawWarn, "expected warning log in report-only mode")
	})
}

func TestDescriptorURLOffOriginScreenedPublicHTTPSOnly(t *testing.T) {
	blobBytes := []byte("registry-blob-payload")
	blobDgst := digest.FromBytes(blobBytes)

	t.Run("fetch from plain-HTTP loopback registry denies off-origin loopback layer URL and falls back", func(t *testing.T) {
		var otherHits atomic.Int32
		otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			otherHits.Add(1)
			w.Header().Set("Content-Length", strconv.Itoa(len("other")))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("other"))
		}))
		t.Cleanup(otherSrv.Close)

		var blobHits atomic.Int32
		regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/repo/blobs/"+blobDgst.String() {
				blobHits.Add(1)
				w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(blobBytes)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(regSrv.Close)
		regHost := strings.TrimPrefix(regSrv.URL, "http://")

		screener := netpolicy.NewScreener(true)
		regST, err := screener.WrapTransport(DefaultHTTPTransport(nil), "http", regHost, nil)
		require.NoError(t, err)
		regClient := &http.Client{}
		require.NoError(t, regST.Attach(regClient, nil))

		descClient, err := netpolicy.DescriptorURLClient(true)
		require.NoError(t, err)

		r := NewResolver(ResolverOptions{
			Hosts: func(string) ([]RegistryHost, error) {
				return []RegistryHost{{
					Client:       regClient,
					Host:         regHost,
					Scheme:       "http",
					Path:         "/v2",
					Capabilities: HostCapabilityPull | HostCapabilityResolve,
				}}, nil
			},
			DescriptorURLClient: descClient,
		})

		ctx, hook := netpolicytest.NewCapturedLogContext()
		f, err := r.Fetcher(ctx, regHost+"/repo:latest")
		require.NoError(t, err)

		got, err := readAllFetch(ctx, f, ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageLayer,
			Digest:    blobDgst,
			Size:      int64(len(blobBytes)),
			URLs:      []string{otherSrv.URL + "/x"},
		})
		require.NoError(t, err)
		assert.Equal(t, blobBytes, got)
		assert.Equal(t, int32(0), otherHits.Load(), "other loopback server must receive zero requests")
		assert.Equal(t, int32(1), blobHits.Load(), "layer must come from registry blob endpoint")

		var sawFallbackWarn bool
		for _, e := range hook.Entries() {
			if e.Level == logrus.WarnLevel && strings.Contains(e.Message, "destination policy denied descriptor URL") {
				sawFallbackWarn = true
			}
		}
		assert.True(t, sawFallbackWarn, "expected fallback warning for denied descriptor URL")
	})

	t.Run("fetch from hostname resolving to loopback denies layer URL on same hostname different port and subsequent loopback URL", func(t *testing.T) {
		ips, err := net.LookupIP("ip6-localhost")
		if err != nil || len(ips) == 0 {
			t.Skip("ip6-localhost does not resolve in this environment")
		}
		var hasLoopback bool
		for _, ip := range ips {
			if ip.IsLoopback() {
				hasLoopback = true
				break
			}
		}
		if !hasLoopback {
			t.Skip("ip6-localhost does not resolve to loopback in this environment")
		}

		var (
			portBHits atomic.Int32
			portCHits atomic.Int32
			blobHits  atomic.Int32
		)

		lnReg, err := net.Listen("tcp6", "[::1]:0")
		require.NoError(t, err)
		regSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/repo/blobs/"+blobDgst.String() {
				blobHits.Add(1)
				w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(blobBytes)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		regSrv.Listener = lnReg
		regSrv.StartTLS()
		t.Cleanup(regSrv.Close)
		_, regPort, err := net.SplitHostPort(lnReg.Addr().String())
		require.NoError(t, err)
		regHost := "ip6-localhost:" + regPort

		lnB, err := net.Listen("tcp6", "[::1]:0")
		require.NoError(t, err)
		srvB := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			portBHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("from-port-b"))
		}))
		srvB.Listener = lnB
		srvB.StartTLS()
		t.Cleanup(srvB.Close)
		_, portB, err := net.SplitHostPort(lnB.Addr().String())
		require.NoError(t, err)

		srvC := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			portCHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("from-port-c"))
		}))
		t.Cleanup(srvC.Close)

		// httptest's generated certificate does not cover ip6-localhost.
		regTr := regSrv.Client().Transport.(*http.Transport).Clone()
		regTr.TLSClientConfig.InsecureSkipVerify = true
		screener := netpolicy.NewScreener(true)
		regST, err := screener.WrapTransport(regTr, "https", regHost, nil)
		require.NoError(t, err)
		regClient := &http.Client{}
		require.NoError(t, regST.Attach(regClient, nil))

		descClient, err := netpolicy.DescriptorURLClient(true)
		require.NoError(t, err)

		r := NewResolver(ResolverOptions{
			Hosts: func(string) ([]RegistryHost, error) {
				return []RegistryHost{{
					Client:       regClient,
					Host:         regHost,
					Scheme:       "https",
					Path:         "/v2",
					Capabilities: HostCapabilityPull | HostCapabilityResolve,
				}}, nil
			},
			DescriptorURLClient: descClient,
		})

		ctx, hook := netpolicytest.NewCapturedLogContext()
		// Registry has not been contacted yet; first requests are the two layer URLs.
		f, err := r.Fetcher(ctx, regHost+"/repo:latest")
		require.NoError(t, err)

		got, err := readAllFetch(ctx, f, ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageLayer,
			Digest:    blobDgst,
			Size:      int64(len(blobBytes)),
			URLs: []string{
				"https://ip6-localhost:" + portB + "/x",
				srvC.URL + "/x",
			},
		})
		require.NoError(t, err)
		assert.Equal(t, blobBytes, got)
		assert.Equal(t, int32(0), portBHits.Load(), "layer URL on same hostname different port must be denied")
		assert.Equal(t, int32(0), portCHits.Load(), "subsequent loopback layer URL must be denied")
		assert.Equal(t, int32(1), blobHits.Load(), "layer must come from registry blob endpoint")

		var deniedWarns int
		for _, e := range hook.Entries() {
			if e.Level == logrus.WarnLevel && strings.Contains(e.Message, "destination policy denied descriptor URL") {
				deniedWarns++
			}
		}
		assert.Equal(t, 2, deniedWarns, "expected both layer URLs to be denied by destination policy")
	})
}

func TestResolverDescriptorURLClientOption(t *testing.T) {
	blobBytes := []byte("registry-fallback-blob")
	blobDgst := digest.FromBytes(blobBytes)
	missingDgst := digest.FromString("missing-blob")

	var forbiddenHits atomic.Int32
	forbiddenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forbiddenHits.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len("forbidden")))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("forbidden"))
	}))
	t.Cleanup(forbiddenSrv.Close)

	regSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/repo/blobs/"+blobDgst.String() {
			w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(blobBytes)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(regSrv.Close)
	regHost := strings.TrimPrefix(regSrv.URL, "https://")

	var (
		denialCount atomic.Int32
		lastExtErr  atomic.Pointer[error]
	)
	extPolicy, err := callscreen.New(
		callscreen.OnDenial(func(context.Context, *callscreen.Denial) {
			denialCount.Add(1)
		}),
	)
	require.NoError(t, err)
	screenedRT, err := extPolicy.Wrap(&http.Transport{})
	require.NoError(t, err)
	if ci, ok := screenedRT.(interface{ CloseIdleConnections() }); ok {
		t.Cleanup(ci.CloseIdleConnections)
	}
	extClient := &http.Client{
		Transport: customRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			resp, err := screenedRT.RoundTrip(req)
			if err != nil {
				lastExtErr.Store(&err)
			}
			return resp, err
		}),
	}

	r := NewResolver(ResolverOptions{
		Hosts: func(string) ([]RegistryHost, error) {
			return []RegistryHost{{
				Client:       regSrv.Client(),
				Host:         regHost,
				Scheme:       "https",
				Path:         "/v2",
				Capabilities: HostCapabilityPull | HostCapabilityResolve,
			}}, nil
		},
		DescriptorURLClient: extClient,
	})

	f, err := r.Fetcher(context.Background(), regHost+"/repo:latest")
	require.NoError(t, err)

	got, err := readAllFetch(context.Background(), f, ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    blobDgst,
		Size:      int64(len(blobBytes)),
		URLs:      []string{forbiddenSrv.URL + "/layer"},
	})
	require.NoError(t, err)
	assert.Equal(t, blobBytes, got)
	assert.Equal(t, int32(0), forbiddenHits.Load(), "forbidden off-origin server must not receive requests")
	assert.Equal(t, int32(1), denialCount.Load(), "DescriptorURLClient policy must observe denial")
	errPtr := lastExtErr.Load()
	require.NotNil(t, errPtr)
	assert.ErrorIs(t, *errPtr, callscreen.ErrDenied)

	_, err = readAllFetch(context.Background(), f, ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    missingDgst,
		Size:      int64(len(blobBytes)),
		URLs:      []string{forbiddenSrv.URL + "/layer"},
	})
	assert.ErrorIs(t, err, errdefs.ErrNotFound)
	assert.Equal(t, int32(0), forbiddenHits.Load())
}

func TestFetcherDescriptorURLBehavior(t *testing.T) {
	payload := []byte("layer-payload")
	dgst := digest.FromBytes(payload)

	t.Run("same-origin uses RegistryHost.Client, keeps escaped path and resolver auth, omits RegistryHost.Header", func(t *testing.T) {
		var (
			usedHostClient atomic.Bool
			seenRawPath    atomic.Pointer[string]
			seenQuery      atomic.Pointer[string]
			seenAuth       atomic.Pointer[string]
			seenHostHdr    atomic.Pointer[string]
		)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rp := r.URL.EscapedPath()
			q := r.URL.RawQuery
			auth := r.Header.Get("Authorization")
			hdr := r.Header.Get("X-Host-Hdr")
			seenRawPath.Store(&rp)
			seenQuery.Store(&q)
			seenAuth.Store(&auth)
			seenHostHdr.Store(&hdr)
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		t.Cleanup(srv.Close)
		srvHost := strings.TrimPrefix(srv.URL, "https://")
		baseRT := srv.Client().Transport

		hostClient := &http.Client{
			Transport: customRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				usedHostClient.Store(true)
				return baseRT.RoundTrip(req)
			}),
		}

		r := NewResolver(ResolverOptions{
			Headers: http.Header{"Authorization": {"Bearer resolver-level"}},
			Hosts: func(string) ([]RegistryHost, error) {
				return []RegistryHost{{
					Client:       hostClient,
					Host:         srvHost,
					Scheme:       "https",
					Path:         "/v2",
					Capabilities: HostCapabilityPull,
					Header:       http.Header{"X-Host-Hdr": {"1"}},
				}}, nil
			},
		})
		f, err := r.Fetcher(context.Background(), srvHost+"/repo:latest")
		require.NoError(t, err)

		got, err := readAllFetch(context.Background(), f, ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageLayer,
			Digest:    dgst,
			Size:      int64(len(payload)),
			URLs:      []string{srv.URL + "/ext/blob%2Fone?sig=a%2Fb"},
		})
		require.NoError(t, err)
		assert.Equal(t, payload, got)
		assert.True(t, usedHostClient.Load())
		assert.Equal(t, "/ext/blob%2Fone", *seenRawPath.Load())
		assert.Equal(t, "sig=a%2Fb", *seenQuery.Load())
		assert.Equal(t, "Bearer resolver-level", *seenAuth.Load())
		assert.Empty(t, *seenHostHdr.Load())
	})

	t.Run("mirror origin when screening is off keeps resolver auth and omits RegistryHost.Header", func(t *testing.T) {
		var (
			usedMirrorClient atomic.Bool
			seenAuth         atomic.Pointer[string]
			seenHostHdr      atomic.Pointer[string]
		)
		mirrorSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			hdr := r.Header.Get("X-Host-Hdr")
			seenAuth.Store(&auth)
			seenHostHdr.Store(&hdr)
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		t.Cleanup(mirrorSrv.Close)
		mirrorHost := strings.TrimPrefix(mirrorSrv.URL, "https://")
		mirrorRT := mirrorSrv.Client().Transport

		mirrorClient := &http.Client{
			Transport: customRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				usedMirrorClient.Store(true)
				return mirrorRT.RoundTrip(req)
			}),
		}

		r := NewResolver(ResolverOptions{
			Headers: http.Header{"Authorization": {"Bearer resolver-level"}},
			Hosts: func(string) ([]RegistryHost, error) {
				return []RegistryHost{
					{
						Client:       mirrorClient,
						Host:         mirrorHost,
						Scheme:       "https",
						Path:         "/v2",
						Capabilities: HostCapabilityPull,
						Header:       http.Header{"X-Host-Hdr": {"1"}},
					},
					{
						Client:       mirrorSrv.Client(),
						Host:         "upstream.example.invalid",
						Scheme:       "https",
						Path:         "/v2",
						Capabilities: HostCapabilityPull,
					},
				}, nil
			},
		})
		f, err := r.Fetcher(context.Background(), "upstream.example.invalid/repo:latest")
		require.NoError(t, err)

		got, err := readAllFetch(context.Background(), f, ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageLayer,
			Digest:    dgst,
			Size:      int64(len(payload)),
			URLs:      []string{mirrorSrv.URL + "/ext/on-mirror"},
		})
		require.NoError(t, err)
		assert.Equal(t, payload, got)
		assert.True(t, usedMirrorClient.Load())
		assert.Equal(t, "Bearer resolver-level", *seenAuth.Load())
		assert.Empty(t, *seenHostHdr.Load())
	})

	t.Run("mirror origin with DescriptorURLClient set is treated as off-origin", func(t *testing.T) {
		var (
			usedExtClient atomic.Bool
			seenAuth      atomic.Pointer[string]
		)
		mirrorSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			seenAuth.Store(&auth)
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		t.Cleanup(mirrorSrv.Close)
		mirrorHost := strings.TrimPrefix(mirrorSrv.URL, "https://")
		mirrorRT := mirrorSrv.Client().Transport

		extClient := &http.Client{
			Transport: customRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				usedExtClient.Store(true)
				return mirrorRT.RoundTrip(req)
			}),
		}

		r := NewResolver(ResolverOptions{
			Headers:             http.Header{"Authorization": {"Bearer resolver-level"}},
			DescriptorURLClient: extClient,
			Hosts: func(string) ([]RegistryHost, error) {
				return []RegistryHost{
					{
						Client:       mirrorSrv.Client(),
						Host:         mirrorHost,
						Scheme:       "https",
						Path:         "/v2",
						Capabilities: HostCapabilityPull,
					},
					{
						Client:       mirrorSrv.Client(),
						Host:         "upstream.example.invalid",
						Scheme:       "https",
						Path:         "/v2",
						Capabilities: HostCapabilityPull,
					},
				}, nil
			},
		})
		f, err := r.Fetcher(context.Background(), "upstream.example.invalid/repo:latest")
		require.NoError(t, err)

		got, err := readAllFetch(context.Background(), f, ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageLayer,
			Digest:    dgst,
			Size:      int64(len(payload)),
			URLs:      []string{mirrorSrv.URL + "/ext/on-mirror"},
		})
		require.NoError(t, err)
		assert.Equal(t, payload, got)
		assert.True(t, usedExtClient.Load())
		assert.Empty(t, *seenAuth.Load())
	})

	t.Run("default port mismatch between ref and host is same-origin in both directions", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			refHost string
			regHost string
			descURL string
		}{
			{
				name:    "ref implicit port, host explicit 443",
				refHost: "example.test",
				regHost: "example.test:443",
				descURL: "https://example.test/ext/d",
			},
			{
				name:    "ref explicit 443, host implicit port",
				refHost: "example.test:443",
				regHost: "example.test",
				descURL: "https://example.test:443/ext/d",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var (
					usedHostClient atomic.Bool
					seenAuth       atomic.Pointer[string]
				)
				hostClient := &http.Client{
					Transport: customRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
						usedHostClient.Store(true)
						auth := req.Header.Get("Authorization")
						seenAuth.Store(&auth)
						return &http.Response{
							StatusCode:    http.StatusOK,
							ContentLength: int64(len(payload)),
							Header:        make(http.Header),
							Body:          io.NopCloser(bytes.NewReader(payload)),
							Request:       req,
						}, nil
					}),
				}
				r := NewResolver(ResolverOptions{
					Headers: http.Header{"Authorization": {"Bearer resolver-level"}},
					Hosts: func(string) ([]RegistryHost, error) {
						return []RegistryHost{{
							Client:       hostClient,
							Host:         tc.regHost,
							Scheme:       "https",
							Path:         "/v2",
							Capabilities: HostCapabilityPull,
						}}, nil
					},
				})
				f, err := r.Fetcher(context.Background(), tc.refHost+"/repo:latest")
				require.NoError(t, err)

				got, err := readAllFetch(context.Background(), f, ocispec.Descriptor{
					MediaType: ocispec.MediaTypeImageLayer,
					Digest:    dgst,
					Size:      int64(len(payload)),
					URLs:      []string{tc.descURL},
				})
				require.NoError(t, err)
				assert.Equal(t, payload, got)
				assert.True(t, usedHostClient.Load())
				assert.Equal(t, "Bearer resolver-level", *seenAuth.Load())
			})
		}
	})

	t.Run("request log field is sanitized in unscreened mode", func(t *testing.T) {
		ctx, hook := netpolicytest.NewCapturedLogContext()
		extClient := &http.Client{
			Transport: customRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: int64(len(payload)),
					Header:        make(http.Header),
					Body:          io.NopCloser(bytes.NewReader(payload)),
					Request:       req,
				}, nil
			}),
		}
		r := NewResolver(ResolverOptions{
			DescriptorURLClient: extClient,
			Hosts: func(string) ([]RegistryHost, error) {
				return []RegistryHost{{
					Host:         "registry.example.invalid",
					Scheme:       "https",
					Path:         "/v2",
					Capabilities: HostCapabilityPull,
				}}, nil
			},
		})
		f, err := r.Fetcher(ctx, "registry.example.invalid/repo:latest")
		require.NoError(t, err)

		got, err := readAllFetch(ctx, f, ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageLayer,
			Digest:    dgst,
			Size:      int64(len(payload)),
			URLs:      []string{"https://user:pw@cdn.test/ext/x?token=secret#frag"},
		})
		require.NoError(t, err)
		assert.Equal(t, payload, got)

		var sawSanitized bool
		for _, e := range hook.Entries() {
			if e.Message == "following url in descriptor" {
				if u, ok := e.Data["url"].(string); ok && u == "https://cdn.test/ext/x?token=%5BREDACTED%5D" {
					sawSanitized = true
				}
			}
		}
		assert.True(t, sawSanitized, "expected sanitized request url log field")
	})
}

func readAllFetch(ctx context.Context, f interface {
	Fetch(context.Context, ocispec.Descriptor) (io.ReadCloser, error)
}, desc ocispec.Descriptor) ([]byte, error) {
	rc, err := f.Fetch(ctx, desc)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

type customRoundTripperFunc func(*http.Request) (*http.Response, error)

func (f customRoundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestDestinationPolicyEnforcedDenialWarningAndErrorText(t *testing.T) {
	blobBytes := []byte("upstream-blob-payload")
	blobDgst := digest.FromBytes(blobBytes)

	var plainHits atomic.Int32
	plainStore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(blobBytes)
	}))
	t.Cleanup(plainStore.Close)

	mirrorSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plainStore.URL+"/blobs/"+blobDgst.String(), http.StatusFound)
	}))
	t.Cleanup(mirrorSrv.Close)
	mirrorHost := strings.TrimPrefix(mirrorSrv.URL, "https://")

	upstreamSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/repo/blobs/"+blobDgst.String() {
			w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(blobBytes)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(upstreamSrv.Close)
	upstreamHost := strings.TrimPrefix(upstreamSrv.URL, "https://")

	screener := netpolicy.NewScreener(true)
	mirrorClient := &http.Client{}
	mirrorST, err := screener.WrapTransport(mirrorSrv.Client().Transport.(*http.Transport).Clone(), "https", mirrorHost, nil)
	require.NoError(t, err)
	require.NoError(t, mirrorST.Attach(mirrorClient, nil))

	upstreamClient := &http.Client{}
	upstreamST, err := screener.WrapTransport(upstreamSrv.Client().Transport.(*http.Transport).Clone(), "https", upstreamHost, nil)
	require.NoError(t, err)
	require.NoError(t, upstreamST.Attach(upstreamClient, nil))

	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    blobDgst,
		Size:      int64(len(blobBytes)),
	}

	t.Run("denied mirror redirect logs warning and falls back to upstream", func(t *testing.T) {
		plainHits.Store(0)
		ctx, hook := netpolicytest.NewCapturedLogContext()

		r := NewResolver(ResolverOptions{
			Hosts: func(string) ([]RegistryHost, error) {
				return []RegistryHost{
					{
						Client:       mirrorClient,
						Host:         mirrorHost,
						Scheme:       "https",
						Path:         "/v2",
						Capabilities: HostCapabilityPull | HostCapabilityResolve,
					},
					{
						Client:       upstreamClient,
						Host:         upstreamHost,
						Scheme:       "https",
						Path:         "/v2",
						Capabilities: HostCapabilityPull | HostCapabilityResolve,
					},
				}, nil
			},
		})

		f, err := r.Fetcher(ctx, upstreamHost+"/repo:latest")
		require.NoError(t, err)
		got, err := readAllFetch(ctx, f, desc)
		require.NoError(t, err)
		assert.Equal(t, blobBytes, got)
		assert.Equal(t, int32(0), plainHits.Load())

		var sawWarn bool
		for _, e := range hook.Entries() {
			if e.Level == logrus.WarnLevel && e.Data["reason"] == callscreen.ReasonScheme.String() && strings.Contains(e.Message, "destination policy") {
				sawWarn = true
			}
		}
		assert.True(t, sawWarn, "expected warning log for enforced mirror denial")
	})

	t.Run("enforced denial error without fallback mentions destination policy and omits config and flag names", func(t *testing.T) {
		plainHits.Store(0)
		ctx, _ := netpolicytest.NewCapturedLogContext()

		r := NewResolver(ResolverOptions{
			Hosts: func(string) ([]RegistryHost, error) {
				return []RegistryHost{
					{
						Client:       mirrorClient,
						Host:         mirrorHost,
						Scheme:       "https",
						Path:         "/v2",
						Capabilities: HostCapabilityPull | HostCapabilityResolve,
					},
				}, nil
			},
		})

		f, err := r.Fetcher(ctx, mirrorHost+"/repo:latest")
		require.NoError(t, err)
		_, err = readAllFetch(ctx, f, desc)
		require.Error(t, err)
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
		assert.Contains(t, err.Error(), "destination policy")
		assert.NotContains(t, err.Error(), "enforce_destination_policy")
		assert.NotContains(t, err.Error(), "disable-destination-policy")
		assert.Equal(t, int32(0), plainHits.Load())
	})
}
