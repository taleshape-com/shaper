// SPDX-License-Identifier: MPL-2.0

package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"shaper/server/core"
	"strings"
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

	// Scoped actor (e.g. CLI token with only deploy:validate) gets redacted error and omitted duration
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


// Regression test: string literals that the statement splitter did not
// understand (E'\'...' escape strings and $tag$...$tag$ dollar quotes) hid
// semicolons from the splitter, so the allow-list only saw the first statement
// while DuckDB executed all of them.
func TestValidateHiddenStatementsAreNotExecuted(t *testing.T) {
	e := echo.New()
	db, err := sqlx.Open("duckdb", "")
	if err != nil {
		t.Fatalf("failed to open duckdb: %v", err)
	}
	defer db.Close()
	app := &core.App{DuckDB: db}

	payloads := map[string]string{
		"e_string": "CREATE TEMP MACRO m() AS E'\\'x';\n" +
			"CREATE TABLE injected_e_string (a VARCHAR);\n" +
			"SELECT 1, E'\\'x'",
		"dollar_quote": "SELECT 1 AS a, $q$ ' $q$;\n" +
			"CREATE TABLE injected_dollar_quote (a VARCHAR);\n" +
			"SELECT 2 AS b, $r$ ' $r$;",
	}
	actors := map[string]*core.Actor{
		"scoped": {Type: core.ActorUser, ID: "u1", Permissions: core.CLIDevPermissions},
		"full":   {Type: core.ActorUser, ID: "u2"},
	}
	for actorName, actor := range actors {
		for name, sql := range payloads {
			t.Run(actorName+"/"+name, func(t *testing.T) {
				reqBody, _ := json.Marshal(ValidateRequest{Type: "dashboard", SQL: sql})
				req := httptest.NewRequest(http.MethodPost, "/api/validate", bytes.NewReader(reqBody))
				req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
				req = req.WithContext(core.ContextWithActor(req.Context(), actor))
				rec := httptest.NewRecorder()
				if err := Validate(app)(e.NewContext(req, rec)); err != nil {
					t.Fatalf("handler failed: %v", err)
				}
				var resp ValidateResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal failed: %v", err)
				}
				if resp.Valid {
					t.Errorf("expected valid=false, got %s", rec.Body.String())
				}
				var exists bool
				if err := db.Get(&exists, `SELECT EXISTS(SELECT 1 FROM duckdb_tables() WHERE table_name LIKE 'injected_%')`); err != nil {
					t.Fatalf("check tables: %v", err)
				}
				if exists {
					t.Fatalf("hidden CREATE TABLE was executed")
				}
			})
		}
	}
}

