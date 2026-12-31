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

package config

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containerd/log/logtest"

	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/containerd/containerd/v2/internal/netpolicy"
)

const allCaps = docker.HostCapabilityPull | docker.HostCapabilityResolve | docker.HostCapabilityPush | docker.HostCapabilityReferrers

func TestDefaultHosts(t *testing.T) {
	ctx := logtest.WithT(context.Background(), t)
	resolve := ConfigureHosts(ctx, HostOptions{})

	for _, tc := range []struct {
		host     string
		expected []docker.RegistryHost
	}{
		{
			host: "docker.io",
			expected: []docker.RegistryHost{
				{
					Scheme:       "https",
					Host:         "registry-1.docker.io",
					Path:         "/v2",
					Capabilities: allCaps,
				},
			},
		},
	} {
		hosts, err := resolve(tc.host)
		if err != nil {
			t.Errorf("[%s] resolve failed: %v", tc.host, err)
			continue
		}
		if len(hosts) != len(tc.expected) {
			t.Errorf("[%s] unexpected number of hosts %d, expected %d", tc.host, len(hosts), len(tc.expected))
			continue
		}
		for j := range hosts {
			if !compareRegistryHost(hosts[j], tc.expected[j]) {

				t.Errorf("[%s] [%d] unexpected host %v, expected %v", tc.host, j, hosts[j], tc.expected[j])
				break
			}

		}

	}
}

func TestParseHostFile(t *testing.T) {
	const testtoml = `
server = "https://test-default.registry"
ca = "/etc/path/default"
[header]
  x-custom-1 = "custom header"

[host."https://mirror.registry"]
  capabilities = ["pull"]
  ca = "/etc/certs/mirror.pem"
  skip_verify = false
  [host."https://mirror.registry".header]
    x-custom-2 = ["value1", "value2"]

[host."https://mirror-bak.registry/us"]
  capabilities = ["pull"]
  skip_verify = true

[host."http://mirror.registry"]
  capabilities = ["pull"]

[host."https://test-1.registry"]
  capabilities = ["pull", "resolve", "push", "referrers"]
  ca = ["/etc/certs/test-1-ca.pem", "/etc/certs/special.pem"]
  client = [["/etc/certs/client.cert", "/etc/certs/client.key"],["/etc/certs/client.pem", ""]]

[host."https://test-2.registry"]
  client = "/etc/certs/client.pem"

[host."https://test-3.registry"]
  client = ["/etc/certs/client-1.pem", "/etc/certs/client-2.pem"]

[host."https://no-referrers.registry"]
  capabilities = ["pull", "resolve", "push"]
  client = ["/etc/certs/client-1.pem", "/etc/certs/client-2.pem"]

[host."https://noncompliantmirror.registry/v2/namespaceprefix"]
  capabilities = ["pull"]
  override_path = true

[host."https://noprefixnoncompliant.registry"]
  override_path = true

[host."https://onlyheader.registry".header]
  x-custom-1 = "justaheader"

[host."https://dial-timeout.registry"]
  dial_timeout = "3s"

[host."https://tls-groups.registry"]
  tls_groups = ["X25519MLKEM768", "P-256"]
`

	var tb, fb = true, false
	var dialTimeout = 3 * time.Second
	expected := []hostConfig{
		{
			scheme:       "https",
			host:         "mirror.registry",
			path:         "/v2",
			capabilities: docker.HostCapabilityPull,
			caCerts:      []string{filepath.FromSlash("/etc/certs/mirror.pem")},
			skipVerify:   &fb,
			header:       http.Header{"x-custom-2": {"value1", "value2"}},
		},
		{
			scheme:       "https",
			host:         "mirror-bak.registry",
			path:         "/us/v2",
			capabilities: docker.HostCapabilityPull,
			skipVerify:   &tb,
		},
		{
			scheme:       "http",
			host:         "mirror.registry",
			path:         "/v2",
			capabilities: docker.HostCapabilityPull,
		},
		{
			scheme:       "https",
			host:         "test-1.registry",
			path:         "/v2",
			capabilities: allCaps,
			caCerts:      []string{filepath.FromSlash("/etc/certs/test-1-ca.pem"), filepath.FromSlash("/etc/certs/special.pem")},
			clientPairs: [][2]string{
				{filepath.FromSlash("/etc/certs/client.cert"), filepath.FromSlash("/etc/certs/client.key")},
				{filepath.FromSlash("/etc/certs/client.pem"), ""},
			},
		},
		{
			scheme:       "https",
			host:         "test-2.registry",
			path:         "/v2",
			capabilities: allCaps,
			clientPairs: [][2]string{
				{filepath.FromSlash("/etc/certs/client.pem")},
			},
		},
		{
			scheme:       "https",
			host:         "test-3.registry",
			path:         "/v2",
			capabilities: allCaps,
			clientPairs: [][2]string{
				{filepath.FromSlash("/etc/certs/client-1.pem")},
				{filepath.FromSlash("/etc/certs/client-2.pem")},
			},
		},
		{
			scheme:       "https",
			host:         "no-referrers.registry",
			path:         "/v2",
			capabilities: docker.HostCapabilityPull | docker.HostCapabilityResolve | docker.HostCapabilityPush,
			clientPairs: [][2]string{
				{filepath.FromSlash("/etc/certs/client-1.pem")},
				{filepath.FromSlash("/etc/certs/client-2.pem")},
			},
		},
		{
			scheme:       "https",
			host:         "noncompliantmirror.registry",
			path:         "/v2/namespaceprefix",
			capabilities: docker.HostCapabilityPull,
		},
		{
			scheme:       "https",
			host:         "noprefixnoncompliant.registry",
			capabilities: allCaps,
		},
		{
			scheme:       "https",
			host:         "onlyheader.registry",
			path:         "/v2",
			capabilities: allCaps,
			header:       http.Header{"x-custom-1": {"justaheader"}},
		},
		{
			scheme:       "https",
			host:         "dial-timeout.registry",
			path:         "/v2",
			capabilities: allCaps,
			dialTimeout:  &dialTimeout,
		},
		{
			scheme:       "https",
			host:         "tls-groups.registry",
			path:         "/v2",
			capabilities: allCaps,
			tlsGroups:    []string{"X25519MLKEM768", "P-256"},
		},
		{
			scheme:       "https",
			host:         "test-default.registry",
			path:         "/v2",
			capabilities: allCaps,
			caCerts:      []string{filepath.FromSlash("/etc/path/default")},
			header:       http.Header{"x-custom-1": {"custom header"}},
		},
	}
	hosts, err := parseHostsFile("", []byte(testtoml))
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if t.Failed() {
			t.Log("HostConfigs...\nActual:\n" + printHostConfig(hosts) + "Expected:\n" + printHostConfig(expected))
		}
	}()

	if len(hosts) != len(expected) {
		t.Fatalf("Unexpected number of hosts %d, expected %d", len(hosts), len(expected))
	}

	for i := range hosts {
		if !compareHostConfig(hosts[i], expected[i]) {
			t.Fatalf("Mismatch at host %d", i)
		}
	}
}

