package webutil

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/labstack/echo/v5"
)

var defaultIPExtractor = echo.ExtractIPFromXFFHeader()

// isTrustedProxyRemoteAddr reports whether remoteAddr belongs to a loopback or
// RFC1918/ULA private network. Link-local addresses are deliberately excluded
// so cloud metadata/link-local peers are not treated as trusted proxies.
// Forwarding headers from untrusted public client addresses must never be trusted.
func isTrustedProxyRemoteAddr(remoteAddr string) bool {
	if remoteAddr == "" {
		return false
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil || !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsPrivate()
}

// ExtractClientIP extracts the client IP address from echo.Context, handling reverse proxy headers with fallback to RemoteAddr.
// If the Echo instance has an IPExtractor configured, it delegates to ctx.RealIP().
// Otherwise, it uses a secure default extractor (ExtractIPFromXFFHeader) to prevent X-Forwarded-For spoofing.
func ExtractClientIP(ctx *echo.Context) string {
	if ctx == nil {
		return ""
	}
	var id string
	if ctx.Echo() != nil && ctx.Echo().IPExtractor != nil {
		id = ctx.RealIP()
	} else if ctx.Request() != nil {
		id = defaultIPExtractor(ctx.Request())
	}
	if id == "" && ctx.Request() != nil {
		host, _, err := net.SplitHostPort(ctx.Request().RemoteAddr)
		if err == nil {
			id = host
		} else {
			id = ctx.Request().RemoteAddr
		}
	}
	return id
}

// NormalizeBasePath ensures an operator-configured base path has a leading
// slash (unless it is an explicit http(s) URL) and a trailing slash.
// Protocol-relative prefixes such as "//evil.com" are rejected and fall back to "/".
func NormalizeBasePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/"
	}
	if strings.HasPrefix(p, "//") {
		return "/"
	}
	if !strings.HasPrefix(p, "http://") && !strings.HasPrefix(p, "https://") && p[0] != '/' {
		p = "/" + p
	}
	if p[len(p)-1] != '/' {
		p += "/"
	}
	return p
}

// SanitizeForwardedPrefix validates an untrusted X-Forwarded-Prefix header
// value and returns a normalized relative path ("/" or "/segment/.../").
// Protocol-relative ("//..."), absolute URLs ("http://...", "https://..."),
// schemes (":"), backslashes, dot-segments ("..", "."), repeated slashes,
// query/fragment characters, and non-path characters are rejected.
func SanitizeForwardedPrefix(raw string) (string, bool) {
	p := strings.TrimSpace(raw)
	if p == "" || len(p) > 512 {
		return "", false
	}
	if strings.HasPrefix(p, "//") {
		return "", false
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '/' && c != '-' && c != '_' && c != '.' && c != '~' {
			return "", false
		}
	}
	if p[0] != '/' {
		p = "/" + p
	}
	if p[len(p)-1] != '/' {
		p += "/"
	}
	if p == "/" {
		return "/", true
	}
	if strings.Contains(p, "//") {
		return "", false
	}
	for _, seg := range strings.Split(strings.Trim(p, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	return p, true
}

// ResolveBasePath returns the effective base path for a request.
// X-Forwarded-Prefix is honored only when the request comes from a trusted
// loopback/private reverse proxy and carries a valid relative path prefix.
// Otherwise the configured basePath is used.
func ResolveBasePath(c *echo.Context, configuredBasePath string) string {
	if c != nil && c.Request() != nil && isTrustedProxyRemoteAddr(c.Request().RemoteAddr) {
		if vals := c.Request().Header.Values("X-Forwarded-Prefix"); len(vals) == 1 && vals[0] != "" {
			if clean, ok := SanitizeForwardedPrefix(vals[0]); ok {
				return clean
			}
		}
	}
	return configuredBasePath
}

// IsTrustedProxy reports whether the immediate peer IP (r.RemoteAddr) belongs to a
// trusted loopback or RFC1918/ULA private reverse proxy network.
func IsTrustedProxy(r *http.Request) bool {
	if r == nil {
		return false
	}
	return isTrustedProxyRemoteAddr(r.RemoteAddr)
}

// GetRequestURL reconstructs the full URL, honoring X-Forwarded-* headers only
// when the immediate peer is a trusted loopback/private reverse proxy.
func GetRequestURL(r *http.Request) *url.URL {
	trustedProxy := isTrustedProxyRemoteAddr(r.RemoteAddr)

	// Start with the scheme (http/https)
	scheme := "http"
	if r.TLS != nil || (trustedProxy && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")) {
		scheme = "https"
	}

	// Determine the host
	host := r.Host
	if host == "" && trustedProxy {
		host = r.Header.Get("X-Forwarded-Host")
	}
	if host == "" {
		host = r.Header.Get("Host")
	}
	if host == "" {
		host = r.URL.Host
	}

	// Construct the full URL
	fullURL := url.URL{
		Scheme: scheme,
		Host:   host,
		Path:   r.URL.Path,
	}

	// Add query parameters
	fullURL.RawQuery = r.URL.RawQuery

	return &fullURL
}

const errorReasonContextKey = "shaper_error_reason"

// SetErrorReason attaches a bounded, low-cardinality error reason to the Echo context
// so HTTP metrics can classify what went wrong.
func SetErrorReason(c *echo.Context, reason string) {
	if c == nil || reason == "" {
		return
	}
	c.Set(errorReasonContextKey, reason)
}

// ErrorReason returns any error reason previously attached via SetErrorReason.
func ErrorReason(c *echo.Context) string {
	if c == nil {
		return ""
	}
	if reason, ok := c.Get(errorReasonContextKey).(string); ok {
		return reason
	}
	return ""
}
