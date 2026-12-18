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
	"container/list"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/docker/go-metrics"
)

const (
	authCacheHosts         = 256
	authCacheTokensPerHost = 1024
	authCacheDefaultTTL    = 2 * time.Minute

	// Limit reuse of tokens that may remain valid after pull access is revoked.
	authCacheMaxTTL = 5 * time.Minute
)

var authCacheRequests = func() metrics.LabeledCounter {
	ns := metrics.NewNamespace("containerd", "registry", nil)
	c := ns.NewLabeledCounter("auth_cache", "Bearer token cache events", "event")
	metrics.Register(ns)
	return c
}()

func recordAuthCache(event string) {
	authCacheRequests.WithValues(event).Inc()
}

// AuthCache holds registry transports and Bearer tokens across pull operations.
type AuthCache struct {
	secret [32]byte
	mu     sync.Mutex
	hosts  map[authHostKey]*list.Element
	lru    list.List
}

type authHostKey struct {
	namespace, scheme, host, path string
	config                        [32]byte
}

type authCacheHost struct {
	key       authHostKey
	transport http.RoundTripper
	tokens    tokenCache
}

// NewAuthCache creates a bounded cache with process-local credential keys.
func NewAuthCache() *AuthCache {
	c := &AuthCache{hosts: make(map[authHostKey]*list.Element)}
	rand.Read(c.secret[:])
	return c
}

// ForHost pools a private clone of the transport; config identifies its TLS and dial settings.
func (c *AuthCache) ForHost(namespace string, host RegistryHost, config [32]byte, headers http.Header, transport *http.Transport) (*http.Transport, AuthorizerOpt) {
	pooled, opt := c.forHost(namespace, host, config, headers, transport)
	return pooled.(*http.Transport), opt
}

// HostOpt registers a token-only host entry and returns the authorizer option
// binding it. Transports whose policy state must stay per-operation (e.g.
// screened transports) are not pooled here; only their tokens are shared.
func (c *AuthCache) HostOpt(namespace string, host RegistryHost, config [32]byte, headers http.Header) AuthorizerOpt {
	key := authHostKey{
		namespace: namespace,
		scheme:    host.Scheme,
		host:      host.Host,
		path:      host.Path,
		config:    c.digest(string(config[:]), headerKey(headers), headerKey(host.Header)),
	}
	var evicted http.RoundTripper
	c.mu.Lock()
	e, ok := c.hosts[key]
	if ok {
		c.lru.MoveToFront(e)
	} else {
		if c.lru.Len() == authCacheHosts {
			old := c.lru.Remove(c.lru.Back()).(*authCacheHost)
			delete(c.hosts, old.key)
			evicted = old.transport
		}
		e = c.lru.PushFront(&authCacheHost{key: key, tokens: tokenCache{shared: true}})
		c.hosts[key] = e
	}
	h := e.Value.(*authCacheHost)
	c.mu.Unlock()
	if evicted != nil {
		if closer, ok := evicted.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
		recordAuthCache("host_eviction")
	}
	return func(opt *authorizerConfig) {
		opt.cache, opt.cacheHost = c, h
	}
}

func (c *AuthCache) forHost(namespace string, host RegistryHost, config [32]byte, headers http.Header, transport *http.Transport) (http.RoundTripper, AuthorizerOpt) {
	key := authHostKey{
		namespace: namespace,
		scheme:    host.Scheme,
		host:      host.Host,
		path:      host.Path,
		config:    c.digest(string(config[:]), headerKey(headers), headerKey(host.Header)),
	}
	var evicted http.RoundTripper
	c.mu.Lock()
	e, ok := c.hosts[key]
	if ok {
		c.lru.MoveToFront(e)
		h := e.Value.(*authCacheHost)
		if h.transport == nil {
			h.transport = transport.Clone()
		}
	} else {
		if c.lru.Len() == authCacheHosts {
			old := c.lru.Remove(c.lru.Back()).(*authCacheHost)
			delete(c.hosts, old.key)
			evicted = old.transport
		}
		e = c.lru.PushFront(&authCacheHost{key: key, transport: transport.Clone(), tokens: tokenCache{shared: true}})
		c.hosts[key] = e
	}
	h := e.Value.(*authCacheHost)
	c.mu.Unlock()
	if evicted != nil {
		if closer, ok := evicted.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
		recordAuthCache("host_eviction")
	}

	return h.transport, func(opt *authorizerConfig) {
		opt.cache, opt.cacheHost = c, h
	}
}

