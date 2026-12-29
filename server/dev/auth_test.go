// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func makeTestJWT(t *testing.T, exp time.Time) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, err := json.Marshal(map[string]any{
		"userId": "user-1",
		"exp":    exp.Unix(),
	})
	if err != nil {
		t.Fatalf("failed to marshal jwt payload: %v", err)
	}
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return header + "." + payload + ".sig"
}

func TestFetchSystemConfig_SendsAuthAndCustomHeaders(t *testing.T) {
	var gotAuth string
	var gotCustom string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/system/config" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotCustom = r.Header.Get("X-Proxy-Token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"loginRequired":true}`))
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	store := NewCredentialStore(filepath.Join(tmpDir, "credentials.json"))
	testToken := makeTestJWT(t, time.Now().Add(time.Hour))
	if err := store.SetToken(srv.URL, testToken); err != nil {
		t.Fatalf("failed to write credential store: %v", err)
	}

	t.Setenv("SHAPER_HEADERS", "X-Proxy-Token: proxy-secret-123")

	cfg, err := fetchSystemConfig(context.Background(), srv.URL, store)
	if err != nil {
		t.Fatalf("fetchSystemConfig failed: %v", err)
	}
	if !cfg.LoginRequired {
		t.Fatalf("expected LoginRequired=true")
	}
	if gotAuth != "Bearer "+testToken {
		t.Fatalf("expected Authorization header %q, got %q", "Bearer "+testToken, gotAuth)
	}
	if gotCustom != "proxy-secret-123" {
		t.Fatalf("expected X-Proxy-Token %q, got %q", "proxy-secret-123", gotCustom)
	}
}

func TestRunLoginCommand_ProceedsWhenSystemConfigBlockedByProxy(t *testing.T) {
	testCases := []struct {
		name      string
		usePost   bool
		handler   http.HandlerFunc
	}{
		{
			name: "401 Unauthorized from proxy (GET redirect callback)",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
			},
		},
		{
			name:    "403 Forbidden from proxy (legacy POST callback)",
			usePost: true,
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "Forbidden", http.StatusForbidden)
			},
		},
		{
			name: "200 HTML login page from proxy redirect (GET redirect callback)",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<!DOCTYPE html><html><body>Login</body></html>`))
			},
		},
	}

	loginURLRe := regexp.MustCompile(`/dev-login\?port=(\d+)&state=([0-9a-f]{64})`)

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			tmpDir := t.TempDir()
			cfgPath := filepath.Join(tmpDir, "shaper.json")
			credsFile := filepath.Join(tmpDir, "credentials.json")
			legacyFile := filepath.Join(tmpDir, ".shaper-auth")
			if err := SaveConfig(cfgPath, Config{URL: srv.URL, Directory: tmpDir}); err != nil {
				t.Fatalf("SaveConfig failed: %v", err)
			}
			if err := os.WriteFile(legacyFile, []byte("old-token\n"), 0o600); err != nil {
				t.Fatalf("failed to write legacy auth file: %v", err)
			}

			origStdout := os.Stdout
			rOut, wOut, err := os.Pipe()
			if err != nil {
				t.Fatalf("pipe failed: %v", err)
			}
			os.Stdout = wOut
			defer func() { os.Stdout = origStdout }()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			errCh := make(chan error, 1)
			go func() {
				errCh <- RunLoginCommand(ctx, cfgPath, "", credsFile, true)
			}()

			// Read stdout until the login URL (with port and 32-byte hex state) is printed
			buf := make([]byte, 4096)
			var out strings.Builder
			var callbackPort, callbackState string
			for callbackPort == "" {
				n, readErr := rOut.Read(buf)
				if n > 0 {
					out.Write(buf[:n])
					if m := loginURLRe.FindStringSubmatch(out.String()); len(m) == 3 {
						callbackPort = m[1]
						callbackState = m[2]
						break
					}
				}
				if readErr != nil {
					break
				}
			}

			if callbackPort == "" || callbackState == "" {
				cancel()
				_ = wOut.Close()
				loginErr := <-errCh
				t.Fatalf("expected login callback server with port and state, got err=%v, output=%q", loginErr, out.String())
			}

			noRedirectClient := &http.Client{
				CheckRedirect: func(req *http.Request, via []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}

			// Verify missing/wrong state is rejected on both GET and POST (CSRF protection)
			attackerToken := makeTestJWT(t, time.Now().Add(time.Hour))
			for _, badURL := range []string{
				"http://127.0.0.1:" + callbackPort + "/token?token=" + attackerToken,
				"http://127.0.0.1:" + callbackPort + "/token?token=" + attackerToken + "&state=wrongstate",
			} {
				badResp, err := noRedirectClient.Get(badURL)
				if err != nil {
					t.Fatalf("GET invalid state request failed: %v", err)
				}
				badResp.Body.Close()
				if badResp.StatusCode != http.StatusForbidden {
					t.Fatalf("expected 403 Forbidden for GET %s, got %d", badURL, badResp.StatusCode)
				}
			}
			for _, badPayload := range []map[string]string{
				{"token": attackerToken},
				{"token": attackerToken, "state": "wrongstate"},
			} {
				badBody, _ := json.Marshal(badPayload)
				badReq, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+callbackPort+"/token", bytes.NewReader(badBody))
				if err != nil {
					t.Fatalf("failed to build bad POST request: %v", err)
				}
				badReq.Header.Set("Content-Type", "application/json")
				badReq.Header.Set("Origin", srv.URL)
				badResp, err := http.DefaultClient.Do(badReq)
				if err != nil {
					t.Fatalf("POST invalid state request failed: %v", err)
				}
				badResp.Body.Close()
				if badResp.StatusCode != http.StatusForbidden {
					t.Fatalf("expected 403 Forbidden for POST %v, got %d", badPayload, badResp.StatusCode)
				}
			}

			expectedToken := makeTestJWT(t, time.Now().Add(24*time.Hour))
			if tc.usePost {
				body, _ := json.Marshal(map[string]string{"token": expectedToken, "state": callbackState})
				req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+callbackPort+"/token", bytes.NewReader(body))
				if err != nil {
					t.Fatalf("failed to build callback request: %v", err)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Origin", srv.URL)

				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("callback request failed: %v", err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("expected 200 OK from callback server, got %d", resp.StatusCode)
				}
			} else {
				resp, err := noRedirectClient.Get("http://127.0.0.1:" + callbackPort + "/token?token=" + expectedToken + "&state=" + callbackState)
				if err != nil {
					t.Fatalf("callback request failed: %v", err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusFound {
					t.Fatalf("expected 302 Found from callback server, got %d", resp.StatusCode)
				}
				expectedLocation := srv.URL + "/dev-login?port=" + callbackPort + "&status=success"
				if gotLocation := resp.Header.Get("Location"); gotLocation != expectedLocation {
					t.Fatalf("expected redirect Location %q, got %q", expectedLocation, gotLocation)
				}
			}

			loginErr := <-errCh
			_ = wOut.Close()
			if loginErr != nil {
				t.Fatalf("RunLoginCommand returned error: %v", loginErr)
			}

			savedToken, err := NewCredentialStore(credsFile).GetToken(srv.URL)
			if err != nil {
				t.Fatalf("failed to read saved credentials: %v", err)
			}
			if savedToken != expectedToken {
				t.Fatalf("expected saved token %q, got %q", expectedToken, savedToken)
			}
			if _, err := os.Stat(legacyFile); !os.IsNotExist(err) {
				t.Fatalf("expected RunLoginCommand to remove legacy .shaper-auth, stat err=%v", err)
			}
		})
	}
}

