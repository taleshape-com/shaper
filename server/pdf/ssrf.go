// SPDX-License-Identifier: MPL-2.0

package pdf

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/chromedp"
)

var (
	// ipv6GlobalUnicast is the IANA Global Unicast IPv6 allocation (2000::/3).
	// Failing closed on IPv6 addresses outside this range automatically blocks
	// deprecated IPv4-compatible IPv6 (::/96 such as ::127.0.0.1), NAT64,
	// discard, SRv6, ULA, link-local, site-local, multicast, and unallocated space.
	ipv6GlobalUnicast = netip.MustParsePrefix("2000::/3")

	// reservedIPPrefixes covers non-public IANA special-purpose IPv4 ranges and
	// special-purpose IPv6 allocations inside 2000::/3.
	reservedIPPrefixes = mustParsePrefixes([]string{
		// IPv4 special-purpose ranges
		"0.0.0.0/8",       // "This network" (often routed to loopback on Linux)
		"100.64.0.0/10",   // Shared Address Space / CGNAT (incl. Alibaba metadata 100.100.100.200)
		"192.0.0.0/24",    // IETF Protocol Assignments
		"192.0.2.0/24",    // TEST-NET-1
		"192.88.99.0/24",  // Deprecated 6to4 relay anycast
		"198.18.0.0/15",   // Benchmarking
		"198.51.100.0/24", // TEST-NET-2
		"203.0.113.0/24",  // TEST-NET-3
		"240.0.0.0/4",     // Reserved for future use + limited broadcast 255.255.255.255

		// IPv6 special-purpose ranges inside 2000::/3
		"2001::/32",     // Teredo tunneling
		"2001:2::/48",   // Benchmarking
		"2001:10::/28",  // Deprecated ORCHID
		"2001:20::/28",  // ORCHIDv2
		"2001:db8::/32", // Documentation
		"2002::/16",     // 6to4 (can embed private/loopback IPv4)
		"3fff::/20",     // Documentation (RFC 9637)
	})
)

func mustParsePrefixes(raw []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(raw))
	for _, s := range raw {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

// isPrivateOrReservedIP checks if an IP address is in a private, loopback,
// link-local, metadata, CGNAT, multicast, or other non-public reserved range
// that must not be reached via SSRF.
func isPrivateOrReservedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	return isPrivateOrReservedAddr(addr)
}

func isPrivateOrReservedAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	// Unmap IPv4-mapped IPv6 addresses (e.g. ::ffff:127.0.0.1, ::ffff:169.254.169.254)
	// so they are checked against all IPv4 rules.
	addr = addr.Unmap()
	if !addr.IsValid() {
		return true
	}
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	if addr.Is6() && !ipv6GlobalUnicast.Contains(addr) {
		return true
	}
	for _, prefix := range reservedIPPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// ipLookupFunc abstracts DNS resolution for testing and single-resolution pinning.
type ipLookupFunc func(ctx context.Context, network, host string) ([]net.IP, error)

// rawDialFunc abstracts the final TCP dial of a validated IP:port for testing.
type rawDialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func defaultIPLookup(ctx context.Context, network, host string) ([]net.IP, error) {
	return net.DefaultResolver.LookupIP(ctx, network, host)
}

// resolveAndValidatePublicIPs resolves host (or parses an IP literal) once and
// rejects the host if ANY resolved address is private, reserved, or carries an
// IPv6 zone identifier.
func resolveAndValidatePublicIPs(ctx context.Context, host string, lookup ipLookupFunc) ([]net.IP, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, fmt.Errorf("missing hostname")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() != "" {
			return nil, fmt.Errorf("private or reserved IP address with zone not allowed: %s", host)
		}
		if isPrivateOrReservedAddr(addr) {
			return nil, fmt.Errorf("private or reserved IP address not allowed: %s", addr.Unmap())
		}
		unmapped := addr.Unmap()
		return []net.IP{net.IP(unmapped.AsSlice())}, nil
	}
	if lookup == nil {
		lookup = defaultIPLookup
	}
	ips, err := lookup(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve hostname: %w", err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("hostname resolved to no addresses")
	}
	validated := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		addr, ok := netip.AddrFromSlice(ip)
		if !ok || isPrivateOrReservedAddr(addr) {
			return nil, fmt.Errorf("hostname resolves to private or reserved IP address: %s", ip)
		}
		unmapped := addr.Unmap()
		validated = append(validated, net.IP(unmapped.AsSlice()))
	}
	return validated, nil
}

