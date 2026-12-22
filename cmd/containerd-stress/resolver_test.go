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

package main

import (
	"context"
	"io"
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewScreenedResolver(t *testing.T) {
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		t.Setenv(k, "")
	}

	t.Run("screens host redirects", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		}))
		t.Cleanup(srv.Close)

		resolver, err := newScreenedResolver(context.Background())
		require.NoError(t, err)

		host := strings.TrimPrefix(srv.URL, "http://")
		_, _, err = resolver.Resolve(context.Background(), host+"/repo:latest")
		require.Error(t, err)
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.ErrorIs(t, err, errdefs.ErrFailedPrecondition)
		var denial *callscreen.Denial
		require.ErrorAs(t, err, &denial)
		assert.Equal(t, callscreen.ReasonClass, denial.Reason)
	})

	t.Run("screens off-origin Descriptor.URLs and falls back to registry blob", func(t *testing.T) {
		blobBytes := []byte("stress-blob")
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

		resolver, err := newScreenedResolver(context.Background())
		require.NoError(t, err)

		host := strings.TrimPrefix(regSrv.URL, "http://")
		fetcher, err := resolver.Fetcher(context.Background(), host+"/repo:latest")
		require.NoError(t, err)

		rc, err := fetcher.Fetch(context.Background(), ocispec.Descriptor{
			Digest: blobDgst,
			Size:   int64(len(blobBytes)),
			URLs:   []string{offOriginSrv.URL + "/layer"},
		})
		require.NoError(t, err)
		got, err := io.ReadAll(rc)
		require.NoError(t, rc.Close())
		require.NoError(t, err)
		assert.Equal(t, blobBytes, got)
		assert.Equal(t, int32(0), offOriginHits.Load())
		assert.Equal(t, int32(1), registryBlobHits.Load())
	})
}