func TestParseHeadersEnv(t *testing.T) {
	t.Run("comma-separated Key: Value pairs", func(t *testing.T) {
		hdrs, err := parseHeadersEnv("CF-Access-Client-Id: client-id-1, CF-Access-Client-Secret: secret-123")
		if err != nil {
			t.Fatalf("parseHeadersEnv failed: %v", err)
		}
		if hdrs["CF-Access-Client-Id"] != "client-id-1" {
			t.Errorf("expected CF-Access-Client-Id='client-id-1', got %q", hdrs["CF-Access-Client-Id"])
		}
		if hdrs["CF-Access-Client-Secret"] != "secret-123" {
			t.Errorf("expected CF-Access-Client-Secret='secret-123', got %q", hdrs["CF-Access-Client-Secret"])
		}
	})

	t.Run("JSON format", func(t *testing.T) {
		hdrs, err := parseHeadersEnv(`{"CF-Access-Client-Id": "id-json", "Proxy-Authorization": "Bearer xyz"}`)
		if err != nil {
			t.Fatalf("parseHeadersEnv failed: %v", err)
		}
		if hdrs["CF-Access-Client-Id"] != "id-json" {
			t.Errorf("expected CF-Access-Client-Id='id-json', got %q", hdrs["CF-Access-Client-Id"])
		}
		if hdrs["Proxy-Authorization"] != "Bearer xyz" {
			t.Errorf("expected Proxy-Authorization='Bearer xyz', got %q", hdrs["Proxy-Authorization"])
		}
	})
}

