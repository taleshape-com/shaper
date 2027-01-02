// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"errors"
	"shaper/server/api"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"
)

func setupListAppsTestApp(t *testing.T) *App {
	t.Helper()

	db, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	t.Cleanup(func() {
		db.Close()
	})

	schema := []string{
		`CREATE TABLE folders (
			id TEXT PRIMARY KEY,
			parent_folder_id TEXT,
			name TEXT NOT NULL,
			created_at TIMESTAMP NOT NULL,
			updated_at TIMESTAMP NOT NULL,
			created_by TEXT,
			updated_by TEXT
		);`,
		`CREATE TABLE apps (
			id TEXT PRIMARY KEY,
			folder_id TEXT,
			name TEXT NOT NULL,
			content TEXT NOT NULL,
			created_at TIMESTAMP NOT NULL,
			updated_at TIMESTAMP NOT NULL,
			created_by TEXT,
			updated_by TEXT,
			visibility TEXT,
			share_updated_at DATETIME,
			type TEXT NOT NULL
		);`,
		`CREATE TABLE task_runs (
			task_id TEXT PRIMARY KEY,
			last_run_at TIMESTAMP,
			last_run_success BOOLEAN,
			last_run_duration INTEGER,
			next_run_at TIMESTAMP,
			next_run_type TEXT NOT NULL DEFAULT 'single'
		);`,
	}

	for _, stmt := range schema {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("failed to exec schema: %v", err)
		}
	}

	now := time.Now().UTC()

	if _, err := db.Exec(`INSERT INTO folders (id, parent_folder_id, name, created_at, updated_at) VALUES
		('folderA', NULL, 'FolderA', ?, ?),
		('folderB', 'folderA', 'FolderB', ?, ?)`, now, now, now, now); err != nil {
		t.Fatalf("failed to seed folders: %v", err)
	}

	appInserts := []struct {
		id       string
		folderID *string
		name     string
	}{
		{id: "dash-root", folderID: nil, name: "Root Dashboard"},
		{id: "dash-a", folderID: ptr("folderA"), name: "Folder A Dashboard"},
		{id: "dash-b", folderID: ptr("folderB"), name: "Folder B Dashboard"},
	}

	for _, app := range appInserts {
		if _, err := db.Exec(`INSERT INTO apps (id, folder_id, name, content, created_at, updated_at, type)
			VALUES (?, ?, ?, '', ?, ?, 'dashboard')`,
			app.id, app.folderID, app.name, now, now); err != nil {
			t.Fatalf("failed to seed apps: %v", err)
		}
	}

	return &App{
		Sqlite: db,
	}
}

func ptr[T any](v T) *T {
	return &v
}

func dashboardsOnly(items []api.App) []api.App {
	var dashboards []api.App
	for _, item := range items {
		if item.Type != "_folder" {
			dashboards = append(dashboards, item)
		}
	}
	return dashboards
}

func TestListAppsRecursiveIncludesSubfolders(t *testing.T) {
	app := setupListAppsTestApp(t)
	ctx := context.Background()

	resp, err := ListApps(app, ctx, ListAppsOptions{
		Path:  "/",
		Sort:  "name",
		Order: "asc",
	})
	if err != nil {
		t.Fatalf("ListApps non-recursive: %v", err)
	}

	dashboards := dashboardsOnly(resp.Apps)
	if len(dashboards) != 1 {
		t.Fatalf("expected 1 root dashboard, got %d", len(dashboards))
	}
	if dashboards[0].ID != "dash-root" {
		t.Fatalf("expected dash-root, got %s", dashboards[0].ID)
	}

	respRecursive, err := ListApps(app, ctx, ListAppsOptions{
		Path:              "/",
		IncludeSubfolders: true,
		Sort:              "name",
		Order:             "asc",
	})
	if err != nil {
		t.Fatalf("ListApps recursive: %v", err)
	}

	dashboards = dashboardsOnly(respRecursive.Apps)
	if len(dashboards) != 3 {
		t.Fatalf("expected 3 dashboards with recursion, got %d", len(dashboards))
	}

	found := map[string]bool{}
	for _, d := range dashboards {
		found[d.ID] = true
	}
	for _, id := range []string{"dash-root", "dash-a", "dash-b"} {
		if !found[id] {
			t.Fatalf("missing dashboard %s in recursive results", id)
		}
	}
}

