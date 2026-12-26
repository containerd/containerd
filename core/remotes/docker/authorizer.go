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
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/containerd/containerd/v2/core/remotes/docker/auth"
	remoteerrors "github.com/containerd/containerd/v2/core/remotes/errors"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
)

type dockerAuthorizer struct {
	credentials func(string) (string, string, error)

	client *http.Client
	header http.Header
	mu     sync.RWMutex

	// indexed by host name
	handlers map[string]*authHandler

	onFetchRefreshToken OnFetchRefreshToken
	cache               *AuthCache
	cacheHost           *authCacheHost
	authHeaderKey       string
	cachedCredentials   *authCredentials
	cachedCredHost      string
}

type authorizerConfig struct {
	credentials         func(string) (string, string, error)
	client              *http.Client
	header              http.Header
	onFetchRefreshToken OnFetchRefreshToken
	cache               *AuthCache
	cacheHost           *authCacheHost
}

type authCredentials struct {
	username, secret string
	id               [32]byte
}

// AuthorizerOpt configures an authorizer
type AuthorizerOpt func(*authorizerConfig)

// WithAuthClient provides the HTTP client for the authorizer
func WithAuthClient(client *http.Client) AuthorizerOpt {
	return func(opt *authorizerConfig) {
		opt.client = client
	}
}

// WithAuthCreds provides a credential function to the authorizer
func WithAuthCreds(creds func(string) (string, string, error)) AuthorizerOpt {
	return func(opt *authorizerConfig) {
		opt.credentials = creds
	}
}

// WithAuthHeader provides HTTP headers for authorization
//
// We need to merge instead of replacing because header may be set by
// a per-host hosts.toml or/AND by a global header config (e.g., cri.config.headers)
func WithAuthHeader(hdr http.Header) AuthorizerOpt {
	return func(opt *authorizerConfig) {
		if opt.header == nil {
			opt.header = hdr.Clone()
		} else {
			for k, v := range hdr {
				opt.header[k] = append(opt.header[k], v...)
			}
		}
	}
}

// OnFetchRefreshToken is called on fetching request token.
type OnFetchRefreshToken func(ctx context.Context, refreshToken string, req *http.Request)

// WithFetchRefreshToken enables fetching "refresh token" (aka "identity token", "offline token").
func WithFetchRefreshToken(f OnFetchRefreshToken) AuthorizerOpt {
	return func(opt *authorizerConfig) {
		opt.onFetchRefreshToken = f
	}
}

// NewDockerAuthorizer creates an authorizer using Docker's registry
// authentication spec.
// See https://distribution.github.io/distribution/spec/auth/
func NewDockerAuthorizer(opts ...AuthorizerOpt) Authorizer {
	var ao authorizerConfig
	for _, opt := range opts {
		opt(&ao)
	}

	if ao.client == nil {
		ao.client = http.DefaultClient
	}

	a := &dockerAuthorizer{
		credentials:         ao.credentials,
		client:              ao.client,
		header:              ao.header,
		handlers:            make(map[string]*authHandler),
		onFetchRefreshToken: ao.onFetchRefreshToken,
	}
	if ao.cacheHost != nil && ao.onFetchRefreshToken == nil && ao.client.Jar == nil && ao.client.CheckRedirect == nil {
		a.cache, a.cacheHost = ao.cache, ao.cacheHost
		a.authHeaderKey = headerKey(ao.header)
	}
	return a
}

