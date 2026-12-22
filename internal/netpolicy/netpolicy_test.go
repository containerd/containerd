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

package netpolicy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/callscreen"
	"github.com/containerd/containerd/v2/internal/netpolicy/netpolicytest"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestMain(m *testing.M) {
	netpolicytest.MainWithoutProxy(m)
}

func TestEnforceBool(t *testing.T) {
	assert.True(t, EnforceBool(nil))
	assert.True(t, EnforceBool(new(true)))
	assert.False(t, EnforceBool(new(false)))
}

func TestModeStringAndParseMode(t *testing.T) {
	assert.Equal(t, "enforce", ModeEnforce.String())
	assert.Equal(t, "report-only", ModeReportOnly.String())
	assert.Equal(t, "disabled", ModeDisabled.String())
	assert.Equal(t, "disabled", Mode(99).String())

	assert.Equal(t, ModeEnforce, ParseMode("enforce"))
	assert.Equal(t, ModeReportOnly, ParseMode("report-only"))
	assert.Equal(t, ModeDisabled, ParseMode("disabled"))
	assert.Equal(t, ModeDisabled, ParseMode(""))
	assert.Equal(t, ModeDisabled, ParseMode("unknown"))
}

func TestFormatTargetURL(t *testing.T) {
	tests := []struct {
		scheme string
		host   string
		want   string
	}{
		{
			scheme: "https",
			host:   "registry-1.docker.io",
			want:   "https://registry-1.docker.io",
		},
		{
			scheme: "http",
			host:   "::1",
			want:   "http://[::1]",
		},
		{
			scheme: "http",
			host:   "fe80::1%eth0",
			want:   "http://[fe80::1%25eth0]",
		},
		{
			scheme: "http",
			host:   "[fe80::1%eth0]:5000",
			want:   "http://[fe80::1%25eth0]:5000",
		},
		{
			scheme: "https",
			host:   "",
			want:   "https://",
		},
	}

	for _, tc := range tests {
		assert.Equal(t, tc.want, FormatTargetURL(tc.scheme, tc.host))
	}
}

func TestScreenerPolicyCachingAndEnforceMode(t *testing.T) {
	s := NewScreener(true)
	require.NotNil(t, s)
	assert.True(t, s.enforce)

	p1, err := s.policy("https", "example.invalid", nil)
	require.NoError(t, err)
	require.NotNil(t, p1)

	p2, err := s.policy("https", "example.invalid", new(defaultDialTimeout))
	require.NoError(t, err)
	assert.Same(t, p1, p2)

	pZeroTimeout, err := s.policy("https", "example.invalid", new(time.Duration(0)))
	require.NoError(t, err)
	assert.NotSame(t, p1, pZeroTimeout)

	pCustomTimeout, err := s.policy("https", "example.invalid", new(5*time.Second))
	require.NoError(t, err)
	assert.NotSame(t, p1, pCustomTimeout)
	assert.NotSame(t, pZeroTimeout, pCustomTimeout)

	pOtherHost, err := s.policy("https", "other.example.invalid", nil)
	require.NoError(t, err)
	assert.NotSame(t, p1, pOtherHost)

	pZoneBare, err := s.policy("http", "fe80::1%eth0", nil)
	require.NoError(t, err)
	require.NotNil(t, pZoneBare)

	pZonePort, err := s.policy("http", "[fe80::1%eth0]:5000", nil)
	require.NoError(t, err)
	require.NotNil(t, pZonePort)

	reportScreener := NewScreener(false)
	require.NotNil(t, reportScreener)
	assert.False(t, reportScreener.enforce)
	pReportOnly, err := reportScreener.policy("https", "example.invalid", nil)
	require.NoError(t, err)
	assert.NotSame(t, p1, pReportOnly)

	_, err = s.policy("ftp", "example.invalid", nil)
	assert.Error(t, err)

	_, err = s.policy("https", "", nil)
	assert.Error(t, err)

	_, err = s.WrapTransport(nil, "https", "example.invalid", nil)
	assert.Error(t, err)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			sc := s
			if i%2 != 0 {
				sc = reportScreener
			}
			st, wErr := sc.WrapTransport(&http.Transport{}, "https", "example.invalid", nil)
			assert.NoError(t, wErr)
			assert.NotNil(t, st)
			if st != nil {
				assert.NotNil(t, st.screened)
			}
		})
	}
	wg.Wait()
}

