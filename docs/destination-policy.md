# Destination Policy

Pulling or pushing a container image is a network procedure involving multiple HTTP requests. This includes authenticating, tag resolution, retrieving objects such as an index, manifest, and config, and retrieving individual layers. Some of these requests follow URLs supplied by the registry or image: HTTP redirects, `WWW-Authenticate` token realms, upload `Location` headers, and layer URLs embedded in a manifest (`Descriptor.URLs`).

By default, containerd enforces a destination policy on these outbound requests to prevent server-side request forgery (SSRF) and protocol downgrades. The policy checks each request's **IP address class** and **URL scheme**. Every IP address is classified into one of eight classes (Public, Private, Loopback, Link-local, Carrier-grade NAT, Metadata, Testing, or Reserved). When containerd pulls or pushes an image, it keeps track of the classification and scheme of the first responding IP address used for the pull or push (generally the registry's address, or a configured mirror). For the rest of that pull or push:

- **Public IPs and the registry's own IP class are allowed**, regardless of hostname. For example, a public registry (`registry-1.docker.io`) can redirect to a public auth server (`auth.docker.io`) or CDN, and a private registry (`10.0.0.0/8`) can redirect to another private IP (`192.168.0.0/16`) or to a public IP.
- **Other non-public IP classes are blocked.** A public registry cannot redirect to a private IP, and a private registry cannot redirect to loopback (`127.0.0.1`), link-local, or a cloud metadata endpoint (`169.254.169.254`).
- **HTTPS cannot downgrade to HTTP.** An `https://` registry cannot redirect or point to an `http://` URL.
- **External layer URLs require HTTPS to a public IP.** A layer URL embedded in an image manifest (`Descriptor.URLs`) on another host is only allowed over `https://` to a public IP; if denied, containerd falls back to fetching the layer from the registry's `/blobs/` endpoint.

## Rules

### IP Address Classes

