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

package commands

import (
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/containerd/callscreen"
	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/containerd/v2/internal/netpolicy/netpolicytest"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
)

func TestMain(m *testing.M) {
	netpolicytest.MainWithoutProxy(m)
}

func TestGetResolverDestinationPolicy(t *testing.T) {
	manifestBytes := []byte(`{"schemaVersion":2}`)
	manifestDgst := digest.FromBytes(manifestBytes)

	t.Run("default screens destination redirects", func(t *testing.T) {
		plainTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", manifestDgst.String())
			w.Header().Set("Content-Length", strconv.Itoa(len(manifestBytes)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(manifestBytes)
		}))
		t.Cleanup(plainTarget.Close)

		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plainTarget.URL+"/redirect-manifest", http.StatusFound)
		}))
		t.Cleanup(tlsSrv.Close)

		caPath := writeTLSCACert(t, tlsSrv)
		hostsDir := writeHostsDir(t, "example.invalid", tlsSrv.URL)
		resolver, err := getResolverFromFlags(t, context.Background(), "--hosts-dir", hostsDir, "--tlscacert", caPath)
		require.NoError(t, err)

		_, _, err = resolver.Resolve(context.Background(), "example.invalid/repo:latest")
		require.Error(t, err)
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
		var denial *callscreen.Denial
		require.ErrorAs(t, err, &denial)
		assert.Equal(t, callscreen.ReasonScheme, denial.Reason)

		linkLocalRedirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		}))
		t.Cleanup(linkLocalRedirectSrv.Close)

		plainResolver, err := getResolverFromFlags(t, context.Background(), "--plain-http")
		require.NoError(t, err)
		linkLocalHost := strings.TrimPrefix(linkLocalRedirectSrv.URL, "http://")
		_, _, err = plainResolver.Resolve(context.Background(), linkLocalHost+"/repo:latest")
		require.Error(t, err)
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
		denial = nil
		require.ErrorAs(t, err, &denial)
		assert.Equal(t, callscreen.ReasonClass, denial.Reason)
	})

	t.Run("disable-local-destination-policy allows unscreened redirect", func(t *testing.T) {
		plainTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirect-manifest" {
				w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
				w.Header().Set("Docker-Content-Digest", manifestDgst.String())
				w.Header().Set("Content-Length", strconv.Itoa(len(manifestBytes)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(manifestBytes)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(plainTarget.Close)

		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plainTarget.URL+"/redirect-manifest", http.StatusFound)
		}))
		t.Cleanup(tlsSrv.Close)

		caPath := writeTLSCACert(t, tlsSrv)
		hostsDir := writeHostsDir(t, "example.invalid", tlsSrv.URL)
		resolver, err := getResolverFromFlags(t, context.Background(), "--hosts-dir", hostsDir, "--tlscacert", caPath, "--disable-local-destination-policy")
		require.NoError(t, err)

		_, desc, err := resolver.Resolve(context.Background(), "example.invalid/repo:latest")
		require.NoError(t, err)
		assert.Equal(t, manifestDgst, desc.Digest)
	})

	t.Run("screens off-origin Descriptor.URLs and falls back to registry blob", func(t *testing.T) {
		blobBytes := []byte("layer-from-registry")
		blobDgst := digest.FromBytes(blobBytes)

		var offOriginHits, registryBlobHits atomic.Int32
		offOriginSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			offOriginHits.Add(1)
			w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(blobBytes)
		}))
		t.Cleanup(offOriginSrv.Close)

		regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/repo/blobs/"+blobDgst.String() {
				registryBlobHits.Add(1)
				w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(blobBytes)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(regSrv.Close)

		regHost := strings.TrimPrefix(regSrv.URL, "http://")
		ref := regHost + "/repo:latest"
		desc := ocispec.Descriptor{
			Digest: blobDgst,
			Size:   int64(len(blobBytes)),
			URLs:   []string{offOriginSrv.URL + "/layer"},
		}

		// By default, DescriptorURLClient blocks the off-origin URL and the fetcher falls back to the registry blob.
		resolver, err := getResolverFromFlags(t, context.Background(), "--plain-http")
		require.NoError(t, err)
		fetcher, err := resolver.Fetcher(context.Background(), ref)
		require.NoError(t, err)
		rc, err := fetcher.Fetch(context.Background(), desc)
		require.NoError(t, err)
		got, err := io.ReadAll(rc)
		require.NoError(t, rc.Close())
		require.NoError(t, err)
		assert.Equal(t, blobBytes, got)
		assert.Equal(t, int32(0), offOriginHits.Load(), "off-origin layer URL must not be contacted when screening is enabled")
		assert.Equal(t, int32(1), registryBlobHits.Load())

		// With --disable-local-destination-policy, the fetcher requests the off-origin URL directly.
		offOriginHits.Store(0)
		registryBlobHits.Store(0)
		unscreened, err := getResolverFromFlags(t, context.Background(), "--plain-http", "--disable-local-destination-policy")
		require.NoError(t, err)
		fetcher, err = unscreened.Fetcher(context.Background(), ref)
		require.NoError(t, err)
		rc, err = fetcher.Fetch(context.Background(), desc)
		require.NoError(t, err)
		_, err = io.ReadAll(rc)
		require.NoError(t, rc.Close())
		require.NoError(t, err)
		assert.Equal(t, int32(1), offOriginHits.Load())
		assert.Equal(t, int32(0), registryBlobHits.Load())
	})

	t.Run("one policy per registry host isolates mirror from upstream", func(t *testing.T) {
		blobBytes := []byte("mirror-blob")
		blobDgst := digest.FromBytes(blobBytes)

		var plainTargetHits, mirrorHits atomic.Int32
		plainTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			plainTargetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(plainTarget.Close)

		// A plain-HTTP mirror serves blobs (capabilities = ["pull"]).
		mirrorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mirrorHits.Add(1)
			if r.URL.Path == "/v2/repo/blobs/"+blobDgst.String() {
				w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(blobBytes)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(mirrorSrv.Close)

		upstreamSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plainTarget.URL+"/downgrade", http.StatusFound)
		}))
		t.Cleanup(upstreamSrv.Close)

		caPath := writeTLSCACert(t, upstreamSrv)
		hostsDir := t.TempDir()
		hostDir := filepath.Join(hostsDir, "example.invalid")
		require.NoError(t, os.MkdirAll(hostDir, 0o755))
		hostsTOML := fmt.Sprintf("server = %q\n\n[host.%q]\n  capabilities = [\"pull\"]\n",
			upstreamSrv.URL, mirrorSrv.URL)
		require.NoError(t, os.WriteFile(filepath.Join(hostDir, "hosts.toml"), []byte(hostsTOML), 0o600))

		resolver, err := getResolverFromFlags(t, context.Background(), "--hosts-dir", hostsDir, "--tlscacert", caPath)
		require.NoError(t, err)

		// Fetch from the plain-HTTP mirror first so its policy is active before resolving upstream.
		fetcher, err := resolver.Fetcher(context.Background(), "example.invalid/repo:latest")
		require.NoError(t, err)
		rc, err := fetcher.Fetch(context.Background(), ocispec.Descriptor{
			Digest: blobDgst,
			Size:   int64(len(blobBytes)),
		})
		require.NoError(t, err)
		got, err := io.ReadAll(rc)
		require.NoError(t, rc.Close())
		require.NoError(t, err)
		assert.Equal(t, blobBytes, got)
		assert.Equal(t, int32(1), mirrorHits.Load())

		// Upstream keeps an HTTPS-only policy. Its policy denies the plain-HTTP redirect.
		_, _, err = resolver.Resolve(context.Background(), "example.invalid/repo:latest")
		require.Error(t, err)
		assert.Equal(t, int32(0), plainTargetHits.Load())
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
		assert.Contains(t, err.Error(), "destination policy:")
		var denial *callscreen.Denial
		require.ErrorAs(t, err, &denial)
		assert.Equal(t, callscreen.ReasonScheme, denial.Reason)
	})
}

