// SPDX-License-Identifier: MPL-2.0

package pdf

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsPrivateOrReservedIP_ExtendedRanges(t *testing.T) {
	blocked := []struct {
		name string
		ip   string
	}{
		{"IPv4-mapped IPv6 loopback", "::ffff:127.0.0.1"},
		{"IPv4-mapped IPv6 metadata", "::ffff:169.254.169.254"},
		{"IPv4-mapped IPv6 private", "::ffff:10.0.0.1"},
		{"deprecated IPv4-compatible IPv6 loopback", "::127.0.0.1"},
		{"deprecated IPv4-compatible IPv6 metadata", "::169.254.169.254"},
		{"AWS IPv6 metadata (ULA)", "fd00:ec2::254"},
		{"this network 0.x", "0.1.2.3"},
		{"CGNAT / Alibaba metadata", "100.100.100.200"},
		{"CGNAT start", "100.64.0.1"},
		{"deprecated 6to4 relay anycast", "192.88.99.1"},
		{"multicast IPv4", "224.0.0.1"},
		{"multicast IPv6", "ff02::1"},
		{"broadcast IPv4", "255.255.255.255"},
		{"reserved 240/4", "240.0.0.1"},
		{"TEST-NET-1", "192.0.2.1"},
		{"benchmarking IPv4", "198.18.0.1"},
		{"NAT64 well-known", "64:ff9b::127.0.0.1"},
		{"6to4 embedding loopback", "2002:7f00:0001::1"},
		{"Teredo", "2001::1"},
		{"IPv6 benchmarking", "2001:2::1"},
		{"IPv6 ORCHID", "2001:10::1"},
		{"IPv6 ORCHIDv2", "2001:20::1"},
		{"IPv6 doc", "2001:db8::1"},
		{"IPv6 doc RFC 9637", "3fff::1"},
		{"IPv6 SRv6", "5f00::1"},
		{"IPv6 deprecated site-local", "fec0::1"},
	}

	for _, tc := range blocked {
		t.Run("blocked/"+tc.name, func(t *testing.T) {
			ip := net.ParseIP(tc.ip)
			require.NotNil(t, ip, "failed to parse IP %s", tc.ip)
			assert.True(t, isPrivateOrReservedIP(ip), "expected %s to be blocked", tc.ip)
		})
	}

	allowed := []struct {
		name string
		ip   string
	}{
		{"IPv4-mapped public IP", "::ffff:8.8.8.8"},
		{"global unicast IPv6", "2606:4700:4700::1111"},
	}
	for _, tc := range allowed {
		t.Run("allowed/"+tc.name, func(t *testing.T) {
			ip := net.ParseIP(tc.ip)
			require.NotNil(t, ip, "failed to parse IP %s", tc.ip)
			assert.False(t, isPrivateOrReservedIP(ip), "expected %s to be allowed", tc.ip)
		})
	}
}

func TestSafeDialContext_PreventsDNSRebindingAndMixedRecords(t *testing.T) {
	t.Run("resolves DNS once and dials pinned IP (no TOCTOU rebinding, no real network)", func(t *testing.T) {
		var lookups atomic.Int32
		lookup := func(_ context.Context, _, _ string) ([]net.IP, error) {
			n := lookups.Add(1)
			if n == 1 {
				return []net.IP{net.ParseIP("93.184.216.34")}, nil
			}
			// A second lookup would rebind to loopback/metadata.
			return []net.IP{net.ParseIP("127.0.0.1")}, nil
		}

		var dialedAddrs []string
		stubDial := func(_ context.Context, _, addr string) (net.Conn, error) {
			dialedAddrs = append(dialedAddrs, addr)
			return nil, errors.New("stub dial stop")
		}

		safeDial := newSafeDialContextWithDial(stubDial, lookup)
		_, err := safeDial(context.Background(), "tcp", "rebind.attacker.test:443")
		require.Error(t, err)
		assert.Equal(t, int32(1), lookups.Load(), "DNS must be resolved exactly once per dial")
		assert.Equal(t, []string{"93.184.216.34:443"}, dialedAddrs, "must dial the pinned IP literal directly")
	})

	t.Run("rejects hostname returning mixed public and private IPs without dialing", func(t *testing.T) {
		dialed := false
		lookup := func(_ context.Context, _, _ string) ([]net.IP, error) {
			return []net.IP{
				net.ParseIP("93.184.216.34"),
				net.ParseIP("169.254.169.254"),
			}, nil
		}
		safeDial := newSafeDialContextWithDial(func(_ context.Context, _, _ string) (net.Conn, error) {
			dialed = true
			return nil, nil
		}, lookup)
		_, err := safeDial(context.Background(), "tcp", "dual.attacker.test:80")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "private or reserved IP")
		assert.False(t, dialed)
	})

	t.Run("rejects IPv6 zone IDs and IPv4-mapped/compatible loopback literals immediately without DNS", func(t *testing.T) {
		dnsCalled := false
		lookup := func(_ context.Context, _, _ string) ([]net.IP, error) {
			dnsCalled = true
			return nil, errors.New("should not call DNS")
		}
		safeDial := newSafeDialContextWithDial(func(_ context.Context, _, _ string) (net.Conn, error) {
			return nil, errors.New("should not dial")
		}, lookup)

		for _, target := range []string{
			"[fe80::1%eth0]:80",
			"[::ffff:127.0.0.1]:80",
			"[::127.0.0.1]:80",
			"[fd00:ec2::254]:80",
		} {
			_, err := safeDial(context.Background(), "tcp", target)
			require.Error(t, err, "target %s must be rejected", target)
			assert.Contains(t, err.Error(), "private or reserved IP")
		}
		assert.False(t, dnsCalled, "IP literals with or without zones must not invoke DNS")
	})

	t.Run("ignores HTTP_PROXY environment variable and blocks redirects", func(t *testing.T) {
		t.Setenv("HTTP_PROXY", "http://127.0.0.1:9999")
		client := newSafeHTTPClient(time.Second, defaultIPLookup)
		defer client.CloseIdleConnections()
		tr, ok := client.Transport.(*http.Transport)
		require.True(t, ok)
		assert.Nil(t, tr.Proxy)
		assert.ErrorIs(t, client.CheckRedirect(&http.Request{}, nil), http.ErrUseLastResponse)
	})
}

