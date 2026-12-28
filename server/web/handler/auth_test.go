// SPDX-License-Identifier: MPL-2.0

package handler

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"shaper/server/core"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v4"
	"golang.org/x/crypto/bcrypt"
)

func TestTokenAuth_DashboardIDRestriction(t *testing.T) {
	e := echo.New()
	app := setupTestApp(t)
	secret := app.JWTSecret
	pwdRev := core.ComputePasswordRevision("test-password-hash")

	// Seed user-123 and session-123 for tests in this suite
	if _, err := app.Sqlite.Exec(`
		INSERT INTO users (id, email, name, password_hash, created_at, updated_at)
		VALUES ('user-123', 'user123@example.com', 'User 123', 'test-password-hash', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
		INSERT INTO sessions (id, user_id, hash, salt, created_at)
		VALUES ('session-123', 'user-123', 'hash123', 'salt123', CURRENT_TIMESTAMP);
	`); err != nil {
		t.Fatalf("failed to seed user-123: %v", err)
	}

	// Helper to create a signed JWT
	createJWT := func(claims jwt.MapClaims) string {
		if _, hasUser := claims["userId"]; hasUser {
			if _, hasSession := claims["sessionId"]; !hasSession {
				claims["sessionId"] = "session-123"
			}
			if _, hasPwdRev := claims["pwdRev"]; !hasPwdRev {
				claims["pwdRev"] = pwdRev
			}
		}
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		signed, err := token.SignedString(secret)
		if err != nil {
			t.Fatalf("failed to sign token: %v", err)
		}
		return signed
	}

	// Helper to parse returned JWT
	parseJWT := func(tokenStr string) jwt.MapClaims {
		token, err := jwt.Parse(tokenStr, func(t *jwt.Token) (any, error) {
			return secret, nil
		})
		if err != nil || !token.Valid {
			t.Fatalf("failed to parse returned token: %v", err)
		}
		return token.Claims.(jwt.MapClaims)
	}

	t.Run("jwt header without dashboardId is allowed", func(t *testing.T) {
		tokenStr := createJWT(jwt.MapClaims{
			"userId": "user-123",
			"exp":    time.Now().Add(time.Hour).Unix(),
		})

		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", nil)
		req.Header.Set("Authorization", "Bearer "+tokenStr)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := TokenAuth(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("jwt header with dashboardId is rejected", func(t *testing.T) {
		tokenStr := createJWT(jwt.MapClaims{
			"userId":      "user-123",
			"dashboardId": "dash-456",
			"exp":         time.Now().Add(time.Hour).Unix(),
		})

		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", nil)
		req.Header.Set("Authorization", "Bearer "+tokenStr)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := TokenAuth(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected status 401, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("jwt in body with dashboardId is rejected", func(t *testing.T) {
		tokenStr := createJWT(jwt.MapClaims{
			"userId":      "user-123",
			"dashboardId": "dash-456",
			"exp":         time.Now().Add(time.Hour).Unix(),
		})

		body, _ := json.Marshal(map[string]string{
			"token": tokenStr,
		})

		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := TokenAuth(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected status 401, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("jwt in body without dashboardId is allowed", func(t *testing.T) {
		tokenStr := createJWT(jwt.MapClaims{
			"userId": "user-123",
			"exp":    time.Now().Add(time.Hour).Unix(),
		})

		body, _ := json.Marshal(map[string]string{
			"token": tokenStr,
		})

		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := TokenAuth(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("standard JWT refresh preserves original exp time", func(t *testing.T) {
		origExp := time.Now().Add(30 * time.Minute).Unix()
		tokenStr := createJWT(jwt.MapClaims{
			"userId": "user-123",
			"exp":    origExp,
		})

		body, _ := json.Marshal(map[string]any{
			"variables": map[string]any{"city": "Berlin"},
		})

		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokenStr)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := TokenAuth(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
		}

		var res struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("failed to unmarshal json: %v", err)
		}
		claims := parseJWT(res.JWT)

		intExp := int64(claims["exp"].(float64))
		if intExp != origExp {
			t.Errorf("expected exp to be preserved as %d, got %d", origExp, intExp)
		}
	})

	t.Run("standard JWT refresh clears variables when empty variables object is passed", func(t *testing.T) {
		tokenStr := createJWT(jwt.MapClaims{
			"userId":    "user-123",
			"exp":       time.Now().Add(30 * time.Minute).Unix(),
			"variables": map[string]any{"city": "Berlin"},
		})

		body, _ := json.Marshal(map[string]any{
			"variables": map[string]any{},
		})

		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokenStr)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := TokenAuth(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
		}

		var res struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("failed to unmarshal json: %v", err)
		}
		claims := parseJWT(res.JWT)

		if vars, exists := claims["variables"]; exists && vars != nil {
			t.Errorf("expected variables claim to be deleted, got %v", vars)
		}
	})

	t.Run("standard JWT refresh clears variables when variables is null", func(t *testing.T) {
		tokenStr := createJWT(jwt.MapClaims{
			"userId":    "user-123",
			"exp":       time.Now().Add(30 * time.Minute).Unix(),
			"variables": map[string]any{"city": "Berlin"},
		})

		body := []byte(`{"variables": null}`)

		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokenStr)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := TokenAuth(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
		}

		var res struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("failed to unmarshal json: %v", err)
		}
		claims := parseJWT(res.JWT)

		if vars, exists := claims["variables"]; exists && vars != nil {
			t.Errorf("expected variables claim to be deleted, got %v", vars)
		}
	})

	t.Run("standard JWT refresh preserves variables when variables field is omitted", func(t *testing.T) {
		tokenStr := createJWT(jwt.MapClaims{
			"userId":    "user-123",
			"exp":       time.Now().Add(30 * time.Minute).Unix(),
			"variables": map[string]any{"city": "Berlin"},
		})

		body, _ := json.Marshal(map[string]any{})

		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokenStr)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := TokenAuth(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
		}

		var res struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("failed to unmarshal json: %v", err)
		}
		claims := parseJWT(res.JWT)

		vars, exists := claims["variables"]
		if !exists {
			t.Fatalf("expected variables claim to be preserved")
		}
		varsMap, ok := vars.(map[string]any)
		if !ok || varsMap["city"] != "Berlin" {
			t.Errorf("expected variables city=Berlin preserved, got %v", vars)
		}
	})

	t.Run("short-lived JWT can generate long-lived token", func(t *testing.T) {
		tokenStr := createJWT(jwt.MapClaims{
			"userId": "user-123",
			"exp":    time.Now().Add(time.Hour).Unix(),
		})

		body, _ := json.Marshal(map[string]any{
			"longLived": true,
		})

		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokenStr)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := TokenAuth(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
		}

		var res struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("failed to unmarshal json: %v", err)
		}
		claims := parseJWT(res.JWT)

		if claims["longLived"] != true {
			t.Errorf("expected longLived claim to be true")
		}
	})

	t.Run("long-lived JWT cannot generate another long-lived token", func(t *testing.T) {
		tokenStr := createJWT(jwt.MapClaims{
			"userId":    "user-123",
			"longLived": true,
			"exp":       time.Now().Add(30 * 24 * time.Hour).Unix(),
		})

		body, _ := json.Marshal(map[string]any{
			"longLived": true,
		})

		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokenStr)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := TokenAuth(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected status 401, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("long-lived token is rejected when dashboardId is set", func(t *testing.T) {
		tokenStr := createJWT(jwt.MapClaims{
			"userId": "user-123",
			"exp":    time.Now().Add(time.Hour).Unix(),
		})

		body, _ := json.Marshal(map[string]any{
			"dashboardId": "dash-456",
			"longLived":   true,
		})

		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokenStr)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := TokenAuth(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected status 400, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("long-lived token is rejected for API keys", func(t *testing.T) {
		apiKeyID := "embedkey1"
		apiKeyToken := "shaperkey." + apiKeyID + ".testsuffix1234567890123456789012"
		salt := "testsalt123456789012345678901234"
		mac := hmac.New(sha256.New, []byte(salt))
		mac.Write([]byte(apiKeyToken))
		hash := hex.EncodeToString(mac.Sum(nil))
		payloadBytes, _ := json.Marshal(core.CreateAPIKeyPayload{
			ID:          apiKeyID,
			Timestamp:   time.Now(),
			Name:        "Embed Key",
			Hash:        hash,
			Salt:        salt,
			Permissions: []string{core.PermissionGenerateJWT},
			CreatedBy:   "user:user-123",
		})
		core.HandleCreateAPIKey(app, payloadBytes)

		body, _ := json.Marshal(map[string]any{
			"token":       apiKeyToken,
			"dashboardId": "dash-456",
			"longLived":   true,
		})

		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		handler := TokenAuth(app)
		if err := handler(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected status 400 when API key requests longLived token, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("long-lived token is rejected for API key JWT in Authorization header", func(t *testing.T) {
		// Create an API key with jwt permission, but test JWT-header branch with no dashboardId
		// (ValidateAPIKeyActor now rejects unscoped apiKeyId JWTs with 401; also verify ActorNoAuth when LoginRequired=true is rejected)
		apiKeyJWT := createJWT(jwt.MapClaims{
			"apiKeyId": "embedkey1",
			"exp":      time.Now().Add(time.Hour).Unix(),
		})
		body, _ := json.Marshal(map[string]any{"longLived": true})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiKeyJWT)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		if err := TokenAuth(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected status 401 for unscoped API key JWT, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("long-lived token is rejected when session token in body includes dashboardId", func(t *testing.T) {
		sessID := "sess-ll-dash"
		sessToken := "shapersession." + sessID + ".testsuffix1234567890123456789012"
		salt := "testsalt123456789012345678901234"
		mac := hmac.New(sha256.New, []byte(salt))
		mac.Write([]byte(sessToken))
		sessHash := hex.EncodeToString(mac.Sum(nil))
		if _, err := app.Sqlite.Exec(
			`INSERT INTO sessions (id, user_id, hash, salt, created_at) VALUES (?, 'user-123', ?, ?, ?)`,
			sessID, sessHash, salt, time.Now().UTC(),
		); err != nil {
			t.Fatalf("failed to insert session: %v", err)
		}

		body, _ := json.Marshal(map[string]any{
			"token":       sessToken,
			"dashboardId": "dash-456",
			"longLived":   true,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		if err := TokenAuth(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected status 400 when session token requests longLived with dashboardId, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("JWT missing exp or signed with HS512 is rejected", func(t *testing.T) {
		noExpTok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"userId":    "user-123",
			"sessionId": "session-123",
			"pwdRev":    pwdRev,
		})
		noExpJWT, err := noExpTok.SignedString(secret)
		if err != nil {
			t.Fatalf("failed to sign no-exp token: %v", err)
		}

		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader([]byte(`{}`)))
		req.Header.Set("Authorization", "Bearer "+noExpJWT)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		appWithAuth := *app
		appWithAuth.LoginRequired = true
		if err := TokenAuth(&appWithAuth)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected status 401 for JWT missing exp, got %d: %s", rec.Code, rec.Body.String())
		}

		hs512Tok := jwt.NewWithClaims(jwt.SigningMethodHS512, jwt.MapClaims{
			"userId":    "user-123",
			"sessionId": "session-123",
			"pwdRev":    pwdRev,
			"exp":       time.Now().Add(time.Hour).Unix(),
		})
		hs512JWT, err := hs512Tok.SignedString(secret)
		if err != nil {
			t.Fatalf("failed to sign HS512 token: %v", err)
		}

		req2 := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader([]byte(`{}`)))
		req2.Header.Set("Authorization", "Bearer "+hs512JWT)
		req2.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec2 := httptest.NewRecorder()
		c2 := e.NewContext(req2, rec2)
		if err := TokenAuth(&appWithAuth)(c2); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec2.Code != http.StatusUnauthorized {
			t.Errorf("expected status 401 for HS512 JWT, got %d: %s", rec2.Code, rec2.Body.String())
		}
	})

	t.Run("long-lived CLI token scoping, NO_EDIT enforcement, and exchange rejection", func(t *testing.T) {
		userJWT := createJWT(jwt.MapClaims{
			"userId": "user-123",
			"exp":    time.Now().Add(time.Hour).Unix(),
		})

		// 1. Default permissions when omitted (NoEdit=false) -> CLIFullPermissions
		body, _ := json.Marshal(map[string]any{"longLived": true})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+userJWT)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		if err := TokenAuth(app)(e.NewContext(req, rec)); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var res struct {
			JWT string `json:"jwt"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &res)
		claims := parseJWT(res.JWT)
		permsRaw, ok := claims["permissions"].([]any)
		if !ok || len(permsRaw) != len(core.CLIFullPermissions) {
			t.Fatalf("expected %d default CLI permissions, got %v", len(core.CLIFullPermissions), claims["permissions"])
		}

		// 2. Scoped CLI token cannot exchange for ANY new token (not even short-lived or dashboardId)
		for _, exchangeBody := range []string{`{}`, `{"dashboardId":"dash-1"}`, `{"longLived":true}`} {
			reqEx := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader([]byte(exchangeBody)))
			reqEx.Header.Set("Authorization", "Bearer "+res.JWT)
			reqEx.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			recEx := httptest.NewRecorder()
			if err := TokenAuth(app)(e.NewContext(reqEx, recEx)); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if recEx.Code != http.StatusUnauthorized {
				t.Errorf("expected 401 exchanging CLI token with body %s, got %d: %s", exchangeBody, recEx.Code, recEx.Body.String())
			}
		}

		// 3. Explicit subset without deploy succeeds
		subsetBody, _ := json.Marshal(map[string]any{
			"longLived":   true,
			"permissions": []string{core.PermissionReadSchema, core.PermissionDeployValidate, core.PermissionDashboardPreview},
		})
		reqSub := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(subsetBody))
		reqSub.Header.Set("Authorization", "Bearer "+userJWT)
		reqSub.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recSub := httptest.NewRecorder()
		if err := TokenAuth(app)(e.NewContext(reqSub, recSub)); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if recSub.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", recSub.Code, recSub.Body.String())
		}
		var subRes struct {
			JWT string `json:"jwt"`
		}
		_ = json.Unmarshal(recSub.Body.Bytes(), &subRes)
		subClaims := parseJWT(subRes.JWT)
		subPerms, _ := subClaims["permissions"].([]any)
		if len(subPerms) != 3 {
			t.Fatalf("expected 3 permissions, got %v", subClaims["permissions"])
		}

		// 4. Disallowed permissions (data:query, dashboard:read, jwt) and empty list are rejected with 400
		for _, badPerms := range [][]string{
			{},
			{core.PermissionQueryData},
			{core.PermissionReadDashboard},
			{core.PermissionGenerateJWT},
		} {
			badBody, _ := json.Marshal(map[string]any{"longLived": true, "permissions": badPerms})
			reqBad := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(badBody))
			reqBad.Header.Set("Authorization", "Bearer "+userJWT)
			reqBad.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			recBad := httptest.NewRecorder()
			if err := TokenAuth(app)(e.NewContext(reqBad, recBad)); err != nil {
				t.Fatalf("handler failed: %v", err)
			}
			if recBad.Code != http.StatusBadRequest {
				t.Errorf("expected 400 for permissions %v, got %d: %s", badPerms, recBad.Code, recBad.Body.String())
			}
		}

		// 5. Permissions without longLived=true rejected with 400
		noLLBody, _ := json.Marshal(map[string]any{"permissions": []string{core.PermissionReadSchema}})
		reqNoLL := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(noLLBody))
		reqNoLL.Header.Set("Authorization", "Bearer "+userJWT)
		reqNoLL.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recNoLL := httptest.NewRecorder()
		if err := TokenAuth(app)(e.NewContext(reqNoLL, recNoLL)); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if recNoLL.Code != http.StatusBadRequest {
			t.Errorf("expected 400 for permissions without longLived, got %d: %s", recNoLL.Code, recNoLL.Body.String())
		}

		// 6. When NoEdit=true, default omits deploy and explicit deploy is rejected with 400
		noEditApp := *app
		noEditApp.NoEdit = true

		reqNoEditDef := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		reqNoEditDef.Header.Set("Authorization", "Bearer "+userJWT)
		reqNoEditDef.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recNoEditDef := httptest.NewRecorder()
		if err := TokenAuth(&noEditApp)(e.NewContext(reqNoEditDef, recNoEditDef)); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if recNoEditDef.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", recNoEditDef.Code, recNoEditDef.Body.String())
		}
		var noEditRes struct {
			JWT string `json:"jwt"`
		}
		_ = json.Unmarshal(recNoEditDef.Body.Bytes(), &noEditRes)
		for _, p := range parseJWT(noEditRes.JWT)["permissions"].([]any) {
			if p == core.PermissionDeploy {
				t.Errorf("expected deploy to be omitted when NoEdit=true, got %v", parseJWT(noEditRes.JWT)["permissions"])
			}
		}

		deployBody, _ := json.Marshal(map[string]any{"longLived": true, "permissions": []string{core.PermissionDeploy}})
		reqNoEditDep := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(deployBody))
		reqNoEditDep.Header.Set("Authorization", "Bearer "+userJWT)
		reqNoEditDep.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recNoEditDep := httptest.NewRecorder()
		if err := TokenAuth(&noEditApp)(e.NewContext(reqNoEditDep, recNoEditDep)); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if recNoEditDep.Code != http.StatusBadRequest {
			t.Errorf("expected 400 requesting deploy when NoEdit=true, got %d: %s", recNoEditDep.Code, recNoEditDep.Body.String())
		}

		// 7. When NoCustomSQL=true, default omits deploy and dashboard:preview, and explicit dashboard:preview or deploy is rejected with 400
		noSQLApp := *app
		noSQLApp.NoCustomSQL = true

		reqNoSQLDef := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		reqNoSQLDef.Header.Set("Authorization", "Bearer "+userJWT)
		reqNoSQLDef.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recNoSQLDef := httptest.NewRecorder()
		if err := TokenAuth(&noSQLApp)(e.NewContext(reqNoSQLDef, recNoSQLDef)); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if recNoSQLDef.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", recNoSQLDef.Code, recNoSQLDef.Body.String())
		}
		var noSQLRes struct {
			JWT string `json:"jwt"`
		}
		_ = json.Unmarshal(recNoSQLDef.Body.Bytes(), &noSQLRes)
		for _, p := range parseJWT(noSQLRes.JWT)["permissions"].([]any) {
			if p == core.PermissionDeploy || p == core.PermissionDashboardPreview {
				t.Errorf("expected deploy and dashboard:preview to be omitted when NoCustomSQL=true, got %v", parseJWT(noSQLRes.JWT)["permissions"])
			}
		}

		previewBody, _ := json.Marshal(map[string]any{"longLived": true, "permissions": []string{core.PermissionDashboardPreview}})
		reqNoSQLPrev := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(previewBody))
		reqNoSQLPrev.Header.Set("Authorization", "Bearer "+userJWT)
		reqNoSQLPrev.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recNoSQLPrev := httptest.NewRecorder()
		if err := TokenAuth(&noSQLApp)(e.NewContext(reqNoSQLPrev, recNoSQLPrev)); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if recNoSQLPrev.Code != http.StatusBadRequest {
			t.Errorf("expected 400 requesting dashboard:preview when NoCustomSQL=true, got %d: %s", recNoSQLPrev.Code, recNoSQLPrev.Body.String())
		}

		reqNoSQLDep := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(deployBody))
		reqNoSQLDep.Header.Set("Authorization", "Bearer "+userJWT)
		reqNoSQLDep.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		recNoSQLDep := httptest.NewRecorder()
		if err := TokenAuth(&noSQLApp)(e.NewContext(reqNoSQLDep, recNoSQLDep)); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if recNoSQLDep.Code != http.StatusBadRequest {
			t.Errorf("expected 400 requesting deploy when NoCustomSQL=true, got %d: %s", recNoSQLDep.Code, recNoSQLDep.Body.String())
		}
	})
}

func TestTokenAuth_APIToken(t *testing.T) {
	e := echo.New()
	app := setupTestApp(t)
	app.APIToken = "test-api-token-value"
	app.LoginRequired = true

	parseJWT := func(tokenStr string) jwt.MapClaims {
		token, err := jwt.Parse(tokenStr, func(t *jwt.Token) (any, error) {
			return app.JWTSecret, nil
		})
		if err != nil || !token.Valid {
			t.Fatalf("failed to parse returned token: %v", err)
		}
		return token.Claims.(jwt.MapClaims)
	}

	t.Run("API token with dashboardId returns JWT with apiToken claim", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"token":       "test-api-token-value",
			"dashboardId": "dash-123",
			"variables":   map[string]any{"region": "us"},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		if err := TokenAuth(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}

		var res struct {
			JWT string `json:"jwt"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &res)
		claims := parseJWT(res.JWT)
		if claims["apiToken"] != true {
			t.Errorf("expected apiToken claim to be true, got %v", claims["apiToken"])
		}
		if claims["tokenRev"] != core.ComputeAPITokenRevision(app.APIToken) {
			t.Errorf("expected tokenRev %q, got %v", core.ComputeAPITokenRevision(app.APIToken), claims["tokenRev"])
		}
		if claims["dashboardId"] != "dash-123" {
			t.Errorf("expected dashboardId dash-123, got %v", claims["dashboardId"])
		}
		vars, ok := claims["variables"].(map[string]any)
		if !ok || vars["region"] != "us" {
			t.Errorf("expected variables {region: us}, got %v", claims["variables"])
		}
		if claims["userId"] != nil {
			t.Errorf("expected no userId claim, got %v", claims["userId"])
		}
		if claims["apiKeyId"] != nil {
			t.Errorf("expected no apiKeyId claim, got %v", claims["apiKeyId"])
		}
		if actor := core.ValidateJWTClaims(app, t.Context(), claims); actor == nil || actor.Type != core.ActorAPIToken {
			t.Errorf("expected ValidateJWTClaims to accept minted apiToken JWT, got %v", actor)
		}
		rotatedApp := *app
		rotatedApp.APIToken = "rotated-api-token-value-9999"
		if actor := core.ValidateJWTClaims(&rotatedApp, t.Context(), claims); actor != nil {
			t.Errorf("expected ValidateJWTClaims to reject apiToken JWT after token rotation, got %v", actor)
		}
	})

	t.Run("API token without dashboardId is rejected", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"token": "test-api-token-value",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		if err := TokenAuth(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected 400, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("API token with longLived is rejected", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"token":       "test-api-token-value",
			"dashboardId": "dash-123",
			"longLived":   true,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		if err := TokenAuth(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected 400, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("wrong API token is rejected", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"token":       "wrong-api-token",
			"dashboardId": "dash-123",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", bytes.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		if err := TokenAuth(app)(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected 401, got %d: %s", rec.Code, rec.Body.String())
		}
	})
}

func TestResetJWTSecret_DashboardIDRestriction(t *testing.T) {
	e := echo.New()
	app := setupTestApp(t)

	t.Run("jwt with dashboardId is rejected with 401", func(t *testing.T) {
		token := createDashboardScopedToken("dash-456")

		req := httptest.NewRequest(http.MethodPost, "/admin/reset-jwt-secret", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.Set("user", token)

		h := ResetJWTSecret(app)
		if err := h(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected status 401, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("jwt without dashboardId is not rejected with 401", func(t *testing.T) {
		token := createUserToken()

		req := httptest.NewRequest(http.MethodPost, "/admin/reset-jwt-secret", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.Set("user", token)

		h := ResetJWTSecret(app)
		if err := h(c); err != nil {
			t.Fatalf("handler failed: %v", err)
		}

		if rec.Code == http.StatusUnauthorized {
			t.Errorf("expected non-401 status for user jwt without dashboardId, got %d: %s", rec.Code, rec.Body.String())
		}
		if rec.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
		}
	})
}

func TestTokenAuth_SSOVariablesProtection(t *testing.T) {
	e := echo.New()
	baseApp := setupTestApp(t)
	ssoApp := *baseApp
	ssoApp.LoginRequired = true
	ssoApp.SSOLoginURL = "https://sso.example.com/login"
	secret := ssoApp.JWTSecret

	signJWT := func(claims jwt.MapClaims) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		signed, err := tok.SignedString(secret)
		if err != nil {
			t.Fatalf("failed to sign jwt: %v", err)
		}
		return signed
	}

	parseJWT := func(tokenStr string) jwt.MapClaims {
		tok, err := jwt.Parse(tokenStr, func(t *jwt.Token) (any, error) {
			return secret, nil
		})
		if err != nil || !tok.Valid {
			t.Fatalf("failed to parse jwt: %v", err)
		}
		return tok.Claims.(jwt.MapClaims)
	}

	callTokenAuth := func(app *core.App, authJWT string, body any) *httptest.ResponseRecorder {
		var reader *bytes.Reader
		switch v := body.(type) {
		case string:
			reader = bytes.NewReader([]byte(v))
		default:
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("failed to marshal body: %v", err)
			}
			reader = bytes.NewReader(b)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/auth/token", reader)
		if authJWT != "" {
			req.Header.Set("Authorization", "Bearer "+authJWT)
		}
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		if err := TokenAuth(app)(e.NewContext(req, rec)); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		return rec
	}

	ssoJWTWithVars := signJWT(jwt.MapClaims{
		"userId":    "sso-user-1",
		"userEmail": "sso@example.com",
		"userName":  "SSO User",
		"variables": map[string]any{
			"tenant":  "acme",
			"regions": []any{"eu", "us"},
		},
		"exp": time.Now().Add(time.Hour).Unix(),
	})

	t.Run("SSO JWT with variables rejects modifying, adding, or clearing variables", func(t *testing.T) {
		blockedBodies := []any{
			map[string]any{"variables": map[string]any{"tenant": "other", "regions": []string{"eu", "us"}}},
			map[string]any{"variables": map[string]any{"tenant": "acme", "regions": []string{"eu", "us"}, "role": "admin"}},
			map[string]any{"variables": map[string]any{"tenant": "acme"}},
			map[string]any{"variables": map[string]any{}},
			`{"variables": null}`,
			map[string]any{"dashboardId": "dash-1", "variables": map[string]any{"tenant": "other"}},
			map[string]any{"longLived": true, "variables": map[string]any{"tenant": "other"}},
		}
		for _, body := range blockedBodies {
			rec := callTokenAuth(&ssoApp, ssoJWTWithVars, body)
			if rec.Code != http.StatusForbidden {
				t.Errorf("expected 403 for body %v, got %d: %s", body, rec.Code, rec.Body.String())
			}
			var errRes struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &errRes); err != nil {
				t.Errorf("failed to unmarshal error response for body %v: %v", body, err)
			} else if errRes.Error != errSSOVariablesLocked {
				t.Errorf("expected error %q, got %q", errSSOVariablesLocked, errRes.Error)
			}
		}

		// Also blocked when SSO JWT is sent in the JSON body instead of Authorization header
		recBodyTok := callTokenAuth(&ssoApp, "", map[string]any{
			"token":     ssoJWTWithVars,
			"variables": map[string]any{"tenant": "other"},
		})
		if recBodyTok.Code != http.StatusForbidden {
			t.Errorf("expected 403 for JWT in body with modified variables, got %d: %s", recBodyTok.Code, recBodyTok.Body.String())
		}

		// SSO JWT carrying its own sessionId (without pwdRev) is still locked in SSO mode
		ssoWithOwnSession := signJWT(jwt.MapClaims{
			"userId":    "sso-user-1",
			"sessionId": "idp-session-1",
			"variables": map[string]any{"tenant": "acme"},
			"exp":       time.Now().Add(time.Hour).Unix(),
		})
		recOwnSess := callTokenAuth(&ssoApp, ssoWithOwnSession, map[string]any{
			"variables": map[string]any{"tenant": "other"},
		})
		if recOwnSess.Code != http.StatusForbidden {
			t.Errorf("expected 403 for SSO JWT with IdP sessionId, got %d: %s", recOwnSess.Code, recOwnSess.Body.String())
		}

		// SSO JWT with leftover shapersession.* in body still enforces lock on Authorization SSO JWT
		recLeftover := callTokenAuth(&ssoApp, ssoJWTWithVars, map[string]any{
			"token":     "shapersession.stale.0123456789abcdef",
			"variables": map[string]any{"tenant": "other"},
		})
		if recLeftover.Code != http.StatusForbidden {
			t.Errorf("expected 403 for SSO JWT with leftover session token in body, got %d: %s", recLeftover.Code, recLeftover.Body.String())
		}

		// SSO JWT with non-string variable value stays locked on tamper and allows omitted-variable refresh
		nonStrJWT := signJWT(jwt.MapClaims{
			"userId":    "sso-user-1",
			"variables": map[string]any{"tenant": "acme", "orgId": 42},
			"exp":       time.Now().Add(time.Hour).Unix(),
		})
		recNonStrBlock := callTokenAuth(&ssoApp, nonStrJWT, map[string]any{
			"variables": map[string]any{"tenant": "acme"},
		})
		if recNonStrBlock.Code != http.StatusForbidden {
			t.Errorf("expected 403 modifying non-string SSO variables, got %d: %s", recNonStrBlock.Code, recNonStrBlock.Body.String())
		}
		recNonStrRef := callTokenAuth(&ssoApp, nonStrJWT, map[string]any{})
		if recNonStrRef.Code != http.StatusOK {
			t.Errorf("expected 200 refreshing non-string SSO variables with omitted field, got %d: %s", recNonStrRef.Code, recNonStrRef.Body.String())
		}
	})

	t.Run("SSO JWT with variables allows refresh, identical variables, dashboard scoping, and long-lived CLI tokens while keeping variables locked", func(t *testing.T) {
		// 1. Omitted variables preserves original variables and keeps lock
		rec := callTokenAuth(&ssoApp, ssoJWTWithVars, map[string]any{})
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for omitted variables, got %d: %s", rec.Code, rec.Body.String())
		}
		var res struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		claims := parseJWT(res.JWT)
		vars, ok := claims["variables"].(map[string]any)
		if !ok || vars["tenant"] != "acme" {
			t.Fatalf("expected original SSO variables preserved, got %v", claims["variables"])
		}
		if _, hasEditable := claims[ssoVariablesEditableClaim]; hasEditable {
			t.Fatalf("expected %s not to be set on locked SSO JWT", ssoVariablesEditableClaim)
		}

		// 2. Identical variables succeeds and still keeps variables locked on subsequent exchange
		recSame := callTokenAuth(&ssoApp, ssoJWTWithVars, map[string]any{
			"variables": map[string]any{
				"tenant":  "acme",
				"regions": []string{"eu", "us"},
			},
		})
		if recSame.Code != http.StatusOK {
			t.Fatalf("expected 200 for identical variables, got %d: %s", recSame.Code, recSame.Body.String())
		}
		var sameRes struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(recSame.Body.Bytes(), &sameRes); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		recRetry := callTokenAuth(&ssoApp, sameRes.JWT, map[string]any{
			"variables": map[string]any{"tenant": "other"},
		})
		if recRetry.Code != http.StatusForbidden {
			t.Fatalf("expected 403 modifying variables on refreshed SSO JWT, got %d: %s", recRetry.Code, recRetry.Body.String())
		}

		// 3. Empty-array variable identity check succeeds
		emptyArrJWT := signJWT(jwt.MapClaims{
			"userId":    "sso-user-1",
			"variables": map[string]any{"regions": []any{}},
			"exp":       time.Now().Add(time.Hour).Unix(),
		})
		recEmptyArr := callTokenAuth(&ssoApp, emptyArrJWT, map[string]any{
			"variables": map[string]any{"regions": []string{}},
		})
		if recEmptyArr.Code != http.StatusOK {
			t.Fatalf("expected 200 for identical empty-array variable, got %d: %s", recEmptyArr.Code, recEmptyArr.Body.String())
		}

		// 4. Long-lived CLI token without variables field succeeds and preserves SSO variables
		recLL := callTokenAuth(&ssoApp, ssoJWTWithVars, map[string]any{"longLived": true})
		if recLL.Code != http.StatusOK {
			t.Fatalf("expected 200 for longLived CLI token, got %d: %s", recLL.Code, recLL.Body.String())
		}
		var llRes struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(recLL.Body.Bytes(), &llRes); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		llClaims := parseJWT(llRes.JWT)
		llVars, ok := llClaims["variables"].(map[string]any)
		if !ok || llVars["tenant"] != "acme" {
			t.Fatalf("expected SSO variables preserved in long-lived token, got %v", llClaims["variables"])
		}

		// 5. Dashboard-scoped token without variables field succeeds and preserves SSO variables
		recDash := callTokenAuth(&ssoApp, ssoJWTWithVars, map[string]any{"dashboardId": "dash-1"})
		if recDash.Code != http.StatusOK {
			t.Fatalf("expected 200 for dashboardId token, got %d: %s", recDash.Code, recDash.Body.String())
		}
		var dashRes struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(recDash.Body.Bytes(), &dashRes); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		dashClaims := parseJWT(dashRes.JWT)
		dashVars, ok := dashClaims["variables"].(map[string]any)
		if !ok || dashVars["tenant"] != "acme" {
			t.Fatalf("expected SSO variables preserved in dashboard token, got %v", dashClaims["variables"])
		}
	})

	t.Run("SSO JWT with empty variables object {} is locked fail-closed", func(t *testing.T) {
		ssoJWTEmptyVars := signJWT(jwt.MapClaims{
			"userId":    "sso-restricted",
			"variables": map[string]any{},
			"exp":       time.Now().Add(time.Hour).Unix(),
		})

		recAdd := callTokenAuth(&ssoApp, ssoJWTEmptyVars, map[string]any{
			"variables": map[string]any{"tenant": "victim"},
		})
		if recAdd.Code != http.StatusForbidden {
			t.Fatalf("expected 403 adding variable to SSO JWT with empty variables object, got %d: %s", recAdd.Code, recAdd.Body.String())
		}

		recNull := callTokenAuth(&ssoApp, ssoJWTEmptyVars, `{"variables": null}`)
		if recNull.Code != http.StatusForbidden {
			t.Fatalf("expected 403 nulling variables on SSO JWT with empty variables object, got %d: %s", recNull.Code, recNull.Body.String())
		}

		recOmit := callTokenAuth(&ssoApp, ssoJWTEmptyVars, map[string]any{})
		if recOmit.Code != http.StatusOK {
			t.Fatalf("expected 200 refreshing SSO JWT with empty variables object, got %d: %s", recOmit.Code, recOmit.Body.String())
		}
		var omitRes struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(recOmit.Body.Bytes(), &omitRes); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		if _, ok := parseJWT(omitRes.JWT)["variables"].(map[string]any); !ok {
			t.Fatalf("expected empty variables object to be preserved on refresh")
		}

		recSame := callTokenAuth(&ssoApp, ssoJWTEmptyVars, map[string]any{"variables": map[string]any{}})
		if recSame.Code != http.StatusOK {
			t.Fatalf("expected 200 passing identical empty variables object, got %d: %s", recSame.Code, recSame.Body.String())
		}
	})

	t.Run("SSO JWT with null or non-object variables claim is locked fail-closed", func(t *testing.T) {
		ssoJWTNullVars := signJWT(jwt.MapClaims{
			"userId":    "sso-restricted-null",
			"variables": nil,
			"exp":       time.Now().Add(time.Hour).Unix(),
		})
		for _, body := range []any{
			map[string]any{"variables": map[string]any{"tenant": "victim"}},
			map[string]any{"variables": map[string]any{}},
		} {
			rec := callTokenAuth(&ssoApp, ssoJWTNullVars, body)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("expected 403 for null-variables SSO JWT with body %v, got %d: %s", body, rec.Code, rec.Body.String())
			}
		}
		for _, okBody := range []any{map[string]any{}, `{"variables": null}`} {
			rec := callTokenAuth(&ssoApp, ssoJWTNullVars, okBody)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200 for null-variables SSO JWT with body %v, got %d: %s", okBody, rec.Code, rec.Body.String())
			}
		}

		ssoJWTBadType := signJWT(jwt.MapClaims{
			"userId":    "sso-restricted-str",
			"variables": "invalid",
			"exp":       time.Now().Add(time.Hour).Unix(),
		})
		for _, body := range []any{
			map[string]any{"variables": map[string]any{"tenant": "victim"}},
			map[string]any{"variables": map[string]any{}},
			`{"variables": null}`,
		} {
			rec := callTokenAuth(&ssoApp, ssoJWTBadType, body)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("expected 403 for non-object variables SSO JWT with body %v, got %d: %s", body, rec.Code, rec.Body.String())
			}
		}
		if rec := callTokenAuth(&ssoApp, ssoJWTBadType, map[string]any{}); rec.Code != http.StatusOK {
			t.Fatalf("expected 200 refreshing non-object variables SSO JWT with omitted variables, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("non-boolean or false shaperVariablesEditable stays locked and is stripped on refresh", func(t *testing.T) {
		for _, badVal := range []any{false, "true", 1} {
			tok := signJWT(jwt.MapClaims{
				"userId":                  "sso-user-1",
				"variables":               map[string]any{"tenant": "acme"},
				ssoVariablesEditableClaim: badVal,
				"exp":                     time.Now().Add(time.Hour).Unix(),
			})
			recMod := callTokenAuth(&ssoApp, tok, map[string]any{
				"variables": map[string]any{"tenant": "other"},
			})
			if recMod.Code != http.StatusForbidden {
				t.Fatalf("expected 403 for %s=%v, got %d", ssoVariablesEditableClaim, badVal, recMod.Code)
			}
			recRef := callTokenAuth(&ssoApp, tok, map[string]any{})
			if recRef.Code != http.StatusOK {
				t.Fatalf("expected 200 refreshing token for %s=%v, got %d", ssoVariablesEditableClaim, badVal, recRef.Code)
			}
			var refRes struct {
				JWT string `json:"jwt"`
			}
			if err := json.Unmarshal(recRef.Body.Bytes(), &refRes); err != nil {
				t.Fatalf("failed to unmarshal response: %v", err)
			}
			if _, exists := parseJWT(refRes.JWT)[ssoVariablesEditableClaim]; exists {
				t.Fatalf("expected %s to be stripped on locked refresh", ssoVariablesEditableClaim)
			}
		}
	})

	t.Run("SSO JWT without variables can still set, refresh, update, and clear simulated variables", func(t *testing.T) {
		ssoJWTNoVars := signJWT(jwt.MapClaims{
			"userId": "sso-admin",
			"exp":    time.Now().Add(time.Hour).Unix(),
		})

		// Set variables
		rec1 := callTokenAuth(&ssoApp, ssoJWTNoVars, map[string]any{
			"variables": map[string]any{"city": "Berlin"},
		})
		if rec1.Code != http.StatusOK {
			t.Fatalf("expected 200 setting variables on variable-less SSO JWT, got %d: %s", rec1.Code, rec1.Body.String())
		}
		var res1 struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(rec1.Body.Bytes(), &res1); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		claims1 := parseJWT(res1.JWT)
		if claims1[ssoVariablesEditableClaim] != true {
			t.Fatalf("expected %s=true on JWT minted from variable-less SSO JWT", ssoVariablesEditableClaim)
		}

		// Refresh with omitted variables preserves both variables and shaperVariablesEditable=true
		recRef := callTokenAuth(&ssoApp, res1.JWT, map[string]any{})
		if recRef.Code != http.StatusOK {
			t.Fatalf("expected 200 refreshing editable SSO JWT, got %d: %s", recRef.Code, recRef.Body.String())
		}
		var refRes struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(recRef.Body.Bytes(), &refRes); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		refClaims := parseJWT(refRes.JWT)
		if refClaims[ssoVariablesEditableClaim] != true {
			t.Fatalf("expected %s=true preserved on refresh", ssoVariablesEditableClaim)
		}

		// Long-lived and dashboard-scoped tokens omit shaperVariablesEditable
		recLL := callTokenAuth(&ssoApp, res1.JWT, map[string]any{"longLived": true})
		if recLL.Code != http.StatusOK {
			t.Fatalf("expected 200 minting long-lived token, got %d: %s", recLL.Code, recLL.Body.String())
		}
		var llRes struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(recLL.Body.Bytes(), &llRes); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		if _, exists := parseJWT(llRes.JWT)[ssoVariablesEditableClaim]; exists {
			t.Fatalf("expected %s omitted from long-lived token", ssoVariablesEditableClaim)
		}

		recDash := callTokenAuth(&ssoApp, res1.JWT, map[string]any{"dashboardId": "dash-1"})
		if recDash.Code != http.StatusOK {
			t.Fatalf("expected 200 minting dashboard-scoped token, got %d: %s", recDash.Code, recDash.Body.String())
		}
		var dashRes struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(recDash.Body.Bytes(), &dashRes); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		if _, exists := parseJWT(dashRes.JWT)[ssoVariablesEditableClaim]; exists {
			t.Fatalf("expected %s omitted from dashboard-scoped token", ssoVariablesEditableClaim)
		}

		// Update variables on the refreshed JWT
		rec2 := callTokenAuth(&ssoApp, refRes.JWT, map[string]any{
			"variables": map[string]any{"city": "Paris"},
		})
		if rec2.Code != http.StatusOK {
			t.Fatalf("expected 200 updating editable variables on SSO JWT, got %d: %s", rec2.Code, rec2.Body.String())
		}
		var res2 struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(rec2.Body.Bytes(), &res2); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		claims2 := parseJWT(res2.JWT)
		vars2, _ := claims2["variables"].(map[string]any)
		if vars2["city"] != "Paris" {
			t.Fatalf("expected city=Paris, got %v", claims2["variables"])
		}

		// Clear variables
		rec3 := callTokenAuth(&ssoApp, res2.JWT, map[string]any{
			"variables": map[string]any{},
		})
		if rec3.Code != http.StatusOK {
			t.Fatalf("expected 200 clearing editable variables on SSO JWT, got %d: %s", rec3.Code, rec3.Body.String())
		}
		var res3 struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(rec3.Body.Bytes(), &res3); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		claims3 := parseJWT(res3.JWT)
		if _, hasVars := claims3["variables"]; hasVars {
			t.Fatalf("expected variables claim cleared, got %v", claims3["variables"])
		}
		if _, hasEditable := claims3[ssoVariablesEditableClaim]; hasEditable {
			t.Fatalf("expected %s claim cleared", ssoVariablesEditableClaim)
		}
	})

	t.Run("stateless external JWT with static jwt-secret (no sso-login-url) locks variables while built-in session JWT stays editable", func(t *testing.T) {
		staticApp := *baseApp
		staticApp.LoginRequired = true
		staticApp.SSOLoginURL = ""
		staticApp.JWTSecretStatic = true

		// Stateless external user JWT with variables -> locked
		extLocked := signJWT(jwt.MapClaims{
			"userId":    "ext-user-1",
			"variables": map[string]any{"tenant": "acme"},
			"exp":       time.Now().Add(time.Hour).Unix(),
		})
		recBlock := callTokenAuth(&staticApp, extLocked, map[string]any{
			"variables": map[string]any{"tenant": "other"},
		})
		if recBlock.Code != http.StatusForbidden {
			t.Fatalf("expected 403 modifying variables on stateless external JWT, got %d: %s", recBlock.Code, recBlock.Body.String())
		}

		// Stateless external user JWT without variables -> editable and tagged
		extUnlocked := signJWT(jwt.MapClaims{
			"userId": "ext-admin",
			"exp":    time.Now().Add(time.Hour).Unix(),
		})
		recSet := callTokenAuth(&staticApp, extUnlocked, map[string]any{
			"variables": map[string]any{"city": "Berlin"},
		})
		if recSet.Code != http.StatusOK {
			t.Fatalf("expected 200 setting variables on variable-less external JWT, got %d: %s", recSet.Code, recSet.Body.String())
		}
		var setRes struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(recSet.Body.Bytes(), &setRes); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		if parseJWT(setRes.JWT)[ssoVariablesEditableClaim] != true {
			t.Fatalf("expected %s=true on variable-less external JWT", ssoVariablesEditableClaim)
		}

		// Built-in SQLite session JWT (has sessionId + pwdRev) stays editable without shaperVariablesEditable
		pwdRev := core.ComputePasswordRevision("pw-hash")
		sessToken := "shapersession.builtin-s1.0123456789abcdef0123456789abcdef"
		sessSalt := "testsalt123456789012345678901234"
		sessMac := hmac.New(sha256.New, []byte(sessSalt))
		sessMac.Write([]byte(sessToken))
		sessHash := hex.EncodeToString(sessMac.Sum(nil))
		if _, err := staticApp.Sqlite.Exec(`
			INSERT INTO users (id, email, name, password_hash, created_at, updated_at)
			VALUES ('builtin-u1', 'b1@example.com', 'B1', 'pw-hash', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
			INSERT INTO sessions (id, user_id, hash, salt, created_at)
			VALUES ('builtin-s1', 'builtin-u1', ?, ?, CURRENT_TIMESTAMP);
		`, sessHash, sessSalt); err != nil {
			t.Fatalf("failed to seed built-in user: %v", err)
		}
		builtInJWT := signJWT(jwt.MapClaims{
			"userId":    "builtin-u1",
			"sessionId": "builtin-s1",
			"pwdRev":    pwdRev,
			"variables": map[string]any{"tenant": "a"},
			"exp":       time.Now().Add(time.Hour).Unix(),
		})
		recBuiltIn := callTokenAuth(&staticApp, builtInJWT, map[string]any{
			"variables": map[string]any{"tenant": "b"},
		})
		if recBuiltIn.Code != http.StatusOK {
			t.Fatalf("expected 200 modifying variables on built-in session JWT, got %d: %s", recBuiltIn.Code, recBuiltIn.Body.String())
		}
		var biRes struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(recBuiltIn.Body.Bytes(), &biRes); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		if _, exists := parseJWT(biRes.JWT)[ssoVariablesEditableClaim]; exists {
			t.Fatalf("expected %s absent on built-in session JWT", ssoVariablesEditableClaim)
		}

		// With locked external JWT in Authorization AND valid built-in session token in body,
		// server prefers the body session token and allows variables.
		recMixed := callTokenAuth(&staticApp, extLocked, map[string]any{
			"token":     sessToken,
			"variables": map[string]any{"city": "Berlin"},
		})
		if recMixed.Code != http.StatusOK {
			t.Fatalf("expected 200 exchanging body session token despite locked Authorization JWT, got %d: %s", recMixed.Code, recMixed.Body.String())
		}
		var mixedRes struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(recMixed.Body.Bytes(), &mixedRes); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		mixedClaims := parseJWT(mixedRes.JWT)
		if mixedClaims["userId"] != "builtin-u1" {
			t.Fatalf("expected built-in userId builtin-u1, got %v", mixedClaims["userId"])
		}
		if mixedVars, _ := mixedClaims["variables"].(map[string]any); mixedVars["city"] != "Berlin" {
			t.Fatalf("expected city=Berlin on built-in JWT, got %v", mixedClaims["variables"])
		}
	})

	t.Run("API key in SSO mode can still mint dashboard JWT with variables", func(t *testing.T) {
		apiKeyID := "ssoembedkey"
		apiKeyToken := "shaperkey." + apiKeyID + ".testsuffix1234567890123456789012"
		salt := "testsalt123456789012345678901234"
		mac := hmac.New(sha256.New, []byte(salt))
		mac.Write([]byte(apiKeyToken))
		hash := hex.EncodeToString(mac.Sum(nil))
		payloadBytes, _ := json.Marshal(core.CreateAPIKeyPayload{
			ID:          apiKeyID,
			Timestamp:   time.Now(),
			Name:        "SSO Embed Key",
			Hash:        hash,
			Salt:        salt,
			Permissions: []string{core.PermissionGenerateJWT},
			CreatedBy:   "user:sso-admin",
		})
		if !core.HandleCreateAPIKey(&ssoApp, payloadBytes) {
			t.Fatalf("failed to seed API key")
		}

		rec := callTokenAuth(&ssoApp, "", map[string]any{
			"token":       apiKeyToken,
			"dashboardId": "dash-embed",
			"variables":   map[string]any{"tenant": "beta"},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for API key minting embedded JWT in SSO mode, got %d: %s", rec.Code, rec.Body.String())
		}
		var res struct {
			JWT string `json:"jwt"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		claims := parseJWT(res.JWT)
		vars, _ := claims["variables"].(map[string]any)
		if vars["tenant"] != "beta" {
			t.Fatalf("expected tenant=beta, got %v", claims["variables"])
		}
	})
}

func TestLogin_NoAccountEnumeration(t *testing.T) {
	e := echo.New()
	app := setupTestApp(t)

	pwHash, err := bcrypt.GenerateFromPassword([]byte("CorrectPass123!"), bcrypt.DefaultCost)
	if err != nil {
		t.Fatalf("failed to hash password: %v", err)
	}
	if _, err := app.Sqlite.Exec(`
		INSERT INTO users (id, email, name, password_hash, created_at, updated_at)
		VALUES ('u-enum-active', 'alice@example.com', 'Alice', ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
		INSERT INTO users (id, email, name, password_hash, created_at, updated_at, deleted_at)
		VALUES ('u-enum-deleted', 'deleted@example.com', 'Deleted', ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
		INSERT INTO users (id, email, name, password_hash, created_at, updated_at)
		VALUES ('u-enum-nopw', 'nopw@example.com', 'NoPW', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
	`, string(pwHash), string(pwHash)); err != nil {
		t.Fatalf("failed to seed users: %v", err)
	}

	h := Login(app, nil)
	callLogin := func(email, password string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{
			"email":    email,
			"password": password,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/login", bytes.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		if err := h(e.NewContext(req, rec)); err != nil {
			t.Fatalf("handler failed: %v", err)
		}
		return rec
	}

	longPassword := strings.Repeat("x", 100)
	cases := []struct {
		name     string
		email    string
		password string
	}{
		{"unknown email", "does-not-exist@example.com", "wrong-password"},
		{"existing email wrong password", "alice@example.com", "wrong-password"},
		{"existing email uppercase wrong password", "ALICE@EXAMPLE.COM", "wrong-password"},
		{"existing email >72-byte password", "alice@example.com", longPassword},
		{"unknown email >72-byte password", "does-not-exist@example.com", longPassword},
		{"soft-deleted user right password", "deleted@example.com", "CorrectPass123!"},
		{"null password_hash user", "nopw@example.com", "wrong-password"},
		{"malformed password_hash user", "test@example.com", "wrong-password"},
		{"existing email empty password", "alice@example.com", ""},
		{"unknown email empty password", "does-not-exist@example.com", ""},
	}

	var expectedBody string
	for _, tc := range cases {
		rec := callLogin(tc.email, tc.password)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: expected 401, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		var res map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("%s: failed to unmarshal response: %v", tc.name, err)
		}
		if res["error"] != "Invalid email or password" {
			t.Errorf("%s: expected generic error message, got %q", tc.name, res["error"])
		}
		if expectedBody == "" {
			expectedBody = rec.Body.String()
		} else if rec.Body.String() != expectedBody {
			t.Errorf("%s: response body %q differs from %q", tc.name, rec.Body.String(), expectedBody)
		}
	}

	// Internal DB errors must return 500 with a generic message, never leaking raw SQL errors
	if _, err := app.Sqlite.Exec(`DROP TABLE sessions; DROP TABLE users`); err != nil {
		t.Fatalf("failed to drop users table: %v", err)
	}
	recErr := callLogin("alice@example.com", "wrong-password")
	if recErr.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 on DB error, got %d: %s", recErr.Code, recErr.Body.String())
	}
	var errRes map[string]string
	if err := json.Unmarshal(recErr.Body.Bytes(), &errRes); err != nil {
		t.Fatalf("failed to unmarshal 500 response: %v", err)
	}
	if errRes["error"] != "Internal server error" {
		t.Errorf("expected generic 500 error, got %q", errRes["error"])
	}
}