func getResolverFromFlags(t *testing.T, ctx context.Context, args ...string) (remotes.Resolver, error) {
	t.Helper()

	var resolver remotes.Resolver
	app := &cli.App{
		Name:  "test",
		Flags: cloneFlags(RegistryFlags),
		Action: func(cliContext *cli.Context) error {
			var err error
			resolver, err = GetResolver(cliContext.Context, cliContext)
			return err
		},
	}
	err := app.RunContext(ctx, append([]string{"test"}, args...))
	return resolver, err
}

func cloneFlags(flags []cli.Flag) []cli.Flag {
	cloned := make([]cli.Flag, len(flags))
	for i, f := range flags {
		switch fl := f.(type) {
		case *cli.BoolFlag:
			cp := *fl
			cloned[i] = &cp
		case *cli.StringFlag:
			cp := *fl
			cloned[i] = &cp
		case *cli.StringSliceFlag:
			cp := *fl
			cloned[i] = &cp
		default:
			cloned[i] = f
		}
	}
	return cloned
}

func writeTLSCACert(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	cert := srv.Certificate()
	require.NotNil(t, cert)
	caPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: cert.Raw,
	})
	caPath := filepath.Join(t.TempDir(), fmt.Sprintf("ca-%p.pem", srv))
	require.NoError(t, os.WriteFile(caPath, caPEM, 0o600))
	return caPath
}

func writeHostsDir(t *testing.T, namespace, serverURL string) string {
	t.Helper()
	hostsDir := t.TempDir()
	nsDir := filepath.Join(hostsDir, namespace)
	require.NoError(t, os.MkdirAll(nsDir, 0o755))
	tomlContent := fmt.Sprintf("server = %q\n", serverURL)
	require.NoError(t, os.WriteFile(filepath.Join(nsDir, "hosts.toml"), []byte(tomlContent), 0o600))
	return hostsDir
}
