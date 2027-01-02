// SPDX-License-Identifier: MPL-2.0

package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"shaper/server/core"
	"shaper/server/pdf"
	"shaper/server/web/webutil"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v5"
)

//go:embed view.html
var viewHTML []byte

//go:embed view.js
var viewJS []byte

//go:embed pdfview.html
var pdfViewHTML []byte

//go:embed pdfview.js
var pdfViewJS []byte

var fallbackContentTypes = map[string]string{
	".js":   "text/javascript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".html": "text/html; charset=utf-8",
	".json": "application/json",
	".map":  "application/json",
	".svg":  "image/svg+xml",
	".ttf":  "font/ttf",
}

func contentTypeForFilename(filename string) string {
	ext := strings.ToLower(path.Ext(filename))
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	return fallbackContentTypes[ext]
}

// acceptsGzip reports whether the request's Accept-Encoding header allows gzip
// with a non-zero quality value.
func acceptsGzip(r *http.Request) bool {
	for _, header := range r.Header.Values(echo.HeaderAcceptEncoding) {
		for part := range strings.SplitSeq(header, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			coding, params, hasParams := strings.Cut(part, ";")
			if !strings.EqualFold(strings.TrimSpace(coding), "gzip") {
				continue
			}
			if !hasParams {
				return true
			}
			q := 1.0
			for param := range strings.SplitSeq(params, ";") {
				k, v, ok := strings.Cut(param, "=")
				if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
					parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
					if err != nil {
						q = 0
					} else {
						q = parsed
					}
				}
			}
			return q > 0 && q <= 1
		}
	}
	return false
}

func ensureVaryAcceptEncoding(h http.Header) {
	for _, v := range h.Values(echo.HeaderVary) {
		for token := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), echo.HeaderAcceptEncoding) {
				return
			}
		}
	}
	h.Add(echo.HeaderVary, echo.HeaderAcceptEncoding)
}

func openStaticFile(fsys fs.FS, relPath string) (fs.File, fs.FileInfo, bool, error) {
	if f, err := fsys.Open(relPath); err == nil {
		stat, statErr := f.Stat()
		if statErr == nil && !stat.IsDir() {
			return f, stat, false, nil
		}
		_ = f.Close()
		if statErr != nil {
			return nil, nil, false, statErr
		}
		return nil, nil, false, fs.ErrNotExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, false, err
	}

	if !strings.HasSuffix(relPath, ".gz") {
		if f, err := fsys.Open(relPath + ".gz"); err == nil {
			stat, statErr := f.Stat()
			if statErr == nil && !stat.IsDir() {
				return f, stat, true, nil
			}
			_ = f.Close()
			if statErr != nil {
				return nil, nil, false, statErr
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, false, err
		}
	}

	return nil, nil, false, fs.ErrNotExist
}

// maxDecompressedAssetBytes bounds gunzip output as defense-in-depth against
// malformed or corrupted embedded .gz payloads.
const maxDecompressedAssetBytes = 32 * 1024 * 1024

func gunzipFile(f fs.File) ([]byte, error) {
	gr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	data, err := io.ReadAll(io.LimitReader(gr, maxDecompressedAssetBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDecompressedAssetBytes {
		return nil, errors.New("decompressed asset exceeds maximum allowed size")
	}
	return data, nil
}

type decompressedEntry struct {
	once sync.Once
	data []byte
	err  error
}

// decompressedAssetCache caches gunzipped bytes for existing static files so
// repeated or concurrent requests without Accept-Encoding: gzip cannot cause
// per-request heap/CPU amplification DoS. Keys are only inserted after the
// corresponding .gz file has already been opened from the static fs.FS.
type decompressedAssetCache struct {
	entries sync.Map // map[string]*decompressedEntry
}

func (c *decompressedAssetCache) get(key string, f fs.File) ([]byte, error) {
	val, _ := c.entries.LoadOrStore(key, &decompressedEntry{})
	entry := val.(*decompressedEntry)
	entry.once.Do(func() {
		entry.data, entry.err = gunzipFile(f)
	})
	return entry.data, entry.err
}

func etagMatches(headerVal, etag string) bool {
	if strings.TrimSpace(headerVal) == "*" {
		return true
	}
	return strings.Contains(headerVal, `"`+etag+`"`)
}

func frontend(frontendFS fs.FS) echo.HandlerFunc {
	fsys, err := fs.Sub(frontendFS, "dist")
	if err != nil {
		fmt.Printf("Error creating frontend filesystem: %v\n", err)
		os.Exit(1)
	}
	var cache decompressedAssetCache
	return func(c *echo.Context) error {
		cleanPath := strings.TrimPrefix(path.Clean("/"+c.Request().URL.Path), "/")
		if !fs.ValidPath(cleanPath) || !strings.HasPrefix(cleanPath, "assets/") || strings.HasSuffix(strings.ToLower(cleanPath), ".gz") {
			return echo.NewHTTPError(http.StatusNotFound, "File not found")
		}
		file, stat, isGzipped, err := openStaticFile(fsys, cleanPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) {
				return echo.NewHTTPError(http.StatusNotFound, "File not found")
			}
			return echo.NewHTTPError(http.StatusInternalServerError, "Error reading asset")
		}
		defer file.Close()

		filename := path.Base(cleanPath)
		if !isGzipped {
			http.ServeContent(c.Response(), c.Request(), filename, stat.ModTime(), file.(io.ReadSeeker))
			return nil
		}

		ensureVaryAcceptEncoding(c.Response().Header())
		if ct := contentTypeForFilename(filename); ct != "" {
			c.Response().Header().Set(echo.HeaderContentType, ct)
		}
		if acceptsGzip(c.Request()) {
			c.Response().Header().Set(echo.HeaderContentEncoding, "gzip")
			http.ServeContent(c.Response(), c.Request(), filename, stat.ModTime(), file.(io.ReadSeeker))
			return nil
		}

		data, err := cache.get(cleanPath, file)
		if err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, "Error decompressing asset")
		}
		http.ServeContent(c.Response(), c.Request(), filename, stat.ModTime(), bytes.NewReader(data))
		return nil
	}
}

