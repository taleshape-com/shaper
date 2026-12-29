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
	"shaper/server/core"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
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

	t.Run("no warning when type-tag syntax is disabled", func(t *testing.T) {
		app.NoTypeTagSyntax = true
		defer func() { app.NoTypeTagSyntax = false }()
		resp := doValidate(`SELECT 'Hello' AS "#section";`)
		assert.True(t, resp.Valid)
		assert.Empty(t, resp.Warnings)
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
		c.SetParamNames("id")
		c.SetParamValues("dash-legacy")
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
}