func TestScreenerWrapEnforcementAndReportOnlyLogging(t *testing.T) {
	var httpHits atomic.Int32
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("plain-ok"))
	}))
	t.Cleanup(httpSrv.Close)

	var tlsHits atomic.Int32
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tlsHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("tls-ok"))
	}))
	t.Cleanup(tlsSrv.Close)

	tlsURL, err := url.Parse(tlsSrv.URL)
	require.NoError(t, err)
	_, tlsPortStr, err := net.SplitHostPort(tlsURL.Host)
	require.NoError(t, err)
	tlsPort, err := strconv.Atoi(tlsPortStr)
	require.NoError(t, err)

	httpURL, err := url.Parse(httpSrv.URL)
	require.NoError(t, err)

	newTLSClientTransport := func() *http.Transport {
		base, ok := tlsSrv.Client().Transport.(*http.Transport)
		require.True(t, ok)
		tr := base.Clone()
		tr.DialContext = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
		return tr
	}

	t.Run("enforce blocks class and scheme violations and redacts URLs", func(t *testing.T) {
		s := NewScreener(true)

		ctx, hook := netpolicytest.NewCapturedLogContext()
		st, err := s.WrapTransport(newTLSClientTransport(), "https", "example.invalid", nil)
		require.NoError(t, err)
		client := &http.Client{}
		require.NoError(t, st.Attach(client, nil))
		t.Cleanup(client.CloseIdleConnections)

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, tlsSrv.URL+"/v2/", nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.Equal(t, int32(0), tlsHits.Load())

		entries := hook.Entries()
		require.Len(t, entries, 1)
		assert.Equal(t, logrus.WarnLevel, entries[0].Level)
		assert.Contains(t, entries[0].Message, "destination policy")
		assert.Equal(t, "class not permitted", entries[0].Data["reason"])
		assert.Equal(t, "127.0.0.1", entries[0].Data["addr"])
		assert.Equal(t, tlsPort, entries[0].Data["port"])
		assert.Equal(t, "loopback", entries[0].Data["class"])

		hook.Reset()

		secretURL := "http://user:secretpass@" + httpURL.Host + "/blob?X-Amz-Signature=supersecret&token=abc"
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, secretURL, nil)
		require.NoError(t, err)
		resp, err = client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		assert.ErrorIs(t, err, callscreen.ErrDenied)
		assert.Equal(t, int32(0), httpHits.Load())

		entries = hook.Entries()
		require.Len(t, entries, 1)
		assert.Equal(t, logrus.WarnLevel, entries[0].Level)
		assert.Contains(t, entries[0].Message, "destination policy")
		assert.Equal(t, "scheme not permitted", entries[0].Data["reason"])
		assertRedactedLogOutput(t, entries[0], hook.Output())
	})

	t.Run("report-only allows violations and logs redacted warnings", func(t *testing.T) {
		s := NewScreener(false)

		ctx, hook := netpolicytest.NewCapturedLogContext()
		st, err := s.WrapTransport(newTLSClientTransport(), "https", "example.invalid", nil)
		require.NoError(t, err)
		client := &http.Client{}
		require.NoError(t, st.Attach(client, nil))
		t.Cleanup(client.CloseIdleConnections)

		secretURL := "http://user:secretpass@" + httpURL.Host + "/blob?X-Amz-Signature=supersecret&token=abc"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, secretURL, nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		body, readErr := io.ReadAll(resp.Body)
		assert.NoError(t, resp.Body.Close())
		require.NoError(t, readErr)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "plain-ok", string(body))
		assert.Equal(t, int32(1), httpHits.Load())

		entries := hook.Entries()
		rawOut := hook.Output()
		require.Len(t, entries, 2)
		for _, entry := range entries {
			assert.Equal(t, logrus.WarnLevel, entry.Level)
			assert.Contains(t, entry.Message, "allowed")
			assert.Contains(t, entry.Message, "would be denied under enforcement")
			assert.NotContains(t, entry.Message, "blocked")
			assertNoSecretsInLogEntry(t, entry, rawOut)
		}
		assert.Equal(t, "scheme not permitted", entries[0].Data["reason"])
		assertRedactedLogOutput(t, entries[0], rawOut)
		assert.Equal(t, "class not permitted", entries[1].Data["reason"])
		assert.Equal(t, "127.0.0.1", entries[1].Data["addr"])
		assert.Equal(t, "loopback", entries[1].Data["class"])

		hook.Reset()

		req, err = http.NewRequestWithContext(ctx, http.MethodGet, tlsSrv.URL+"/v2/", nil)
		require.NoError(t, err)
		resp, err = client.Do(req)
		require.NoError(t, err)
		body, readErr = io.ReadAll(resp.Body)
		assert.NoError(t, resp.Body.Close())
		require.NoError(t, readErr)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "tls-ok", string(body))
		assert.Equal(t, int32(1), tlsHits.Load())

		entries = hook.Entries()
		require.Len(t, entries, 1)
		assert.Equal(t, logrus.WarnLevel, entries[0].Level)
		assert.Contains(t, entries[0].Message, "allowed")
		assert.Contains(t, entries[0].Message, "would be denied under enforcement")
		assert.NotContains(t, entries[0].Message, "blocked")
		assert.Equal(t, "class not permitted", entries[0].Data["reason"])
		assert.Equal(t, "127.0.0.1", entries[0].Data["addr"])
		assert.Equal(t, tlsPort, entries[0].Data["port"])
		assert.Equal(t, "loopback", entries[0].Data["class"])
	})

	t.Run("redirect to disallowed IP class is blocked", func(t *testing.T) {
		redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		}))
		t.Cleanup(redirectSrv.Close)

		redirectURL, err := url.Parse(redirectSrv.URL)
		require.NoError(t, err)

		s := NewScreener(true)
		st, err := s.WrapTransport(&http.Transport{}, "http", redirectURL.Host, nil)
		require.NoError(t, err)
		client := &http.Client{}
		require.NoError(t, st.Attach(client, nil))
		t.Cleanup(client.CloseIdleConnections)

		resp, err := client.Get(redirectSrv.URL + "/v2/repo/manifests/latest")
		if resp != nil {
			_ = resp.Body.Close()
		}
		assert.ErrorIs(t, err, callscreen.ErrDenied)
	})
}