// validateImageURLHost is a check-only helper used by unit tests; production
// fetches must use newSafeDialContext / newSafeHTTPClient so DNS resolution and
// dialing happen atomically without TOCTOU DNS rebinding.
func validateImageURLHost(imageURL string) error {
	parsed, err := url.Parse(imageURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	_, err = resolveAndValidatePublicIPs(context.Background(), parsed.Hostname(), defaultIPLookup)
	return err
}

// newSafeDialContext returns a DialContext function that resolves DNS once,
// verifies that every resolved IP is public, and dials the validated IP literal
// directly. This eliminates check-then-use DNS rebinding races.
func newSafeDialContext(dialer *net.Dialer, lookup ipLookupFunc) rawDialFunc {
	if dialer == nil {
		dialer = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	}
	return newSafeDialContextWithDial(dialer.DialContext, lookup)
}

func newSafeDialContextWithDial(rawDial rawDialFunc, lookup ipLookupFunc) rawDialFunc {
	if lookup == nil {
		lookup = defaultIPLookup
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch network {
		case "tcp", "tcp4", "tcp6":
		default:
			return nil, fmt.Errorf("unsupported network %q", network)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid target address: %w", err)
		}
		if err := validateTCPPort(port); err != nil {
			return nil, err
		}
		ips, err := resolveAndValidatePublicIPs(ctx, host, lookup)
		if err != nil {
			return nil, err
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := rawDial(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr == nil {
			lastErr = errors.New("no valid IP addresses to dial")
		}
		return nil, lastErr
	}
}

func validateTCPPort(port string) error {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("invalid TCP port %q", port)
	}
	return nil
}

func newSafeTransport(lookup ipLookupFunc) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Transport{
		// Explicitly disable environment proxy lookup so HTTP_PROXY cannot
		// bypass SSRF IP validation.
		Proxy:                 nil,
		DialContext:           newSafeDialContext(dialer, lookup),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func newSafeHTTPClient(timeout time.Duration, lookup ipLookupFunc) *http.Client {
	transport := newSafeTransport(lookup)
	transport.DisableKeepAlives = true
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		// Disable redirects to prevent SSRF via redirect to internal IPs.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type parsedOrigin struct {
	scheme string
	host   string
	port   string
}

func parseOrigin(rawURL string) (parsedOrigin, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return parsedOrigin{}, fmt.Errorf("invalid base URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return parsedOrigin{}, fmt.Errorf("unsupported base URL scheme %q", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return parsedOrigin{}, fmt.Errorf("missing base URL host")
	}
	port := defaultPortForScheme(scheme, u.Port())
	if err := validateTCPPort(port); err != nil {
		return parsedOrigin{}, err
	}
	return parsedOrigin{scheme: scheme, host: host, port: port}, nil
}

func defaultPortForScheme(scheme, port string) string {
	if port != "" {
		return port
	}
	if strings.EqualFold(scheme, "https") {
		return "443"
	}
	return "80"
}

func parseHostHeader(rawHost, scheme string) (string, string, error) {
	u, err := url.Parse(scheme + "://" + rawHost)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", "", fmt.Errorf("invalid Host header")
	}
	port := defaultPortForScheme(scheme, u.Port())
	if err := validateTCPPort(port); err != nil {
		return "", "", err
	}
	return strings.ToLower(u.Hostname()), port, nil
}

func (o parsedOrigin) matches(scheme, host, port string) bool {
	return strings.EqualFold(o.scheme, scheme) &&
		strings.EqualFold(o.host, host) &&
		o.port == port
}

func (o parsedOrigin) matchesHostPort(host, port string) bool {
	return strings.EqualFold(o.host, host) && o.port == port
}

// ssrfProxy is an ephemeral loopback HTTP/HTTPS CONNECT proxy attached to each
// headless Chrome PDF/PNG export. It allows Chrome to reach Shaper's own
// baseURL while routing every external HTTP(S) connection through a DNS-pinned
// SSRF-safe dialer that blocks loopback, private, link-local/metadata, CGNAT,
// and reserved IP ranges.
type ssrfProxy struct {
	listener      net.Listener
	server        *http.Server
	baseOrigin    parsedOrigin
	proxyHost     string
	proxyPort     string
	baseTransport *http.Transport
	baseDialer    *net.Dialer
	safeTransport *http.Transport
	safeDial      rawDialFunc
	logger        *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc

	mu          sync.Mutex
	closed      bool
	activeConns map[net.Conn]struct{}
	wg          sync.WaitGroup
}

func startSSRFProxy(parentCtx context.Context, baseURL string, logger *slog.Logger) (*ssrfProxy, error) {
	return startSSRFProxyWithLookup(parentCtx, baseURL, logger, defaultIPLookup)
}

func startSSRFProxyWithLookup(parentCtx context.Context, baseURL string, logger *slog.Logger, lookup ipLookupFunc) (*ssrfProxy, error) {
	origin, err := parseOrigin(baseURL)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("failed to start SSRF proxy listener: %w", err)
	}
	proxyHost, proxyPort, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		return nil, err
	}

	ctx, cancel := context.WithCancel(parentCtx)
	baseDialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	safeDialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	safeDial := newSafeDialContext(safeDialer, lookup)

	p := &ssrfProxy{
		listener:   ln,
		baseOrigin: origin,
		proxyHost:  proxyHost,
		proxyPort:  proxyPort,
		baseDialer: baseDialer,
		baseTransport: &http.Transport{
			Proxy:                 nil,
			DialContext:           baseDialer.DialContext,
			MaxIdleConns:          16,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		},
		safeDial: safeDial,
		safeTransport: &http.Transport{
			Proxy:                 nil,
			DialContext:           safeDial,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          16,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 15 * time.Second,
		},
		logger:      logger,
		ctx:         ctx,
		cancel:      cancel,
		activeConns: make(map[net.Conn]struct{}),
	}

	p.server = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
	}

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		_ = p.server.Serve(ln)
	}()

	return p, nil
}

