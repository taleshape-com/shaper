// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestNormalizeServerURL(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "https://BI.Example.com:443/", want: "https://bi.example.com"},
		{in: "http://example.com:80/", want: "http://example.com"},
		{in: "http://localhost:5454/", want: "http://localhost:5454"},
		{in: "https://bi.example.com/team-a/", want: "https://bi.example.com/team-a"},
		{in: "https://bi.example.com/team-a?foo=1#bar", want: "https://bi.example.com/team-a"},
		{in: "http://[::1]:5454/", want: "http://[::1]:5454"},
		{in: "", wantErr: true},
		{in: "ftp://example.com", wantErr: true},
		{in: "https:///no-host", wantErr: true},
	}

	for _, tc := range tests {
		got, err := normalizeServerURL(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("normalizeServerURL(%q): expected error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("normalizeServerURL(%q): unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("normalizeServerURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCredentialStore_MultiURLAndPermissions(t *testing.T) {
	tmpDir := t.TempDir()
	storePath := filepath.Join(tmpDir, "shaper", "credentials.json")
	store := NewCredentialStore(storePath)

	// Missing file returns empty token without error
	tok, err := store.GetToken("https://staging.example.com")
	if err != nil || tok != "" {
		t.Fatalf("expected empty token on fresh store, got %q err=%v", tok, err)
	}

	// Store tokens for multiple URLs including base-path instances
	if err := store.SetToken("https://Staging.Example.com:443/", "tok-staging"); err != nil {
		t.Fatalf("SetToken staging failed: %v", err)
	}
	if err := store.SetToken("https://prod.example.com", "tok-prod"); err != nil {
		t.Fatalf("SetToken prod failed: %v", err)
	}
	if err := store.SetToken("https://prod.example.com/team-b/", "tok-team-b"); err != nil {
		t.Fatalf("SetToken team-b failed: %v", err)
	}

	// Verify file & directory permissions on Unix
	if runtime.GOOS != "windows" {
		dirStat, err := os.Stat(filepath.Dir(storePath))
		if err != nil {
			t.Fatalf("stat dir failed: %v", err)
		}
		if perm := dirStat.Mode().Perm(); perm != 0o700 {
			t.Errorf("expected credentials dir mode 0700, got %o", perm)
		}
		fileStat, err := os.Stat(storePath)
		if err != nil {
			t.Fatalf("stat file failed: %v", err)
		}
		if perm := fileStat.Mode().Perm(); perm != 0o600 {
			t.Errorf("expected credentials file mode 0600, got %o", perm)
		}
	}

	// Lookups match normalized URLs independently
	for _, tc := range []struct {
		url  string
		want string
	}{
		{"https://staging.example.com", "tok-staging"},
		{"https://prod.example.com:443/", "tok-prod"},
		{"https://prod.example.com/team-b", "tok-team-b"},
		{"https://other.example.com", ""},
	} {
		got, err := store.GetToken(tc.url)
		if err != nil {
			t.Fatalf("GetToken(%q) error: %v", tc.url, err)
		}
		if got != tc.want {
			t.Errorf("GetToken(%q) = %q, want %q", tc.url, got, tc.want)
		}
	}

	// Deleting one URL leaves others intact
	removed, err := store.DeleteToken("https://staging.example.com/")
	if err != nil || !removed {
		t.Fatalf("expected staging removal, removed=%v err=%v", removed, err)
	}
	removedAgain, err := store.DeleteToken("https://staging.example.com/")
	if err != nil || removedAgain {
		t.Fatalf("expected second delete to return removed=false, got removed=%v err=%v", removedAgain, err)
	}
	if got, _ := store.GetToken("https://staging.example.com"); got != "" {
		t.Errorf("expected staging token cleared, got %q", got)
	}
	if got, _ := store.GetToken("https://prod.example.com"); got != "tok-prod" {
		t.Errorf("expected prod token preserved, got %q", got)
	}
}

func TestCredentialResolutionPrecedenceAndLogout(t *testing.T) {
	xdgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgDir)
	t.Setenv(apiKeyEnv, "")
	t.Setenv(deployAPIKeyEnv, "")

	projectDir := t.TempDir()
	legacyFile := filepath.Join(projectDir, ".shaper-auth")
	explicitFile := filepath.Join(projectDir, "custom.auth")

	legacyTok := makeTestJWT(t, time.Now().Add(time.Hour))
	explicitTok := "explicit-token"
	xdgTok := "xdg-stored-token"

	if err := os.WriteFile(legacyFile, []byte(legacyTok+"\n"), 0o600); err != nil {
		t.Fatalf("write legacy file failed: %v", err)
	}
	if err := os.WriteFile(explicitFile, []byte(explicitTok+"\n"), 0o600); err != nil {
		t.Fatalf("write explicit file failed: %v", err)
	}

	serverURL := "https://staging.example.com"

	// 1. Legacy fallback when XDG store has no entry
	if got := resolveAuthTokenForURL(serverURL, "", legacyFile); got != legacyTok {
		t.Fatalf("expected legacy token fallback, got %q", got)
	}

	// 2. XDG store takes precedence over legacy .shaper-auth
	store, err := DefaultCredentialStore()
	if err != nil {
		t.Fatalf("DefaultCredentialStore failed: %v", err)
	}
	if err := store.SetToken(serverURL, xdgTok); err != nil {
		t.Fatalf("SetToken failed: %v", err)
	}
	if err := store.SetToken("https://prod.example.com", "prod-token"); err != nil {
		t.Fatalf("SetToken prod failed: %v", err)
	}
	if got := resolveAuthTokenForURL(serverURL, "", legacyFile); got != xdgTok {
		t.Fatalf("expected XDG store token over legacy, got %q", got)
	}

	// AuthManager also prefers XDG store and falls back to legacy when missing
	am := NewAuthManager(context.Background(), serverURL, "", true)
	am.SetLegacyAuthFile(legacyFile)
	gotAM, err := am.SessionToken()
	if err != nil || gotAM != xdgTok {
		t.Fatalf("expected AuthManager to return XDG token, got %q err=%v", gotAM, err)
	}

	// 3. Explicit --auth-file overrides XDG store
	if got := resolveAuthTokenForURL(serverURL, explicitFile, legacyFile); got != explicitTok {
		t.Fatalf("expected explicit --auth-file over XDG store, got %q", got)
	}

	// 4. Env vars override everything (SHAPER_API_KEY > SHAPER_DEPLOY_API_KEY)
	t.Setenv(deployAPIKeyEnv, "shaperkey.dep.secret123")
	if got := resolveAuthTokenForURL(serverURL, explicitFile, legacyFile); got != "shaperkey.dep.secret123" {
		t.Fatalf("expected SHAPER_DEPLOY_API_KEY override, got %q", got)
	}
	t.Setenv(apiKeyEnv, "shaperkey.api.secret123")
	if got := resolveAuthTokenForURL(serverURL, explicitFile, legacyFile); got != "shaperkey.api.secret123" {
		t.Fatalf("expected SHAPER_API_KEY override, got %q", got)
	}

	// 5. RunLogoutCommand removes only the target URL entry without requiring shaper.json
	if err := RunLogoutCommand(filepath.Join(projectDir, "nonexistent-shaper.json"), serverURL, "", ""); err != nil {
		t.Fatalf("RunLogoutCommand failed: %v", err)
	}
	if got, _ := store.GetToken(serverURL); got != "" {
		t.Errorf("expected staging token removed after logout, got %q", got)
	}
	if got, _ := store.GetToken("https://prod.example.com"); got != "prod-token" {
		t.Errorf("expected prod token untouched after staging logout, got %q", got)
	}
}

func TestCredentialsFileOverride(t *testing.T) {
	xdgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgDir)
	t.Setenv(apiKeyEnv, "")
	t.Setenv(deployAPIKeyEnv, "")

	projectDir := t.TempDir()
	configPath := filepath.Join(projectDir, "shaper.json")
	legacyFile := filepath.Join(projectDir, ".shaper-auth")
	customCredsFile := filepath.Join(t.TempDir(), "custom-creds.json")

	serverURL := "https://staging.example.com"
	otherURL := "https://prod.example.com"

	// Populate default XDG store and legacy .shaper-auth
	defaultStore, err := DefaultCredentialStore()
	if err != nil {
		t.Fatalf("DefaultCredentialStore failed: %v", err)
	}
	if err := defaultStore.SetToken(serverURL, "default-store-token"); err != nil {
		t.Fatalf("SetToken default failed: %v", err)
	}
	if err := os.WriteFile(legacyFile, []byte("legacy-token\n"), 0o600); err != nil {
		t.Fatalf("write legacy file failed: %v", err)
	}

	// 1. Empty --credentials-file store does NOT fall back to default store or legacy .shaper-auth
	authCfg, err := resolveCLIAuthConfig("", customCredsFile, configPath)
	if err != nil {
		t.Fatalf("resolveCLIAuthConfig failed: %v", err)
	}
	if got := resolveAuthTokenWithConfig(serverURL, authCfg); got != "" {
		t.Fatalf("expected empty token for fresh custom credentials file, got %q", got)
	}

	// 2. Populating custom credentials file resolves tokens independently of default store
	customStore := NewCredentialStore(customCredsFile)
	if err := customStore.SetToken(serverURL, "custom-store-token"); err != nil {
		t.Fatalf("SetToken custom failed: %v", err)
	}
	if err := customStore.SetToken(otherURL, "custom-prod-token"); err != nil {
		t.Fatalf("SetToken custom prod failed: %v", err)
	}
	if got := resolveAuthTokenWithConfig(serverURL, authCfg); got != "custom-store-token" {
		t.Fatalf("expected custom store token, got %q", got)
	}

	// 3. RunLogoutCommand with --credentials-file only modifies the custom store, leaving default store untouched
	if err := RunLogoutCommand(configPath, serverURL, "", customCredsFile); err != nil {
		t.Fatalf("RunLogoutCommand with custom credentials file failed: %v", err)
	}
	if got, _ := customStore.GetToken(serverURL); got != "" {
		t.Errorf("expected staging token removed from custom store, got %q", got)
	}
	if got, _ := customStore.GetToken(otherURL); got != "custom-prod-token" {
		t.Errorf("expected prod token preserved in custom store, got %q", got)
	}
	if got, _ := defaultStore.GetToken(serverURL); got != "default-store-token" {
		t.Errorf("expected default store untouched, got %q", got)
	}
}
