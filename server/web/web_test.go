// SPDX-License-Identifier: MPL-2.0

package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"shaper/server/core"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func newTestWebApp(t *testing.T, name string, logger *slog.Logger) (*core.App, fstest.MapFS) {
	t.Helper()
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { sdb.Close() })
	require.NoError(t, core.InitSQLite(sdb))

	ddb, err := sqlx.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { ddb.Close() })

	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	app := &core.App{
		Name:          name,
		BasePath:      "/",
		LoginRequired: true,
		APIToken:      "web-stack-test-api-token",
		NoTasks:       true,
		JWTSecret:     []byte("test-secret-key-32-bytes-long!"),
		JWTExp:        time.Hour,
		Sqlite:        sdb,
		DuckDB:        ddb,
		Logger:        logger,
	}

	mockFS := fstest.MapFS{
		"dist/index.html":  &fstest.MapFile{Data: []byte("<!DOCTYPE html><html><head></head><body>index</body></html>")},
		"dist/favicon.ico": &fstest.MapFile{Data: []byte("ico-bytes")},
	}

	return app, mockFS
}

func TestWebMiddlewareStack(t *testing.T) {
	var logBuf syncBuffer
	var logLevel slog.LevelVar
	logLevel.Set(slog.LevelInfo)
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: &logLevel}))

	app, mockFS := newTestWebApp(t, "shaper_web_stack_test", logger)
	e := newEcho("127.0.0.1:0", app, mockFS, time.Now(), "", "", "", "2006-01-02", "")

	// Register helper test routes on the full production middleware stack
	e.POST("/test/echo-size", func(c *echo.Context) error {
		data, err := io.ReadAll(c.Request().Body)
		if err != nil {
			return err
		}
		return c.JSON(http.StatusOK, map[string]int{"bytes": len(data)})
	})
	e.GET("/test/panic", func(c *echo.Context) error {
		panic("boom in test handler")
	})

	t.Run("Secure middleware sets expected security headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/system/config", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "SAMEORIGIN", rec.Header().Get("X-Frame-Options"))
		assert.Empty(t, rec.Header().Get("X-XSS-Protection"))
	})

	t.Run("BodyLimit enforces 2M request body cap", func(t *testing.T) {
		// Under 2 MB passes
		smallPayload := bytes.Repeat([]byte("a"), 1<<20) // 1 MB
		reqOK := httptest.NewRequest(http.MethodPost, "/test/echo-size", bytes.NewReader(smallPayload))
		recOK := httptest.NewRecorder()
		e.ServeHTTP(recOK, reqOK)
		assert.Equal(t, http.StatusOK, recOK.Code)

		// Over 2 MB is rejected with 413
		largePayload := bytes.Repeat([]byte("a"), (2<<20)+1024) // 2 MB + 1 KB
		reqTooBig := httptest.NewRequest(http.MethodPost, "/test/echo-size", bytes.NewReader(largePayload))
		recTooBig := httptest.NewRecorder()
		e.ServeHTTP(recTooBig, reqTooBig)
		assert.Equal(t, http.StatusRequestEntityTooLarge, recTooBig.Code)
	})

	t.Run("Recover middleware catches panics, returns 500, and logs at info level on non-API routes", func(t *testing.T) {
		logLevel.Set(slog.LevelInfo)
		logBuf.Reset()

		req := httptest.NewRequest(http.MethodGet, "/test/panic", nil)
		rec := httptest.NewRecorder()

		require.NotPanics(t, func() {
			e.ServeHTTP(rec, req)
		})
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Contains(t, logBuf.String(), "/test/panic")
		assert.Contains(t, logBuf.String(), "boom in test handler")
	})

	t.Run("Gzip middleware compresses responses when accepted", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/system/config", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "gzip", rec.Header().Get("Content-Encoding"))

		gz, err := gzip.NewReader(rec.Body)
		require.NoError(t, err)
		defer gz.Close()

		body, err := io.ReadAll(gz)
		require.NoError(t, err)
		var parsed map[string]any
		require.NoError(t, json.Unmarshal(body, &parsed))
		assert.Contains(t, parsed, "loginRequired")
	})

	t.Run("httpMetrics middleware records HTTP metrics exposed at /metrics without default Go metrics", func(t *testing.T) {
		// Self-contained requests so this subtest passes even when run in isolation.
		reqCfg := httptest.NewRequest(http.MethodGet, "/api/system/config", nil)
		recCfg := httptest.NewRecorder()
		e.ServeHTTP(recCfg, reqCfg)
		require.Equal(t, http.StatusOK, recCfg.Code)

		// Trigger a panic -> 500 with reason="panic"
		reqPanic := httptest.NewRequest(http.MethodGet, "/test/panic", nil)
		recPanic := httptest.NewRecorder()
		e.ServeHTTP(recPanic, reqPanic)
		require.Equal(t, http.StatusInternalServerError, recPanic.Code)

		// Trigger body limit -> 413 with reason="body_too_large"
		largePayload := bytes.Repeat([]byte("a"), (2<<20)+1024)
		reqTooBig := httptest.NewRequest(http.MethodPost, "/test/echo-size", bytes.NewReader(largePayload))
		recTooBig := httptest.NewRecorder()
		e.ServeHTTP(recTooBig, reqTooBig)
		require.Equal(t, http.StatusRequestEntityTooLarge, recTooBig.Code)

		// Trigger invalid API key -> 401 with reason="invalid_api_key"
		reqBadKey := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		reqBadKey.Header.Set("Authorization", "Bearer invalid-key-value")
		recBadKey := httptest.NewRecorder()
		e.ServeHTTP(recBadKey, reqBadKey)
		require.Equal(t, http.StatusUnauthorized, recBadKey.Code)

		// Trigger missing API key -> 401 with reason="missing_api_key"
		reqNoKey := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		recNoKey := httptest.NewRecorder()
		e.ServeHTTP(recNoKey, reqNoKey)
		require.Equal(t, http.StatusUnauthorized, recNoKey.Code)

		// Trigger invalid JWT -> 401 with reason="invalid_token"
		reqBadJWT := httptest.NewRequest(http.MethodGet, "/api/version", nil)
		reqBadJWT.Header.Set("Authorization", "Bearer not.a.valid.jwt")
		recBadJWT := httptest.NewRecorder()
		e.ServeHTTP(recBadJWT, reqBadJWT)
		require.Equal(t, http.StatusUnauthorized, recBadJWT.Code)

		// Trigger missing JWT -> 401 with reason="missing_token"
		reqNoJWT := httptest.NewRequest(http.MethodGet, "/api/version", nil)
		recNoJWT := httptest.NewRecorder()
		e.ServeHTTP(recNoJWT, reqNoJWT)
		require.Equal(t, http.StatusUnauthorized, recNoJWT.Code)

		// Trigger unmatched POST -> 405 Method Not Allowed (because GET /* exists) without leaking raw path
		req405 := httptest.NewRequest(http.MethodPost, "/random/unmatched/path/12345", nil)
		rec405 := httptest.NewRecorder()
		e.ServeHTTP(rec405, req405)
		require.Equal(t, http.StatusMethodNotAllowed, rec405.Code)

		// Trigger 404 on matched API route -> 404 with reason="not_found"
		req404 := httptest.NewRequest(http.MethodGet, "/api/public/nonexistent-id/status", nil)
		rec404 := httptest.NewRecorder()
		e.ServeHTTP(rec404, req404)
		require.Equal(t, http.StatusNotFound, rec404.Code)

		reqMetrics := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		reqMetrics.Header.Set("Authorization", "Bearer "+app.APIToken)
		recMetrics := httptest.NewRecorder()
		e.ServeHTTP(recMetrics, reqMetrics)

		require.Equal(t, http.StatusOK, recMetrics.Code)
		metricsBody := recMetrics.Body.String()
		assert.Contains(t, metricsBody, `shaper_http_requests_total{method="GET",route="/api/system/config",status="200"}`)
		assert.Contains(t, metricsBody, `shaper_http_request_duration_seconds_count{method="GET",route="/api/system/config",status="200"}`)
		assert.Contains(t, metricsBody, `shaper_http_request_errors_total{method="GET",reason="panic",route="/test/panic",status="500"}`)
		assert.Contains(t, metricsBody, `shaper_http_request_errors_total{method="POST",reason="body_too_large",route="/test/echo-size",status="413"}`)
		assert.Contains(t, metricsBody, `shaper_http_request_errors_total{method="GET",reason="invalid_api_key",route="/metrics",status="401"}`)
		assert.Contains(t, metricsBody, `shaper_http_request_errors_total{method="GET",reason="missing_api_key",route="/metrics",status="401"}`)
		assert.Contains(t, metricsBody, `shaper_http_request_errors_total{method="GET",reason="invalid_token",route="/api/version",status="401"}`)
		assert.Contains(t, metricsBody, `shaper_http_request_errors_total{method="GET",reason="missing_token",route="/api/version",status="401"}`)
		assert.Contains(t, metricsBody, `shaper_http_request_errors_total{method="POST",reason="method_not_allowed",`)
		assert.Contains(t, metricsBody, `shaper_http_request_errors_total{method="GET",reason="not_found",route="/api/public/:id/status",status="404"}`)
		assert.NotContains(t, metricsBody, "/random/unmatched/path/12345")
		assert.NotContains(t, metricsBody, "nonexistent-id")
		assert.Contains(t, metricsBody, "shaper_build_info{")
		assert.Contains(t, metricsBody, "shaper_start_time_seconds ")
		assert.NotContains(t, metricsBody, "go_goroutines")
		assert.NotContains(t, metricsBody, "go_memstats_")
		assert.NotContains(t, metricsBody, "process_cpu_seconds_total")
	})

	t.Run("slogecho logs /api/ routes at info level and filters non-API routes until debug", func(t *testing.T) {
		logLevel.Set(slog.LevelInfo)
		logBuf.Reset()

		// Non-API request should not be logged at Info level
		reqHealth := httptest.NewRequest(http.MethodGet, "/health", nil)
		recHealth := httptest.NewRecorder()
		e.ServeHTTP(recHealth, reqHealth)
		require.Equal(t, http.StatusOK, recHealth.Code)
		assert.NotContains(t, logBuf.String(), "/health")

		// API request should be logged at Info level
		reqAPI := httptest.NewRequest(http.MethodGet, "/api/system/config", nil)
		recAPI := httptest.NewRecorder()
		e.ServeHTTP(recAPI, reqAPI)
		require.Equal(t, http.StatusOK, recAPI.Code)
		assert.Contains(t, logBuf.String(), "/api/system/config")

		// Non-API request should be logged when Debug level is enabled
		logLevel.Set(slog.LevelDebug)
		logBuf.Reset()
		reqHealthDebug := httptest.NewRequest(http.MethodGet, "/health", nil)
		recHealthDebug := httptest.NewRecorder()
		e.ServeHTTP(recHealthDebug, reqHealthDebug)
		require.Equal(t, http.StatusOK, recHealthDebug.Code)
		assert.Contains(t, logBuf.String(), "/health")
	})
}

