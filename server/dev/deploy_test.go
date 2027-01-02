// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"shaper/server/api"
	"shaper/server/comms"
	"shaper/server/core"
	"strings"
	"testing"
	"time"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"
)

func setupTestApp(t *testing.T) (*core.App, func()) {
	t.Helper()
	dataDir := t.TempDir()
	return setupTestAppWithPaths(t, filepath.Join(dataDir, "test.sqlite"), filepath.Join(dataDir, "nats"), filepath.Base(dataDir))
}

func setupTestAppWithPaths(t *testing.T, sqliteDBFile, natsDir, streamSuffix string) (*core.App, func()) {
	t.Helper()

	sqliteDbx, err := sqlx.Connect("sqlite", sqliteDBFile)
	if err != nil {
		t.Fatalf("failed to connect sqlite: %v", err)
	}

	duckdbConnector, err := duckdb.NewConnector("", nil)
	if err != nil {
		t.Fatalf("failed to create duckdb connector: %v", err)
	}
	duckdbSqlDb := sql.OpenDB(duckdbConnector)
	duckdbSqlxDb := sqlx.NewDb(duckdbSqlDb, "duckdb")

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	app, err := core.New(
		"shaper-test",
		"test-node",
		"dev",
		sqliteDbx,
		duckdbSqlxDb,
		":memory:",
		"",
		"",
		"",
		false,
		"",
		"_shaper",
		logger,
		"/",
		15*time.Minute,
		24*time.Hour,
		7*24*time.Hour,
		false,
		false,
		true, // noTasks
		false,
		false, // noCustomSQL
		false, // noAPIKeys
		false, // noIngest
		true,  // noChromeSandbox
		"shaper.ingest.",
		"shaper.state.",
		"shaper-state-test-"+streamSuffix,
		0,
		"shaper-config-test-"+streamSuffix,
		"shaper-tmp-dashboards-test-"+streamSuffix,
		24*time.Hour,
		"shaper-downloads-test-"+streamSuffix,
		10*time.Minute,
		"shaper-tasks-test-"+streamSuffix,
		"shaper.tasks.",
		"shaper-task-queue-consumer-test-"+streamSuffix,
		"shaper-task-results-test-"+streamSuffix,
		"shaper.task-results.",
		0,
		"shaper.task-broadcast",
		"",
		"",
		"",
		"",
		"",
		false,
		"",
		"",
		"",
		false,
	)
	if err != nil {
		t.Fatalf("failed to create app: %v", err)
	}

	c, err := comms.New(comms.Config{
		Logger:              logger.WithGroup("nats"),
		Host:                "127.0.0.1",
		Port:                0,
		JSDir:               natsDir,
		Sqlite:              sqliteDbx,
		IngestSubjectPrefix: "shaper.ingest.",
	})
	if err != nil {
		t.Fatalf("failed to start comms: %v", err)
	}

	if err := app.Init(c.Conn); err != nil {
		c.Close()
		t.Fatalf("failed to init app with NATS: %v", err)
	}

	cleanup := func() {
		app.Close()
		c.Close()
		sqliteDbx.Close()
		duckdbSqlxDb.Close()
	}

	return app, cleanup
}

func TestDeployOnStartup(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	ctx := context.Background()

	// Test 1: non-existent directory
	missingDir := filepath.Join(t.TempDir(), "non-existent", "dir")
	err := DeployOnStartup(ctx, app, missingDir)
	if err == nil {
		t.Fatalf("expected error for non-existent directory")
	}
	if _, statErr := os.Stat(missingDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected non-existent deploy directory not to be created")
	}

	// Test 2: valid directory with a dashboard
	tmpDir := t.TempDir()
	dashPath := filepath.Join(tmpDir, "sales.dashboard.sql")
	dashContent := "-- shaperid:dash123\n\nSELECT * FROM sales;"
	if err := os.WriteFile(dashPath, []byte(dashContent), 0o644); err != nil {
		t.Fatalf("failed to write dashboard file: %v", err)
	}

	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("DeployOnStartup failed: %v", err)
	}

	// Verify dashboard in DB
	resp, err := core.ListApps(app, ctx, core.ListAppsOptions{IncludeContent: true, Path: "/"})
	if err != nil {
		t.Fatalf("ListApps failed: %v", err)
	}
	if len(resp.Apps) != 1 {
		t.Fatalf("expected 1 app in DB, got %d", len(resp.Apps))
	}
	if resp.Apps[0].ID != "dash123" {
		t.Fatalf("expected app ID 'dash123', got %q", resp.Apps[0].ID)
	}
	if resp.Apps[0].Name != "sales" {
		t.Fatalf("expected app Name 'sales', got %q", resp.Apps[0].Name)
	}
	if resp.Apps[0].Content != "SELECT * FROM sales;" {
		t.Fatalf("expected stripped content, got %q", resp.Apps[0].Content)
	}

	// Test 3: re-run DeployOnStartup without changes
	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("DeployOnStartup second run failed: %v", err)
	}

	// Test 4: update dashboard content locally and re-deploy
	updatedContent := "-- shaperid:dash123\n\nSELECT id, amount FROM sales;"
	if err := os.WriteFile(dashPath, []byte(updatedContent), 0o644); err != nil {
		t.Fatalf("failed to update dashboard file: %v", err)
	}

	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("DeployOnStartup after update failed: %v", err)
	}

	resp, err = core.ListApps(app, ctx, core.ListAppsOptions{IncludeContent: true, Path: "/"})
	if err != nil {
		t.Fatalf("ListApps failed: %v", err)
	}
	if resp.Apps[0].Content != "SELECT id, amount FROM sales;" {
		t.Fatalf("expected updated content in DB, got %q", resp.Apps[0].Content)
	}
}

