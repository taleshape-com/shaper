// SPDX-License-Identifier: MPL-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"shaper/server/core"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v5"
)

func TestDashboard_DashboardIDRestriction(t *testing.T) {
	e := echo.New()
	app := setupTestApp(t)

	t.Run("CreateDashboard", func(t *testing.T) {
		t.Run("jwt with dashboardId is rejected with 401", func(t *testing.T) {
			token := createDashboardScopedToken("dash-456")
			req := httptest.NewRequest(http.MethodPost, "/api/dashboards", bytes.NewReader([]byte(`{}`)))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)

			h := CreateDashboard(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("expected status 401, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("jwt without dashboardId is not rejected with 401", func(t *testing.T) {
			token := createUserToken()
			req := httptest.NewRequest(http.MethodPost, "/api/dashboards", bytes.NewReader([]byte(`{}`)))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)

			h := CreateDashboard(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code == http.StatusUnauthorized {
				t.Errorf("expected non-401 status, got %d: %s", rec.Code, rec.Body.String())
			}
			if rec.Code != http.StatusBadRequest {
				t.Errorf("expected status 400 (validation error), got %d: %s", rec.Code, rec.Body.String())
			}
		})
	})

	t.Run("GetDashboardInfo", func(t *testing.T) {
		t.Run("jwt with dashboardId is rejected with 401", func(t *testing.T) {
			token := createDashboardScopedToken("dash-456")
			req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-1/info", nil)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-1"}})

			h := GetDashboardInfo(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("expected status 401, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("jwt without dashboardId is not rejected with 401", func(t *testing.T) {
			token := createUserToken()
			req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-1/info", nil)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-1"}})

			h := GetDashboardInfo(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code == http.StatusUnauthorized {
				t.Errorf("expected non-401 status, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("does not leak password_hash or share revision fields in JSON", func(t *testing.T) {
			now := time.Now().UTC()
			_, err := app.Sqlite.Exec(`
				INSERT INTO apps (id, name, content, created_at, updated_at, visibility, password_hash, share_updated_at, type)
				VALUES ('dash-secret-info', 'Secret Info Dash', 'SELECT 1;', ?, ?, 'password-protected', '$2a$10$supersecrethashvalue', ?, 'dashboard')
			`, now, now, now)
			if err != nil {
				t.Fatalf("failed to seed dashboard: %v", err)
			}

			token := createUserToken()
			req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-secret-info/info", nil)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-secret-info"}})

			h := GetDashboardInfo(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
			}
			bodyStr := rec.Body.String()
			for _, forbidden := range []string{"supersecrethashvalue", "password_hash", "PasswordHash", "share_updated_at", "ShareUpdatedAt", "shareRev", "ShareRevision"} {
				if bytes.Contains([]byte(bodyStr), []byte(forbidden)) {
					t.Errorf("GetDashboardInfo leaked %q in response: %s", forbidden, bodyStr)
				}
			}
		})
	})

	t.Run("SaveDashboardName", func(t *testing.T) {
		t.Run("jwt with dashboardId is rejected with 401", func(t *testing.T) {
			token := createDashboardScopedToken("dash-456")
			req := httptest.NewRequest(http.MethodPut, "/api/dashboards/dash-1/name", bytes.NewReader([]byte(`{}`)))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-1"}})

			h := SaveDashboardName(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("expected status 401, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("jwt without dashboardId is not rejected with 401", func(t *testing.T) {
			token := createUserToken()
			req := httptest.NewRequest(http.MethodPut, "/api/dashboards/dash-1/name", bytes.NewReader([]byte(`{}`)))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-1"}})

			h := SaveDashboardName(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code == http.StatusUnauthorized {
				t.Errorf("expected non-401 status, got %d: %s", rec.Code, rec.Body.String())
			}
			if rec.Code != http.StatusBadRequest {
				t.Errorf("expected status 400 (validation error), got %d: %s", rec.Code, rec.Body.String())
			}
		})
	})

	t.Run("SaveDashboardVisibility", func(t *testing.T) {
		t.Run("jwt with dashboardId is rejected with 401", func(t *testing.T) {
			token := createDashboardScopedToken("dash-456")
			req := httptest.NewRequest(http.MethodPut, "/api/dashboards/dash-1/visibility", bytes.NewReader([]byte(`{}`)))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-1"}})

			h := SaveDashboardVisibility(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("expected status 401, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("jwt without dashboardId is not rejected with 401", func(t *testing.T) {
			token := createUserToken()
			req := httptest.NewRequest(http.MethodPut, "/api/dashboards/dash-1/visibility", bytes.NewReader([]byte(`{}`)))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-1"}})

			h := SaveDashboardVisibility(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code == http.StatusUnauthorized {
				t.Errorf("expected non-401 status, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	})

	t.Run("SaveDashboardPassword", func(t *testing.T) {
		t.Run("jwt with dashboardId is rejected with 401", func(t *testing.T) {
			token := createDashboardScopedToken("dash-456")
			req := httptest.NewRequest(http.MethodPut, "/api/dashboards/dash-1/password", bytes.NewReader([]byte(`invalid json`)))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-1"}})

			h := SaveDashboardPassword(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("expected status 401, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("jwt without dashboardId is not rejected with 401", func(t *testing.T) {
			token := createUserToken()
			req := httptest.NewRequest(http.MethodPut, "/api/dashboards/dash-1/password", bytes.NewReader([]byte(`invalid json`)))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-1"}})

			h := SaveDashboardPassword(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code == http.StatusUnauthorized {
				t.Errorf("expected non-401 status, got %d: %s", rec.Code, rec.Body.String())
			}
			if rec.Code != http.StatusBadRequest {
				t.Errorf("expected status 400 (binding error), got %d: %s", rec.Code, rec.Body.String())
			}
		})
	})

	t.Run("SaveDashboardQuery", func(t *testing.T) {
		t.Run("jwt with dashboardId is rejected with 401", func(t *testing.T) {
			token := createDashboardScopedToken("dash-456")
			req := httptest.NewRequest(http.MethodPut, "/api/dashboards/dash-1/queries/1", bytes.NewReader([]byte(`invalid json`)))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-1"}, {Name: "query_id", Value: "1"}})

			h := SaveDashboardQuery(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("expected status 401, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("jwt without dashboardId is not rejected with 401", func(t *testing.T) {
			token := createUserToken()
			req := httptest.NewRequest(http.MethodPut, "/api/dashboards/dash-1/queries/1", bytes.NewReader([]byte(`invalid json`)))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-1"}, {Name: "query_id", Value: "1"}})

			h := SaveDashboardQuery(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code == http.StatusUnauthorized {
				t.Errorf("expected non-401 status, got %d: %s", rec.Code, rec.Body.String())
			}
			if rec.Code != http.StatusBadRequest {
				t.Errorf("expected status 400 (binding error), got %d: %s", rec.Code, rec.Body.String())
			}
		})
	})

	t.Run("DeleteDashboard", func(t *testing.T) {
		t.Run("jwt with dashboardId is rejected with 401", func(t *testing.T) {
			token := createDashboardScopedToken("dash-456")
			req := httptest.NewRequest(http.MethodDelete, "/api/dashboards/dash-1", nil)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-1"}})

			h := DeleteDashboard(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("expected status 401, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("jwt without dashboardId is not rejected with 401", func(t *testing.T) {
			token := createUserToken()
			req := httptest.NewRequest(http.MethodDelete, "/api/dashboards/dash-1", nil)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-1"}})

			h := DeleteDashboard(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code == http.StatusUnauthorized {
				t.Errorf("expected non-401 status, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	})

	t.Run("GetDashboard", func(t *testing.T) {
		t.Run("jwt with mismatched dashboardId is rejected with 401", func(t *testing.T) {
			token := createDashboardScopedToken("dash-allowed")
			req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-other", nil)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-other"}})

			h := GetDashboard(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("expected status 401 for mismatched dashboardId, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("jwt with matching dashboardId is not rejected with 401", func(t *testing.T) {
			token := createDashboardScopedToken("dash-allowed")
			req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-allowed", nil)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-allowed"}})

			h := GetDashboard(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code == http.StatusUnauthorized {
				t.Errorf("expected non-401 status for matching dashboardId, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("jwt without dashboardId is not rejected with 401", func(t *testing.T) {
			token := createUserToken()
			req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-allowed", nil)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-allowed"}})

			h := GetDashboard(app)
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code == http.StatusUnauthorized {
				t.Errorf("expected non-401 status for user token without dashboardId, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	})

	t.Run("RequestDashboardDownload", func(t *testing.T) {
		t.Run("jwt with mismatched dashboardId for csv is rejected with 401", func(t *testing.T) {
			token := createDashboardScopedToken("dash-allowed")
			req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-other/download/report.csv", nil)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-other"}, {Name: "filename", Value: "report.csv"}})

			h := RequestDashboardDownload(app, "http://localhost:8080", "2006-01-02")
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("expected status 401 for mismatched dashboardId, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("jwt with matching dashboardId for csv is not rejected with 401", func(t *testing.T) {
			token := createDashboardScopedToken("dash-allowed")
			req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-allowed/download/report.csv", nil)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-allowed"}, {Name: "filename", Value: "report.csv"}})

			h := RequestDashboardDownload(app, "http://localhost:8080", "2006-01-02")
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code == http.StatusUnauthorized {
				t.Errorf("expected non-401 status for matching dashboardId, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("jwt without dashboardId is not rejected with 401", func(t *testing.T) {
			token := createUserToken()
			req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-other/download/report.csv", nil)
			rec := httptest.NewRecorder()
			c := newContextWithUser(e, req, rec, token)
			c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-other"}, {Name: "filename", Value: "report.csv"}})

			h := RequestDashboardDownload(app, "http://localhost:8080", "2006-01-02")
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code == http.StatusUnauthorized {
				t.Errorf("expected non-401 status for user token without dashboardId, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	})

	t.Run("DownloadFileByKey", func(t *testing.T) {
		t.Run("jwt without dashboardId in intent is rejected with 401", func(t *testing.T) {
			token := createUserToken()
			signedJWT := signToken(token, app.JWTSecret)

			intent := DownloadIntent{
				Type:        "csv",
				DashboardID: "dash-target",
				QueryID:     -1,
				JWTToken:    signedJWT,
			}
			intentJSON, _ := json.Marshal(intent)
			_, _ = app.DownloadsKv.Put(context.Background(), "dl-key-1", intentJSON)

			req := httptest.NewRequest(http.MethodGet, "/api/download/dl-key-1/report.csv", nil)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetPathValues(echo.PathValues{{Name: "key", Value: "dl-key-1"}, {Name: "filename", Value: "report.csv"}})

			h := DownloadFileByKey(app, "http://localhost:8080", "2006-01-02")
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("expected status 401, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("jwt with mismatched dashboardId in intent is rejected with 401", func(t *testing.T) {
			token := createDashboardScopedToken("dash-other")
			signedJWT := signToken(token, app.JWTSecret)

			intent := DownloadIntent{
				Type:        "csv",
				DashboardID: "dash-target",
				QueryID:     -1,
				JWTToken:    signedJWT,
			}
			intentJSON, _ := json.Marshal(intent)
			_, _ = app.DownloadsKv.Put(context.Background(), "dl-key-2", intentJSON)

			req := httptest.NewRequest(http.MethodGet, "/api/download/dl-key-2/report.csv", nil)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetPathValues(echo.PathValues{{Name: "key", Value: "dl-key-2"}, {Name: "filename", Value: "report.csv"}})

			h := DownloadFileByKey(app, "http://localhost:8080", "2006-01-02")
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("expected status 401, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("jwt with matching dashboardId in intent is not rejected with 401", func(t *testing.T) {
			token := createDashboardScopedToken("dash-target")
			signedJWT := signToken(token, app.JWTSecret)

			intent := DownloadIntent{
				Type:        "csv",
				DashboardID: "dash-target",
				QueryID:     -1,
				JWTToken:    signedJWT,
			}
			intentJSON, _ := json.Marshal(intent)
			_, _ = app.DownloadsKv.Put(context.Background(), "dl-key-3", intentJSON)

			req := httptest.NewRequest(http.MethodGet, "/api/download/dl-key-3/report.csv", nil)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetPathValues(echo.PathValues{{Name: "key", Value: "dl-key-3"}, {Name: "filename", Value: "report.csv"}})

			h := DownloadFileByKey(app, "http://localhost:8080", "2006-01-02")
			if err := h(c); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if rec.Code == http.StatusUnauthorized {
				t.Errorf("expected non-401 status for matching dashboardId, got %d: %s", rec.Code, rec.Body.String())
			}
		})

		t.Run("jwt missing exp or using HS384 in intent is rejected with 401", func(t *testing.T) {
			noExpTok := createDashboardScopedToken("dash-target")
			delete(noExpTok.Claims.(jwt.MapClaims), "exp")
			noExpSigned, err := noExpTok.SignedString(app.JWTSecret)
			if err != nil {
				t.Fatalf("sign failed: %v", err)
			}
			hs384Claims := jwt.MapClaims{}
			for k, v := range createDashboardScopedToken("dash-target").Claims.(jwt.MapClaims) {
				hs384Claims[k] = v
			}
			hs384Tok := jwt.NewWithClaims(jwt.SigningMethodHS384, hs384Claims)
			hs384Signed, err := hs384Tok.SignedString(app.JWTSecret)
			if err != nil {
				t.Fatalf("sign failed: %v", err)
			}

			for idx, badJWT := range []string{noExpSigned, hs384Signed} {
				key := "dl-bad-jwt-" + string(rune('0'+idx))
				intentJSON, _ := json.Marshal(DownloadIntent{
					Type:        "csv",
					DashboardID: "dash-target",
					QueryID:     -1,
					JWTToken:    badJWT,
				})
				_, _ = app.DownloadsKv.Put(context.Background(), key, intentJSON)

				req := httptest.NewRequest(http.MethodGet, "/api/download/"+key+"/report.csv", nil)
				rec := httptest.NewRecorder()
				c := e.NewContext(req, rec)
				c.SetPathValues(echo.PathValues{{Name: "key", Value: key}, {Name: "filename", Value: "report.csv"}})

				if err := DownloadFileByKey(app, "http://localhost:8080", "2006-01-02")(c); err != nil {
					t.Fatalf("handler failed: %v", err)
				}
				if rec.Code != http.StatusUnauthorized {
					t.Errorf("case %d: expected 401, got %d: %s", idx, rec.Code, rec.Body.String())
				}
			}
		})

		t.Run("null or non-map variables and non-string dashboardId do not panic", func(t *testing.T) {
			// GetDashboard with variables: null
			tokNullVars := createUserToken()
			tokNullVars.Claims.(jwt.MapClaims)["variables"] = nil
			reqGet := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-nonexistent", nil)
			recGet := httptest.NewRecorder()
			cGet := newContextWithUser(e, reqGet, recGet, tokNullVars)
			cGet.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-nonexistent"}})
			if err := GetDashboard(app)(cGet); err != nil {
				t.Fatalf("GetDashboard failed: %v", err)
			}
			if recGet.Code != http.StatusNotFound {
				t.Errorf("expected 404 for nonexistent dashboard with null variables, got %d", recGet.Code)
			}

			// RequestDashboardDownload with non-string dashboardId returns 401 without panicking
			tokBadID := createUserToken()
			tokBadID.Claims.(jwt.MapClaims)["dashboardId"] = 12345
			tokBadID.Claims.(jwt.MapClaims)["variables"] = nil
			reqDl := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-other/download/report.pdf", nil)
			recDl := httptest.NewRecorder()
			cDl := newContextWithUser(e, reqDl, recDl, tokBadID)
			cDl.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-other"}, {Name: "filename", Value: "report.pdf"}})
			if err := RequestDashboardDownload(app, "http://localhost:8080", "2006-01-02")(cDl); err != nil {
				t.Fatalf("RequestDashboardDownload failed: %v", err)
			}
			if recDl.Code != http.StatusUnauthorized {
				t.Errorf("expected 401 for non-string dashboardId, got %d", recDl.Code)
			}

			// streamFile (DownloadFileByKey) with variables: null does not panic
			tokStream := createDashboardScopedToken("dash-nonexistent")
			tokStream.Claims.(jwt.MapClaims)["variables"] = nil
			signedStream := signToken(tokStream, app.JWTSecret)
			intentJSON, _ := json.Marshal(DownloadIntent{
				Type:        "csv",
				DashboardID: "dash-nonexistent",
				QueryID:     0,
				JWTToken:    signedStream,
			})
			_, _ = app.DownloadsKv.Put(context.Background(), "dl-null-vars", intentJSON)
			reqStream := httptest.NewRequest(http.MethodGet, "/api/download/dl-null-vars/report.csv", nil)
			recStream := httptest.NewRecorder()
			cStream := e.NewContext(reqStream, recStream)
			cStream.SetPathValues(echo.PathValues{{Name: "key", Value: "dl-null-vars"}, {Name: "filename", Value: "report.csv"}})
			if err := DownloadFileByKey(app, "http://localhost:8080", "2006-01-02")(cStream); err != nil {
				t.Fatalf("DownloadFileByKey failed: %v", err)
			}
			if recStream.Code == http.StatusUnauthorized {
				t.Errorf("expected non-401 for valid token with null variables, got %d", recStream.Code)
			}
		})
	})
}

func TestDashboard_RenderModeVariable(t *testing.T) {
	e := echo.New()
	app := setupTestApp(t)

	now := time.Now().UTC()
	_, err := app.Sqlite.Exec(`
		INSERT INTO apps (id, name, content, created_at, updated_at, visibility, type)
		VALUES ('dash-render-mode', 'Render Mode Dash', 'SELECT getvariable(''_shaper_render_mode'') AS mode;', ?, ?, 'public', 'dashboard')
	`, now, now)
	if err != nil {
		t.Fatalf("failed to seed dashboard: %v", err)
	}

	t.Run("GetDashboard defaults _shaper_render_mode to interactive and ignores spoofed variable", func(t *testing.T) {
		tok := createDashboardScopedToken("dash-render-mode")
		tok.Claims.(jwt.MapClaims)["variables"] = map[string]any{
			"_shaper_render_mode": "pdf",
		}
		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-render-mode", nil)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, tok)
		c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-render-mode"}})

		if err := GetDashboard(app)(c); err != nil {
			t.Fatalf("GetDashboard failed: %v", err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var res struct {
			Sections []struct {
				Queries []struct {
					Rows [][]any `json:"rows"`
				} `json:"queries"`
			} `json:"sections"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		if got := res.Sections[0].Queries[0].Rows[0][0]; got != "interactive" {
			t.Errorf("expected mode 'interactive', got %v", got)
		}
	})

	t.Run("GetDashboard uses renderMode claim from download JWT", func(t *testing.T) {
		tok := createDashboardScopedToken("dash-render-mode")
		tok.Claims.(jwt.MapClaims)["renderMode"] = "pdf"
		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-render-mode", nil)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, tok)
		c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-render-mode"}})

		if err := GetDashboard(app)(c); err != nil {
			t.Fatalf("GetDashboard failed: %v", err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var res struct {
			Sections []struct {
				Queries []struct {
					Rows [][]any `json:"rows"`
				} `json:"queries"`
			} `json:"sections"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		if got := res.Sections[0].Queries[0].Rows[0][0]; got != "pdf" {
			t.Errorf("expected mode 'pdf', got %v", got)
		}
	})

	t.Run("RequestDashboardDownload embeds renderMode claim in download JWT", func(t *testing.T) {
		tok := createDashboardScopedToken("dash-render-mode")
		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-render-mode/download/report.pdf?mode=url", nil)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, tok)
		c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-render-mode"}, {Name: "filename", Value: "report.pdf"}})

		if err := RequestDashboardDownload(app, "http://localhost:8080", "2006-01-02")(c); err != nil {
			t.Fatalf("RequestDashboardDownload failed: %v", err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		// URL format: /api/download/<key>/report.pdf
		parts := bytes.Split([]byte(resp.URL), []byte("/"))
		key := string(parts[len(parts)-2])
		entry, err := app.DownloadsKv.Get(context.Background(), key)
		if err != nil {
			t.Fatalf("failed to get download intent from KV: %v", err)
		}
		var intent DownloadIntent
		if err := json.Unmarshal(entry.Value(), &intent); err != nil {
			t.Fatalf("failed to unmarshal intent: %v", err)
		}
		parsed, err := jwt.Parse(intent.JWTToken, func(t *jwt.Token) (any, error) {
			return app.JWTSecret, nil
		})
		if err != nil || !parsed.Valid {
			t.Fatalf("failed to parse download JWT: %v", err)
		}
		claims := parsed.Claims.(jwt.MapClaims)
		if claims["renderMode"] != "pdf" {
			t.Errorf("expected renderMode 'pdf' in download JWT, got %v", claims["renderMode"])
		}
	})

	t.Run("CSV download sets _shaper_render_mode to csv", func(t *testing.T) {
		tok := createDashboardScopedToken("dash-render-mode")
		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-render-mode/download/report.csv", nil)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, tok)
		c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-render-mode"}, {Name: "filename", Value: "report.csv"}})

		if err := RequestDashboardDownload(app, "http://localhost:8080", "2006-01-02")(c); err != nil {
			t.Fatalf("RequestDashboardDownload failed: %v", err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		expected := "mode\ncsv\n"
		if rec.Body.String() != expected {
			t.Errorf("expected CSV %q, got %q", expected, rec.Body.String())
		}
	})
}

func TestDashboard_NoCustomSQL(t *testing.T) {
	e := echo.New()
	app := setupTestApp(t)
	app.NoCustomSQL = true

	token := createUserToken()

	t.Run("CreateDashboard blocks temporary dashboard", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/dashboards", bytes.NewReader([]byte(`{"content":"SELECT 1","temporary":true}`)))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, token)

		if err := CreateDashboard(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusForbidden {
			t.Errorf("expected 403, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("CreateDashboard blocks permanent dashboard", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/dashboards", bytes.NewReader([]byte(`{"name":"Test","content":"SELECT 1","path":"/"}`)))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, token)

		if err := CreateDashboard(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusForbidden {
			t.Errorf("expected 403, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("SaveDashboardQuery blocks temporary dashboard", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/dashboards/shaper-tmp.abc/query", bytes.NewReader([]byte(`{"content":"SELECT 2"}`)))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, token)
		c.SetPathValues(echo.PathValues{{Name: "id", Value: "shaper-tmp.abc"}})

		if err := SaveDashboardQuery(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusForbidden {
			t.Errorf("expected 403, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("GetDashboard blocks temporary dashboard", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/shaper-tmp.abc", nil)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, token)
		c.SetPathValues(echo.PathValues{{Name: "id", Value: "shaper-tmp.abc"}})

		if err := GetDashboard(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusForbidden {
			t.Errorf("expected 403, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("GetDashboardInfo blocks temporary dashboard", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/shaper-tmp.abc/info", nil)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, token)
		c.SetPathValues(echo.PathValues{{Name: "id", Value: "shaper-tmp.abc"}})

		if err := GetDashboardInfo(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusForbidden {
			t.Errorf("expected 403, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("RequestDashboardDownload blocks temporary dashboard", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/shaper-tmp.abc/download/report.csv", nil)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, token)
		c.SetPathValues(echo.PathValues{{Name: "id", Value: "shaper-tmp.abc"}, {Name: "filename", Value: "report.csv"}})

		if err := RequestDashboardDownload(app, "http://localhost:8080", "2006-01-02")(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusForbidden {
			t.Errorf("expected 403, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("DownloadSQL blocks custom SQL download", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/download/report.csv", bytes.NewReader([]byte(`{"sql":"SELECT 1"}`)))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, token)
		c.SetPathValues(echo.PathValues{{Name: "filename", Value: "report.csv"}})

		if err := DownloadSQL(app, "http://localhost:8080", "2006-01-02")(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusForbidden {
			t.Errorf("expected 403, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("GetDashboardStatus returns 404 for temporary dashboard", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/public/shaper-tmp.abc/status", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetPathValues(echo.PathValues{{Name: "id", Value: "shaper-tmp.abc"}})

		if err := GetDashboardStatus(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusNotFound {
			t.Errorf("expected 404, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("dashboard-scoped JWT for different dashboard gets 401 before 403", func(t *testing.T) {
		scopedTok := createDashboardScopedToken("dash-other")
		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/shaper-tmp.abc", nil)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, scopedTok)
		c.SetPathValues(echo.PathValues{{Name: "id", Value: "shaper-tmp.abc"}})

		if err := GetDashboard(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected 401, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("DownloadFileByKey rejects pre-existing tmp intent after JWT validation", func(t *testing.T) {
		app.DownloadsKv = &MockKV{data: make(map[string][]byte)}
		validTok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"dashboardId": "shaper-tmp.abc",
			"exp":         time.Now().Add(time.Hour).Unix(),
		})
		signedValid, _ := validTok.SignedString(app.JWTSecret)

		intentBytes, _ := json.Marshal(DownloadIntent{
			Type:        "csv",
			DashboardID: "shaper-tmp.abc",
			QueryID:     -1,
			JWTToken:    signedValid,
		})
		_, _ = app.DownloadsKv.Put(context.Background(), "valid-tmp-key", intentBytes)

		req := httptest.NewRequest(http.MethodGet, "/api/download/valid-tmp-key/out.csv", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetPathValues(echo.PathValues{{Name: "key", Value: "valid-tmp-key"}, {Name: "filename", Value: "out.csv"}})

		if err := DownloadFileByKey(app, "http://localhost:8080", "2006-01-02")(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusForbidden {
			t.Errorf("expected 403 for valid tmp download intent, got %d: %s", rec.Code, rec.Body.String())
		}

		// Expired JWT on tmp intent must return 401 (auth check runs before NoCustomSQL check)
		expiredTok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"dashboardId": "shaper-tmp.abc",
			"exp":         time.Now().Add(-time.Hour).Unix(),
		})
		signedExpired, _ := expiredTok.SignedString(app.JWTSecret)
		expiredIntentBytes, _ := json.Marshal(DownloadIntent{
			Type:        "csv",
			DashboardID: "shaper-tmp.abc",
			QueryID:     -1,
			JWTToken:    signedExpired,
		})
		_, _ = app.DownloadsKv.Put(context.Background(), "expired-tmp-key", expiredIntentBytes)

		reqExp := httptest.NewRequest(http.MethodGet, "/api/download/expired-tmp-key/out.csv", nil)
		recExp := httptest.NewRecorder()
		cExp := e.NewContext(reqExp, recExp)
		cExp.SetPathValues(echo.PathValues{{Name: "key", Value: "expired-tmp-key"}, {Name: "filename", Value: "out.csv"}})

		if err := DownloadFileByKey(app, "http://localhost:8080", "2006-01-02")(cExp); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if recExp.Code != http.StatusUnauthorized {
			t.Errorf("expected 401 for expired tmp download intent, got %d: %s", recExp.Code, recExp.Body.String())
		}
	})
}

func TestDashboard_NoEditAllowsTemporaryDashboards(t *testing.T) {
	e := echo.New()
	app := setupTestApp(t)
	app.NoEdit = true
	app.NoCustomSQL = false
	app.TmpDashboardsKv = &MockKV{data: make(map[string][]byte)}

	token := createUserToken()

	t.Run("temporary dashboard create and update succeed under NoEdit", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/dashboards", bytes.NewReader([]byte(`{"content":"SELECT 1","temporary":true}`)))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, token)

		if err := CreateDashboard(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
		}
		var created struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &created)

		reqUpd := httptest.NewRequest(http.MethodPost, "/api/dashboards/"+created.ID+"/query", bytes.NewReader([]byte(`{"content":"SELECT 2"}`)))
		reqUpd.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recUpd := httptest.NewRecorder()
		cUpd := newContextWithUser(e, reqUpd, recUpd, token)
		cUpd.SetPathValues(echo.PathValues{{Name: "id", Value: created.ID}})

		if err := SaveDashboardQuery(app)(cUpd); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if recUpd.Code != http.StatusOK {
			t.Fatalf("expected 200 updating temporary dashboard under NoEdit, got %d: %s", recUpd.Code, recUpd.Body.String())
		}
	})

	t.Run("permanent dashboard create is still blocked under NoEdit", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/dashboards", bytes.NewReader([]byte(`{"name":"Perm","content":"SELECT 1","path":"/"}`)))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, token)

		if err := CreateDashboard(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusForbidden {
			t.Errorf("expected 403, got %d: %s", rec.Code, rec.Body.String())
		}
	})
}

func TestDashboard_QueryResultSizeAndTimeLimits(t *testing.T) {
	e := echo.New()
	app := setupTestApp(t)

	now := time.Now().UTC()
	_, err := app.Sqlite.Exec(`
		INSERT INTO apps (id, name, content, created_at, updated_at, visibility, type) VALUES
			('dash-big', 'Big Dash', 'SELECT repeat(''A'', 4096) AS payload;', ?, ?, 'public', 'dashboard'),
			('dash-many', 'Many Rows', 'SELECT range AS id FROM range(10);', ?, ?, 'public', 'dashboard'),
			('dash-slow', 'Slow Dash', 'SELECT count(*) AS n FROM range(20000000) a, range(20000000) b WHERE (a.range + b.range) % 997 = 0;', ?, ?, 'public', 'dashboard')
	`, now, now, now, now, now, now)
	if err != nil {
		t.Fatalf("failed to seed dashboards: %v", err)
	}

	t.Run("GetDashboard returns 413 when result exceeds QueryMaxBytes", func(t *testing.T) {
		limited := *app
		limited.QueryMaxBytes = 512

		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-big", nil)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, createDashboardScopedToken("dash-big"))
		c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-big"}})

		if err := GetDashboard(&limited)(c); err != nil {
			t.Fatalf("GetDashboard failed: %v", err)
		}
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("expected 413, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("GetDashboard returns 408 when query exceeds QueryTimeout", func(t *testing.T) {
		timed := *app
		timed.QueryTimeout = 50 * time.Millisecond

		req := httptest.NewRequest(http.MethodGet, "/api/dashboards/dash-slow", nil)
		rec := httptest.NewRecorder()
		c := newContextWithUser(e, req, rec, createDashboardScopedToken("dash-slow"))
		c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-slow"}})

		if err := GetDashboard(&timed)(c); err != nil {
			t.Fatalf("GetDashboard failed: %v", err)
		}
		if rec.Code != http.StatusRequestTimeout {
			t.Errorf("expected 408, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("Download returns 413 on byte/row limit and 408 on timeout", func(t *testing.T) {
		limited := *app
		limited.DownloadMaxBytes = 256
		limited.DownloadMaxRows = 5
		limited.DownloadTimeout = 50 * time.Millisecond

		for _, tc := range []struct {
			name     string
			dashID   string
			filename string
			wantCode int
		}{
			{"csv big row", "dash-big", "big.csv", http.StatusRequestEntityTooLarge},
			{"json big row", "dash-big", "big.json", http.StatusRequestEntityTooLarge},
			{"xlsx big row", "dash-big", "big.xlsx", http.StatusRequestEntityTooLarge},
			{"xlsx too many rows", "dash-many", "many.xlsx", http.StatusRequestEntityTooLarge},
			{"csv timeout", "dash-slow", "slow.csv", http.StatusRequestTimeout},
			{"xlsx timeout", "dash-slow", "slow.xlsx", http.StatusRequestTimeout},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/dashboards/"+tc.dashID+"/download/"+tc.filename, nil)
				rec := httptest.NewRecorder()
				c := newContextWithUser(e, req, rec, createDashboardScopedToken(tc.dashID))
				c.SetPathValues(echo.PathValues{{Name: "id", Value: tc.dashID}, {Name: "filename", Value: tc.filename}})

				if err := RequestDashboardDownload(&limited, "http://localhost:8080", "2006-01-02")(c); err != nil {
					t.Fatalf("RequestDashboardDownload failed: %v", err)
				}
				if rec.Code != tc.wantCode {
					t.Errorf("%s: expected %d, got %d: %s", tc.name, tc.wantCode, rec.Code, rec.Body.String())
				}
				if cd := rec.Header().Get(echo.HeaderContentDisposition); cd != "" {
					t.Errorf("%s: expected Content-Disposition to be cleared on error, got %q", tc.name, cd)
				}
			})
		}

		// Mid-stream row/byte limit failure must NOT append JSON error onto already-committed CSV/JSON stream
		for _, tc := range []struct {
			name     string
			dashID   string
			filename string
		}{
			{"csv mid-stream too many rows", "dash-many", "many.csv"},
			{"json mid-stream too many rows", "dash-many", "many.json"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/dashboards/"+tc.dashID+"/download/"+tc.filename, nil)
				rec := httptest.NewRecorder()
				c := newContextWithUser(e, req, rec, createDashboardScopedToken(tc.dashID))
				c.SetPathValues(echo.PathValues{{Name: "id", Value: tc.dashID}, {Name: "filename", Value: tc.filename}})

				err := RequestDashboardDownload(&limited, "http://localhost:8080", "2006-01-02")(c)
				if err == nil {
					t.Fatalf("%s: expected mid-stream error, got nil", tc.name)
				}
				resp, unwrapErr := echo.UnwrapResponse(c.Response())
				if unwrapErr != nil || !resp.Committed {
					t.Errorf("%s: expected response to be marked Committed after streaming started", tc.name)
				}
				if bytes.Contains(rec.Body.Bytes(), []byte(`"error"`)) {
					t.Errorf("%s: JSON error payload must not be appended to committed stream: %s", tc.name, rec.Body.String())
				}
				if int64(rec.Body.Len()) > limited.DownloadMaxBytes {
					t.Errorf("%s: committed stream exceeded DownloadMaxBytes (%d > %d)", tc.name, rec.Body.Len(), limited.DownloadMaxBytes)
				}
			})
		}
	})
}

func TestTemporaryDashboardQuotaAndDeleteLifecycle(t *testing.T) {
	e := echo.New()
	app := setupTestApp(t)
	app.NoEdit = true
	app.NoCustomSQL = false
	mockKV := &MockKV{data: make(map[string][]byte)}
	app.TmpDashboardsKv = mockKV

	keyA := &core.Actor{Type: core.ActorAPIKey, ID: "key-preview-a"}
	keyB := &core.Actor{Type: core.ActorAPIKey, ID: "key-preview-b"}

	createTmp := func(actor *core.Actor) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/api/dashboards", bytes.NewReader([]byte(`{"name":"tmp","content":"SELECT 1","temporary":true}`)))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req = req.WithContext(core.ContextWithActor(req.Context(), actor))
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		if err := CreateDashboard(app)(c); err != nil {
			t.Fatalf("CreateDashboard failed: %v", err)
		}
		var out struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out.ID
	}

	// Fill keyA's per-caller quota
	var firstID, secondID string
	for i := 0; i < core.MaxTmpDashboardsPerActor; i++ {
		code, id := createTmp(keyA)
		if code != http.StatusCreated {
			t.Fatalf("expected 201 on tmp dashboard %d, got %d", i+1, code)
		}
		if i == 0 {
			firstID = id
		} else if i == 1 {
			secondID = id
		}
	}

	// Next creation by keyA succeeds by auto-evicting keyA's oldest temporary dashboard (firstID)
	code, newestID := createTmp(keyA)
	if code != http.StatusCreated || newestID == "" {
		t.Fatalf("expected 201 with auto-eviction when actor exceeds MaxTmpDashboardsPerActor, got %d", code)
	}
	if _, exists := mockKV.data[firstID]; exists {
		t.Fatalf("expected oldest tmp dashboard %s to be auto-evicted", firstID)
	}
	if _, exists := mockKV.data[secondID]; !exists {
		t.Fatalf("expected second tmp dashboard %s to still exist", secondID)
	}
	if len(mockKV.data) != core.MaxTmpDashboardsPerActor {
		t.Fatalf("expected KV count to remain capped at %d, got %d", core.MaxTmpDashboardsPerActor, len(mockKV.data))
	}

	// keyB still has its own quota and can create a temporary dashboard without being evicted by keyA
	codeB, idB := createTmp(keyB)
	if codeB != http.StatusCreated || idB == "" {
		t.Fatalf("expected keyB to create tmp dashboard independently, got %d", codeB)
	}

	// keyB cannot delete or overwrite keyA's temporary dashboard (403)
	reqDelOther := httptest.NewRequest(http.MethodDelete, "/api/dashboards/"+secondID, nil)
	reqDelOther = reqDelOther.WithContext(core.ContextWithActor(reqDelOther.Context(), keyB))
	recDelOther := httptest.NewRecorder()
	cDelOther := e.NewContext(reqDelOther, recDelOther)
	cDelOther.SetPathValues(echo.PathValues{{Name: "id", Value: secondID}})
	if err := DeleteDashboard(app)(cDelOther); err != nil {
		t.Fatalf("DeleteDashboard failed: %v", err)
	}
	if recDelOther.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when keyB deletes keyA's tmp dashboard, got %d", recDelOther.Code)
	}

	// keyA cannot delete a persistent dashboard (403)
	reqDelPersist := httptest.NewRequest(http.MethodDelete, "/api/dashboards/dash-1", nil)
	reqDelPersist = reqDelPersist.WithContext(core.ContextWithActor(reqDelPersist.Context(), keyA))
	recDelPersist := httptest.NewRecorder()
	cDelPersist := e.NewContext(reqDelPersist, recDelPersist)
	cDelPersist.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-1"}})
	if err := DeleteDashboard(app)(cDelPersist); err != nil {
		t.Fatalf("DeleteDashboard failed: %v", err)
	}
	if recDelPersist.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when API key deletes persistent dashboard, got %d", recDelPersist.Code)
	}

	// keyA deletes its own temporary dashboard (200)
	reqDelOwn := httptest.NewRequest(http.MethodDelete, "/api/dashboards/"+secondID, nil)
	reqDelOwn = reqDelOwn.WithContext(core.ContextWithActor(reqDelOwn.Context(), keyA))
	recDelOwn := httptest.NewRecorder()
	cDelOwn := e.NewContext(reqDelOwn, recDelOwn)
	cDelOwn.SetPathValues(echo.PathValues{{Name: "id", Value: secondID}})
	if err := DeleteDashboard(app)(cDelOwn); err != nil {
		t.Fatalf("DeleteDashboard failed: %v", err)
	}
	if recDelOwn.Code != http.StatusOK {
		t.Fatalf("expected 200 when keyA deletes own tmp dashboard, got %d: %s", recDelOwn.Code, recDelOwn.Body.String())
	}

	// Oversized single temporary dashboard exceeding MaxTmpDashboardValueSize is rejected with 429
	bigBody, _ := json.Marshal(map[string]any{
		"name":      "too-big",
		"content":   string(bytes.Repeat([]byte("A"), core.MaxTmpDashboardValueSize+1)),
		"temporary": true,
	})
	reqBig := httptest.NewRequest(http.MethodPost, "/api/dashboards", bytes.NewReader(bigBody))
	reqBig.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	reqBig = reqBig.WithContext(core.ContextWithActor(reqBig.Context(), keyA))
	recBig := httptest.NewRecorder()
	cBig := e.NewContext(reqBig, recBig)
	if err := CreateDashboard(app)(cBig); err != nil {
		t.Fatalf("CreateDashboard failed: %v", err)
	}
	if recBig.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for oversized single tmp dashboard, got %d", recBig.Code)
	}
}

func TestSaveDashboardPassword_MinimumLength(t *testing.T) {
	e := echo.New()
	app := setupTestApp(t)
	token := createUserToken()

	req := httptest.NewRequest(http.MethodPost, "/api/dashboards/dash-1/password", bytes.NewReader([]byte(`{"password":"short"}`)))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := newContextWithUser(e, req, rec, token)
	c.SetPathValues(echo.PathValues{{Name: "id", Value: "dash-1"}})

	if err := SaveDashboardPassword(app)(c); err != nil {
		t.Fatalf("handler failed: %v", err)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for short share password, got %d: %s", rec.Code, rec.Body.String())
	}
}