Metadata endpoints (such as cloud instance metadata and container or pod credential endpoints) are isolated from link-local, carrier-grade NAT, and private classes. See the [`github.com/containerd/callscreen`](https://github.com/containerd/callscreen) documentation for the full list of CIDR prefixes for each class.

- **Per-host tracking:** The allowed IP address class is tracked separately for the registry named in the image reference and for each configured mirror.
- **Learning a host's class:** For each host, the IP address class of the first responding address becomes that host's allowed class for that operation without operator configuration. That allowed class can be any of the eight classes, including metadata.
- **Failed initial requests:** If a direct request to a registry named by hostname fails before receiving an HTTP response (for example, a failed TLS handshake), that hostname's IP address class is not recorded. The hostname stays exempt from the IP address class check until a direct request to it receives an HTTP response.
- **Whole-class matching:** Rules apply to whole IP address classes and ignore ports. Hops between different non-public classes (for example, `10.0.0.0/8` to `100.64.0.0/10` or `198.18.0.0/15`) are denied.

### Schemes

Requests must use `https` unless the registry endpoint uses `http` or the image reference names a localhost address on a port other than `443` (for example, `localhost:5000` or `127.0.0.1:5000`, which allow plain HTTP and loopback IP addresses without operator configuration). A `localhost` reference without a port or on port `443` uses `https` with loopback IP addresses allowed. Requests to `http://` URLs returned by `https://` endpoints in redirects, `WWW-Authenticate` realms, upload `Location` headers, or image-supplied layer URLs are denied even when `HTTPS_PROXY` or `HTTP_PROXY` is set.

### Scope, Proxies, and Errors

- **Per-operation scope:** Destination policy state is created per CRI pull and per Transfer RPC. A registry hostname's recorded IP address class applies only to that operation.
- **Proxies:** Requests routed through a configured HTTP, HTTPS, or SOCKS5 (`socks5://` and `socks5h://`) proxy receive scheme checks only because the proxy opens the destination connection. Proxied requests leave the registry hostname's IP address class unrecorded.
- **Unix socket hosts:** Requests for a host with a `hosts.toml` [`dial_addr`](./hosts.md#dial_addr-field) go to its Unix socket and are not screened, because there is no IP address to classify. Requests from that host's client for other hosts, such as token realms and redirects, are screened. Requests over the socket leave the host's IP address class unrecorded, as proxied requests do, so the other hosts must resolve to public IP addresses. The exception is a host named by an IP address literal, whose class is known without a connection.
- **Error mapping:** Requests denied directly by the destination policy fail with gRPC `FailedPrecondition` on Transfer and CRI endpoints. Fallback paths (such as digest pulls falling back from `/manifests/` to `/blobs/`, image-supplied layer URL fallback, or multi-host mirror fallback) may return gRPC `NotFound` or another fallback error.

### Image-Supplied Layer URLs

containerd fetches an image-supplied layer URL with the HTTP client of a configured host when all of the following are true:

- The host has the `pull` capability.
- The host has the hostname and port of the registry named in the image reference.
- For a `docker.io` reference, the host's hostname can also be `registry-1.docker.io`.
- The URL has the same scheme, hostname, and port as the host.

When destination policy screening is active, containerd strips sensitive headers from every other layer URL and checks it against a policy that permits only `https` to public IP addresses. This includes URLs on a configured mirror, on a `hosts.toml` `server` override with another hostname or port, or on the registry's hostname with another scheme or port. Under enforcement, containerd blocks requests that the policy does not allow. In report-only mode, containerd logs any denials that would have occurred with enforcement turned on, but does not actually block any requests.

When an image-supplied layer URL is denied by the destination policy, containerd logs warnings, tries any remaining layer URLs, and falls back to the configured hosts' `/manifests/` or `/blobs/` endpoints. Entries that return HTTP 404 also continue to remaining entries and fall back. Other fetch errors stop immediately and are returned to the caller. If fallback endpoints return HTTP 404, containerd returns `NotFound`.

## Configuration

- **Transfer service:** Set `enforce_destination_policy = false` under `[plugins."io.containerd.transfer.v1.local"]` for daemon transfer-service operations (including CRI transfer-service pulls and `ctr images pull` and `ctr images push` without `--local`).
- **Local CRI pulls:** Set `enforce_local_pull_destination_policy = false` under `[plugins."io.containerd.cri.v1.images"]` for local CRI image pulls (`use_local_image_pull = true` or legacy fallback).
- **Client-side `ctr`:** Client-side `ctr` commands enforce the destination policy by default and accept `--disable-local-destination-policy` to turn it off.

Setting either daemon option to `false` selects report-only mode (which logs warnings and allows requests; the daemon does not have a fully-off state).

Under enforcement, containerd logs denials at warning level (`destination policy: callscreen: blocked ...`) and returns an error containing `destination policy:` with the HTTP method, sanitized URL, and `callscreen` reason:

```text
failed to do request: destination policy: Head "http://127.0.0.1:1/x?token=%5BREDACTED%5D": callscreen: blocked http://127.0.0.1:1/x?token=%5BREDACTED%5D: scheme not permitted
failed to do request: destination policy: Head "http://10.0.0.1/x?token=%5BREDACTED%5D": dial tcp 10.0.0.1:80: callscreen: blocked 10.0.0.1 port 80 (private): class not permitted
```

In report-only mode, containerd allows the request and logs a warning:

```text
destination policy (report-only): request allowed; would be denied under enforcement: <url>: scheme not permitted
destination policy (report-only): request allowed; would be denied under enforcement: <addr> port <port> (<class>): class not permitted
```

## Topologies Affected by Default Enforcement

The following topologies trigger destination policy denials under enforcement:

1. **HTTPS registries returning `http://` URLs (such as misconfigured TLS-terminating proxies or load balancers):** Requests to `http://` URLs returned by `https://` endpoints in redirects, `WWW-Authenticate` realms, upload `Location` headers, or image-supplied layer URLs are denied even when `HTTPS_PROXY` or `HTTP_PROXY` is set. Registries behind a TLS-terminating proxy work normally when all returned URLs use `https://` or relative paths.
2. **Internal registries crossing IP address classes:** When a registry is in one non-public IP address class (for example, RFC 1918 or IPv6 ULA `fc00::/7`) and its auth server, redirect target, upload target, or blob storage resolves to a different non-public class (such as `100.64.0.0/10`, loopback, `198.18.0.0/15`, link-local, or metadata), those requests are denied.
3. **Public-IP registries with private auth or blob backends:** When a registry responds on public IP addresses and its auth server or blob storage resolves to private RFC 1918 addresses, those requests are denied.
4. **Dual-stack registries serving IPv4 RFC 1918 and IPv6 Global Unicast:** When a dual-stack registry responds over IPv6 Global Unicast (`2000::/3`, public) first, subsequent IPv4 RFC 1918 hops are denied.
5. **`HTTPS_PROXY` combined with `NO_PROXY` private backends:** Proxied requests leave the registry hostname's IP address class unrecorded. Subsequent direct `NO_PROXY` requests to other hostnames are denied if they resolve to private addresses.
6. **Image-supplied layer URLs on another server using `http` or non-public IPs:** Layer URLs on any server other than the registry named in the image reference (including mirrors, `hosts.toml` `server` overrides on another hostname or port, or the registry hostname on another port) require `https` to a public IP address. Denied URLs fall back to remaining layer URLs and then to the configured `/blobs/` endpoint.

## Security Boundaries and Network Controls

The destination policy enforces scheme and IP address class rules only. containerd connects to the registry named in the image reference requested by the gRPC client or orchestrator. Restricting which registries tenants may reference belongs in admission control (such as Kubernetes admission control).

Operators should maintain host and network egress controls that restrict untrusted outbound and sensitive internal destinations where possible, especially when using an HTTP, HTTPS, or SOCKS5 proxy where requests receive scheme checks only.

## Go Library Usage

Go library callers do not enforce the destination policy by default:

- `core/remotes/docker.NewResolver(ResolverOptions{})`
- `docker.ConfigureDefaultRegistries()`
- `config.ConfigureHosts(ctx, HostOptions{})`
- `local.NewTransferService(...)`
- `registry.NewOCIRegistry(...)`
- `client.New(...)` client-side remote methods (`Pull`, `Push`, `Fetch`). `client.Transfer` runs on the daemon and uses the daemon's destination policy.

Third-party Go callers that want the destination policy can integrate [`github.com/containerd/callscreen`](https://github.com/containerd/callscreen) directly on their `*http.Transport` and `*http.Client` instances.

To screen a pull, construct a `callscreen.Policy` with `callscreen.WithTarget` for each registry host and pass the host's client to the host's token authorizer. Also set `docker.ResolverOptions.DescriptorURLClient` to an `*http.Client` wrapped with a `callscreen.Policy` that permits only HTTPS to public IP addresses.

`DescriptorURLClient` is required alongside the per-host policy because `Descriptor.URLs` come from untrusted image content. When `DescriptorURLClient` is nil, URLs outside configured pull hosts use unscreened `http.DefaultClient`. In that case, URLs matching any configured pull host (including mirrors and `hosts.toml` `server` overrides) use that host's client, allowing an internal mirror or server override to widen what image content can reach.

```go
package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/containerd/callscreen"
	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/containerd/v2/core/remotes/docker"
)

func newDialer() *net.Dialer {
	return &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
}

func logDenial(_ context.Context, d *callscreen.Denial) {
	log.Printf("destination policy denied: %v", d)
}

func newScreenedRegistryHost(scheme, host string) (docker.RegistryHost, error) {
	policy, err := callscreen.New(
		callscreen.WithTarget(scheme+"://"+host),
		callscreen.WithDialer(newDialer()),
		callscreen.OnDenial(logDenial),
		// Pass callscreen.ReportOnly() to log denials without blocking requests.
	)
	if err != nil {
		return docker.RegistryHost{}, err
	}

	rt, err := policy.Wrap(docker.DefaultHTTPTransport(nil))
	if err != nil {
		return docker.RegistryHost{}, err
	}

	client := &http.Client{Transport: rt}
	return docker.RegistryHost{
		Client:       client,
		Authorizer:   docker.NewDockerAuthorizer(docker.WithAuthClient(client)),
		Host:         host,
		Scheme:       scheme,
		Path:         "/v2",
		Capabilities: docker.HostCapabilityPull | docker.HostCapabilityResolve | docker.HostCapabilityPush,
	}, nil
}

func newDescriptorURLClient() (*http.Client, error) {
	policy, err := callscreen.New(
		callscreen.WithDialer(newDialer()),
		callscreen.OnDenial(logDenial),
	)
	if err != nil {
		return nil, err
	}

	rt, err := policy.Wrap(docker.DefaultHTTPTransport(nil))
	if err != nil {
		return nil, err
	}

	return &http.Client{Transport: rt}, nil
}

func newScreenedResolver(scheme, host string) (remotes.Resolver, error) {
	regHost, err := newScreenedRegistryHost(scheme, host)
	if err != nil {
		return nil, err
	}
	descURLClient, err := newDescriptorURLClient()
	if err != nil {
		return nil, err
	}
	return docker.NewResolver(docker.ResolverOptions{
		Hosts: func(string) ([]docker.RegistryHost, error) {
			return []docker.RegistryHost{regHost}, nil
		},
		DescriptorURLClient: descURLClient,
	}), nil
}

func main() {
	if _, err := newScreenedResolver("https", "registry.example.com"); err != nil {
		log.Fatal(err)
	}
}
```

When using `config.ConfigureHosts`, set `config.HostOptions.UpdateHostClient` to wrap each registry host's client with a `callscreen.Policy` for that host. Keep the policies in a map keyed by scheme, host, and dial timeout. Pass `info.Dialer` to preserve any `hosts.toml` `dial_timeout` override. Set `DescriptorURLClient` on `docker.ResolverOptions` for `Descriptor.URLs` on origins other than the registry named in the image reference:

```go
type policyKey struct {
	target      string
	dialTimeout time.Duration
}

var (
	policiesMu sync.Mutex
	policies   = make(map[policyKey]*callscreen.Policy)
)
hostOpts := config.HostOptions{
	UpdateHostClient: func(info config.HostClientInfo, c *http.Client) error {
		target := info.URL()
		key := policyKey{target: target, dialTimeout: info.Dialer.Timeout}
		policiesMu.Lock()
		policy, ok := policies[key]
		if !ok {
			var err error
			policy, err = callscreen.New(
				callscreen.WithTarget(target),
				callscreen.WithDialer(info.Dialer),
				callscreen.OnDenial(logDenial),
			)
			if err != nil {
				policiesMu.Unlock()
				return err
			}
			policies[key] = policy
		}
		policiesMu.Unlock()

		rt, err := policy.Wrap(c.Transport)
		if err != nil {
			return err
		}
		c.Transport = rt
		return nil
	},
}
```

Callers applying the same policy to every host (for example, a policy that permits only `ClassPublic` over `https`) can instead wrap `c.Transport` inside `config.HostOptions.UpdateClient`, alongside passing `DescriptorURLClient` on `docker.ResolverOptions`. Guard the type assertion because `ConfigureHosts` may invoke `UpdateClient` again for host-header overrides that reuse an already-wrapped transport:

```go
policy, err := callscreen.New(
	callscreen.WithDialer(newDialer()),
	callscreen.OnDenial(logDenial),
)
if err != nil {
	return err
}
hostOpts := config.HostOptions{
	UpdateClient: func(c *http.Client) error {
		tr, ok := c.Transport.(*http.Transport)
		if !ok {
			return nil
		}
		rt, err := policy.Wrap(tr)
		if err != nil {
			return err
		}
		c.Transport = rt
		return nil
	},
}
```

The policy in this sample uses the `Timeout` of the `net.Dialer` passed to `callscreen.WithDialer` for every connection and does not apply a `dial_timeout` set for a host in `hosts.toml`. To apply a host's `dial_timeout`, use the `UpdateHostClient` sample above. For an example, see `cmd/ctr/commands/resolver.go`. `cmd/containerd-stress/resolver.go` is an example of `UpdateHostClient` in a program that does not read `hosts.toml`.

For a host with a `hosts.toml` [`dial_addr`](./hosts.md#dial_addr-field), the client passed to `UpdateHostClient` carries only requests for other hosts, such as token realms and redirects, so both samples screen those. `UpdateClient` is also called for a second client, which carries requests for the host itself to its Unix socket. Its transport is not an `*http.Transport`, so the type assertion in the sample above leaves it unwrapped. The function returned by `ConfigureHosts` returns an error if `UpdateClient` replaces that transport instead of wrapping it and keeping it reachable through `Unwrap() http.RoundTripper`.

Keep these `callscreen` transport requirements in mind when calling `Policy.Wrap`:

- `callscreen.WithDialer` is required whenever `Transport.DialContext` or `Transport.Dial` is non-nil (including `docker.DefaultHTTPTransport`, `http.DefaultTransport`, and clones of `http.DefaultTransport`).
- `Policy.Wrap` requires a non-nil `*http.Transport`. `http.RoundTripper` decorators such as tracing or metrics wrappers must wrap the `http.RoundTripper` returned by `Policy.Wrap`.
- `Policy.Wrap` returns an error for transports that set `DialTLSContext`, `DialTLS`, or caller-supplied `TLSNextProto` handlers.

When a `callscreen` policy on the client denies a registry request or token fetch, the returned error matches `callscreen.ErrDenied` and `errdefs.ErrFailedPrecondition`.