// Authorize handles auth request.
func (a *dockerAuthorizer) Authorize(ctx context.Context, req *http.Request) error {
	if a.cacheHost != nil && !a.cacheHost.matches(req) {
		return nil
	}
	a.mu.RLock()
	ah := a.handlers[req.URL.Host]
	a.mu.RUnlock()

	scope := a.sharedScope(ctx, req)
	if ah == nil {
		if scope != "" && ctx.Value(skipCachedBearer{}) == nil {
			a.mu.Lock()
			creds, err := a.getCredentials(req.URL.Host, false)
			a.mu.Unlock()
			if err == nil {
				cache := &a.cacheHost.tokens
				if key, result := cache.lookup(authScopeKey{credential: creds.id, scopes: scope}); result != nil {
					bearerTokenUse{cache: cache, key: key, result: result, preemptive: true}.set(req)
				}
			}
		}
		return nil
	}
	if ah.scheme == auth.BasicAuth {
		req.SetBasicAuth(ah.common.Username, ah.common.Secret)
		return nil
	}

	to := ah.common
	to.Scopes = GetTokenScopes(ctx, to.Scopes)
	key := authTokenKey{scope: authScopeKey{scopes: authKey(to.Scopes)}, realm: to.Realm, service: to.Service}
	cache := ah.tokens
	shared := scope != "" && ah.allowShared && shareableRealm(req.URL, to.Realm)
	reused := false
	if shared {
		key.scope.credential = ah.credentialID
		cache = &a.cacheHost.tokens
		reused = cache.peek(key) != nil
		if ah.tokens.peek(key) != nil {
			// A redirected issuer's token cannot be shared; keep using the copy
			// retained for this authorizer instead of refetching per request.
			cache, shared = ah.tokens, false
		}
	}
	result, err := cache.get(ctx, key, func() (fetchedToken, error) {
		return a.fetchBearerToken(ctx, to, shared)
	})
	if err != nil {
		return err
	}
	if shared && result.uncacheable {
		// Redirected-issuer tokens cannot be shared; retain a copy in this
		// authorizer (owner and coalesced waiters alike) and use it locally.
		_, _ = ah.tokens.get(ctx, key, func() (fetchedToken, error) {
			return fetchedToken{token: strings.TrimPrefix(result.token, "Bearer "), expiresIn: result.expiresIn}, nil
		})
		if local := ah.tokens.peek(key); local != nil {
			cache, shared, result = ah.tokens, false, local
		}
	}

	bearerTokenUse{cache: cache, key: key, result: result, reused: reused, accept: shared && key.scope.scopes == scope}.set(req)
	if result.refreshToken != "" && a.onFetchRefreshToken != nil {
		a.onFetchRefreshToken(ctx, result.refreshToken, req)
	}
	return nil
}

func (a *dockerAuthorizer) sharedScope(ctx context.Context, req *http.Request) string {
	if a.cacheHost == nil || req.Response != nil || hasHeader(req.Header, "Authorization") || (req.Method != http.MethodHead && req.Method != http.MethodGet) {
		return ""
	}
	if !registryPathMatches(a.cacheHost.key.path, req.URL) {
		return ""
	}
	if !sameOrigin(&url.URL{Scheme: a.cacheHost.key.scheme, Host: a.cacheHost.key.host}, req.URL) {
		return ""
	}
	if ns, ok := req.URL.Query()[namespaceQueryArg]; ok && (len(ns) != 1 || ns[0] != a.cacheHost.key.namespace) {
		return ""
	}
	return authKey(GetTokenScopes(ctx, nil))
}

// getCredentials requires a.mu to be held.
func (a *dockerAuthorizer) getCredentials(host string, refresh bool) (authCredentials, error) {
	if a.cachedCredentials != nil && !refresh && a.cachedCredHost == host {
		return *a.cachedCredentials, nil
	}
	a.cachedCredentials = nil
	var creds authCredentials
	if a.credentials != nil {
		var err error
		creds.username, creds.secret, err = a.credentials(host)
		if err != nil {
			return authCredentials{}, err
		}
	}
	if a.cacheHost != nil {
		creds.id = a.cache.digest(creds.username, creds.secret, a.authHeaderKey)
		a.cachedCredentials = &creds
		a.cachedCredHost = host
	}
	return creds, nil
}

