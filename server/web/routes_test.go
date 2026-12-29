// SPDX-License-Identifier: MPL-2.0

package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"shaper/server/core"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/time/rate"
	_ "modernc.org/sqlite"
)

func TestLoginRateLimiter_AllowsUpToBurst(t *testing.T) {
	e := echo.New()
	limiter := LoginRateLimiter()

	e.POST("/api/login", func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	}, limiter)

	for i := 1; i <= 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/login", nil)
		req.RemoteAddr = "192.168.1.100:12345"
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code, "request %d should succeed", i)
	}
}

func TestLoginAccountRateLimiterStore(t *testing.T) {
	store := LoginAccountRateLimiterStore()
	require.NotNil(t, store)

	// Burst is 5 per account
	for i := 1; i <= 5; i++ {
		allowed, err := store.Allow("192.168.1.1:alice@example.com")
		assert.NoError(t, err)
		assert.True(t, allowed, "request %d should be allowed", i)
	}

	// 6th request for same account should be denied
	allowed, err := store.Allow("192.168.1.1:alice@example.com")
	assert.NoError(t, err)
	assert.False(t, allowed, "6th request should be denied")

	// Different account from same IP should be allowed
	allowed, err = store.Allow("192.168.1.1:bob@example.com")
	assert.NoError(t, err)
	assert.True(t, allowed, "different account on same IP should be allowed")
}

func TestLoginRateLimiter_BlocksExcessRequests(t *testing.T) {
	e := echo.New()
	limiter := LoginRateLimiter()

	e.POST("/api/login", func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	}, limiter)

	// Consume the 30 allowed burst requests
	for i := 1; i <= 30; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/login", nil)
		req.RemoteAddr = "192.168.1.101:12345"
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	}

	// 31st request should be rejected with 429 Too Many Requests
	req := httptest.NewRequest(http.MethodPost, "/api/login", nil)
	req.RemoteAddr = "192.168.1.101:12345"
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "60", rec.Header().Get("Retry-After"))

	var res map[string]string
	err := json.Unmarshal(rec.Body.Bytes(), &res)
	assert.NoError(t, err)
	assert.Equal(t, "Too many login attempts, please try again later", res["error"])
}

func TestLoginRateLimiter_IndependentIPs(t *testing.T) {
	e := echo.New()
	limiter := LoginRateLimiter()

	e.POST("/api/login", func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	}, limiter)

	// Exhaust IP 1 with 30 requests
	for i := 1; i <= 30; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/login", nil)
		req.RemoteAddr = "10.0.0.1:12345"
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	}

	// IP 1 is blocked on 31st attempt
	req1 := httptest.NewRequest(http.MethodPost, "/api/login", nil)
	req1.RemoteAddr = "10.0.0.1:12345"
	rec1 := httptest.NewRecorder()
	e.ServeHTTP(rec1, req1)
	assert.Equal(t, http.StatusTooManyRequests, rec1.Code)

	// IP 2 is not affected and succeeds
	req2 := httptest.NewRequest(http.MethodPost, "/api/login", nil)
	req2.RemoteAddr = "10.0.0.2:12345"
	rec2 := httptest.NewRecorder()
	e.ServeHTTP(rec2, req2)
	assert.Equal(t, http.StatusOK, rec2.Code)
}

func TestLoginRateLimiterWithConfig_CustomLimits(t *testing.T) {
	e := echo.New()
	// Custom limiter with burst of 2
	limiter := LoginRateLimiterWithConfig(rate.Limit(1.0/60.0), 2, time.Minute)

	e.POST("/api/login", func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	}, limiter)

	// 2 requests allowed
	for i := 1; i <= 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/login", nil)
		req.RemoteAddr = "172.16.0.1:12345"
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	}

	// 3rd request rejected
	req := httptest.NewRequest(http.MethodPost, "/api/login", nil)
	req.RemoteAddr = "172.16.0.1:12345"
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
}

func TestRoutes_LoginRateLimiterIntegration(t *testing.T) {
	db, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE users (
			id TEXT PRIMARY KEY,
			email TEXT NOT NULL,
			password_hash TEXT NOT NULL,
			deleted_at DATETIME
		);
		INSERT INTO users (id, email, password_hash)
		VALUES ('user-alice', 'alice@example.com', '$2a$10$abcdefghijklmnopqrstuvwxyz012345678901234567890123456789');
		INSERT INTO users (id, email, password_hash)
		VALUES ('user-bob', 'bob@example.com', '$2a$10$abcdefghijklmnopqrstuvwxyz012345678901234567890123456789');
	`)
	require.NoError(t, err)

	e := echo.New()
	app := &core.App{
		LoginRequired: true,
		NoTasks:       true,
		JWTSecret:     []byte("test-secret-key-32-bytes-long!"),
		JWTExp:        time.Hour,
		Sqlite:        db,
	}

	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")},
	}

	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	// Send 5 invalid login attempts for alice@example.com from IP 192.168.2.1
	for i := 1; i <= 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"email":"alice@example.com","password":"wrong"}`))
		req.RemoteAddr = "192.168.2.1:12345"
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		// Should reach handler and return 401 (invalid credentials), NOT 429
		assert.Equal(t, http.StatusUnauthorized, rec.Code, "request %d should return 401", i)
	}

	// 6th attempt for alice@example.com from same IP should be rate limited with 429
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"email":"alice@example.com","password":"wrong"}`))
	req.RemoteAddr = "192.168.2.1:12345"
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	var res map[string]string
	err = json.Unmarshal(rec.Body.Bytes(), &res)
	assert.NoError(t, err)
	assert.Equal(t, "Too many login attempts, please try again later", res["error"])

	// Colleagues on the same company IP (bob@example.com) should NOT be blocked
	reqBob := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"email":"bob@example.com","password":"wrong"}`))
	reqBob.RemoteAddr = "192.168.2.1:12345"
	reqBob.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recBob := httptest.NewRecorder()
	e.ServeHTTP(recBob, reqBob)
	assert.Equal(t, http.StatusUnauthorized, recBob.Code, "different user on same IP should not be rate limited")

	// Alice trying from a different IP should NOT be blocked
	reqAliceOtherIP := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"email":"alice@example.com","password":"wrong"}`))
	reqAliceOtherIP.RemoteAddr = "192.168.2.2:12345"
	reqAliceOtherIP.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recAliceOtherIP := httptest.NewRecorder()
	e.ServeHTTP(recAliceOtherIP, reqAliceOtherIP)
	assert.Equal(t, http.StatusUnauthorized, recAliceOtherIP.Code, "same user on different IP should not be rate limited")
}

func TestPublicAuthRateLimiter(t *testing.T) {
	e := echo.New()
	limiter := PublicAuthRateLimiter()

	e.POST("/api/auth/public", func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	}, limiter)

	// Burst is 25
	for i := 1; i <= 25; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/public", nil)
		req.RemoteAddr = "192.168.3.1:12345"
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code, "request %d should succeed", i)
	}

	// 26th request rejected
	req := httptest.NewRequest(http.MethodPost, "/api/auth/public", nil)
	req.RemoteAddr = "192.168.3.1:12345"
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "60", rec.Header().Get("Retry-After"))
	var res map[string]string
	err := json.Unmarshal(rec.Body.Bytes(), &res)
	assert.NoError(t, err)
	assert.Equal(t, "Too many requests, please try again later", res["error"])
}

func TestPublicAuthRateLimiterStore(t *testing.T) {
	store := PublicAuthRateLimiterStore()
	require.NotNil(t, store)

	// Burst is 25
	for i := 1; i <= 25; i++ {
		allowed, err := store.Allow("192.168.10.1")
		assert.NoError(t, err)
		assert.True(t, allowed, "request %d should be allowed", i)
	}

	// 26th request should be denied
	allowed, err := store.Allow("192.168.10.1")
	assert.NoError(t, err)
	assert.False(t, allowed, "26th request should be denied")
}

func TestInviteRateLimiter_SharedAcrossEndpoints(t *testing.T) {
	e := echo.New()
	limiter := InviteRateLimiter()

	e.GET("/api/invites/:code", func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	}, limiter)
	e.POST("/api/invites/:code/claim", func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	}, limiter)

	// Send 10 GET requests and 5 POST requests (total 15 = burst for testcode)
	for i := 1; i <= 10; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/invites/testcode", nil)
		req.RemoteAddr = "192.168.4.1:12345"
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	}
	for i := 1; i <= 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/invites/testcode/claim", nil)
		req.RemoteAddr = "192.168.4.1:12345"
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	}

	// 16th request for testcode should be blocked by rate limit
	req := httptest.NewRequest(http.MethodGet, "/api/invites/testcode", nil)
	req.RemoteAddr = "192.168.4.1:12345"
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "60", rec.Header().Get("Retry-After"))
	var res map[string]string
	err := json.Unmarshal(rec.Body.Bytes(), &res)
	assert.NoError(t, err)
	assert.Equal(t, "Too many invite requests, please try again later", res["error"])

	// Another invite code from same IP should NOT be blocked
	reqOther := httptest.NewRequest(http.MethodGet, "/api/invites/othercode", nil)
	reqOther.RemoteAddr = "192.168.4.1:12345"
	recOther := httptest.NewRecorder()
	e.ServeHTTP(recOther, reqOther)
	assert.Equal(t, http.StatusOK, recOther.Code)
}

func TestDownloadRateLimiter(t *testing.T) {
	e := echo.New()
	limiter := DownloadRateLimiter()

	e.GET("/api/download/:key/:filename", func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	}, limiter)

	// Burst is 10 for unauthenticated requests
	for i := 1; i <= 10; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/download/sample-key/report.pdf", nil)
		req.RemoteAddr = "192.168.5.1:12345"
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	}

	// 11th request rejected
	req := httptest.NewRequest(http.MethodGet, "/api/download/sample-key/report.pdf", nil)
	req.RemoteAddr = "192.168.5.1:12345"
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "60", rec.Header().Get("Retry-After"))
	var res map[string]string
	err := json.Unmarshal(rec.Body.Bytes(), &res)
	assert.NoError(t, err)
	assert.Equal(t, "Too many download requests, please try again later", res["error"])
}

func TestDownloadRateLimiter_AuthenticatedActorsSeparateBuckets(t *testing.T) {
	e := echo.New()
	limiter := DownloadRateLimiter()

	e.GET("/api/test-download", func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	}, limiter)

	// Exhaust actor1 on IP 192.168.5.2 (10 requests)
	for i := 1; i <= 10; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/test-download", nil)
		req.RemoteAddr = "192.168.5.2:12345"
		ctx := core.ContextWithActor(req.Context(), &core.Actor{Type: core.ActorUser, ID: "user-1"})
		req = req.WithContext(ctx)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	}

	// 11th request for actor1 is blocked
	req1 := httptest.NewRequest(http.MethodGet, "/api/test-download", nil)
	req1.RemoteAddr = "192.168.5.2:12345"
	req1 = req1.WithContext(core.ContextWithActor(req1.Context(), &core.Actor{Type: core.ActorUser, ID: "user-1"}))
	rec1 := httptest.NewRecorder()
	e.ServeHTTP(rec1, req1)
	assert.Equal(t, http.StatusTooManyRequests, rec1.Code)

	// actor2 from the SAME IP is NOT blocked
	req2 := httptest.NewRequest(http.MethodGet, "/api/test-download", nil)
	req2.RemoteAddr = "192.168.5.2:12345"
	req2 = req2.WithContext(core.ContextWithActor(req2.Context(), &core.Actor{Type: core.ActorUser, ID: "user-2"}))
	rec2 := httptest.NewRecorder()
	e.ServeHTTP(rec2, req2)
	assert.Equal(t, http.StatusOK, rec2.Code, "different actor on same IP should not be blocked")
}

func TestRoutes_PublicAuthRateLimiterIntegration(t *testing.T) {
	db, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE apps (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			content TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			created_by TEXT,
			updated_by TEXT,
			visibility TEXT,
			share_updated_at DATETIME,
			type TEXT NOT NULL,
			password_hash TEXT,
			folder_id TEXT
		);
		INSERT INTO apps (id, name, content, created_at, updated_at, visibility, type)
		VALUES ('public-dash', 'Public Dashboard', '{}', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 'public', 'dashboard');

		INSERT INTO apps (id, name, content, created_at, updated_at, visibility, type, password_hash)
		VALUES ('protected-dash', 'Protected Dashboard', '{}', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 'password-protected', 'dashboard', '$2a$10$abcdefghijklmnopqrstuvwxyz012345678901234567890123456789');

		INSERT INTO apps (id, name, content, created_at, updated_at, visibility, type, password_hash)
		VALUES ('protected-dash-2', 'Protected Dashboard 2', '{}', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 'password-protected', 'dashboard', '$2a$10$abcdefghijklmnopqrstuvwxyz012345678901234567890123456789');
	`)
	require.NoError(t, err)

	e := echo.New()
	app := &core.App{
		LoginRequired: true,
		NoTasks:       true,
		JWTSecret:     []byte("test-secret-key-32-bytes-long!"),
		JWTExp:        time.Hour,
		Sqlite:        db,
	}

	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")},
	}

	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	// 1. Completely public dashboard: should NOT be rate limited even with 30 requests (e.g. documentation embeds)
	for i := 1; i <= 30; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/public", strings.NewReader(`{"dashboardId":"public-dash"}`))
		req.RemoteAddr = "192.168.6.1:12345"
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code, "public dashboard request %d should succeed with 200", i)
	}

	// 2. Password-protected dashboard: burst is 25 for password attempts
	for i := 1; i <= 25; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/public", strings.NewReader(`{"dashboardId":"protected-dash","password":"wrong-password"}`))
		req.RemoteAddr = "192.168.6.1:12345"
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, "password request %d should return 401 Unauthorized", i)
	}

	// 26th attempt on password-protected dashboard should return 429
	req := httptest.NewRequest(http.MethodPost, "/api/auth/public", strings.NewReader(`{"dashboardId":"protected-dash","password":"wrong-password"}`))
	req.RemoteAddr = "192.168.6.1:12345"
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "60", rec.Header().Get("Retry-After"))
	var res map[string]string
	err = json.Unmarshal(rec.Body.Bytes(), &res)
	assert.NoError(t, err)
	assert.Equal(t, "Too many requests, please try again later", res["error"])

	// Another password-protected dashboard from the same IP should NOT be blocked
	req2 := httptest.NewRequest(http.MethodPost, "/api/auth/public", strings.NewReader(`{"dashboardId":"protected-dash-2","password":"wrong-password"}`))
	req2.RemoteAddr = "192.168.6.1:12345"
	req2.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec2 := httptest.NewRecorder()
	e.ServeHTTP(rec2, req2)
	assert.Equal(t, http.StatusUnauthorized, rec2.Code, "different protected dashboard on same IP should not be blocked")
}

