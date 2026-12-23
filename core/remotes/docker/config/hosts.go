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

// Package config contains utilities for helping configure the Docker resolver
package config

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/pelletier/go-toml/v2"
	tomlu "github.com/pelletier/go-toml/v2/unstable"

	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/containerd/containerd/v2/internal/netpolicy"
)

// UpdateClientFunc is a function that lets you to amend http Client behavior used by registry clients.
type UpdateClientFunc func(client *http.Client) error

type hostConfig struct {
	scheme string
	host   string
	path   string

	capabilities docker.HostCapabilities

	caCerts     []string
	clientPairs [][2]string
	skipVerify  *bool

	dialTimeout *time.Duration
	dialAddr    string

	header http.Header

	// TODO: Add credential configuration (domain alias, username)
}

// HostClientInfo describes the registry host whose HTTP client is being configured.
type HostClientInfo struct {
	// Scheme is the configured URL scheme before any HTTPS-to-HTTP fallback.
	Scheme string
	// Host is the registry host (with optional port).
	Host string
	// Dialer has the dial settings of the client's transport, including any
	// hosts.toml dial_timeout. The transport dials through Dialer only when
	// dial_timeout is set. Otherwise the transport does not dial through
	// Dialer, and Dialer is a net.Dialer with the default settings.
	Dialer *net.Dialer
}

// URL returns the host's base URL with bare IPv6 addresses bracketed and IPv6
// zone identifiers percent-encoded.
func (i HostClientInfo) URL() string {
	return netpolicy.FormatTargetURL(i.Scheme, i.Host)
}

// HostOptions is used to configure registry hosts
type HostOptions struct {
	HostDir       func(string) (string, error)
	Credentials   func(host string) (string, string, error)
	DefaultTLS    *tls.Config
	DefaultScheme string
	// UpdateClient will be called after creating http.Client object, so clients can provide extra configuration
	//
	// For a host with a hosts.toml dial_addr, UpdateClient is called twice:
	// for the client used for requests to other hosts, such as token realms
	// and redirects, and for a client used for requests to the host itself.
	// The second client's transport is not an *http.Transport and goes to the
	// Unix socket. UpdateClient may wrap it but must keep it reachable through
	// Unwrap() http.RoundTripper, as pkg/httpdbg does, or the lookup fails.
	UpdateClient UpdateClientFunc
	// UpdateHostClient is called for each configured registry host with its
	// HostClientInfo and per-host HTTP client, before UpdateClient and any
	// HTTPS-to-HTTP fallback wrapper are applied. For a host with a
	// hosts.toml dial_addr, the client it receives is used only for requests
	// to other hosts, such as token realms and redirects. Requests to the
	// host itself go to the Unix socket. The function returned by
	// ConfigureHosts calls it once per host each time the function is called.
	// A resolver returned by docker.NewResolver calls that function once in
	// each of Resolve, Fetcher, and Pusher. When UpdateHostClient is set,
	// every host gets its own transport, client, and authorizer, UpdateClient
	// is called for each host, and returning an error fails the lookup.
	//
	// Callers using UpdateHostClient to screen registry hosts with
	// github.com/containerd/callscreen must create one callscreen.Policy per
	// host and reuse it each time UpdateHostClient is called for that host.
	// Callers must also set docker.ResolverOptions.DescriptorURLClient to an
	// *http.Client wrapped with a policy that permits only HTTPS to public IP
	// addresses. When DescriptorURLClient is nil, Descriptor.URLs outside
	// configured pull hosts use unscreened http.DefaultClient. In that case,
	// URLs matching a configured pull-capable mirror or hosts.toml server
	// override use that host's client.
	UpdateHostClient func(info HostClientInfo, client *http.Client) error
	AuthorizerOpts   []docker.AuthorizerOpt
}

type hostTransportKey struct {
	scheme         string // pre-fallback host.scheme
	host           string
	hasDialTimeout bool
	dialTimeout    time.Duration
	tls            string // host TLS file paths and skip_verify; empty if none
}