func TestWebMiddlewareStack_SQLStreamingCommittedThroughGzip(t *testing.T) {
	app, mockFS := newTestWebApp(t, "shaper_web_stream_test", nil)
	e := newEcho("127.0.0.1:0", app, mockFS, time.Now(), "", "", "", "2006-01-02", "")

	t.Run("successful gzipped CSV stream", func(t *testing.T) {
		app.DownloadMaxBytes = 0
		req := httptest.NewRequest(http.MethodPost, "/api/sql", strings.NewReader(`{"sql":"SELECT 1 AS id, 'hello' AS msg"}`))
		req.Header.Set("Authorization", "Bearer "+app.APIToken)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "gzip", rec.Header().Get("Content-Encoding"))

		gz, err := gzip.NewReader(rec.Body)
		require.NoError(t, err)
		defer gz.Close()

		csvBody, err := io.ReadAll(gz)
		require.NoError(t, err)
		assert.Equal(t, "id,msg\n1,hello\n", string(csvBody))
	})

	t.Run("pre-commit byte limit returns clean 413 JSON through gzip", func(t *testing.T) {
		app.DownloadMaxBytes = 128
		req := httptest.NewRequest(http.MethodPost, "/api/sql", strings.NewReader(`{"sql":"SELECT repeat('A', 2048) AS payload"}`))
		req.Header.Set("Authorization", "Bearer "+app.APIToken)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		assert.Empty(t, rec.Header().Get("Transfer-Encoding"))

		var bodyBytes []byte
		if rec.Header().Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(rec.Body)
			require.NoError(t, err)
			defer gz.Close()
			bodyBytes, err = io.ReadAll(gz)
			require.NoError(t, err)
		} else {
			bodyBytes = rec.Body.Bytes()
		}

		var errResp map[string]string
		require.NoError(t, json.Unmarshal(bodyBytes, &errResp))
		assert.NotEmpty(t, errResp["error"])
	})

	t.Run("mid-stream byte limit error through gzip does not append JSON error", func(t *testing.T) {
		app.DownloadMaxBytes = 150
		req := httptest.NewRequest(http.MethodPost, "/api/sql", strings.NewReader(`{"sql":"SELECT range AS id, repeat('B', 40) AS payload FROM range(20)"}`))
		req.Header.Set("Authorization", "Bearer "+app.APIToken)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		// Response was already committed as 200 before the mid-stream limit tripped
		assert.Equal(t, http.StatusOK, rec.Code)

		var streamBody string
		if rec.Header().Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(rec.Body)
			require.NoError(t, err)
			defer gz.Close()
			data, err := io.ReadAll(gz)
			require.NoError(t, err)
			streamBody = string(data)
		} else {
			streamBody = rec.Body.String()
		}

		assert.Contains(t, streamBody, "id,payload\n")
		assert.NotContains(t, streamBody, `"error"`)
	})
}