func shareableRealm(registry *url.URL, realm string) bool {
	u, err := url.Parse(realm)
	return err == nil && u.Host != "" && u.User == nil && (u.Scheme == "https" || (u.Scheme == "http" && registry.Scheme == "http"))
}

func (a *dockerAuthorizer) AddResponses(ctx context.Context, responses []*http.Response) error {
	last := responses[len(responses)-1]
	host := last.Request.URL.Host
	if a.cacheHost != nil && !a.cacheHost.matches(last.Request) {
		return errdefs.ErrNotImplemented
	}
	used, sentToken := bearerTokenUsed(last.Request)
	if sentToken {
		used.cache.invalidate(used.key, used.result)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	for _, c := range auth.ParseAuthHeader(last.Header) {
		if c.Scheme == auth.BearerAuth {
			retry, err := invalidAuthorization(ctx, c, responses)
			if err != nil && sentToken && (used.preemptive || used.reused) {
				// A stale cached token must be refreshed even if a transient
				// response preceded the challenge; a freshly fetched token that
				// is rejected propagates the authorization failure.
				retry, err = true, nil
			}
			if err != nil {
				delete(a.handlers, host)
				a.cachedCredentials = nil
				return err
			}
			common, err := auth.GenerateTokenOptions(ctx, host, "", "", c)
			if err != nil {
				return err
			}
			refresh := retry || (sentToken && used.preemptive)
			h := a.handlers[host]
			reuse := !refresh && h != nil && h.scheme == auth.BearerAuth && h.common.Realm == common.Realm && h.common.Service == common.Service
			allowShared := a.cacheHost != nil && registryPathMatches(a.cacheHost.key.path, last.Request.URL) &&
				sameOrigin(&url.URL{Scheme: a.cacheHost.key.scheme, Host: a.cacheHost.key.host}, last.Request.URL)
			if reuse && h.allowShared == allowShared && slices.Equal(h.common.Scopes, common.Scopes) {
				return nil
			}
			creds, err := a.getCredentials(host, refresh)
			if err != nil {
				return err
			}
			common.Username, common.Secret = creds.username, creds.secret
			common.FetchRefreshToken = a.onFetchRefreshToken != nil
			tokens := &tokenCache{}
			if reuse && h.common.Username == creds.username && h.common.Secret == creds.secret {
				tokens = h.tokens
			}
			a.handlers[host] = &authHandler{scheme: c.Scheme, common: common, credentialID: creds.id, tokens: tokens, allowShared: allowShared}
			return nil
		} else if c.Scheme == auth.BasicAuth && a.credentials != nil {
			creds, err := a.getCredentials(host, true)
			if err != nil {
				return err
			}
			if creds.username == "" || creds.secret == "" {
				return fmt.Errorf("%w: no basic auth credentials", ErrInvalidAuthorization)
			}
			a.handlers[host] = &authHandler{scheme: c.Scheme, common: auth.TokenOptions{Username: creds.username, Secret: creds.secret}}
			return nil
		}
	}
	return fmt.Errorf("failed to find supported auth scheme: %w", errdefs.ErrNotImplemented)
}

func acceptBearerToken(ctx context.Context, resp *http.Response, previous []*http.Response) {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.Request == nil || resp.Request.Response != nil {
		return
	}
	u, ok := bearerTokenUsed(resp.Request)
	if !ok || !u.accept {
		return
	}
	for _, challenge := range slices.Backward(previous) {
		if challenge.StatusCode != http.StatusUnauthorized || challenge.Request == nil || challenge.Request.Response != nil || !sameRequest(challenge.Request, resp.Request) {
			continue
		}
		for _, c := range auth.ParseAuthHeader(challenge.Header) {
			if c.Scheme != auth.BearerAuth {
				continue
			}
			to, err := auth.GenerateTokenOptions(ctx, challenge.Request.URL.Host, "", "", c)
			if err == nil && to.Realm == u.key.realm && to.Service == u.key.service && authKey(GetTokenScopes(ctx, to.Scopes)) == u.key.scope.scopes {
				u.cache.accept(u.key, u.result)
			}
			break
		}
		return
	}
}

type authHandler struct {
	scheme       auth.AuthenticationScheme
	common       auth.TokenOptions
	credentialID [32]byte
	tokens       *tokenCache
	allowShared  bool
}

func (a *dockerAuthorizer) fetchBearerToken(ctx context.Context, to auth.TokenOptions, shared bool) (_ fetchedToken, err error) {
	client := a.client
	redirected := false
	if shared {
		c := *client
		c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			from := via[len(via)-1].URL
			if !sameOrigin(via[0].URL, req.URL) || !sameOrigin(from, req.URL) {
				upgrade := to.Secret == "" && from.Scheme == "http" && req.URL.Scheme == "https"
				if req.Method != http.MethodGet || req.Body != nil || req.URL.User != nil || (from.Scheme != req.URL.Scheme && !upgrade) {
					return errors.New("unsafe token endpoint redirect")
				}
				clear(req.Header)
				redirected = true
			}
			return nil
		}
		client = &c
	}
	if to.Secret != "" {
		defer func() {
			if err != nil {
				err = fmt.Errorf("failed to fetch oauth token: %w", err)
			}
		}()
		// credential information is provided, use oauth POST endpoint
		// TODO: Allow setting client_id
		resp, err := auth.FetchTokenWithOAuth(ctx, client, a.header, "containerd-client", to)
		if err != nil {
			if errStatus, ok := errors.AsType[remoteerrors.ErrUnexpectedStatus](err); ok {
				// Registries without support for POST may return 404 for POST /v2/token.
				// As of September 2017, GCR is known to return 404.
				// As of February 2018, JFrog Artifactory is known to return 401.
				// As of January 2022, ACR is known to return 400.
				if (errStatus.StatusCode == 405 && to.Username != "") || errStatus.StatusCode == 404 || errStatus.StatusCode == 401 || errStatus.StatusCode == 400 {
					resp, err := auth.FetchToken(ctx, client, a.header, to)
					if err != nil {
						return fetchedToken{}, err
					}
					return fetchedToken{resp.Token, resp.RefreshToken, resp.ExpiresInSeconds, redirected}, nil
				}
				log.G(ctx).WithFields(log.Fields{
					"status": errStatus.Status,
					"body":   string(errStatus.Body),
				}).Debugf("token request failed")
			}
			return fetchedToken{}, err
		}
		return fetchedToken{resp.AccessToken, resp.RefreshToken, resp.ExpiresInSeconds, redirected}, nil
	}
	// do request anonymously
	resp, err := auth.FetchToken(ctx, client, a.header, to)
	if err != nil {
		return fetchedToken{}, fmt.Errorf("failed to fetch anonymous token: %w", err)
	}
	return fetchedToken{resp.Token, resp.RefreshToken, resp.ExpiresInSeconds, redirected}, nil
}

func invalidAuthorization(ctx context.Context, c auth.Challenge, responses []*http.Response) (retry bool, _ error) {
	errStr := c.Parameters["error"]
	if errStr == "" {
		return retry, nil
	}

	n := len(responses)
	if n == 1 || !hasHeader(responses[n-1].Request.Header, "Authorization") || !sameRequest(responses[n-2].Request, responses[n-1].Request) {
		limitedErr := errStr
		errLenghLimit := 64
		if len(limitedErr) > errLenghLimit {
			limitedErr = limitedErr[:errLenghLimit] + "..."
		}
		log.G(ctx).WithField("error", limitedErr).Debug("authorization error using bearer token, retrying")
		return true, nil
	}

	return retry, fmt.Errorf("server message: %s: %w", errStr, ErrInvalidAuthorization)
}

func sameRequest(r1, r2 *http.Request) bool {
	if r1.Method != r2.Method {
		return false
	}
	if *r1.URL != *r2.URL {
		return false
	}
	return true
}