func TestListAppsPagination(t *testing.T) {
	app := setupListAppsTestApp(t)
	ctx := context.Background()

	resp, err := ListApps(app, ctx, ListAppsOptions{
		Path:              "/",
		IncludeSubfolders: true,
		Sort:              "name",
		Order:             "asc",
		Limit:             2,
		Offset:            3,
	})
	if err != nil {
		t.Fatalf("ListApps paginated: %v", err)
	}

	dashboards := dashboardsOnly(resp.Apps)
	if len(dashboards) != 2 {
		t.Fatalf("expected 2 dashboards from pagination, got %d", len(dashboards))
	}

	if dashboards[0].Name != "Folder B Dashboard" || dashboards[1].Name != "Root Dashboard" {
		t.Fatalf("unexpected pagination order: %+v", dashboards)
	}
}

func TestListAppsQueryFilter(t *testing.T) {
	app := setupListAppsTestApp(t)
	ctx := context.Background()

	resp, err := ListApps(app, ctx, ListAppsOptions{
		Path:              "/",
		IncludeSubfolders: true,
		Query:             "folder a",
		Sort:              "name",
		Order:             "asc",
	})
	if err != nil {
		t.Fatalf("ListApps with query: %v", err)
	}

	dashboards := dashboardsOnly(resp.Apps)
	if len(dashboards) != 1 {
		t.Fatalf("expected 1 dashboard matching 'folder a', got %d", len(dashboards))
	}
	if dashboards[0].ID != "dash-a" {
		t.Fatalf("expected dash-a, got %s", dashboards[0].ID)
	}
	if dashboards[0].Name != "Folder A Dashboard" {
		t.Fatalf("expected 'Folder A Dashboard', got %s", dashboards[0].Name)
	}

	respPartial, err := ListApps(app, ctx, ListAppsOptions{
		Path:              "/",
		IncludeSubfolders: true,
		Query:             "root",
		Sort:              "name",
		Order:             "asc",
	})
	if err != nil {
		t.Fatalf("ListApps with partial query: %v", err)
	}

	dashboards = dashboardsOnly(respPartial.Apps)
	if len(dashboards) != 1 {
		t.Fatalf("expected 1 dashboard matching 'root', got %d", len(dashboards))
	}
	if dashboards[0].ID != "dash-root" {
		t.Fatalf("expected dash-root, got %s", dashboards[0].ID)
	}

	respAll, err := ListApps(app, ctx, ListAppsOptions{
		Path:              "/",
		IncludeSubfolders: true,
		Query:             "dashboard",
		Sort:              "name",
		Order:             "asc",
	})
	if err != nil {
		t.Fatalf("ListApps with common query: %v", err)
	}

	dashboards = dashboardsOnly(respAll.Apps)
	if len(dashboards) != 3 {
		t.Fatalf("expected 3 dashboards matching 'dashboard', got %d", len(dashboards))
	}

	respNone, err := ListApps(app, ctx, ListAppsOptions{
		Path:              "/",
		IncludeSubfolders: true,
		Query:             "nonexistent",
		Sort:              "name",
		Order:             "asc",
	})
	if err != nil {
		t.Fatalf("ListApps with no-match query: %v", err)
	}

	dashboards = dashboardsOnly(respNone.Apps)
	if len(dashboards) != 0 {
		t.Fatalf("expected 0 dashboards matching 'nonexistent', got %d", len(dashboards))
	}

	// Verify tasks are filtered out in search query when NoTasks is true
	now := time.Now().UTC()
	if _, err := app.Sqlite.Exec(`INSERT INTO apps (id, folder_id, name, content, created_at, updated_at, type)
		VALUES ('task-root', NULL, 'Root Task', 'SELECT 1', ?, ?, 'task')`, now, now); err != nil {
		t.Fatalf("failed to seed task: %v", err)
	}
	app.NoTasks = true
	respNoTasks, err := ListApps(app, ctx, ListAppsOptions{
		Path:              "/",
		IncludeSubfolders: true,
		Query:             "root",
		Sort:              "name",
		Order:             "asc",
	})
	if err != nil {
		t.Fatalf("ListApps with NoTasks and query: %v", err)
	}
	for _, a := range respNoTasks.Apps {
		if a.Type == "task" {
			t.Fatalf("expected task to be filtered out when NoTasks is true, got %+v", a)
		}
	}
}

