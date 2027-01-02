// SPDX-License-Identifier: MPL-2.0

// TODO: rate limit https://echo.labstack.com/docs/middleware/rate-limiter
// TODO: TLS https://echo.labstack.com/docs/cookbook/auto-tls#server
package web

import (
	"context"
	"crypto/tls"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"shaper/server/core"
	"strings"
	"sync"
	"time"

	echoprometheus "github.com/labstack/echo-prometheus"
	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	slogecho "github.com/samber/slog-echo/v2"
	"golang.org/x/crypto/acme/autocert"
)

const (
	DEFAULT_HTTP_PORT  = "80"
	DEFAULT_HTTPS_PORT = "443"
)

func newEcho(
	addr string,
	app *core.App,
	frontendFS fs.FS,
	modTime time.Time,
	customCSS any,
	favicon,
	tlsDomain,
	pdfDateFormat,
	corsDomains string,
) *echo.Echo {
	e, _ := newEchoWithCleanup(addr, app, frontendFS, modTime, customCSS, favicon, tlsDomain, pdfDateFormat, corsDomains)
	return e
}

func newEchoWithCleanup(
	addr string,
	app *core.App,
	frontendFS fs.FS,
	modTime time.Time,
	customCSS any,
	favicon,
	tlsDomain,
	pdfDateFormat,
	corsDomains string,
) (*echo.Echo, func()) {
	logger := app.Logger
	if logger == nil {
		logger = slog.Default()
	}
	webLogger := logger.WithGroup("web")

	// Echo instance
	e := echo.New()
	e.Logger = webLogger

	// Configure safe IP extractor to prevent X-Forwarded-For spoofing attacks (CVE-2026-118653 / GO-2026-6872).
	// Trusts reverse proxy headers only from loopback, link-local, and private networks.
	e.IPExtractor = echo.ExtractIPFromXFFHeader()

	// Middlewares
	// Order: slogecho -> echoprometheus -> Recover -> BodyLimit -> Gzip -> Secure -> CORS
	// Keeping slogecho and echoprometheus outside Recover and Gzip ensures recovered panics
	// are logged and counted as 500s, and Gzip finalizes status/bytes before metrics record them.
	e.Use(slogecho.NewWithFilters(
		webLogger,
		slogecho.Accept(func(ctx *echo.Context, err error) bool {
			// Always log errors and recovered panics regardless of route
			if err != nil {
				return true
			}
			path := ctx.Request().URL.Path
			// Always log API requests
			if strings.HasPrefix(path, "/api/") {
				return true
			}
			// Only log non-API requests if debug level is enabled
			return logger.Enabled(ctx.Request().Context(), slog.LevelDebug)
		}),
	))
	// Prometheus metrics (bound label cardinality on 404 paths and Host header)
	e.Use(echoprometheus.NewMiddlewareWithConfig(echoprometheus.MiddlewareConfig{
		Subsystem:                 app.Name,
		DoNotUseRequestPathFor404: true,
		LabelFuncs: map[string]echoprometheus.LabelValueFunc{
			"host": func(*echo.Context, error) string { return "" },
		},
	}))
	e.Use(middleware.RecoverWithConfig(middleware.RecoverConfig{
		StackSize: 1 << 10, // 1 KB
	}))
	e.Use(middleware.BodyLimit(2 * 1024 * 1024))
	e.Use(middleware.GzipWithConfig(middleware.GzipConfig{Level: 5}))
	e.Use(middleware.SecureWithConfig(middleware.SecureConfig{
		// Does more bad than good: https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/X-XSS-Protection
		XSSProtection:      "",
		ContentTypeNosniff: "nosniff",
		// TODO: Make this configurable to support embedding the whole app
		XFrameOptions: "SAMEORIGIN",
		HSTSMaxAge:    2592000, // 30 days
	}))
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			c.Response().Header().Set("Cross-Origin-Opener-Policy", "same-origin")
			return next(c)
		}
	})
	// CORS restricted
	corsMid, err := NewCORSConfig(corsDomains, webLogger).ToMiddleware()
	if err != nil {
		webLogger.Error("Invalid CORS configuration; falling back to no cross-origin access", slog.String("domains", corsDomains), slog.Any("error", err))
	} else {
		e.Use(corsMid)
	}
	if strings.TrimSpace(corsDomains) != "" && corsDomains != "*" {
		logger.Info("CORS restricted to domains", slog.String("domains", corsDomains))
	}

	// Routes
	cleanup := routes(e, app, frontendFS, modTime, customCSS, favicon, getInternalUrl(addr, tlsDomain), pdfDateFormat)

	return e, cleanup
}