// ConfigureHosts creates a registry hosts function from the provided
// host creation options. The host directory can read hosts.toml or
// certificate files laid out in the Docker specific layout.
// If a `HostDir` function is not required, defaults are used.
func ConfigureHosts(ctx context.Context, options HostOptions) docker.RegistryHosts {
	mode := netpolicy.ModeFromContext(ctx)
	var (
		screener     *netpolicy.Screener
		transportsMu sync.Mutex
		transports   map[hostTransportKey]*netpolicy.ScreenedTransport
	)
	// When ctx carries an internal netpolicy mode, ConfigureHosts wraps each
	// host transport directly and does not call UpdateHostClient.
	if mode != netpolicy.ModeDisabled {
		screener = netpolicy.NewScreener(mode != netpolicy.ModeReportOnly)
		transports = make(map[hostTransportKey]*netpolicy.ScreenedTransport)
	}
	getScreenedTransport := func(host *hostConfig, explicitTLSFromHost bool) (*netpolicy.ScreenedTransport, error) {
		key := hostTransportKey{
			scheme:         host.scheme,
			host:           host.host,
			hasDialTimeout: host.dialTimeout != nil,
		}
		if host.dialTimeout != nil {
			key.dialTimeout = *host.dialTimeout
		}
		if explicitTLSFromHost {
			key.tls = fmt.Sprintf("%#v %#v", host.caCerts, host.clientPairs)
			if host.skipVerify != nil {
				key.tls += strconv.FormatBool(*host.skipVerify)
			}
		}

		transportsMu.Lock()
		if st, ok := transports[key]; ok {
			transportsMu.Unlock()
			return st, nil
		}
		transportsMu.Unlock()

		tlsConfig := &tls.Config{}
		if options.DefaultTLS != nil {
			tlsConfig = options.DefaultTLS.Clone()
		}
		if explicitTLSFromHost {
			if err := updateTLSConfigFromHost(tlsConfig, host); err != nil {
				return nil, err
			}
		}
		tr := docker.DefaultHTTPTransport(tlsConfig)
		st, err := screener.WrapTransport(tr, host.scheme, host.host, host.dialTimeout)
		if err != nil {
			return nil, wrapTransportError{err: err}
		}

		transportsMu.Lock()
		if existing, ok := transports[key]; ok {
			st = existing
		} else {
			transports[key] = st
		}
		transportsMu.Unlock()
		return st, nil
	}

	return func(refHost string) ([]docker.RegistryHost, error) {
		var hosts []hostConfig
		if options.HostDir != nil {
			dir, err := options.HostDir(refHost)
			if err != nil && !errdefs.IsNotFound(err) {
				return nil, err
			}
			if dir != "" {
				log.G(ctx).WithField("dir", dir).Debug("loading host directory")
				hosts, err = loadHostDir(ctx, dir)
				if err != nil {
					return nil, err
				}
			}
		}

		// If hosts was not set, add a default host
		// NOTE: Check nil here and not empty, the host may be
		// intentionally configured to not have any endpoints
		if hosts == nil {
			hosts = make([]hostConfig, 1)
		}
		if len(hosts) > 0 && hosts[len(hosts)-1].host == "" {
			if refHost == "docker.io" {
				hosts[len(hosts)-1].scheme = "https"
				hosts[len(hosts)-1].host = "registry-1.docker.io"
			} else if docker.IsLocalhost(refHost) {
				hosts[len(hosts)-1].host = refHost
				if options.DefaultScheme == "" {
					_, port, _ := net.SplitHostPort(refHost)
					if port == "" || port == "443" {
						// If port is default or 443, only use https
						hosts[len(hosts)-1].scheme = "https"
					} else {
						// HTTP fallback logic will be used when protocol is ambiguous
						hosts[len(hosts)-1].scheme = "http"
					}

					// When port is 80, protocol is not ambiguous
					if port != "80" {
						// Skipping TLS verification for localhost
						var skipVerify = true
						hosts[len(hosts)-1].skipVerify = &skipVerify
					}
				} else {
					hosts[len(hosts)-1].scheme = options.DefaultScheme
				}
			} else {
				hosts[len(hosts)-1].host = refHost
				if options.DefaultScheme != "" {
					hosts[len(hosts)-1].scheme = options.DefaultScheme
				} else {
					hosts[len(hosts)-1].scheme = "https"
				}
			}
			hosts[len(hosts)-1].path = "/v2"
			hosts[len(hosts)-1].capabilities = docker.HostCapabilityPull | docker.HostCapabilityResolve | docker.HostCapabilityPush | docker.HostCapabilityReferrers
		}

		// tlsConfigured indicates that TLS was configured and HTTP endpoints should
		// attempt to use the TLS configuration before falling back to HTTP
		tlsConfigured := options.DefaultTLS != nil

		useSharedClient := screener == nil && options.UpdateHostClient == nil

		buildHostAuthorizer := func(c *http.Client, header http.Header, hasHostOverride bool) docker.Authorizer {
			authOpts := make([]docker.AuthorizerOpt, 0, len(options.AuthorizerOpts)+3)
			if useSharedClient && !hasHostOverride {
				authOpts = append(authOpts, docker.WithAuthClient(c))
			}
			if options.Credentials != nil {
				authOpts = append(authOpts, docker.WithAuthCreds(options.Credentials))
			}
			authOpts = append(authOpts, options.AuthorizerOpts...)
			if hasHostOverride && len(header) != 0 {
				authOpts = append(authOpts, docker.WithAuthHeader(header))
			}
			if hasHostOverride || !useSharedClient {
				authOpts = append(authOpts, docker.WithAuthClient(c))
			}
			return docker.NewDockerAuthorizer(authOpts...)
		}
		var (
			defaultTransport *http.Transport
			sharedClient     *http.Client
			sharedAuthorizer docker.Authorizer
		)
		if screener == nil {
			defaultTLSConfig := options.DefaultTLS
			if defaultTLSConfig == nil {
				defaultTLSConfig = &tls.Config{}
			}
			defaultTransport = docker.DefaultHTTPTransport(defaultTLSConfig)
			if useSharedClient {
				sharedClient = &http.Client{
					Transport: defaultTransport,
				}
				if options.UpdateClient != nil {
					if err := options.UpdateClient(sharedClient); err != nil {
						return nil, err
					}
				}
				sharedAuthorizer = buildHostAuthorizer(sharedClient, nil, false)
			}
		}

		buildHostClient := func(host *hostConfig, explicitTLSFromHost bool) (*http.Client, bool, error) {
			if screener != nil {
				st, err := getScreenedTransport(host, explicitTLSFromHost)
				if err != nil {
					if _, ok := errors.AsType[wrapTransportError](err); ok {
						hostEntry := formatHostEntry(host.scheme, host.host)
						log.G(ctx).WithError(err).WithFields(log.Fields{
							"host":     hostEntry,
							"registry": refHost,
						}).Warnf("skipping malformed host entry %q for registry %q", hostEntry, refHost)
						return nil, true, nil
					}
					return nil, false, err
				}
				c := &http.Client{}
				if err := st.Attach(c, options.UpdateClient); err != nil {
					return nil, false, err
				}
				return c, false, nil
			}

			var c http.Client
			if sharedClient != nil {
				c = *sharedClient
			}
			var dialer *net.Dialer
			if options.UpdateHostClient != nil || host.dialTimeout != nil {
				dialer = &net.Dialer{
					Timeout:       30 * time.Second,
					KeepAlive:     30 * time.Second,
					FallbackDelay: 300 * time.Millisecond,
				}
				if host.dialTimeout != nil {
					dialer.Timeout = *host.dialTimeout
				}
			}
			// A dial_addr host gets its own transport, so that UpdateClient
			// does not wrap the shared transport a second time.
			if options.UpdateHostClient != nil || explicitTLSFromHost || host.dialTimeout != nil || host.dialAddr != "" {
				tr := defaultTransport.Clone()
				if explicitTLSFromHost {
					if err := updateTLSConfigFromHost(tr.TLSClientConfig, host); err != nil {
						return nil, false, err
					}
				}
				if host.dialTimeout != nil {
					tr.DialContext = dialer.DialContext
				}
				c.Transport = tr
			}
			if options.UpdateHostClient != nil {
				info := HostClientInfo{
					Scheme: host.scheme,
					Host:   host.host,
					Dialer: dialer,
				}
				if err := options.UpdateHostClient(info, &c); err != nil {
					return nil, false, err
				}
			}
			if options.UpdateClient != nil {
				if err := options.UpdateClient(&c); err != nil {
					return nil, false, err
				}
			}
			return &c, false, nil
		}

		rhosts := make([]docker.RegistryHost, 0, len(hosts))
		for _, host := range hosts {
			var rhost docker.RegistryHost
			// Allow setting for each host as well
			explicitTLSFromHost := host.caCerts != nil || host.clientPairs != nil || host.skipVerify != nil
			explicitTLS := tlsConfigured || explicitTLSFromHost
			hasHostOverride := explicitTLSFromHost || host.dialTimeout != nil || host.dialAddr != "" || len(host.header) != 0

			if useSharedClient && !hasHostOverride {
				rhost.Client = sharedClient
				rhost.Authorizer = sharedAuthorizer
			} else {
				c, skip, err := buildHostClient(&host, explicitTLSFromHost)
				if err != nil {
					return nil, err
				}
				if skip {
					continue
				}
				if host.dialAddr != "" {
					if err := routeHostToSocket(c, &host, explicitTLSFromHost, options); err != nil {
						return nil, err
					}
				}
				rhost.Client = c
				rhost.Authorizer = buildHostAuthorizer(c, host.header, hasHostOverride)
			}

			// When TLS has been configured for the operation or host and
			// the protocol from the port number is ambiguous, use the
			// docker.NewHTTPFallback roundtripper to catch TLS errors and re-attempt the
			// request as http. This allows preference for https when configured but
			// also catches TLS errors early enough in the request to avoid sending
			// the request twice or consuming the request body.
			if host.scheme == "http" && explicitTLS {
				_, port, _ := net.SplitHostPort(host.host)
				if port != "80" {
					log.G(ctx).WithField("host", host.host).Info("host will try HTTPS first since it is configured for HTTP with a TLS configuration, consider changing host to HTTPS or removing unused TLS configuration")
					host.scheme = "https"
					rhost.Client.Transport = docker.NewHTTPFallback(rhost.Client.Transport)
				}
			}

			rhost.Scheme = host.scheme
			rhost.Host = host.host
			rhost.Path = host.path
			rhost.Capabilities = host.capabilities
			rhost.Header = host.header
			rhosts = append(rhosts, rhost)
		}

		return rhosts, nil
	}
}

