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
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDoBearerAuthConcurrentNoRace(t *testing.T) {
	var tokenRequests atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenRequests.Add(1)
		time.Sleep(15 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok1","expires_in":300}`))
	}))
	defer tokenSrv.Close()

	a := NewDockerAuthorizer(WithAuthClient(tokenSrv.Client()))
	ctx := context.Background()

	req, err := http.NewRequest(http.MethodGet, "https://registry.example.com/v2/", nil)
	require.NoError(t, err)

	challengeResp := &http.Response{
		StatusCode: http.StatusUnauthorized,
		Header: http.Header{
			"Www-Authenticate": []string{
				fmt.Sprintf(`Bearer realm="%s/token",service="registry.example.com",scope="repository:library/alpine:pull"`, tokenSrv.URL),
			},
		},
		Request: req,
	}
	require.NoError(t, a.AddResponses(ctx, []*http.Response{challengeResp}))

	const workers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r, err := http.NewRequest(http.MethodGet, "https://registry.example.com/v2/library/alpine/manifests/latest", nil)
			if !assert.NoError(t, err) {
				return
			}
			if !assert.NoError(t, a.Authorize(ctx, r)) {
				return
			}
			assert.Equal(t, "Bearer tok1", r.Header.Get("Authorization"))
		}()
	}
	close(start)
	wg.Wait()

	// Follow-up authorization should reuse the cached non-expired token cleanly.
	r2, err := http.NewRequest(http.MethodGet, "https://registry.example.com/v2/library/alpine/manifests/latest", nil)
	require.NoError(t, err)
	require.NoError(t, a.Authorize(ctx, r2))
	assert.Equal(t, "Bearer tok1", r2.Header.Get("Authorization"))
	assert.EqualValues(t, 1, tokenRequests.Load())
}

func TestDoBearerAuthDoesNotCacheErrors(t *testing.T) {
	var attempts atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("temporary failure"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"recovered","expires_in":300}`))
	}))
	defer tokenSrv.Close()

	a := NewDockerAuthorizer(WithAuthClient(tokenSrv.Client()))
	ctx := context.Background()

	req, err := http.NewRequest(http.MethodGet, "https://registry.example.com/v2/", nil)
	require.NoError(t, err)

	challengeResp := &http.Response{
		StatusCode: http.StatusUnauthorized,
		Header: http.Header{
			"Www-Authenticate": []string{
				fmt.Sprintf(`Bearer realm="%s/token",service="registry.example.com",scope="repository:library/alpine:pull"`, tokenSrv.URL),
			},
		},
		Request: req,
	}
	require.NoError(t, a.AddResponses(ctx, []*http.Response{challengeResp}))

	r1, err := http.NewRequest(http.MethodGet, "https://registry.example.com/v2/library/alpine/manifests/latest", nil)
	require.NoError(t, err)
	require.Error(t, a.Authorize(ctx, r1))

	r2, err := http.NewRequest(http.MethodGet, "https://registry.example.com/v2/library/alpine/manifests/latest", nil)
	require.NoError(t, err)
	require.NoError(t, a.Authorize(ctx, r2))
	assert.Equal(t, "Bearer recovered", r2.Header.Get("Authorization"))
	assert.EqualValues(t, 2, attempts.Load())
}