type mockKV struct {
	jetstream.KeyValue
}

func (m *mockKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	return nil, jetstream.ErrKeyNotFound
}

func TestRoutes_InviteRateLimiterIntegration(t *testing.T) {
	e := echo.New()
	app := &core.App{
		LoginRequired: true,
		NoTasks:       true,
		JWTSecret:     []byte("test-secret-key-32-bytes-long!"),
		JWTExp:        time.Hour,
	}

	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")},
	}

	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	// Burst is 15 for invite routes. Send 15 POST requests with invalid body to consume bucket
	for i := 1; i <= 15; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/invites/dummycode/claim", strings.NewReader("not-json"))
		req.RemoteAddr = "192.168.8.1:12345"
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "request %d should return 400", i)
	}

	// 16th attempt (sent to GET endpoint) should be blocked with 429 because the limiter is shared for dummycode!
	req := httptest.NewRequest(http.MethodGet, "/api/invites/dummycode", nil)
	req.RemoteAddr = "192.168.8.1:12345"
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	var res map[string]string
	err := json.Unmarshal(rec.Body.Bytes(), &res)
	assert.NoError(t, err)
	assert.Equal(t, "Too many invite requests, please try again later", res["error"])

	// Another invite code from the same IP should NOT be blocked
	reqOther := httptest.NewRequest(http.MethodPost, "/api/invites/othercode/claim", strings.NewReader("not-json"))
	reqOther.RemoteAddr = "192.168.8.1:12345"
	reqOther.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recOther := httptest.NewRecorder()
	e.ServeHTTP(recOther, reqOther)
	assert.Equal(t, http.StatusBadRequest, recOther.Code)
}

func TestRoutes_DownloadRateLimiterIntegration(t *testing.T) {
	e := echo.New()
	app := &core.App{
		LoginRequired: true,
		NoTasks:       true,
		JWTSecret:     []byte("test-secret-key-32-bytes-long!"),
		JWTExp:        time.Hour,
		DownloadsKv:   &mockKV{},
	}

	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")},
	}

	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	// Send 10 requests to /api/download/:key/:filename (burst = 10)
	for i := 1; i <= 10; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/download/dummy-key/test.pdf", nil)
		req.RemoteAddr = "192.168.7.1:12345"
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		// Reaches handler and returns 404 (key not found), but NOT 429
		assert.Equal(t, http.StatusNotFound, rec.Code, "request %d should return 404", i)
	}

	// 11th attempt should return 429
	req := httptest.NewRequest(http.MethodGet, "/api/download/dummy-key/test.pdf", nil)
	req.RemoteAddr = "192.168.7.1:12345"
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	var res map[string]string
	err := json.Unmarshal(rec.Body.Bytes(), &res)
	assert.NoError(t, err)
	assert.Equal(t, "Too many download requests, please try again later", res["error"])
}

func TestRoutes_DeployDashboardIDRestriction(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	_, err = sdb.Exec(`
		INSERT INTO users (id, email, name, password_hash, created_at, updated_at)
		VALUES ('user-123', 'user123@example.com', 'User 123', 'test-password-hash', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
		INSERT INTO sessions (id, user_id, hash, salt, created_at)
		VALUES ('session-123', 'user-123', 'hash123', 'salt123', CURRENT_TIMESTAMP);
	`)
	require.NoError(t, err)

	e := echo.New()
	secret := []byte("test-secret-key-32-bytes-long!")
	app := &core.App{
		LoginRequired: true,
		NoTasks:       true,
		JWTSecret:     secret,
		JWTExp:        time.Hour,
		SessionExp:    30 * 24 * time.Hour,
		Sqlite:        sdb,
	}

	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")},
	}

	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	createJWT := func(claims jwt.MapClaims) string {
		if _, hasUser := claims["userId"]; hasUser {
			claims["sessionId"] = "session-123"
			claims["pwdRev"] = core.ComputePasswordRevision("test-password-hash")
		}
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		signed, err := token.SignedString(secret)
		require.NoError(t, err)
		return signed
	}

	t.Run("jwt with dashboardId is rejected with 401", func(t *testing.T) {
		tokenStr := createJWT(jwt.MapClaims{
			"userId":      "user-123",
			"dashboardId": "dash-456",
			"exp":         time.Now().Add(time.Hour).Unix(),
		})

		req := httptest.NewRequest(http.MethodPost, "/api/deploy", strings.NewReader(`{"apps":[]}`))
		req.Header.Set("Authorization", "Bearer "+tokenStr)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		var res map[string]string
		err := json.Unmarshal(rec.Body.Bytes(), &res)
		assert.NoError(t, err)
		assert.Equal(t, "Unauthorized", res["error"])
	})

	t.Run("jwt without dashboardId is not rejected with 401", func(t *testing.T) {
		tokenStr := createJWT(jwt.MapClaims{
			"userId": "user-123",
			"exp":    time.Now().Add(time.Hour).Unix(),
		})

		req := httptest.NewRequest(http.MethodPost, "/api/deploy", strings.NewReader(`{"apps":[]}`))
		req.Header.Set("Authorization", "Bearer "+tokenStr)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		var res map[string]string
		err := json.Unmarshal(rec.Body.Bytes(), &res)
		assert.NoError(t, err)
		assert.Equal(t, "apps array is required", res["error"])
	})
}

func TestRoutes_PublicActorRestrictions(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	ddb, err := sqlx.Open("duckdb", "")
	require.NoError(t, err)
	defer ddb.Close()

	_, err = sdb.Exec(`
		INSERT INTO apps (id, name, content, created_at, updated_at, visibility, type)
		VALUES ('test-dash-id', 'Test Dashboard', 'SELECT 1;', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 'public', 'dashboard');
		INSERT INTO users (id, email, name, password_hash, created_at, updated_at)
		VALUES ('user-123', 'user123@example.com', 'User 123', 'test-password-hash', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
		INSERT INTO sessions (id, user_id, hash, salt, created_at)
		VALUES ('session-123', 'user-123', 'hash123', 'salt123', CURRENT_TIMESTAMP);
	`)
	require.NoError(t, err)

	e := echo.New()
	secret := []byte("test-secret-key-32-bytes-long!")
	app := &core.App{
		LoginRequired: true,
		NoTasks:       false,
		JWTSecret:     secret,
		JWTExp:        time.Hour,
		SessionExp:    30 * 24 * time.Hour,
		Sqlite:        sdb,
		DuckDB:        ddb,
	}

	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")},
	}

	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	createJWT := func(claims jwt.MapClaims) string {
		if _, hasUser := claims["userId"]; hasUser {
			claims["sessionId"] = "session-123"
			claims["pwdRev"] = core.ComputePasswordRevision("test-password-hash")
		}
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		signed, err := token.SignedString(secret)
		require.NoError(t, err)
		return signed
	}

	dashInfo, err := core.GetDashboardInfo(app, context.Background(), "test-dash-id")
	require.NoError(t, err)

	publicToken := createJWT(jwt.MapClaims{
		"dashboardId": "test-dash-id",
		"public":      "public",
		"shareRev":    dashInfo.ShareRevision,
		"exp":         time.Now().Add(time.Hour).Unix(),
	})

	userToken := createJWT(jwt.MapClaims{
		"userId": "user-123",
		"exp":    time.Now().Add(time.Hour).Unix(),
	})

	t.Run("allowed route GET /dashboards/:id with public actor JWT", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/test-dash-id", nil)
		req.Header.Set("Authorization", "Bearer "+publicToken)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("allowed route GET /api/dashboards/:id/download/:filename with public actor JWT", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/test-dash-id/download/export.csv", nil)
		req.Header.Set("Authorization", "Bearer "+publicToken)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		// Must not be rejected with 401 Unauthorized by public actor route check
		assert.NotEqual(t, http.StatusUnauthorized, rec.Code)
	})

	forbiddenEndpoints := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"GET /api/dashboards/:id/info", http.MethodGet, "/api/dashboards/test-dash-id/info", ""},
		{"POST /api/dashboards/:id/query", http.MethodPost, "/api/dashboards/test-dash-id/query", `{"query":"SELECT 1"}`},
		{"POST /api/dashboards/:id/name", http.MethodPost, "/api/dashboards/test-dash-id/name", `{"name":"New Name"}`},
		{"POST /api/dashboards/:id/visibility", http.MethodPost, "/api/dashboards/test-dash-id/visibility", `{"visibility":"private"}`},
		{"POST /api/dashboards/:id/password", http.MethodPost, "/api/dashboards/test-dash-id/password", `{"password":"secret"}`},
		{"DELETE /api/dashboards/:id", http.MethodDelete, "/api/dashboards/test-dash-id", ""},
		{"GET /api/apps", http.MethodGet, "/api/apps", ""},
		{"POST /api/deploy", http.MethodPost, "/api/deploy", `{"apps":[]}`},
		{"POST /api/validate", http.MethodPost, "/api/validate", `{"apps":[]}`},
		{"GET /api/schema", http.MethodGet, "/api/schema", ""},
		{"POST /api/dashboards", http.MethodPost, "/api/dashboards", `{"name":"Test"}`},
		{"GET /api/users", http.MethodGet, "/api/users", ""},
		{"GET /api/version", http.MethodGet, "/api/version", ""},
		{"GET /api/keys", http.MethodGet, "/api/keys", ""},
		{"POST /api/folders", http.MethodPost, "/api/folders", `{"name":"Folder"}`},
		{"POST /api/admin/reset-jwt-secret", http.MethodPost, "/api/admin/reset-jwt-secret", ""},
	}

	for _, tc := range forbiddenEndpoints {
		t.Run("public actor JWT rejected on "+tc.name, func(t *testing.T) {
			var bodyReader *strings.Reader
			if tc.body != "" {
				bodyReader = strings.NewReader(tc.body)
			} else {
				bodyReader = strings.NewReader("")
			}
			req := httptest.NewRequest(tc.method, tc.path, bodyReader)
			req.Header.Set("Authorization", "Bearer "+publicToken)
			if tc.body != "" {
				req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusUnauthorized, rec.Code)
			var res map[string]string
			err := json.Unmarshal(rec.Body.Bytes(), &res)
			assert.NoError(t, err)
			assert.Equal(t, "Unauthorized", res["error"])
		})
	}

	dashboardScopedUserToken := createJWT(jwt.MapClaims{
		"userId":      "user-123",
		"dashboardId": "test-dash-id",
		"exp":         time.Now().Add(time.Hour).Unix(),
	})

	t.Run("dashboard-scoped user JWT rejected on forbidden routes", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/apps", nil)
		req.Header.Set("Authorization", "Bearer "+dashboardScopedUserToken)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		var res map[string]string
		err := json.Unmarshal(rec.Body.Bytes(), &res)
		assert.NoError(t, err)
		assert.Equal(t, "Unauthorized", res["error"])
	})

	t.Run("dashboard-scoped user JWT allowed on GET /dashboards/:id", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/test-dash-id", nil)
		req.Header.Set("Authorization", "Bearer "+dashboardScopedUserToken)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("regular user JWT is allowed on general routes", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
		req.Header.Set("Authorization", "Bearer "+userToken)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
	})
}

