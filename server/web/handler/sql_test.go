// SPDX-License-Identifier: MPL-2.0

package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"shaper/server/core"
	"strings"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
)

func TestExecuteSQL(t *testing.T) {
	e := echo.New()

	db, err := sqlx.Open("duckdb", "")
	if err != nil {
		t.Fatalf("failed to open duckdb: %v", err)
	}
	defer db.Close()

	app := &core.App{DuckDB: db}

	t.Run("valid single query", func(t *testing.T) {
		reqBody, _ := json.Marshal(map[string]string{
			"sql": "SELECT 1 as id, 'hello' as name",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/sql", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := ExecuteSQL(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d", rec.Code)
		}

		expected := "id,name\n1,hello\n"
		if rec.Body.String() != expected {
			t.Errorf("expected %q, got %q", expected, rec.Body.String())
		}
	})

	t.Run("multiple queries forbidden", func(t *testing.T) {
		reqBody, _ := json.Marshal(map[string]string{
			"sql": "SELECT 1; SELECT 2;",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/sql", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := ExecuteSQL(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected status 400, got %d", rec.Code)
		}

		if !strings.Contains(rec.Body.String(), "Only one SQL query is allowed") {
			t.Errorf("unexpected error message: %s", rec.Body.String())
		}
	})

	t.Run("disallowed SQL statement", func(t *testing.T) {
		reqBody, _ := json.Marshal(map[string]string{
			"sql": "DELETE FROM users",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/sql", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := ExecuteSQL(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected status 400, got %d", rec.Code)
		}

		if !strings.Contains(rec.Body.String(), "disallowed SQL statement") {
			t.Errorf("unexpected error message: %s", rec.Body.String())
		}
	})

	t.Run("allowed side effect", func(t *testing.T) {
		reqBody, _ := json.Marshal(map[string]string{
			"sql": "SET VARIABLE x = 1",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/sql", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := ExecuteSQL(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d", rec.Code)
		}
	})

	t.Run("syntax error returns parser error", func(t *testing.T) {
		reqBody, _ := json.Marshal(map[string]string{
			"sql": "SELEC 1",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/sql", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := ExecuteSQL(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected status 400, got %d", rec.Code)
		}

		if !strings.Contains(rec.Body.String(), "Parser Error") {
			t.Errorf("expected Parser Error in response, got: %s", rec.Body.String())
		}
	})

	t.Run("empty SQL", func(t *testing.T) {
		reqBody, _ := json.Marshal(map[string]string{
			"sql": "",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/sql", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := ExecuteSQL(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected status 400, got %d", rec.Code)
		}
	})

	t.Run("disabled when NoCustomSQL is set", func(t *testing.T) {
		disabledApp := &core.App{DuckDB: db, NoCustomSQL: true}
		reqBody, _ := json.Marshal(map[string]string{
			"sql": "SELECT 1",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/sql", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		if err := ExecuteSQL(disabledApp)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusForbidden {
			t.Errorf("expected status 403, got %d: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "Custom SQL is disabled") {
			t.Errorf("unexpected error message: %s", rec.Body.String())
		}
	})

	t.Run("result exceeding DownloadMaxBytes returns 413", func(t *testing.T) {
		limitedApp := &core.App{
			DuckDB:           db,
			DownloadMaxBytes: 256,
		}
		reqBody, _ := json.Marshal(map[string]string{
			"sql": "SELECT repeat('A', 2048) AS payload",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/sql", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		if err := ExecuteSQL(limitedApp)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("expected status 413, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("query exceeding DownloadTimeout returns 408", func(t *testing.T) {
		timedApp := &core.App{
			DuckDB:          db,
			DownloadTimeout: 50 * time.Millisecond,
		}
		reqBody, _ := json.Marshal(map[string]string{
			"sql": "SELECT count(*) FROM range(20000000) a, range(20000000) b WHERE (a.range + b.range) % 997 = 0",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/sql", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		if err := ExecuteSQL(timedApp)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusRequestTimeout {
			t.Errorf("expected status 408, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("mid-stream byte limit failure does not append JSON error or exceed DownloadMaxBytes", func(t *testing.T) {
		limitedApp := &core.App{
			DuckDB:           db,
			DownloadMaxBytes: 150,
		}
		// 3 rows (~170 bytes CSV) passes the in-engine pre-materialisation margin and hits
		// the streaming limitedWriter mid-stream, exercising partial-stream error handling.
		reqBody, _ := json.Marshal(map[string]string{
			"sql": "SELECT range AS id, repeat('B', 50) AS payload FROM range(3)",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/sql", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := ExecuteSQL(limitedApp)(c)
		if err == nil {
			t.Fatalf("expected mid-stream error, got nil")
		}
		resp, unwrapErr := echo.UnwrapResponse(c.Response())
		if unwrapErr != nil || !resp.Committed {
			t.Errorf("expected response to be marked Committed after streaming started")
		}
		if strings.Contains(rec.Body.String(), `"error"`) {
			t.Errorf("JSON error must not be appended to partial CSV stream: %s", rec.Body.String())
		}
		if int64(rec.Body.Len()) > limitedApp.DownloadMaxBytes {
			t.Errorf("stream exceeded DownloadMaxBytes: %d > %d", rec.Body.Len(), limitedApp.DownloadMaxBytes)
		}

		// A larger result (20 rows) is aborted inside DuckDB before any bytes are committed,
		// returning a clean HTTP 413 JSON response.
		reqBodyLarge, _ := json.Marshal(map[string]string{
			"sql": "SELECT range AS id, repeat('B', 40) AS payload FROM range(20)",
		})
		reqLarge := httptest.NewRequest(http.MethodPost, "/api/sql", bytes.NewReader(reqBodyLarge))
		reqLarge.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recLarge := httptest.NewRecorder()
		cLarge := e.NewContext(reqLarge, recLarge)
		if err := ExecuteSQL(limitedApp)(cLarge); err != nil {
			t.Fatalf("expected clean 413 response, got error: %v", err)
		}
		if recLarge.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("expected status 413, got %d: %s", recLarge.Code, recLarge.Body.String())
		}
	})
}