func TestAPIClient_SendsCustomHeadersAndBearerTokenDirectlyWithoutTokenEndpoint(t *testing.T) {
	t.Setenv("SHAPER_HEADERS", "CF-Access-Client-Id: cf-id-42")
	cliJWT := makeTestJWT(t, time.Now().Add(time.Hour))

	var tokenEndpointCalled bool
	var apiReqCustomHeader string
	var apiReqAuthHeader string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/token":
			tokenEndpointCalled = true
			http.Error(w, "should not be called when stored token is already a JWT", http.StatusInternalServerError)
		case "/api/schema":
			apiReqCustomHeader = r.Header.Get("CF-Access-Client-Id")
			apiReqAuthHeader = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"databases":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	store := NewCredentialStore(filepath.Join(tmpDir, "credentials.json"))
	if err := store.SetToken(srv.URL, cliJWT); err != nil {
		t.Fatalf("failed to store token: %v", err)
	}

	auth := NewAuthManager(context.Background(), srv.URL, store, true)

	client, err := NewAPIClient(context.Background(), srv.URL, auth)
	if err != nil {
		t.Fatalf("NewAPIClient failed: %v", err)
	}

	resp, err := client.DoRequest(context.Background(), http.MethodGet, "/api/schema", nil)
	if err != nil {
		t.Fatalf("DoRequest failed: %v", err)
	}
	resp.Body.Close()

	if tokenEndpointCalled {
		t.Errorf("expected /api/auth/token NOT to be called when credential store contains a JWT")
	}
	if apiReqCustomHeader != "cf-id-42" {
		t.Errorf("expected API request CF-Access-Client-Id='cf-id-42', got %q", apiReqCustomHeader)
	}
	if apiReqAuthHeader != "Bearer "+cliJWT {
		t.Errorf("expected API request Authorization=%q, got %q", "Bearer "+cliJWT, apiReqAuthHeader)
	}

	t.Run("expired JWT fails locally without calling /api/auth/token", func(t *testing.T) {
		tokenEndpointCalled = false
		expiredJWT := makeTestJWT(t, time.Now().Add(-time.Hour))
		expiredStore := NewCredentialStore(filepath.Join(tmpDir, "credentials-expired.json"))
		if err := expiredStore.SetToken(srv.URL, expiredJWT); err != nil {
			t.Fatalf("failed to store expired token: %v", err)
		}
		expiredAuth := NewAuthManager(context.Background(), srv.URL, expiredStore, true)
		_, err := NewAPIClient(context.Background(), srv.URL, expiredAuth)
		if err == nil {
			t.Fatal("expected error for expired JWT, got nil")
		}
		if tokenEndpointCalled {
			t.Errorf("expected /api/auth/token NOT to be called for expired JWT")
		}
	})
}