func TestListAppsInputBoundsAndNoWildcardInjection(t *testing.T) {
	app := setupListAppsTestApp(t)
	ctx := context.Background()

	// Oversized query and path must be rejected cleanly
	_, err := ListApps(app, ctx, ListAppsOptions{Query: strings.Repeat("a", MaxSearchQueryLength+1)})
	if !errors.Is(err, ErrInvalidListAppsInput) {
		t.Fatalf("expected ErrInvalidListAppsInput for oversized query, got: %v", err)
	}
	_, err = ListApps(app, ctx, ListAppsOptions{Path: "/" + strings.Repeat("a", MaxFolderPathLength), IncludeSubfolders: true})
	if !errors.Is(err, ErrInvalidListAppsInput) {
		t.Fatalf("expected ErrInvalidListAppsInput for oversized path, got: %v", err)
	}

	// Wildcard characters in path must NOT match unrelated folders (no LIKE wildcard expansion)
	respWildcardPath, err := ListApps(app, ctx, ListAppsOptions{
		Path:              "%",
		IncludeSubfolders: true,
	})
	if err != nil {
		t.Fatalf("ListApps wildcard path: %v", err)
	}
	if len(respWildcardPath.Apps) != 0 {
		t.Fatalf("expected 0 results for wildcard path '%%', got %d", len(respWildcardPath.Apps))
	}

	// Wildcard characters in query must be matched literally, not as LIKE wildcards
	respWildcardQuery, err := ListApps(app, ctx, ListAppsOptions{
		Query: "%",
	})
	if err != nil {
		t.Fatalf("ListApps wildcard query: %v", err)
	}
	if len(respWildcardQuery.Apps) != 0 {
		t.Fatalf("expected 0 results for literal '%%' query, got %d", len(respWildcardQuery.Apps))
	}

	// Recursive prefix path filter still includes exact path and subfolders
	respPrefix, err := ListApps(app, ctx, ListAppsOptions{
		Path:              "/FolderA/",
		IncludeSubfolders: true,
	})
	if err != nil {
		t.Fatalf("ListApps recursive prefix: %v", err)
	}
	dashes := dashboardsOnly(respPrefix.Apps)
	if len(dashes) != 2 {
		t.Fatalf("expected 2 dashboards under /FolderA/, got %d", len(dashes))
	}

	// Object name length limits enforced on dashboard, folder, and task creation/rename
	ctxActor := ContextWithActor(ctx, &Actor{Type: ActorUser, ID: "u1"})
	longName := strings.Repeat("a", MaxObjectNameLength+1)
	if _, err := CreateDashboard(app, ctxActor, longName, "SELECT 1", "/", false, ""); err == nil {
		t.Fatalf("expected error for oversized dashboard name")
	}
	if err := SaveDashboardName(app, ctxActor, "dash-root", longName); err == nil {
		t.Fatalf("expected error for oversized dashboard rename")
	}
	if _, err := CreateFolder(app, ctxActor, CreateFolderRequest{Name: longName, Path: "/"}); err == nil {
		t.Fatalf("expected error for oversized folder name")
	}
	if err := RenameFolder(app, ctxActor, "folderA", RenameFolderRequest{Name: longName}); err == nil {
		t.Fatalf("expected error for oversized folder rename")
	}
	app.NoTasks = false
	if _, err := CreateTask(app, ctxActor, longName, "SELECT 1", "/", ""); err == nil {
		t.Fatalf("expected error for oversized task name")
	}
	if err := SaveTaskName(app, ctxActor, "task-root", longName); err == nil {
		t.Fatalf("expected error for oversized task rename")
	}
}