func serveFavicon(frontendFS fs.FS, favicon string, modTime time.Time) echo.HandlerFunc {
	fsys, err := fs.Sub(frontendFS, "dist")
	if err != nil {
		fmt.Printf("Error creating favicon filesystem: %v\n", err)
		os.Exit(1)
	}
	return func(c *echo.Context) error {
		var file fs.File
		var err error
		if favicon != "" {
			file, err = os.Open(favicon)
		} else {
			file, err = fsys.Open("favicon.ico")
		}
		if err != nil {
			return c.String(http.StatusNotFound, "Not Found")
		}
		defer file.Close()
		http.ServeContent(c.Response(), c.Request(), "favicon.ico", modTime, file.(io.ReadSeeker))
		return nil
	}
}

func resolveCustomCSSStore(customCSS any, modTime time.Time) *CustomCSSStore {
	switch v := customCSS.(type) {
	case *CustomCSSStore:
		return v
	case string:
		return NewCustomCSSStore("", "", v, modTime, nil)
	default:
		return NewCustomCSSStore("", "", "", modTime, nil)
	}
}

func serveCustomCSS(customCSS any, modTime time.Time) echo.HandlerFunc {
	store := resolveCustomCSSStore(customCSS, modTime)

	return func(c *echo.Context) error {
		content, etag, currentModTime, lastModified := store.Get()

		c.Response().Header().Set("ETag", `"`+etag+`"`)
		c.Response().Header().Set("Last-Modified", lastModified)

		if match := c.Request().Header.Get("If-None-Match"); match != "" {
			if strings.Contains(match, etag) {
				return c.NoContent(http.StatusNotModified)
			}
		}

		if ifModifiedSince := c.Request().Header.Get("If-Modified-Since"); ifModifiedSince != "" {
			if m, err := time.Parse(http.TimeFormat, ifModifiedSince); err == nil {
				if currentModTime.Unix() <= m.Unix() {
					return c.NoContent(http.StatusNotModified)
				}
			}
		}

		http.ServeContent(c.Response(), c.Request(), "custom.css", currentModTime, bytes.NewReader(content))
		return nil
	}
}

