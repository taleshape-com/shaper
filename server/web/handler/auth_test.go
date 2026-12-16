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
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v4"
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
			"permissions": []string{core.PermissionReadSchema, core.PermissionDeployDryRun, core.PermissionDashboardPreview},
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