func TestDeployOnStartup_StructuredLogging(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	var logBuf bytes.Buffer
	app.Logger = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	ctx := context.Background()
	tmpDir := t.TempDir()

	// Add an ignored .sql file and a valid dashboard
	ignoredPath := filepath.Join(tmpDir, "ignored.sql")
	if err := os.WriteFile(ignoredPath, []byte("SELECT 1;"), 0o644); err != nil {
		t.Fatalf("failed to write file: %v", err)
	}

	dashPath := filepath.Join(tmpDir, "sales.dashboard.sql")
	dashContent := "-- shaperid:dash123\n\nSELECT * FROM sales;"
	if err := os.WriteFile(dashPath, []byte(dashContent), 0o644); err != nil {
		t.Fatalf("failed to write dashboard file: %v", err)
	}

	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("DeployOnStartup failed: %v", err)
	}

	logs := logBuf.String()
	if !strings.Contains(logs, `level=WARN`) || !strings.Contains(logs, `File ends with .sql`) {
		t.Errorf("expected warning log for ignored .sql file, got:\n%s", logs)
	}
	if !strings.Contains(logs, `level=INFO msg="Startup deploy: applying changes" count=1`) {
		t.Errorf("expected applying changes log, got:\n%s", logs)
	}
	if !strings.Contains(logs, `level=INFO msg="Deploy operation" operation=create id=dash123 path=/sales.dashboard.sql`) {
		t.Errorf("expected deploy operation log, got:\n%s", logs)
	}
	if !strings.Contains(logs, `level=INFO msg="Startup deploy completed successfully"`) {
		t.Errorf("expected completion log, got:\n%s", logs)
	}

	// Second run: no changes
	logBuf.Reset()
	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("DeployOnStartup second run failed: %v", err)
	}

	logs = logBuf.String()
	if !strings.Contains(logs, `level=INFO msg="Startup deploy: no changes detected; apps up to date"`) {
		t.Errorf("expected no changes log, got:\n%s", logs)
	}
}

func TestLogDeployChanges_Format(t *testing.T) {
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("failed to create pipe: %v", err)
	}
	os.Stdout = w

	id := "dash123"
	name := "sales"
	path := "/"
	content := "SELECT 1;"
	ops := []api.AppRequest{
		{
			Operation: "create",
			Type:      "dashboard",
			Data: api.DashboardData{
				ID:      &id,
				Name:    &name,
				Path:    &path,
				Content: &content,
			},
		},
	}
	localApps := map[string]LocalApp{
		"dash123": {
			ID:   "dash123",
			Name: "sales",
			Path: "/",
			Type: "dashboard",
		},
	}
	remoteApps := map[string]api.App{}

	logDeployChanges(ops, localApps, remoteApps)

	w.Close()
	os.Stdout = oldStdout

	var buf bytes.Buffer
	if _, err := buf.ReadFrom(r); err != nil {
		t.Fatalf("failed to read buffer: %v", err)
	}
	out := buf.String()

	expected := "create dash123: /sales.dashboard.sql\n"
	if out != expected {
		t.Errorf("expected %q, got %q", expected, out)
	}
}

func TestAdminUserAutoGeneratedOnStartup(t *testing.T) {
	dataDir := t.TempDir()
	sqliteDBFile := filepath.Join(dataDir, "test.sqlite")
	sqliteDbx, err := sqlx.Connect("sqlite", sqliteDBFile)
	if err != nil {
		t.Fatalf("failed to connect sqlite: %v", err)
	}
	defer sqliteDbx.Close()

	duckdbConnector, err := duckdb.NewConnector("", nil)
	if err != nil {
		t.Fatalf("failed to create duckdb connector: %v", err)
	}
	duckdbSqlDb := sql.OpenDB(duckdbConnector)
	duckdbSqlxDb := sqlx.NewDb(duckdbSqlDb, "duckdb")
	defer duckdbSqlxDb.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	app, err := core.New(
		"shaper-test",
		"test-node",
		"dev",
		sqliteDbx,
		duckdbSqlxDb,
		":memory:",
		"",
		"",
		"",
		false,
		"",
		"_shaper",
		logger,
		"/",
		15*time.Minute,
		24*time.Hour,
		7*24*time.Hour,
		false,
		false,
		true,
		false,
		false,
		false,
		false,
		true,
		"shaper.ingest.",
		"shaper.state.",
		"shaper-state-admin-test-"+filepath.Base(dataDir),
		0,
		"shaper-config-admin-test-"+filepath.Base(dataDir),
		"shaper-tmp-dashboards-admin-test-"+filepath.Base(dataDir),
		24*time.Hour,
		"shaper-downloads-admin-test-"+filepath.Base(dataDir),
		10*time.Minute,
		"shaper-tasks-admin-test-"+filepath.Base(dataDir),
		"shaper.tasks.",
		"shaper-task-queue-consumer-admin-test-"+filepath.Base(dataDir),
		"shaper-task-results-admin-test-"+filepath.Base(dataDir),
		"shaper.task-results.",
		0,
		"shaper.task-broadcast",
		"",
		"",
		"",
		"Admin@Example.com",
		"super-secret-password",
		false,
		"",
		"",
		"",
		false,
	)
	if err != nil {
		t.Fatalf("failed to create app: %v", err)
	}

	// LoginRequired must be true immediately after core.New, even before Init creates the user
	if !app.LoginRequired {
		t.Fatal("expected LoginRequired to be true when admin-email is configured")
	}
	if strings.Contains(logBuf.String(), "No users found. Authentication is disabled") {
		t.Fatal("expected no warning about disabled authentication when admin-email is configured")
	}

	natsDir := filepath.Join(dataDir, "nats")
	c, err := comms.New(comms.Config{
		Logger:              logger.WithGroup("nats"),
		Host:                "127.0.0.1",
		Port:                0,
		JSDir:               natsDir,
		Sqlite:              sqliteDbx,
		IngestSubjectPrefix: "shaper.ingest.",
	})
	if err != nil {
		t.Fatalf("failed to start comms: %v", err)
	}
	defer c.Close()

	if err := app.Init(c.Conn); err != nil {
		t.Fatalf("failed to init app with NATS: %v", err)
	}
	defer app.Close()

	ctx := context.Background()

	// Verify admin user was created and can log in
	sessionToken, err := core.Login(app, ctx, "admin@example.com", "super-secret-password")
	if err != nil {
		t.Fatalf("expected login to succeed for auto-generated admin user, got error: %v", err)
	}
	if sessionToken == "" {
		t.Fatal("expected non-empty session token")
	}

	// Calling CreateAdminUser again (or re-running Init on restart) should be idempotent
	_, err = core.CreateAdminUser(app, ctx, "other@example.com", "other-pass", "Other")
	if err != core.ErrUserSetupCompleted {
		t.Fatalf("expected ErrUserSetupCompleted when creating second admin user, got: %v", err)
	}
}