// newHTTPSRedirectHandler returns an http.Handler for port 80 in AutoTLS mode that only
// redirects requests matching tlsDomain to HTTPS, avoiding Host-header open redirects and
// ensuring the app is never served over plaintext port 80.
func newHTTPSRedirectHandler(tlsDomain string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if !strings.EqualFold(host, tlsDomain) {
			http.Error(w, "Misdirected Request", http.StatusMisdirectedRequest)
			return
		}
		targetPath := r.URL.RequestURI()
		if !strings.HasPrefix(targetPath, "/") || strings.HasPrefix(targetPath, "//") {
			targetPath = "/"
		}
		http.Redirect(w, r, "https://"+tlsDomain+targetPath, http.StatusMovedPermanently)
	})
}

func Start(
	addr string,
	app *core.App,
	frontendFS fs.FS,
	modTime time.Time,
	customCSS any,
	favicon,
	tlsDomain,
	tlsEmail,
	tlsCacheDir,
	httpsHost string,
	pdfDateFormat string,
	corsDomains string,
) func(context.Context) error {
	logger := app.Logger
	if logger == nil {
		logger = slog.Default()
	}
	e, cleanup := newEchoWithCleanup(addr, app, frontendFS, modTime, customCSS, favicon, tlsDomain, pdfDateFormat, corsDomains)
	errorLog := slog.NewLogLogger(e.Logger.Handler(), slog.LevelError)

	var servers []*http.Server

	// Start server in background
	if tlsDomain != "" {
		autoTLSManager := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(tlsDomain),
		}
		if tlsEmail != "" {
			autoTLSManager.Email = tlsEmail
		}
		if tlsCacheDir != "" {
			autoTLSManager.Cache = autocert.DirCache(tlsCacheDir)
		}

		tlsCfg := autoTLSManager.TLSConfig()
		tlsCfg.MinVersion = tls.VersionTLS12

		httpSrv := &http.Server{
			Addr:              httpsHost + ":" + DEFAULT_HTTP_PORT,
			Handler:           autoTLSManager.HTTPHandler(newHTTPSRedirectHandler(tlsDomain)),
			ErrorLog:          errorLog,
			ReadHeaderTimeout: 10 * time.Second,
		}
		httpsSrv := &http.Server{
			Addr:              httpsHost + ":" + DEFAULT_HTTPS_PORT,
			Handler:           e,
			TLSConfig:         tlsCfg,
			ErrorLog:          errorLog,
			ReadHeaderTimeout: 10 * time.Second,
		}
		servers = []*http.Server{httpSrv, httpsSrv}

		go func() {
			if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				e.Logger.Error("Error starting HTTP server", slog.Any("error", err))
				os.Exit(1)
			}
		}()
		go func() {
			if err := httpsSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				e.Logger.Error("Error starting HTTPS server", slog.Any("error", err))
				os.Exit(1)
			}
		}()
	} else {
		httpSrv := &http.Server{
			Addr:              addr,
			Handler:           e,
			ErrorLog:          errorLog,
			ReadHeaderTimeout: 10 * time.Second,
		}
		servers = []*http.Server{httpSrv}

		go func() {
			if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				e.Logger.Error("Error starting HTTP server", slog.Any("error", err))
				os.Exit(1)
			}
		}()
	}

	if tlsDomain != "" {
		logger.Info("Web server listing on ports " + DEFAULT_HTTP_PORT + " and " + DEFAULT_HTTPS_PORT + " with automatic TLS via letsencrypt")
		logger.Info("Open https://" + tlsDomain + " in your browser")
	} else {
		logger.Info("Web server is listening at " + addr + "")
		if strings.HasPrefix(app.BasePath, "http://") || strings.HasPrefix(app.BasePath, "https://") {
			logger.Info("Open " + app.BasePath + " in your browser")
		} else {
			u, err := url.Parse(app.BasePath)
			if err != nil {
				e.Logger.Error("Error parsing base path", slog.Any("basepath", app.BasePath), slog.Any("error", err))
				os.Exit(1)
			}
			if u.Path == "/" {
				logPrefix := ""
				if !strings.HasPrefix(addr, ":") {
					logPrefix = "http://"
				}
				logger.Info("Open " + logPrefix + addr + " in your browser")
			} else {
				logger.Info("Custom base path set. Opening the app in your browser directly won't work as expected. You are likely using a reverse proxy and need to access the app through it.", slog.Any("basepath", app.BasePath))
			}
		}
	}

	return func(ctx context.Context) error {
		if cleanup != nil {
			cleanup()
		}
		var wg sync.WaitGroup
		errs := make([]error, len(servers))
		for i, srv := range servers {
			wg.Add(1)
			go func(idx int, s *http.Server) {
				defer wg.Done()
				errs[idx] = s.Shutdown(ctx)
			}(i, srv)
		}
		wg.Wait()
		return errors.Join(errs...)
	}
}