func TestAttachAndDecoratorValidation(t *testing.T) {
	s := NewScreener(true)
	baseTr := &http.Transport{}
	timeout := 5 * time.Second
	var updateCalled bool
	updateFn := func(c *http.Client) error {
		updateCalled = true
		c.Transport = &unwrappingDecoratorRoundTripper{rt: c.Transport}
		return nil
	}

	st, err := s.WrapTransport(baseTr, "http", "localhost:5000", &timeout)
	require.NoError(t, err)

	var client http.Client
	require.NoError(t, st.Attach(&client, updateFn))
	assert.True(t, updateCalled)
	assert.True(t, wrapsScreened(client.Transport, st.screened))

	reportST, err := NewScreener(false).WrapTransport(baseTr, "http", "localhost:5000", &timeout)
	require.NoError(t, err)
	var reportClient http.Client
	require.NoError(t, reportST.Attach(&reportClient, nil))
	assert.Same(t, reportST.screened, reportClient.Transport)

	t.Run("non-unwrapping decorator returns error", func(t *testing.T) {
		c := &http.Client{}
		err := st.Attach(c, func(cl *http.Client) error {
			cl.Transport = &plainDecoratorRoundTripper{rt: cl.Transport}
			return nil
		})
		require.Error(t, err)
		assert.Nil(t, c.Transport)
	})
}

func TestDescriptorURLClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	enforce1, err := DescriptorURLClient(true)
	require.NoError(t, err)
	enforce2, err := DescriptorURLClient(true)
	require.NoError(t, err)
	assert.Same(t, enforce1, enforce2)

	report1, err := DescriptorURLClient(false)
	require.NoError(t, err)
	report2, err := DescriptorURLClient(false)
	require.NoError(t, err)
	assert.Same(t, report1, report2)
	assert.NotSame(t, enforce1, report1)

	// Enforce mode denies plain-HTTP loopback requests.
	resp, err := enforce1.Get(srv.URL + "/layer")
	if resp != nil {
		_ = resp.Body.Close()
	}
	assert.ErrorIs(t, err, callscreen.ErrDenied)

	// Report-only mode allows plain-HTTP loopback requests and logs a warning.
	ctx, hook := netpolicytest.NewCapturedLogContext()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/layer", nil)
	require.NoError(t, err)
	resp, err = report1.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var sawWarn bool
	for _, e := range hook.Entries() {
		if e.Level == logrus.WarnLevel && strings.Contains(e.Message, "report-only") {
			sawWarn = true
		}
	}
	assert.True(t, sawWarn)
}

func TestScreenedTransportReuseAndUpdateClient(t *testing.T) {
	var newConns atomic.Int32

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Seen-Header", r.Header.Get("X-Client-Tag"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	srvURL, err := url.Parse(srv.URL)
	require.NoError(t, err)

	s := NewScreener(true)
	baseTr := &http.Transport{
		MaxIdleConns:    10,
		IdleConnTimeout: 30 * time.Second,
	}
	timeout := 5 * time.Second
	st, err := s.WrapTransport(baseTr, "http", srvURL.Host, &timeout)
	require.NoError(t, err)
	require.NotNil(t, st)

	var c1Calls, c2Calls atomic.Int32
	var c1, c2 http.Client
	require.NoError(t, st.Attach(&c1, func(c *http.Client) error {
		inner := c.Transport
		c.Transport = &unwrappingFuncRoundTripper{
			inner: inner,
			fn: func(req *http.Request) (*http.Response, error) {
				c1Calls.Add(1)
				req = req.Clone(req.Context())
				req.Header.Set("X-Client-Tag", "c1")
				return inner.RoundTrip(req)
			},
		}
		return nil
	}))
	require.NoError(t, st.Attach(&c2, func(c *http.Client) error {
		inner := c.Transport
		c.Transport = &unwrappingFuncRoundTripper{
			inner: inner,
			fn: func(req *http.Request) (*http.Response, error) {
				c2Calls.Add(1)
				req = req.Clone(req.Context())
				req.Header.Set("X-Client-Tag", "c2")
				return inner.RoundTrip(req)
			},
		}
		return nil
	}))

	// Error from updateClient must leave client untouched.
	var cErr http.Client
	sentinelErr := io.ErrClosedPipe
	err = st.Attach(&cErr, func(*http.Client) error {
		return sentinelErr
	})
	assert.ErrorIs(t, err, sentinelErr)
	assert.Nil(t, cErr.Transport)

	// Both clients share the same underlying TCP connection while running independent updateClient hooks.
	resp1, err := c1.Get(srv.URL + "/one")
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp1.Body)
	require.NoError(t, err)
	require.NoError(t, resp1.Body.Close())
	assert.Equal(t, "c1", resp1.Header.Get("X-Seen-Header"))

	resp2, err := c2.Get(srv.URL + "/two")
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp2.Body)
	require.NoError(t, err)
	require.NoError(t, resp2.Body.Close())
	assert.Equal(t, "c2", resp2.Header.Get("X-Seen-Header"))

	assert.Equal(t, int32(1), c1Calls.Load())
	assert.Equal(t, int32(1), c2Calls.Load())
	assert.Equal(t, int32(1), newConns.Load(), "both clients attached to the same ScreenedTransport should reuse one TCP connection")
}