func TestCLIHTTPClient_DoesNotLeakHeadersOnCrossOriginRedirect(t *testing.T) {
	t.Setenv("SHAPER_HEADERS", "CF-Access-Client-Secret: super-secret")

	var externalHit bool
	externalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		externalHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer externalSrv.Close()

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, externalSrv.URL+"/login", http.StatusFound)
	}))
	defer proxySrv.Close()

	_, err := fetchSystemConfig(context.Background(), proxySrv.URL, NewCredentialStore(filepath.Join(t.TempDir(), "credentials.json")))
	if err == nil {
		t.Fatal("expected error when proxy redirects to external login page")
	}
	if !isAuthOrProxyBlockError(err) {
		t.Fatalf("expected isAuthOrProxyBlockError(err)=true, got false (err=%v)", err)
	}
	if externalHit {
		t.Fatal("expected CLI HTTP client NOT to follow cross-origin redirect or leak custom headers")
	}
}

func TestResolveAPIKeyAndCLIClient(t *testing.T) {
	tmpDir := t.TempDir()
	store := NewCredentialStore(filepath.Join(tmpDir, "credentials.json"))
	fileToken := makeTestJWT(t, time.Now().Add(time.Hour))

	var gotCreateAuth, gotSaveAuth string
	var gotTemporary bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/dashboards":
			gotCreateAuth = r.Header.Get("Authorization")
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotTemporary, _ = req["temporary"].(bool)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"shaper-tmp.xyz"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/dashboards/shaper-tmp.xyz/query":
			gotSaveAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := store.SetToken(srv.URL, fileToken); err != nil {
		t.Fatalf("failed to store token: %v", err)
	}

	// SHAPER_API_KEY takes precedence over SHAPER_DEPLOY_API_KEY and credential store
	t.Setenv(deployAPIKeyEnv, "shaperkey.deployid.0123456789abcdef")
	if got := resolveAuthTokenForURL(srv.URL, store); got != "shaperkey.deployid.0123456789abcdef" {
		t.Fatalf("expected SHAPER_DEPLOY_API_KEY, got %q", got)
	}
	t.Setenv(apiKeyEnv, "shaperkey.agentid.0123456789abcdef")
	if got := resolveAuthTokenForURL(srv.URL, store); got != "shaperkey.agentid.0123456789abcdef" {
		t.Fatalf("expected SHAPER_API_KEY, got %q", got)
	}

	client, err := newCLIClient(context.Background(), srv.URL, store, true)
	if err != nil {
		t.Fatalf("newCLIClient failed: %v", err)
	}
	if client.Actor() != "api_key:agentid" {
		t.Fatalf("expected actor api_key:agentid, got %q", client.Actor())
	}
	id, err := client.CreateDashboard(context.Background(), "MyDash", "SELECT 1", "/")
	if err != nil {
		t.Fatalf("CreateDashboard failed: %v", err)
	}
	if id != "shaper-tmp.xyz" || !gotTemporary {
		t.Fatalf("unexpected create result id=%q temporary=%v", id, gotTemporary)
	}
	if err := client.SaveDashboardQuery(context.Background(), id, "SELECT 2"); err != nil {
		t.Fatalf("SaveDashboardQuery failed: %v", err)
	}
	wantAuth := "Bearer shaperkey.agentid.0123456789abcdef"
	if gotCreateAuth != wantAuth || gotSaveAuth != wantAuth {
		t.Fatalf("expected Authorization %q, got create=%q save=%q", wantAuth, gotCreateAuth, gotSaveAuth)
	}
}