// routeHostToSocket makes c, the client of a dial_addr host, send requests for
// the host itself to its Unix socket. Requests for other hosts, such as token
// realms and redirects, keep the transport c has: the one a host without
// dial_addr gets, screened by the destination policy or the hooks.
func routeHostToSocket(c *http.Client, host *hostConfig, explicitTLSFromHost bool, options HostOptions) error {
	socket, err := newSocketTransport(host, explicitTLSFromHost, options.DefaultTLS)
	if err != nil {
		return err
	}
	sc := &http.Client{Transport: socket}
	if options.UpdateClient != nil {
		if err := options.UpdateClient(sc); err != nil {
			return err
		}
	}
	if !netpolicy.Wraps(sc.Transport, socket) {
		return fmt.Errorf("dial_addr for host %q: UpdateClient replaced the Unix socket transport (%T) without wrapping it", host.host, sc.Transport)
	}
	c.Transport = newSocketRouter(host.host, sc.Transport, c.Transport)
	return nil
}

// newSocketTransport returns the transport that sends requests for a dial_addr
// host to its Unix socket. It ignores the proxy environment variables.
func newSocketTransport(host *hostConfig, explicitTLSFromHost bool, defaultTLS *tls.Config) (*socketTransport, error) {
	tlsConfig := &tls.Config{}
	if defaultTLS != nil {
		tlsConfig = defaultTLS.Clone()
	}
	if explicitTLSFromHost {
		if err := updateTLSConfigFromHost(tlsConfig, host); err != nil {
			return nil, err
		}
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	if host.dialTimeout != nil {
		dialer.Timeout = *host.dialTimeout
	}
	addr := host.dialAddr
	tr := docker.DefaultHTTPTransport(tlsConfig)
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", addr)
	}
	return &socketTransport{tr: tr}, nil
}

