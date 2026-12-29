// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/nrednav/cuid2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func newTestPostgresApp(t *testing.T, connStr, schema, nodeID string, initSQL string) *App {
	t.Helper()
	ctx := context.Background()

	pgDB, pgConnCfg, err := OpenPostgres(ctx, connStr, schema)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pgDB.Close() })
	require.NoError(t, InitStateDB(pgDB))

	connector, err := duckdb.NewConnector(":memory:", nil)
	require.NoError(t, err)
	duckSQL := sql.OpenDB(connector)
	duckSQL.SetMaxIdleConns(0)
	t.Cleanup(func() { _ = duckSQL.Close() })
	ddb := sqlx.NewDb(duckSQL, "duckdb")
	dbName, err := initDuckDB(ddb)
	require.NoError(t, err)
	if initSQL != "" {
		_, err = ddb.Exec(initSQL)
		require.NoError(t, err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := &App{
		Name:              "test",
		NodeID:            nodeID,
		StateBackend:      StateBackendPostgres,
		PostgresSchema:    schema,
		Sqlite:            pgDB,
		DuckDB:            ddb,
		DuckDBDSN:         ":memory:",
		InternalDBName:    dbName,
		Logger:            logger,
		JWTExp:            15 * time.Minute,
		SessionExp:        24 * time.Hour,
		InviteExp:         7 * 24 * time.Hour,
		TmpDashboardsTTL:  time.Hour,
		DownloadsTTL:      10 * time.Minute,
		AuditLogRetention: DefaultAuditLogRetention,
		TaskTimers:        make(map[string]*time.Timer),
	}
	app.SetPostgresConnConfig(pgConnCfg)
	require.NoError(t, app.InitDirect())
	t.Cleanup(func() { app.Close() })
	return app
}

func TestPostgresBackendIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Postgres integration test in short mode")
	}

	connStr, pgCleanup := setupPostgresContainer(t)
	defer pgCleanup()
	ctx := context.Background()

	// Create a conflicting "users" table in public schema to verify schema isolation
	rawPG, err := sql.Open("pgx", connStr)
	require.NoError(t, err)
	defer rawPG.Close()
	_, err = rawPG.Exec(`CREATE TABLE public.users (id INT PRIMARY KEY, username TEXT)`)
	require.NoError(t, err)

	t.Run("multi-node CRUD, setup race, LoginRequired sync, JWT reset, task lease & init task propagation", func(t *testing.T) {
		nodeA := newTestPostgresApp(t, connStr, "shaper", "node-a", "")
		nodeB := newTestPostgresApp(t, connStr, "shaper", "node-b", "")

		// Concurrent initial admin setup across 2 nodes: exactly one succeeds
		var wg sync.WaitGroup
		results := make(chan error, 2)
		for _, pair := range []struct {
			app   *App
			email string
		}{
			{nodeA, "admin-a@example.com"},
			{nodeB, "admin-b@example.com"},
		} {
			wg.Add(1)
			go func(a *App, email string) {
				defer wg.Done()
				_, err := CreateAdminUser(a, ctx, email, "strong-pass-123", "Admin")
				results <- err
			}(pair.app, pair.email)
		}
		wg.Wait()
		close(results)

		successCount := 0
		alreadyCompletedCount := 0
		for err := range results {
			if err == nil {
				successCount++
			} else if err == ErrUserSetupCompleted {
				alreadyCompletedCount++
			} else {
				t.Fatalf("unexpected error: %v", err)
			}
		}
		assert.Equal(t, 1, successCount)
		assert.Equal(t, 1, alreadyCompletedCount)

		// Both nodes must now enforce LoginRequired
		assert.True(t, nodeA.SyncLoginRequired(ctx))
		assert.True(t, nodeB.SyncLoginRequired(ctx))
		assert.NotEmpty(t, nodeA.GetJWTSecret())
		assert.Equal(t, nodeA.GetJWTSecret(), nodeB.GetJWTSecret())

		// Dynamic JWT secret reset on Node A propagates to Node B
		oldSecret := string(nodeA.GetJWTSecret())
		newSecret, err := ResetJWTSecret(nodeA, ctx)
		require.NoError(t, err)
		assert.NotEqual(t, oldSecret, string(newSecret))
		require.Eventually(t, func() bool {
			return string(nodeB.GetJWTSecret()) == string(newSecret)
		}, 5*time.Second, 50*time.Millisecond)

		actorCtx := ContextWithActor(ctx, &Actor{Type: ActorUser, ID: "admin"})

		// Folders & ListApps OFFSET pagination on Postgres
		f1, err := CreateFolder(nodeA, actorCtx, CreateFolderRequest{Name: "Ops", Path: "/"})
		require.NoError(t, err)
		_, err = CreateDashboard(nodeA, actorCtx, "Overview", "SELECT 1 AS n", "/Ops", false, "")
		require.NoError(t, err)
		appsPage, err := ListApps(nodeB, actorCtx, ListAppsOptions{IncludeSubfolders: true, Offset: 1})
		require.NoError(t, err)
		assert.Len(t, appsPage.Apps, 1) // 2 items total (folder + dashboard), offset 1 -> 1 item
		_ = f1

		// Live-edited init task on Node A propagates to Node B's shared :memory: DuckDB
		initTaskID, err := CreateTask(nodeA, actorCtx, "shared-view", "SELECT 'init'::SCHEDULE; CREATE OR REPLACE VIEW live_v AS SELECT 777 AS num;", "/", "")
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			var num int
			err := nodeB.DuckDB.Get(&num, `SELECT num FROM live_v`)
			return err == nil && num == 777
		}, 5*time.Second, 100*time.Millisecond)

		// Update init task on Node A -> Node B picks up new view definition
		require.NoError(t, SaveTaskContent(nodeA, actorCtx, initTaskID, "SELECT 'init'::SCHEDULE; CREATE OR REPLACE VIEW live_v AS SELECT 888 AS num;"))
		require.Eventually(t, func() bool {
			var num int
			err := nodeB.DuckDB.Get(&num, `SELECT num FROM live_v`)
			return err == nil && num == 888
		}, 5*time.Second, 100*time.Millisecond)

		// Single-node task lease contention: insert a due task and have both nodes try to claim simultaneously
		_, err = nodeA.Sqlite.ExecContext(ctx,
			`INSERT INTO task_runs (task_id, next_run_at, next_run_type) VALUES ('claim-test-task', $1, 'single')`,
			time.Now().UTC().Add(-time.Minute),
		)
		require.NoError(t, err)
		// Run claim directly on both nodes concurrently
		var claimedCount int
		var claimMu sync.Mutex
		var claimWG sync.WaitGroup
		for _, n := range []*App{nodeA, nodeB} {
			claimWG.Add(1)
			go func(a *App) {
				defer claimWG.Done()
				id, claimed, err := a.claimNextDueTask(ctx)
				if err == nil && claimed && id == "claim-test-task" {
					claimMu.Lock()
					claimedCount++
					claimMu.Unlock()
				}
			}(n)
		}
		claimWG.Wait()
		assert.Equal(t, 1, claimedCount, "only one node should claim a due single task")
	})

	t.Run("automatic SQLite to Postgres migration with nested folders and pre-flight checks", func(t *testing.T) {
		schema := "shaper_mig_" + cuid2.Generate()[:8]
		pgDB, _, err := OpenPostgres(ctx, connStr, schema)
		require.NoError(t, err)
		defer pgDB.Close()
		require.NoError(t, InitStateDB(pgDB))

		// Build a populated SQLite DB with nested folders, apps, users, sessions, invites, api_keys, kv_store, audit_log
		sdb, err := sqlx.Open("sqlite", ":memory:")
		require.NoError(t, err)
		defer sdb.Close()
		require.NoError(t, InitStateDB(sdb))

		now := time.Now().UTC()
		// Insert child BEFORE parent in SQLite to verify topological sort during Postgres copy
		_, err = sdb.Exec(`PRAGMA foreign_keys = off`)
		require.NoError(t, err)
		_, err = sdb.Exec(`INSERT INTO folders (id, parent_folder_id, name, created_at, updated_at) VALUES ('f-child', 'f-root', 'Child', ?, ?)`, now, now)
		require.NoError(t, err)
		_, err = sdb.Exec(`INSERT INTO folders (id, parent_folder_id, name, created_at, updated_at) VALUES ('f-root', NULL, 'Root', ?, ?)`, now, now)
		require.NoError(t, err)
		_, err = sdb.Exec(`PRAGMA foreign_keys = on`)
		require.NoError(t, err)

		_, err = sdb.Exec(`INSERT INTO apps (id, folder_id, name, content, type, created_at, updated_at) VALUES ('dash-1', 'f-child', 'Sales', 'SELECT 1;', 'dashboard', ?, ?)`, now, now)
		require.NoError(t, err)
		_, err = sdb.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES ('u1', 'mig@example.com', 'Mig', 'hash', ?, ?)`, now, now)
		require.NoError(t, err)
		_, err = sdb.Exec(`INSERT INTO sessions (id, user_id, hash, salt, created_at) VALUES ('s1', 'u1', 'h', 's', ?)`, now)
		require.NoError(t, err)
		require.NoError(t, dbKVPut(ctx, sdb, KVBucketConfig, CONFIG_KEY_JWT_SECRET, []byte("migrated-secret-xyz"), 0))

		// Pre-flight check 1: SCHEDULE_ALL task must be rejected
		_, err = sdb.Exec(`INSERT INTO apps (id, name, content, type, created_at, updated_at) VALUES ('bad-task', 'Bad', 'SELECT INTERVAL ''1m''::SCHEDULE_ALL; SELECT 1;', 'task', ?, ?)`, now, now)
		require.NoError(t, err)
		_, err = MigrateSQLiteToPostgres(ctx, pgDB, sdb, "node-1", slog.New(slog.NewTextHandler(io.Discard, nil)))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "SCHEDULE_ALL")

		// Remove SCHEDULE_ALL task so migration succeeds
		_, err = sdb.Exec(`DELETE FROM apps WHERE id = 'bad-task'`)
		require.NoError(t, err)

		// Pre-flight check 2: legacy local DuckDB checks (views allowed, tables rejected)
		tmpDir := t.TempDir()
		viewsOnlyDuck := filepath.Join(tmpDir, "views_only.duckdb")
		vdb, err := sqlx.Open("duckdb", viewsOnlyDuck)
		require.NoError(t, err)
		_, err = vdb.Exec(`CREATE VIEW my_view AS SELECT 1 AS x`)
		require.NoError(t, err)
		require.NoError(t, vdb.Close())
		require.NoError(t, CheckLegacyLocalDuckDBForPostgresMigration(ctx, viewsOnlyDuck, "_shaper"))

		withTableDuck := filepath.Join(tmpDir, "with_table.duckdb")
		tdb, err := sqlx.Open("duckdb", withTableDuck)
		require.NoError(t, err)
		_, err = tdb.Exec(`CREATE TABLE persisted_local (id INT)`)
		require.NoError(t, err)
		require.NoError(t, tdb.Close())
		err = CheckLegacyLocalDuckDBForPostgresMigration(ctx, withTableDuck, "_shaper")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "persisted_local")

		// Concurrent 2-node migration into Postgres under advisory lock: exactly 1 migrates, both succeed
		var migWG sync.WaitGroup
		migCounts := make(chan bool, 2)
		migErrs := make(chan error, 2)
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		for i := 0; i < 2; i++ {
			migWG.Add(1)
			go func(idx int) {
				defer migWG.Done()
				m, err := MigrateSQLiteToPostgres(ctx, pgDB, sdb, fmt.Sprintf("node-%d", idx), logger)
				migCounts <- m
				migErrs <- err
			}(i)
		}
		migWG.Wait()
		close(migCounts)
		close(migErrs)
		for err := range migErrs {
			require.NoError(t, err)
		}
		migratedTrue := 0
		for m := range migCounts {
			if m {
				migratedTrue++
			}
		}
		assert.Equal(t, 1, migratedTrue)

		// Verify all data + JWT secret + marker landed in Postgres
		var folderCount, appCount int
		require.NoError(t, pgDB.Get(&folderCount, `SELECT COUNT(*) FROM folders`))
		require.NoError(t, pgDB.Get(&appCount, `SELECT COUNT(*) FROM apps`))
		assert.Equal(t, 2, folderCount)
		assert.Equal(t, 1, appCount)
		sec, err := dbKVGet(ctx, pgDB, KVBucketConfig, CONFIG_KEY_JWT_SECRET)
		require.NoError(t, err)
		assert.Equal(t, "migrated-secret-xyz", string(sec.Value))
		assert.True(t, IsDBMigratedFromNATS(ctx, pgDB))
	})
}