func TestAdminUserStartupLogsOnRestart(t *testing.T) {
	dataDir := t.TempDir()
	sqliteDBFile := filepath.Join(dataDir, "test.sqlite")
	natsDir := filepath.Join(dataDir, "nats")
	suffix := filepath.Base(dataDir)

	startApp := func(t *testing.T, adminEmail, adminPassword string) (*core.App, *bytes.Buffer, func()) {
		t.Helper()
		sqliteDbx, err := sqlx.Connect("sqlite", sqliteDBFile)
		if err != nil {
			t.Fatalf("failed to connect sqlite: %v", err)
		}

		duckdbConnector, err := duckdb.NewConnector("", nil)
		if err != nil {
			sqliteDbx.Close()
			t.Fatalf("failed to create duckdb connector: %v", err)
		}
		duckdbSqlxDb := sqlx.NewDb(sql.OpenDB(duckdbConnector), "duckdb")

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))

		app, err := core.New(
			"shaper-test",
			"test-node",
			"dev",
			sqliteDbx,
			duckdbSqlxDb,
			":memory:",
			"",
			"",
			"",
			false,
			"",
			"_shaper",
			logger,
			"/",
			15*time.Minute,
			24*time.Hour,
			7*24*time.Hour,
			false,
			false,
			true,
			false,
			false,
			false,
			false,
			true,
			"shaper.ingest.",
			"shaper.state.",
			"shaper-state-admin-restart-"+suffix,
			0,
			"shaper-config-admin-restart-"+suffix,
			"shaper-tmp-dashboards-admin-restart-"+suffix,
			24*time.Hour,
			"shaper-downloads-admin-restart-"+suffix,
			10*time.Minute,
			"shaper-tasks-admin-restart-"+suffix,
			"shaper.tasks.",
			"shaper-task-queue-consumer-admin-restart-"+suffix,
			"shaper-task-results-admin-restart-"+suffix,
			"shaper.task-results.",
			0,
			"shaper.task-broadcast",
			"",
			"",
			"",
			adminEmail,
			adminPassword,
			false,
			"",
			"",
			"",
			false,
		)
		if err != nil {
			duckdbSqlxDb.Close()
			sqliteDbx.Close()
			t.Fatalf("failed to create app: %v", err)
		}

		c, err := comms.New(comms.Config{
			Logger:              logger.WithGroup("nats"),
			Host:                "127.0.0.1",
			Port:                0,
			JSDir:               natsDir,
			Sqlite:              sqliteDbx,
			IngestSubjectPrefix: "shaper.ingest.",
		})
		if err != nil {
			duckdbSqlxDb.Close()
			sqliteDbx.Close()
			t.Fatalf("failed to start comms: %v", err)
		}

		if err := app.Init(c.Conn); err != nil {
			c.Close()
			duckdbSqlxDb.Close()
			sqliteDbx.Close()
			t.Fatalf("failed to init app: %v", err)
		}

		cleanup := func() {
			app.Close()
			c.Close()
			duckdbSqlxDb.Close()
			sqliteDbx.Close()
		}
		return app, &logBuf, cleanup
	}

	ctx := context.Background()

	// Initial startup creates the admin user
	_, initLogs, cleanup := startApp(t, "Admin@Example.com", "initial-secret-password")
	if !strings.Contains(initLogs.String(), "Created initial admin user") {
		t.Fatalf("expected initial admin creation log, got: %s", initLogs.String())
	}
	cleanup()

	t.Run("restart with same credentials logs info", func(t *testing.T) {
		app, logs, cleanup := startApp(t, "Admin@Example.com", "initial-secret-password")
		defer cleanup()

		out := logs.String()
		if !strings.Contains(out, "level=INFO") || !strings.Contains(out, "Skipping initial admin user creation because users already exist") {
			t.Fatalf("expected info log about skipping admin creation, got: %s", out)
		}
		if strings.Contains(out, "level=WARN") {
			t.Fatalf("expected no warning when credentials match existing user, got: %s", out)
		}
		if strings.Contains(out, "initial-secret-password") {
			t.Fatalf("expected password not to appear in logs, got: %s", out)
		}
		if _, err := core.Login(app, ctx, "admin@example.com", "initial-secret-password"); err != nil {
			t.Fatalf("expected login with initial credentials to succeed, got: %v", err)
		}
	})

	t.Run("restart with changed password logs warning and keeps original password", func(t *testing.T) {
		app, logs, cleanup := startApp(t, "Admin@Example.com", "changed-secret-password")
		defer cleanup()

		out := logs.String()
		if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "configured password does not match the existing user") {
			t.Fatalf("expected warning about mismatched password, got: %s", out)
		}
		if strings.Contains(out, "changed-secret-password") || strings.Contains(out, "initial-secret-password") {
			t.Fatalf("expected passwords not to appear in logs, got: %s", out)
		}
		if _, err := core.Login(app, ctx, "admin@example.com", "initial-secret-password"); err != nil {
			t.Fatalf("expected original password to still work, got: %v", err)
		}
		if _, err := core.Login(app, ctx, "admin@example.com", "changed-secret-password"); err == nil {
			t.Fatal("expected changed password to be rejected")
		}
	})

	t.Run("restart with changed email logs warning and keeps original user", func(t *testing.T) {
		app, logs, cleanup := startApp(t, "other@example.com", "other-secret-password")
		defer cleanup()

		out := logs.String()
		if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "configured email does not match any existing user") {
			t.Fatalf("expected warning about mismatched email, got: %s", out)
		}
		if strings.Contains(out, "other-secret-password") {
			t.Fatalf("expected password not to appear in logs, got: %s", out)
		}
		if _, err := core.Login(app, ctx, "admin@example.com", "initial-secret-password"); err != nil {
			t.Fatalf("expected original user login to still work, got: %v", err)
		}
		if _, err := core.Login(app, ctx, "other@example.com", "other-secret-password"); err == nil {
			t.Fatal("expected login with changed email to be rejected")
		}
	})

	t.Run("restart with flags removed keeps auth enabled and logs no admin flag message", func(t *testing.T) {
		app, logs, cleanup := startApp(t, "", "")
		defer cleanup()

		if !app.LoginRequired {
			t.Fatal("expected LoginRequired to remain true after removing admin flags")
		}
		out := logs.String()
		if strings.Contains(out, "--admin-email") || strings.Contains(out, "Authentication is disabled") {
			t.Fatalf("unexpected log output when admin flags are removed: %s", out)
		}
		if _, err := core.Login(app, ctx, "admin@example.com", "initial-secret-password"); err != nil {
			t.Fatalf("expected original user login to still work, got: %v", err)
		}
	})
}