func (c *AuthCache) digest(parts ...string) [32]byte {
	mac := hmac.New(sha256.New, c.secret[:])
	mac.Write([]byte(authKey(parts)))
	var out [32]byte
	mac.Sum(out[:0])
	return out
}

func headerKey(h http.Header) string {
	parts := make([]string, 0, len(h)*2)
	for _, k := range slices.Sorted(maps.Keys(h)) {
		parts = append(parts, k, authKey(h[k]))
	}
	return authKey(parts)
}

func hasHeader(h http.Header, name string) bool {
	for k := range h {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

func authKey(parts []string) string {
	var b []byte
	for _, s := range parts {
		b = binary.AppendUvarint(b, uint64(len(s)))
		b = append(b, s...)
	}
	return string(b)
}

type authScopeKey struct {
	credential [32]byte
	scopes     string
}

type authTokenKey struct {
	scope          authScopeKey
	realm, service string
}

type fetchedToken struct {
	token, refreshToken string
	expiresIn           int
	uncacheable         bool
}

type authResult struct {
	done          chan struct{}
	token         string
	refreshToken  string
	expires       time.Time
	expiresIn     int
	uncacheable   bool
	err           error
	ownerCanceled bool
}

func (r *authResult) ready() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func (r *authResult) expired() bool {
	return !r.expires.IsZero() && !time.Now().Before(r.expires)
}

type tokenEntry struct {
	key authTokenKey
	*authResult
}

type tokenCache struct {
	mu       sync.Mutex
	limit    int
	shared   bool
	entries  map[authTokenKey]*list.Element
	accepted map[authScopeKey]authTokenKey
	lru      list.List
}

func (c *tokenCache) remove(e *list.Element) {
	entry := c.lru.Remove(e).(tokenEntry)
	delete(c.entries, entry.key)
	if c.accepted[entry.key.scope] == entry.key {
		delete(c.accepted, entry.key.scope)
	}
}

func (c *tokenCache) get(ctx context.Context, key authTokenKey, fetch func() (fetchedToken, error)) (*authResult, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		e := c.entries[key]
		if e == nil {
			break
		}
		r := e.Value.(tokenEntry).authResult
		ready := r.ready()
		if ready && r.expired() {
			c.remove(e)
			break
		}
		c.lru.MoveToFront(e)
		c.mu.Unlock()
		if c.shared {
			if ready {
				recordAuthCache("hit")
			} else {
				recordAuthCache("wait")
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-r.done:
			if !r.ownerCanceled {
				return r, r.err
			}
		}
	}

	r := &authResult{done: make(chan struct{})}
	limit := c.limit
	if limit == 0 {
		limit = authCacheTokensPerHost
	}
	if c.lru.Len() == limit {
		for e := c.lru.Back(); e != nil; e = e.Prev() {
			if e.Value.(tokenEntry).ready() {
				c.remove(e)
				if c.shared {
					recordAuthCache("token_eviction")
				}
				break
			}
		}
	}
	if c.lru.Len() < limit {
		if c.entries == nil {
			c.entries = make(map[authTokenKey]*list.Element)
		}
		c.entries[key] = c.lru.PushFront(tokenEntry{key: key, authResult: r})
	}
	c.mu.Unlock()

	err := errTokenFetchAborted
	var token fetchedToken
	// Release waiters even if the transport panics.
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if err == nil {
			r.token = "Bearer " + token.token
			r.expires = tokenExpiry(token.expiresIn, c.shared)
			r.expiresIn = token.expiresIn
			r.uncacheable = token.uncacheable
			if !c.shared {
				r.refreshToken = token.refreshToken
			}
		}
		if err != nil || token.uncacheable {
			if e := c.entries[key]; e != nil && e.Value.(tokenEntry).authResult == r {
				c.remove(e)
			}
		}
		r.err = err
		if ctxErr := ctx.Err(); ctxErr != nil {
			r.ownerCanceled = errors.Is(err, ctxErr) || errors.Is(err, context.Cause(ctx))
		}
		close(r.done)
	}()
	if c.shared {
		recordAuthCache("miss")
	}
	token, err = fetch()
	return r, err
}

var errTokenFetchAborted = errors.New("bearer token fetch aborted")

func tokenExpiry(seconds int, shared bool) time.Time {
	if !shared {
		if seconds <= 0 {
			return time.Time{}
		}
		return time.Now().Add(time.Duration(min(int64(seconds), (1<<63-1)/int64(time.Second))) * time.Second)
	}
	ttl := authCacheDefaultTTL
	if seconds > 0 {
		ttl = time.Duration(min(seconds, int(authCacheMaxTTL/time.Second))) * time.Second
	}
	return time.Now().Add(ttl - min(ttl/10, 30*time.Second))
}

func (c *tokenCache) peek(key authTokenKey) *authResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	if e == nil {
		return nil
	}
	r := e.Value.(tokenEntry).authResult
	if !r.ready() || r.expired() {
		return nil
	}
	c.lru.MoveToFront(e)
	return r
}