func serveEmbedJS(frontendFS fs.FS, modTime time.Time) echo.HandlerFunc {
	fsys, err := fs.Sub(frontendFS, "dist")
	if err != nil {
		fmt.Printf("Error creating embed JS filesystem: %v\n", err)
		os.Exit(1)
	}
	lastModified := modTime.UTC().Format(http.TimeFormat)

	embeddedScripts := map[string][]byte{
		"view.js":    viewJS,
		"pdfview.js": pdfViewJS,
	}
	var cache decompressedAssetCache

	return func(c *echo.Context) error {
		filename := path.Base(c.Request().URL.Path)
		if content, ok := embeddedScripts[filename]; ok {
			etag := generateETag(modTime, int64(len(content)))
			c.Response().Header().Set("ETag", `"`+etag+`"`)
			c.Response().Header().Set("Last-Modified", lastModified)

			if match := c.Request().Header.Get("If-None-Match"); match != "" {
				if strings.Contains(match, etag) {
					return c.NoContent(http.StatusNotModified)
				}
			}

			if ifModifiedSince := c.Request().Header.Get("If-Modified-Since"); ifModifiedSince != "" {
				if m, err := time.Parse(http.TimeFormat, ifModifiedSince); err == nil {
					if modTime.Unix() <= m.Unix() {
						return c.NoContent(http.StatusNotModified)
					}
				}
			}

			http.ServeContent(c.Response(), c.Request(), filename, modTime, bytes.NewReader(content))
			return nil
		}

		if filename != "shaper.js" && filename != "shaper.js.map" {
			return echo.NewHTTPError(http.StatusNotFound, "File not found")
		}

		file, stat, isGzipped, err := openStaticFile(fsys, path.Join("embed", filename))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return echo.NewHTTPError(http.StatusNotFound, "File not found")
			}
			return echo.NewHTTPError(http.StatusInternalServerError, "Error reading file stat")
		}
		defer file.Close()

		serveCompressed := isGzipped && acceptsGzip(c.Request())
		etag := generateETag(modTime, stat.Size())
		if serveCompressed {
			etag += "-gz"
		}
		if isGzipped {
			ensureVaryAcceptEncoding(c.Response().Header())
		}
		c.Response().Header().Set("ETag", `"`+etag+`"`)
		c.Response().Header().Set("Last-Modified", lastModified)

		if match := c.Request().Header.Get("If-None-Match"); match != "" {
			if etagMatches(match, etag) {
				return c.NoContent(http.StatusNotModified)
			}
		} else if ifModifiedSince := c.Request().Header.Get("If-Modified-Since"); ifModifiedSince != "" {
			if m, err := time.Parse(http.TimeFormat, ifModifiedSince); err == nil {
				if modTime.Unix() <= m.Unix() {
					return c.NoContent(http.StatusNotModified)
				}
			}
		}

		if !isGzipped {
			http.ServeContent(c.Response(), c.Request(), filename, modTime, file.(io.ReadSeeker))
			return nil
		}

		if ct := contentTypeForFilename(filename); ct != "" {
			c.Response().Header().Set(echo.HeaderContentType, ct)
		}
		if serveCompressed {
			c.Response().Header().Set(echo.HeaderContentEncoding, "gzip")
			http.ServeContent(c.Response(), c.Request(), filename, modTime, file.(io.ReadSeeker))
			return nil
		}

		data, err := cache.get(filename, file)
		if err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, "Error decompressing file")
		}
		http.ServeContent(c.Response(), c.Request(), filename, modTime, bytes.NewReader(data))
		return nil
	}
}

func firstHeaderToken(val string) string {
	if idx := strings.IndexByte(val, ','); idx >= 0 {
		val = val[:idx]
	}
	return strings.TrimSpace(val)
}

func isValidForwardedHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.ContainsAny(host, "/?#@\\") {
		return false
	}
	for _, r := range host {
		if r <= 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func buildPublicThumbnailURL(c *echo.Context, configuredBasePath string, dashboardID string, version string) string {
	relPath := "api/public/" + url.PathEscape(dashboardID) + "/thumbnail.png?v=" + url.QueryEscape(version)

	// If --basepath is configured as a full URL, treat it as authoritative and do not let
	// request headers override its origin or path prefix.
	if strings.HasPrefix(configuredBasePath, "http://") || strings.HasPrefix(configuredBasePath, "https://") {
		return webutil.NormalizeBasePath(configuredBasePath) + relPath
	}

	req := c.Request()
	trustedProxy := webutil.IsTrustedProxy(req)

	bp := webutil.NormalizeBasePath(configuredBasePath)
	if trustedProxy {
		if prefix := req.Header.Get("X-Forwarded-Prefix"); prefix != "" {
			if clean, ok := webutil.SanitizeForwardedPrefix(prefix); ok {
				bp = clean
			}
		}
	}

	scheme := "http"
	if req.TLS != nil || (trustedProxy && strings.EqualFold(firstHeaderToken(req.Header.Get("X-Forwarded-Proto")), "https")) {
		scheme = "https"
	}

	host := req.Host
	if host == "" && trustedProxy {
		if candidate := firstHeaderToken(req.Header.Get("X-Forwarded-Host")); isValidForwardedHost(candidate) {
			host = candidate
		}
	}
	if host == "" {
		return bp + relPath
	}

	u := url.URL{
		Scheme: scheme,
		Host:   host,
	}
	return u.String() + bp + relPath
}

func serveViewHTML(app *core.App, frontendFS fs.FS, modTime time.Time, cssStore *CustomCSSStore, thumbnailCache *ThumbnailCache) echo.HandlerFunc {
	staticEtag := generateETag(modTime, int64(len(viewHTML)))
	return func(c *echo.Context) error {
		c.Response().Header().Add("Vary", "Host, X-Forwarded-Proto, X-Forwarded-Host, X-Forwarded-Prefix")
		dashboardID := c.Param("id")
		var info *core.PublicDashboardInfo
		if dashboardID != "" {
			info = core.GetPublicDashboardInfo(app, c.Request().Context(), dashboardID)
		}

		if info == nil {
			// Rely on ETag (and omit Last-Modified) so a client revalidating a previously-public
			// dashboard that was revoked cannot receive a stale 304 via If-Modified-Since.
			c.Response().Header().Set("ETag", `"`+staticEtag+`"`)
			http.ServeContent(c.Response(), c.Request(), "view.html", time.Time{}, bytes.NewReader(viewHTML))
			return nil
		}

		escapedTitle := html.EscapeString(info.Name)
		var metaTags strings.Builder
		metaTags.WriteString("<title>" + escapedTitle + "</title>")
		metaTags.WriteString("\n    <meta property=\"og:title\" content=\"" + escapedTitle + "\" />")
		metaTags.WriteString("\n    <meta property=\"og:type\" content=\"website\" />")

		if thumbnailCache != nil && thumbnailCache.Enabled() {
			version := thumbnailCache.VersionHash(info)
			thumbnailURL := html.EscapeString(buildPublicThumbnailURL(c, app.BasePath, info.ID, version))
			metaTags.WriteString("\n    <meta property=\"og:image\" content=\"" + thumbnailURL + "\" />")
			metaTags.WriteString("\n    <meta property=\"og:image:width\" content=\"" + strconv.Itoa(pdf.THUMBNAIL_WIDTH) + "\" />")
			metaTags.WriteString("\n    <meta property=\"og:image:height\" content=\"" + strconv.Itoa(pdf.THUMBNAIL_HEIGHT) + "\" />")
			metaTags.WriteString("\n    <meta name=\"twitter:card\" content=\"summary_large_image\" />")
			metaTags.WriteString("\n    <meta name=\"twitter:title\" content=\"" + escapedTitle + "\" />")
			metaTags.WriteString("\n    <meta name=\"twitter:image\" content=\"" + thumbnailURL + "\" />")

			thumbnailCache.Prewarm(info)
		}

		content := bytes.Replace(viewHTML,
			[]byte("<title>loading...</title>"),
			[]byte(metaTags.String()),
			1)

		effectiveModTime := modTime
		if info.UpdatedAt.After(effectiveModTime) {
			effectiveModTime = info.UpdatedAt
		}
		if cssStore != nil {
			if _, _, cssModTime, _ := cssStore.Get(); cssModTime.After(effectiveModTime) {
				effectiveModTime = cssModTime
			}
		}

		etag := generateContentETag(content)
		c.Response().Header().Set("ETag", `"`+etag+`"`)
		http.ServeContent(c.Response(), c.Request(), "view.html", effectiveModTime, bytes.NewReader(content))
		return nil
	}
}

func servePdfViewHTML(frontendFS fs.FS, modTime time.Time) echo.HandlerFunc {
	etag := generateETag(modTime, int64(len(pdfViewHTML)))
	lastModified := modTime.UTC().Format(http.TimeFormat)
	return func(c *echo.Context) error {
		c.Response().Header().Set("ETag", `"`+etag+`"`)
		c.Response().Header().Set("Last-Modified", lastModified)

		if match := c.Request().Header.Get("If-None-Match"); match != "" {
			if strings.Contains(match, etag) {
				return c.NoContent(http.StatusNotModified)
			}
		}

		if ifModifiedSince := c.Request().Header.Get("If-Modified-Since"); ifModifiedSince != "" {
			if m, err := time.Parse(http.TimeFormat, ifModifiedSince); err == nil {
				if modTime.Unix() <= m.Unix() {
					return c.NoContent(http.StatusNotModified)
				}
			}
		}

		http.ServeContent(c.Response(), c.Request(), "pdfview.html", modTime, bytes.NewReader(pdfViewHTML))
		return nil
	}
}

// IsBasePathSet returns true if a custom base path (subpath) is configured.
func IsBasePathSet(basePath string) bool {
	if basePath == "" || basePath == "/" {
		return false
	}
	u, err := url.Parse(basePath)
	if err == nil {
		return u.Path != "" && u.Path != "/"
	}
	return basePath != "/"
}

func indexHTMLWithCache(frontendFS fs.FS, modTime time.Time, basePath string, favicon string) echo.HandlerFunc {
	fsys, err := fs.Sub(frontendFS, "dist")
	if err != nil {
		fmt.Printf("Error creating index HTML filesystem: %v\n", err)
		os.Exit(1)
	}
	indexFile, err := fsys.Open("index.html")
	if err != nil {
		fmt.Printf("Error opening index.html: %v\n", err)
		os.Exit(1)
	}
	defer indexFile.Close()
	fileContent, err := io.ReadAll(indexFile)
	if err != nil {
		fmt.Printf("Error reading index.html content: %v\n", err)
		os.Exit(1)
	}

	// Remove any existing custom.css link once — this is basepath-independent.
	rawHTML := string(fileContent)
	re := regexp.MustCompile(`(?i)[ \t]*<link[^>]*id=["']shaper-custom-css["'][^>]*>\s*|[ \t]*<link[^>]*href=["'][^"']*custom\.css["'][^>]*>\s*`)
	rawHTML = re.ReplaceAllString(rawHTML, "")

	baseURLMetaRegex := regexp.MustCompile(`<meta\s+name="shaper-base-url"\s+content="/"\s*/?>`)
	renderForBasePath := func(bp string) string {
		escapedBP := html.EscapeString(bp)
		rendered := rawHTML
		rendered = strings.ReplaceAll(rendered, "\"/assets/", "\""+escapedBP+"assets/")
		rendered = strings.ReplaceAll(rendered, "\"./assets/", "\""+escapedBP+"assets/")
		if favicon != "" || !IsBasePathSet(bp) {
			rendered = strings.ReplaceAll(rendered, "\"/favicon.ico\"", "\""+escapedBP+"favicon.ico\"")
			rendered = strings.ReplaceAll(rendered, "\"./favicon.ico\"", "\""+escapedBP+"favicon.ico\"")
		} else {
			rendered = strings.ReplaceAll(rendered, "\"./favicon.ico\"", "\"/favicon.ico\"")
		}
		metaTag := fmt.Sprintf(`<meta name="shaper-base-url" content="%s" />`, escapedBP)
		rendered = baseURLMetaRegex.ReplaceAllLiteralString(rendered, metaTag)
		linkTag := fmt.Sprintf("<link id=\"shaper-custom-css\" rel=\"stylesheet\" href=\"%sembed/custom.css\" />", escapedBP)
		if strings.Contains(rendered, "</head>") {
			rendered = strings.Replace(rendered, "</head>", "    "+linkTag+"\n  </head>", 1)
		} else {
			rendered += "\n" + linkTag
		}
		return rendered
	}

	// Pre-render for the configured (static) basepath
	staticHTML := renderForBasePath(basePath)
	staticEtag := generateETag(modTime, int64(len(staticHTML)))
	lastModified := modTime.UTC().Format(http.TimeFormat)

	return func(c *echo.Context) error {
		effectivePath := webutil.ResolveBasePath(c, basePath)

		var html string
		var etag string
		if effectivePath == basePath {
			html = staticHTML
			etag = staticEtag
		} else {
			html = renderForBasePath(effectivePath)
			etag = generateContentETag([]byte(html))
		}

		c.Response().Header().Set("Cache-Control", "public, max-age=0, must-revalidate")
		c.Response().Header().Add("Vary", "X-Forwarded-Prefix")
		c.Response().Header().Set("Expires", time.Now().UTC().Format(http.TimeFormat))
		c.Response().Header().Set("Last-Modified", lastModified)
		c.Response().Header().Set("ETag", `"`+etag+`"`)

		if match := c.Request().Header.Get("If-None-Match"); match != "" {
			if strings.Contains(match, etag) {
				return c.NoContent(http.StatusNotModified)
			}
		} else if ifModifiedSince := c.Request().Header.Get("If-Modified-Since"); ifModifiedSince != "" {
			if m, err := time.Parse(http.TimeFormat, ifModifiedSince); err == nil {
				if modTime.Unix() <= m.Unix() {
					return c.NoContent(http.StatusNotModified)
				}
			}
		}

		http.ServeContent(c.Response(), c.Request(), "index.html", modTime, strings.NewReader(html))
		return nil
	}
}

// generateETag creates a simple ETag based on modification time and size
func generateETag(modTime time.Time, size int64) string {
	return fmt.Sprintf("%x", modTime.UnixNano())
}

// generateContentETag creates an ETag based on SHA-256 hash of content
func generateContentETag(content []byte) string {
	h := sha256.Sum256(content)
	return hex.EncodeToString(h[:8])
}