// socketTransport hides the *http.Transport of a dial_addr host, so that
// UpdateClient can wrap it but cannot change where it dials.
type socketTransport struct {
	tr *http.Transport
}

func (s *socketTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return s.tr.RoundTrip(req)
}

// CloseIdleConnections lets http.Client.CloseIdleConnections reach the
// transport.
func (s *socketTransport) CloseIdleConnections() {
	s.tr.CloseIdleConnections()
}

// socketRouter is the transport of a dial_addr host. Requests for the host
// itself go to socket, which wraps its socketTransport, and are not screened
// by the destination policy. Requests for any other host, such as a token
// realm or a redirect target, go to other, the transport a host without
// dial_addr would use.
type socketRouter struct {
	hostname string // host name of the host entry, without port or IPv6 brackets
	port     string // port of the host entry, or empty if it has none
	socket   http.RoundTripper
	other    http.RoundTripper
}

func newSocketRouter(host string, socket, other http.RoundTripper) *socketRouter {
	u := url.URL{Host: host}
	return &socketRouter{hostname: u.Hostname(), port: u.Port(), socket: socket, other: other}
}

func (r *socketRouter) RoundTrip(req *http.Request) (*http.Response, error) {
	if r.isHost(req.URL) {
		return r.socket.RoundTrip(req)
	}
	return r.other.RoundTrip(req)
}