func getInternalUrl(addr, tlsDomain string) string {
	if tlsDomain != "" {
		// When running TLS server, go via TLS domain instead of localhost
		return "https://" + tlsDomain + ":" + DEFAULT_HTTPS_PORT
	}
	internalAddr := addr
	if strings.HasPrefix(internalAddr, "0.0.0.0") {
		internalAddr = strings.Replace(internalAddr, "0.0.0.0", "localhost", 1)
	} else if strings.HasPrefix(internalAddr, "[::]") {
		internalAddr = strings.Replace(internalAddr, "[::]", "localhost", 1)
	} else if strings.HasPrefix(internalAddr, ":") {
		internalAddr = "localhost" + internalAddr
	}
	return "http://" + internalAddr
}

// ParseCORSDomains parses a comma-separated list of domains or origins into a slice of allowed CORS origins.
// If corsDomains is empty or "*", it returns []string{"*"} allowing all origins.
// Domains without a scheme (e.g. "example.com" or "*.example.com") are expanded to both "https://" and "http://" origins.
func ParseCORSDomains(corsDomains string) []string {
	trimmed := strings.TrimSpace(corsDomains)
	if trimmed == "" || trimmed == "*" {
		return []string{"*"}
	}

	parts := strings.Split(trimmed, ",")
	var origins []string
	seen := make(map[string]bool)

	addOrigin := func(o string) {
		o = strings.TrimSpace(o)
		o = strings.TrimRight(o, "/")
		if o == "" {
			return
		}
		if !seen[o] {
			seen[o] = true
			origins = append(origins, o)
		}
	}

	for _, part := range parts {
		entry := strings.TrimSpace(part)
		entry = strings.TrimRight(entry, "/")
		if entry == "" {
			continue
		}
		if entry == "*" {
			return []string{"*"}
		}

		// Protocol-relative //example.com -> trim //
		entry = strings.TrimPrefix(entry, "//")

		if strings.Contains(entry, "://") {
			idx := strings.Index(entry, "://")
			scheme := entry[:idx+3]
			host := entry[idx+3:]
			if strings.HasPrefix(host, ".") {
				apex := strings.TrimPrefix(host, ".")
				wildcard := "*" + host
				addOrigin(scheme + apex)
				addOrigin(scheme + wildcard)
			} else {
				addOrigin(entry)
			}
		} else {
			if strings.HasPrefix(entry, ".") {
				apex := strings.TrimPrefix(entry, ".")
				wildcard := "*" + entry
				addOrigin("https://" + apex)
				addOrigin("http://" + apex)
				addOrigin("https://" + wildcard)
				addOrigin("http://" + wildcard)
			} else {
				addOrigin("https://" + entry)
				addOrigin("http://" + entry)
			}
		}
	}

	if len(origins) == 0 {
		return []string{"*"}
	}

	return origins
}

type wildcardOriginPattern struct {
	scheme string
	suffix string // lowercase host suffix without leading "*."
	port   string
}

func isValidDNSLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 {
		return false
	}
	for i := 0; i < len(label); i++ {
		ch := label[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')
		if !isAlphaNum && ch != '-' {
			return false
		}
		if ch == '-' && (i == 0 || i == len(label)-1) {
			return false
		}
	}
	return true
}

func isValidSubdomain(sub string) bool {
	if sub == "" {
		return false
	}
	for _, label := range strings.Split(sub, ".") {
		if !isValidDNSLabel(label) {
			return false
		}
	}
	return true
}

func parseStrictOrigin(raw string) (*url.URL, bool) {
	if raw == "" || strings.ContainsAny(raw, "?#") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.Opaque != "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return nil, false
	}
	if strings.HasSuffix(u.Host, ":") {
		return nil, false
	}
	if u.Hostname() == "" {
		return nil, false
	}
	return u, true
}

// NewCORSConfig builds an Echo v5 CORSConfig from a comma-separated corsDomains string.
// Echo v5's AllowOrigins only performs exact matching (plus literal "*"), so wildcard
// subdomain patterns (e.g. "https://*.example.com") are matched strictly via UnsafeAllowOriginFunc.
// Malformed entries are logged and ignored instead of panicking on startup.
func NewCORSConfig(corsDomains string, logger *slog.Logger) middleware.CORSConfig {
	allowOrigins := ParseCORSDomains(corsDomains)
	allowMethods := []string{http.MethodGet, http.MethodPut, http.MethodPost, http.MethodDelete}

	var exactOrigins []string
	var wildcardPatterns []wildcardOriginPattern
	for _, entry := range allowOrigins {
		if entry == "*" {
			return middleware.CORSConfig{
				AllowOrigins: []string{"*"},
				AllowMethods: allowMethods,
			}
		}
		if idx := strings.Index(entry, "://*."); idx != -1 {
			scheme := strings.ToLower(entry[:idx])
			rest := entry[idx+5:] // after "://*."
			parsed, ok := parseStrictOrigin(scheme + "://" + rest)
			if ok && !strings.Contains(parsed.Host, "[") && !strings.Contains(parsed.Hostname(), "*") {
				wildcardPatterns = append(wildcardPatterns, wildcardOriginPattern{
					scheme: scheme,
					suffix: strings.ToLower(parsed.Hostname()),
					port:   parsed.Port(),
				})
				continue
			}
			if logger != nil {
				logger.Warn("Ignoring invalid CORS wildcard origin", slog.String("origin", entry))
			}
			continue
		}
		if _, ok := parseStrictOrigin(entry); !ok {
			if logger != nil {
				logger.Warn("Ignoring invalid CORS origin", slog.String("origin", entry))
			}
			continue
		}
		exactOrigins = append(exactOrigins, entry)
	}

	if len(wildcardPatterns) == 0 {
		if len(exactOrigins) == 0 {
			// All configured entries were invalid; fail closed (allow no origins)
			return middleware.CORSConfig{
				AllowMethods: allowMethods,
				UnsafeAllowOriginFunc: func(_ *echo.Context, _ string) (string, bool, error) {
					return "", false, nil
				},
			}
		}
		return middleware.CORSConfig{
			AllowOrigins: exactOrigins,
			AllowMethods: allowMethods,
		}
	}

	return middleware.CORSConfig{
		AllowMethods: allowMethods,
		UnsafeAllowOriginFunc: func(_ *echo.Context, origin string) (string, bool, error) {
			u, ok := parseStrictOrigin(origin)
			if !ok {
				return "", false, nil
			}
			for _, exact := range exactOrigins {
				if strings.EqualFold(exact, origin) {
					return origin, true, nil
				}
			}
			if strings.Contains(u.Host, "[") {
				return "", false, nil
			}
			host := strings.ToLower(u.Hostname())
			port := u.Port()
			for _, wp := range wildcardPatterns {
				if !strings.EqualFold(u.Scheme, wp.scheme) || port != wp.port {
					continue
				}
				dotSuffix := "." + wp.suffix
				if len(host) <= len(dotSuffix) || !strings.HasSuffix(host, dotSuffix) {
					continue
				}
				sub := host[:len(host)-len(dotSuffix)]
				if !isValidSubdomain(sub) {
					continue
				}
				return origin, true, nil
			}
			return "", false, nil
		},
	}
}