func TestSetActor_InvalidOrMissingJWT(t *testing.T) {
	app := &core.App{
		LoginRequired: true,
	}

	nextCalled := false
	dummyNext := func(c echo.Context) error {
		nextCalled = true
		return c.NoContent(http.StatusOK)
	}

	t.Run("missing user in context returns 401", func(t *testing.T) {
		nextCalled = false
		e := echo.New()
		req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := SetActor(app)(dummyNext)(c)
		assert.NoError(t, err)
		assert.False(t, nextCalled)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		var res map[string]string
		err = json.Unmarshal(rec.Body.Bytes(), &res)
		assert.NoError(t, err)
		assert.Equal(t, "Unauthorized", res["error"])
	})

	t.Run("user is not *jwt.Token returns 401", func(t *testing.T) {
		nextCalled = false
		e := echo.New()
		req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.Set("user", "not-a-token")

		err := SetActor(app)(dummyNext)(c)
		assert.NoError(t, err)
		assert.False(t, nextCalled)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		var res map[string]string
		err = json.Unmarshal(rec.Body.Bytes(), &res)
		assert.NoError(t, err)
		assert.Equal(t, "Unauthorized", res["error"])
	})

	t.Run("token with no actor claims returns 401", func(t *testing.T) {
		nextCalled = false
		e := echo.New()
		req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		token := &jwt.Token{
			Claims: jwt.MapClaims{"foo": "bar"},
		}
		c.Set("user", token)

		err := SetActor(app)(dummyNext)(c)
		assert.NoError(t, err)
		assert.False(t, nextCalled)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		var res map[string]string
		err = json.Unmarshal(rec.Body.Bytes(), &res)
		assert.NoError(t, err)
		assert.Equal(t, "Unauthorized", res["error"])
	})
}

func TestRoutes_NoAPIKeys(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	// Insert a valid API key into SQLite
	apiKeyID := "testkeyid123"
	apiKeyToken := "shaperkey." + apiKeyID + ".testsuffix1234567890123456789012"
	salt := "testsalt123456789012345678901234"
	// Compute HMAC-SHA256 matching core.ValidateAPIKey
	ok, err := core.ValidateAPIKey(sdb, context.Background(), apiKeyToken)
	require.NoError(t, err)
	require.False(t, ok)

	// Insert key using core.HandleCreateAPIKey
	payloadBytes, err := json.Marshal(core.CreateAPIKeyPayload{
		ID:          apiKeyID,
		Timestamp:   time.Now(),
		Name:        "Test Key",
		Hash:        "560f0c2fb9ab780f657996401d9e4d3cf73475c8dc5c5d87d5fd52882f9cf277",
		Salt:        salt,
		Permissions: core.AllPermissions,
		CreatedBy:   "user:user-123",
	})
	require.NoError(t, err)
	require.True(t, core.HandleCreateAPIKey(&core.App{Sqlite: sdb}, payloadBytes))

	secret := []byte("test-secret-key-32-bytes-long!")
	app := &core.App{
		LoginRequired: true,
		NoTasks:       true,
		NoAPIKeys:     true,
		JWTSecret:     secret,
		JWTExp:        time.Hour,
		Sqlite:        sdb,
	}

	e := echo.New()
	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")},
	}
	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	createJWT := func(claims jwt.MapClaims) string {
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		signed, err := token.SignedString(secret)
		require.NoError(t, err)
		return signed
	}

	apiKeyJWT := createJWT(jwt.MapClaims{
		"apiKeyId": apiKeyID,
		"exp":      time.Now().Add(time.Hour).Unix(),
	})

	t.Run("system config reports apiKeysEnabled false", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/system/config", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		var res map[string]any
		err := json.Unmarshal(rec.Body.Bytes(), &res)
		require.NoError(t, err)
		assert.Equal(t, false, res["apiKeysEnabled"])
	})

	t.Run("key management and API-key-only endpoints are not registered", func(t *testing.T) {
		registeredPaths := make(map[string]bool)
		for _, r := range e.Routes() {
			registeredPaths[r.Method+" "+r.Path] = true
		}
		disabledRoutes := []string{
			http.MethodGet + " /api/keys",
			http.MethodPost + " /api/keys",
			http.MethodPost + " /api/keys/:id/permissions",
			http.MethodDelete + " /api/keys/:id",
			http.MethodGet + " /metrics",
			http.MethodPost + " /api/data/:table_name",
			http.MethodPost + " /api/sql",
			http.MethodPost + " /api/download/:filename",
		}
		for _, route := range disabledRoutes {
			assert.False(t, registeredPaths[route], "route %s should not be registered when NoAPIKeys is true", route)
		}
	})

	t.Run("token exchange with API key is rejected with 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{"token":"`+apiKeyToken+`"}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("token refresh with API key JWT is rejected with 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+apiKeyJWT)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("API key JWT is rejected by SetActor with 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/apps", nil)
		req.Header.Set("Authorization", "Bearer "+apiKeyJWT)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("direct API key token is rejected on API routes", func(t *testing.T) {
		for _, path := range []string{"/api/apps", "/api/schema"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+apiKeyToken)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusUnauthorized, rec.Code, "GET %s with API key should be 401", path)
		}
	})

	t.Run("direct API key token is rejected even when LoginRequired is false", func(t *testing.T) {
		noAuthApp := *app
		noAuthApp.LoginRequired = false
		eNoAuth := echo.New()
		routes(eNoAuth, &noAuthApp, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

		for _, path := range []string{"/api/apps", "/api/schema"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+apiKeyToken)
			rec := httptest.NewRecorder()
			eNoAuth.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusUnauthorized, rec.Code, "GET %s with API key should be 401 when LoginRequired is false", path)
		}
	})
}

func TestRoutes_NoIngest(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	app := &core.App{
		LoginRequired: false,
		NoTasks:       true,
		NoIngest:      true,
		JWTSecret:     []byte("test-secret-key-32-bytes-long!"),
		JWTExp:        time.Hour,
		Sqlite:        sdb,
	}

	e := echo.New()
	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")},
	}
	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	t.Run("system config reports ingestEnabled false", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/system/config", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		var res map[string]any
		err := json.Unmarshal(rec.Body.Bytes(), &res)
		require.NoError(t, err)
		assert.Equal(t, false, res["ingestEnabled"])
	})

	t.Run("POST /api/data/:table_name route is not registered", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/data/events", strings.NewReader(`{"foo":"bar"}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.NotEqual(t, http.StatusAccepted, rec.Code)
		assert.NotEqual(t, http.StatusOK, rec.Code)
	})
}