func appsByID(t *testing.T, app *core.App, ctx context.Context) map[string]api.App {
	t.Helper()
	resp, err := core.ListApps(app, ctx, core.ListAppsOptions{
		IncludeSubfolders: true,
		IncludeContent:    true,
		Path:              "/",
	})
	if err != nil {
		t.Fatalf("ListApps failed: %v", err)
	}
	result := make(map[string]api.App, len(resp.Apps))
	for _, a := range resp.Apps {
		if a.Type == "dashboard" || a.Type == "task" {
			result[a.ID] = a
		}
	}
	return result
}

func TestDeployOnStartup_NoEditOverwritesAndDeletes(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()
	app.NoEdit = true

	ctx := context.Background()
	userCtx := core.ContextWithActor(ctx, &core.Actor{Type: core.ActorUser, ID: "alice"})

	// Pre-populate DB with dashboards created/edited by a user and an old conflict backup
	if _, err := core.CreateDashboard(app, userCtx, "sales", "SELECT 'user-edit';", "/", false, "dash1"); err != nil {
		t.Fatalf("failed creating dash1: %v", err)
	}
	if _, err := core.CreateDashboard(app, userCtx, "stale-sync", "SELECT 'user-edit-2';", "/", false, "dash2"); err != nil {
		t.Fatalf("failed creating dash2: %v", err)
	}
	if _, err := core.CreateDashboard(app, userCtx, "removed-in-files", "SELECT 'old';", "/", false, "dash_removed"); err != nil {
		t.Fatalf("failed creating dash_removed: %v", err)
	}
	if _, err := core.CreateDashboard(app, userCtx, "sales (conflict 1)", "SELECT 'old-conflict';", "/", false, "dash1-conflict-1"); err != nil {
		t.Fatalf("failed creating old conflict dashboard: %v", err)
	}

	tmpDir := t.TempDir()
	// dash1 has NO shapersync timestamp
	if err := os.WriteFile(filepath.Join(tmpDir, "sales.dashboard.sql"), []byte("-- shaperid:dash1\n\nSELECT 'file-v1';"), 0o644); err != nil {
		t.Fatalf("failed writing dash1 file: %v", err)
	}
	// dash2 has an OLD shapersync timestamp
	oldSync := time.Now().Add(-1 * time.Hour).UTC().Format(time.RFC3339)
	if err := os.WriteFile(filepath.Join(tmpDir, "stale-sync.dashboard.sql"), []byte("-- shaperid:dash2\n-- shapersync:"+oldSync+"\n\nSELECT 'file-v2';"), 0o644); err != nil {
		t.Fatalf("failed writing dash2 file: %v", err)
	}

	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("DeployOnStartup with NoEdit failed: %v", err)
	}

	got := appsByID(t, app, ctx)
	if len(got) != 2 {
		t.Fatalf("expected exactly 2 apps after --no-edit deploy, got %d: %+v", len(got), got)
	}
	if got["dash1"].Content != "SELECT 'file-v1';" {
		t.Errorf("expected dash1 overwritten with file content, got %q", got["dash1"].Content)
	}
	if got["dash2"].Content != "SELECT 'file-v2';" {
		t.Errorf("expected dash2 overwritten with file content, got %q", got["dash2"].Content)
	}
	if _, exists := got["dash_removed"]; exists {
		t.Errorf("expected dash_removed to be deleted under --no-edit")
	}
	if _, exists := got["dash1-conflict-1"]; exists {
		t.Errorf("expected old conflict backup to be deleted under --no-edit")
	}
}

func TestDeployOnStartup_ConflictCreatesBackupAndPreservesAcrossRestarts(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()
	app.NoEdit = false

	ctx := context.Background()
	userCtx := core.ContextWithActor(ctx, &core.Actor{Type: core.ActorUser, ID: "alice"})

	tmpDir := t.TempDir()
	reportsDir := filepath.Join(tmpDir, "reports")
	if err := os.MkdirAll(reportsDir, 0o755); err != nil {
		t.Fatalf("failed creating reports dir: %v", err)
	}
	dashPath := filepath.Join(reportsDir, "sales.dashboard.sql")

	// Startup 1: initial deploy
	if err := os.WriteFile(dashPath, []byte("-- shaperid:dash123\n\nSELECT 'v1';"), 0o644); err != nil {
		t.Fatalf("failed writing file: %v", err)
	}
	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("initial DeployOnStartup failed: %v", err)
	}

	// User edits dashboard in UI
	if err := core.SaveDashboardQuery(app, userCtx, "dash123", "SELECT 'ui-edit-1';"); err != nil {
		t.Fatalf("SaveDashboardQuery failed: %v", err)
	}

	// Startup 2: file changed (no shapersync) -> should overwrite dash123 AND create conflict backup at /reports/
	if err := os.WriteFile(dashPath, []byte("-- shaperid:dash123\n\nSELECT 'file-v2';"), 0o644); err != nil {
		t.Fatalf("failed updating file: %v", err)
	}
	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("DeployOnStartup with conflict failed: %v", err)
	}

	got := appsByID(t, app, ctx)
	if len(got) != 2 {
		t.Fatalf("expected 2 dashboards (original + conflict backup), got %d: %+v", len(got), got)
	}
	orig := got["dash123"]
	if orig.Content != "SELECT 'file-v2';" || orig.Name != "sales" || orig.Path != "/reports/" {
		t.Errorf("unexpected original dashboard state: %+v", orig)
	}
	conflict1, ok := got["dash123-conflict-1"]
	if !ok {
		t.Fatalf("expected conflict dashboard 'dash123-conflict-1', got keys: %+v", got)
	}
	if conflict1.Name != "sales (conflict 1)" {
		t.Errorf("expected conflict name 'sales (conflict 1)', got %q", conflict1.Name)
	}
	if conflict1.Path != "/reports/" {
		t.Errorf("expected conflict path '/reports/', got %q", conflict1.Path)
	}
	if conflict1.Content != "SELECT 'ui-edit-1';" {
		t.Errorf("expected conflict content to hold previously deployed version, got %q", conflict1.Content)
	}

	// Startup 3: immediate restart with no changes -> conflict backup must NOT be deleted
	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("DeployOnStartup restart failed: %v", err)
	}
	got = appsByID(t, app, ctx)
	if len(got) != 2 {
		t.Fatalf("expected conflict backup to persist across restart, got %d apps", len(got))
	}

	// Startup 4: file updated again with NO UI edits -> should update cleanly with NO extra conflict
	if err := os.WriteFile(dashPath, []byte("-- shaperid:dash123\n\nSELECT 'file-v3';"), 0o644); err != nil {
		t.Fatalf("failed updating file: %v", err)
	}
	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("DeployOnStartup after clean file update failed: %v", err)
	}
	got = appsByID(t, app, ctx)
	if len(got) != 2 {
		t.Fatalf("expected no additional conflict when remote was not edited in UI, got %d apps", len(got))
	}
	if got["dash123"].Content != "SELECT 'file-v3';" {
		t.Errorf("expected dash123 updated to file-v3, got %q", got["dash123"].Content)
	}
}

