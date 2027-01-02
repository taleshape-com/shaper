// SPDX-License-Identifier: MPL-2.0

package web

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"shaper/server/core"
)

func TestIsBasePathSet(t *testing.T) {
	tests := []struct {
		name     string
		basePath string
		expected bool
	}{
		{
			name:     "empty basepath",
			basePath: "",
			expected: false,
		},
		{
			name:     "root basepath",
			basePath: "/",
			expected: false,
		},
		{
			name:     "subpath without trailing slash",
			basePath: "/shaper",
			expected: true,
		},
		{
			name:     "subpath with trailing slash",
			basePath: "/shaper/",
			expected: true,
		},
		{
			name:     "nested subpath",
			basePath: "/apps/shaper/",
			expected: true,
		},
		{
			name:     "full URL root without trailing slash",
			basePath: "https://example.com",
			expected: false,
		},
		{
			name:     "full URL root with trailing slash",
			basePath: "https://example.com/",
			expected: false,
		},
		{
			name:     "full URL with subpath",
			basePath: "https://example.com/shaper/",
			expected: true,
		},
		{
			name:     "full URL with subpath without trailing slash",
			basePath: "https://example.com/shaper",
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, IsBasePathSet(tt.basePath))
		})
	}
}

func TestIndexHTMLWithCache_Favicon(t *testing.T) {
	mockIndexHTML := `<!DOCTYPE html>
<html>
<head>
  <link rel="icon" type="image/x-icon" href="/favicon.ico" />
  <link rel="stylesheet" href="/assets/main.css" />
  <meta name="shaper-base-url" content="/" />
</head>
<body></body>
</html>`

	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{
			Data:    []byte(mockIndexHTML),
			ModTime: time.Now(),
		},
	}

	tests := []struct {
		name                string
		basePath            string
		favicon             string
		expectedFaviconHref string
		expectedAssetsHref  string
	}{
		{
			name:                "default root without custom favicon",
			basePath:            "/",
			favicon:             "",
			expectedFaviconHref: `href="/favicon.ico"`,
			expectedAssetsHref:  `href="/assets/main.css"`,
		},
		{
			name:                "default root with custom favicon",
			basePath:            "/",
			favicon:             "/path/to/custom.ico",
			expectedFaviconHref: `href="/favicon.ico"`,
			expectedAssetsHref:  `href="/assets/main.css"`,
		},
		{
			name:                "basepath set and no favicon set (should use top-level favicon)",
			basePath:            "/shaper/",
			favicon:             "",
			expectedFaviconHref: `href="/favicon.ico"`,
			expectedAssetsHref:  `href="/shaper/assets/main.css"`,
		},
		{
			name:                "basepath set and custom favicon set",
			basePath:            "/shaper/",
			favicon:             "/path/to/custom.ico",
			expectedFaviconHref: `href="/shaper/favicon.ico"`,
			expectedAssetsHref:  `href="/shaper/assets/main.css"`,
		},
		{
			name:                "full URL basepath set and no favicon set (should use top-level favicon)",
			basePath:            "https://example.com/shaper/",
			favicon:             "",
			expectedFaviconHref: `href="/favicon.ico"`,
			expectedAssetsHref:  `href="https://example.com/shaper/assets/main.css"`,
		},
		{
			name:                "full URL basepath set and custom favicon set",
			basePath:            "https://example.com/shaper/",
			favicon:             "/path/to/custom.ico",
			expectedFaviconHref: `href="https://example.com/shaper/favicon.ico"`,
			expectedAssetsHref:  `href="https://example.com/shaper/assets/main.css"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := echo.New()
			handler := indexHTMLWithCache(mockFS, time.Now(), tt.basePath, tt.favicon)

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)

			err := handler(c)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, rec.Code)

			body := rec.Body.String()
			assert.Contains(t, body, tt.expectedFaviconHref)
			assert.Contains(t, body, tt.expectedAssetsHref)
		})
	}

	t.Run("custom.css is placed after bundled css to win the cascade", func(t *testing.T) {
		mockHTMLWithEarlyCustomCSS := `<!doctype html>
<html>
<head>
  <link id="shaper-custom-css" rel="stylesheet" href="/embed/custom.css" />
  <link rel="stylesheet" href="/assets/index-123.css" />
</head>
<body></body>
</html>`

		mockFS := fstest.MapFS{
			"dist/index.html": &fstest.MapFile{
				Data:    []byte(mockHTMLWithEarlyCustomCSS),
				ModTime: time.Now(),
			},
		}

		e := echo.New()
		handler := indexHTMLWithCache(mockFS, time.Now(), "/", "")
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := handler(c)
		require.NoError(t, err)
		body := rec.Body.String()

		indexCSSPos := strings.Index(body, "/assets/index-123.css")
		customCSSPos := strings.Index(body, "/embed/custom.css")
		assert.Greater(t, indexCSSPos, -1)
		assert.Greater(t, customCSSPos, -1)
		// custom.css must appear AFTER index-123.css so that custom styles override default styles
		assert.Greater(t, customCSSPos, indexCSSPos, "custom.css should appear after index.css")
		// It should only appear once
		assert.Equal(t, 1, strings.Count(body, "custom.css"))
	})
}

func TestFaviconRoute(t *testing.T) {
	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{
			Data:    []byte("<html></html>"),
			ModTime: time.Now(),
		},
		"dist/favicon.ico": &fstest.MapFile{
			Data:    []byte("builtin-favicon-content"),
			ModTime: time.Now(),
		},
	}

	t.Run("default root without custom favicon serves builtin favicon", func(t *testing.T) {
		e := echo.New()
		app := &core.App{BasePath: "/"}
		routes(e, app, mockFS, time.Now(), "", "", "", "")

		req := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "builtin-favicon-content", rec.Body.String())
	})

	t.Run("basepath set without custom favicon returns 404", func(t *testing.T) {
		e := echo.New()
		app := &core.App{BasePath: "/shaper/"}
		routes(e, app, mockFS, time.Now(), "", "", "", "")

		req := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Equal(t, "Not Found", rec.Body.String())
	})
}

func TestServeCustomCSS(t *testing.T) {
	modTime := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	css := "body { background: red; }"

	t.Run("serves custom css with etag and last-modified", func(t *testing.T) {
		e := echo.New()
		handler := serveCustomCSS(css, modTime)

		req := httptest.NewRequest(http.MethodGet, "/embed/custom.css", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := handler(c)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Header().Get("Content-Type"), "text/css")
		assert.NotEmpty(t, rec.Header().Get("ETag"))
		assert.NotEmpty(t, rec.Header().Get("Last-Modified"))
		assert.Equal(t, css, rec.Body.String())
	})

	t.Run("returns 304 on matching If-None-Match", func(t *testing.T) {
		e := echo.New()
		handler := serveCustomCSS(css, modTime)

		req1 := httptest.NewRequest(http.MethodGet, "/embed/custom.css", nil)
		rec1 := httptest.NewRecorder()
		c1 := e.NewContext(req1, rec1)
		err := handler(c1)
		require.NoError(t, err)
		etag := rec1.Header().Get("ETag")

		req2 := httptest.NewRequest(http.MethodGet, "/embed/custom.css", nil)
		req2.Header.Set("If-None-Match", etag)
		rec2 := httptest.NewRecorder()
		c2 := e.NewContext(req2, rec2)
		err = handler(c2)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNotModified, rec2.Code)
	})

	t.Run("returns 304 on matching If-Modified-Since", func(t *testing.T) {
		e := echo.New()
		handler := serveCustomCSS(css, modTime)

		req := httptest.NewRequest(http.MethodGet, "/embed/custom.css", nil)
		req.Header.Set("If-Modified-Since", modTime.Format(http.TimeFormat))
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		err := handler(c)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNotModified, rec.Code)
	})

	t.Run("serves empty body when custom css is empty", func(t *testing.T) {
		e := echo.New()
		handler := serveCustomCSS("", modTime)

		req := httptest.NewRequest(http.MethodGet, "/embed/custom.css", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		err := handler(c)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Header().Get("Content-Type"), "text/css")
		assert.Empty(t, rec.Body.String())
	})
}

func TestServeEmbedJS(t *testing.T) {
	modTime := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	staticJS := "console.log('shaper embed');"
	mockFS := fstest.MapFS{
		"dist/embed/shaper.js": &fstest.MapFile{
			Data:    []byte(staticJS),
			ModTime: modTime,
		},
		"dist/embed/shaper.js.map": &fstest.MapFile{
			Data:    []byte(`{"version":3}`),
			ModTime: modTime,
		},
	}

	t.Run("serves static shaper.js with etag without dynamic injection", func(t *testing.T) {
		e := echo.New()
		handler := serveEmbedJS(mockFS, modTime)

		req := httptest.NewRequest(http.MethodGet, "/embed/shaper.js", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := handler(c)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, staticJS, rec.Body.String())
		assert.NotEmpty(t, rec.Header().Get("ETag"))
		assert.NotEmpty(t, rec.Header().Get("Last-Modified"))
		assert.NotContains(t, rec.Body.String(), "shaper.defaultBaseUrl")
	})

	t.Run("returns 304 on matching If-None-Match", func(t *testing.T) {
		e := echo.New()
		handler := serveEmbedJS(mockFS, modTime)

		req1 := httptest.NewRequest(http.MethodGet, "/embed/shaper.js", nil)
		rec1 := httptest.NewRecorder()
		c1 := e.NewContext(req1, rec1)
		err := handler(c1)
		require.NoError(t, err)
		etag := rec1.Header().Get("ETag")

		req2 := httptest.NewRequest(http.MethodGet, "/embed/shaper.js", nil)
		req2.Header.Set("If-None-Match", etag)
		rec2 := httptest.NewRecorder()
		c2 := e.NewContext(req2, rec2)
		err = handler(c2)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNotModified, rec2.Code)
	})

	t.Run("returns 404 for unknown file", func(t *testing.T) {
		e := echo.New()
		handler := serveEmbedJS(mockFS, modTime)

		req := httptest.NewRequest(http.MethodGet, "/embed/other.js", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := handler(c)
		assert.Error(t, err)
		httpErr, ok := err.(*echo.HTTPError)
		require.True(t, ok)
		assert.Equal(t, http.StatusNotFound, httpErr.Code)
	})
}

func TestIndexHTMLWithCache_XForwardedPrefix(t *testing.T) {
	mockIndexHTML := `<!DOCTYPE html>
<html>
<head>
  <link rel="icon" type="image/x-icon" href="/favicon.ico" />
  <link rel="stylesheet" href="/assets/main.css" />
  <meta name="shaper-base-url" content="/" />
</head>
<body></body>
</html>`

	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{
			Data:    []byte(mockIndexHTML),
			ModTime: time.Now(),
		},
	}

	t.Run("uses X-Forwarded-Prefix from trusted reverse proxy", func(t *testing.T) {
		e := echo.New()
		handler := indexHTMLWithCache(mockFS, time.Now(), "/", "")

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("X-Forwarded-Prefix", "/dynamic/")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := handler(c)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, rec.Code)

		body := rec.Body.String()
		assert.Contains(t, body, `href="/dynamic/assets/main.css"`)
		assert.Contains(t, body, `<meta name="shaper-base-url" content="/dynamic/" />`)
		assert.Contains(t, body, `href="/dynamic/embed/custom.css"`)
		assert.NotContains(t, body, `<script>`)
	})

	t.Run("ignores X-Forwarded-Prefix from untrusted public client", func(t *testing.T) {
		e := echo.New()
		handler := indexHTMLWithCache(mockFS, time.Now(), "/", "")

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "198.51.100.5:12345"
		req.Header.Set("X-Forwarded-Prefix", "/evil/")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := handler(c)
		require.NoError(t, err)

		body := rec.Body.String()
		assert.Contains(t, body, `href="/assets/main.css"`)
		assert.Contains(t, body, `<meta name="shaper-base-url" content="/" />`)
		assert.NotContains(t, body, `/evil/`)
	})

	t.Run("rejects protocol-relative and absolute X-Forwarded-Prefix even from trusted proxy", func(t *testing.T) {
		e := echo.New()
		handler := indexHTMLWithCache(mockFS, time.Now(), "/", "")

		for _, bad := range []string{"//evil.com/", "https://evil.com/", "http://evil.com/"} {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "127.0.0.1:54321"
			req.Header.Set("X-Forwarded-Prefix", bad)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)

			err := handler(c)
			require.NoError(t, err)
			body := rec.Body.String()
			assert.NotContains(t, body, "evil.com")
			assert.Contains(t, body, `<meta name="shaper-base-url" content="/" />`)
		}
	})

	t.Run("falls back to configured basepath without header", func(t *testing.T) {
		e := echo.New()
		handler := indexHTMLWithCache(mockFS, time.Now(), "/static/", "")

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := handler(c)
		require.NoError(t, err)

		body := rec.Body.String()
		assert.Contains(t, body, `href="/static/assets/main.css"`)
		assert.Contains(t, body, `<meta name="shaper-base-url" content="/static/" />`)
	})

	t.Run("header from trusted proxy overrides configured basepath", func(t *testing.T) {
		e := echo.New()
		handler := indexHTMLWithCache(mockFS, time.Now(), "/static/", "")

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("X-Forwarded-Prefix", "/override/")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := handler(c)
		require.NoError(t, err)

		body := rec.Body.String()
		assert.Contains(t, body, `href="/override/assets/main.css"`)
		assert.Contains(t, body, `<meta name="shaper-base-url" content="/override/" />`)
	})

	t.Run("header value is normalized", func(t *testing.T) {
		e := echo.New()
		handler := indexHTMLWithCache(mockFS, time.Now(), "/", "")

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("X-Forwarded-Prefix", "no-slash")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := handler(c)
		require.NoError(t, err)

		body := rec.Body.String()
		assert.Contains(t, body, `href="/no-slash/assets/main.css"`)
		assert.Contains(t, body, `<meta name="shaper-base-url" content="/no-slash/" />`)
	})

	t.Run("different prefixes produce different etags", func(t *testing.T) {
		e := echo.New()
		modTime := time.Now()
		handler := indexHTMLWithCache(mockFS, modTime, "/", "")

		req1 := httptest.NewRequest(http.MethodGet, "/", nil)
		req1.RemoteAddr = "127.0.0.1:54321"
		req1.Header.Set("X-Forwarded-Prefix", "/prefix-a/")
		rec1 := httptest.NewRecorder()
		c1 := e.NewContext(req1, rec1)
		require.NoError(t, handler(c1))

		req2 := httptest.NewRequest(http.MethodGet, "/", nil)
		req2.RemoteAddr = "127.0.0.1:54321"
		req2.Header.Set("X-Forwarded-Prefix", "/prefix-b/")
		rec2 := httptest.NewRecorder()
		c2 := e.NewContext(req2, rec2)
		require.NoError(t, handler(c2))

		assert.NotEqual(t, rec1.Header().Get("ETag"), rec2.Header().Get("ETag"))
		assert.Contains(t, rec1.Header().Values("Vary"), "X-Forwarded-Prefix")

		// Mismatched If-None-Match must NOT fall through to If-Modified-Since 304
		req3 := httptest.NewRequest(http.MethodGet, "/", nil)
		req3.RemoteAddr = "127.0.0.1:54321"
		req3.Header.Set("X-Forwarded-Prefix", "/prefix-b/")
		req3.Header.Set("If-None-Match", rec1.Header().Get("ETag"))
		req3.Header.Set("If-Modified-Since", rec1.Header().Get("Last-Modified"))
		rec3 := httptest.NewRecorder()
		require.NoError(t, handler(e.NewContext(req3, rec3)))
		assert.Equal(t, http.StatusOK, rec3.Code)
		assert.Contains(t, rec3.Body.String(), `content="/prefix-b/"`)
	})
}

func TestCSPReadiness_NoInlineScriptsAndEmbeddedBootScripts(t *testing.T) {
	inlineScriptRe := regexp.MustCompile(`(?i)<script(?:\s+[^>]*)?>\s*[^<\s]`)

	assert.False(t, inlineScriptRe.Match(viewHTML), "view.html must not contain inline scripts")
	assert.Contains(t, string(viewHTML), `<script src="../embed/view.js"></script>`)

	assert.False(t, inlineScriptRe.Match(pdfViewHTML), "pdfview.html must not contain inline scripts")
	assert.Contains(t, string(pdfViewHTML), `<script src="/embed/pdfview.js"></script>`)

	modTime := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	mockFS := fstest.MapFS{"dist/embed/shaper.js": &fstest.MapFile{Data: []byte("console.log('embed');"), ModTime: modTime}}
	e := echo.New()
	h := serveEmbedJS(mockFS, modTime)

	for _, name := range []string{"view.js", "pdfview.js"} {
		req := httptest.NewRequest(http.MethodGet, "/embed/"+name, nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		require.NoError(t, h(c))
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.NotEmpty(t, rec.Header().Get("ETag"))
		assert.Contains(t, rec.Header().Get("Content-Type"), "javascript")
		assert.Contains(t, rec.Body.String(), "window.shaper.dashboard")

		req304 := httptest.NewRequest(http.MethodGet, "/embed/"+name, nil)
		req304.Header.Set("If-None-Match", rec.Header().Get("ETag"))
		rec304 := httptest.NewRecorder()
		require.NoError(t, h(e.NewContext(req304, rec304)))
		assert.Equal(t, http.StatusNotModified, rec304.Code)
	}
}

func TestEmbedAndCustomCSSRoutes_CacheControl(t *testing.T) {
	modTime := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{
			Data:    []byte("<html><head></head><body></body></html>"),
			ModTime: modTime,
		},
		"dist/embed/shaper.js": &fstest.MapFile{
			Data:    []byte("console.log('shaper');"),
			ModTime: modTime,
		},
	}

	e := echo.New()
	app := &core.App{BasePath: "/"}
	routes(e, app, mockFS, modTime, "body { color: blue; }", "", "", "")

	t.Run("/embed/custom.css has revalidation cache headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/embed/custom.css", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "public, max-age=0, must-revalidate", rec.Header().Get("Cache-Control"))
		assert.NotEmpty(t, rec.Header().Get("ETag"))
	})

	t.Run("/embed/shaper.js has revalidation cache headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/embed/shaper.js", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "public, max-age=0, must-revalidate", rec.Header().Get("Cache-Control"))
		assert.NotEmpty(t, rec.Header().Get("ETag"))
	})

	t.Run("/view/:id has revalidation cache headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/view/test-dash", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "public, max-age=0, must-revalidate", rec.Header().Get("Cache-Control"))
		assert.NotEmpty(t, rec.Header().Get("ETag"))
	})
}

func mustGzip(t *testing.T, data string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, err := gw.Write([]byte(data))
	require.NoError(t, err)
	require.NoError(t, gw.Close())
	return buf.Bytes()
}

func mustGunzip(t *testing.T, data []byte) string {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer gr.Close()
	out, err := io.ReadAll(gr)
	require.NoError(t, err)
	return string(out)
}

func TestPrecompressedAssetsAndEmbedJS(t *testing.T) {
	modTime := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	assetJS := "console.log('precompressed-asset-bundle');"
	assetCSS := "body { color: rebeccapurple; }"
	embedJS := "window.shaper = { version: 'test' };"

	mockFS := fstest.MapFS{
		"dist/index.html":              &fstest.MapFile{Data: []byte("<html><head></head><body></body></html>"), ModTime: modTime},
		"dist/assets/index-abc.js.gz":  &fstest.MapFile{Data: mustGzip(t, assetJS), ModTime: modTime},
		"dist/assets/index-abc.css.gz": &fstest.MapFile{Data: mustGzip(t, assetCSS), ModTime: modTime},
		"dist/embed/shaper.js.gz":      &fstest.MapFile{Data: mustGzip(t, embedJS), ModTime: modTime},
	}

	// Wire Echo's Gzip middleware to ensure pre-compressed responses are passed through
	// without double-compression.
	e := echo.New()
	e.Use(middleware.GzipWithConfig(middleware.GzipConfig{Level: 5}))
	app := &core.App{BasePath: "/"}
	routes(e, app, mockFS, modTime, "", "", "", "")

	t.Run("serves pre-compressed asset directly when client accepts gzip", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/assets/index-abc.js", nil)
		req.Header.Set("Accept-Encoding", "gzip, deflate, br")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "gzip", rec.Header().Get("Content-Encoding"))
		assert.Contains(t, rec.Header().Get("Content-Type"), "javascript")
		assert.Contains(t, rec.Header().Get("Vary"), "Accept-Encoding")
		assert.Contains(t, rec.Header().Get("Cache-Control"), "immutable")
		// Single gunzip must recover exact original JS (no double-gzipping).
		assert.Equal(t, assetJS, mustGunzip(t, rec.Body.Bytes()))
	})

	t.Run("serves pre-compressed CSS with text/css content-type", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/assets/index-abc.css", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "gzip", rec.Header().Get("Content-Encoding"))
		assert.Contains(t, rec.Header().Get("Content-Type"), "text/css")
		assert.Equal(t, assetCSS, mustGunzip(t, rec.Body.Bytes()))
	})

	t.Run("decompresses pre-compressed asset when client does not accept gzip", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/assets/index-abc.js", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Empty(t, rec.Header().Get("Content-Encoding"))
		assert.Contains(t, rec.Header().Get("Content-Type"), "javascript")
		assert.Contains(t, rec.Header().Get("Vary"), "Accept-Encoding")
		assert.Equal(t, assetJS, rec.Body.String())
	})

	t.Run("decompresses when client explicitly rejects gzip with q=0", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/assets/index-abc.js", nil)
		req.Header.Set("Accept-Encoding", "gzip;q=0, identity;q=1")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Empty(t, rec.Header().Get("Content-Encoding"))
		assert.Equal(t, assetJS, rec.Body.String())
	})

	t.Run("serves pre-compressed /embed/shaper.js with distinct ETags for gzip vs identity", func(t *testing.T) {
		reqGz := httptest.NewRequest(http.MethodGet, "/embed/shaper.js", nil)
		reqGz.Header.Set("Accept-Encoding", "gzip")
		recGz := httptest.NewRecorder()
		e.ServeHTTP(recGz, reqGz)

		assert.Equal(t, http.StatusOK, recGz.Code)
		assert.Equal(t, "gzip", recGz.Header().Get("Content-Encoding"))
		assert.Contains(t, recGz.Header().Get("Content-Type"), "javascript")
		assert.Equal(t, embedJS, mustGunzip(t, recGz.Body.Bytes()))
		gzETag := recGz.Header().Get("ETag")
		assert.NotEmpty(t, gzETag)

		reqPlain := httptest.NewRequest(http.MethodGet, "/embed/shaper.js", nil)
		recPlain := httptest.NewRecorder()
		e.ServeHTTP(recPlain, reqPlain)

		assert.Equal(t, http.StatusOK, recPlain.Code)
		assert.Empty(t, recPlain.Header().Get("Content-Encoding"))
		assert.Equal(t, embedJS, recPlain.Body.String())
		plainETag := recPlain.Header().Get("ETag")
		assert.NotEmpty(t, plainETag)
		assert.NotEqual(t, gzETag, plainETag)

		// Matching ETag returns 304; mismatched representation ETag returns 200.
		req304 := httptest.NewRequest(http.MethodGet, "/embed/shaper.js", nil)
		req304.Header.Set("Accept-Encoding", "gzip")
		req304.Header.Set("If-None-Match", gzETag)
		rec304 := httptest.NewRecorder()
		e.ServeHTTP(rec304, req304)
		assert.Equal(t, http.StatusNotModified, rec304.Code)

		reqMismatch := httptest.NewRequest(http.MethodGet, "/embed/shaper.js", nil)
		reqMismatch.Header.Set("If-None-Match", gzETag)
		reqMismatch.Header.Set("If-Modified-Since", modTime.UTC().Format(http.TimeFormat))
		recMismatch := httptest.NewRecorder()
		e.ServeHTTP(recMismatch, reqMismatch)
		assert.Equal(t, http.StatusOK, recMismatch.Code)
		assert.Equal(t, embedJS, recMismatch.Body.String())
	})

	t.Run("does not expose raw .gz files directly under /assets", func(t *testing.T) {
		for _, p := range []string{"/assets/index-abc.js.gz", "/assets/index-abc.js.GZ"} {
			req := httptest.NewRequest(http.MethodGet, p, nil)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusNotFound, rec.Code)
		}
	})

	t.Run("rejects malformed or out-of-range Accept-Encoding q-values", func(t *testing.T) {
		for _, hdr := range []string{"gzip;q=+Inf", "gzip;q=NaN", "gzip;q=2", "gzip;q=invalid"} {
			req := httptest.NewRequest(http.MethodGet, "/assets/index-abc.js", nil)
			req.Header.Set("Accept-Encoding", hdr)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code, "header %q", hdr)
			assert.Empty(t, rec.Header().Get("Content-Encoding"), "header %q", hdr)
			assert.Equal(t, assetJS, rec.Body.String(), "header %q", hdr)
		}
	})
}