func TestValidateScopedTokenBlocksBypassAndLeaks(t *testing.T) {
	e := echo.New()
	db, err := sqlx.Open("duckdb", "")
	if err != nil {
		t.Fatalf("failed to open duckdb: %v", err)
	}
	defer db.Close()

	const dbSecret = "TOPSECRET_ALICE_999"
	const fileSecret = "FILE_SECRET_BOB_888"
	if _, err := db.Exec(
		`CREATE TABLE shaper_secret_data (secret VARCHAR);
		 INSERT INTO shaper_secret_data VALUES (?);`,
		dbSecret,
	); err != nil {
		t.Fatalf("seed duckdb: %v", err)
	}

	tmpDir := t.TempDir()
	secretFile := filepath.Join(tmpDir, "secret.txt")
	if err := os.WriteFile(secretFile, []byte(fileSecret), 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}
	logTarget := filepath.Join(tmpDir, "should_not_exist.log")
	profTarget := filepath.Join(tmpDir, "should_not_exist.json")

	scopedActor := &core.Actor{
		Type:        core.ActorUser,
		ID:          "cli-user",
		Permissions: core.CLIDevPermissions,
	}
	app := &core.App{DuckDB: db}

	postValidate := func(sql string, staticOnly bool) ValidateResponse {
		t.Helper()
		reqBody, _ := json.Marshal(ValidateRequest{
			Type:       "dashboard",
			SQL:        sql,
			StaticOnly: staticOnly,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/validate", bytes.NewReader(reqBody))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req = req.WithContext(core.ContextWithActor(req.Context(), scopedActor))
		rec := httptest.NewRecorder()
		if err := Validate(app)(e.NewContext(req, rec)); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var resp ValidateResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		return resp
	}

	readFileSQL := `SET VARIABLE y = (SELECT content FROM read_text('` + secretFile + `'));`

	payloads := []struct {
		name       string
		staticOnly bool
		sql        string
	}{
		{
			name: "E-string splitter bypass + DDL + leak",
			sql: strings.Join([]string{
				`CREATE TEMP MACRO m() AS E'\'x';`,
				`SET VARIABLE x = (SELECT secret FROM shaper_secret_data LIMIT 1);`,
				readFileSQL,
				`CREATE TABLE shaper_validate_bypass_state (marker VARCHAR);`,
				`SELECT * FROM query_table(getvariable('x') || '-' || getvariable('y'));`,
				`SELECT 1, E'\'x'`,
			}, "\n"),
		},
		{
			name: "SET VARIABLE + query_table catalog error leak",
			sql: strings.Join([]string{
				`SET VARIABLE x = (SELECT secret FROM shaper_secret_data LIMIT 1);`,
				readFileSQL,
				`SELECT * FROM query_table(getvariable('x') || '-' || getvariable('y'));`,
			}, "\n"),
		},
		{
			name:       "SET VARIABLE + query_table leak in StaticOnly mode",
			staticOnly: true,
			sql: strings.Join([]string{
				`SET VARIABLE x = (SELECT secret FROM shaper_secret_data LIMIT 1);`,
				readFileSQL,
				`SELECT * FROM query_table(getvariable('x') || '-' || getvariable('y'));`,
			}, "\n"),
		},
		{
			name: "current_setting leak",
			sql: strings.Join([]string{
				`SET VARIABLE x = (SELECT secret FROM shaper_secret_data LIMIT 1);`,
				`SELECT current_setting(getvariable('x'));`,
			}, "\n"),
		},
		{
			name: "CALL enable_logging blocked",
			sql:  `CALL enable_logging(storage='file', storage_config={'path': '` + logTarget + `'});`,
		},
		{
			name: "CALL enable_profiling blocked",
			sql:  `CALL enable_profiling(format='json', save_location='` + profTarget + `'); SELECT 1;`,
		},
	}

	for _, tc := range payloads {
		t.Run(tc.name, func(t *testing.T) {
			resp := postValidate(tc.sql, tc.staticOnly)
			if resp.Valid {
				t.Fatalf("expected valid=false, got valid=true")
			}
			lowerErr := strings.ToLower(resp.Error)
			if strings.Contains(lowerErr, strings.ToLower(dbSecret)) || strings.Contains(lowerErr, strings.ToLower(fileSecret)) {
				t.Fatalf("response leaked secret: %s", resp.Error)
			}
		})
	}

	var stateTableExists bool
	if err := db.Get(&stateTableExists,
		`SELECT EXISTS(SELECT 1 FROM duckdb_tables() WHERE table_name = 'shaper_validate_bypass_state')`,
	); err != nil {
		t.Fatalf("check injected table: %v", err)
	}
	if stateTableExists {
		t.Fatalf("injected CREATE TABLE was executed")
	}
	if _, err := os.Stat(logTarget); !os.IsNotExist(err) {
		t.Fatalf("enable_logging created path on filesystem: %v", err)
	}
	if _, err := os.Stat(profTarget); !os.IsNotExist(err) {
		t.Fatalf("enable_profiling created path on filesystem: %v", err)
	}
}

func TestValidate_NoCustomSQL(t *testing.T) {
	e := echo.New()
	app := setupTestApp(t)
	app.NoCustomSQL = true

	req := httptest.NewRequest(http.MethodPost, "/api/validate", bytes.NewReader([]byte(`{"type":"dashboard","sql":"SELECT 1"}`)))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := newContextWithUser(e, req, rec, createUserToken())

	if err := Validate(app)(c); err != nil {
		t.Fatalf("handler failed: %v", err)
	}
	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 when NoCustomSQL=true, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Custom SQL is disabled") {
		t.Errorf("expected Custom SQL is disabled error, got: %s", rec.Body.String())
	}
}
