// SPDX-License-Identifier: MPL-2.0

package handler

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"shaper/server/api"
	"shaper/server/core"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func TestValidateDeprecationWarnings(t *testing.T) {
	e := echo.New()
	duckdbPath := filepath.Join(t.TempDir(), "validate-warn.duckdb")

	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer func() { _ = sdb.Close() }()

	ddb, err := sqlx.Open("duckdb", duckdbPath)
	require.NoError(t, err)
	defer func() { _ = ddb.Close() }()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app, err := core.New(
		"test", "node-1", "dev",
		sdb, ddb, duckdbPath,
		"", "", "", false,
		"", "_shaper", logger, "/",
		15*time.Minute, 24*time.Hour, 7*24*time.Hour,
		false, false, false, false, false, false, false, true,
		"shaper.ingest.", "shaper.state.", "state-stream", 0,
		"config-bucket", "dash-bucket", 24*time.Hour, "dl-bucket", 10*time.Minute,
		"tasks-stream", "shaper.tasks.", "task-consumer",
		"results-stream", "shaper.task-results.", 0, "broadcast",
		"", "", "", "", "",
		false, "", "", "",
		false,
	)
	require.NoError(t, err)

	doValidate := func(sql string) ValidateResponse {
		reqBody, err := json.Marshal(ValidateRequest{Type: "dashboard", SQL: sql})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/validate", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		require.NoError(t, Validate(app)(c))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp ValidateResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp
	}

	t.Run("warns on legacy syntax without failing validation", func(t *testing.T) {
		resp := doValidate(`SELECT 'Hello'::SECTION; SELECT 1::BARCHART;`)
		assert.True(t, resp.Valid)
		require.Len(t, resp.Warnings, 1)
		assert.Contains(t, resp.Warnings[0], "Deprecated SQL type-tag syntax")
	})

	t.Run("no warning on new column-name syntax", func(t *testing.T) {
		resp := doValidate(`SELECT 'Hello' AS "#section"; SELECT 1 AS "#barchart";`)
		assert.True(t, resp.Valid)
		assert.Empty(t, resp.Warnings)
	})

	t.Run("no warning when type-tag syntax is disabled even for legacy SQL", func(t *testing.T) {
		app.NoTypeTagSyntax = true
		defer func() { app.NoTypeTagSyntax = false }()
		resp := doValidate(`SELECT 'Hello'::SECTION;`)
		assert.Empty(t, resp.Warnings)
	})

	t.Run("warns on indirect legacy view for data readers but not redacted callers", func(t *testing.T) {
		_, err := ddb.Exec(`CREATE OR REPLACE VIEW v_legacy_warn AS SELECT 'A'::XAXIS AS x, 10::BARCHART AS y;`)
		require.NoError(t, err)

		reqBody, err := json.Marshal(ValidateRequest{Type: "dashboard", SQL: `SELECT * FROM v_legacy_warn;`})
		require.NoError(t, err)

		// Redacted caller (nil actor -> redact = true): no view-metadata warning leak
		redactedResp := doValidate(`SELECT * FROM v_legacy_warn;`)
		assert.True(t, redactedResp.Valid)
		assert.Empty(t, redactedResp.Warnings)

		// Authenticated unscoped user (CanReadData = true -> redact = false): gets runtime warning
		req := httptest.NewRequest(http.MethodPost, "/api/validate", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req = req.WithContext(core.ContextWithActor(req.Context(), &core.Actor{Type: core.ActorUser, ID: "u1"}))
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		require.NoError(t, Validate(app)(c))
		require.Equal(t, http.StatusOK, rec.Code)

		var fullResp ValidateResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &fullResp))
		assert.True(t, fullResp.Valid)
		require.Len(t, fullResp.Warnings, 1)
	})
}