func TestLoadCertFiles(t *testing.T) {
	dir := t.TempDir()

	type testCase struct {
		input hostConfig
	}
	cases := map[string]testCase{
		"crt only": {
			input: hostConfig{host: "testing.io", caCerts: []string{filepath.Join(dir, "testing.io", "ca.crt")}},
		},
		"crt and cert pair": {
			input: hostConfig{
				host:    "testing.io",
				caCerts: []string{filepath.Join(dir, "testing.io", "ca.crt")},
				clientPairs: [][2]string{
					{
						filepath.Join(dir, "testing.io", "client.cert"),
						filepath.Join(dir, "testing.io", "client.key"),
					},
				},
			},
		},
		"cert pair only": {
			input: hostConfig{
				host: "testing.io",
				clientPairs: [][2]string{
					{
						filepath.Join(dir, "testing.io", "client.cert"),
						filepath.Join(dir, "testing.io", "client.key"),
					},
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {

			hostDir := filepath.Join(dir, tc.input.host)
			if err := os.MkdirAll(hostDir, 0700); err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(hostDir)

			for _, f := range tc.input.caCerts {
				if err := os.WriteFile(f, testKey, 0600); err != nil {
					t.Fatal(err)
				}
			}

			for _, pair := range tc.input.clientPairs {
				if err := os.WriteFile(pair[0], testKey, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(pair[1], testKey, 0600); err != nil {
					t.Fatal(err)
				}
			}

			configs, err := loadHostDir(context.Background(), hostDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(configs) != 1 {
				t.Fatalf("\nexpected:\n%+v\ngot:\n%+v", tc.input, configs)
			}

			cfg := configs[0]
			cfg.host = tc.input.host

			if !compareHostConfig(cfg, tc.input) {
				t.Errorf("\nexpected:\n%+v:\n\ngot:\n%+v", tc.input, cfg)
			}
		})
	}
}

func TestHTTPFallback(t *testing.T) {
	for _, tc := range []struct {
		host           string
		opts           HostOptions
		expectedScheme string
		usesFallback   bool
	}{
		{
			host: "localhost:8080",
			opts: HostOptions{
				DefaultScheme: "http",
				DefaultTLS: &tls.Config{
					InsecureSkipVerify: true,
				},
			},
			expectedScheme: "https",
			usesFallback:   true,
		},
		{
			host: "localhost:8080",
			opts: HostOptions{
				DefaultScheme: "https",
				DefaultTLS: &tls.Config{
					InsecureSkipVerify: true,
				},
			},
			expectedScheme: "https",
			usesFallback:   false,
		},
		{
			host:           "localhost:8080",
			opts:           HostOptions{},
			expectedScheme: "https",
			usesFallback:   true,
		},
		{
			host:           "localhost:80",
			opts:           HostOptions{},
			expectedScheme: "http",
			usesFallback:   false,
		},
		{
			host:           "localhost:443",
			opts:           HostOptions{},
			expectedScheme: "https",
			usesFallback:   false,
		},
		{
			host: "localhost:80",
			opts: HostOptions{
				DefaultScheme: "http",
				DefaultTLS: &tls.Config{
					InsecureSkipVerify: true,
				},
			},
			expectedScheme: "http",
			usesFallback:   false,
		},
		{
			host: "localhost",
			opts: HostOptions{
				DefaultScheme: "http",
				DefaultTLS: &tls.Config{
					InsecureSkipVerify: true,
				},
			},
			expectedScheme: "https",
			usesFallback:   true,
		},
		{
			host: "localhost",
			opts: HostOptions{
				DefaultScheme: "https",
				DefaultTLS: &tls.Config{
					InsecureSkipVerify: true,
				},
			},
			expectedScheme: "https",
			usesFallback:   false,
		},
		{
			host:           "localhost",
			opts:           HostOptions{},
			expectedScheme: "https",
			usesFallback:   false,
		},
		{
			host:           "localhost:5000",
			opts:           HostOptions{},
			expectedScheme: "https",
			usesFallback:   true,
		},
		{
			host:           "example.com",
			opts:           HostOptions{},
			expectedScheme: "https",
			usesFallback:   false,
		},

		{
			host: "example.com",
			opts: HostOptions{
				DefaultScheme: "http",
				DefaultTLS: &tls.Config{
					InsecureSkipVerify: true,
				},
			},
			expectedScheme: "https",
			usesFallback:   true,
		},
		{
			host: "example.com:5000",
			opts: HostOptions{
				DefaultScheme: "http",
				DefaultTLS: &tls.Config{
					InsecureSkipVerify: true,
				},
			},
			expectedScheme: "https",
			usesFallback:   true,
		},
		{
			host:           "example.com:5000",
			opts:           HostOptions{},
			expectedScheme: "https",
			usesFallback:   false,
		},
		{
			host: "example2.com",
			opts: HostOptions{
				DefaultScheme: "http",
			},
			expectedScheme: "http",
			usesFallback:   false,
		},
		{
			host:           "127.0.0.254:5000",
			opts:           HostOptions{},
			expectedScheme: "https",
			usesFallback:   true,
		},
		{
			host:           "127.0.0.254",
			opts:           HostOptions{},
			expectedScheme: "https",
			usesFallback:   false,
		},
		{
			host:           "[::1]:5000",
			opts:           HostOptions{},
			expectedScheme: "https",
			usesFallback:   true,
		},
		{
			host:           "::1",
			opts:           HostOptions{},
			expectedScheme: "https",
			usesFallback:   false,
		},
	} {
		testName := tc.host
		if tc.opts.DefaultScheme != "" {
			testName = testName + "-default-" + tc.opts.DefaultScheme
		}
		t.Run(testName, func(t *testing.T) {
			ctx := logtest.WithT(context.TODO(), t)
			hosts := ConfigureHosts(ctx, tc.opts)
			testHosts, err := hosts(tc.host)
			if err != nil {
				t.Fatal(err)
			}
			if len(testHosts) != 1 {
				t.Fatalf("expected a single host for localhost config, got %d hosts", len(testHosts))
			}
			if testHosts[0].Scheme != tc.expectedScheme {
				t.Fatalf("expected %s scheme for localhost with tls config, got %q", tc.expectedScheme, testHosts[0].Scheme)
			}
			_, defaultTransport := testHosts[0].Client.Transport.(*http.Transport)
			if tc.usesFallback && defaultTransport {
				t.Fatal("expected http fallback configured for defaulted localhost endpoint")
			} else if !defaultTransport && !tc.usesFallback {
				t.Fatalf("expected no http fallback configured for defaulted localhost endpoint")
			}
		})
	}
}

func newTLSGroupServer(t *testing.T, groups ...tls.CurveID) string {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.TLS = &tls.Config{CurvePreferences: groups}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

func resolveHostsFile(t *testing.T, hostsFile string) ([]docker.RegistryHost, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hosts.toml"), []byte(hostsFile), 0600); err != nil {
		t.Fatal(err)
	}
	return ConfigureHosts(logtest.WithT(context.Background(), t), HostOptions{
		HostDir: func(string) (string, error) { return dir, nil },
	})("registry.test")
}

func negotiatedGroup(host docker.RegistryHost) (tls.CurveID, error) {
	resp, err := host.Client.Get(host.Scheme + "://" + host.Host + host.Path)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.TLS == nil {
		return 0, fmt.Errorf("%s was contacted without TLS", host.Host)
	}
	return resp.TLS.CurveID, nil
}

func goDefaultGroup(t *testing.T, addr string) tls.CurveID {
	t.Helper()
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return conn.ConnectionState().CurveID
}

func TestTLSGroups(t *testing.T) {
	defaultServer := newTLSGroupServer(t)
	p256Server := newTLSGroupServer(t, tls.CurveP256)
	defaultGroup := goDefaultGroup(t, defaultServer)

	for _, tc := range []struct {
		name     string
		server   string
		scheme   string
		setting  string
		expected tls.CurveID // zero when the handshake must fail
	}{
		{name: "unset", server: defaultServer, expected: defaultGroup},
		{name: "empty", server: defaultServer, setting: `tls_groups = []`, expected: defaultGroup},
		{name: "P-256", server: defaultServer, setting: `tls_groups = ["P-256"]`, expected: tls.CurveP256},
		{name: "P-384", server: defaultServer, setting: `tls_groups = ["P-384"]`, expected: tls.CurveP384},
		{name: "P-521", server: newTLSGroupServer(t, tls.CurveP521), setting: `tls_groups = ["P-521"]`, expected: tls.CurveP521},
		{name: "X25519", server: defaultServer, setting: `tls_groups = ["X25519"]`, expected: tls.X25519},
		{name: "X25519MLKEM768", server: defaultServer, setting: `tls_groups = ["X25519MLKEM768"]`, expected: tls.X25519MLKEM768},
		{name: "SecP256r1MLKEM768", server: defaultServer, setting: `tls_groups = ["SecP256r1MLKEM768"]`, expected: tls.SecP256r1MLKEM768},
		{name: "SecP384r1MLKEM1024", server: defaultServer, setting: `tls_groups = ["SecP384r1MLKEM1024"]`, expected: tls.SecP384r1MLKEM1024},
		{name: "MLKEM1024", server: newTLSGroupServer(t, tls.MLKEM1024), setting: `tls_groups = ["MLKEM1024"]`, expected: tls.MLKEM1024},
		{name: "several groups", server: p256Server, setting: `tls_groups = ["X25519MLKEM768", "P-256"]`, expected: tls.CurveP256},
		{name: "no shared group", server: p256Server, setting: `tls_groups = ["X25519MLKEM768"]`},
		{name: "no shared group does not fall back to http", server: p256Server, scheme: "http", setting: `tls_groups = ["X25519MLKEM768"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := tc.scheme
			if scheme == "" {
				scheme = "https"
			}
			hosts, err := resolveHostsFile(t, fmt.Sprintf("[host.%q]\nskip_verify = true\n%s\n", scheme+"://"+tc.server, tc.setting))
			if err != nil {
				t.Fatal(err)
			}
			group, err := negotiatedGroup(hosts[0])
			if tc.expected == 0 {
				if err == nil {
					t.Fatalf("expected handshake failure, negotiated %v", group)
				}
				if !strings.Contains(err.Error(), "handshake failure") {
					t.Fatalf("expected handshake failure, got: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if group != tc.expected {
				t.Fatalf("expected %v, negotiated %v", tc.expected, group)
			}
		})
	}
}

func TestTLSGroupsPerHost(t *testing.T) {
	first, second, third := newTLSGroupServer(t), newTLSGroupServer(t), newTLSGroupServer(t)
	hosts, err := resolveHostsFile(t, fmt.Sprintf(`
[host."https://%s"]
  skip_verify = true
  tls_groups = ["P-256"]
[host."https://%s"]
  skip_verify = true
  tls_groups = ["X25519"]
[host."https://%s"]
  skip_verify = true
`, first, second, third))
	if err != nil {
		t.Fatal(err)
	}
	for i, expected := range []tls.CurveID{tls.CurveP256, tls.X25519, goDefaultGroup(t, third)} {
		group, err := negotiatedGroup(hosts[i])
		if err != nil {
			t.Fatal(err)
		}
		if group != expected {
			t.Errorf("host %d: expected %v, negotiated %v", i, expected, group)
		}
	}
}

// The transport cache used by destination policy screening must not share a
// transport between entries that only differ in tls_groups.
func TestTLSGroupsScreenedTransport(t *testing.T) {
	addr := newTLSGroupServer(t)
	dir := t.TempDir()
	hostsFile := fmt.Sprintf(`
[host."https://%[1]s"]
  skip_verify = true
  tls_groups = ["P-256"]
[host."https://%[1]s/other"]
  skip_verify = true
  tls_groups = ["X25519"]
`, addr)
	if err := os.WriteFile(filepath.Join(dir, "hosts.toml"), []byte(hostsFile), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := netpolicy.WithMode(logtest.WithT(context.Background(), t), netpolicy.ModeEnforce)
	hosts, err := ConfigureHosts(ctx, HostOptions{
		HostDir: func(string) (string, error) { return dir, nil },
	})("registry.test")
	if err != nil {
		t.Fatal(err)
	}
	for i, expected := range []tls.CurveID{tls.CurveP256, tls.X25519} {
		group, err := negotiatedGroup(hosts[i])
		if err != nil {
			t.Fatal(err)
		}
		if group != expected {
			t.Errorf("host %d: expected %v, negotiated %v", i, expected, group)
		}
	}
}

func TestTLSGroupsUnknown(t *testing.T) {
	for _, name := range []string{"NotAGroup", "x25519", ""} {
		t.Run(name, func(t *testing.T) {
			_, err := resolveHostsFile(t, fmt.Sprintf("[host.\"https://mirror.test\"]\ntls_groups = [\"X25519\", %q]\n", name))
			if err == nil {
				t.Fatal("expected an error instead of falling back to the default groups")
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("unsupported TLS group %q", name)) {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestTLSGroupsInvalidType(t *testing.T) {
	for _, prefix := range []string{"", "[host.\"https://mirror.test\"]\n"} {
		for _, field := range []string{`tls_groups = "P-256"`, `tls_groups = ["P-256", 1]`, `TLS_GROUPS = "P-256"`, `tls_groups.foo = "P-256"`} {
			_, err := resolveHostsFile(t, prefix+field+"\n")
			if err == nil || !strings.Contains(err.Error(), "tls_groups") {
				t.Fatalf("expected tls_groups configuration error for %q, got %v", prefix+field, err)
			}
		}
	}
}

func TestTLSGroupsIncompleteArray(t *testing.T) {
	for _, prefix := range []string{"", "dial_timeout = 1\n", "[host.\"https://mirror.test\"]\n", "[host.\"https://mirror.test\"]\ndial_timeout = 1\n"} {
		_, err := resolveHostsFile(t, prefix+`tls_groups = ["P-256"`)
		if err == nil || !strings.Contains(err.Error(), "invalid syntax") {
			t.Fatalf("expected hosts.toml syntax error for %q, got %v", prefix, err)
		}
	}
}

func TestTLSGroupsNotDiscarded(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hostsFile string
	}{
		{
			name:      "invalid value next to root tls_groups",
			hostsFile: "tls_groups = [\"P-256\"]\ndial_timeout = \"soon\"\n",
		},
		{
			name:      "invalid type next to root tls_groups",
			hostsFile: "tls_groups = [\"P-256\"]\ndial_timeout = 1\n",
		},
		{
			name:      "invalid type before tls_groups",
			hostsFile: "dial_timeout = 1\n[host.\"https://mirror.test\"]\ntls_groups = [\"P-256\"]\n",
		},
		{
			name:      "invalid value in another host",
			hostsFile: "[host.\"https://mirror.test\"]\ntls_groups = [\"P-256\"]\n[host.\"https://other.test\"]\ncapabilities = [\"fly\"]\n",
		},
		{
			name:      "invalid value next to escaped key",
			hostsFile: "\"tls\\u005fgroups\" = [\"P-256\"]\ndial_timeout = \"soon\"\n",
		},
		{
			name:      "uppercase host table",
			hostsFile: "[HOST.\"https://mirror.test\"]\ntls_groups = [\"P-256\"]\n",
		},
		{
			name:      "inline host",
			hostsFile: "host = { \"https://mirror.test\" = { tls_groups = [\"P-256\"] } }\n",
		},
		{
			name:      "inline table in host",
			hostsFile: "[host]\n\"https://mirror.test\" = { TLS_GROUPS = [\"P-256\"] }\n",
		},
		{
			name:      "dotted host",
			hostsFile: "host.\"https://mirror.test\".tls_groups = [\"P-256\"]\n",
		},
		{
			name:      "dotted key in host",
			hostsFile: "[host]\n\"https://mirror.test\".tls_groups = [\"P-256\"]\n",
		},
		{
			name:      "array of host tables",
			hostsFile: "[[host.\"https://mirror.test\"]]\ntls_groups = [\"P-256\"]\n",
		},
		{
			name:      "inline host next to host table",
			hostsFile: "HOST = { \"https://mirror.test\" = { tls_groups = [\"P-256\"] } }\n[host.\"https://other.test\"]\n",
		},
		{
			name:      "root tls_groups replaced by another spelling",
			hostsFile: "tls_groups = [\"P-256\"]\nTLS_GROUPS = []\n",
		},
		{
			name:      "host tls_groups replaced by another spelling",
			hostsFile: "[host.\"https://mirror.test\"]\ntls_groups = [\"P-256\"]\nTLS_GROUPS = []\n",
		},
		{
			name:      "inline host replaced by another spelling",
			hostsFile: "HOST = { \"https://mirror.test\" = { tls_groups = [\"P-256\"] } }\nhost = {}\n",
		},
		{
			name:      "host table replaced by another spelling",
			hostsFile: "[host.\"https://mirror.test\"]\ntls_groups = [\"P-256\"]\n[HOST]\n\"https://mirror.test\" = {}\n",
		},
		{
			name:      "empty host",
			hostsFile: "[host.\"\"]\ntls_groups = [\"P-256\"]\n",
		},
		{
			name:      "directly under host",
			hostsFile: "[host]\ntls_groups = [\"P-256\"]\n",
		},
		{
			name:      "directly under inline host",
			hostsFile: "host = { tls_groups = \"P-256\" }\n",
		},
		{
			name:      "host in array",
			hostsFile: "host = [{ \"https://mirror.test\" = { tls_groups = [\"P-256\"] } }]\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hosts, err := resolveHostsFile(t, tc.hostsFile)
			if err == nil {
				t.Fatalf("expected an error instead of dropping tls_groups, got %d hosts", len(hosts))
			}
			if !strings.Contains(err.Error(), "tls_groups") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestInvalidHostsFileWithoutTLSGroups(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hostsFile string
	}{
		{name: "invalid value", hostsFile: "dial_timeout = \"soon\"\n"},
		{name: "invalid type", hostsFile: "dial_timeout = 1\n"},
		{name: "duplicate key", hostsFile: "dial_timeout = \"1s\"\ndial_timeout = \"2s\"\n"},
		{name: "header named tls_groups", hostsFile: "dial_timeout = \"soon\"\n[header]\ntls_groups = \"a\"\n"},
		{name: "host header named tls_groups", hostsFile: "dial_timeout = \"soon\"\n[host.\"https://mirror.test\".header]\ntls_groups = \"a\"\n"},
		{name: "host named tls_groups", hostsFile: "dial_timeout = \"soon\"\n[host.tls_groups]\nskip_verify = true\n"},
		{name: "unrelated key", hostsFile: "dial_timeout = \"soon\"\n\"tl\u017f_groups\" = \"a\"\n"},
		{name: "tls_groups as a value", hostsFile: "server = \"tls_groups\"\ndial_timeout = 1 # tls_groups\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "hosts.toml"), []byte(tc.hostsFile), 0600); err != nil {
				t.Fatal(err)
			}
			ca := filepath.Join(dir, "ca.crt")
			if err := os.WriteFile(ca, testKey, 0600); err != nil {
				t.Fatal(err)
			}
			hosts, err := loadHostDir(logtest.WithT(context.Background(), t), dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(hosts) != 1 || !slices.Equal(hosts[0].caCerts, []string{ca}) {
				t.Fatalf("expected fallback to %s, got:\n%s", ca, printHostConfig(hosts))
			}
		})
	}

	// Hosts which are not declared as tables are ignored.
	hosts, err := resolveHostsFile(t, "[HOST.\"https://mirror.test\"]\nskip_verify = true\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || hosts[0].Host != "registry.test" {
		t.Fatalf("expected only registry.test, got %d hosts", len(hosts))
	}
}

func compareRegistryHost(j, k docker.RegistryHost) bool {
	if j.Scheme != k.Scheme {
		return false
	}
	if j.Host != k.Host {
		return false
	}
	if j.Path != k.Path {
		return false
	}
	if j.Capabilities != k.Capabilities {
		return false
	}
	// Not comparing TLS configs or authorizations
	return true
}

func compareHostConfig(j, k hostConfig) bool {
	if j.scheme != k.scheme {
		return false
	}
	if j.host != k.host {
		return false
	}
	if j.path != k.path {
		return false
	}
	if j.capabilities != k.capabilities {
		return false
	}

	if len(j.caCerts) != len(k.caCerts) {
		return false
	}
	for i := range j.caCerts {
		if j.caCerts[i] != k.caCerts[i] {
			return false
		}
	}
	if len(j.clientPairs) != len(k.clientPairs) {
		return false
	}
	for i := range j.clientPairs {
		if j.clientPairs[i][0] != k.clientPairs[i][0] {
			return false
		}
		if j.clientPairs[i][1] != k.clientPairs[i][1] {
			return false
		}
	}
	if j.skipVerify != nil && k.skipVerify != nil {
		if *j.skipVerify != *k.skipVerify {
			return false
		}
	} else if j.skipVerify != nil || k.skipVerify != nil {
		return false
	}

	if len(j.header) != len(k.header) {
		return false
	}
	for key := range j.header {
		if len(j.header[key]) != len(k.header[key]) {
			return false
		}
		for i := range j.header[key] {
			if j.header[key][i] != k.header[key][i] {
				return false
			}
		}
	}

	if j.dialTimeout != nil && k.dialTimeout != nil {
		if *j.dialTimeout != *k.dialTimeout {
			return false
		}
	} else if j.dialTimeout != nil || k.dialTimeout != nil {
		return false
	}

	return slices.Equal(j.tlsGroups, k.tlsGroups)
}

func printHostConfig(hc []hostConfig) string {
	b := bytes.NewBuffer(nil)
	for i := range hc {
		fmt.Fprintf(b, "\t[%d]\tscheme: %q\n", i, hc[i].scheme)
		fmt.Fprintf(b, "\t\thost: %q\n", hc[i].host)
		fmt.Fprintf(b, "\t\tpath: %q\n", hc[i].path)
		fmt.Fprintf(b, "\t\tcaps: %03b\n", hc[i].capabilities)
		fmt.Fprintf(b, "\t\tca: %#v\n", hc[i].caCerts)
		fmt.Fprintf(b, "\t\tclients: %#v\n", hc[i].clientPairs)
		if hc[i].skipVerify == nil {
			fmt.Fprintf(b, "\t\tskip-verify: %v\n", hc[i].skipVerify)
		} else {
			fmt.Fprintf(b, "\t\tskip-verify: %t\n", *hc[i].skipVerify)
		}
		fmt.Fprintf(b, "\t\theader: %#v\n", hc[i].header)
		if hc[i].dialTimeout != nil {
			fmt.Fprintf(b, "\t\tdial-timeout: %v\n", hc[i].dialTimeout)
		}
		fmt.Fprintf(b, "\t\ttls-groups: %q\n", hc[i].tlsGroups)
	}
	return b.String()
}

var (
	testKey = []byte(`-----BEGIN PRIVATE KEY-----
	MIIEvwIBADANBgkqhkiG9w0BAQEFAASCBKkwggSlAgEAAoIBAQDa+zvPgFXwra4S
	0DzEWRgZHxVTDG1sJsnN/jOaHCNpRyABGVW5kdei9WFWv3dpiELI+guQMjdUL++w
	M68bs6cXKW+1nW6u5uWuGwklOwkoKoeHkkn/vHef7ybk+5qdk6AYY0DKQsrBBOvj
	f0WAnG+1xi8VIOEBmce0/47MexOiuILVkjokgdmDCOc8ShkT6/EJTCsI1wDew/4G
	9IiRzw2xSM0ZATAtEC3HEBRLJGWZQtuKlLCuzJ+erOWUcg2cjnSgR3PmaAXE//5g
	SoeqEbtTo1satf9AR4VvreIAI8m0eyo8ABMLTkZovEFcUUHetL63hdqItjCeRfrQ
	zK4LMRFbAgMBAAECggEBAJtP6UHo0gtcA8SQMSlJz4+xvhwjClDUyfjyPIMnRe5b
	ZdWhtG1jhT+tLhaqwfT1kfidcCobk6aAQU4FukK5jt8cooB7Yo9mcKylvDzNvFbi
	ozGCjj113JpwsnNiCG2O0NO7Qa6y5L810GCQWik3yvtvzuD7atsJyN0VDKD3Ahw7
	1X8z76grZFlhVMCTAA3vAJ2y2p3sd+TGC/PIhnsvChwxEorGCnMj93mBaUI7zZRY
	EZhlk4ZvC9sUvlVUuYC+wAHjasgN9s3AzsOBSx+Xt3NaXQHzhL0mVo/vu/pjjFBs
	WBLR1PBoIfveTJPOp+Hrr4cuCK0NuX9sWlWPYLl5A2ECgYEA5fq3n4PhbJ2BuTS5
	AVgOmjRpk1eogb6aSY+cx7Mr++ADF9EYXc5tgKoUsDeeiiyK2lv6IKavoTWT1kdd
	shiclyEzp2CxG5GtbC/g2XHiBLepgo1fjfev3btCmIeGVBjglOx4F3gEsRygrAID
	zcz94m2I+uqLT8hvWnccIqScglkCgYEA88H2ji4Nvx6TmqCLcER0vNDVoxxDfgGb
	iohvenD2jmmdTnezTddsgECAI8L0BPNS/0vBCduTjs5BqhKbIfQvuK5CANMUcxuQ
	twWH8kPvTYJVgsmWP6sSXSz3PohWC5EA9xACExGtyN6d7sLUCV0SBhjlcgMvGuDM
	lP6NjyyWctMCgYBKdfGr+QQsqZaNw48+6ybXMK8aIKCTWYYU2SW21sEf7PizZmTQ
	Qnzb0rWeFHQFYsSWTH9gwPdOZ8107GheuG9C02IpCDpvpawTwjC31pKKWnjMpz9P
	9OkBDpdSUVbhtahJL4L2fkpumck/x+s5X+y3uiVGsFfovgmnrbbzVH7ECQKBgQCC
	MYs7DaYR+obkA/P2FtozL2esIyB5YOpu58iDIWrPTeHTU2PVo8Y0Cj9m2m3zZvNh
	oFiOp1T85XV1HVL2o7IJdimSvyshAAwfdTjTUS2zvHVn0bwKbZj1Y1r7b15l9yEI
	1OgGv16O9zhrmmweRDOoRgvnBYRXWtJqkjuRyULiOQKBgQC/lSYigV32Eb8Eg1pv
	7OcPWv4qV4880lRE0MXuQ4VFa4+pqvdziYFYQD4jDYJ4IX9l//bsobL0j7z0P0Gk
	wDFti9bRwRoO1ntqoA8n2pDLlLRGl0dyjB6fHzp27oqtyf1HRlHiow7Gqx5b5JOk
	tycYKwA3DuaSyqPe6MthLneq8w==
	-----END PRIVATE KEY-----
	`)
)