func TestDeployOnStartup_MultipleConflictsInARow(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()
	app.NoEdit = false

	ctx := context.Background()
	userCtx := core.ContextWithActor(ctx, &core.Actor{Type: core.ActorUser, ID: "alice"})
	noAuthUICtx := core.ContextWithActor(ctx, &core.Actor{Type: core.ActorNoAuth})

	tmpDir := t.TempDir()
	dashPath := filepath.Join(tmpDir, "sales.dashboard.sql")

	// Initial deploy
	if err := os.WriteFile(dashPath, []byte("-- shaperid:dash123\n\nSELECT 'v1';"), 0o644); err != nil {
		t.Fatalf("failed writing file: %v", err)
	}
	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("initial deploy failed: %v", err)
	}

	// Conflict 1: user edits in UI, file has stale shapersync timestamp
	if err := core.SaveDashboardQuery(app, userCtx, "dash123", "SELECT 'ui-1';"); err != nil {
		t.Fatalf("SaveDashboardQuery 1 failed: %v", err)
	}
	staleSync := time.Now().Add(-1 * time.Hour).UTC().Format(time.RFC3339)
	if err := os.WriteFile(dashPath, []byte("-- shaperid:dash123\n-- shapersync:"+staleSync+"\n\nSELECT 'file-2';"), 0o644); err != nil {
		t.Fatalf("failed writing file 2: %v", err)
	}
	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("conflict 1 deploy failed: %v", err)
	}

	// Conflict 2: no-auth UI edit, file changed again
	if err := core.SaveDashboardQuery(app, noAuthUICtx, "dash123", "SELECT 'ui-2';"); err != nil {
		t.Fatalf("SaveDashboardQuery 2 failed: %v", err)
	}
	if err := os.WriteFile(dashPath, []byte("-- shaperid:dash123\n\nSELECT 'file-3';"), 0o644); err != nil {
		t.Fatalf("failed writing file 3: %v", err)
	}
	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("conflict 2 deploy failed: %v", err)
	}

	got := appsByID(t, app, ctx)
	if len(got) != 3 {
		t.Fatalf("expected 3 dashboards (original + 2 conflicts), got %d: %+v", len(got), got)
	}
	if got["dash123"].Content != "SELECT 'file-3';" {
		t.Errorf("expected dash123 to have file-3, got %q", got["dash123"].Content)
	}
	if got["dash123-conflict-1"].Name != "sales (conflict 1)" || got["dash123-conflict-1"].Content != "SELECT 'ui-1';" {
		t.Errorf("unexpected conflict 1: %+v", got["dash123-conflict-1"])
	}
	if got["dash123-conflict-2"].Name != "sales (conflict 2)" || got["dash123-conflict-2"].Content != "SELECT 'ui-2';" {
		t.Errorf("unexpected conflict 2: %+v", got["dash123-conflict-2"])
	}

	// Delete conflict 1, then trigger conflict 3 -> should be numbered 3 (monotonically increasing)
	if err := core.DeleteDashboard(app, userCtx, "dash123-conflict-1"); err != nil {
		t.Fatalf("DeleteDashboard failed: %v", err)
	}
	if err := core.SaveDashboardQuery(app, userCtx, "dash123", "SELECT 'ui-3';"); err != nil {
		t.Fatalf("SaveDashboardQuery 3 failed: %v", err)
	}
	if err := os.WriteFile(dashPath, []byte("-- shaperid:dash123\n\nSELECT 'file-4';"), 0o644); err != nil {
		t.Fatalf("failed writing file 4: %v", err)
	}
	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("conflict 3 deploy failed: %v", err)
	}

	got = appsByID(t, app, ctx)
	if len(got) != 3 {
		t.Fatalf("expected 3 dashboards (original + conflict 2 + conflict 3), got %d: %+v", len(got), got)
	}
	if got["dash123"].Content != "SELECT 'file-4';" {
		t.Errorf("expected dash123 to have file-4, got %q", got["dash123"].Content)
	}
	if got["dash123-conflict-3"].Name != "sales (conflict 3)" || got["dash123-conflict-3"].Content != "SELECT 'ui-3';" {
		t.Errorf("unexpected conflict 3: %+v", got["dash123-conflict-3"])
	}
}