// isHost reports whether u is on the dial_addr host: it has the same host
// name, ignoring the case of ASCII letters as DNS does, and the same port. A
// port missing on either side is the default port of u's scheme. The host
// "example.com" therefore matches "https://example.com:443" and, for the
// HTTPS-to-HTTP fallback, both "https://example.com" and "http://example.com".
func (r *socketRouter) isHost(u *url.URL) bool {
	defaultPort := "80"
	if u.Scheme == "https" {
		defaultPort = "443"
	}
	return equalASCIIFold(u.Hostname(), r.hostname) &&
		cmp.Or(u.Port(), defaultPort) == cmp.Or(r.port, defaultPort)
}

// equalASCIIFold reports whether a and b are equal, ignoring the case of
// ASCII letters. strings.EqualFold also matches some non-ASCII letters with
// ASCII ones, such as U+212A (Kelvin sign) with "k".
func equalASCIIFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// CloseIdleConnections lets http.Client.CloseIdleConnections reach both
// transports, including through wrappers that UpdateClient added.
func (r *socketRouter) CloseIdleConnections() {
	for _, rt := range []http.RoundTripper{r.socket, r.other} {
		closeIdleConnections(rt)
	}
}

// closeIdleConnections calls CloseIdleConnections on rt or, if rt does not
// have that method, on the closest transport that rt wraps through a chain of
// Unwrap() http.RoundTripper methods and that has it.
func closeIdleConnections(rt http.RoundTripper) {
	const maxUnwrapDepth = 16
	for range maxUnwrapDepth + 1 {
		switch t := rt.(type) {
		case interface{ CloseIdleConnections() }:
			t.CloseIdleConnections()
			return
		case interface{ Unwrap() http.RoundTripper }:
			rt = t.Unwrap()
		default:
			return
		}
	}
}

type wrapTransportError struct {
	err error
}

func (e wrapTransportError) Error() string { return e.err.Error() }

func (e wrapTransportError) Unwrap() error { return e.err }

func formatHostEntry(scheme, host string) string {
	if scheme == "" {
		return host
	}
	return scheme + "://" + host
}

func updateTLSConfigFromHost(tlsConfig *tls.Config, host *hostConfig) error {
	if host.skipVerify != nil {
		tlsConfig.InsecureSkipVerify = *host.skipVerify
	}

	if host.caCerts != nil {
		if tlsConfig.RootCAs == nil {
			rootPool, err := x509.SystemCertPool()
			if err != nil {
				return fmt.Errorf("unable to initialize cert pool: %w", err)
			}
			tlsConfig.RootCAs = rootPool
		}
		for _, f := range host.caCerts {
			data, err := os.ReadFile(f)
			if err != nil {
				return fmt.Errorf("unable to read CA cert %q: %w", f, err)
			}
			if !tlsConfig.RootCAs.AppendCertsFromPEM(data) {
				return fmt.Errorf("unable to load CA cert %q", f)
			}
		}
	}

	for _, pair := range host.clientPairs {
		certPEMBlock, err := os.ReadFile(pair[0])
		if err != nil {
			return fmt.Errorf("unable to read CERT file %q: %w", pair[0], err)
		}
		var keyPEMBlock []byte
		if pair[1] != "" {
			keyPEMBlock, err = os.ReadFile(pair[1])
			if err != nil {
				return fmt.Errorf("unable to read CERT file %q: %w", pair[1], err)
			}
		} else {
			// Load key block from same PEM file
			keyPEMBlock = certPEMBlock
		}
		cert, err := tls.X509KeyPair(certPEMBlock, keyPEMBlock)
		if err != nil {
			return fmt.Errorf("failed to load X509 key pair: %w", err)
		}
		tlsConfig.Certificates = append(tlsConfig.Certificates, cert)
	}

	return nil
}

