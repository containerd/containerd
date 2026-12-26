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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containerd/containerd/v2/core/remotes/docker/auth"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolverBearerTokenCache(t *testing.T) {
	const manifest = `{"schemaVersion":2}`
	var tokens, challenges, generation, bareStatus atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gen := generation.Load()
		token := fmt.Sprintf("test-token-%d", gen)
		if strings.HasPrefix(r.URL.Path, "/tokens/") {
			tokens.Add(1)
			fmt.Fprintf(w, `{"token":%q,"access_token":%q,"expires_in":3600}`, token, token)
			return
		}
		_, repo, _ := strings.Cut(r.URL.Path, "/v2/")
		repo, _, _ = strings.Cut(repo, "/manifests/")
		if authorization := r.Header.Get("Authorization"); authorization != "Bearer "+token {
			if status := bareStatus.Load(); status != 0 && authorization != "" {
				w.WriteHeader(int(status))
				return
			}
			challenges.Add(1)
			scope := "repository:" + repo + ":pull"
			if repo == "extra" {
				scope += " repository:other:pull"
			}
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="http://%s/tokens/%d",service="registry-%d",scope=%q`, r.Host, gen, gen, scope))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Docker-Content-Digest", digest.FromString(manifest).String())
		w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
		if r.Method == http.MethodGet {
			io.WriteString(w, manifest)
		}
	}))
	defer s.Close()
	u, err := url.Parse(s.URL)
	require.NoError(t, err)
	cache := NewAuthCache()

	type pullCase struct {
		name           string
		cache          *AuthCache
		pin            bool
		namespace      string
		repo           string
		secret         string
		configID       [32]byte
		headers        http.Header
		wantTokens     int32
		wantChallenges int32
		wantLookups    int
	}
	pull := func(tc pullCase) {
		t.Helper()
		oldTokens, oldChallenges := tokens.Load(), challenges.Load()
		lookups := 0
		resolver := NewResolver(ResolverOptions{CacheHosts: tc.pin, Headers: tc.headers, Hosts: func(host string) ([]RegistryHost, error) {
			lookups++
			rh := RegistryHost{Scheme: u.Scheme, Host: u.Host, Path: "/v2", Capabilities: HostCapabilityResolve | HostCapabilityPull}
			transport := DefaultHTTPTransport(nil)
			client := &http.Client{Transport: transport}
			opts := []AuthorizerOpt{WithAuthClient(client)}
			if tc.secret != "" {
				opts = append(opts, WithAuthCreds(func(string) (string, string, error) { return "test-user", tc.secret, nil }))
			}
			if tc.cache != nil {
				pooled, opt := tc.cache.ForHost(host, rh, tc.configID, tc.headers, transport)
				client.Transport = pooled
				opts = append(opts, opt)
			}
			rh.Client, rh.Authorizer = client, NewDockerAuthorizer(opts...)
			return []RegistryHost{rh}, nil
		}})
		ref := tc.namespace + "/" + tc.repo + ":latest"
		resolved, desc, err := resolver.Resolve(t.Context(), ref)
		require.NoError(t, err)
		fetcher, err := resolver.Fetcher(t.Context(), resolved)
		require.NoError(t, err)
		rc, err := fetcher.Fetch(t.Context(), desc)
		require.NoError(t, err)
		defer rc.Close()
		body, err := io.ReadAll(rc)
		require.NoError(t, err)
		assert.Equal(t, manifest, string(body))
		assert.Equal(t, tc.wantTokens, tokens.Load()-oldTokens, "%s: token requests", tc.name)
		assert.Equal(t, tc.wantChallenges, challenges.Load()-oldChallenges, "%s: registry challenges", tc.name)
		assert.Equal(t, tc.wantLookups, lookups, "%s: host lookups", tc.name)
	}

	pull(pullCase{name: "no cache", namespace: "registry.example", repo: "test", wantTokens: 2, wantChallenges: 2, wantLookups: 2})
	pull(pullCase{name: "pinned hosts", pin: true, namespace: "registry.example", repo: "test", wantTokens: 1, wantChallenges: 1, wantLookups: 1})
	pull(pullCase{name: "cold cache", cache: cache, pin: true, namespace: "registry.example", repo: "test", wantTokens: 1, wantChallenges: 1, wantLookups: 1})
	pull(pullCase{name: "warm cache", cache: cache, pin: true, namespace: "registry.example", repo: "test", wantLookups: 1})
	pull(pullCase{name: "new credentials", cache: cache, pin: true, namespace: "registry.example", repo: "test", secret: "first", wantTokens: 1, wantChallenges: 1, wantLookups: 1})
	pull(pullCase{name: "warm credentials", cache: cache, pin: true, namespace: "registry.example", repo: "test", secret: "first", wantLookups: 1})
	pull(pullCase{name: "rotated credentials", cache: cache, pin: true, namespace: "registry.example", repo: "test", secret: "rotated", wantTokens: 1, wantChallenges: 1, wantLookups: 1})
	pull(pullCase{name: "other repository", cache: cache, pin: true, namespace: "registry.example", repo: "another", wantTokens: 1, wantChallenges: 1, wantLookups: 1})
	pull(pullCase{name: "other namespace", cache: cache, pin: true, namespace: "second.example", repo: "test", wantTokens: 1, wantChallenges: 1, wantLookups: 1})
	pull(pullCase{name: "other config", cache: cache, pin: true, namespace: "registry.example", repo: "test", configID: [32]byte{1}, wantTokens: 1, wantChallenges: 1, wantLookups: 1})
	pull(pullCase{name: "other headers", cache: cache, pin: true, namespace: "registry.example", repo: "test", headers: http.Header{"X-Tenant": {"two"}}, wantTokens: 1, wantChallenges: 1, wantLookups: 1})
	pull(pullCase{name: "extra scope cold", cache: cache, pin: true, namespace: "registry.example", repo: "extra", wantTokens: 1, wantChallenges: 1, wantLookups: 1})
	pull(pullCase{name: "extra scope warm", cache: cache, pin: true, namespace: "registry.example", repo: "extra", wantChallenges: 1, wantLookups: 1})

	generation.Add(1)
	pull(pullCase{name: "rotated token", cache: cache, pin: true, namespace: "registry.example", repo: "test", wantTokens: 1, wantChallenges: 1, wantLookups: 1})
	pull(pullCase{name: "rotated token warm", cache: cache, pin: true, namespace: "registry.example", repo: "test", wantLookups: 1})
	for _, status := range []int32{http.StatusUnauthorized, http.StatusForbidden} {
		bareStatus.Store(status)
		generation.Add(1)
		pull(pullCase{name: fmt.Sprintf("bare %d", status), cache: cache, pin: true, namespace: "registry.example", repo: "test", wantTokens: 1, wantChallenges: 1, wantLookups: 1})
		pull(pullCase{name: fmt.Sprintf("bare %d warm", status), cache: cache, pin: true, namespace: "registry.example", repo: "test", wantLookups: 1})
	}
}

func TestAuthorizerKeepsScopedTokens(t *testing.T) {
	var tokens atomic.Int32
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"access_token":"token-%d","expires_in":3600}`, tokens.Add(1))
	}))
	defer issuer.Close()

	secret := "first"
	a := NewDockerAuthorizer(WithAuthCreds(func(string) (string, string, error) { return "user", secret, nil }))
	for _, tt := range []struct {
		repo, service, secret string
		wantToken, wantCalls  int32
	}{
		{"one", "registry", "first", 1, 1},
		{"two", "registry", "first", 2, 2},
		{"one", "registry", "first", 1, 2},
		{"two", "registry", "rotated", 3, 3},
		{"one", "registry", "rotated", 4, 4},
		{"one", "other", "rotated", 5, 5},
		{"one", "registry", "rotated", 6, 6},
	} {
		secret = tt.secret
		scope := "repository:" + tt.repo + ":pull,push"
		ctx := WithScope(t.Context(), scope)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://registry.example/v2/"+tt.repo+"/blobs/uploads/", nil)
		require.NoError(t, err)
		header := http.Header{"Www-Authenticate": {fmt.Sprintf(`Bearer realm=%q,service=%q,scope=%q`, issuer.URL, tt.service, scope)}}
		require.NoError(t, a.AddResponses(ctx, []*http.Response{{StatusCode: http.StatusUnauthorized, Request: req, Header: header}}))
		require.NoError(t, a.Authorize(ctx, req))
		assert.Equal(t, fmt.Sprintf("Bearer token-%d", tt.wantToken), req.Header.Get("Authorization"))
		assert.Equal(t, tt.wantCalls, tokens.Load())
	}
}