func TestSanitizeDeniedURLError(t *testing.T) {
	s := NewScreener(true)
	st, err := s.WrapTransport(&http.Transport{}, "https", "example.invalid", nil)
	require.NoError(t, err)
	client := &http.Client{}
	require.NoError(t, st.Attach(client, nil))
	t.Cleanup(client.CloseIdleConnections)

	resp, err := client.Get("http://user:secretpass@127.0.0.1:8080/blob?ns=docker.io&X-Amz-Signature=secrettoken")
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	var origURLErr *url.Error
	require.ErrorAs(t, err, &origURLErr)
	origURLBefore := origURLErr.URL

	sanitizedErr := SanitizeDeniedURLError(err)
	assert.Equal(t, origURLBefore, origURLErr.URL, "SanitizeDeniedURLError must not mutate input *url.Error in place")
	assert.ErrorIs(t, sanitizedErr, callscreen.ErrDenied)
	assert.NotContains(t, sanitizedErr.Error(), "secretpass")
	assert.NotContains(t, sanitizedErr.Error(), "secrettoken")
	assert.NotContains(t, sanitizedErr.Error(), "docker.io")
	assert.Contains(t, sanitizedErr.Error(), "ns=%5BREDACTED%5D")
	assert.Contains(t, sanitizedErr.Error(), "X-Amz-Signature=%5BREDACTED%5D")

	nonDenied := &url.Error{
		Op:  "Get",
		URL: "https://example.invalid/v2/repo/blobs/sha256:1234?digest=sha256:1234&artifactType=test",
		Err: io.ErrUnexpectedEOF,
	}
	got := SanitizeDeniedURLError(nonDenied)
	assert.Equal(t, "https://example.invalid/v2/repo/blobs/sha256:1234?digest=sha256:1234&artifactType=test", got.(*url.Error).URL)
}

func TestScreenerCustomProxyNativeScreening(t *testing.T) {
	var directHits, proxyHits atomic.Int32
	directSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(directSrv.Close)

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		proxyHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxySrv.Close)

	proxyURL, err := url.Parse(proxySrv.URL)
	require.NoError(t, err)

	// Custom Proxy routes proxy-target.invalid through the proxy and sends all
	// other requests direct.
	tr := directSrv.Client().Transport.(*http.Transport).Clone()
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		if req.URL.Hostname() == "proxy-target.invalid" {
			return proxyURL, nil
		}
		return nil, nil
	}

	s := NewScreener(true)
	st, err := s.WrapTransport(tr, "https", "example.invalid", nil)
	require.NoError(t, err)
	require.NotNil(t, st.screened)

	var attached http.Client
	require.NoError(t, st.Attach(&attached, nil))
	assert.Same(t, st.screened, attached.Transport)

	// Direct hop to loopback is denied by the policy.
	resp, err := attached.Get(directSrv.URL + "/direct")
	if resp != nil {
		_ = resp.Body.Close()
	}
	assert.ErrorIs(t, err, callscreen.ErrDenied)
	assert.Equal(t, int32(0), directHits.Load())

	// Scheme downgrade on a proxied hop is denied before contacting the proxy.
	resp, err = attached.Get("http://proxy-target.invalid/plain")
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, callscreen.ErrDenied)
	var denial *callscreen.Denial
	require.ErrorAs(t, err, &denial)
	assert.Equal(t, callscreen.ReasonScheme, denial.Reason)
	assert.Equal(t, int32(0), proxyHits.Load())

	// HTTPS proxied hop reaches the proxy (exempt from IP-class screening).
	resp, err = attached.Get("https://proxy-target.invalid/tls")
	if resp != nil {
		_ = resp.Body.Close()
	}
	assert.Error(t, err)
	assert.NotErrorIs(t, err, callscreen.ErrDenied)
	assert.Equal(t, int32(1), proxyHits.Load())
}

func TestOnDenialFragmentRedaction(t *testing.T) {
	u, err := url.Parse("https://user:secretpass@example.com/blob?token=supersecret#access_token=fragsecret")
	require.NoError(t, err)
	denial := &callscreen.Denial{
		URL:    u,
		Reason: callscreen.ReasonScheme,
	}

	ctx, hook := netpolicytest.NewCapturedLogContext()
	onDenial(false)(ctx, denial)

	entries := hook.Entries()
	require.Len(t, entries, 1)
	assert.Equal(t, logrus.WarnLevel, entries[0].Level)
	assert.Contains(t, entries[0].Message, "allowed")
	assert.Contains(t, entries[0].Message, "would be denied under enforcement")
	assert.NotContains(t, entries[0].Message, "blocked")
	assert.NotContains(t, entries[0].Message, "fragsecret")
	assert.NotContains(t, entries[0].Message, "#")
	assert.NotContains(t, hook.Output(), "fragsecret")
	assert.Equal(t, "access_token=fragsecret", denial.URL.Fragment)
}

