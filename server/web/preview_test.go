// SPDX-License-Identifier: MPL-2.0

package web

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"shaper/server/core"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func newTestPreviewApp(t *testing.T, cacheDir string) *core.App {
	t.Helper()
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	// Keep a single connection so all goroutines share the same in-memory SQLite DB.
	sdb.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sdb.Close() })
	require.NoError(t, core.InitSQLite(sdb))

	return &core.App{
		Sqlite:          sdb,
		BasePath:        "/",
		PreviewCacheDir: cacheDir,
		PreviewTTL:      core.DefaultPreviewTTL,
	}
}

func insertTestDashboard(t *testing.T, app *core.App, id, name string, visibility *string, folderID *string, updatedAt time.Time) {
	t.Helper()
	_, err := app.Sqlite.Exec(`
		INSERT INTO apps (id, folder_id, name, content, created_at, updated_at, type, visibility)
		VALUES ($1, $2, $3, 'SELECT 1;', $4, $4, 'dashboard', $5)
	`, id, folderID, name, updatedAt, visibility)
	require.NoError(t, err)
}

func newMockPreviewCache(t *testing.T, app *core.App, cssStore *CustomCSSStore, chromeAvailable bool, captureFn func(ctx context.Context, id string) ([]byte, error)) *PreviewCache {
	t.Helper()
	p := NewPreviewCache(app, cssStore, "http://localhost:5454")
	t.Cleanup(p.Close)
	p.chromeAvailable = chromeAvailable
	if captureFn != nil {
		p.captureFn = captureFn
	}
	return p
}

var fakePNG = []byte("\x89PNG\r\n\x1a\nfake-png-payload")