// HostDirFromRoot returns a function which finds a host directory
// based at the given root.
func HostDirFromRoot(root string) func(string) (string, error) {
	return func(host string) (string, error) {
		for _, p := range hostPaths(root, host) {
			if _, err := os.Stat(p); err == nil {
				return p, nil
			} else if !os.IsNotExist(err) {
				return "", err
			}
		}
		return "", errdefs.ErrNotFound
	}
}

// hostDirectory converts ":port" to "_port_" in directory names
func hostDirectory(host string) string {
	idx := strings.LastIndex(host, ":")
	if idx > 0 {
		return host[:idx] + "_" + host[idx+1:] + "_"
	}
	return host
}

func loadHostDir(ctx context.Context, hostsDir string) ([]hostConfig, error) {
	b, err := os.ReadFile(filepath.Join(hostsDir, "hosts.toml"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}

	if len(b) == 0 {
		// If hosts.toml does not exist, fallback to checking for
		// certificate files based on Docker's certificate file
		// pattern (".crt", ".cert", ".key" files)
		return loadCertFiles(ctx, hostsDir)
	}

	hosts, err := parseHostsFile(hostsDir, b)
	if err != nil {
		// A file that sets dial_addr must not fall back to the default host,
		// which would reach the registry over TCP instead of the socket.
		if setsDialAddr(b) {
			return nil, fmt.Errorf("failed to decode %s: %w", filepath.Join(hostsDir, "hosts.toml"), err)
		}
		log.G(ctx).WithError(err).Errorf("failed to decode %s", filepath.Join(hostsDir, "hosts.toml"))
		// Fallback to checking certificate files
		return loadCertFiles(ctx, hostsDir)
	}

	return hosts, nil
}

// setsDialAddr reports whether the hosts.toml content b sets dial_addr at the
// top level or in a host table. If b is not valid TOML, it reports whether b
// contains the text "dial_addr".
func setsDialAddr(b []byte) bool {
	var c struct {
		DialAddr any            `toml:"dial_addr"`
		Hosts    map[string]any `toml:"host"`
	}
	if err := toml.Unmarshal(b, &c); err != nil {
		return bytes.Contains(b, []byte("dial_addr"))
	}
	if c.DialAddr != nil {
		return true
	}
	for _, h := range c.Hosts {
		if t, ok := h.(map[string]any); ok {
			if _, ok := t["dial_addr"]; ok {
				return true
			}
		}
	}
	return false
}

type hostFileConfig struct {
	// Capabilities determine what operations a host is
	// capable of performing. Allowed values
	//  - pull
	//  - resolve
	//  - push
	Capabilities []string `toml:"capabilities"`

	// CACert are the public key certificates for TLS
	// Accepted types
	// - string - Single file with certificate(s)
	// - []string - Multiple files with certificates
	CACert any `toml:"ca"`

	// Client keypair(s) for TLS with client authentication
	// Accepted types
	// - string - Single file with public and private keys
	// - []string - Multiple files with public and private keys
	// - [][2]string - Multiple keypairs with public and private keys in separate files
	Client any `toml:"client"`

	// SkipVerify skips verification of the server's certificate chain
	// and host name. This should only be used for testing or in
	// combination with other methods of verifying connections.
	SkipVerify *bool `toml:"skip_verify"`

	// Header are additional header files to send to the server
	Header map[string]any `toml:"header"`

	// OverridePath indicates the API root endpoint is defined in the URL
	// path rather than by the API specification.
	// This may be used with non-compliant OCI registries to override the
	// API root endpoint.
	OverridePath bool `toml:"override_path"`

	// DialTimeout is the maximum amount of time a dial will wait for
	// a connect to complete.
	DialTimeout string `toml:"dial_timeout"`

	// DialAddr makes connections to this host go to a Unix domain socket
	// instead of TCP, e.g. "unix:///run/registry.sock". Not supported on Windows.
	// It is a pointer so that an empty value is rejected rather than ignored.
	DialAddr *string `toml:"dial_addr"`

	// TODO: Credentials: helper? name? username? alternate domain? token?
}

func parseHostsFile(baseDir string, b []byte) ([]hostConfig, error) {
	orderedHosts, err := getSortedHosts(b)
	if err != nil {
		return nil, err
	}

	c := struct {
		hostFileConfig
		// Server specifies the default server. When `host` is
		// also specified, those hosts are tried first.
		Server string `toml:"server"`
		// HostConfigs store the per-host configuration
		HostConfigs map[string]hostFileConfig `toml:"host"`
	}{}

	var (
		hosts []hostConfig
	)

	if err := toml.Unmarshal(b, &c); err != nil {
		return nil, err
	}

	// Parse hosts array
	for _, host := range orderedHosts {
		config := c.HostConfigs[host]

		parsed, err := parseHostConfig(host, baseDir, config)
		if err != nil {
			return nil, err
		}
		hosts = append(hosts, parsed)
	}

	// Parse root host config and append it as the last element
	parsed, err := parseHostConfig(c.Server, baseDir, c.hostFileConfig)
	if err != nil {
		return nil, err
	}
	hosts = append(hosts, parsed)

	return hosts, nil
}

func parseHostConfig(server string, baseDir string, config hostFileConfig) (hostConfig, error) {
	var (
		result = hostConfig{}
		err    error
	)

	if server != "" {
		if !strings.HasPrefix(server, "http") {
			server = "https://" + server
		}
		u, err := url.Parse(server)
		if err != nil {
			return hostConfig{}, fmt.Errorf("unable to parse server %v: %w", server, err)
		}
		result.scheme = u.Scheme
		result.host = u.Host
		if len(u.Path) > 0 {
			u.Path = path.Clean(u.Path)
			if !strings.HasSuffix(u.Path, "/v2") && !config.OverridePath {
				u.Path = u.Path + "/v2"
			}
		} else if !config.OverridePath {
			u.Path = "/v2"
		}
		result.path = u.Path
	}

	result.skipVerify = config.SkipVerify

	if len(config.Capabilities) > 0 {
		for _, c := range config.Capabilities {
			switch strings.ToLower(c) {
			case "pull":
				result.capabilities |= docker.HostCapabilityPull
			case "resolve":
				result.capabilities |= docker.HostCapabilityResolve
			case "push":
				result.capabilities |= docker.HostCapabilityPush
			case "referrers":
				result.capabilities |= docker.HostCapabilityReferrers
			default:
				return hostConfig{}, fmt.Errorf("unknown capability %v", c)
			}
		}
	} else {
		result.capabilities = docker.HostCapabilityPull | docker.HostCapabilityResolve | docker.HostCapabilityPush | docker.HostCapabilityReferrers
	}

	if config.CACert != nil {
		switch cert := config.CACert.(type) {
		case string:
			result.caCerts = []string{makeAbsPath(cert, baseDir)}
		case []any:
			result.caCerts, err = makeStringSlice(cert, func(p string) string {
				return makeAbsPath(p, baseDir)
			})
			if err != nil {
				return hostConfig{}, err
			}
		default:
			return hostConfig{}, fmt.Errorf("invalid type %v for \"ca\"", cert)
		}
	}

	if config.Client != nil {
		switch client := config.Client.(type) {
		case string:
			result.clientPairs = [][2]string{{makeAbsPath(client, baseDir), ""}}
		case []any:
			// []string or [][2]string
			for _, pairs := range client {
				switch p := pairs.(type) {
				case string:
					result.clientPairs = append(result.clientPairs, [2]string{makeAbsPath(p, baseDir), ""})
				case []any:
					slice, err := makeStringSlice(p, func(s string) string {
						return makeAbsPath(s, baseDir)
					})
					if err != nil {
						return hostConfig{}, err
					}
					if len(slice) != 2 {
						return hostConfig{}, fmt.Errorf("invalid pair %v for \"client\"", p)
					}

					var pair [2]string
					copy(pair[:], slice)
					result.clientPairs = append(result.clientPairs, pair)
				default:
					return hostConfig{}, fmt.Errorf("invalid type %T for \"client\"", p)
				}
			}
		default:
			return hostConfig{}, fmt.Errorf("invalid type %v for \"client\"", client)
		}
	}

	if config.Header != nil {
		header := http.Header{}
		for key, ty := range config.Header {
			switch value := ty.(type) {
			case string:
				header[key] = []string{value}
			case []any:
				header[key], err = makeStringSlice(value, nil)
				if err != nil {
					return hostConfig{}, err
				}
			default:
				return hostConfig{}, fmt.Errorf("invalid type %v for header %q", ty, key)
			}
		}
		result.header = header
	}

	if config.DialTimeout != "" {
		dialTimeout, err := time.ParseDuration(config.DialTimeout)
		if err != nil {
			return hostConfig{}, err
		}
		result.dialTimeout = &dialTimeout
	}

	if config.DialAddr != nil {
		addr, err := parseDialAddr(*config.DialAddr)
		if err != nil {
			return hostConfig{}, err
		}
		result.dialAddr = addr
	}

	return result, nil
}

// parseDialAddr returns the socket path from a "unix:///absolute/path" dial_addr.
// Only pathname sockets are accepted: abstract sockets ("unix://@name") have no
// filesystem permissions and are reachable from anywhere in the network
// namespace (see CVE-2020-15257).
func parseDialAddr(raw string) (string, error) {
	// Windows is out of scope until there is a use case and design for it, see
	// https://github.com/containerd/containerd/issues/14224.
	if runtime.GOOS == "windows" {
		return "", fmt.Errorf("dial_addr is not supported on Windows: %q", raw)
	}
	addr, ok := strings.CutPrefix(raw, "unix://")
	if !ok || !filepath.IsAbs(addr) || addr != filepath.Clean(addr) || addr == "/" || strings.ContainsAny(addr, "?#") {
		return "", fmt.Errorf("dial_addr %q must be \"unix://\" followed by a clean absolute socket path, e.g. \"unix:///run/registry.sock\" (abstract sockets are not supported)", raw)
	}
	return addr, nil
}

// getSortedHosts returns the list of hosts in the order are they defined in the file.
func getSortedHosts(b []byte) ([]string, error) {
	var hostsInOrder []string

	// Use toml unstable package for directly parsing toml
	// See https://github.com/pelletier/go-toml/discussions/801#discussioncomment-7083586
	p := tomlu.Parser{}
	p.Reset(b)

	var host string
	// iterate over all top level expressions
	for p.NextExpression() {
		e := p.Expression()

		if e.Kind != tomlu.Table {
			continue
		}

		// Let's look at the key. It's an iterator over the multiple dotted parts of the key.
		var parts []string
		for it := e.Key(); it.Next(); {
			parts = append(parts, string(it.Node().Data))
		}

		// only consider keys that look like `hosts.XXX`
		// and skip subtables such as `hosts.XXX.header`
		if len(parts) < 2 || parts[0] != "host" || parts[1] == host {
			continue
		}

		host = parts[1]
		hostsInOrder = append(hostsInOrder, host)
	}

	return hostsInOrder, nil
}

// makeStringSlice is a helper func to convert from []any to []string.
// Additionally an optional cb func may be passed to perform string mapping.
func makeStringSlice(slice []any, cb func(string) string) ([]string, error) {
	out := make([]string, len(slice))
	for i, value := range slice {
		str, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("unable to cast %v to string", value)
		}

		if cb != nil {
			out[i] = cb(str)
		} else {
			out[i] = str
		}
	}
	return out, nil
}

