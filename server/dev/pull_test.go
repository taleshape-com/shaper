// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"shaper/server/api"
	"testing"
	"time"
)

func TestValidateInsideBaseDir(t *testing.T) {
	baseDir := t.TempDir()

	tests := []struct {
		name      string
		target    string
		expectErr bool
	}{
		{name: "same directory", target: baseDir, expectErr: false},
		{name: "subdirectory", target: filepath.Join(baseDir, "sub", "dir"), expectErr: false},
		{name: "parent traversal", target: filepath.Join(baseDir, "..", "escape"), expectErr: true},
		{name: "double parent traversal", target: filepath.Join(baseDir, "..", "..", "escape"), expectErr: true},
		{name: "nested then escape", target: filepath.Join(baseDir, "sub", "..", "..", "escape"), expectErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateInsideBaseDir(baseDir, tc.target)
			if tc.expectErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !tc.expectErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestWriteAppFilePathTraversal(t *testing.T) {
	baseDir := t.TempDir()

	app := api.App{
		ID:        "test-id",
		Name:      "test",
		Type:      "dashboard",
		Path:      "/../../etc",
		Content:   "SELECT 1",
		UpdatedAt: time.Now(),
	}

	err := writeAppFile(baseDir, app, true)
	if err == nil {
		t.Fatal("expected path traversal to be rejected")
	}

	escapedDir := filepath.Join(baseDir, "..", "..", "etc")
	if _, statErr := os.Stat(escapedDir); statErr == nil {
		t.Fatal("directory was created outside base dir")
	}
}

func TestWriteAppFileSafePath(t *testing.T) {
	baseDir := t.TempDir()

	app := api.App{
		ID:        "test-id",
		Name:      "test",
		Type:      "dashboard",
		Path:      "/dashboards/analytics",
		Content:   "SELECT 1",
		UpdatedAt: time.Now(),
	}

	err := writeAppFile(baseDir, app, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	filePath := filepath.Join(baseDir, "dashboards", "analytics", "test"+DASHBOARD_SUFFIX)
	if _, err := os.Stat(filePath); err != nil {
		t.Fatalf("expected file to exist at %s: %v", filePath, err)
	}
}

func TestWriteAppFileSyncTimestamp(t *testing.T) {
	updatedAt := time.Date(2026, 6, 15, 12, 30, 45, 123456789, time.UTC)
	app := api.App{
		ID:        "test-id",
		Name:      "sales",
		Type:      "dashboard",
		Path:      "/",
		Content:   "SELECT 1;",
		UpdatedAt: updatedAt,
	}

	t.Run("writes shapersync when enabled", func(t *testing.T) {
		baseDir := t.TempDir()
		if err := writeAppFile(baseDir, app, true); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		gotBytes, err := os.ReadFile(filepath.Join(baseDir, "sales"+DASHBOARD_SUFFIX))
		if err != nil {
			t.Fatalf("failed reading written file: %v", err)
		}
		want := "-- shaperid:test-id\n-- shapersync:2026-06-15T12:30:45Z\n\nSELECT 1;"
		if string(gotBytes) != want {
			t.Fatalf("got %q, want %q", string(gotBytes), want)
		}
	})

	t.Run("omits shapersync when disabled", func(t *testing.T) {
		baseDir := t.TempDir()
		if err := writeAppFile(baseDir, app, false); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		gotBytes, err := os.ReadFile(filepath.Join(baseDir, "sales"+DASHBOARD_SUFFIX))
		if err != nil {
			t.Fatalf("failed reading written file: %v", err)
		}
		want := "-- shaperid:test-id\n\nSELECT 1;"
		if string(gotBytes) != want {
			t.Fatalf("got %q, want %q", string(gotBytes), want)
		}
	})
}

func TestRunPullCommand_EditDisabledSkipsSyncTimestamps(t *testing.T) {
	t.Setenv(apiKeyEnv, "")
	t.Setenv(deployAPIKeyEnv, "")
	t.Setenv(headersEnv, "")

	updatedAt := time.Date(2026, 6, 15, 12, 30, 45, 0, time.UTC)

	makeMockServer := func(t *testing.T, sysCfg map[string]any, remoteApps []api.App) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/system/config":
				_ = json.NewEncoder(w).Encode(sysCfg)
			case "/api/apps":
				_ = json.NewEncoder(w).Encode(api.AppsResponse{
					Apps:     remoteApps,
					Page:     1,
					PageSize: 100,
				})
			default:
				http.NotFound(w, r)
			}
		}))
	}

	writeConfig := func(t *testing.T, dir, serverURL string) string {
		t.Helper()
		cfgPath := filepath.Join(dir, "shaper.json")
		if err := SaveConfig(cfgPath, Config{URL: serverURL, Directory: "."}); err != nil {
			t.Fatalf("failed writing shaper.json: %v", err)
		}
		return cfgPath
	}

	t.Run("no-edit skips sync timestamps, staleness updates, and remote deletions", func(t *testing.T) {
		remoteApps := []api.App{
			{
				ID:        "dash_new",
				Name:      "new_dash",
				Type:      "dashboard",
				Path:      "/",
				Content:   "SELECT 'new';",
				UpdatedAt: updatedAt,
			},
			{
				ID:        "task_new",
				Name:      "nightly",
				Type:      "task",
				Path:      "/jobs/",
				Content:   "SELECT 'task';",
				UpdatedAt: updatedAt,
			},
			{
				ID:        "dash_same",
				Name:      "same",
				Type:      "dashboard",
				Path:      "/",
				Content:   "SELECT 'same';",
				UpdatedAt: updatedAt,
			},
			{
				ID:        "dash_stale_same",
				Name:      "stale_same",
				Type:      "dashboard",
				Path:      "/",
				Content:   "SELECT 'stale-same';",
				UpdatedAt: updatedAt,
			},
			{
				ID:        "dash_changed",
				Name:      "changed",
				Type:      "dashboard",
				Path:      "/",
				Content:   "SELECT 'remote-v2';",
				UpdatedAt: updatedAt,
			},
			{
				ID:        "dash_moved",
				Name:      "moved_new",
				Type:      "dashboard",
				Path:      "/reports/",
				Content:   "SELECT 'moved';",
				UpdatedAt: updatedAt,
			},
		}

		srv := makeMockServer(t, map[string]any{
			"loginRequired":    false,
			"editEnabled":      false,
			"customSqlEnabled": true,
		}, remoteApps)
		defer srv.Close()

		dir := t.TempDir()
		cfgPath := writeConfig(t, dir, srv.URL)
		credsPath := filepath.Join(dir, "creds.json")

		// Local file identical to remote, without shapersync header
		samePath := filepath.Join(dir, "same"+DASHBOARD_SUFFIX)
		sameContent := "-- shaperid:dash_same\n\nSELECT 'same';"
		if err := os.WriteFile(samePath, []byte(sameContent), 0o644); err != nil {
			t.Fatal(err)
		}
		oldModTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := os.Chtimes(samePath, oldModTime, oldModTime); err != nil {
			t.Fatal(err)
		}

		// Local file identical to remote, with a stale shapersync header from before --no-edit
		staleSamePath := filepath.Join(dir, "stale_same"+DASHBOARD_SUFFIX)
		staleSameContent := "-- shaperid:dash_stale_same\n-- shapersync:2025-01-01T00:00:00Z\n\nSELECT 'stale-same';"
		if err := os.WriteFile(staleSamePath, []byte(staleSameContent), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(staleSamePath, oldModTime, oldModTime); err != nil {
			t.Fatal(err)
		}

		// Local file with old shapersync header and outdated content
		changedPath := filepath.Join(dir, "changed"+DASHBOARD_SUFFIX)
		if err := os.WriteFile(changedPath, []byte("-- shaperid:dash_changed\n-- shapersync:2025-01-01T00:00:00Z\n\nSELECT 'local-v1';"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Local file at old path that was moved/renamed remotely
		movedOldPath := filepath.Join(dir, "moved_old"+DASHBOARD_SUFFIX)
		if err := os.WriteFile(movedOldPath, []byte("-- shaperid:dash_moved\n\nSELECT 'moved';"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Local-only file with an old shapersync header (should NOT be deleted under --no-edit)
		localOnlyPath := filepath.Join(dir, "local_only"+DASHBOARD_SUFFIX)
		localOnlyContent := "-- shaperid:dash_local_only\n-- shapersync:2025-01-01T00:00:00Z\n\nSELECT 'local';"
		if err := os.WriteFile(localOnlyPath, []byte(localOnlyContent), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := RunPullCommand(context.Background(), cfgPath, "", credsPath, true); err != nil {
			t.Fatalf("RunPullCommand failed: %v", err)
		}

		// 1. Created dashboard has no shapersync timestamp
		newDashBytes, err := os.ReadFile(filepath.Join(dir, "new_dash"+DASHBOARD_SUFFIX))
		if err != nil {
			t.Fatalf("expected new_dash file: %v", err)
		}
		if got, want := string(newDashBytes), "-- shaperid:dash_new\n\nSELECT 'new';"; got != want {
			t.Errorf("new_dash content = %q, want %q", got, want)
		}

		// 2. Created task has no shapersync timestamp
		newTaskBytes, err := os.ReadFile(filepath.Join(dir, "jobs", "nightly"+TASK_SUFFIX))
		if err != nil {
			t.Fatalf("expected nightly task file: %v", err)
		}
		if got, want := string(newTaskBytes), "-- shaperid:task_new\n\nSELECT 'task';"; got != want {
			t.Errorf("nightly content = %q, want %q", got, want)
		}

		// 3. Unchanged files (with or without stale shapersync) were not touched
		sameInfo, err := os.Stat(samePath)
		if err != nil {
			t.Fatalf("failed stating same file: %v", err)
		}
		if !sameInfo.ModTime().Equal(oldModTime) {
			t.Errorf("expected unchanged file not to be rewritten, modTime changed from %v to %v", oldModTime, sameInfo.ModTime())
		}
		staleSameInfo, err := os.Stat(staleSamePath)
		if err != nil {
			t.Fatalf("failed stating stale_same file: %v", err)
		}
		if !staleSameInfo.ModTime().Equal(oldModTime) {
			t.Errorf("expected unchanged file with stale shapersync not to be rewritten, modTime changed from %v to %v", oldModTime, staleSameInfo.ModTime())
		}

		// 4. Changed file was updated and no longer contains shapersync
		changedBytes, err := os.ReadFile(changedPath)
		if err != nil {
			t.Fatalf("failed reading changed file: %v", err)
		}
		if got, want := string(changedBytes), "-- shaperid:dash_changed\n\nSELECT 'remote-v2';"; got != want {
			t.Errorf("changed content = %q, want %q", got, want)
		}

		// 5. Moved/renamed file written at new location without shapersync, old file removed
		movedNewBytes, err := os.ReadFile(filepath.Join(dir, "reports", "moved_new"+DASHBOARD_SUFFIX))
		if err != nil {
			t.Fatalf("expected moved_new file: %v", err)
		}
		if got, want := string(movedNewBytes), "-- shaperid:dash_moved\n\nSELECT 'moved';"; got != want {
			t.Errorf("moved_new content = %q, want %q", got, want)
		}
		if _, err := os.Stat(movedOldPath); !os.IsNotExist(err) {
			t.Errorf("expected old moved file %s to be removed, stat err = %v", movedOldPath, err)
		}

		// 6. Local-only file was preserved
		localOnlyBytes, err := os.ReadFile(localOnlyPath)
		if err != nil {
			t.Fatalf("expected local_only file to remain: %v", err)
		}
		if string(localOnlyBytes) != localOnlyContent {
			t.Errorf("local_only content = %q, want %q", string(localOnlyBytes), localOnlyContent)
		}

		// 7. Second pull is a no-op (does not rewrite any file)
		if err := os.Chtimes(filepath.Join(dir, "new_dash"+DASHBOARD_SUFFIX), oldModTime, oldModTime); err != nil {
			t.Fatal(err)
		}
		if err := RunPullCommand(context.Background(), cfgPath, "", credsPath, true); err != nil {
			t.Fatalf("second RunPullCommand failed: %v", err)
		}
		newDashInfo, err := os.Stat(filepath.Join(dir, "new_dash"+DASHBOARD_SUFFIX))
		if err != nil {
			t.Fatal(err)
		}
		if !newDashInfo.ModTime().Equal(oldModTime) {
			t.Errorf("expected second pull to be a no-op, modTime changed from %v to %v", oldModTime, newDashInfo.ModTime())
		}
	})

	t.Run("no-custom-sql also skips sync timestamps", func(t *testing.T) {
		srv := makeMockServer(t, map[string]any{
			"loginRequired":    false,
			"customSqlEnabled": false,
		}, []api.App{
			{
				ID:        "dash1",
				Name:      "sales",
				Type:      "dashboard",
				Path:      "/",
				Content:   "SELECT 1;",
				UpdatedAt: updatedAt,
			},
		})
		defer srv.Close()

		dir := t.TempDir()
		cfgPath := writeConfig(t, dir, srv.URL)
		credsPath := filepath.Join(dir, "creds.json")

		if err := RunPullCommand(context.Background(), cfgPath, "", credsPath, true); err != nil {
			t.Fatalf("RunPullCommand failed: %v", err)
		}
		gotBytes, err := os.ReadFile(filepath.Join(dir, "sales"+DASHBOARD_SUFFIX))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := string(gotBytes), "-- shaperid:dash1\n\nSELECT 1;"; got != want {
			t.Fatalf("sales = %q, want %q", got, want)
		}
	})

	t.Run("edit-enabled still writes sync timestamps, updates missing timestamps, and deletes removed synced apps", func(t *testing.T) {
		srv := makeMockServer(t, map[string]any{
			"loginRequired":    false,
			"editEnabled":      true,
			"customSqlEnabled": true,
		}, []api.App{
			{
				ID:        "dash_new",
				Name:      "new_dash",
				Type:      "dashboard",
				Path:      "/",
				Content:   "SELECT 'new';",
				UpdatedAt: updatedAt,
			},
			{
				ID:        "dash_missing_sync",
				Name:      "missing_sync",
				Type:      "dashboard",
				Path:      "/",
				Content:   "SELECT 'same';",
				UpdatedAt: updatedAt,
			},
		})
		defer srv.Close()

		dir := t.TempDir()
		cfgPath := writeConfig(t, dir, srv.URL)
		credsPath := filepath.Join(dir, "creds.json")

		missingSyncPath := filepath.Join(dir, "missing_sync"+DASHBOARD_SUFFIX)
		if err := os.WriteFile(missingSyncPath, []byte("-- shaperid:dash_missing_sync\n\nSELECT 'same';"), 0o644); err != nil {
			t.Fatal(err)
		}

		deletedRemotelyPath := filepath.Join(dir, "removed"+DASHBOARD_SUFFIX)
		if err := os.WriteFile(deletedRemotelyPath, []byte("-- shaperid:dash_removed\n-- shapersync:2025-01-01T00:00:00Z\n\nSELECT 'old';"), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := RunPullCommand(context.Background(), cfgPath, "", credsPath, true); err != nil {
			t.Fatalf("RunPullCommand failed: %v", err)
		}

		newBytes, err := os.ReadFile(filepath.Join(dir, "new_dash"+DASHBOARD_SUFFIX))
		if err != nil {
			t.Fatal(err)
		}
		if want := "-- shaperid:dash_new\n-- shapersync:2026-06-15T12:30:45Z\n\nSELECT 'new';"; string(newBytes) != want {
			t.Errorf("new_dash = %q, want %q", string(newBytes), want)
		}

		missingBytes, err := os.ReadFile(missingSyncPath)
		if err != nil {
			t.Fatal(err)
		}
		if want := "-- shaperid:dash_missing_sync\n-- shapersync:2026-06-15T12:30:45Z\n\nSELECT 'same';"; string(missingBytes) != want {
			t.Errorf("missing_sync = %q, want %q", string(missingBytes), want)
		}

		if _, err := os.Stat(deletedRemotelyPath); !os.IsNotExist(err) {
			t.Errorf("expected remotely deleted synced file to be removed, stat err = %v", err)
		}
	})

	t.Run("older server omitting editEnabled defaults to writing sync timestamps", func(t *testing.T) {
		srv := makeMockServer(t, map[string]any{
			"loginRequired": false,
		}, []api.App{
			{
				ID:        "dash1",
				Name:      "legacy",
				Type:      "dashboard",
				Path:      "/",
				Content:   "SELECT 1;",
				UpdatedAt: updatedAt,
			},
		})
		defer srv.Close()

		dir := t.TempDir()
		cfgPath := writeConfig(t, dir, srv.URL)
		credsPath := filepath.Join(dir, "creds.json")

		if err := RunPullCommand(context.Background(), cfgPath, "", credsPath, true); err != nil {
			t.Fatalf("RunPullCommand failed: %v", err)
		}
		gotBytes, err := os.ReadFile(filepath.Join(dir, "legacy"+DASHBOARD_SUFFIX))
		if err != nil {
			t.Fatal(err)
		}
		if want := "-- shaperid:dash1\n-- shapersync:2026-06-15T12:30:45Z\n\nSELECT 1;"; string(gotBytes) != want {
			t.Errorf("legacy = %q, want %q", string(gotBytes), want)
		}
	})
}

func TestSanitizeFileNameForOS(t *testing.T) {
	tests := []struct {
		name  string
		goos  string
		input string
		want  string
	}{
		{name: "linux keeps colon", goos: "linux", input: "Sales: Q1?", want: "Sales: Q1?"},
		{name: "linux replaces slashes", goos: "linux", input: "a/b\\c", want: "a_b_c"},
		{name: "windows replaces forbidden chars", goos: "windows", input: `Sales: Q1 <2026> "Rev" | *?`, want: "Sales_ Q1 _2026_ _Rev_ _ __"},
		{name: "windows trims trailing dots and spaces", goos: "windows", input: "Revenue. . ", want: "Revenue"},
		{name: "windows prefixes reserved CON", goos: "windows", input: "CON", want: "_CON"},
		{name: "windows prefixes reserved nul lowercase", goos: "windows", input: "nul", want: "_nul"},
		{name: "windows prefixes reserved COM1 with dot", goos: "windows", input: "com1.report", want: "_com1.report"},
		{name: "windows all dots falls back to underscore", goos: "windows", input: "...", want: "_"},
		{name: "windows normal name unchanged", goos: "windows", input: "Weekly Revenue", want: "Weekly Revenue"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeFileNameForOS(tc.input, tc.goos); got != tc.want {
				t.Fatalf("sanitizeFileNameForOS(%q, %q) = %q, want %q", tc.input, tc.goos, got, tc.want)
			}
		})
	}
}

func TestCanonicalPathKeyForOS(t *testing.T) {
	if got := canonicalPathKeyForOS("Reports/Sales.dashboard.sql", "windows"); got != canonicalPathKeyForOS("reports/sales.dashboard.sql", "windows") {
		t.Fatalf("expected case-insensitive canonical key on windows, got %q", got)
	}
	if canonicalPathKeyForOS("Reports/Sales.dashboard.sql", "linux") == canonicalPathKeyForOS("reports/sales.dashboard.sql", "linux") {
		t.Fatal("expected case-sensitive canonical key on linux")
	}
}

func TestIsSameFile(t *testing.T) {
	dir := t.TempDir()
	fileA := filepath.Join(dir, "a.sql")
	fileB := filepath.Join(dir, "b.sql")
	if err := os.WriteFile(fileA, []byte("SELECT 1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("SELECT 2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !isSameFile(fileA, fileA) {
		t.Fatal("expected fileA to be the same file as itself")
	}
	if isSameFile(fileA, fileB) {
		t.Fatal("expected fileA and fileB to be different files")
	}
}