func TestRoutes_NoCustomSQL(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	app := &core.App{
		LoginRequired: false,
		NoTasks:       false,
		NoCustomSQL:   true,
		JWTSecret:     []byte("test-secret-key-32-bytes-long!"),
		JWTExp:        time.Hour,
		Sqlite:        sdb,
	}

	e := echo.New()
	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")},
	}
	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	t.Run("system config reports customSqlEnabled false and editEnabled false", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/system/config", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		var res map[string]any
		err := json.Unmarshal(rec.Body.Bytes(), &res)
		require.NoError(t, err)
		assert.Equal(t, false, res["customSqlEnabled"])
		assert.Equal(t, false, res["editEnabled"])
	})

	t.Run("custom SQL routes return 403", func(t *testing.T) {
		cases := []struct {
			name string
			path string
			body string
		}{
			{"validate", "/api/validate", `{"type":"dashboard","sql":"SELECT 1"}`},
			{"sql", "/api/sql", `{"sql":"SELECT 1"}`},
			{"download sql", "/api/download/out.csv", `{"sql":"SELECT 1"}`},
			{"temporary dashboard", "/api/dashboards", `{"content":"SELECT 1","temporary":true}`},
			{"temporary dashboard query", "/api/dashboards/shaper-tmp.test/query", `{"content":"SELECT 2"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
				req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)

				assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
				assert.Contains(t, rec.Body.String(), "Custom SQL is disabled")
			})
		}
	})

	t.Run("POST /api/deploy without API key returns 403 in no-auth mode", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/deploy", strings.NewReader(`{"apps":[{"operation":"create","type":"dashboard","data":{"name":"D","path":"/","content":"SELECT 1;"}}]}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("GET /api/public/shaper-tmp.*/status returns 404", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/public/shaper-tmp.test/status", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})
}

func TestRoutes_SetupRejectedWhenAdminEmailSet(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	app := &core.App{
		LoginRequired: true,
		AdminEmail:    "admin@example.com",
		AdminPassword: "secret",
		NoTasks:       true,
		JWTSecret:     []byte("test-secret-key-32-bytes-long!"),
		JWTExp:        time.Hour,
		Sqlite:        sdb,
	}

	e := echo.New()
	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")},
	}
	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	req := httptest.NewRequest(http.MethodPost, "/api/auth/setup", strings.NewReader(`{"email":"attacker@example.com","password":"pass","name":"Attacker"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusConflict, rec.Code)
	var res map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
	assert.Equal(t, "User setup already completed", res["error"])
}

type memKVEntry struct {
	value []byte
}

func (e *memKVEntry) Bucket() string                  { return "" }
func (e *memKVEntry) Key() string                     { return "" }
func (e *memKVEntry) Value() []byte                   { return e.value }
func (e *memKVEntry) Revision() uint64                { return 0 }
func (e *memKVEntry) Created() time.Time              { return time.Now() }
func (e *memKVEntry) Delta() uint64                   { return 0 }
func (e *memKVEntry) Operation() jetstream.KeyValueOp { return jetstream.KeyValuePut }

type memKV struct {
	jetstream.KeyValue
	data map[string][]byte
}

func (m *memKV) Put(ctx context.Context, key string, value []byte) (uint64, error) {
	if m.data == nil {
		m.data = make(map[string][]byte)
	}
	m.data[key] = value
	return 0, nil
}

func (m *memKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if v, ok := m.data[key]; ok {
		return &memKVEntry{value: v}, nil
	}
	return nil, jetstream.ErrKeyNotFound
}

func TestRoutes_StateAwareTokenRevocation(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	ddb, err := sqlx.Open("duckdb", "")
	require.NoError(t, err)
	defer ddb.Close()

	downloadsKV := &memKV{data: make(map[string][]byte)}
	secret := []byte("test-secret-key-32-bytes-long!")
	app := &core.App{
		LoginRequired: true,
		NoTasks:       true,
		JWTSecret:     secret,
		JWTExp:        15 * time.Minute,
		SessionExp:    30 * 24 * time.Hour,
		Sqlite:        sdb,
		DuckDB:        ddb,
		DownloadsKv:   downloadsKV,
		Logger:        slog.Default(),
	}

	e := echo.New()
	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")},
	}
	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	_, err = sdb.Exec(`
		INSERT INTO apps (id, name, content, created_at, updated_at, visibility, type)
		VALUES ('share-dash', 'Share Dashboard', 'SELECT ''SECRET_MARKER'' as marker;', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 'public', 'dashboard');
	`)
	require.NoError(t, err)

	mintPublicJWT := func(password string) (int, string) {
		body := map[string]string{"dashboardId": "share-dash"}
		if password != "" {
			body["password"] = password
		}
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/public", strings.NewReader(string(b)))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			return rec.Code, ""
		}
		var res struct {
			JWT string `json:"jwt"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		return rec.Code, res.JWT
	}

	setVisibility := func(visibility string) {
		payload, err := json.Marshal(core.UpdateDashboardVisibilityPayload{
			ID:         "share-dash",
			TimeStamp:  time.Now().UTC(),
			Visibility: visibility,
			UpdatedBy:  "user:owner",
		})
		require.NoError(t, err)
		require.True(t, core.HandleUpdateDashboardVisibility(app, payload))
	}

	setPassword := func(password string) {
		hashBytes, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
		require.NoError(t, err)
		payload, err := json.Marshal(core.UpdateDashboardPasswordPayload{
			ID:           "share-dash",
			TimeStamp:    time.Now().UTC(),
			PasswordHash: string(hashBytes),
			UpdatedBy:    "user:owner",
		})
		require.NoError(t, err)
		require.True(t, core.HandleUpdateDashboardPassword(app, payload))
	}

	t.Run("public share token is immediately revoked on unpublish and stays revoked on republish", func(t *testing.T) {
		code, pubJWT := mintPublicJWT("")
		require.Equal(t, http.StatusOK, code)
		require.NotEmpty(t, pubJWT)

		// Works while public
		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/share-dash", nil)
		req.Header.Set("Authorization", "Bearer "+pubJWT)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), "SECRET_MARKER")

		// Request a download URL while public
		reqDlUrl := httptest.NewRequest(http.MethodGet, "/api/dashboards/share-dash/download/export.csv?query_id=0&mode=url", nil)
		reqDlUrl.Header.Set("Authorization", "Bearer "+pubJWT)
		recDlUrl := httptest.NewRecorder()
		e.ServeHTTP(recDlUrl, reqDlUrl)
		require.Equal(t, http.StatusOK, recDlUrl.Code)
		var dlRes struct {
			URL string `json:"url"`
		}
		require.NoError(t, json.Unmarshal(recDlUrl.Body.Bytes(), &dlRes))
		require.NotEmpty(t, dlRes.URL)

		// Unpublish (set to private)
		setVisibility("private")

		// Old public JWT is rejected on GET /api/dashboards/:id
		req = httptest.NewRequest(http.MethodGet, "/api/dashboards/share-dash", nil)
		req.Header.Set("Authorization", "Bearer "+pubJWT)
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)

		// Old public JWT is rejected on GET /api/dashboards/:id/download/:filename
		reqDl := httptest.NewRequest(http.MethodGet, "/api/dashboards/share-dash/download/export.csv?query_id=0", nil)
		reqDl.Header.Set("Authorization", "Bearer "+pubJWT)
		recDl := httptest.NewRecorder()
		e.ServeHTTP(recDl, reqDl)
		assert.Equal(t, http.StatusUnauthorized, recDl.Code)

		// Previously minted one-time download URL (streamFile) is also rejected
		reqStream := httptest.NewRequest(http.MethodGet, dlRes.URL, nil)
		recStream := httptest.NewRecorder()
		e.ServeHTTP(recStream, reqStream)
		assert.Equal(t, http.StatusUnauthorized, recStream.Code)

		// Republishing to public generates a new share revision; old token remains invalid
		time.Sleep(2 * time.Millisecond)
		setVisibility("public")
		req = httptest.NewRequest(http.MethodGet, "/api/dashboards/share-dash", nil)
		req.Header.Set("Authorization", "Bearer "+pubJWT)
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("password-protected share token is immediately revoked on password rotation or visibility change", func(t *testing.T) {
		setPassword("PasswordA")
		setVisibility("password-protected")

		code, pwJWT := mintPublicJWT("PasswordA")
		require.Equal(t, http.StatusOK, code)
		require.NotEmpty(t, pwJWT)

		// Works with PasswordA token
		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/share-dash", nil)
		req.Header.Set("Authorization", "Bearer "+pwJWT)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		// Rotate password to PasswordB
		time.Sleep(2 * time.Millisecond)
		setPassword("PasswordB")

		// Token minted with PasswordA is immediately rejected on render and download
		req = httptest.NewRequest(http.MethodGet, "/api/dashboards/share-dash", nil)
		req.Header.Set("Authorization", "Bearer "+pwJWT)
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)

		reqDl := httptest.NewRequest(http.MethodGet, "/api/dashboards/share-dash/download/export.csv?query_id=0", nil)
		reqDl.Header.Set("Authorization", "Bearer "+pwJWT)
		recDl := httptest.NewRecorder()
		e.ServeHTTP(recDl, reqDl)
		assert.Equal(t, http.StatusUnauthorized, recDl.Code)

		// Minting with PasswordA fails, minting with PasswordB succeeds
		codeA, _ := mintPublicJWT("PasswordA")
		assert.Equal(t, http.StatusUnauthorized, codeA)
		codeB, pwJWTB := mintPublicJWT("PasswordB")
		require.Equal(t, http.StatusOK, codeB)

		// Changing visibility to private revokes PasswordB token
		time.Sleep(2 * time.Millisecond)
		setVisibility("private")
		req = httptest.NewRequest(http.MethodGet, "/api/dashboards/share-dash", nil)
		req.Header.Set("Authorization", "Bearer "+pwJWTB)
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("API key embed token works on private dashboards, disallows longLived, and is revoked when key is deleted or loses permission", func(t *testing.T) {
		setVisibility("private")

		apiKeyID := "embedkey99"
		apiKeyToken := "shaperkey." + apiKeyID + ".testsuffix1234567890123456789012"
		salt := "testsalt123456789012345678901234"
		mac := hmac.New(sha256.New, []byte(salt))
		mac.Write([]byte(apiKeyToken))
		keyHash := hex.EncodeToString(mac.Sum(nil))
		payloadBytes, err := json.Marshal(core.CreateAPIKeyPayload{
			ID:          apiKeyID,
			Timestamp:   time.Now().UTC(),
			Name:        "Embed Key",
			Hash:        keyHash,
			Salt:        salt,
			Permissions: []string{core.PermissionGenerateJWT},
			CreatedBy:   "user:owner",
		})
		require.NoError(t, err)
		require.True(t, core.HandleCreateAPIKey(app, payloadBytes))

		// Rejects longLived: true
		reqLL := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{"token":"`+apiKeyToken+`","dashboardId":"share-dash","longLived":true}`))
		reqLL.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recLL := httptest.NewRecorder()
		e.ServeHTTP(recLL, reqLL)
		assert.Equal(t, http.StatusBadRequest, recLL.Code)

		// Mints short-lived embed token
		reqMint := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{"token":"`+apiKeyToken+`","dashboardId":"share-dash"}`))
		reqMint.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recMint := httptest.NewRecorder()
		e.ServeHTTP(recMint, reqMint)
		require.Equal(t, http.StatusOK, recMint.Code)
		var mintRes struct {
			JWT string `json:"jwt"`
		}
		require.NoError(t, json.Unmarshal(recMint.Body.Bytes(), &mintRes))

		// Embed token works on private dashboard
		reqDash := httptest.NewRequest(http.MethodGet, "/api/dashboards/share-dash", nil)
		reqDash.Header.Set("Authorization", "Bearer "+mintRes.JWT)
		recDash := httptest.NewRecorder()
		e.ServeHTTP(recDash, reqDash)
		require.Equal(t, http.StatusOK, recDash.Code)

		// Removing jwt permission immediately revokes outstanding embed token
		permPayload, err := json.Marshal(core.UpdateAPIKeyPermissionsPayload{
			ID:          apiKeyID,
			Timestamp:   time.Now().UTC(),
			Permissions: []string{},
			UpdatedBy:   "user:owner",
		})
		require.NoError(t, err)
		require.True(t, core.HandleUpdateAPIKeyPermissions(app, permPayload))

		reqDash = httptest.NewRequest(http.MethodGet, "/api/dashboards/share-dash", nil)
		reqDash.Header.Set("Authorization", "Bearer "+mintRes.JWT)
		recDash = httptest.NewRecorder()
		e.ServeHTTP(recDash, reqDash)
		assert.Equal(t, http.StatusUnauthorized, recDash.Code)

		// Restoring permission re-allows, then deleting API key permanently revokes
		permPayloadRestore, _ := json.Marshal(core.UpdateAPIKeyPermissionsPayload{
			ID:          apiKeyID,
			Timestamp:   time.Now().UTC(),
			Permissions: []string{core.PermissionGenerateJWT},
			UpdatedBy:   "user:owner",
		})
		require.True(t, core.HandleUpdateAPIKeyPermissions(app, permPayloadRestore))

		delPayload, _ := json.Marshal(core.DeleteAPIKeyPayload{
			ID:        apiKeyID,
			TimeStamp: time.Now().UTC(),
		})
		require.True(t, core.HandleDeleteAPIKey(app, delPayload))

		reqDash = httptest.NewRequest(http.MethodGet, "/api/dashboards/share-dash", nil)
		reqDash.Header.Set("Authorization", "Bearer "+mintRes.JWT)
		recDash = httptest.NewRecorder()
		e.ServeHTTP(recDash, reqDash)
		assert.Equal(t, http.StatusUnauthorized, recDash.Code)
	})

	t.Run("user JWTs (short-lived and 30d long-lived) are immediately revoked on logout, password change, and user deletion", func(t *testing.T) {
		pwHashABytes, err := bcrypt.GenerateFromPassword([]byte("UserPassA"), bcrypt.MinCost)
		require.NoError(t, err)
		pwHashA := string(pwHashABytes)
		_, err = sdb.Exec(`
			INSERT INTO users (id, email, name, password_hash, created_at, updated_at)
			VALUES
				('user-admin', 'admin-rev@example.com', 'Admin User', ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP),
				('user-rev', 'rev@example.com', 'Rev User', ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
			INSERT INTO sessions (id, user_id, hash, salt, created_at)
			VALUES ('sess-rev-1', 'user-rev', 'hash1', 'salt1', CURRENT_TIMESTAMP);
		`, pwHashA, pwHashA)
		require.NoError(t, err)

		makeUserJWT := func(sessionID string, pwHash string, longLived bool) string {
			exp := time.Now().Add(15 * time.Minute).Unix()
			if longLived {
				exp = time.Now().Add(30 * 24 * time.Hour).Unix()
			}
			claims := jwt.MapClaims{
				"userId":    "user-rev",
				"sessionId": sessionID,
				"pwdRev":    core.ComputePasswordRevision(pwHash),
				"exp":       exp,
			}
			if longLived {
				claims["longLived"] = true
			}
			tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
			signed, err := tok.SignedString(secret)
			require.NoError(t, err)
			return signed
		}

		shortJWT := makeUserJWT("sess-rev-1", pwHashA, false)
		longJWT := makeUserJWT("sess-rev-1", pwHashA, true)

		// Both work before logout
		for _, tok := range []string{shortJWT, longJWT} {
			req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)
		}

		// Delete session (simulating logout)
		delSessPayload, _ := json.Marshal(core.DeleteSessionPayload{
			ID:        "sess-rev-1",
			Timestamp: time.Now().UTC(),
		})
		require.True(t, core.HandleDeleteSession(app, delSessPayload))

		// Both short-lived and 30d long-lived JWTs are immediately rejected on API routes and /api/auth/token
		for _, tok := range []string{shortJWT, longJWT} {
			req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code)

			reqRefresh := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{}`))
			reqRefresh.Header.Set("Authorization", "Bearer "+tok)
			reqRefresh.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			recRefresh := httptest.NewRecorder()
			e.ServeHTTP(recRefresh, reqRefresh)
			assert.Equal(t, http.StatusUnauthorized, recRefresh.Code)
		}

		// New session, then password change (preserving sess-rev-2 via ExcludeSessionID)
		_, err = sdb.Exec(`
			INSERT INTO sessions (id, user_id, hash, salt, created_at)
			VALUES ('sess-rev-2', 'user-rev', 'hash2', 'salt2', CURRENT_TIMESTAMP);
		`)
		require.NoError(t, err)
		jwtBeforePwChange := makeUserJWT("sess-rev-2", pwHashA, true)

		pwHashBBytes, err := bcrypt.GenerateFromPassword([]byte("UserPassB"), bcrypt.MinCost)
		require.NoError(t, err)
		pwHashB := string(pwHashBBytes)
		updPwPayload, _ := json.Marshal(core.UpdateUserPasswordPayload{
			UserID:           "user-rev",
			PasswordHash:     pwHashB,
			Timestamp:        time.Now().UTC(),
			UpdatedBy:        "user:user-rev",
			ExcludeSessionID: "sess-rev-2",
		})
		require.True(t, core.HandleUpdateUserPassword(app, updPwPayload))

		// Token with old pwdRev is immediately rejected
		req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
		req.Header.Set("Authorization", "Bearer "+jwtBeforePwChange)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)

		// Token with updated pwdRev works until user is deleted
		jwtAfterPwChange := makeUserJWT("sess-rev-2", pwHashB, true)
		req = httptest.NewRequest(http.MethodGet, "/api/version", nil)
		req.Header.Set("Authorization", "Bearer "+jwtAfterPwChange)
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		// Soft-delete user
		delUserPayload, _ := json.Marshal(core.DeleteUserPayload{
			ID:        "user-rev",
			Timestamp: time.Now().UTC(),
			DeletedBy: "user:admin",
		})
		require.True(t, core.HandleDeleteUser(app, delUserPayload))

		req = httptest.NewRequest(http.MethodGet, "/api/version", nil)
		req.Header.Set("Authorization", "Bearer "+jwtAfterPwChange)
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("cross-dashboard PDF download from public share propagates shareDashboardId and is revoked on unpublish", func(t *testing.T) {
		app.DuckDB = nil
		app.DuckDBDSN = ":memory:"
		now := time.Now().UTC()
		_, err := sdb.Exec(`
			INSERT INTO apps (id, name, content, created_at, updated_at, visibility, type)
			VALUES ('source-pdf-dash', 'Source PDF Dash', 'SELECT ''target-pdf-dash''::ID, ''Download PDF''::DOWNLOAD_PDF;', ?, ?, 'public', 'dashboard')
		`, now, now)
		require.NoError(t, err)
		_, err = sdb.Exec(`
			INSERT INTO apps (id, name, content, created_at, updated_at, visibility, type)
			VALUES ('target-pdf-dash', 'Target PDF Dash', 'SELECT 1;', ?, ?, 'private', 'dashboard')
		`, now, now)
		require.NoError(t, err)

		reqPub := httptest.NewRequest(http.MethodPost, "/api/auth/public", strings.NewReader(`{"dashboardId":"source-pdf-dash"}`))
		reqPub.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recPub := httptest.NewRecorder()
		e.ServeHTTP(recPub, reqPub)
		require.Equal(t, http.StatusOK, recPub.Code)
		var pubRes struct {
			JWT string `json:"jwt"`
		}
		require.NoError(t, json.Unmarshal(recPub.Body.Bytes(), &pubRes))

		reqDlUrl := httptest.NewRequest(http.MethodGet, "/api/dashboards/target-pdf-dash/download/report.pdf?mode=url", nil)
		reqDlUrl.Header.Set("Authorization", "Bearer "+pubRes.JWT)
		recDlUrl := httptest.NewRecorder()
		e.ServeHTTP(recDlUrl, reqDlUrl)
		require.Equal(t, http.StatusOK, recDlUrl.Code)
		var dlRes struct {
			URL string `json:"url"`
		}
		require.NoError(t, json.Unmarshal(recDlUrl.Body.Bytes(), &dlRes))
		require.NotEmpty(t, dlRes.URL)

		// Extract download key from /api/download/<key>/report.pdf and verify intent JWT validates via shareDashboardId
		parts := strings.Split(strings.TrimPrefix(dlRes.URL, "/api/download/"), "/")
		require.GreaterOrEqual(t, len(parts), 2)
		entry, err := downloadsKV.Get(t.Context(), parts[0])
		require.NoError(t, err)
		var storedIntent struct {
			JWTToken string `json:"jwtToken"`
		}
		require.NoError(t, json.Unmarshal(entry.Value(), &storedIntent))
		parsedIntentTok, err := jwt.Parse(storedIntent.JWTToken, GetJWTKeyfunc(app))
		require.NoError(t, err)
		intentClaims := parsedIntentTok.Claims.(jwt.MapClaims)
		assert.Equal(t, "target-pdf-dash", intentClaims["dashboardId"])
		assert.Equal(t, "source-pdf-dash", intentClaims["shareDashboardId"])
		actor := core.ValidateJWTClaims(app, t.Context(), intentClaims)
		require.NotNil(t, actor, "cross-dashboard download JWT must validate while source dashboard is shared")
		assert.Equal(t, core.ActorPublic, actor.Type)

		// Unpublish source-pdf-dash -> streamFile rejects one-time download URL with 401 and no attachment header
		unpubBytes, err := json.Marshal(core.UpdateDashboardVisibilityPayload{
			ID:         "source-pdf-dash",
			TimeStamp:  time.Now().UTC(),
			Visibility: "private",
			UpdatedBy:  "user:owner",
		})
		require.NoError(t, err)
		require.True(t, core.HandleUpdateDashboardVisibility(app, unpubBytes))

		reqStream := httptest.NewRequest(http.MethodGet, dlRes.URL, nil)
		recStream := httptest.NewRecorder()
		e.ServeHTTP(recStream, reqStream)
		assert.Equal(t, http.StatusUnauthorized, recStream.Code)
		assert.Empty(t, recStream.Header().Get(echo.HeaderContentDisposition))
	})

	t.Run("public share token cannot export unrelated private dashboard via viewer-controlled PDF ID variable", func(t *testing.T) {
		origDSN := app.DuckDBDSN
		app.DuckDBDSN = ":memory:"
		t.Cleanup(func() { app.DuckDBDSN = origDSN })
		now := time.Now().UTC()
		_, err := sdb.Exec(`
			INSERT INTO apps (id, name, content, created_at, updated_at, visibility, type)
			VALUES ('source-dynamic-pdf-dash', 'Dynamic PDF Picker', 'SELECT ''''::INPUT AS target_id; SELECT getvariable(''target_id'')::ID, ''Download''::DOWNLOAD_PDF;', ?, ?, 'public', 'dashboard')
		`, now, now)
		require.NoError(t, err)
		_, err = sdb.Exec(`
			INSERT INTO apps (id, name, content, created_at, updated_at, visibility, type)
			VALUES ('private-secret-dash', 'Private Secret Dash', 'SELECT ''TOP-SECRET-VALUE'' AS secret;', ?, ?, 'private', 'dashboard')
		`, now, now)
		require.NoError(t, err)

		reqPub := httptest.NewRequest(http.MethodPost, "/api/auth/public", strings.NewReader(`{"dashboardId":"source-dynamic-pdf-dash"}`))
		reqPub.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recPub := httptest.NewRecorder()
		e.ServeHTTP(recPub, reqPub)
		require.Equal(t, http.StatusOK, recPub.Code)
		var pubRes struct {
			JWT string `json:"jwt"`
		}
		require.NoError(t, json.Unmarshal(recPub.Body.Bytes(), &pubRes))

		varsParam := base64.StdEncoding.EncodeToString([]byte(`{"target_id":["private-secret-dash"]}`))
		reqDl := httptest.NewRequest(http.MethodGet, "/api/dashboards/private-secret-dash/download/export.pdf?mode=url&vars="+varsParam, nil)
		reqDl.Header.Set("Authorization", "Bearer "+pubRes.JWT)
		recDl := httptest.NewRecorder()
		e.ServeHTTP(recDl, reqDl)
		assert.Equal(t, http.StatusUnauthorized, recDl.Code)
	})
}

func TestRoutes_FolderDeleteRevokesPublicShareAcrossPooledSQLiteConnections(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "shaper.sqlite")
	sdb, err := sqlx.Connect("sqlite", core.SQLiteDSN(dbPath))
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	ddb, err := sqlx.Open("duckdb", "")
	require.NoError(t, err)
	defer ddb.Close()

	secret := []byte("test-secret-key-32-bytes-long!")
	app := &core.App{
		LoginRequired: true,
		NoTasks:       true,
		JWTSecret:     secret,
		JWTExp:        15 * time.Minute,
		SessionExp:    30 * 24 * time.Hour,
		Sqlite:        sdb,
		DuckDB:        ddb,
		Logger:        slog.Default(),
	}
	e := echo.New()
	mockFS := fstest.MapFS{"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")}}
	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	now := time.Now().UTC()
	_, err = sdb.Exec(`INSERT INTO folders (id, name, created_at, updated_at) VALUES ('f-root', 'Root Folder', ?, ?)`, now, now)
	require.NoError(t, err)
	_, err = sdb.Exec(`INSERT INTO folders (id, parent_folder_id, name, created_at, updated_at) VALUES ('f-sub', 'f-root', 'Sub Folder', ?, ?)`, now, now)
	require.NoError(t, err)
	_, err = sdb.Exec(`INSERT INTO apps (id, folder_id, name, content, created_at, updated_at, visibility, type) VALUES ('d-folder', 'f-sub', 'Folder Dash', 'SELECT 42 as secret;', ?, ?, 'public', 'dashboard')`, now, now)
	require.NoError(t, err)

	reqPub := httptest.NewRequest(http.MethodPost, "/api/auth/public", strings.NewReader(`{"dashboardId":"d-folder"}`))
	reqPub.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recPub := httptest.NewRecorder()
	e.ServeHTTP(recPub, reqPub)
	require.Equal(t, http.StatusOK, recPub.Code)
	var pubRes struct {
		JWT string `json:"jwt"`
	}
	require.NoError(t, json.Unmarshal(recPub.Body.Bytes(), &pubRes))

	// Hold Conn #1 busy so secondary pooled connection is exercised
	conn1, err := sdb.Connx(t.Context())
	require.NoError(t, err)
	var fkConn2, busyTimeoutConn2 int
	require.NoError(t, sdb.Get(&fkConn2, `PRAGMA foreign_keys`))
	require.NoError(t, sdb.Get(&busyTimeoutConn2, `PRAGMA busy_timeout`))
	assert.Equal(t, 1, fkConn2)
	assert.Equal(t, 5000, busyTimeoutConn2)

	delFolderBytes, err := json.Marshal(core.DeleteFolderPayload{
		ID:        "f-root",
		Timestamp: time.Now().UTC(),
		DeletedBy: "user:admin",
	})
	require.NoError(t, err)
	require.True(t, core.HandleDeleteFolder(app, delFolderBytes))
	_ = conn1.Close()

	reqDash := httptest.NewRequest(http.MethodGet, "/api/dashboards/d-folder", nil)
	reqDash.Header.Set("Authorization", "Bearer "+pubRes.JWT)
	recDash := httptest.NewRecorder()
	e.ServeHTTP(recDash, reqDash)
	assert.Equal(t, http.StatusUnauthorized, recDash.Code)

	reqPubAfter := httptest.NewRequest(http.MethodPost, "/api/auth/public", strings.NewReader(`{"dashboardId":"d-folder"}`))
	reqPubAfter.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recPubAfter := httptest.NewRecorder()
	e.ServeHTTP(recPubAfter, reqPubAfter)
	assert.Equal(t, http.StatusNotFound, recPubAfter.Code)
}

func TestTokenAuth_DevLoginLongLivedWorksWhenLoginNotRequired(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	app := &core.App{
		LoginRequired: false,
		NoTasks:       true,
		JWTSecret:     []byte{},
		JWTExp:        15 * time.Minute,
		SessionExp:    30 * 24 * time.Hour,
		Sqlite:        sdb,
	}
	e := echo.New()
	mockFS := fstest.MapFS{"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")}}
	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	req1 := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{"longLived":true}`))
	req1.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec1 := httptest.NewRecorder()
	e.ServeHTTP(rec1, req1)
	assert.Equal(t, http.StatusOK, rec1.Code)

	noAuthTok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"exp": time.Now().Add(15 * time.Minute).Unix(),
	})
	noAuthJWT, err := noAuthTok.SignedString(app.JWTSecret)
	require.NoError(t, err)

	req2 := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{"longLived":true}`))
	req2.Header.Set("Authorization", "Bearer "+noAuthJWT)
	req2.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec2 := httptest.NewRecorder()
	e.ServeHTTP(rec2, req2)
	assert.Equal(t, http.StatusOK, rec2.Code)

	req3 := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{"dashboardId":"d1","longLived":true}`))
	req3.Header.Set("Authorization", "Bearer "+noAuthJWT)
	req3.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec3 := httptest.NewRecorder()
	e.ServeHTTP(rec3, req3)
	assert.Equal(t, http.StatusBadRequest, rec3.Code)

	// Setting variables with no token or a stale built-in session token from an earlier login-enabled run succeeds when LoginRequired is false
	for _, body := range []string{
		`{"variables":{"env":"dev"}}`,
		`{"token":"shapersession.stale-id.0123456789abcdef","variables":{"env":"dev"}}`,
	} {
		reqVars := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(body))
		reqVars.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recVars := httptest.NewRecorder()
		e.ServeHTTP(recVars, reqVars)
		require.Equal(t, http.StatusOK, recVars.Code)

		var resp struct {
			JWT string `json:"jwt"`
		}
		require.NoError(t, json.Unmarshal(recVars.Body.Bytes(), &resp))
		parsed, err := jwt.Parse(resp.JWT, func(t *jwt.Token) (any, error) {
			return app.JWTSecret, nil
		})
		require.NoError(t, err)
		claims := parsed.Claims.(jwt.MapClaims)
		vars, ok := claims["variables"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "dev", vars["env"])
	}

	// Invalid API keys are still rejected even when LoginRequired is false
	reqBadKey := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{"token":"shaperkey.bad.secret","dashboardId":"d1"}`))
	reqBadKey.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recBadKey := httptest.NewRecorder()
	e.ServeHTTP(recBadKey, reqBadKey)
	assert.Equal(t, http.StatusUnauthorized, recBadKey.Code)
}

func TestRoutes_SSOModeStatelessJWTAndSessionRejection(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	pwHashBytes, err := bcrypt.GenerateFromPassword([]byte("Pass123!"), bcrypt.MinCost)
	require.NoError(t, err)
	sessID := "old-builtin-sess"
	sessToken := "shapersession." + sessID + ".0123456789abcdef0123456789abcdef"
	salt := "saltsaltsaltsaltsaltsaltsaltsalt"
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte(sessToken))
	sessHash := hex.EncodeToString(mac.Sum(nil))
	now := time.Now().UTC()
	_, err = sdb.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES ('old-u1', 'old@example.com', 'Old User', ?, ?, ?)`, string(pwHashBytes), now, now)
	require.NoError(t, err)
	_, err = sdb.Exec(`INSERT INTO sessions (id, user_id, hash, salt, created_at) VALUES (?, 'old-u1', ?, ?, ?)`, sessID, sessHash, salt, now)
	require.NoError(t, err)

	secret := []byte("sso-shared-secret-32-bytes-long!")
	app := &core.App{
		LoginRequired: true,
		SSOLoginURL:   "https://sso.example.com/login",
		NoTasks:       true,
		JWTSecret:     secret,
		JWTExp:        15 * time.Minute,
		SessionExp:    30 * 24 * time.Hour,
		Sqlite:        sdb,
	}
	e := echo.New()
	mockFS := fstest.MapFS{"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")}}
	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	// Built-in /api/users management routes are not registered in SSO mode
	registeredPaths := make(map[string]bool)
	for _, r := range e.Routes() {
		registeredPaths[r.Method+" "+r.Path] = true
	}
	assert.False(t, registeredPaths[http.MethodGet+" /api/users"])
	assert.False(t, registeredPaths[http.MethodDelete+" /api/users/:id"])

	// Stateless external SSO JWT (no sessionId, no pwdRev, not in SQLite users) succeeds on API routes and /dev-login
	ssoTok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"userId":    "sso-user-1",
		"userEmail": "sso@example.com",
		"userName":  "SSO User",
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	ssoJWT, err := ssoTok.SignedString(secret)
	require.NoError(t, err)

	reqVer := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	reqVer.Header.Set("Authorization", "Bearer "+ssoJWT)
	recVer := httptest.NewRecorder()
	e.ServeHTTP(recVer, reqVer)
	assert.Equal(t, http.StatusOK, recVer.Code)

	reqLL := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{"longLived":true}`))
	reqLL.Header.Set("Authorization", "Bearer "+ssoJWT)
	reqLL.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recLL := httptest.NewRecorder()
	e.ServeHTTP(recLL, reqLL)
	assert.Equal(t, http.StatusOK, recLL.Code)

	// Pre-migration built-in session token is rejected in SSO mode
	reqOld := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{"token":"`+sessToken+`","longLived":true}`))
	reqOld.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recOld := httptest.NewRecorder()
	e.ServeHTTP(recOld, reqOld)
	assert.Equal(t, http.StatusUnauthorized, recOld.Code)

	// Valid SSO Authorization header ignores leftover shapersession.* body token
	reqSSO := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{"token":"`+sessToken+`"}`))
	reqSSO.Header.Set("Authorization", "Bearer "+ssoJWT)
	reqSSO.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recSSO := httptest.NewRecorder()
	e.ServeHTTP(recSSO, reqSSO)
	require.Equal(t, http.StatusOK, recSSO.Code)
	var ssoRes struct {
		JWT string `json:"jwt"`
	}
	require.NoError(t, json.Unmarshal(recSSO.Body.Bytes(), &ssoRes))
	parsedSSO, err := jwt.Parse(ssoRes.JWT, GetJWTKeyfunc(app))
	require.NoError(t, err)
	assert.Equal(t, "sso-user-1", parsedSSO.Claims.(jwt.MapClaims)["userId"])

	// Built-in session JWT (carrying sessionId) is rejected on apiWithAuth when SSO is enabled
	builtInJWT := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"userId":    "old-u1",
		"sessionId": sessID,
		"pwdRev":    core.ComputePasswordRevision(string(pwHashBytes)),
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	builtInJWTStr, err := builtInJWT.SignedString(secret)
	require.NoError(t, err)
	reqBuiltIn := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	reqBuiltIn.Header.Set("Authorization", "Bearer "+builtInJWTStr)
	recBuiltIn := httptest.NewRecorder()
	e.ServeHTTP(recBuiltIn, reqBuiltIn)
	assert.Equal(t, http.StatusUnauthorized, recBuiltIn.Code)

	// apiWithAuth enforces WithExpirationRequired and HS256 signing method
	noExpSSO := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"userId": "sso-user-1",
	})
	noExpStr, err := noExpSSO.SignedString(secret)
	require.NoError(t, err)
	reqNoExp := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	reqNoExp.Header.Set("Authorization", "Bearer "+noExpStr)
	recNoExp := httptest.NewRecorder()
	e.ServeHTTP(recNoExp, reqNoExp)
	assert.Equal(t, http.StatusUnauthorized, recNoExp.Code)

	hs384SSO := jwt.NewWithClaims(jwt.SigningMethodHS384, jwt.MapClaims{
		"userId": "sso-user-1",
		"exp":    time.Now().Add(time.Hour).Unix(),
	})
	hs384Str, err := hs384SSO.SignedString(secret)
	require.NoError(t, err)
	reqHS384 := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	reqHS384.Header.Set("Authorization", "Bearer "+hs384Str)
	recHS384 := httptest.NewRecorder()
	e.ServeHTTP(recHS384, reqHS384)
	assert.Equal(t, http.StatusUnauthorized, recHS384.Code)

	// End-to-end: SSO JWT with variables cannot tamper via /api/auth/token, can refresh, and runs dashboard SQL with SSO variables
	ddb, err := sqlx.Open("duckdb", "")
	require.NoError(t, err)
	defer ddb.Close()
	app.DuckDB = ddb
	_, err = sdb.Exec(`INSERT INTO apps (id, name, content, type, created_at, updated_at, created_by, updated_by) VALUES ('sso-dash', 'SSO Dash', 'SELECT getvariable(''tenant'') AS tenant', 'dashboard', ?, ?, 'user:sso-user-1', 'user:sso-user-1')`, now, now)
	require.NoError(t, err)

	ssoVarsTok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"userId":    "sso-user-1",
		"variables": map[string]any{"tenant": "acme"},
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	ssoVarsJWT, err := ssoVarsTok.SignedString(secret)
	require.NoError(t, err)

	reqTamper := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{"variables":{"tenant":"other"}}`))
	reqTamper.Header.Set("Authorization", "Bearer "+ssoVarsJWT)
	reqTamper.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recTamper := httptest.NewRecorder()
	e.ServeHTTP(recTamper, reqTamper)
	assert.Equal(t, http.StatusForbidden, recTamper.Code)

	reqRef := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{}`))
	reqRef.Header.Set("Authorization", "Bearer "+ssoVarsJWT)
	reqRef.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recRef := httptest.NewRecorder()
	e.ServeHTTP(recRef, reqRef)
	require.Equal(t, http.StatusOK, recRef.Code)
	var refRes struct {
		JWT string `json:"jwt"`
	}
	require.NoError(t, json.Unmarshal(recRef.Body.Bytes(), &refRes))

	reqDash := httptest.NewRequest(http.MethodGet, "/api/dashboards/sso-dash?tenant=spoofed", nil)
	reqDash.Header.Set("Authorization", "Bearer "+refRes.JWT)
	recDash := httptest.NewRecorder()
	e.ServeHTTP(recDash, reqDash)
	require.Equal(t, http.StatusOK, recDash.Code)
	assert.Contains(t, recDash.Body.String(), `"acme"`)
	assert.NotContains(t, recDash.Body.String(), `"spoofed"`)
}

func TestRoutes_ScopedCLITokenAndPreviewAPIKey(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	ddb, err := sqlx.Open("duckdb", "")
	require.NoError(t, err)
	defer ddb.Close()

	pwHashBytes, err := bcrypt.GenerateFromPassword([]byte("Pass123!"), bcrypt.MinCost)
	require.NoError(t, err)
	now := time.Now().UTC()
	_, err = sdb.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES ('cli-u1', 'cli@example.com', 'CLI User', ?, ?, ?)`, string(pwHashBytes), now, now)
	require.NoError(t, err)
	_, err = sdb.Exec(`INSERT INTO sessions (id, user_id, hash, salt, created_at) VALUES ('cli-sess-1', 'cli-u1', 'h', 's', ?)`, now)
	require.NoError(t, err)
	_, err = sdb.Exec(`INSERT INTO apps (id, name, content, created_at, updated_at, type) VALUES ('perm-dash', 'Perm', 'SELECT 1;', ?, ?, 'dashboard')`, now, now)
	require.NoError(t, err)

	previewKeyID := "previewkey1"
	previewKeyToken := core.API_KEY_PREFIX + previewKeyID + ".0123456789abcdef0123456789abcdef"
	salt := "saltsaltsaltsaltsaltsaltsaltsalt"
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte(previewKeyToken))
	keyHash := hex.EncodeToString(mac.Sum(nil))
	// Uses the legacy deploy:dry-run name to cover keys created before the rename.
	_, err = sdb.Exec(
		`INSERT INTO api_keys (id, hash, salt, name, permissions, created_at, updated_at) VALUES (?, ?, ?, 'Preview Only', '["schema:read","deploy:dry-run","dashboard:preview"]', ?, ?)`,
		previewKeyID, keyHash, salt, now, now,
	)
	require.NoError(t, err)

	secret := []byte("scoped-cli-test-secret-32-bytes!")
	app := &core.App{
		LoginRequired: true,
		JWTSecret:     secret,
		JWTExp:        15 * time.Minute,
		SessionExp:    30 * 24 * time.Hour,
		Sqlite:        sdb,
		DuckDB:        ddb,
	}
	e := echo.New()
	mockFS := fstest.MapFS{"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")}}
	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	// Mint a CLI dev token (no deploy, no data reading) via /api/auth/token
	userTok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"userId":    "cli-u1",
		"sessionId": "cli-sess-1",
		"pwdRev":    core.ComputePasswordRevision(string(pwHashBytes)),
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	userJWT, err := userTok.SignedString(secret)
	require.NoError(t, err)

	mintBody, _ := json.Marshal(map[string]any{
		"longLived":   true,
		"permissions": core.CLIDevPermissions,
	})
	mintReq := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(string(mintBody)))
	mintReq.Header.Set("Authorization", "Bearer "+userJWT)
	mintReq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	mintRec := httptest.NewRecorder()
	e.ServeHTTP(mintRec, mintReq)
	require.Equal(t, http.StatusOK, mintRec.Code, mintRec.Body.String())
	var mintResp struct {
		JWT string `json:"jwt"`
	}
	require.NoError(t, json.Unmarshal(mintRec.Body.Bytes(), &mintResp))
	cliJWT := mintResp.JWT

	// Both the scoped CLI JWT and the preview-only API key have the exact same allowed/blocked matrix
	for _, cred := range []struct {
		name  string
		token string
	}{
		{"scoped CLI JWT", cliJWT},
		{"preview-only API key", previewKeyToken},
	} {
		t.Run(cred.name, func(t *testing.T) {
			// Allowed endpoints: schema, validate, apps
			for _, tc := range []struct {
				method string
				path   string
				body   string
			}{
				{http.MethodGet, "/api/schema", ""},
				{http.MethodPost, "/api/validate", `{"type":"dashboard","sql":"SELECT 1"}`},
				{http.MethodGet, "/api/apps", ""},
			} {
				req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
				req.Header.Set("Authorization", "Bearer "+cred.token)
				if tc.body != "" {
					req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
				}
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				assert.Equal(t, http.StatusOK, rec.Code, "%s %s: %s", tc.method, tc.path, rec.Body.String())
			}

			// Forbidden endpoints (403 or 401): data reading, non-temp dashboard writes, deploy, admin, sql
			forbidden := []struct {
				method string
				path   string
				body   string
			}{
				{http.MethodPost, "/api/deploy", `{"apps":[]}`},
				{http.MethodPost, "/api/dashboards", `{"name":"Permanent","content":"SELECT 1","temporary":false}`},
				{http.MethodPost, "/api/dashboards/perm-dash/query", `{"content":"SELECT 2"}`},
				{http.MethodGet, "/api/dashboards/perm-dash", ""},
				{http.MethodGet, "/api/dashboards/" + core.TMP_DASHBOARD_PREFIX + "abc", ""},
				{http.MethodGet, "/api/dashboards/perm-dash/download/out.csv", ""},
				{http.MethodPost, "/api/sql", `{"sql":"SELECT 1"}`},
				{http.MethodGet, "/api/users", ""},
				{http.MethodGet, "/api/keys", ""},
				{http.MethodGet, "/api/version", ""},
				{http.MethodPost, "/api/folders", `{"name":"F"}`},
				{http.MethodPost, "/api/tasks", `{"name":"T","content":"SELECT 1"}`},
				{http.MethodPost, "/api/run/task", `{"content":"SELECT 1"}`},
				{http.MethodPost, "/api/auth/token", `{"dashboardId":"perm-dash"}`},
			}
			for _, tc := range forbidden {
				req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
				req.Header.Set("Authorization", "Bearer "+cred.token)
				if tc.body != "" {
					req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
				}
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				assert.True(t, rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized,
					"expected 401/403 for %s %s, got %d: %s", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestValidateRateLimiter(t *testing.T) {
	e := echo.New()
	limiter := ValidateRateLimiterWithConfig(1.0/60.0, 2, time.Minute)
	e.POST("/api/validate", func(c echo.Context) error {
		return c.NoContent(http.StatusOK)
	}, func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			ctx := core.ContextWithActor(c.Request().Context(), &core.Actor{Type: core.ActorAPIKey, ID: "agent-key"})
			c.SetRequest(c.Request().WithContext(ctx))
			return next(c)
		}
	}, limiter)

	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/validate", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/validate", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "60", rec.Header().Get("Retry-After"))
}

func TestValidateRateLimiter_DefaultAllowsManyDashboards(t *testing.T) {
	e := echo.New()
	limiter := ValidateRateLimiter()
	e.POST("/api/validate", func(c echo.Context) error {
		return c.NoContent(http.StatusOK)
	}, func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			ctx := core.ContextWithActor(c.Request().Context(), &core.Actor{
				Type:        core.ActorUser,
				ID:          "cli-user",
				Permissions: core.CLIDevPermissions,
			})
			c.SetRequest(c.Request().WithContext(ctx))
			return next(c)
		}
	}, limiter)

	// Default burst must handle validating hundreds of dashboards without 429s
	for i := 0; i < 500; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/validate", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "request %d should succeed within burst", i+1)
	}

	// Eventually exceeding the burst triggers 429 with a short Retry-After matching the refill rate
	got429 := false
	for i := 0; i < 50; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/validate", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			assert.Equal(t, "1", rec.Header().Get("Retry-After"))
			got429 = true
			break
		}
	}
	assert.True(t, got429, "expected requests beyond burst to be rate limited")
}

func TestSkipRateLimitForDataReaders(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	_, err = sdb.Exec(`CREATE TABLE api_keys (id TEXT PRIMARY KEY, permissions TEXT)`)
	require.NoError(t, err)
	_, err = sdb.Exec(`INSERT INTO api_keys (id, permissions) VALUES ('validate-only', '["deploy:validate"]'), ('data-reader', '["deploy:validate","data:query"]')`)
	require.NoError(t, err)

	app := &core.App{Sqlite: sdb}

	makeEcho := func(actor *core.Actor) *echo.Echo {
		e := echo.New()
		limiter := skipRateLimitForDataReaders(app, ValidateRateLimiterWithConfig(1.0/60.0, 2, time.Minute))
		e.POST("/api/validate", func(c echo.Context) error {
			return c.NoContent(http.StatusOK)
		}, func(next echo.HandlerFunc) echo.HandlerFunc {
			return func(c echo.Context) error {
				ctx := core.ContextWithActor(c.Request().Context(), actor)
				c.SetRequest(c.Request().WithContext(ctx))
				return next(c)
			}
		}, limiter)
		return e
	}

	t.Run("scoped CLI user is rate limited", func(t *testing.T) {
		e := makeEcho(&core.Actor{Type: core.ActorUser, ID: "u-scoped", Permissions: core.CLIDevPermissions})
		for i := 0; i < 2; i++ {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/validate", nil))
			assert.Equal(t, http.StatusOK, rec.Code)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/validate", nil))
		assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	})

	t.Run("validate-only API key is rate limited", func(t *testing.T) {
		e := makeEcho(&core.Actor{Type: core.ActorAPIKey, ID: "validate-only"})
		for i := 0; i < 2; i++ {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/validate", nil))
			assert.Equal(t, http.StatusOK, rec.Code)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/validate", nil))
		assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	})

	t.Run("data-reading API key bypasses rate limiter", func(t *testing.T) {
		e := makeEcho(&core.Actor{Type: core.ActorAPIKey, ID: "data-reader"})
		for i := 0; i < 5; i++ {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/validate", nil))
			assert.Equal(t, http.StatusOK, rec.Code)
		}
	})

	t.Run("unscoped user bypasses rate limiter", func(t *testing.T) {
		e := makeEcho(&core.Actor{Type: core.ActorUser, ID: "u-full"})
		for i := 0; i < 5; i++ {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/validate", nil))
			assert.Equal(t, http.StatusOK, rec.Code)
		}
	})

	t.Run("no-auth actor bypasses rate limiter", func(t *testing.T) {
		e := makeEcho(&core.Actor{Type: core.ActorNoAuth})
		for i := 0; i < 5; i++ {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/validate", nil))
			assert.Equal(t, http.StatusOK, rec.Code)
		}
	})

	t.Run("public and nil actors fail closed and are rate limited", func(t *testing.T) {
		for _, actor := range []*core.Actor{nil, {Type: core.ActorPublic}, {}} {
			e := makeEcho(actor)
			for i := 0; i < 2; i++ {
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/validate", nil))
				assert.Equal(t, http.StatusOK, rec.Code)
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/validate", nil))
			assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		}
	})

	t.Run("scoped API key cannot bypass rate limiter", func(t *testing.T) {
		e := makeEcho(&core.Actor{Type: core.ActorAPIKey, ID: "data-reader", Permissions: core.CLIDevPermissions})
		for i := 0; i < 2; i++ {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/validate", nil))
			assert.Equal(t, http.StatusOK, rec.Code)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/validate", nil))
		assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	})
}

func TestRetryAfterForRate(t *testing.T) {
	assert.Equal(t, "1", retryAfterForRate(5.0))
	assert.Equal(t, "2", retryAfterForRate(0.5))
	assert.Equal(t, "60", retryAfterForRate(1.0/60.0))
	assert.Equal(t, "60", retryAfterForRate(0))
	assert.Equal(t, "60", retryAfterForRate(-1))
	assert.Equal(t, "60", retryAfterForRate(rate.Limit(math.NaN())))
	assert.Equal(t, "1", retryAfterForRate(rate.Inf))
	assert.Equal(t, "1", retryAfterForRate(rate.Limit(math.Inf(1))))
	assert.Equal(t, "86400", retryAfterForRate(rate.Limit(1e-20)))
}

func TestRoutes_APIToken(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	ddb, err := sqlx.Open("duckdb", "")
	require.NoError(t, err)
	defer ddb.Close()

	now := time.Now()
	_, err = sdb.Exec(
		`INSERT INTO apps (id, name, content, created_at, updated_at, type) VALUES (?, ?, ?, ?, ?, 'dashboard')`,
		"dash-1", "Sales", "SELECT 1 AS value", now, now,
	)
	require.NoError(t, err)

	secret := []byte("test-secret-key-32-bytes-long!")
	apiToken := "static-api-token-for-route-tests-123"
	tmpKV := &memKV{}
	dlKV := &memKV{}

	app := &core.App{
		LoginRequired:   true,
		APIToken:        apiToken,
		NoTasks:         true,
		JWTSecret:       secret,
		JWTExp:          time.Hour,
		Sqlite:          sdb,
		DuckDB:          ddb,
		TmpDashboardsKv: tmpKV,
		DownloadsKv:     dlKV,
		Logger:          slog.Default(),
	}

	e := echo.New()
	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")},
	}
	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	t.Run("setup endpoint is rejected when APIToken is configured", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/setup", strings.NewReader(`{"email":"attacker@example.com","password":"pass","name":"Attacker"}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusConflict, rec.Code)
	})

	t.Run("direct API token authenticates API routes and downloads", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/metrics", ""},
			{http.MethodGet, "/api/apps", ""},
			{http.MethodGet, "/api/schema", ""},
			{http.MethodPost, "/api/sql", `{"sql":"SELECT 1 AS a"}`},
			{http.MethodPost, "/api/download/out.csv", `{"sql":"SELECT 1 AS a"}`},
			{http.MethodGet, "/api/dashboards/dash-1/download/out.csv", ""},
		} {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+apiToken)
			if tc.body != "" {
				req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code, "%s %s failed: %s", tc.method, tc.path, rec.Body.String())
		}
	})

	t.Run("direct API token cannot create or update permanent dashboards outside deploy", func(t *testing.T) {
		reqCreate := httptest.NewRequest(http.MethodPost, "/api/dashboards", strings.NewReader(`{"name":"Perm","content":"SELECT 1","temporary":false}`))
		reqCreate.Header.Set("Authorization", "Bearer "+apiToken)
		reqCreate.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recCreate := httptest.NewRecorder()
		e.ServeHTTP(recCreate, reqCreate)
		assert.Equal(t, http.StatusForbidden, recCreate.Code)

		reqSave := httptest.NewRequest(http.MethodPost, "/api/dashboards/dash-1/query", strings.NewReader(`{"content":"SELECT 2"}`))
		reqSave.Header.Set("Authorization", "Bearer "+apiToken)
		reqSave.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recSave := httptest.NewRecorder()
		e.ServeHTTP(recSave, reqSave)
		assert.Equal(t, http.StatusForbidden, recSave.Code)

		// Temporary dashboards are allowed
		reqTmp := httptest.NewRequest(http.MethodPost, "/api/dashboards", strings.NewReader(`{"name":"Tmp","content":"SELECT 1","temporary":true}`))
		reqTmp.Header.Set("Authorization", "Bearer "+apiToken)
		reqTmp.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recTmp := httptest.NewRecorder()
		e.ServeHTTP(recTmp, reqTmp)
		assert.Equal(t, http.StatusCreated, recTmp.Code)
	})

	t.Run("dashboard-scoped JWT minted via API token is scoped and revoked on rotation", func(t *testing.T) {
		mintReq := httptest.NewRequest(http.MethodPost, "/api/auth/token", strings.NewReader(`{"token":"`+apiToken+`","dashboardId":"dash-1"}`))
		mintReq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		mintRec := httptest.NewRecorder()
		e.ServeHTTP(mintRec, mintReq)
		require.Equal(t, http.StatusOK, mintRec.Code)

		var mintRes struct {
			JWT string `json:"jwt"`
		}
		require.NoError(t, json.Unmarshal(mintRec.Body.Bytes(), &mintRes))
		require.NotEmpty(t, mintRes.JWT)

		// Allowed on its own dashboard
		reqDash := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-1", nil)
		reqDash.Header.Set("Authorization", "Bearer "+mintRes.JWT)
		recDash := httptest.NewRecorder()
		e.ServeHTTP(recDash, reqDash)
		assert.Equal(t, http.StatusOK, recDash.Code)

		// Rejected on other dashboards and non-dashboard routes
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/api/dashboards/other-dash"},
			{http.MethodGet, "/api/apps"},
			{http.MethodGet, "/api/users"},
			{http.MethodPost, "/api/auth/token"},
		} {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Authorization", "Bearer "+mintRes.JWT)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s should be 401", tc.method, tc.path)
		}

		// Rotating APIToken immediately invalidates previously minted JWTs
		app.APIToken = "rotated-static-api-token-value-999"
		reqAfterRotate := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-1", nil)
		reqAfterRotate.Header.Set("Authorization", "Bearer "+mintRes.JWT)
		recAfterRotate := httptest.NewRecorder()
		e.ServeHTTP(recAfterRotate, reqAfterRotate)
		assert.Equal(t, http.StatusUnauthorized, recAfterRotate.Code)

		// Restore for any subsequent tests
		app.APIToken = apiToken
	})

	t.Run("NoAPIKeys with APIToken keeps data/sql/metrics/download routes enabled while disabling /api/keys", func(t *testing.T) {
		appNoKeys := &core.App{
			LoginRequired:   true,
			NoAPIKeys:       true,
			APIToken:        apiToken,
			NoTasks:         true,
			JWTSecret:       secret,
			JWTExp:          time.Hour,
			Sqlite:          sdb,
			DuckDB:          ddb,
			TmpDashboardsKv: &memKV{},
			DownloadsKv:     &memKV{},
			Logger:          slog.Default(),
		}
		eNoKeys := echo.New()
		routes(eNoKeys, appNoKeys, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

		registered := make(map[string]bool)
		for _, r := range eNoKeys.Routes() {
			registered[r.Method+" "+r.Path] = true
		}

		// Key management UI endpoints remain disabled
		for _, route := range []string{
			http.MethodGet + " /api/keys",
			http.MethodPost + " /api/keys",
			http.MethodPost + " /api/keys/:id/permissions",
			http.MethodDelete + " /api/keys/:id",
		} {
			assert.False(t, registered[route], "route %s should remain unregistered when NoAPIKeys is true", route)
		}

		// Programmatic API endpoints remain enabled for APIToken
		for _, route := range []string{
			http.MethodGet + " /metrics",
			http.MethodPost + " /api/data/:table_name",
			http.MethodPost + " /api/sql",
			http.MethodPost + " /api/download/:filename",
		} {
			assert.True(t, registered[route], "route %s should be registered when APIToken is configured", route)
		}

		reqSQL := httptest.NewRequest(http.MethodPost, "/api/sql", strings.NewReader(`{"sql":"SELECT 1 AS a"}`))
		reqSQL.Header.Set("Authorization", "Bearer "+apiToken)
		reqSQL.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recSQL := httptest.NewRecorder()
		eNoKeys.ServeHTTP(recSQL, reqSQL)
		assert.Equal(t, http.StatusOK, recSQL.Code)
	})
}

func TestRoutes_KeyAuthEdgeCases(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	ddb, err := sqlx.Open("duckdb", "")
	require.NoError(t, err)
	defer ddb.Close()

	insertKey := func(id string, perms []string) string {
		token := core.API_KEY_PREFIX + id + ".0123456789abcdef0123456789abcdef"
		salt := "saltsaltsaltsaltsaltsaltsaltsalt"
		mac := hmac.New(sha256.New, []byte(salt))
		mac.Write([]byte(token))
		hash := hex.EncodeToString(mac.Sum(nil))
		payload, err := json.Marshal(core.CreateAPIKeyPayload{
			ID:          id,
			Timestamp:   time.Now().UTC(),
			Name:        "Key " + id,
			Hash:        hash,
			Salt:        salt,
			Permissions: perms,
			CreatedBy:   "user:u1",
		})
		require.NoError(t, err)
		require.True(t, core.HandleCreateAPIKey(&core.App{Sqlite: sdb}, payload))
		return token
	}

	sqlKey := insertKey("sqlkey1", []string{core.PermissionQueryData})
	metricsKey := insertKey("metricskey1", []string{core.PermissionReadMetrics})
	noPermKey := insertKey("nopermkey1", []string{core.PermissionReadSchema})

	apiToken := "static-keyauth-edge-token-123"
	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")},
	}

	app := &core.App{
		LoginRequired: true,
		APIToken:      apiToken,
		NoTasks:       true,
		JWTSecret:     []byte("test-secret-key-32-bytes-long!"),
		JWTExp:        time.Hour,
		Sqlite:        sdb,
		DuckDB:        ddb,
		Logger:        slog.Default(),
	}
	e := echo.New()
	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	t.Run("missing Authorization header on KeyAuth-only routes is rejected with 400", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/metrics", ""},
			{http.MethodPost, "/api/sql", `{"sql":"SELECT 1"}`},
		} {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if tc.body != "" {
				req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "%s %s without Authorization", tc.method, tc.path)
		}
	})

	t.Run("invalid Bearer key is rejected with 401", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/metrics", ""},
			{http.MethodPost, "/api/sql", `{"sql":"SELECT 1"}`},
		} {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer not-a-valid-key")
			if tc.body != "" {
				req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s with invalid key", tc.method, tc.path)
		}
	})

	t.Run("Authorization without Bearer prefix on KeyAuth-only routes is rejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/sql", strings.NewReader(`{"sql":"SELECT 1"}`))
		req.Header.Set("Authorization", apiToken)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		reqMetrics := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		reqMetrics.Header.Set("Authorization", metricsKey)
		recMetrics := httptest.NewRecorder()
		e.ServeHTTP(recMetrics, reqMetrics)
		assert.Equal(t, http.StatusBadRequest, recMetrics.Code)
	})

	t.Run("lowercase bearer prefix is accepted on KeyAuth routes", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/sql", strings.NewReader(`{"sql":"SELECT 1 AS a"}`))
		req.Header.Set("Authorization", "bearer "+apiToken)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("DB API keys enforce route permissions through KeyAuth", func(t *testing.T) {
		// Allowed SQL query key
		reqSQL := httptest.NewRequest(http.MethodPost, "/api/sql", strings.NewReader(`{"sql":"SELECT 1 AS a"}`))
		reqSQL.Header.Set("Authorization", "Bearer "+sqlKey)
		reqSQL.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recSQL := httptest.NewRecorder()
		e.ServeHTTP(recSQL, reqSQL)
		assert.Equal(t, http.StatusOK, recSQL.Code)

		// SQL key lacks metrics permission -> 403
		reqMetricsDenied := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		reqMetricsDenied.Header.Set("Authorization", "Bearer "+sqlKey)
		recMetricsDenied := httptest.NewRecorder()
		e.ServeHTTP(recMetricsDenied, reqMetricsDenied)
		assert.Equal(t, http.StatusForbidden, recMetricsDenied.Code)

		// Metrics key is allowed on /metrics -> 200
		reqMetricsOK := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		reqMetricsOK.Header.Set("Authorization", "Bearer "+metricsKey)
		recMetricsOK := httptest.NewRecorder()
		e.ServeHTTP(recMetricsOK, reqMetricsOK)
		assert.Equal(t, http.StatusOK, recMetricsOK.Code)

		// Key without query permission -> 403 on /api/sql
		reqSQLDenied := httptest.NewRequest(http.MethodPost, "/api/sql", strings.NewReader(`{"sql":"SELECT 1"}`))
		reqSQLDenied.Header.Set("Authorization", "Bearer "+noPermKey)
		reqSQLDenied.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recSQLDenied := httptest.NewRecorder()
		e.ServeHTTP(recSQLDenied, reqSQLDenied)
		assert.Equal(t, http.StatusForbidden, recSQLDenied.Code)
	})

	t.Run("LoginRequired false skips KeyAuth on /metrics and /api/sql", func(t *testing.T) {
		noAuthApp := &core.App{
			LoginRequired: false,
			NoTasks:       true,
			JWTSecret:     []byte("test-secret-key-32-bytes-long!"),
			JWTExp:        time.Hour,
			Sqlite:        sdb,
			DuckDB:        ddb,
			Logger:        slog.Default(),
		}
		eNoAuth := echo.New()
		routes(eNoAuth, noAuthApp, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

		reqMetrics := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		recMetrics := httptest.NewRecorder()
		eNoAuth.ServeHTTP(recMetrics, reqMetrics)
		assert.Equal(t, http.StatusOK, recMetrics.Code)

		reqSQL := httptest.NewRequest(http.MethodPost, "/api/sql", strings.NewReader(`{"sql":"SELECT 1 AS a"}`))
		reqSQL.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recSQL := httptest.NewRecorder()
		eNoAuth.ServeHTTP(recSQL, reqSQL)
		assert.Equal(t, http.StatusOK, recSQL.Code)
	})
}

func TestRoutes_LegacyRawJWTAndBearerCaseInsensitivity(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	pwHash, err := bcrypt.GenerateFromPassword([]byte("Pass123!"), bcrypt.MinCost)
	require.NoError(t, err)
	now := time.Now().UTC()
	_, err = sdb.Exec(
		`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES ('u-legacy', 'legacy@example.com', 'Legacy', ?, ?, ?)`,
		string(pwHash), now, now,
	)
	require.NoError(t, err)
	_, err = sdb.Exec(
		`INSERT INTO sessions (id, user_id, hash, salt, created_at) VALUES ('s-legacy', 'u-legacy', 'h', 's', ?)`,
		now,
	)
	require.NoError(t, err)

	secret := []byte("test-secret-key-32-bytes-long!")
	app := &core.App{
		LoginRequired: true,
		NoTasks:       true,
		JWTSecret:     secret,
		JWTExp:        time.Hour,
		SessionExp:    30 * 24 * time.Hour,
		Sqlite:        sdb,
		Logger:        slog.Default(),
	}
	e := echo.New()
	mockFS := fstest.MapFS{
		"dist/index.html": &fstest.MapFile{Data: []byte("<html></html>")},
	}
	routes(e, app, mockFS, time.Now(), "", "", "http://localhost:8080", "2006-01-02")

	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"userId":    "u-legacy",
		"sessionId": "s-legacy",
		"pwdRev":    core.ComputePasswordRevision(string(pwHash)),
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	jwtStr, err := tok.SignedString(secret)
	require.NoError(t, err)

	// Cover standard Bearer, lowercase bearer, and legacy raw JWT (no Bearer prefix)
	// across both apiWithAuth (/api/version) and jwtOrAPIKeyMiddleware (/api/apps).
	for _, tc := range []struct {
		name   string
		header string
	}{
		{"standard Bearer prefix", "Bearer " + jwtStr},
		{"lowercase bearer prefix", "bearer " + jwtStr},
		{"raw JWT without Bearer prefix", jwtStr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range []string{"/api/version", "/api/apps"} {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.Header.Set("Authorization", tc.header)
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				assert.Equal(t, http.StatusOK, rec.Code, "%s on %s failed: %s", tc.name, path, rec.Body.String())
			}
		})
	}

	t.Run("missing or invalid raw Authorization header returns 401", func(t *testing.T) {
		for _, authHeader := range []string{"", "not-a-jwt-token"} {
			for _, path := range []string{"/api/version", "/api/apps"} {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				if authHeader != "" {
					req.Header.Set("Authorization", authHeader)
				}
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				assert.Equal(t, http.StatusUnauthorized, rec.Code, "header=%q on %s", authHeader, path)
			}
		}
	})
}

func TestRoutes_WildcardAndSPARoutingPrecedence(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, core.InitSQLite(sdb))

	now := time.Now().UTC()
	_, err = sdb.Exec(
		`INSERT INTO apps (id, name, content, created_at, updated_at, type, visibility) VALUES ('dash-pub', 'Public Dash', 'SELECT 1', ?, ?, 'dashboard', 'public')`,
		now, now,
	)
	require.NoError(t, err)

	app := &core.App{
		BasePath:      "/",
		LoginRequired: true,
		NoTasks:       true,
		JWTSecret:     []byte("test-secret-key-32-bytes-long!"),
		JWTExp:        time.Hour,
		Sqlite:        sdb,
		Logger:        slog.Default(),
	}

	mockFS := fstest.MapFS{
		"dist/index.html":      &fstest.MapFile{Data: []byte("<!DOCTYPE html><html><head></head><body>spa-index</body></html>")},
		"dist/view.html":       &fstest.MapFile{Data: []byte("<!DOCTYPE html><html><head><title>Shaper</title></head><body>view-page</body></html>")},
		"dist/pdfview.html":    &fstest.MapFile{Data: []byte("<!DOCTYPE html><html><head></head><body>pdfview-page</body></html>")},
		"dist/favicon.ico":     &fstest.MapFile{Data: []byte("favicon-bytes")},
		"dist/assets/app.js":   &fstest.MapFile{Data: []byte("console.log('asset');")},
		"dist/embed/shaper.js": &fstest.MapFile{Data: []byte("console.log('embed');")},
	}

	e := echo.New()
	routes(e, app, mockFS, now, "body { color: red; }", "", "http://localhost:8080", "2006-01-02")

	for _, tc := range []struct {
		name             string
		method           string
		path             string
		wantCode         int
		wantBodyContains string
		wantCacheSubstr  string
	}{
		{"HEAD root", http.MethodHead, "/", http.StatusOK, "", ""},
		{"GET health", http.MethodGet, "/health", http.StatusOK, "", ""},
		{"HEAD health", http.MethodHead, "/health", http.StatusOK, "", ""},
		{"static asset wildcard", http.MethodGet, "/assets/app.js", http.StatusOK, "console.log('asset');", "immutable"},
		{"custom css exact beats embed wildcard", http.MethodGet, "/embed/custom.css", http.StatusOK, "body { color: red; }", "must-revalidate"},
		{"embed wildcard serves existing file", http.MethodGet, "/embed/shaper.js", http.StatusOK, "console.log('embed');", "must-revalidate"},
		{"embed wildcard returns 404 for unknown file", http.MethodGet, "/embed/missing.js", http.StatusNotFound, "", ""},
		{"view route", http.MethodGet, "/view/dash-pub", http.StatusOK, "<title>Public Dash</title>", "must-revalidate"},
		{"internal pdfview route", http.MethodGet, "/_internal/pdfview/dash-pub", http.StatusOK, string(pdfViewHTML), "must-revalidate"},
		{"favicon route", http.MethodGet, "/favicon.ico", http.StatusOK, "favicon-bytes", "max-age=86400"},
		{"SPA catch-all serves index.html", http.MethodGet, "/dashboards/some/nested/path", http.StatusOK, "spa-index", "must-revalidate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assert.Equal(t, tc.wantCode, rec.Code, "%s %s", tc.method, tc.path)
			if tc.wantBodyContains != "" {
				assert.Contains(t, rec.Body.String(), tc.wantBodyContains)
			}
			if tc.wantCacheSubstr != "" {
				assert.Contains(t, rec.Header().Get("Cache-Control"), tc.wantCacheSubstr)
			}
		})
	}
}