func makeAbsPath(p string, base string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(base, p)
}

// loadCertsDir loads certs from certsDir like "/etc/docker/certs.d" .
// Compatible with Docker file layout
//   - files ending with ".crt" are treated as CA certificate files
//   - files ending with ".cert" are treated as client certificates, and
//     files with the same name but ending with ".key" are treated as the
//     corresponding private key.
//     NOTE: If a ".key" file is missing, this function will just return
//     the ".cert", which may contain the private key. If the ".cert" file
//     does not contain the private key, the caller should detect and error.
func loadCertFiles(ctx context.Context, certsDir string) ([]hostConfig, error) {
	fs, err := os.ReadDir(certsDir)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	hosts := make([]hostConfig, 1)
	for _, f := range fs {
		if f.IsDir() {
			continue
		}
		if strings.HasSuffix(f.Name(), ".crt") {
			hosts[0].caCerts = append(hosts[0].caCerts, filepath.Join(certsDir, f.Name()))
		}
		if strings.HasSuffix(f.Name(), ".cert") {
			var pair [2]string
			certFile := f.Name()
			pair[0] = filepath.Join(certsDir, certFile)
			// Check if key also exists
			keyFile := filepath.Join(certsDir, certFile[:len(certFile)-5]+".key")
			if _, err := os.Stat(keyFile); err == nil {
				pair[1] = keyFile
			} else if !os.IsNotExist(err) {
				return nil, err
			}
			hosts[0].clientPairs = append(hosts[0].clientPairs, pair)
		}
	}
	return hosts, nil
}