func TestDeployOnStartup_FreshSyncTimestampDoesNotCreateConflict(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()
	app.NoEdit = false

	ctx := context.Background()
	userCtx := core.ContextWithActor(ctx, &core.Actor{Type: core.ActorUser, ID: "alice"})

	if _, err := core.CreateDashboard(app, userCtx, "sales", "SELECT 'ui-v1';", "/", false, "dash123"); err != nil {
		t.Fatalf("failed creating dashboard: %v", err)
	}

	tmpDir := t.TempDir()
	freshSync := time.Now().Add(2 * time.Second).UTC().Format(time.RFC3339)
	if err := os.WriteFile(filepath.Join(tmpDir, "sales.dashboard.sql"), []byte("-- shaperid:dash123\n-- shapersync:"+freshSync+"\n\nSELECT 'file-v2';"), 0o644); err != nil {
		t.Fatalf("failed writing file: %v", err)
	}

	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("DeployOnStartup failed: %v", err)
	}

	got := appsByID(t, app, ctx)
	if len(got) != 1 {
		t.Fatalf("expected no conflict backup with fresh shapersync timestamp, got %d apps: %+v", len(got), got)
	}
	if got["dash123"].Content != "SELECT 'file-v2';" {
		t.Errorf("expected dash123 updated to file-v2, got %q", got["dash123"].Content)
	}
}

func TestDeployOnStartup_PreservesUIAppsAndDeletesUneditedRemovedApps(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()
	app.NoEdit = false

	ctx := context.Background()
	userCtx := core.ContextWithActor(ctx, &core.Actor{Type: core.ActorUser, ID: "alice"})

	// Pre-create a dashboard originally created by a user, then updated via startup deploy
	if _, err := core.CreateDashboard(app, userCtx, "user-origin-then-deployed", "SELECT 'initial-ui';", "/", false, "dash_user_origin"); err != nil {
		t.Fatalf("failed creating dash_user_origin: %v", err)
	}

	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "keep-clean.dashboard.sql"), []byte("-- shaperid:dash_clean\n\nSELECT 'clean';"), 0o644); err != nil {
		t.Fatalf("failed writing file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "edited-then-removed.dashboard.sql"), []byte("-- shaperid:dash_edited\n\nSELECT 'orig';"), 0o644); err != nil {
		t.Fatalf("failed writing file: %v", err)
	}
	freshSync := time.Now().Add(2 * time.Second).UTC().Format(time.RFC3339)
	if err := os.WriteFile(filepath.Join(tmpDir, "user-origin-then-deployed.dashboard.sql"), []byte("-- shaperid:dash_user_origin\n-- shapersync:"+freshSync+"\n\nSELECT 'deployed-v2';"), 0o644); err != nil {
		t.Fatalf("failed writing file: %v", err)
	}
	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("initial deploy failed: %v", err)
	}

	// User creates a dashboard in UI and edits dash_edited in UI
	if _, err := core.CreateDashboard(app, userCtx, "user-adhoc", "SELECT 'adhoc';", "/", false, "ui_dash"); err != nil {
		t.Fatalf("failed creating ui_dash: %v", err)
	}
	if err := core.SaveDashboardQuery(app, userCtx, "dash_edited", "SELECT 'ui-modified';"); err != nil {
		t.Fatalf("failed editing dash_edited: %v", err)
	}

	// Remove all three local files
	if err := os.Remove(filepath.Join(tmpDir, "keep-clean.dashboard.sql")); err != nil {
		t.Fatalf("failed removing file: %v", err)
	}
	if err := os.Remove(filepath.Join(tmpDir, "edited-then-removed.dashboard.sql")); err != nil {
		t.Fatalf("failed removing file: %v", err)
	}
	if err := os.Remove(filepath.Join(tmpDir, "user-origin-then-deployed.dashboard.sql")); err != nil {
		t.Fatalf("failed removing file: %v", err)
	}

	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("DeployOnStartup after local removals failed: %v", err)
	}

	got := appsByID(t, app, ctx)
	if _, exists := got["dash_clean"]; exists {
		t.Errorf("expected unedited removed dashboard dash_clean to be deleted")
	}
	if _, exists := got["dash_user_origin"]; exists {
		t.Errorf("expected dash_user_origin (last updated by startup deploy) to be deleted")
	}
	if got["dash_edited"].Content != "SELECT 'ui-modified';" {
		t.Errorf("expected UI-edited dashboard dash_edited to be preserved, got %+v", got["dash_edited"])
	}
	if got["ui_dash"].Content != "SELECT 'adhoc';" {
		t.Errorf("expected UI-created dashboard ui_dash to be preserved, got %+v", got["ui_dash"])
	}
}

func TestDeployOnStartup_NameCollisionAndSwap(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()
	app.NoEdit = false

	ctx := context.Background()
	userCtx := core.ContextWithActor(ctx, &core.Actor{Type: core.ActorUser, ID: "alice"})

	// User creates "sales" in UI with a different ID
	if _, err := core.CreateDashboard(app, userCtx, "sales", "SELECT 'ui-sales';", "/", false, "ui_sales"); err != nil {
		t.Fatalf("failed creating ui_sales: %v", err)
	}

	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "sales.dashboard.sql"), []byte("-- shaperid:dash_sales\n\nSELECT 'file-sales';"), 0o644); err != nil {
		t.Fatalf("failed writing sales file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "alpha.dashboard.sql"), []byte("-- shaperid:dash_a\n\nSELECT 'a';"), 0o644); err != nil {
		t.Fatalf("failed writing alpha file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "beta.dashboard.sql"), []byte("-- shaperid:dash_b\n\nSELECT 'b';"), 0o644); err != nil {
		t.Fatalf("failed writing beta file: %v", err)
	}

	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("DeployOnStartup with name collision failed: %v", err)
	}

	got := appsByID(t, app, ctx)
	if got["dash_sales"].Name != "sales" || got["dash_sales"].Content != "SELECT 'file-sales';" {
		t.Errorf("unexpected dash_sales: %+v", got["dash_sales"])
	}
	if got["ui_sales"].Name != "sales (conflict 1)" || got["ui_sales"].Content != "SELECT 'ui-sales';" {
		t.Errorf("expected ui_sales to be renamed to 'sales (conflict 1)', got %+v", got["ui_sales"])
	}

	// Re-run: ui_sales must NOT be deleted even though startup deploy renamed it
	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("second DeployOnStartup failed: %v", err)
	}
	got = appsByID(t, app, ctx)
	if _, exists := got["ui_sales"]; !exists {
		t.Fatalf("expected renamed ui_sales to still exist after restart")
	}

	// Now swap names of dash_a and dash_b in local files
	if err := os.Remove(filepath.Join(tmpDir, "alpha.dashboard.sql")); err != nil {
		t.Fatalf("remove failed: %v", err)
	}
	if err := os.Remove(filepath.Join(tmpDir, "beta.dashboard.sql")); err != nil {
		t.Fatalf("remove failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "beta.dashboard.sql"), []byte("-- shaperid:dash_a\n\nSELECT 'a-now-beta';"), 0o644); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "alpha.dashboard.sql"), []byte("-- shaperid:dash_b\n\nSELECT 'b-now-alpha';"), 0o644); err != nil {
		t.Fatalf("write failed: %v", err)
	}

	if err := DeployOnStartup(ctx, app, tmpDir); err != nil {
		t.Fatalf("DeployOnStartup with name swap failed: %v", err)
	}
	got = appsByID(t, app, ctx)
	if got["dash_a"].Name != "beta" || got["dash_b"].Name != "alpha" {
		t.Errorf("expected swapped names, got dash_a=%q dash_b=%q", got["dash_a"].Name, got["dash_b"].Name)
	}
}