func TestCLI_NoCustomSQL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/system/config" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"loginRequired":false,"editEnabled":false,"customSqlEnabled":false}`))
			return
		}
		t.Errorf("unexpected request to %s %s when custom SQL is disabled", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	dashFile := filepath.Join(tmpDir, "test.dashboard.sql")
	if err := os.WriteFile(dashFile, []byte("-- shaperid:abc123\nSELECT 1;\n"), 0o600); err != nil {
		t.Fatalf("failed to write dashboard file: %v", err)
	}
	cfgFile := filepath.Join(tmpDir, "shaper.json")
	cfgContent := `{"url":"` + srv.URL + `","directory":"` + tmpDir + `"}`
	if err := os.WriteFile(cfgFile, []byte(cfgContent), 0o600); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}
	credsFile := filepath.Join(tmpDir, "credentials.json")

	t.Run("validate fails clearly when custom SQL is disabled", func(t *testing.T) {
		err := RunValidateCommand(context.Background(), cfgFile, "", credsFile, []string{dashFile})
		if err == nil {
			t.Fatal("expected error when custom SQL is disabled, got nil")
		}
		if !strings.Contains(err.Error(), "custom SQL is disabled") {
			t.Errorf("expected error mentioning custom SQL is disabled, got: %v", err)
		}
	})

	t.Run("preview fails clearly when custom SQL is disabled", func(t *testing.T) {
		err := RunPreviewCommand(context.Background(), cfgFile, "", credsFile, true, dashFile)
		if err == nil {
			t.Fatal("expected error when custom SQL is disabled, got nil")
		}
		if !strings.Contains(err.Error(), "custom SQL is disabled") {
			t.Errorf("expected error mentioning custom SQL is disabled, got: %v", err)
		}
	})

	t.Run("dev fails clearly when custom SQL is disabled", func(t *testing.T) {
		err := RunDevCommand(context.Background(), cfgFile, "", credsFile, true)
		if err == nil {
			t.Fatal("expected error when custom SQL is disabled, got nil")
		}
		if !strings.Contains(err.Error(), "custom SQL is disabled") {
			t.Errorf("expected error mentioning custom SQL is disabled, got: %v", err)
		}
	})

	t.Run("schema still succeeds when custom SQL is disabled", func(t *testing.T) {
		schemaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/system/config":
				_, _ = w.Write([]byte(`{"loginRequired":false,"editEnabled":false,"customSqlEnabled":false}`))
			case "/api/schema":
				_, _ = w.Write([]byte(`{"databases":[],"extensions":[],"secrets":[]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer schemaSrv.Close()

		if err := RunSchemaCommand(context.Background(), cfgFile, schemaSrv.URL, credsFile); err != nil {
			t.Fatalf("expected schema to succeed under --no-custom-sql, got: %v", err)
		}
	})

	t.Run("validate and preview still work when server omits customSqlEnabled or only sets --no-edit", func(t *testing.T) {
		for _, configJSON := range []string{
			`{"loginRequired":false,"editEnabled":false}`,
			`{"loginRequired":false,"editEnabled":false,"customSqlEnabled":true}`,
		} {
			compatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/system/config":
					_, _ = w.Write([]byte(configJSON))
				case "/api/validate":
					_, _ = w.Write([]byte(`{"valid":true}`))
				case "/api/dashboards":
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"id":"shaper-tmp.compat"}`))
				default:
					http.NotFound(w, r)
				}
			}))
			if err := RunValidateCommand(context.Background(), cfgFile, compatSrv.URL, credsFile, []string{dashFile}); err != nil {
				compatSrv.Close()
				t.Fatalf("validate failed for config %s: %v", configJSON, err)
			}
			if err := RunPreviewCommand(context.Background(), cfgFile, compatSrv.URL, credsFile, true, dashFile); err != nil {
				compatSrv.Close()
				t.Fatalf("preview failed for config %s: %v", configJSON, err)
			}
			compatSrv.Close()
		}
	})
}