func TestStripHopByHopHeaders_MultipleConnectionHeaders(t *testing.T) {
	h := http.Header{}
	h.Add("Connection", "X-Custom-Hop-1, keep-alive")
	h.Add("Connection", "X-Custom-Hop-2")
	h.Set("X-Custom-Hop-1", "a")
	h.Set("X-Custom-Hop-2", "b")
	h.Set("Proxy-Authorization", "secret")
	h.Set("X-Keep", "ok")

	stripHopByHopHeaders(h)
	assert.Empty(t, h.Get("Connection"))
	assert.Empty(t, h.Get("X-Custom-Hop-1"))
	assert.Empty(t, h.Get("X-Custom-Hop-2"))
	assert.Empty(t, h.Get("Proxy-Authorization"))
	assert.Equal(t, "ok", h.Get("X-Keep"))
}

func TestSSRFProxy(t *testing.T) {
	// Simulated Shaper server (allowed baseURL)
	var baseHits atomic.Int32
	shaperSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		baseHits.Add(1)
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("shaper-ok:" + r.URL.Path + "|auth=" + r.Header.Get("Authorization")))
	}))
	defer shaperSrv.Close()

	// Simulated internal service on another loopback port (must be blocked)
	var internalHits atomic.Int32
	internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHits.Add(1)
		_, _ = w.Write([]byte("INTERNAL-SECRET"))
	}))
	defer internalSrv.Close()

	// Lookup stub: resolves "rebind.test" -> 127.0.0.1, "metadata.test" -> 169.254.169.254
	stubLookup := func(_ context.Context, _, host string) ([]net.IP, error) {
		switch host {
		case "rebind.test":
			return []net.IP{net.ParseIP("127.0.0.1")}, nil
		case "metadata.test":
			return []net.IP{net.ParseIP("169.254.169.254")}, nil
		default:
			return nil, &net.DNSError{Err: "no such host", Name: host}
		}
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	proxy, err := startSSRFProxyWithLookup(context.Background(), shaperSrv.URL, logger, stubLookup)
	require.NoError(t, err)
	defer proxy.Close()

	proxyURL, err := url.Parse("http://" + proxy.Addr())
	require.NoError(t, err)
	proxyClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	t.Run("allows requests to Shaper baseURL and preserves Authorization", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, shaperSrv.URL+"/_internal/pdfview/dash1", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer scoped-jwt")
		resp, err := proxyClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "shaper-ok:/_internal/pdfview/dash1|auth=Bearer scoped-jwt", string(body))
		assert.Equal(t, int32(1), baseHits.Load())
	})

	t.Run("returns 3xx redirects without auto-following so next hop is validated", func(t *testing.T) {
		resp, err := proxyClient.Get(shaperSrv.URL + "/redirect")
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusFound, resp.StatusCode)
		assert.Equal(t, "http://169.254.169.254/latest/meta-data/", resp.Header.Get("Location"))
	})

	t.Run("blocks mismatched Host header", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, shaperSrv.URL+"/", nil)
		req.Host = "internal.corp"
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("blocks non-absolute URL", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
		require.NoError(t, err)
		defer conn.Close()
		_, err = io.WriteString(conn, "GET /relative HTTP/1.1\r\nHost: "+proxy.Addr()+"\r\n\r\n")
		require.NoError(t, err)
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	})

	t.Run("blocks requests to other loopback ports", func(t *testing.T) {
		resp, err := proxyClient.Get(internalSrv.URL + "/secret.png")
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		assert.Equal(t, int32(0), internalHits.Load())
	})

	t.Run("blocks requests to cloud metadata endpoint", func(t *testing.T) {
		resp, err := proxyClient.Get("http://169.254.169.254/latest/meta-data/")
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	})

	t.Run("blocks hostname resolving to loopback or metadata", func(t *testing.T) {
		_, internalPort, err := net.SplitHostPort(internalSrv.Listener.Addr().String())
		require.NoError(t, err)

		resp, err := proxyClient.Get("http://rebind.test:" + internalPort + "/secret.png")
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		assert.Equal(t, int32(0), internalHits.Load())

		resp2, err := proxyClient.Get("http://metadata.test/latest/meta-data/")
		require.NoError(t, err)
		defer resp2.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp2.StatusCode)
	})

	t.Run("blocks self-loop requests to proxy address", func(t *testing.T) {
		resp, err := proxyClient.Get("http://" + proxy.Addr() + "/")
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	})

	t.Run("blocks non-read HTTP methods to external hosts", func(t *testing.T) {
		resp, err := proxyClient.Post("http://93.184.216.34/exfil", "text/plain", nil)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	})

	t.Run("blocks CONNECT tunnels to loopback, metadata, IPv6 private, HTTP baseURL, and mismatched Host", func(t *testing.T) {
		targets := []struct {
			reqTarget string
			hostHdr   string
		}{
			{internalSrv.Listener.Addr().String(), internalSrv.Listener.Addr().String()},
			{"169.254.169.254:443", "169.254.169.254:443"},
			{"[::1]:443", "[::1]:443"},
			{"[::ffff:127.0.0.1]:443", "[::ffff:127.0.0.1]:443"},
			{"[::127.0.0.1]:443", "[::127.0.0.1]:443"},
			{"[fd00:ec2::254]:443", "[fd00:ec2::254]:443"},
			{"rebind.test:443", "rebind.test:443"},
			{"metadata.test:443", "metadata.test:443"},
			{proxy.Addr(), proxy.Addr()},
			{shaperSrv.Listener.Addr().String(), shaperSrv.Listener.Addr().String()}, // baseURL is HTTP
			{"93.184.216.34:443", "127.0.0.1:443"},                                   // target vs Host mismatch
		}
		for _, tc := range targets {
			conn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
			require.NoError(t, err)
			_, err = io.WriteString(conn, "CONNECT "+tc.reqTarget+" HTTP/1.1\r\nHost: "+tc.hostHdr+"\r\n\r\n")
			require.NoError(t, err)
			resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
			require.NoError(t, err)
			_ = resp.Body.Close()
			_ = conn.Close()
			assert.Equal(t, http.StatusForbidden, resp.StatusCode, "CONNECT %s (Host: %s) should be forbidden", tc.reqTarget, tc.hostHdr)
		}
		assert.Equal(t, int32(0), internalHits.Load())
	})
}

func TestSSRFProxy_HTTPSBaseOriginConnectTunnelAndShutdown(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("https-base-ok:" + r.URL.Path))
	}))
	defer tlsSrv.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	proxy, err := startSSRFProxyWithLookup(context.Background(), tlsSrv.URL, logger, defaultIPLookup)
	require.NoError(t, err)

	proxyURL, err := url.Parse("http://" + proxy.Addr())
	require.NoError(t, err)
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}

	resp, err := client.Get(tlsSrv.URL + "/_internal/pdfview/tls-dash")
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "https-base-ok:/_internal/pdfview/tls-dash", string(body))

	// Open an idle CONNECT tunnel and verify proxy.Close() shuts down cleanly without hanging or racing.
	conn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
	require.NoError(t, err)
	defer conn.Close()
	tlsHostPort := tlsSrv.Listener.Addr().String()
	_, err = io.WriteString(conn, "CONNECT "+tlsHostPort+" HTTP/1.1\r\nHost: "+tlsHostPort+"\r\n\r\n")
	require.NoError(t, err)
	connectResp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, connectResp.StatusCode)

	closed := make(chan struct{})
	go func() {
		proxy.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("proxy.Close() hung with active CONNECT tunnel")
	}
}