func (c *tokenCache) lookup(scope authScopeKey) (authTokenKey, *authResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key, ok := c.accepted[scope]
	if !ok {
		return authTokenKey{}, nil
	}
	e := c.entries[key]
	r := e.Value.(tokenEntry).authResult
	if r.expired() {
		c.remove(e)
		return authTokenKey{}, nil
	}
	c.lru.MoveToFront(e)
	recordAuthCache("hit")
	return key, r
}

func (c *tokenCache) accept(key authTokenKey, r *authResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if bound, ok := c.accepted[key.scope]; ok && bound != key {
		return
	}
	if e := c.entries[key]; e != nil && e.Value.(tokenEntry).authResult == r {
		if c.accepted == nil {
			c.accepted = make(map[authScopeKey]authTokenKey)
		}
		c.accepted[key.scope] = key
	}
}

func (c *tokenCache) invalidate(key authTokenKey, r *authResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[key]; e != nil && e.Value.(tokenEntry).authResult == r {
		c.remove(e)
	}
}

type bearerTokenKey struct{}
type skipCachedBearer struct{}

type bearerTokenUse struct {
	cache      *tokenCache
	key        authTokenKey
	result     *authResult
	preemptive bool
	reused     bool
	accept     bool
}

func (u bearerTokenUse) set(req *http.Request) {
	req.Header.Set("Authorization", u.result.token)
	*req = *req.WithContext(context.WithValue(req.Context(), bearerTokenKey{}, u))
}

func bearerTokenUsed(req *http.Request) (bearerTokenUse, bool) {
	u, ok := req.Context().Value(bearerTokenKey{}).(bearerTokenUse)
	return u, ok && req.Header.Get("Authorization") == u.result.token
}

func (h *authCacheHost) matches(req *http.Request) bool {
	origin := url.URL{Scheme: h.key.scheme, Host: h.key.host}
	same := sameOrigin(&origin, req.URL)
	schemeChange := !same && strings.EqualFold(origin.Host, req.URL.Host) &&
		((origin.Scheme == "http" && req.URL.Scheme == "https") || (origin.Scheme == "https" && req.URL.Scheme == "http"))
	return (same || schemeChange) && req.URL.User == nil && (req.Host == "" || strings.EqualFold(req.Host, req.URL.Host))
}

func registryPathMatches(base string, u *url.URL) bool {
	// Proxies may interpret escaped or non-canonical paths differently.
	if u.Opaque != "" || u.RawPath != "" || strings.ContainsAny(u.Path, `%\`) {
		return false
	}
	p := strings.TrimSuffix(u.Path, "/")
	if p == "" {
		p = "/"
	}
	if p != path.Clean(p) {
		return false
	}
	base = path.Join("/", base)
	return base == "/" || p == base || strings.HasPrefix(p, base+"/")
}