func TestGetDashboardHidesUsesLegacySyntaxOnScopedTokens(t *testing.T) {
	e := echo.New()
	duckdbPath := filepath.Join(t.TempDir(), "scoped-warn.duckdb")

	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer func() { _ = sdb.Close() }()

	ddb, err := sqlx.Open("duckdb", duckdbPath)
	require.NoError(t, err)
	defer func() { _ = ddb.Close() }()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app, err := core.New(
		"test", "node-1", "dev",
		sdb, ddb, duckdbPath,
		"", "", "", false,
		"", "_shaper", logger, "/",
		15*time.Minute, 24*time.Hour, 7*24*time.Hour,
		false, false, false, false, false, false, false, true,
		"shaper.ingest.", "shaper.state.", "state-stream", 0,
		"config-bucket", "dash-bucket", 24*time.Hour, "dl-bucket", 10*time.Minute,
		"tasks-stream", "shaper.tasks.", "task-consumer",
		"results-stream", "shaper.task-results.", 0, "broadcast",
		"", "", "", "", "",
		false, "", "", "",
		false,
	)
	require.NoError(t, err)

	now := time.Now().UTC()
	_, err = sdb.Exec(`INSERT INTO apps (id, name, content, created_at, updated_at, type) VALUES ('dash-legacy', 'Legacy', 'SELECT ''A''::XAXIS, 10::BARCHART;', ?, ?, 'dashboard')`, now, now)
	require.NoError(t, err)

	callGet := func(claims jwt.MapClaims) core.GetResult {
		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-legacy", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-legacy"}})
		c.Set("user", jwt.NewWithClaims(jwt.SigningMethodHS256, claims))
		require.NoError(t, GetDashboard(app)(c))
		require.Equal(t, http.StatusOK, rec.Code)

		var res core.GetResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		return res
	}

	// Authenticated app user (unscoped JWT) sees usesLegacySyntax: true
	unscopedRes := callGet(jwt.MapClaims{"userId": "user-1"})
	assert.True(t, unscopedRes.UsesLegacySyntax)

	// Embedded / public-share / PDF export (dashboard-scoped JWT) never sees usesLegacySyntax
	scopedRes := callGet(jwt.MapClaims{"dashboardId": "dash-legacy"})
	assert.False(t, scopedRes.UsesLegacySyntax)

	// Non-interactive renderMode (e.g. PDF export) never sees usesLegacySyntax
	pdfRes := callGet(jwt.MapClaims{"userId": "user-1", "renderMode": "pdf"})
	assert.False(t, pdfRes.UsesLegacySyntax)
}

func TestListAppsHandlerGatesDeprecatedSummary(t *testing.T) {
	e := echo.New()
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer func() { _ = sdb.Close() }()
	require.NoError(t, core.InitSQLite(sdb))

	now := time.Now().UTC()
	_, err = sdb.Exec(`INSERT INTO apps (id, name, content, created_at, updated_at, type) VALUES ('dash-legacy', 'Legacy', 'SELECT ''A''::SECTION;', ?, ?, 'dashboard')`, now, now)
	require.NoError(t, err)

	app := &core.App{
		Sqlite:                  sdb,
		InitSQLUsesLegacySyntax: true,
	}

	callList := func(rawURL string, actor *core.Actor) api.AppsResponse {
		req := httptest.NewRequest(http.MethodGet, rawURL, nil)
		if actor != nil {
			req = req.WithContext(core.ContextWithActor(req.Context(), actor))
		}
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		require.NoError(t, ListApps(app)(c))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp api.AppsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp
	}

	// Default without include_deprecated_summary omits summary
	defaultResp := callList("/api/apps", &core.Actor{Type: core.ActorUser, ID: "u1"})
	assert.Nil(t, defaultResp.DeprecatedSyntax)

	// Unscoped user with include_deprecated_summary=true receives summary
	userResp := callList("/api/apps?include_deprecated_summary=true", &core.Actor{Type: core.ActorUser, ID: "u1"})
	require.NotNil(t, userResp.DeprecatedSyntax)
	assert.Equal(t, 1, userResp.DeprecatedSyntax.Dashboards)
	assert.True(t, userResp.DeprecatedSyntax.InitSQL)

	// Scoped API key does NOT receive instance-wide summary (including initSql)
	apiKeyResp := callList("/api/apps?include_deprecated_summary=true", &core.Actor{Type: core.ActorAPIKey, ID: "k1"})
	assert.Nil(t, apiKeyResp.DeprecatedSyntax)

	// Nil actor fails closed and omits summary
	nilActorResp := callList("/api/apps?include_deprecated_summary=true", nil)
	assert.Nil(t, nilActorResp.DeprecatedSyntax)
}