func TestServeViewHTML_VisibilityAndOGTags(t *testing.T) {
	cacheDir := t.TempDir()
	app := newTestPreviewApp(t, cacheDir)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	pub := "public"
	pw := "password-protected"
	priv := "private"
	insertTestDashboard(t, app, "dash-public", "Sales Overview", &pub, nil, now)
	insertTestDashboard(t, app, "dash-xss", `Sales "><script>alert(1)</script>`, &pub, nil, now)
	insertTestDashboard(t, app, "dash-pw", "Secret Board", &pw, nil, now)
	insertTestDashboard(t, app, "dash-priv", "Private Board", &priv, nil, now)

	cssStore := NewCustomCSSStore("", "", "", now, nil)
	mockFS := fstest.MapFS{}
	var prewarmCount atomic.Int32
	prewarmDone := make(chan struct{}, 4)
	pc := newMockPreviewCache(t, app, cssStore, true, func(ctx context.Context, id string) ([]byte, error) {
		prewarmCount.Add(1)
		defer func() { prewarmDone <- struct{}{} }()
		return fakePNG, nil
	})

	e := echo.New()
	e.GET("/view/:id", serveViewHTML(app, mockFS, now, cssStore, pc))

	t.Run("public dashboard emits title, Vary, and OG/Twitter image tags and prewarms once", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://dash.example.com/view/dash-public", nil)
		req.RemoteAddr = "127.0.0.1:43210"
		req.Header.Set("X-Forwarded-Proto", "https")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Header().Get("Vary"), "X-Forwarded-Proto")
		body := rec.Body.String()
		assert.Contains(t, body, `<title>Sales Overview</title>`)
		assert.Contains(t, body, `<meta property="og:title" content="Sales Overview" />`)
		assert.Contains(t, body, `<meta property="og:type" content="website" />`)
		assert.Contains(t, body, `<meta property="og:image" content="https://dash.example.com/api/public/dash-public/preview.png?v=`)
		assert.Contains(t, body, `<meta property="og:image:width" content="1200" />`)
		assert.Contains(t, body, `<meta property="og:image:height" content="630" />`)
		assert.Contains(t, body, `<meta name="twitter:card" content="summary_large_image" />`)
		assert.Contains(t, body, `<meta name="twitter:image" content="https://dash.example.com/api/public/dash-public/preview.png?v=`)

		select {
		case <-prewarmDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for prewarm render")
		}
		assert.Equal(t, int32(1), prewarmCount.Load())
	})

	t.Run("special characters in title are HTML-escaped", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://dash.example.com/view/dash-xss", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		body := rec.Body.String()
		assert.NotContains(t, body, "<script>alert(1)</script>")
		assert.Contains(t, body, `&lt;script&gt;alert(1)&lt;/script&gt;`)

		select {
		case <-prewarmDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for prewarm render")
		}
	})

	t.Run("If-Modified-Since returns 200 after dashboard updated_at advances", func(t *testing.T) {
		later := now.Add(10 * time.Minute)
		_, err := app.Sqlite.Exec(`UPDATE apps SET name = 'Sales Renamed', updated_at = $1 WHERE id = 'dash-public'`, later)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "http://dash.example.com/view/dash-public", nil)
		req.Header.Set("If-Modified-Since", now.UTC().Format(http.TimeFormat))
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), `<title>Sales Renamed</title>`)

		select {
		case <-prewarmDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for prewarm render")
		}
	})

	t.Run("password-protected dashboard hides title and OG tags", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://dash.example.com/view/dash-pw", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		body := rec.Body.String()
		assert.Contains(t, body, `<title>loading...</title>`)
		assert.NotContains(t, body, "Secret Board")
		assert.NotContains(t, body, "og:title")
		assert.NotContains(t, body, "og:image")
		assert.Equal(t, "", core.GetPublicDashboardName(app, context.Background(), "dash-pw"))
	})

	t.Run("private dashboard hides title and OG tags", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://dash.example.com/view/dash-priv", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		body := rec.Body.String()
		assert.Contains(t, body, `<title>loading...</title>`)
		assert.NotContains(t, body, "Private Board")
		assert.NotContains(t, body, "og:title")
		assert.NotContains(t, body, "og:image")
	})

	t.Run("NoPublicSharing hides public dashboard title and OG tags", func(t *testing.T) {
		app.NoPublicSharing = true
		defer func() { app.NoPublicSharing = false }()

		req := httptest.NewRequest(http.MethodGet, "http://dash.example.com/view/dash-public", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		body := rec.Body.String()
		assert.Contains(t, body, `<title>loading...</title>`)
		assert.NotContains(t, body, "Sales Renamed")
		assert.NotContains(t, body, "og:image")
	})

	t.Run("Chrome unavailable omits og:image but keeps title and og:title", func(t *testing.T) {
		pcNoChrome := newMockPreviewCache(t, app, cssStore, false, nil)
		eNoChrome := echo.New()
		eNoChrome.GET("/view/:id", serveViewHTML(app, mockFS, now, cssStore, pcNoChrome))

		req := httptest.NewRequest(http.MethodGet, "http://dash.example.com/view/dash-public", nil)
		rec := httptest.NewRecorder()
		eNoChrome.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		body := rec.Body.String()
		assert.Contains(t, body, `<title>Sales Renamed</title>`)
		assert.Contains(t, body, `<meta property="og:title" content="Sales Renamed" />`)
		assert.NotContains(t, body, "og:image")
		assert.NotContains(t, body, "twitter:image")
	})
}