func TestRunDeployCommand_NoEditFlagOnServer(t *testing.T) {
	t.Setenv(deployAPIKeyEnv, "shaper.test.test") //gitleaks:allow

	makeMockServer := func(t *testing.T, editEnabled bool) (*httptest.Server, *[]api.AppRequest) {
		t.Helper()
		var deployedOps []api.AppRequest
		updatedBy := "user:alice"
		remoteApps := []api.App{
			{
				ID:        "dash1",
				Name:      "sales",
				Path:      "/",
				Type:      "dashboard",
				Content:   "SELECT 'remote-v1';",
				UpdatedAt: time.Now(),
				UpdatedBy: &updatedBy,
			},
			{
				ID:        "dash_deleted",
				Name:      "old",
				Path:      "/",
				Type:      "dashboard",
				Content:   "SELECT 'old';",
				UpdatedAt: time.Now(),
				UpdatedBy: &updatedBy,
			},
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/system/config":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"loginRequired": false,
					"editEnabled":   editEnabled,
				})
			case "/api/apps":
				_ = json.NewEncoder(w).Encode(api.AppsResponse{
					Apps:     remoteApps,
					Page:     1,
					PageSize: 100,
				})
			case "/api/deploy":
				var req api.Request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				deployedOps = append(deployedOps, req.Apps...)
				_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
			default:
				http.NotFound(w, r)
			}
		}))
		return srv, &deployedOps
	}

	writeTestDir := func(t *testing.T, serverURL string) string {
		t.Helper()
		dir := t.TempDir()
		cfgBytes, _ := json.Marshal(map[string]string{
			"url":       serverURL,
			"directory": ".",
		})
		cfgPath := filepath.Join(dir, "shaper.json")
		if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
			t.Fatalf("failed writing shaper.json: %v", err)
		}
		// File without shapersync timestamp
		if err := os.WriteFile(filepath.Join(dir, "sales.dashboard.sql"), []byte("-- shaperid:dash1\n\nSELECT 'file-v2';"), 0o644); err != nil {
			t.Fatalf("failed writing sales.dashboard.sql: %v", err)
		}
		// New file
		if err := os.WriteFile(filepath.Join(dir, "new.dashboard.sql"), []byte("-- shaperid:dash2\n\nSELECT 'new';"), 0o644); err != nil {
			t.Fatalf("failed writing new.dashboard.sql: %v", err)
		}
		return cfgPath
	}

	t.Run("server with --no-edit always overwrites and deletes", func(t *testing.T) {
		srv, deployedOps := makeMockServer(t, false)
		defer srv.Close()

		cfgPath := writeTestDir(t, srv.URL)
		if err := RunDeployCommand(context.Background(), cfgPath, "", "", false); err != nil {
			t.Fatalf("RunDeployCommand failed against --no-edit server: %v", err)
		}

		if len(*deployedOps) != 3 {
			t.Fatalf("expected 3 ops (delete, update, create), got %d: %+v", len(*deployedOps), *deployedOps)
		}
		opsByID := make(map[string]api.AppRequest)
		for _, op := range *deployedOps {
			opsByID[*op.Data.ID] = op
		}
		if opsByID["dash_deleted"].Operation != "delete" {
			t.Errorf("expected delete for dash_deleted, got %+v", opsByID["dash_deleted"])
		}
		if opsByID["dash1"].Operation != "update" || *opsByID["dash1"].Data.Content != "SELECT 'file-v2';" {
			t.Errorf("expected update for dash1, got %+v", opsByID["dash1"])
		}
		if opsByID["dash2"].Operation != "create" {
			t.Errorf("expected create for dash2, got %+v", opsByID["dash2"])
		}

		// Verify deploy did not modify local files (e.g. did not add shapersync timestamps)
		dir := filepath.Dir(cfgPath)
		salesBytes, err := os.ReadFile(filepath.Join(dir, "sales.dashboard.sql"))
		if err != nil {
			t.Fatalf("failed reading sales.dashboard.sql: %v", err)
		}
		if string(salesBytes) != "-- shaperid:dash1\n\nSELECT 'file-v2';" {
			t.Errorf("expected sales.dashboard.sql to remain unmodified after deploy, got %q", string(salesBytes))
		}
		newBytes, err := os.ReadFile(filepath.Join(dir, "new.dashboard.sql"))
		if err != nil {
			t.Fatalf("failed reading new.dashboard.sql: %v", err)
		}
		if string(newBytes) != "-- shaperid:dash2\n\nSELECT 'new';" {
			t.Errorf("expected new.dashboard.sql to remain unmodified after deploy, got %q", string(newBytes))
		}
	})

	t.Run("server with editing enabled still enforces freshness check", func(t *testing.T) {
		srv, deployedOps := makeMockServer(t, true)
		defer srv.Close()

		cfgPath := writeTestDir(t, srv.URL)
		err := RunDeployCommand(context.Background(), cfgPath, "", "", false)
		if err == nil {
			t.Fatalf("expected freshness error when editing is enabled")
		}
		if !strings.Contains(err.Error(), "run `shaper pull` first") {
			t.Errorf("expected pull hint in error, got: %v", err)
		}
		if len(*deployedOps) != 0 {
			t.Errorf("expected no deploy ops sent on freshness failure, got %d", len(*deployedOps))
		}
	})
}

