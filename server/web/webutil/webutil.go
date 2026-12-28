package webutil

import (
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/labstack/echo/v4"
)

var defaultIPExtractor = echo.ExtractIPFromXFFHeader()

// ExtractClientIP extracts the client IP address from echo.Context, handling reverse proxy headers with fallback to RemoteAddr.
// If the Echo instance has an IPExtractor configured, it delegates to ctx.RealIP().
// Otherwise, it uses a secure default extractor (ExtractIPFromXFFHeader) to prevent X-Forwarded-For spoofing.
func ExtractClientIP(ctx echo.Context) string {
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

// NormalizeBasePath ensures the path has a leading slash and trailing slash.
func NormalizeBasePath(p string) string {
	if p == "" {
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

// ResolveBasePath returns the effective base path for a request.
// If X-Forwarded-Prefix header is present, it takes precedence.
// Otherwise the configured basePath is used.
func ResolveBasePath(c echo.Context, configuredBasePath string) string {
	if prefix := c.Request().Header.Get("X-Forwarded-Prefix"); prefix != "" {
		return NormalizeBasePath(prefix)
	}
	return configuredBasePath
}

// IsTrustedProxy reports whether the immediate peer IP (r.RemoteAddr) is on a loopback,
// link-local, or private network, matching Echo's default X-Forwarded-* trust boundary.
func IsTrustedProxy(r *http.Request) bool {
	if r == nil || r.RemoteAddr == "" {
		return false
	}
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

// SanitizeForwardedPrefix validates an X-Forwarded-Prefix path value, rejecting absolute URLs,
// protocol-relative prefixes, query/fragment injection, traversal, whitespace, and control characters.
func SanitizeForwardedPrefix(prefix string) (string, bool) {
	if prefix == "" {
		return "", false
	}
	if strings.Contains(prefix, "://") || strings.HasPrefix(prefix, "//") {
		return "", false
	}
	if strings.ContainsAny(prefix, "?#\\") {
		return "", false
	}
	for _, r := range prefix {
		if r <= 0x20 || r == 0x7f {
			return "", false
		}
	}
	for _, seg := range strings.Split(prefix, "/") {
		if seg == ".." {
			return "", false
		}
	}
	return NormalizeBasePath(prefix), true
}

// GetRequestURL reconstructs the full URL, handling reverse proxy scenarios
func GetRequestURL(r *http.Request) *url.URL {
	// Start with the scheme (http/https)
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}

	// Determine the host
	host := r.Host
	if host == "" {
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