func TestAuthCacheOwnsTransport(t *testing.T) {
	cache := NewAuthCache()
	transport := DefaultHTTPTransport(nil)
	host := RegistryHost{Host: "registry.example", Scheme: "https"}
	first, _ := cache.ForHost("one.example", host, [32]byte{}, nil, transport)
	second, _ := cache.ForHost("two.example", host, [32]byte{}, nil, transport)
	again, _ := cache.ForHost("one.example", host, [32]byte{}, nil, transport)
	assert.NotSame(t, transport, first)
	assert.NotSame(t, transport, second)
	assert.NotSame(t, first, second)
	assert.Same(t, first, again)
}

func TestRegistryRedirectDropsAuth(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("Cookie2"))
		w.WriteHeader(http.StatusOK)
	}))
	defer cdn.Close()
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer test", r.Header.Get("Authorization"))
		http.Redirect(w, r, cdn.URL, http.StatusTemporaryRedirect)
	}))
	defer registry.Close()
	u, err := url.Parse(registry.URL)
	require.NoError(t, err)
	req := request{
		method: http.MethodGet,
		path:   "/v2/test/blobs/test",
		header: http.Header{"cookie2": {"test"}},
		host: RegistryHost{
			Host:   u.Host,
			Scheme: u.Scheme,
			Authorizer: &mockAuthorizer{authorize: func(_ context.Context, r *http.Request) error {
				r.Header.Set("Authorization", "Bearer test")
				return nil
			}},
		},
	}
	resp, err := req.doWithRetries(t.Context(), true, withErrorCheck)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, cdn.URL, resp.Request.URL.String())
}