func TestSanitizeDeniedURLErrorPreconditionAndWrapping(t *testing.T) {
	t.Run("maps denied url error to ErrFailedPrecondition and redacts secrets and fragment", func(t *testing.T) {
		denialURL, err := url.Parse("https://user:secretpass@169.254.169.254/blob?sig=querysecret#fragsecret")
		require.NoError(t, err)
		denial := &callscreen.Denial{
			URL:    denialURL,
			Reason: callscreen.ReasonClass,
		}
		rawUE := &url.Error{
			Op:  "Get",
			URL: denialURL.String(),
			Err: denial,
		}

		got := SanitizeDeniedURLError(rawUE)
		require.Error(t, got)
		assert.ErrorIs(t, got, callscreen.ErrDenied)
		assert.ErrorIs(t, got, errdefs.ErrFailedPrecondition)
		assert.Equal(t, codes.FailedPrecondition, status.Code(errgrpc.ToGRPC(got)))

		assert.Contains(t, got.Error(), "destination policy: ")
		assert.NotContains(t, got.Error(), "secretpass")
		assert.NotContains(t, got.Error(), "querysecret")
		assert.NotContains(t, got.Error(), "fragsecret")

		var gotDenial *callscreen.Denial
		require.ErrorAs(t, got, &gotDenial)
		assert.Equal(t, callscreen.ReasonClass, gotDenial.Reason)
		assert.NotContains(t, gotDenial.Error(), "fragsecret")

		var gotUE *url.Error
		require.ErrorAs(t, got, &gotUE)
		assert.Equal(t, "https://user:xxxxx@169.254.169.254/blob?sig=%5BREDACTED%5D", gotUE.URL)
	})

	t.Run("clean URL and bare ErrDenied map to ErrFailedPrecondition", func(t *testing.T) {
		cleanUE := &url.Error{
			Op:  "Get",
			URL: "https://169.254.169.254/blob",
			Err: &callscreen.Denial{Reason: callscreen.ReasonClass},
		}
		gotClean := SanitizeDeniedURLError(cleanUE)
		assert.ErrorIs(t, gotClean, callscreen.ErrDenied)
		assert.ErrorIs(t, gotClean, errdefs.ErrFailedPrecondition)
		assert.Equal(t, codes.FailedPrecondition, status.Code(errgrpc.ToGRPC(gotClean)))

		gotBare := SanitizeDeniedURLError(callscreen.ErrDenied)
		assert.ErrorIs(t, gotBare, callscreen.ErrDenied)
		assert.ErrorIs(t, gotBare, errdefs.ErrFailedPrecondition)
		assert.Equal(t, codes.FailedPrecondition, status.Code(errgrpc.ToGRPC(gotBare)))

		nonDenied := errors.New("other error")
		assert.Same(t, nonDenied, SanitizeDeniedURLError(nonDenied))
	})

	t.Run("sanitizes a url.Error that wraps a CheckRedirect error and adds the prefix once", func(t *testing.T) {
		authUE := &url.Error{
			Op:  "Get",
			URL: "https://user:authpass@169.254.169.254/token?sig=authsecret#authfrag",
			Err: &callscreen.Denial{Reason: callscreen.ReasonClass},
		}
		first := SanitizeDeniedURLError(authUE)

		// Simulate CheckRedirect wrapping the already-sanitized error inside a new outer *url.Error with secrets.
		redirErr := fmt.Errorf("failed to authorize redirect: %w", first)
		outerUE := &url.Error{
			Op:  "Get",
			URL: "https://user:redirpass@redirect.example/blob?sig=redirsecret#redirfrag",
			Err: redirErr,
		}
		third := SanitizeDeniedURLError(outerUE)
		require.Error(t, third)
		assert.ErrorIs(t, third, callscreen.ErrDenied)
		assert.ErrorIs(t, third, errdefs.ErrFailedPrecondition)
		assert.Equal(t, codes.FailedPrecondition, status.Code(errgrpc.ToGRPC(third)))
		assert.NotContains(t, third.Error(), "authpass")
		assert.NotContains(t, third.Error(), "authsecret")
		assert.NotContains(t, third.Error(), "authfrag")
		assert.NotContains(t, third.Error(), "redirpass")
		assert.NotContains(t, third.Error(), "redirsecret")
		assert.NotContains(t, third.Error(), "redirfrag")
		assert.Equal(t, 1, strings.Count(third.Error(), "destination policy:"))

		var gotOuterUE *url.Error
		require.ErrorAs(t, third, &gotOuterUE)
		assert.Equal(t, "https://user:xxxxx@redirect.example/blob?sig=%5BREDACTED%5D", gotOuterUE.URL)
		assert.Same(t, redirErr, gotOuterUE.Err)
	})
}

