// SPDX-License-Identifier: MPL-2.0

package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"shaper/server/core"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	_ "github.com/duckdb/duckdb-go/v2"
)

func TestValidate(t *testing.T) {
	e := echo.New()
	
	db, err := sqlx.Open("duckdb", "")
	if err != nil {
		t.Fatalf("failed to open duckdb: %v", err)
	}
	defer db.Close()

	app := &core.App{DuckDB: db}
	
	t.Run("valid dashboard", func(t *testing.T) {
		reqBody, _ := json.Marshal(ValidateRequest{
			Type: "dashboard",
			SQL:  "SELECT 1",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/validate", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := Validate(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d", rec.Code)
		}

		var resp ValidateResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to unmarshal json: %v", err)
		}
		if !resp.Valid {
			t.Errorf("expected valid to be true, got false. Error: %s", resp.Error)
		}
	})

	t.Run("invalid dashboard SQL", func(t *testing.T) {
		reqBody, _ := json.Marshal(ValidateRequest{
			Type: "dashboard",
			SQL:  "SELECT * FROM non_existent_table",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/validate", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := Validate(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d", rec.Code)
		}

		var resp ValidateResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to unmarshal json: %v", err)
		}
		if resp.Valid {
			t.Errorf("expected valid to be false, got true")
		}
		if resp.Error == "" {
			t.Errorf("expected error message, got empty")
		}
	})

	t.Run("task validation unsupported", func(t *testing.T) {
		reqBody, _ := json.Marshal(ValidateRequest{
			Type: "task",
			SQL:  "SELECT 1",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/validate", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := Validate(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected status 400, got %d", rec.Code)
		}
	})

	t.Run("invalid type", func(t *testing.T) {
		reqBody, _ := json.Marshal(ValidateRequest{
			Type: "invalid",
			SQL:  "SELECT 1",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/validate", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := Validate(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected status 400, got %d", rec.Code)
		}
	})
}

func TestValidate_DashboardIDRestriction(t *testing.T) {
	e := echo.New()
	app := setupTestApp(t)

	t.Run("jwt with dashboardId is rejected with 401", func(t *testing.T) {
		token := createDashboardScopedToken("dash-456")
		reqBody, _ := json.Marshal(ValidateRequest{
			Type: "dashboard",
			SQL:  "SELECT 1",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/validate", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, token)

		h := Validate(app)
		if err := h(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected status 401, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("jwt without dashboardId is not rejected with 401", func(t *testing.T) {
		token := createUserToken()
		reqBody, _ := json.Marshal(ValidateRequest{
			Type: "dashboard",
			SQL:  "SELECT 1",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/validate", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, token)

		h := Validate(app)
		if err := h(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code == http.StatusUnauthorized {
			t.Errorf("expected non-401 status, got %d: %s", rec.Code, rec.Body.String())
		}
		if rec.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
		}
	})
}

func TestValidate_RedactsDataAndTimingForScopedActor(t *testing.T) {
	e := echo.New()
	db, err := sqlx.Open("duckdb", "")
	if err != nil {
		t.Fatalf("failed to open duckdb: %v", err)
	}
	defer db.Close()

	secret := "HANDLER_SECRET_VALUE_42"
	if _, err := db.Exec(`CREATE TABLE s (v VARCHAR); INSERT INTO s VALUES (?);`, secret); err != nil {
		t.Fatalf("failed to seed table: %v", err)
	}
	app := &core.App{DuckDB: db}

	// Scoped actor (e.g. CLI token with only deploy:dry-run) gets redacted error and omitted duration
	reqBody, _ := json.Marshal(ValidateRequest{
		Type: "dashboard",
		SQL:  "SELECT CAST(v AS INT) FROM s;",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/validate", bytes.NewReader(reqBody))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	scopedActor := &core.Actor{
		Type:        core.ActorUser,
		ID:          "u1",
		Permissions: core.CLIDevPermissions,
	}
	req = req.WithContext(core.ContextWithActor(req.Context(), scopedActor))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	if err := Validate(app)(c); err != nil {
		t.Fatalf("handler failed: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp ValidateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if resp.Valid {
		t.Fatalf("expected valid=false")
	}
	if resp.Duration != 0 {
		t.Errorf("expected duration to be omitted (0) for scoped actor, got %d", resp.Duration)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(secret)) {
		t.Errorf("response leaked secret value: %s", rec.Body.String())
	}
}