func TestAuthorizerSharedRegistryPath(t *testing.T) {
	const origin = "https://registry.example"
	const base = "/registry/v2/"
	const manifest = base + "test/manifests/latest"
	cache := NewAuthCache()
	host := RegistryHost{Scheme: "https", Host: "registry.example", Path: base}
	_, opt := cache.ForHost(host.Host, host, [32]byte{}, nil, DefaultHTTPTransport(nil))
	client := &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"token":"test-token"}`)), Request: req}, nil
	})}
	ctx := WithScope(t.Context(), "repository:test:pull")
	header := http.Header{"Www-Authenticate": {`Bearer realm="https://registry.example/token",service="registry",scope="repository:test:pull"`}}

	a := NewDockerAuthorizer(opt, WithAuthClient(client))
	outside, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/content/test", nil)
	require.NoError(t, err)
	challenge := &http.Response{StatusCode: http.StatusUnauthorized, Request: outside, Header: header}
	require.NoError(t, a.AddResponses(ctx, []*http.Response{challenge}))
	inside, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+manifest, nil)
	require.NoError(t, err)
	require.NoError(t, a.Authorize(ctx, inside))
	used, ok := bearerTokenUsed(inside)
	require.True(t, ok)
	assert.False(t, used.cache.shared, "challenge outside the registry path must stay local")

	inside, err = http.NewRequestWithContext(ctx, http.MethodGet, origin+manifest, nil)
	require.NoError(t, err)
	challenge = &http.Response{StatusCode: http.StatusUnauthorized, Request: inside, Header: header}
	require.NoError(t, a.AddResponses(ctx, []*http.Response{challenge}))
	require.NoError(t, a.Authorize(ctx, inside))
	used, ok = bearerTokenUsed(inside)
	require.True(t, ok)
	require.True(t, used.cache.shared)
	used.cache.accept(used.key, used.result)

	a = NewDockerAuthorizer(opt, WithAuthClient(client))
	for _, tc := range []struct {
		path string
		want string
	}{
		{strings.TrimSuffix(base, "/"), "Bearer test-token"},
		{base, "Bearer test-token"},
		{manifest, "Bearer test-token"},
		{"/registry/v20/test", ""},
		{"/content/test", ""},
	} {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, origin+tc.path, nil)
		require.NoError(t, err)
		require.NoError(t, a.Authorize(ctx, req))
		assert.Equal(t, tc.want, req.Header.Get("Authorization"), tc.path)
	}
}

func TestRegistryRedirectSharedTokenPath(t *testing.T) {
	const start = "/registry/v2/test"
	const token = "Bearer test-token"
	for _, tc := range []struct {
		name, target, want string
		shared             bool
	}{
		{"same-path", "/registry/v2/content", token, true},
		{"outside-path", "/registry/v20/content", "", true},
		{"local-token", "/content/test", token, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authCalls := 0
			client := &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == start {
					assert.Equal(t, token, req.Header.Get("Authorization"))
					return &http.Response{StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": {tc.target}}, Body: http.NoBody, Request: req}, nil
				}
				assert.Equal(t, tc.target, req.URL.Path)
				assert.Equal(t, tc.want, req.Header.Get("Authorization"))
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
			})}
			r := request{
				method: http.MethodGet,
				path:   start,
				host: RegistryHost{
					Host: "registry.example", Scheme: "https", Path: "/registry/v2", Client: client,
					Authorizer: &mockAuthorizer{authorize: func(_ context.Context, req *http.Request) error {
						authCalls++
						bearerTokenUse{cache: &tokenCache{shared: tc.shared}, result: &authResult{token: token}}.set(req)
						return nil
					}},
				},
			}
			resp, err := r.do(t.Context())
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Equal(t, tc.target, resp.Request.URL.Path)
			assert.Equal(t, 1, authCalls)
		})
	}
}

func TestAnonymousTokenHTTPSRedirect(t *testing.T) {
	tlsIssuer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("X-Registry-Header"))
		io.WriteString(w, `{"token":"test-token"}`)
	}))
	defer tlsIssuer.Close()
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "test", r.Header.Get("X-Registry-Header"))
		http.Redirect(w, r, tlsIssuer.URL, http.StatusFound)
	}))
	defer issuer.Close()
	a := dockerAuthorizer{client: tlsIssuer.Client(), header: http.Header{"X-Registry-Header": {"test"}}}
	token, err := a.fetchBearerToken(t.Context(), auth.TokenOptions{Realm: issuer.URL}, true)
	require.NoError(t, err)
	assert.Equal(t, "test-token", token.token)
	assert.True(t, token.uncacheable)
}

func TestTokenCacheFetchFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := tokenCache{limit: 1, shared: true}
		key := authTokenKey{realm: "test"}
		failed := errors.New("token request failed")
		release := make(chan struct{})
		var calls atomic.Int32
		fetch := func() (fetchedToken, error) {
			if calls.Add(1) == 1 {
				<-release
				return fetchedToken{}, failed
			}
			return fetchedToken{token: "new", expiresIn: 1}, nil
		}

		responses := make(chan error, 3)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		for _, ctx := range []context.Context{context.Background(), context.Background(), ctx} {
			go func() {
				_, err := c.get(ctx, key, fetch)
				responses <- err
			}()
			synctest.Wait()
		}
		cancel()
		require.ErrorIs(t, <-responses, context.Canceled)
		close(release)
		require.ErrorIs(t, <-responses, failed)
		require.ErrorIs(t, <-responses, failed)
		require.EqualValues(t, 1, calls.Load())

		r, err := c.get(context.Background(), key, fetch)
		require.NoError(t, err)
		assert.Equal(t, "Bearer new", r.token)
		assert.EqualValues(t, 2, calls.Load())
	})
}

func TestTokenCacheFetchPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := tokenCache{limit: 1, shared: true}
		key := authTokenKey{realm: "test"}
		release := make(chan struct{})
		go func() {
			assert.PanicsWithValue(t, "transport panic", func() {
				_, _ = c.get(t.Context(), key, func() (fetchedToken, error) {
					<-release
					panic("transport panic")
				})
			})
		}()
		synctest.Wait()

		fetch := func() (fetchedToken, error) { return fetchedToken{token: "new"}, nil }
		waiter := make(chan error, 1)
		go func() {
			_, err := c.get(t.Context(), key, fetch)
			waiter <- err
		}()
		synctest.Wait()
		close(release)
		require.ErrorIs(t, <-waiter, errTokenFetchAborted)

		r, err := c.get(t.Context(), key, fetch)
		require.NoError(t, err)
		assert.Equal(t, "Bearer new", r.token)
	})
}

func TestTokenCacheOwnerCancellation(t *testing.T) {
	for _, cause := range []error{context.Canceled, errors.New("pull stopped")} {
		t.Run(cause.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := tokenCache{limit: 1, shared: true}
				key := authTokenKey{realm: "test"}
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				owner := make(chan error, 1)
				go func() {
					_, err := c.get(ctx, key, func() (fetchedToken, error) {
						<-ctx.Done()
						return fetchedToken{}, fmt.Errorf("token request: %w", context.Cause(ctx))
					})
					owner <- err
				}()
				synctest.Wait()

				waiter := make(chan string, 1)
				go func() {
					r, err := c.get(t.Context(), key, func() (fetchedToken, error) {
						return fetchedToken{token: "new"}, nil
					})
					if assert.NoError(t, err) {
						waiter <- r.token
					} else {
						waiter <- ""
					}
				}()
				synctest.Wait()
				cancel(cause)
				require.ErrorIs(t, <-owner, cause)
				require.Equal(t, "Bearer new", <-waiter)
			})
		})
	}
}

func TestLocalTokenCacheEvicts(t *testing.T) {
	c := tokenCache{limit: 1}
	one, two := authTokenKey{realm: "one"}, authTokenKey{realm: "two"}
	fetch := func() (fetchedToken, error) { return fetchedToken{token: "test", refreshToken: "refresh"}, nil }
	first, err := c.get(t.Context(), one, fetch)
	require.NoError(t, err)
	assert.Equal(t, "refresh", first.refreshToken)
	assert.True(t, first.expires.IsZero())
	_, err = c.get(t.Context(), two, fetch)
	require.NoError(t, err)
	current, err := c.get(t.Context(), one, fetch)
	require.NoError(t, err)
	assert.NotSame(t, first, current)
}

func TestTokenCacheExpiryAndInvalidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := tokenCache{limit: 1, shared: true}
		key := authTokenKey{realm: "test"}
		fetch := func() (fetchedToken, error) { return fetchedToken{token: "test", expiresIn: 1}, nil }
		first, err := c.get(t.Context(), key, fetch)
		require.NoError(t, err)
		c.accept(key, first)

		time.Sleep(500 * time.Millisecond)
		_, hit := c.lookup(key.scope)
		require.Same(t, first, hit)
		time.Sleep(500 * time.Millisecond)
		_, hit = c.lookup(key.scope)
		require.Nil(t, hit)

		current, err := c.get(t.Context(), key, fetch)
		require.NoError(t, err)
		c.accept(key, current)
		c.invalidate(key, first)
		_, hit = c.lookup(key.scope)
		require.Same(t, current, hit)

		other := authTokenKey{realm: "other"}
		unknownExpiry := func() (fetchedToken, error) { return fetchedToken{token: "other"}, nil }
		second, err := c.get(t.Context(), other, unknownExpiry)
		require.NoError(t, err)
		_, hit = c.lookup(key.scope)
		require.Nil(t, hit)
		c.accept(other, second)
		time.Sleep(time.Minute)
		_, hit = c.lookup(other.scope)
		require.Same(t, second, hit)
		time.Sleep(time.Minute)
		_, hit = c.lookup(other.scope)
		require.Nil(t, hit)
	})
}

func TestSharedTokenCacheCapsLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := tokenCache{shared: true}
		key := authTokenKey{realm: "test"}
		fetch := func() (fetchedToken, error) { return fetchedToken{token: "test", expiresIn: 3600}, nil }
		first, err := c.get(t.Context(), key, fetch)
		require.NoError(t, err)
		c.accept(key, first)

		time.Sleep(time.Minute)
		_, hit := c.lookup(key.scope)
		require.Same(t, first, hit)
		time.Sleep(4 * time.Minute)
		_, hit = c.lookup(key.scope)
		require.Nil(t, hit)
	})
}

func TestRedirectedIssuerTokenRetainedPerPull(t *testing.T) {
	const manifest = `{"schemaVersion":2}`
	var issuerHits atomic.Int32
	tlsIssuer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issuerHits.Add(1)
		io.WriteString(w, `{"token":"redirected-token","expires_in":3600}`)
	}))
	defer tlsIssuer.Close()
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, tlsIssuer.URL, http.StatusFound)
	}))
	defer issuer.Close()
	cache := NewAuthCache()
	host := RegistryHost{Scheme: "http", Host: "registry.example", Path: "/v2"}
	_, opt := cache.ForHost(host.Host, host, [32]byte{}, nil, DefaultHTTPTransport(nil))
	ctx := WithScope(t.Context(), "repository:test:pull")
	header := http.Header{"Www-Authenticate": {fmt.Sprintf(`Bearer realm=%q,service="registry",scope="repository:test:pull"`, issuer.URL)}}
	manifestURL := "http://registry.example/v2/test/manifests/latest"

	authorize := func(a Authorizer) {
		t.Helper()
		challengeReq, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
		require.NoError(t, err)
		require.NoError(t, a.AddResponses(ctx, []*http.Response{{StatusCode: http.StatusUnauthorized, Request: challengeReq, Header: header}}))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
		require.NoError(t, err)
		require.NoError(t, a.Authorize(ctx, req))
		assert.Equal(t, "Bearer redirected-token", req.Header.Get("Authorization"))
	}

	a := NewDockerAuthorizer(opt, WithAuthClient(tlsIssuer.Client()))
	authorize(a)
	assert.EqualValues(t, 1, issuerHits.Load())
	authorize(a)
	assert.EqualValues(t, 1, issuerHits.Load(), "redirected token must be reused within the authorizer")

	authorize(NewDockerAuthorizer(opt, WithAuthClient(tlsIssuer.Client())))
	assert.EqualValues(t, 2, issuerHits.Load(), "redirected token must not be shared across authorizers")
}

func TestPreemptiveTokenRejectionAfterTransient(t *testing.T) {
	const manifest = `{"schemaVersion":2}`
	var tokens, phase, authedSeen, generation atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		realm := "http://" + r.Host + "/tokens"
		token := fmt.Sprintf("test-token-%d", generation.Load())
		if strings.HasPrefix(r.URL.Path, "/tokens") {
			generation.Add(1)
			tokens.Add(1)
			fmt.Fprintf(w, `{"token":"test-token-%d","expires_in":3600}`, generation.Load())
			return
		}
		authorization := r.Header.Get("Authorization")
		if authorization == "Bearer "+token {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", digest.FromString(manifest).String())
			w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
			if r.Method == http.MethodGet {
				io.WriteString(w, manifest)
			}
			return
		}
		if authorization != "" && phase.Load() == 1 {
			if authedSeen.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="registry",scope="repository:test:pull",error="invalid_token"`, realm))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="registry",scope="repository:test:pull"`, realm))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer s.Close()
	u, err := url.Parse(s.URL)
	require.NoError(t, err)
	cache := NewAuthCache()

	pull := func() error {
		resolver := NewResolver(ResolverOptions{CacheHosts: true, Hosts: func(host string) ([]RegistryHost, error) {
			rh := RegistryHost{Scheme: u.Scheme, Host: u.Host, Path: "/v2", Capabilities: HostCapabilityResolve | HostCapabilityPull}
			transport := DefaultHTTPTransport(nil)
			client := &http.Client{Transport: transport}
			pooled, opt := cache.ForHost(host, rh, [32]byte{}, nil, transport)
			client.Transport = pooled
			rh.Client = client
			rh.Authorizer = NewDockerAuthorizer(WithAuthClient(client), opt)
			return []RegistryHost{rh}, nil
		}})
		resolved, desc, err := resolver.Resolve(t.Context(), "registry.example/test:latest")
		if err != nil {
			return err
		}
		fetcher, err := resolver.Fetcher(t.Context(), resolved)
		if err != nil {
			return err
		}
		rc, err := fetcher.Fetch(t.Context(), desc)
		if err != nil {
			return err
		}
		defer rc.Close()
		_, err = io.ReadAll(rc)
		return err
	}

	require.NoError(t, pull())
	phase.Store(1)
	generation.Add(1)
	require.NoError(t, pull(), "stale preemptive token after a 503 must refresh, not fail the pull")
	assert.EqualValues(t, 2, tokens.Load())
}

func TestSharedTokenInvalidatedOnForbidden(t *testing.T) {
	c := &tokenCache{shared: true}
	key := authTokenKey{realm: "test"}
	r, err := c.get(t.Context(), key, func() (fetchedToken, error) { return fetchedToken{token: "test", expiresIn: 3600}, nil })
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	req := request{
		method: http.MethodGet,
		path:   "/v2/test/manifests/latest",
		host: RegistryHost{
			Host: u.Host, Scheme: u.Scheme, Path: "/v2", Client: srv.Client(),
			Authorizer: &mockAuthorizer{authorize: func(_ context.Context, hr *http.Request) error {
				bearerTokenUse{cache: c, key: key, result: r}.set(hr)
				return nil
			}},
		},
	}
	resp, err := req.doWithRetries(t.Context(), true, withErrorCheck)
	if resp != nil {
		resp.Body.Close()
	}
	require.Error(t, err, "403 is not retried for a non-preemptive token")
	c.mu.Lock()
	e := c.entries[key]
	c.mu.Unlock()
	assert.Nil(t, e, "rejected shared token must be discarded even when sent after a challenge")
}

func TestRetryRequestSameHostSchemeChange(t *testing.T) {
	for _, tc := range []struct {
		name, from, to, originHost, targetHost string
		redirected                             bool
		wantRetry                              bool
	}{
		{"https-to-http-fallback", "https", "http", "registry.example:5000", "registry.example:5000", false, true},
		{"https-to-http-fallback-no-port", "https", "http", "registry.example", "registry.example", false, true},
		{"https-to-http-redirect", "https", "http", "registry.example:5000", "registry.example:5000", true, true},
		{"http-to-https-redirect", "http", "https", "registry.example:5000", "registry.example:5000", true, true},
		{"http-to-https-redirect-no-port", "http", "https", "registry.example", "registry.example", true, true},
		{"default-port-redirect", "https", "https", "registry.example", "registry.example:443", true, true},
		{"cross-host-redirect", "https", "https", "registry.example:5000", "other.example:5000", true, false},
		{"cross-port-redirect", "https", "https", "registry.example:5000", "registry.example:5001", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &url.URL{Scheme: tc.to, Host: tc.targetHost, Path: "/v2/test/manifests/latest"}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u.String(), nil)
			require.NoError(t, err)
			if tc.redirected {
				req.Response = &http.Response{}
			}
			added := 0
			resp := &http.Response{
				StatusCode: http.StatusUnauthorized,
				Request:    req,
				Header:     http.Header{"Www-Authenticate": {`Bearer realm="https://issuer.example/token",service="registry"`}},
			}
			r := request{
				method: http.MethodGet,
				path:   u.Path,
				host: RegistryHost{Scheme: tc.from, Host: tc.originHost, Authorizer: &mockAuthorizer{
					addResponses: func(context.Context, []*http.Response) error { added++; return nil },
				}},
			}
			retry, err := r.retryRequest(t.Context(), []*http.Response{resp}, true)
			require.NoError(t, err)
			assert.Equal(t, tc.wantRetry, retry)
			if tc.wantRetry {
				assert.Equal(t, 1, added, "challenge must reach the authorizer")
			} else {
				assert.Equal(t, 0, added)
			}
		})
	}
}

func TestRetryRequestRedirectedPreemptiveRejection(t *testing.T) {
	c := &tokenCache{shared: true}
	key := authTokenKey{realm: "test"}
	r0, err := c.get(t.Context(), key, func() (fetchedToken, error) { return fetchedToken{token: "test", expiresIn: 3600}, nil })
	require.NoError(t, err)
	u := &url.URL{Scheme: "https", Host: "registry.example", Path: "/v2/test/manifests/latest"}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u.String(), nil)
	require.NoError(t, err)
	req.Response = &http.Response{}
	bearerTokenUse{cache: c, key: key, result: r0, preemptive: true}.set(req)
	resp := &http.Response{StatusCode: http.StatusForbidden, Request: req}
	r := request{method: http.MethodGet, path: u.Path, host: RegistryHost{Scheme: "https", Host: "registry.example"}}
	retry, err := r.retryRequest(t.Context(), []*http.Response{resp}, true)
	require.NoError(t, err)
	assert.True(t, retry, "same-origin redirect must still allow the recovery retry")
	assert.True(t, r.skipCachedAuth)
	c.mu.Lock()
	e := c.entries[key]
	c.mu.Unlock()
	assert.Nil(t, e, "stale token rejected behind a same-origin redirect must be invalidated")
}

func TestRedirectedIssuerCoalescedWaitersRetainLocally(t *testing.T) {
	var hits atomic.Int32
	var once sync.Once
	started := make(chan struct{})
	release := make(chan struct{})
	tlsIssuer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		once.Do(func() { close(started) })
		<-release
		io.WriteString(w, `{"token":"redirected-token","expires_in":3600}`)
	}))
	defer tlsIssuer.Close()
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, tlsIssuer.URL, http.StatusFound)
	}))
	defer issuer.Close()
	cache := NewAuthCache()
	host := RegistryHost{Scheme: "http", Host: "registry.example", Path: "/v2"}
	_, opt := cache.ForHost(host.Host, host, [32]byte{}, nil, DefaultHTTPTransport(nil))
	ctx := WithScope(t.Context(), "repository:test:pull")
	header := http.Header{"Www-Authenticate": {fmt.Sprintf(`Bearer realm=%q,service="registry",scope="repository:test:pull"`, issuer.URL)}}
	manifestURL := "http://registry.example/v2/test/manifests/latest"

	newAuthorizer := func() Authorizer {
		a := NewDockerAuthorizer(opt, WithAuthClient(tlsIssuer.Client()))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
		require.NoError(t, err)
		require.NoError(t, a.AddResponses(ctx, []*http.Response{{StatusCode: http.StatusUnauthorized, Request: req, Header: header}}))
		return a
	}
	authorize := func(a Authorizer) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
		if err != nil {
			return err
		}
		return a.Authorize(ctx, req)
	}

	readWait := func() float64 {
		families, err := prometheus.DefaultGatherer.Gather()
		if err != nil {
			return 0
		}
		for _, mf := range families {
			if mf.GetName() != "containerd_registry_auth_cache_total" {
				continue
			}
			for _, m := range mf.GetMetric() {
				for _, l := range m.GetLabel() {
					if l.GetName() == "event" && l.GetValue() == "wait" {
						return m.GetCounter().GetValue()
					}
				}
			}
		}
		return 0
	}

	a1, a2 := newAuthorizer(), newAuthorizer()
	done1 := make(chan error, 1)
	go func() { done1 <- authorize(a1) }()
	<-started
	baseWait := readWait()
	done2 := make(chan error, 1)
	go func() { done2 <- authorize(a2) }()
	coalesced := assert.Eventually(t, func() bool {
		return readWait() > baseWait
	}, 5*time.Second, 5*time.Millisecond, "second authorizer must coalesce on the in-flight fetch")
	// Release the issuer before failing so server cleanup cannot block.
	close(release)
	require.True(t, coalesced, "second authorizer must coalesce on the in-flight fetch")
	require.NoError(t, <-done1)
	require.NoError(t, <-done2)
	assert.EqualValues(t, 1, hits.Load(), "coalesced waiters must not refetch")
	require.NoError(t, authorize(a1))
	require.NoError(t, authorize(a2))
	assert.EqualValues(t, 1, hits.Load(), "each authorizer must retain its own local copy")
}

func TestSharedHitInvalidTokenRefreshes(t *testing.T) {
	const manifest = `{"schemaVersion":2}`
	const scope = "repository:test:pull repository:other:pull"
	var tokens, phase, generation atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		realm := "http://" + r.Host + "/tokens"
		token := fmt.Sprintf("test-token-%d", generation.Load())
		if strings.HasPrefix(r.URL.Path, "/tokens") {
			generation.Add(1)
			tokens.Add(1)
			fmt.Fprintf(w, `{"token":"test-token-%d","expires_in":3600}`, generation.Load())
			return
		}
		authorization := r.Header.Get("Authorization")
		if authorization == "Bearer "+token {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", digest.FromString(manifest).String())
			w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
			if r.Method == http.MethodGet {
				io.WriteString(w, manifest)
			}
			return
		}
		if authorization != "" && phase.Load() == 1 {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="registry",scope=%q,error="invalid_token"`, realm, scope))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="registry",scope=%q`, realm, scope))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer s.Close()
	u, err := url.Parse(s.URL)
	require.NoError(t, err)
	cache := NewAuthCache()

	pull := func() error {
		resolver := NewResolver(ResolverOptions{CacheHosts: true, Hosts: func(host string) ([]RegistryHost, error) {
			rh := RegistryHost{Scheme: u.Scheme, Host: u.Host, Path: "/v2", Capabilities: HostCapabilityResolve | HostCapabilityPull}
			transport := DefaultHTTPTransport(nil)
			client := &http.Client{Transport: transport}
			pooled, opt := cache.ForHost(host, rh, [32]byte{}, nil, transport)
			client.Transport = pooled
			rh.Client = client
			rh.Authorizer = NewDockerAuthorizer(WithAuthClient(client), opt)
			return []RegistryHost{rh}, nil
		}})
		resolved, desc, err := resolver.Resolve(t.Context(), "registry.example/test:latest")
		if err != nil {
			return err
		}
		fetcher, err := resolver.Fetcher(t.Context(), resolved)
		if err != nil {
			return err
		}
		rc, err := fetcher.Fetch(t.Context(), desc)
		if err != nil {
			return err
		}
		defer rc.Close()
		_, err = io.ReadAll(rc)
		return err
	}

	require.NoError(t, pull())
	phase.Store(1)
	generation.Add(1)
	require.NoError(t, pull(), "rejected shared-cache hit must refresh instead of failing the pull")
	assert.EqualValues(t, 2, tokens.Load())
}

func TestUpgradeRedirectKeepsChallengeAuth(t *testing.T) {
	var httpsAuth []string
	registry := rtFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme == "http" {
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": {"https://registry.example/v2/test/manifests/latest"}},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}
		httpsAuth = append(httpsAuth, req.Header.Get("Authorization"))
		if req.Header.Get("Authorization") == "Bearer test-token" {
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
		}
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Www-Authenticate": {`Bearer realm="https://issuer.example/token",service="registry",scope="repository:test:pull"`}},
			Body:       http.NoBody,
			Request:    req,
		}, nil
	})
	authClient := &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"token":"test-token"}`)), Request: req}, nil
	})}
	cache := NewAuthCache()
	host := RegistryHost{Scheme: "http", Host: "registry.example", Path: "/v2", Client: &http.Client{Transport: registry}}
	_, opt := cache.ForHost(host.Host, host, [32]byte{}, nil, DefaultHTTPTransport(nil))
	host.Authorizer = NewDockerAuthorizer(opt, WithAuthClient(authClient))
	r := request{method: http.MethodGet, path: "/v2/test/manifests/latest", host: host}
	resp, err := r.doWithRetries(t.Context(), true, withErrorCheck)
	require.NoError(t, err, "same-authority TLS upgrade must keep challenge-driven auth")
	resp.Body.Close()
	assert.Equal(t, []string{"", "Bearer test-token"}, httpsAuth)
}