func TestDeployOnStartup_WaitsForNATSStateReplayIntoFreshSQLite(t *testing.T) {
	baseDir := t.TempDir()
	natsDir := filepath.Join(baseDir, "nats")
	streamSuffix := filepath.Base(baseDir)

	ctx := context.Background()
	userCtx := core.ContextWithActor(ctx, &core.Actor{Type: core.ActorUser, ID: "alice"})

	// Phase 1: populate NATS state with many events, an admin user, a startup-deployed
	// dashboard that will be removed, and a dashboard edited in the UI.
	app1, cleanup1 := setupTestAppWithPaths(t, filepath.Join(baseDir, "sqlite1.db"), natsDir, streamSuffix)

	if _, err := core.CreateAdminUser(app1, ctx, "admin@example.com", "super-secret-pass", "Admin"); err != nil {
		cleanup1()
		t.Fatalf("failed creating admin user: %v", err)
	}

	deployDir := t.TempDir()
	salesFile := filepath.Join(deployDir, "sales.dashboard.sql")
	removedFile := filepath.Join(deployDir, "removed.dashboard.sql")
	if err := os.WriteFile(salesFile, []byte("-- shaperid:dash_sales\n\nSELECT 'file-v1';"), 0o644); err != nil {
		cleanup1()
		t.Fatalf("failed writing sales file: %v", err)
	}
	if err := os.WriteFile(removedFile, []byte("-- shaperid:dash_removed\n\nSELECT 'to-be-removed';"), 0o644); err != nil {
		cleanup1()
		t.Fatalf("failed writing removed file: %v", err)
	}
	if err := DeployOnStartup(ctx, app1, deployDir); err != nil {
		cleanup1()
		t.Fatalf("initial DeployOnStartup failed: %v", err)
	}

	// Create many extra UI dashboards in NATS so replay is non-trivial
	const extraDashboards = 50
	for i := 0; i < extraDashboards; i++ {
		id := fmt.Sprintf("ui_extra_%02d", i)
		name := fmt.Sprintf("extra-%02d", i)
		if _, err := core.CreateDashboard(app1, userCtx, name, fmt.Sprintf("SELECT %d;", i), "/", false, id); err != nil {
			cleanup1()
			t.Fatalf("failed creating extra dashboard %d: %v", i, err)
		}
	}
	// Edit dash_sales in UI so the next startup deploy must detect a conflict
	if err := core.SaveDashboardQuery(app1, userCtx, "dash_sales", "SELECT 'nats-ui-edit';"); err != nil {
		cleanup1()
		t.Fatalf("failed editing dash_sales in UI: %v", err)
	}

	// Shut down first instance; SQLite #1 will not be reused.
	cleanup1()

	// Update local files before starting with a fresh SQLite DB
	if err := os.WriteFile(salesFile, []byte("-- shaperid:dash_sales\n\nSELECT 'file-v2';"), 0o644); err != nil {
		t.Fatalf("failed updating sales file: %v", err)
	}
	if err := os.Remove(removedFile); err != nil {
		t.Fatalf("failed removing removedFile: %v", err)
	}

	// Phase 2: start a second instance with a brand-new SQLite DB and the existing NATS state.
	app2, cleanup2 := setupTestAppWithPaths(t, filepath.Join(baseDir, "sqlite2.db"), natsDir, streamSuffix)
	defer cleanup2()

	// Immediately after app2.Init returns, SQLite must already contain all replayed NATS state.
	if !app2.LoginRequired {
		t.Errorf("expected LoginRequired=true immediately after replaying user from NATS")
	}
	replayed := appsByID(t, app2, ctx)
	expectedPreDeploy := extraDashboards + 2 // dash_sales + dash_removed + extras
	if len(replayed) != expectedPreDeploy {
		t.Fatalf("expected %d replayed apps in fresh SQLite immediately after Init, got %d", expectedPreDeploy, len(replayed))
	}
	if replayed["dash_sales"].Content != "SELECT 'nats-ui-edit';" {
		t.Fatalf("expected replayed dash_sales to have UI edit, got %q", replayed["dash_sales"].Content)
	}

	// Immediately run DeployOnStartup: must detect conflict on dash_sales, delete dash_removed,
	// and preserve all UI-created dashboards without failing on duplicate IDs/names.
	if err := DeployOnStartup(ctx, app2, deployDir); err != nil {
		t.Fatalf("DeployOnStartup after NATS replay failed: %v", err)
	}

	after := appsByID(t, app2, ctx)
	if after["dash_sales"].Content != "SELECT 'file-v2';" {
		t.Errorf("expected dash_sales overwritten with file-v2, got %q", after["dash_sales"].Content)
	}
	conflict, ok := after["dash_sales-conflict-1"]
	if !ok {
		t.Fatalf("expected conflict backup dash_sales-conflict-1 from replayed UI edit")
	}
	if conflict.Content != "SELECT 'nats-ui-edit';" || conflict.Name != "sales (conflict 1)" {
		t.Errorf("unexpected conflict backup: %+v", conflict)
	}
	if _, exists := after["dash_removed"]; exists {
		t.Errorf("expected replayed dash_removed to be deleted after local removal")
	}
	if len(after) != extraDashboards+2 { // dash_sales + dash_sales-conflict-1 + extras
		t.Errorf("expected %d apps after deploy, got %d", extraDashboards+2, len(after))
	}
}

func TestStripAppMetadataAndAppsDifferCRLF(t *testing.T) {
	localCRLF := "-- shaperid:dash1\r\n-- shapersync:2026-01-01T00:00:00Z\r\n\r\nSELECT 1;\r\nSELECT 2;\r\n"
	stripped := stripAppMetadata(localCRLF)
	want := "SELECT 1;\nSELECT 2;\n"
	if stripped != want {
		t.Fatalf("stripAppMetadata(CRLF) = %q, want %q", stripped, want)
	}

	localApp := LocalApp{
		ID:      "dash1",
		Name:    "Sales",
		Type:    "dashboard",
		Path:    "/",
		Content: localCRLF,
	}
	remoteApp := api.App{
		ID:      "dash1",
		Name:    "Sales",
		Type:    "dashboard",
		Path:    "/",
		Content: "SELECT 1;\nSELECT 2;\n",
	}
	if appsDiffer(localApp, remoteApp) {
		t.Fatal("expected CRLF local content and LF remote content not to differ")
	}
}