func TestBuildPublicPreviewURL(t *testing.T) {
	e := echo.New()

	t.Run("direct request", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://localhost:5454/view/abc", nil)
		req.RemoteAddr = "198.51.100.5:12345"
		c := e.NewContext(req, httptest.NewRecorder())
		assert.Equal(t, "http://localhost:5454/api/public/abc/preview.png?v=v1", buildPublicPreviewURL(c, "/", "abc", "v1"))
	})

	t.Run("trusted reverse proxy with https and subpath basepath", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://analytics.example.com/view/abc", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("X-Forwarded-Proto", "https")
		c := e.NewContext(req, httptest.NewRecorder())
		assert.Equal(t, "https://analytics.example.com/shaper/api/public/abc/preview.png?v=v1", buildPublicPreviewURL(c, "/shaper/", "abc", "v1"))
	})

	t.Run("trusted proxy X-Forwarded-Prefix overrides configured path basepath", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://analytics.example.com/view/abc", nil)
		req.RemoteAddr = "10.0.0.2:443"
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Prefix", "/bi")
		c := e.NewContext(req, httptest.NewRecorder())
		assert.Equal(t, "https://analytics.example.com/bi/api/public/abc/preview.png?v=v1", buildPublicPreviewURL(c, "/", "abc", "v1"))
	})

	t.Run("untrusted client cannot spoof X-Forwarded-Proto or X-Forwarded-Prefix", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://analytics.example.com/view/abc", nil)
		req.RemoteAddr = "198.51.100.5:12345"
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Prefix", "/spoofed")
		c := e.NewContext(req, httptest.NewRecorder())
		assert.Equal(t, "http://analytics.example.com/api/public/abc/preview.png?v=v1", buildPublicPreviewURL(c, "/", "abc", "v1"))
	})

	t.Run("malicious X-Forwarded-Prefix URL/protocol-relative injection is rejected even from proxy", func(t *testing.T) {
		for _, bad := range []string{
			"https://evil.example/img.png#",
			"http://evil.example/x",
			"//evil.example/x",
			"/ok?foo=bar",
			"/ok#frag",
			"/ok/../etc",
			"/ok\r\nEvil: 1",
		} {
			req := httptest.NewRequest(http.MethodGet, "http://analytics.example.com/view/abc", nil)
			req.RemoteAddr = "127.0.0.1:12345"
			req.Header.Set("X-Forwarded-Prefix", bad)
			c := e.NewContext(req, httptest.NewRecorder())
			assert.Equal(t, "http://analytics.example.com/api/public/abc/preview.png?v=v1", buildPublicPreviewURL(c, "/", "abc", "v1"), "prefix=%q", bad)
		}
	})

	t.Run("full URL basepath is authoritative and ignores X-Forwarded-Prefix", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://internal:5454/view/abc", nil)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("X-Forwarded-Prefix", "/other")
		c := e.NewContext(req, httptest.NewRecorder())
		assert.Equal(t, "https://bi.example.com/sub/api/public/abc/preview.png?v=v1", buildPublicPreviewURL(c, "https://bi.example.com/sub/", "abc", "v1"))
	})
}