func TestFreshTokenRejectionPropagates(t *testing.T) {
	var tokens atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		realm := "http://" + r.Host + "/tokens"
		if strings.HasPrefix(r.URL.Path, "/tokens") {
			tokens.Add(1)
			io.WriteString(w, `{"token":"token-1","expires_in":3600}`)
			return
		}
		if r.Header.Get("Authorization") == "Bearer token-1" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="registry",scope="repository:test:pull",error="invalid_token"`, realm))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="registry",scope="repository:test:pull"`, realm))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer s.Close()
	u, err := url.Parse(s.URL)
	require.NoError(t, err)
	cache := NewAuthCache()
	resolver := NewResolver(ResolverOptions{CacheHosts: true, Hosts: func(host string) ([]RegistryHost, error) {
		rh := RegistryHost{Scheme: u.Scheme, Host: u.Host, Path: "/v2", Capabilities: HostCapabilityResolve | HostCapabilityPull}
		transport := DefaultHTTPTransport(nil)
		client := &http.Client{Transport: transport}
		pooled, opt := cache.ForHost(host, rh, [32]byte{}, nil, transport)
		client.Transport = pooled
		rh.Client = client
		rh.Authorizer = NewDockerAuthorizer(WithAuthClient(client), opt)
		return []RegistryHost{rh}, nil
	}})
	_, _, err = resolver.Resolve(t.Context(), "registry.example/test:latest")
	require.ErrorIs(t, err, ErrInvalidAuthorization, "a rejected freshly fetched token must propagate the authorization failure")
	assert.EqualValues(t, 1, tokens.Load(), "must not refetch in a loop")
}