func (p *ssrfProxy) Addr() string {
	return p.listener.Addr().String()
}

func (p *ssrfProxy) Close() {
	p.mu.Lock()
	p.closed = true
	conns := make([]net.Conn, 0, len(p.activeConns))
	for conn := range p.activeConns {
		conns = append(conns, conn)
	}
	p.mu.Unlock()

	p.cancel()
	_ = p.server.Close()
	for _, conn := range conns {
		_ = conn.Close()
	}
	p.baseTransport.CloseIdleConnections()
	p.safeTransport.CloseIdleConnections()
	p.wg.Wait()
}

func (p *ssrfProxy) beginTunnel() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.wg.Add(1)
	return true
}

func (p *ssrfProxy) trackConn(c net.Conn) bool {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = c.Close()
		return false
	}
	p.activeConns[c] = struct{}{}
	p.mu.Unlock()
	return true
}

func (p *ssrfProxy) untrackConn(c net.Conn) {
	p.mu.Lock()
	delete(p.activeConns, c)
	p.mu.Unlock()
}

func (p *ssrfProxy) isSelfAddr(host, port string) bool {
	if port != p.proxyPort {
		return false
	}
	if strings.EqualFold(host, p.proxyHost) || strings.EqualFold(host, "localhost") {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil && addr.Unmap().IsLoopback() {
		return true
	}
	return false
}

func (p *ssrfProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleHTTP(w, r)
}

func (p *ssrfProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	if !p.beginTunnel() {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	defer p.wg.Done()

	target := ""
	if r.URL != nil && r.URL.Host != "" {
		target = r.URL.Host
	} else {
		target = r.Host
	}
	if r.URL != nil && r.URL.Host != "" && r.Host != "" && !strings.EqualFold(r.URL.Host, r.Host) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	host, port, err := net.SplitHostPort(target)
	if err != nil {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if err := validateTCPPort(port); err != nil {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if p.isSelfAddr(host, port) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	var upstream net.Conn
	// Allow direct CONNECT to baseOrigin only when baseURL itself is HTTPS.
	if p.baseOrigin.scheme == "https" && p.baseOrigin.matchesHostPort(host, port) {
		upstream, err = p.baseDialer.DialContext(p.ctx, "tcp", net.JoinHostPort(host, port))
	} else {
		upstream, err = p.safeDial(p.ctx, "tcp", net.JoinHostPort(host, port))
	}
	if err != nil {
		if p.logger != nil {
			p.logger.Debug("blocked or failed CONNECT in report export proxy", slog.String("host", host), slog.String("port", port), slog.Any("error", err))
		}
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "Proxy hijack unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, clientBuf, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}

	if !p.trackConn(upstream) {
		_ = clientConn.Close()
		return
	}
	if !p.trackConn(clientConn) {
		p.untrackConn(upstream)
		_ = upstream.Close()
		return
	}
	defer func() {
		p.untrackConn(upstream)
		p.untrackConn(clientConn)
		_ = upstream.Close()
		_ = clientConn.Close()
	}()

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	done := make(chan struct{}, 2)
	go func() {
		defer func() { done <- struct{}{} }()
		if clientBuf != nil && clientBuf.Reader.Buffered() > 0 {
			if _, err := io.CopyN(upstream, clientBuf.Reader, int64(clientBuf.Reader.Buffered())); err != nil {
				return
			}
		}
		_, _ = io.Copy(upstream, clientConn)
		if tc, ok := upstream.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		_, _ = io.Copy(clientConn, upstream)
		if tc, ok := clientConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()

	// Wait for both copy directions to complete cleanly (respecting TCP half-close),
	// or force-close both sockets if the export context is canceled.
	remaining := 2
	for remaining > 0 {
		select {
		case <-done:
			remaining--
			if remaining == 1 {
				// Bound half-open peer stalls after one direction finishes.
				deadline := time.Now().Add(5 * time.Second)
				_ = upstream.SetDeadline(deadline)
				_ = clientConn.SetDeadline(deadline)
			}
		case <-p.ctx.Done():
			_ = upstream.Close()
			_ = clientConn.Close()
			for remaining > 0 {
				<-done
				remaining--
			}
		}
	}
}

var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Proxy-Connection",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

func stripHopByHopHeaders(h http.Header) {
	for _, connHdr := range h.Values("Connection") {
		for _, field := range strings.Split(connHdr, ",") {
			if f := strings.TrimSpace(field); f != "" {
				h.Del(f)
			}
		}
	}
	for _, k := range hopByHopHeaders {
		h.Del(k)
	}
}

func (p *ssrfProxy) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL == nil || !r.URL.IsAbs() {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	scheme := strings.ToLower(r.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	host := strings.ToLower(r.URL.Hostname())
	if host == "" {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	port := defaultPortForScheme(scheme, r.URL.Port())
	if err := validateTCPPort(port); err != nil {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	// Reject requests whose Host header disagrees with the validated request-target.
	if r.Host != "" {
		hdrHost, hdrPort, err := parseHostHeader(r.Host, scheme)
		if err != nil || !strings.EqualFold(hdrHost, host) || hdrPort != port {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
	}
	if p.isSelfAddr(host, port) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	isBase := p.baseOrigin.matches(scheme, host, port)
	if !isBase {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
	}

	reqCtx, cancel := context.WithCancel(p.ctx)
	defer cancel()
	go func() {
		select {
		case <-r.Context().Done():
			cancel()
		case <-reqCtx.Done():
		}
	}()

	outReq := r.Clone(reqCtx)
	outReq.RequestURI = ""
	outReq.Host = outReq.URL.Host
	stripHopByHopHeaders(outReq.Header)
	if !isBase {
		outReq.URL.User = nil
		outReq.Header.Del("Authorization")
		outReq.Header.Del("Cookie")
		outReq.Header.Del("Referer")
	}

	var transport *http.Transport
	if isBase {
		transport = p.baseTransport
	} else {
		transport = p.safeTransport
	}

	// Use RoundTrip directly so 3xx redirects are returned to Chrome and every
	// redirect hop is re-validated by this proxy.
	resp, err := transport.RoundTrip(outReq)
	if err != nil {
		if p.logger != nil {
			p.logger.Debug("blocked or failed HTTP request in report export proxy", slog.String("host", host), slog.String("port", port), slog.Any("error", err))
		}
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	defer resp.Body.Close()

	dstHeaders := w.Header()
	for k, vals := range resp.Header {
		for _, v := range vals {
			dstHeaders.Add(k, v)
		}
	}
	stripHopByHopHeaders(dstHeaders)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func chromeAllocOptions(width, height int, proxyAddr string, noChromeSandbox bool) []chromedp.ExecAllocatorOption {
	opts := append(
		chromedp.DefaultExecAllocatorOptions[:],
		chromedp.WindowSize(width, height),
		chromedp.ProxyServer("http://"+proxyAddr),
		// Route loopback destinations through our proxy too so Chrome cannot
		// bypass SSRF filtering by targeting localhost/127.0.0.1/[::1].
		chromedp.Flag("proxy-bypass-list", "<-loopback>"),
		// Fail closed on any direct out-of-proxy DNS resolution attempt.
		chromedp.Flag("host-resolver-rules", "MAP * ~NOTFOUND , EXCLUDE 127.0.0.1"),
		chromedp.Flag("disable-background-networking", true),
		chromedp.Flag("dns-prefetch-disable", true),
		chromedp.Flag("force-webrtc-ip-handling-policy", "disable_non_proxied_udp"),
		chromedp.Flag("disable-quic", true),
	)
	if noChromeSandbox {
		opts = append(opts, chromedp.NoSandbox)
	}
	return opts
}
