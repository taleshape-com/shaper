// SPDX-License-Identifier: MPL-2.0

package web

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"html"
	"io"
	"io/fs"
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
	"time"

	"github.com/labstack/echo/v4"
)

//go:embed view.html
var viewHTML []byte

//go:embed pdfview.html
var pdfViewHTML []byte

func frontend(frontendFS fs.FS) echo.HandlerFunc {
	fsys, err := fs.Sub(frontendFS, "dist")
	if err != nil {
		fmt.Printf("Error creating frontend filesystem: %v\n", err)
		os.Exit(1)
	}
	assetHandler := http.FileServer(http.FS(fsys))
	return echo.WrapHandler(http.HandlerFunc(assetHandler.ServeHTTP))
}

func serveFavicon(frontendFS fs.FS, favicon string, modTime time.Time) echo.HandlerFunc {
	fsys, err := fs.Sub(frontendFS, "dist")
	if err != nil {
		fmt.Printf("Error creating favicon filesystem: %v\n", err)
		os.Exit(1)
	}
	return func(c echo.Context) error {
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

	return func(c echo.Context) error {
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

	return func(c echo.Context) error {
		filename := path.Base(c.Request().URL.Path)
		if filename != "shaper.js" && filename != "shaper.js.map" {
			return echo.NewHTTPError(http.StatusNotFound, "File not found")
		}

		file, err := fsys.Open(path.Join("embed", filename))
		if err != nil {
			return echo.NewHTTPError(http.StatusNotFound, "File not found")
		}
		defer file.Close()

		stat, err := file.Stat()
		if err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, "Error reading file stat")
		}

		etag := generateETag(modTime, stat.Size())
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

		http.ServeContent(c.Response(), c.Request(), filename, modTime, file.(io.ReadSeeker))
		return nil
	}
}

func buildPublicPreviewURL(c echo.Context, configuredBasePath string, dashboardID string, version string) string {
	relPath := "api/public/" + url.PathEscape(dashboardID) + "/preview.png?v=" + url.QueryEscape(version)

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
	if req.TLS != nil || (trustedProxy && strings.EqualFold(req.Header.Get("X-Forwarded-Proto"), "https")) {
		scheme = "https"
	}

	host := req.Host
	if host == "" && trustedProxy {
		host = req.Header.Get("X-Forwarded-Host")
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

func serveViewHTML(app *core.App, frontendFS fs.FS, modTime time.Time, cssStore *CustomCSSStore, previewCache *PreviewCache) echo.HandlerFunc {
	staticEtag := generateETag(modTime, int64(len(viewHTML)))
	lastModified := modTime.UTC().Format(http.TimeFormat)
	return func(c echo.Context) error {
		c.Response().Header().Add("Vary", "Host, X-Forwarded-Proto, X-Forwarded-Prefix")

		dashboardID := c.Param("id")
		var info *core.PublicDashboardInfo
		if dashboardID != "" {
			info = core.GetPublicDashboardInfo(app, c.Request().Context(), dashboardID)
		}

		if info == nil {
			c.Response().Header().Set("ETag", `"`+staticEtag+`"`)
			c.Response().Header().Set("Last-Modified", lastModified)

			if match := c.Request().Header.Get("If-None-Match"); match != "" {
				if strings.Contains(match, staticEtag) {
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

			http.ServeContent(c.Response(), c.Request(), "view.html", modTime, bytes.NewReader(viewHTML))
			return nil
		}

		escapedTitle := html.EscapeString(info.Name)
		var metaTags strings.Builder
		metaTags.WriteString("<title>" + escapedTitle + "</title>")
		metaTags.WriteString("\n    <meta property=\"og:title\" content=\"" + escapedTitle + "\" />")
		metaTags.WriteString("\n    <meta property=\"og:type\" content=\"website\" />")

		if previewCache != nil && previewCache.Enabled() {
			version := previewCache.VersionHash(info)
			previewURL := html.EscapeString(buildPublicPreviewURL(c, app.BasePath, info.ID, version))
			metaTags.WriteString("\n    <meta property=\"og:image\" content=\"" + previewURL + "\" />")
			metaTags.WriteString("\n    <meta property=\"og:image:width\" content=\"" + strconv.Itoa(pdf.PREVIEW_WIDTH) + "\" />")
			metaTags.WriteString("\n    <meta property=\"og:image:height\" content=\"" + strconv.Itoa(pdf.PREVIEW_HEIGHT) + "\" />")
			metaTags.WriteString("\n    <meta name=\"twitter:card\" content=\"summary_large_image\" />")
			metaTags.WriteString("\n    <meta name=\"twitter:title\" content=\"" + escapedTitle + "\" />")
			metaTags.WriteString("\n    <meta name=\"twitter:image\" content=\"" + previewURL + "\" />")

			previewCache.Prewarm(info)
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
		c.Response().Header().Set("Last-Modified", effectiveModTime.UTC().Format(http.TimeFormat))

		if match := c.Request().Header.Get("If-None-Match"); match != "" {
			if strings.Contains(match, etag) {
				return c.NoContent(http.StatusNotModified)
			}
		}

		http.ServeContent(c.Response(), c.Request(), "view.html", effectiveModTime, bytes.NewReader(content))
		return nil
	}
}

func servePdfViewHTML(frontendFS fs.FS, modTime time.Time) echo.HandlerFunc {
	etag := generateETag(modTime, int64(len(pdfViewHTML)))
	lastModified := modTime.UTC().Format(http.TimeFormat)
	return func(c echo.Context) error {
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

	renderForBasePath := func(bp string) string {
		html := rawHTML
		html = strings.ReplaceAll(html, "\"/assets/", "\""+bp+"assets/")
		html = strings.ReplaceAll(html, "\"./assets/", "\""+bp+"assets/")
		if favicon != "" || !IsBasePathSet(bp) {
			html = strings.ReplaceAll(html, "\"/favicon.ico\"", "\""+bp+"favicon.ico\"")
			html = strings.ReplaceAll(html, "\"./favicon.ico\"", "\""+bp+"favicon.ico\"")
		} else {
			html = strings.ReplaceAll(html, "\"./favicon.ico\"", "\"/favicon.ico\"")
		}
		html = strings.Replace(html, "<script>window.shaper = { defaultBaseUrl: '/' }</script>", fmt.Sprintf("<script>window.shaper = { defaultBaseUrl: %q };</script>", bp), 1)
		linkTag := fmt.Sprintf("<link id=\"shaper-custom-css\" rel=\"stylesheet\" href=\"%sembed/custom.css\" />", bp)
		if strings.Contains(html, "</head>") {
			html = strings.Replace(html, "</head>", "    "+linkTag+"\n  </head>", 1)
		} else {
			html += "\n" + linkTag
		}
		return html
	}

	// Pre-render for the configured (static) basepath
	staticHTML := renderForBasePath(basePath)
	staticEtag := generateETag(modTime, int64(len(staticHTML)))
	lastModified := modTime.UTC().Format(http.TimeFormat)

	return func(c echo.Context) error {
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
		c.Response().Header().Set("Expires", time.Now().UTC().Format(http.TimeFormat))
		c.Response().Header().Set("Last-Modified", lastModified)
		c.Response().Header().Set("ETag", `"`+etag+`"`)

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