func TestFallbackRedirectKeepsChallengeAuth(t *testing.T) {
	var httpAuth []string
	registry := rtFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme == "https" {
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": {"http://registry.example/v2/test/manifests/latest"}},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}
		httpAuth = append(httpAuth, req.Header.Get("Authorization"))
		if req.Header.Get("Authorization") == "Bearer test-token" {
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
		}
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Www-Authenticate": {`Bearer realm="https://issuer.example/token",service="registry",scope="repository:test:pull"`}},
			Body:       http.NoBody,
			Request:    req,
		}, nil
	})
	authClient := &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"token":"test-token"}`)), Request: req}, nil
	})}
	cache := NewAuthCache()
	host := RegistryHost{Scheme: "https", Host: "registry.example", Path: "/v2", Client: &http.Client{Transport: registry}}
	_, opt := cache.ForHost(host.Host, host, [32]byte{}, nil, DefaultHTTPTransport(nil))
	host.Authorizer = NewDockerAuthorizer(opt, WithAuthClient(authClient))
	r := request{method: http.MethodGet, path: "/v2/test/manifests/latest", host: host}
	resp, err := r.doWithRetries(t.Context(), true, withErrorCheck)
	require.NoError(t, err, "opted-in HTTP fallback redirect must keep challenge-driven auth")
	resp.Body.Close()
	assert.Equal(t, []string{"", "Bearer test-token"}, httpAuth)
}

func TestStripExternalHeadersKeepsGeneratedUploadContentType(t *testing.T) {
	for _, mediaType := range []string{"application/octet-stream", ocispec.MediaTypeImageManifest} {
		r := request{header: http.Header{}, registryHeader: http.Header{"Content-Type": {"application/json"}}}
		r.setHeader("Content-Type", mediaType)
		h := http.Header{"Content-Type": {mediaType}, "Authorization": {"Bearer test"}}
		r.stripExternalHeaders(h)
		assert.Equal(t, mediaType, h.Get("Content-Type"), "generated content type must survive cross-origin redirects")
		assert.Empty(t, h.Get("Authorization"))
	}
}

func TestCredentialCacheIsPerHost(t *testing.T) {
	var consulted []string
	authClient := &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"token":"test-token","access_token":"test-token"}`)), Request: req}, nil
	})}
	cache := NewAuthCache()
	host := RegistryHost{Scheme: "https", Host: "registry.example", Path: "/v2"}
	_, opt := cache.ForHost(host.Host, host, [32]byte{}, nil, DefaultHTTPTransport(nil))
	a := NewDockerAuthorizer(
		opt,
		WithAuthCreds(func(host string) (string, string, error) {
			consulted = append(consulted, host)
			return "user", "secret", nil
		}),
		WithAuthClient(authClient),
	)
	hosts := []string{"registry.example:443", "registry.example"}
	for _, host := range hosts {
		ctx := t.Context()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/v2/test/manifests/latest", nil)
		require.NoError(t, err)
		challenge := &http.Response{
			StatusCode: http.StatusUnauthorized,
			Request:    req,
			Header:     http.Header{"Www-Authenticate": {`Bearer realm="https://issuer.example/token",service="registry",scope="repository:test:pull"`}},
		}
		require.NoError(t, a.AddResponses(ctx, []*http.Response{challenge}))
		require.NoError(t, a.Authorize(ctx, req))
	}
	assert.Equal(t, hosts, consulted, "credentials must be fetched for the exact redirected host")
}