func TestPreviewCache_DiskCacheETagHEADAndInvalidation(t *testing.T) {
	cacheDir := t.TempDir()
	app := newTestPreviewApp(t, cacheDir)
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	pub := "public"
	pw := "password-protected"
	insertTestDashboard(t, app, "dash-1", "Metrics", &pub, nil, t0)
	insertTestDashboard(t, app, "dash-pw", "Protected", &pw, nil, t0)

	cssStore := NewCustomCSSStore("", "", "body {}", t0, nil)
	var renders atomic.Int32
	var payloadMu sync.Mutex
	currentPayload := []byte("\x89PNG\r\n\x1a\nversion-1")

	pc := newMockPreviewCache(t, app, cssStore, true, func(ctx context.Context, id string) ([]byte, error) {
		renders.Add(1)
		payloadMu.Lock()
		defer payloadMu.Unlock()
		out := make([]byte, len(currentPayload))
		copy(out, currentPayload)
		return out, nil
	})

	e := echo.New()
	e.GET("/api/public/:id/preview.png", pc.Handler())
	e.HEAD("/api/public/:id/preview.png", pc.Handler())

	// Password-protected returns 404 without calling Chrome.
	recPW := httptest.NewRecorder()
	e.ServeHTTP(recPW, httptest.NewRequest(http.MethodGet, "/api/public/dash-pw/preview.png", nil))
	assert.Equal(t, http.StatusNotFound, recPW.Code)
	assert.Equal(t, int32(0), renders.Load())

	// First request renders and writes to disk.
	rec1 := httptest.NewRecorder()
	e.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/api/public/dash-1/preview.png", nil))
	require.Equal(t, http.StatusOK, rec1.Code)
	assert.Equal(t, "image/png", rec1.Header().Get("Content-Type"))
	assert.Equal(t, "public, max-age=0, must-revalidate", rec1.Header().Get("Cache-Control"))
	etag1 := rec1.Header().Get("ETag")
	require.NotEmpty(t, etag1)
	assert.Equal(t, currentPayload, rec1.Body.Bytes())
	assert.Equal(t, int32(1), renders.Load())

	// HEAD request succeeds with empty body and matching headers without re-rendering.
	recHEAD := httptest.NewRecorder()
	e.ServeHTTP(recHEAD, httptest.NewRequest(http.MethodHead, "/api/public/dash-1/preview.png", nil))
	require.Equal(t, http.StatusOK, recHEAD.Code)
	assert.Equal(t, etag1, recHEAD.Header().Get("ETag"))
	assert.Equal(t, "image/png", recHEAD.Header().Get("Content-Type"))
	assert.Empty(t, recHEAD.Body.Bytes())
	assert.Equal(t, int32(1), renders.Load())

	// Verify file exists on disk.
	entries, err := os.ReadDir(cacheDir)
	require.NoError(t, err)
	require.Len(t, entries, 1)

	// Second request (even with arbitrary query vars) hits disk cache without re-rendering.
	rec2 := httptest.NewRecorder()
	e.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/public/dash-1/preview.png?region=us&random=123", nil))
	require.Equal(t, http.StatusOK, rec2.Code)
	assert.Equal(t, etag1, rec2.Header().Get("ETag"))
	assert.Equal(t, currentPayload, rec2.Body.Bytes())
	assert.Equal(t, int32(1), renders.Load())

	// Matching If-None-Match returns 304 Not Modified with no Content-Type or body.
	req304 := httptest.NewRequest(http.MethodGet, "/api/public/dash-1/preview.png", nil)
	req304.Header.Set("If-None-Match", etag1)
	rec304 := httptest.NewRecorder()
	e.ServeHTTP(rec304, req304)
	assert.Equal(t, http.StatusNotModified, rec304.Code)
	assert.Empty(t, rec304.Body.Bytes())
	assert.Equal(t, int32(1), renders.Load())

	// Updating the dashboard invalidates cache, changes ETag, and cleans up old file on disk.
	payloadMu.Lock()
	currentPayload = []byte("\x89PNG\r\n\x1a\nversion-2")
	payloadMu.Unlock()
	t1 := t0.Add(5 * time.Minute)
	_, err = app.Sqlite.Exec(`UPDATE apps SET content = 'SELECT 2;', updated_at = $1 WHERE id = 'dash-1'`, t1)
	require.NoError(t, err)

	reqAfterEdit := httptest.NewRequest(http.MethodGet, "/api/public/dash-1/preview.png", nil)
	reqAfterEdit.Header.Set("If-None-Match", etag1)
	recAfterEdit := httptest.NewRecorder()
	e.ServeHTTP(recAfterEdit, reqAfterEdit)
	require.Equal(t, http.StatusOK, recAfterEdit.Code)
	assert.Equal(t, int32(2), renders.Load())
	etag2 := recAfterEdit.Header().Get("ETag")
	assert.NotEqual(t, etag1, etag2)
	assert.Equal(t, []byte("\x89PNG\r\n\x1a\nversion-2"), recAfterEdit.Body.Bytes())

	// Updating custom CSS also invalidates cache and changes ETag.
	payloadMu.Lock()
	currentPayload = []byte("\x89PNG\r\n\x1a\nversion-3-css")
	payloadMu.Unlock()
	cssStore.Set("body { color: red; }", t1.Add(time.Minute))

	recAfterCSS := httptest.NewRecorder()
	e.ServeHTTP(recAfterCSS, httptest.NewRequest(http.MethodGet, "/api/public/dash-1/preview.png", nil))
	require.Equal(t, http.StatusOK, recAfterCSS.Code)
	assert.Equal(t, int32(3), renders.Load())
	assert.NotEqual(t, etag2, recAfterCSS.Header().Get("ETag"))
	assert.Equal(t, []byte("\x89PNG\r\n\x1a\nversion-3-css"), recAfterCSS.Body.Bytes())

	// Old files were cleaned up so only 1 file remains on disk.
	entries, err = os.ReadDir(cacheDir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestPreviewCache_TTLZeroNeverExpires(t *testing.T) {
	cacheDir := t.TempDir()
	app := newTestPreviewApp(t, cacheDir)
	app.PreviewTTL = 0

	pub := "public"
	updatedAt := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	insertTestDashboard(t, app, "dash-nottl", "No TTL", &pub, nil, updatedAt)

	var renders atomic.Int32
	pc := newMockPreviewCache(t, app, nil, true, func(ctx context.Context, id string) ([]byte, error) {
		renders.Add(1)
		return fakePNG, nil
	})

	e := echo.New()
	e.GET("/api/public/:id/preview.png", pc.Handler())

	rec1 := httptest.NewRecorder()
	e.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/api/public/dash-nottl/preview.png", nil))
	require.Equal(t, http.StatusOK, rec1.Code)
	info := core.GetPublicDashboardInfo(app, context.Background(), "dash-nottl")
	assert.Equal(t, `"`+pc.VersionHash(info)+`"`, rec1.Header().Get("ETag"))

	// Backdate file mtime by 30 days -> still fresh when TTL == 0.
	path := pc.filePath("dash-nottl", pc.VersionHash(info))
	oldTime := time.Now().Add(-30 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(path, oldTime, oldTime))

	rec2 := httptest.NewRecorder()
	e.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/public/dash-nottl/preview.png", nil))
	require.Equal(t, http.StatusOK, rec2.Code)
	assert.Equal(t, int32(1), renders.Load())
}

func TestPreviewCache_TTLStaleWhileRevalidate(t *testing.T) {
	cacheDir := t.TempDir()
	app := newTestPreviewApp(t, cacheDir)
	app.PreviewTTL = 24 * time.Hour

	pub := "public"
	updatedAt := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	insertTestDashboard(t, app, "dash-ttl", "TTL Dash", &pub, nil, updatedAt)

	var renders atomic.Int32
	refreshDone := make(chan struct{}, 2)

	pc := newMockPreviewCache(t, app, nil, true, func(ctx context.Context, id string) ([]byte, error) {
		n := renders.Add(1)
		if n == 2 {
			defer func() { refreshDone <- struct{}{} }()
			return []byte("\x89PNG\r\n\x1a\nrefreshed"), nil
		}
		return []byte("\x89PNG\r\n\x1a\ninitial"), nil
	})

	e := echo.New()
	e.GET("/api/public/:id/preview.png", pc.Handler())

	// Initial render
	rec1 := httptest.NewRecorder()
	e.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/api/public/dash-ttl/preview.png", nil))
	require.Equal(t, http.StatusOK, rec1.Code)
	assert.Equal(t, []byte("\x89PNG\r\n\x1a\ninitial"), rec1.Body.Bytes())
	assert.Equal(t, int32(1), renders.Load())

	// Backdate cached file mtime by 25 hours -> stale-while-revalidate returns stale image
	// immediately and refreshes in the background.
	info := core.GetPublicDashboardInfo(app, context.Background(), "dash-ttl")
	path := pc.filePath("dash-ttl", pc.VersionHash(info))
	past := time.Now().Add(-25 * time.Hour)
	require.NoError(t, os.Chtimes(path, past, past))

	rec2 := httptest.NewRecorder()
	e.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/public/dash-ttl/preview.png", nil))
	require.Equal(t, http.StatusOK, rec2.Code)
	assert.Equal(t, []byte("\x89PNG\r\n\x1a\ninitial"), rec2.Body.Bytes())

	select {
	case <-refreshDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for background TTL refresh")
	}

	// Subsequent request serves the refreshed image with a new ETag and does not re-render.
	require.Eventually(t, func() bool {
		rec3 := httptest.NewRecorder()
		e.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/api/public/dash-ttl/preview.png", nil))
		return rec3.Code == http.StatusOK && string(rec3.Body.Bytes()) == "\x89PNG\r\n\x1a\nrefreshed"
	}, 2*time.Second, 20*time.Millisecond)
	assert.Equal(t, int32(2), renders.Load())
}

func TestPreviewCache_CleanupOnDeleteVisibilityAndFolderDelete(t *testing.T) {
	// Include glob metacharacters in directory name to verify os.ReadDir cleanup works safely.
	cacheDir := filepath.Join(t.TempDir(), "[prod]-previews")
	require.NoError(t, os.MkdirAll(cacheDir, 0o700))

	app := newTestPreviewApp(t, cacheDir)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	pub := "public"
	insertTestDashboard(t, app, "dash-del", "To Delete", &pub, nil, now)
	insertTestDashboard(t, app, "dash-vis", "To Unpublish", &pub, nil, now)

	// Folder tree with a public dashboard inside a nested subfolder
	_, err := app.Sqlite.Exec(`INSERT INTO folders (id, name, created_at, updated_at) VALUES ('f-root', 'Root', $1, $1)`, now)
	require.NoError(t, err)
	_, err = app.Sqlite.Exec(`INSERT INTO folders (id, parent_folder_id, name, created_at, updated_at) VALUES ('f-child', 'f-root', 'Child', $1, $1)`, now)
	require.NoError(t, err)
	childFolder := "f-child"
	insertTestDashboard(t, app, "dash-in-folder", "Nested", &pub, &childFolder, now)

	pc := newMockPreviewCache(t, app, nil, true, func(ctx context.Context, id string) ([]byte, error) {
		return fakePNG, nil
	})

	e := echo.New()
	e.GET("/api/public/:id/preview.png", pc.Handler())

	// Populate disk cache for all three dashboards
	for _, id := range []string{"dash-del", "dash-vis", "dash-in-folder"} {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/public/"+id+"/preview.png", nil))
		require.Equal(t, http.StatusOK, rec.Code)
	}
	entries, err := os.ReadDir(cacheDir)
	require.NoError(t, err)
	require.Len(t, entries, 3)

	// 1. Delete dashboard -> removes its screenshot from disk
	delPayload, err := json.Marshal(core.DeleteDashboardPayload{ID: "dash-del", TimeStamp: now})
	require.NoError(t, err)
	require.True(t, core.HandleDeleteDashboard(app, delPayload))

	entries, err = os.ReadDir(cacheDir)
	require.NoError(t, err)
	require.Len(t, entries, 2)

	// 2. Change visibility from public to password-protected -> removes its screenshot from disk
	visPayload, err := json.Marshal(core.UpdateDashboardVisibilityPayload{
		ID:         "dash-vis",
		Visibility: "password-protected",
		TimeStamp:  now.Add(time.Minute),
	})
	require.NoError(t, err)
	require.True(t, core.HandleUpdateDashboardVisibility(app, visPayload))

	entries, err = os.ReadDir(cacheDir)
	require.NoError(t, err)
	require.Len(t, entries, 1)

	recUnpub := httptest.NewRecorder()
	e.ServeHTTP(recUnpub, httptest.NewRequest(http.MethodGet, "/api/public/dash-vis/preview.png", nil))
	assert.Equal(t, http.StatusNotFound, recUnpub.Code)

	// 3. Delete root folder -> cascading delete removes nested dashboard screenshot from disk
	folderPayload, err := json.Marshal(core.DeleteFolderPayload{ID: "f-root", Timestamp: now})
	require.NoError(t, err)
	require.True(t, core.HandleDeleteFolder(app, folderPayload))

	entries, err = os.ReadDir(cacheDir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestPreviewCache_InFlightRevocationAndStaleVersionRace(t *testing.T) {
	t.Run("revocation during in-flight render cancels capture and writes nothing to disk", func(t *testing.T) {
		cacheDir := t.TempDir()
		app := newTestPreviewApp(t, cacheDir)
		now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

		pub := "public"
		insertTestDashboard(t, app, "dash-revoke", "Revoke Me", &pub, nil, now)

		started := make(chan struct{})
		cancelled := make(chan struct{})
		pc := newMockPreviewCache(t, app, nil, true, func(ctx context.Context, id string) ([]byte, error) {
			close(started)
			<-ctx.Done()
			close(cancelled)
			return nil, ctx.Err()
		})

		e := echo.New()
		e.GET("/api/public/:id/preview.png", pc.Handler())

		done := make(chan int, 1)
		go func() {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/public/dash-revoke/preview.png", nil))
			done <- rec.Code
		}()

		<-started
		visPayload, err := json.Marshal(core.UpdateDashboardVisibilityPayload{
			ID:         "dash-revoke",
			Visibility: "private",
			TimeStamp:  now.Add(time.Minute),
		})
		require.NoError(t, err)
		require.True(t, core.HandleUpdateDashboardVisibility(app, visPayload))

		select {
		case <-cancelled:
		case <-time.After(3 * time.Second):
			t.Fatal("expected in-flight render to be cancelled on visibility revocation")
		}
		<-done

		entries, err := os.ReadDir(cacheDir)
		require.NoError(t, err)
		assert.Empty(t, entries)
	})

	t.Run("slow v1 render finishing after fast v2 render does not clobber v2 on disk", func(t *testing.T) {
		cacheDir := t.TempDir()
		app := newTestPreviewApp(t, cacheDir)
		t1 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Minute)

		pub := "public"
		insertTestDashboard(t, app, "dash-race", "Race", &pub, nil, t1)

		v1Started := make(chan struct{})
		releaseV1 := make(chan struct{})
		var calls atomic.Int32
		pc := newMockPreviewCache(t, app, nil, true, func(ctx context.Context, id string) ([]byte, error) {
			if calls.Add(1) == 1 {
				close(v1Started)
				<-releaseV1
				return []byte("\x89PNG\r\n\x1a\nstale-v1"), nil
			}
			return []byte("\x89PNG\r\n\x1a\nfresh-v2"), nil
		})

		e := echo.New()
		e.GET("/api/public/:id/preview.png", pc.Handler())

		v1Done := make(chan int, 1)
		go func() {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/public/dash-race/preview.png", nil))
			v1Done <- rec.Code
		}()
		<-v1Started

		// Edit dashboard to v2 and render v2 while v1 is still running.
		_, err := app.Sqlite.Exec(`UPDATE apps SET content = 'SELECT 2;', updated_at = $1 WHERE id = 'dash-race'`, t2)
		require.NoError(t, err)

		recV2 := httptest.NewRecorder()
		e.ServeHTTP(recV2, httptest.NewRequest(http.MethodGet, "/api/public/dash-race/preview.png", nil))
		require.Equal(t, http.StatusOK, recV2.Code)
		assert.Equal(t, []byte("\x89PNG\r\n\x1a\nfresh-v2"), recV2.Body.Bytes())

		// Now let slow v1 finish; it must NOT overwrite or delete v2.
		close(releaseV1)
		<-v1Done

		recCheck := httptest.NewRecorder()
		e.ServeHTTP(recCheck, httptest.NewRequest(http.MethodGet, "/api/public/dash-race/preview.png", nil))
		require.Equal(t, http.StatusOK, recCheck.Code)
		assert.Equal(t, []byte("\x89PNG\r\n\x1a\nfresh-v2"), recCheck.Body.Bytes())
		assert.Equal(t, int32(2), calls.Load())

		entries, err := os.ReadDir(cacheDir)
		require.NoError(t, err)
		require.Len(t, entries, 1)
	})
}

func TestPreviewCache_CleanupOrphanedOnStartup(t *testing.T) {
	t.Run("removes deleted dashboards and stale tmp files while keeping active public and fresh tmp", func(t *testing.T) {
		cacheDir := t.TempDir()
		app := newTestPreviewApp(t, cacheDir)
		now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

		pub := "public"
		insertTestDashboard(t, app, "dash-alive", "Alive", &pub, nil, now)

		aliveFile := filepath.Join(cacheDir, previewIDHash("dash-alive")+"-abcdef0123456789.png")
		orphanFile := filepath.Join(cacheDir, previewIDHash("dash-deleted")+"-abcdef0123456789.png")
		staleTmp := filepath.Join(cacheDir, previewIDHash("dash-alive")+"-stale.tmp")
		freshTmp := filepath.Join(cacheDir, previewIDHash("dash-alive")+"-fresh.tmp")

		require.NoError(t, os.WriteFile(aliveFile, fakePNG, 0o644))
		require.NoError(t, os.WriteFile(orphanFile, fakePNG, 0o644))
		require.NoError(t, os.WriteFile(staleTmp, fakePNG, 0o644))
		require.NoError(t, os.WriteFile(freshTmp, fakePNG, 0o644))
		oldTime := time.Now().Add(-time.Hour)
		require.NoError(t, os.Chtimes(staleTmp, oldTime, oldTime))

		pc := NewPreviewCache(app, nil, "http://localhost:5454")
		defer pc.Close()

		_, err := os.Stat(aliveFile)
		assert.NoError(t, err)
		_, err = os.Stat(orphanFile)
		assert.True(t, errors.Is(err, fs.ErrNotExist))
		_, err = os.Stat(staleTmp)
		assert.True(t, errors.Is(err, fs.ErrNotExist))
		_, err = os.Stat(freshTmp)
		assert.NoError(t, err)
	})

	t.Run("removes all PNGs when NoPublicSharing is enabled", func(t *testing.T) {
		cacheDir := t.TempDir()
		app := newTestPreviewApp(t, cacheDir)
		app.NoPublicSharing = true
		now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

		pub := "public"
		insertTestDashboard(t, app, "dash-alive", "Alive", &pub, nil, now)

		aliveFile := filepath.Join(cacheDir, previewIDHash("dash-alive")+"-abcdef0123456789.png")
		require.NoError(t, os.WriteFile(aliveFile, fakePNG, 0o644))

		pc := NewPreviewCache(app, nil, "http://localhost:5454")
		defer pc.Close()

		_, err := os.Stat(aliveFile)
		assert.True(t, errors.Is(err, fs.ErrNotExist))
	})
}

func TestPreviewCache_ConcurrentDedupClientCancelPanicAndErrorBackoff(t *testing.T) {
	cacheDir := t.TempDir()
	app := newTestPreviewApp(t, cacheDir)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	pub := "public"
	insertTestDashboard(t, app, "dash-concurrent", "Concurrent", &pub, nil, now)
	insertTestDashboard(t, app, "dash-broken", "Broken", &pub, nil, now)
	insertTestDashboard(t, app, "dash-panic", "Panic", &pub, nil, now)

	var concurrentCalls atomic.Int32
	gate := make(chan struct{})
	var brokenCalls atomic.Int32

	pc := newMockPreviewCache(t, app, nil, true, func(ctx context.Context, id string) ([]byte, error) {
		switch id {
		case "dash-broken":
			brokenCalls.Add(1)
			return nil, errors.New("chrome failed")
		case "dash-panic":
			panic("unexpected chrome panic")
		default:
			concurrentCalls.Add(1)
			<-gate
			return fakePNG, nil
		}
	})

	e := echo.New()
	e.GET("/api/public/:id/preview.png", pc.Handler())

	// 4 normal concurrent requests + 1 client that cancels early:
	// should only trigger 1 Chrome capture, and the cancelled client must NOT delete the PNG.
	var wg sync.WaitGroup
	codes := make([]int, 4)
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/public/dash-concurrent/preview.png", nil))
			codes[idx] = rec.Code
		}(i)
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodGet, "/api/public/dash-concurrent/preview.png", nil).WithContext(cancelCtx)
		e.ServeHTTP(httptest.NewRecorder(), req)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()

	assert.Equal(t, int32(1), concurrentCalls.Load())
	for _, code := range codes {
		assert.Equal(t, http.StatusOK, code)
	}

	// File remains cached on disk after cancelled client left.
	recCached := httptest.NewRecorder()
	e.ServeHTTP(recCached, httptest.NewRequest(http.MethodGet, "/api/public/dash-concurrent/preview.png", nil))
	assert.Equal(t, http.StatusOK, recCached.Code)
	assert.Equal(t, int32(1), concurrentCalls.Load())

	// Chrome error returns 503 with Cache-Control: no-store & Retry-After, and backs off retries.
	recErr1 := httptest.NewRecorder()
	e.ServeHTTP(recErr1, httptest.NewRequest(http.MethodGet, "/api/public/dash-broken/preview.png", nil))
	assert.Equal(t, http.StatusServiceUnavailable, recErr1.Code)
	assert.Equal(t, "no-store", recErr1.Header().Get("Cache-Control"))
	assert.Equal(t, "30", recErr1.Header().Get("Retry-After"))
	assert.Equal(t, int32(1), brokenCalls.Load())

	recErr2 := httptest.NewRecorder()
	e.ServeHTTP(recErr2, httptest.NewRequest(http.MethodGet, "/api/public/dash-broken/preview.png", nil))
	assert.Equal(t, http.StatusServiceUnavailable, recErr2.Code)
	assert.Equal(t, int32(1), brokenCalls.Load())

	// Panic inside captureFn is recovered cleanly into 503 without crashing or leaking inFlight.
	recPanic := httptest.NewRecorder()
	e.ServeHTTP(recPanic, httptest.NewRequest(http.MethodGet, "/api/public/dash-panic/preview.png", nil))
	assert.Equal(t, http.StatusServiceUnavailable, recPanic.Code)
	pc.mu.Lock()
	assert.Empty(t, pc.inFlight)
	assert.Empty(t, pc.flightsByDashboard)
	pc.mu.Unlock()

	// No-Chrome graceful fallback returns 404.
	pcDisabled := newMockPreviewCache(t, app, nil, false, nil)
	eDisabled := echo.New()
	eDisabled.GET("/api/public/:id/preview.png", pcDisabled.Handler())
	recDisabled := httptest.NewRecorder()
	eDisabled.ServeHTTP(recDisabled, httptest.NewRequest(http.MethodGet, "/api/public/dash-concurrent/preview.png", nil))
	assert.Equal(t, http.StatusNotFound, recDisabled.Code)
}