func TestWrapsScreened(t *testing.T) {
	base := &http.Transport{}
	assert.True(t, wrapsScreened(base, base))
	assert.True(t, wrapsScreened(&unwrappingDecoratorRoundTripper{rt: base}, base))
	assert.False(t, wrapsScreened(&plainDecoratorRoundTripper{rt: base}, base))
}

func assertNoSecretsInLogEntry(t *testing.T, entry *logrus.Entry, rawOutput string) {
	t.Helper()
	for _, secret := range []string{"secretpass", "supersecret", "abc"} {
		assert.NotContains(t, entry.Message, secret)
		assert.NotContains(t, rawOutput, secret)
		for _, val := range entry.Data {
			if str, ok := val.(string); ok {
				assert.NotContains(t, str, secret)
			}
		}
	}
}

func assertRedactedLogOutput(t *testing.T, entry *logrus.Entry, rawOutput string) {
	t.Helper()
	assertNoSecretsInLogEntry(t, entry, rawOutput)
	unescaped, err := url.QueryUnescape(entry.Message)
	require.NoError(t, err)
	assert.Contains(t, unescaped, "[REDACTED]")
	assert.Contains(t, entry.Message, "user:xxxxx@")
}

type unwrappingDecoratorRoundTripper struct {
	rt    http.RoundTripper
	calls int
}

func (d *unwrappingDecoratorRoundTripper) Unwrap() http.RoundTripper {
	return d.rt
}

func (d *unwrappingDecoratorRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	d.calls++
	return d.rt.RoundTrip(req)
}

type plainDecoratorRoundTripper struct {
	rt    http.RoundTripper
	calls int
}

func (d *plainDecoratorRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	d.calls++
	return d.rt.RoundTrip(req)
}

type unwrappingFuncRoundTripper struct {
	inner http.RoundTripper
	fn    func(*http.Request) (*http.Response, error)
}

func (u *unwrappingFuncRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return u.fn(req)
}

func (u *unwrappingFuncRoundTripper) Unwrap() http.RoundTripper {
	return u.inner
}

func TestModeForEnforce(t *testing.T) {
	assert.Equal(t, ModeEnforce, ModeForEnforce(true))
	assert.Equal(t, ModeReportOnly, ModeForEnforce(false))
}

func TestModeContextHelpers(t *testing.T) {
	// nil context returns ModeDisabled.
	var nilCtx context.Context
	assert.Equal(t, ModeDisabled, ModeFromContext(nilCtx))

	// Unset context returns ModeDisabled.
	assert.Equal(t, ModeDisabled, ModeFromContext(context.Background()))

	// Known modes round-trip through WithMode / ModeFromContext.
	for _, mode := range []Mode{ModeDisabled, ModeEnforce, ModeReportOnly} {
		ctx := WithMode(context.Background(), mode)
		assert.Equal(t, mode, ModeFromContext(ctx))
	}
}
