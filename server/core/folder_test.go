// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func newTestFolderApp(t *testing.T) *App {
	t.Helper()
	db, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, InitSQLite(db))
	return &App{
		Sqlite: db,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestFolderSelfMoveAndCycleProtection(t *testing.T) {
	app := newTestFolderApp(t)
	ctx := ContextWithActor(context.Background(), &Actor{Type: ActorUser, ID: "u1"})
	now := time.Now().UTC()

	// Create root folder f1 and child folder f2 inside f1
	_, err := app.Sqlite.Exec(`INSERT INTO folders (id, parent_folder_id, name, created_at, updated_at) VALUES ('f1', NULL, 'Alpha', ?, ?)`, now, now)
	require.NoError(t, err)
	_, err = app.Sqlite.Exec(`INSERT INTO folders (id, parent_folder_id, name, created_at, updated_at) VALUES ('f2', 'f1', 'Beta', ?, ?)`, now, now)
	require.NoError(t, err)

	// 1. MoveItems must reject moving a folder into itself
	err = MoveItems(app, ctx, MoveItemsRequest{Folders: []string{"f1"}, Path: "/Alpha/"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot move folder into its own subtree")

	// 2. MoveItems must reject moving a folder into its descendant
	err = MoveItems(app, ctx, MoveItemsRequest{Folders: []string{"f1"}, Path: "/Alpha/Beta/"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot move folder into its own subtree")

	// 3. HandleMoveItems must reject self-move and return true (ACK) so consumer never wedges
	f1 := "f1"
	payload, err := json.Marshal(MoveItemsPayload{
		Folders:    []string{"f1"},
		ToFolderID: &f1,
		Timestamp:  now,
		MovedBy:    "user:u1",
	})
	require.NoError(t, err)
	assert.True(t, HandleMoveItems(app, payload))

	var parent *string
	require.NoError(t, app.Sqlite.Get(&parent, `SELECT parent_folder_id FROM folders WHERE id = 'f1'`))
	assert.Nil(t, parent, "self-move must not modify parent_folder_id")

	// 4. HandleMoveItems must also reject descendant move and return true
	f2 := "f2"
	payloadDesc, err := json.Marshal(MoveItemsPayload{
		Folders:    []string{"f1"},
		ToFolderID: &f2,
		Timestamp:  now,
		MovedBy:    "user:u1",
	})
	require.NoError(t, err)
	assert.True(t, HandleMoveItems(app, payloadDesc))
	require.NoError(t, app.Sqlite.Get(&parent, `SELECT parent_folder_id FROM folders WHERE id = 'f1'`))
	assert.Nil(t, parent)
}

func TestFolderCyclePathResolutionAndDelete(t *testing.T) {
	app := newTestFolderApp(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// Manually inject a corrupt self-referencing folder and a dashboard inside it
	_, err := app.Sqlite.Exec(`INSERT INTO folders (id, parent_folder_id, name, created_at, updated_at) VALUES ('f-cyc', 'f-cyc', 'Loop', ?, ?)`, now, now)
	require.NoError(t, err)
	_, err = app.Sqlite.Exec(`INSERT INTO apps (id, folder_id, name, content, created_at, updated_at, type, visibility) VALUES ('d1', 'f-cyc', 'Dash', 'SELECT 1', ?, ?, 'dashboard', 'public')`, now, now)
	require.NoError(t, err)

	// 1. ResolveFolderIDToPath must detect the cycle and return an error promptly
	fCyc := "f-cyc"
	_, err = ResolveFolderIDToPath(app, ctx, &fCyc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "circular folder reference")

	// 2. GetDashboardInfo must fall back to "/" instead of hanging
	info, err := GetDashboardInfo(app, ctx, "d1")
	require.NoError(t, err)
	assert.Equal(t, "/", info.Path)

	// 3. GetDashboardShareInfo succeeds without touching folder resolution
	shareInfo, err := GetDashboardShareInfo(app, ctx, "d1")
	require.NoError(t, err)
	require.NotNil(t, shareInfo.Visibility)
	assert.Equal(t, "public", *shareInfo.Visibility)

	// 4. HandleDeleteFolder must terminate promptly on a cyclic folder and delete both app and folder
	delPayload, err := json.Marshal(DeleteFolderPayload{
		ID:        "f-cyc",
		Timestamp: now,
		DeletedBy: "user:u1",
	})
	require.NoError(t, err)
	assert.True(t, HandleDeleteFolder(app, delPayload))

	var folderCount, appCount int
	require.NoError(t, app.Sqlite.Get(&folderCount, `SELECT COUNT(*) FROM folders WHERE id = 'f-cyc'`))
	require.NoError(t, app.Sqlite.Get(&appCount, `SELECT COUNT(*) FROM apps WHERE id = 'd1'`))
	assert.Equal(t, 0, folderCount)
	assert.Equal(t, 0, appCount)
}

func TestFolderMigrationRepairsCyclesAndDuplicates(t *testing.T) {
	db, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()

	// Create legacy folders & apps tables without unique index
	_, err = db.Exec(`
		CREATE TABLE folders (
			id TEXT PRIMARY KEY,
			parent_folder_id TEXT,
			name TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			created_by TEXT,
			updated_by TEXT
		);
		CREATE TABLE apps (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			content TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			created_by TEXT,
			updated_by TEXT,
			visibility TEXT,
			type TEXT NOT NULL,
			password_hash TEXT,
			share_updated_at DATETIME,
			folder_id TEXT
		);
	`)
	require.NoError(t, err)
	now := time.Now().UTC()

	// Insert duplicate root folders + a self-cycle folder + a 2-node cycle
	_, err = db.Exec(`INSERT INTO folders (id, parent_folder_id, name, created_at, updated_at) VALUES
		('f-keep', NULL, 'Reports', ?, ?),
		('f-dup',  NULL, 'Reports', ?, ?),
		('f-self', 'f-self', 'SelfLoop', ?, ?),
		('f-a',    'f-b', 'CycleA', ?, ?),
		('f-b',    'f-a', 'CycleB', ?, ?)
	`, now, now, now, now, now, now, now, now, now, now)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO apps (id, folder_id, name, content, created_at, updated_at, type) VALUES ('a1', 'f-dup', 'Dash', 'SELECT 1', ?, ?, 'dashboard')`, now, now)
	require.NoError(t, err)

	require.NoError(t, InitSQLite(db))

	// Duplicate folder should be merged into f-keep and app a1 reparented to f-keep
	var reportsCount int
	require.NoError(t, db.Get(&reportsCount, `SELECT COUNT(*) FROM folders WHERE parent_folder_id IS NULL AND name = 'Reports'`))
	assert.Equal(t, 1, reportsCount)

	var appFolder string
	require.NoError(t, db.Get(&appFolder, `SELECT folder_id FROM apps WHERE id = 'a1'`))
	assert.Equal(t, "f-keep", appFolder)

	// Cycles should be broken so ResolveFolderIDToPath succeeds for every folder
	app := &App{Sqlite: db, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var ids []string
	require.NoError(t, db.Select(&ids, `SELECT id FROM folders`))
	for _, id := range ids {
		idCopy := id
		p, err := ResolveFolderIDToPath(app, context.Background(), &idCopy)
		require.NoError(t, err, "folder %s should resolve cleanly after migration", id)
		assert.NotEmpty(t, p)
	}
}

func TestFolderUniquenessConstraintInStateHandlers(t *testing.T) {
	app := newTestFolderApp(t)
	now := time.Now().UTC()

	// Create two folders concurrently with the same name at root via HandleCreateFolder
	p1, err := json.Marshal(CreateFolderPayload{ID: "f1", ParentFolderID: nil, Name: "Dup", Timestamp: now, CreatedBy: "user:u1"})
	require.NoError(t, err)
	p2, err := json.Marshal(CreateFolderPayload{ID: "f2", ParentFolderID: nil, Name: "Dup", Timestamp: now, CreatedBy: "user:u1"})
	require.NoError(t, err)

	assert.True(t, HandleCreateFolder(app, p1))
	assert.True(t, HandleCreateFolder(app, p2))

	var ids []string
	require.NoError(t, app.Sqlite.Select(&ids, `SELECT id FROM folders WHERE parent_folder_id IS NULL AND name = 'Dup'`))
	assert.Equal(t, []string{"f1"}, ids, "only the first folder should be inserted")

	// Also test duplicate inside a parent folder
	parentID := "f1"
	c1, _ := json.Marshal(CreateFolderPayload{ID: "c1", ParentFolderID: &parentID, Name: "Sub", Timestamp: now, CreatedBy: "user:u1"})
	c2, _ := json.Marshal(CreateFolderPayload{ID: "c2", ParentFolderID: &parentID, Name: "Sub", Timestamp: now, CreatedBy: "user:u1"})
	assert.True(t, HandleCreateFolder(app, c1))
	assert.True(t, HandleCreateFolder(app, c2))

	var childIDs []string
	require.NoError(t, app.Sqlite.Select(&childIDs, `SELECT id FROM folders WHERE parent_folder_id = 'f1' AND name = 'Sub'`))
	assert.Equal(t, []string{"c1"}, childIDs)

	// Rename collision should be ignored cleanly (returns true, does not change name)
	other, _ := json.Marshal(CreateFolderPayload{ID: "f3", ParentFolderID: nil, Name: "Other", Timestamp: now, CreatedBy: "user:u1"})
	assert.True(t, HandleCreateFolder(app, other))

	ren, _ := json.Marshal(RenameFolderPayload{ID: "f3", Name: "Dup", Timestamp: now, RenamedBy: "user:u1"})
	assert.True(t, HandleRenameFolder(app, ren))
	var f3Name string
	require.NoError(t, app.Sqlite.Get(&f3Name, `SELECT name FROM folders WHERE id = 'f3'`))
	assert.Equal(t, "Other", f3Name)

	// Move collision should be ignored cleanly (returns true, does not move)
	sub2, _ := json.Marshal(CreateFolderPayload{ID: "c3", ParentFolderID: nil, Name: "Sub", Timestamp: now, CreatedBy: "user:u1"})
	assert.True(t, HandleCreateFolder(app, sub2))
	mv, _ := json.Marshal(MoveItemsPayload{Folders: []string{"c3"}, ToFolderID: &parentID, Timestamp: now, MovedBy: "user:u1"})
	assert.True(t, HandleMoveItems(app, mv))
	var c3Parent *string
	require.NoError(t, app.Sqlite.Get(&c3Parent, `SELECT parent_folder_id FROM folders WHERE id = 'c3'`))
	assert.Nil(t, c3Parent)

	// Move to a concurrently deleted destination folder must ACK (return true) without wedging NATS
	missingDest := "deleted-folder-id"
	mvMissing, _ := json.Marshal(MoveItemsPayload{Folders: []string{"c3"}, ToFolderID: &missingDest, Timestamp: now, MovedBy: "user:u1"})
	assert.True(t, HandleMoveItems(app, mvMissing))
	require.NoError(t, app.Sqlite.Get(&c3Parent, `SELECT parent_folder_id FROM folders WHERE id = 'c3'`))
	assert.Nil(t, c3Parent)
}