func TestWebStart_AndGracefulShutdown(t *testing.T) {
	// Reserve an ephemeral loopback port, then release it for Start
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	app, mockFS := newTestWebApp(t, "shaper_web_lifecycle_test", nil)
	stopWeb := Start(addr, app, mockFS, time.Now(), "", "", "", "", "", "", "2006-01-02", "")

	client := &http.Client{Timeout: 2 * time.Second}
	healthURL := "http://" + addr + "/health"

	// Wait for the server goroutine to bind and accept connections
	require.Eventually(t, func() bool {
		resp, reqErr := client.Get(healthURL)
		if reqErr != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 20*time.Millisecond, "server did not become healthy at %s", healthURL)

	// Graceful shutdown must complete cleanly
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, stopWeb(shutdownCtx))

	// Subsequent requests must fail once stopped
	_, err = client.Get(healthURL)
	assert.Error(t, err)
}

func TestHTTPSRedirectHandler(t *testing.T) {
	h := newHTTPSRedirectHandler("shaper.example.com")

	t.Run("redirects matching host to HTTPS preserving path and query", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://shaper.example.com/view/dash-1?foo=bar", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusMovedPermanently, rec.Code)
		assert.Equal(t, "https://shaper.example.com/view/dash-1?foo=bar", rec.Header().Get("Location"))
	})

	t.Run("rejects mismatched Host header to prevent open redirect", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://attacker.com/phish", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusMisdirectedRequest, rec.Code)
		assert.Empty(t, rec.Header().Get("Location"))
	})

	t.Run("sanitizes protocol-relative request URI", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://shaper.example.com//attacker.com/phish", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusMovedPermanently, rec.Code)
		assert.Equal(t, "https://shaper.example.com/", rec.Header().Get("Location"))
	})
}
