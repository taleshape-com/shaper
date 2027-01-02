// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nrednav/cuid2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func setupDirectSQLiteApp(t *testing.T) *App {
	t.Helper()
	dbName := cuid2.Generate()
	sdb, err := sqlx.Open("sqlite", fmt.Sprintf("file:%s?mode=memory&cache=shared", dbName))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sdb.Close() })
	require.NoError(t, InitStateDB(sdb))

	ddb, err := sqlx.Open("duckdb", ":memory:")
	require.NoError(t, err)
	ddb.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = ddb.Close() })
	internalDBName, err := initDuckDB(ddb)
	require.NoError(t, err)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := &App{
		Name:              "test",
		NodeID:            "node-" + cuid2.Generate(),
		StateBackend:      StateBackendSQLite,
		Sqlite:            sdb,
		DuckDB:            ddb,
		DuckDBDSN:         ":memory:",
		InternalDBName:    internalDBName,
		Logger:            logger,
		JWTExp:            15 * time.Minute,
		SessionExp:        24 * time.Hour,
		InviteExp:         7 * 24 * time.Hour,
		TmpDashboardsTTL:  time.Hour,
		DownloadsTTL:      10 * time.Minute,
		AuditLogRetention: DefaultAuditLogRetention,
		TaskTimers:        make(map[string]*time.Timer),
	}
	require.NoError(t, app.InitDirect())
	t.Cleanup(func() { app.Close() })
	return app
}

func TestDirectSQLiteFullLifecycleAndAuditRedaction(t *testing.T) {
	app := setupDirectSQLiteApp(t)
	ctx := context.Background()

	// 1. Initial admin user setup + auto-generated JWT secret
	adminID, err := CreateAdminUser(app, ctx, "admin@example.com", "super-secret-password", "Admin")
	require.NoError(t, err)
	assert.NotEmpty(t, adminID)
	assert.True(t, app.IsLoginRequired())
	assert.NotEmpty(t, app.GetJWTSecret())

	// Second initial admin setup must fail
	_, err = CreateAdminUser(app, ctx, "other@example.com", "other-pass", "Other")
	assert.ErrorIs(t, err, ErrUserSetupCompleted)

	// Login & session
	sessionToken, err := Login(app, ctx, "admin@example.com", "super-secret-password")
	require.NoError(t, err)
	assert.NotEmpty(t, sessionToken)

	actorCtx := ContextWithActor(ctx, &Actor{Type: ActorUser, ID: adminID})

	// 2. Invite + claim + cannot delete last user -> then delete one
	inv, err := CreateInvite(app, actorCtx, "user2@example.com")
	require.NoError(t, err)
	user2ID, err := ClaimInvite(app, ctx, inv.Code, "User Two", "second-secret-password")
	require.NoError(t, err)
	assert.NotEmpty(t, user2ID)

	// Claiming same invite again fails
	_, err = ClaimInvite(app, ctx, inv.Code, "Dup", "dup-pass")
	assert.Error(t, err)

	// 3. API keys
	keyID, rawKey, err := CreateAPIKey(app, actorCtx, "ci-key", []string{PermissionDeploy, PermissionReadDashboard})
	require.NoError(t, err)
	ok, err := ValidateAPIKey(app.Sqlite, ctx, rawKey)
	require.NoError(t, err)
	assert.True(t, ok)
	require.NoError(t, UpdateAPIKeyPermissions(app, actorCtx, keyID, []string{PermissionReadDashboard}))
	require.NoError(t, DeleteAPIKey(app, actorCtx, keyID))

	// 4. Nested folders & dashboards
	rootFolder, err := CreateFolder(app, actorCtx, CreateFolderRequest{Name: "Analytics", Path: "/"})
	require.NoError(t, err)
	subFolder, err := CreateFolder(app, actorCtx, CreateFolderRequest{Name: "Sales", Path: "/Analytics"})
	require.NoError(t, err)

	dashID, err := CreateDashboard(app, actorCtx, "Revenue", "SELECT 1 AS rev", "/Analytics/Sales", false, "")
	require.NoError(t, err)
	require.NoError(t, SaveDashboardVisibility(app, actorCtx, dashID, "password-protected"))
	require.NoError(t, SaveDashboardPassword(app, actorCtx, dashID, "dash-secret-pw"))
	verified, err := VerifyDashboardPassword(app, ctx, dashID, "dash-secret-pw")
	require.NoError(t, err)
	assert.True(t, verified)

	// ListApps with Offset without Limit (SQLite LIMIT -1 OFFSET ?)
	appsResp, err := ListApps(app, actorCtx, ListAppsOptions{IncludeSubfolders: true, Offset: 0})
	require.NoError(t, err)
	assert.NotEmpty(t, appsResp.Apps)

	// Temporary dashboard KV + TTL
	tmpID, err := CreateDashboard(app, actorCtx, "Tmp", "SELECT 42", "/", true, "")
	require.NoError(t, err)
	tmpDash, err := GetDashboardInfo(app, actorCtx, tmpID)
	require.NoError(t, err)
	assert.Equal(t, "SELECT 42", tmpDash.Content)

	// Delete nested folder cascades dashboard
	require.NoError(t, DeleteFolder(app, actorCtx, rootFolder.ID))
	_ = subFolder
	_, err = GetDashboardInfo(app, actorCtx, dashID)
	assert.ErrorIs(t, err, ErrDashboardNotFound)

	// 5. Verify audit_log captured events AND stripped all secrets
	type auditRow struct {
		Action  string `db:"action"`
		Payload string `db:"payload"`
	}
	var auditRows []auditRow
	require.NoError(t, app.Sqlite.SelectContext(ctx, &auditRows, `SELECT action, payload FROM audit_log ORDER BY id ASC`))
	require.NotEmpty(t, auditRows)

	for _, row := range auditRows {
		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(row.Payload), &parsed), "invalid json for %s", row.Action)
		for _, forbidden := range []string{"passwordHash", "hash", "salt", "codeHash", "code", "password"} {
			_, has := parsed[forbidden]
			assert.False(t, has, "audit_log for %s must not contain sensitive field %q", row.Action, forbidden)
		}
	}

	// 6. Verify SCHEDULE_ALL is rejected in --no-nats mode
	_, err = CreateTask(app, actorCtx, "bad-all", "SELECT INTERVAL '1 minute'::SCHEDULE_ALL; SELECT 1;", "/", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SCHEDULE_ALL")

	// 7. Verify KV TTL expiration and cleanup
	require.NoError(t, dbKVPut(ctx, app.Sqlite, KVBucketDownloads, "expired-key", []byte("val"), 5*time.Millisecond))
	time.Sleep(15 * time.Millisecond)
	_, err = app.KVGet(ctx, KVBucketDownloads, "expired-key")
	assert.ErrorIs(t, err, ErrKVKeyNotFound)
	deleted, err := CleanupExpiredKV(ctx, app.Sqlite)
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)
}

func TestPostgresTaskWriteGuard(t *testing.T) {
	ddb, err := sqlx.Open("duckdb", ":memory:")
	require.NoError(t, err)
	defer ddb.Close()
	ddb.SetMaxOpenConns(1)
	dbName, err := initDuckDB(ddb)
	require.NoError(t, err)

	pgApp := &App{
		StateBackend:   StateBackendPostgres,
		DuckDB:         ddb,
		DuckDBDSN:      ":memory:",
		InternalDBName: dbName,
	}
	ctx := context.Background()

	// Blocked: writing to local :memory: DuckDB in non-init tasks (including bypass attempts)
	blocked := []string{
		"CREATE TABLE local_tbl (id INT);",
		"CREATE OR REPLACE VIEW local_view AS SELECT 1;",
		"CREATE RECURSIVE VIEW rec_v(n) AS SELECT 1;",
		"CREATE INDEX idx_local ON local_tbl(id);",
		"INSERT INTO local_tbl VALUES (1);",
		"UPDATE local_tbl SET id = 2;",
		"DELETE FROM local_tbl WHERE id = 1;",
		"DROP TABLE local_tbl;",
		"ALTER TABLE local_tbl ADD COLUMN x INT;",
		"TRUNCATE TABLE local_tbl;",
		"COPY local_tbl FROM 's3://bucket/in.parquet';",
		"EXPLAIN ANALYZE CREATE TABLE sneaky_tbl (id INT);",
		"CREATE TABLE memory.main.local_tbl (id INT);",
		"CREATE SCHEMA sneaky; CREATE TABLE sneaky.local_tbl (id INT);",
		"USE main; CREATE TABLE sneaky_use (id INT);",
		"USE unknown_schema; CREATE TABLE sneaky_use2 (id INT);",
		"ATTACH '/tmp/evil.duckdb' AS local_ext; CREATE TABLE local_ext.main.t (id INT);",
		"ATTACH ':memory:' AS mem2; CREATE TABLE mem2.t (id INT);",
		"ATTACH '/tmp/evil.sqlite' AS sqldb (TYPE SQLITE);",
		"ATTACH '/tmp/local.db' AS \"type postgres\"; CREATE TABLE \"type postgres\".t (id INT);",
		"ATTACH IF NOT EXISTS DATABASE '/tmp/local.db' AS ext; CREATE TABLE ext.t (id INT);",
		"ATTACH 'postgres://user:pass@host/db' AS main (TYPE POSTGRES); CREATE TABLE main.t (id INT);",
		"ATTACH 'postgres://user:pass@host/db' AS pgdb (TYPE POSTGRES); DETACH pgdb; CREATE TABLE pgdb.t (id INT);",
		"ATTACH 'postgres://user:pass@host/db' AS pgdb (TYPE POSTGRES); USE pgdb; DETACH pgdb; CREATE TABLE t (id INT);",
		"ATTACH 'ducklake:/tmp/local.ducklake' AS dl (TYPE DUCKLAKE); CREATE TABLE dl.t (id INT);",
		"ATTACH 's3://bucket/db.sqlite' AS sqldb (READ_ONLY, TYPE SQLITE); CREATE TABLE sqldb.t (id INT);",
		"ATTACH $$/tmp/my (TYPE POSTGRES) local.db$$ AS x;",
		"ATTACH E'/tmp/evil\\' AS pgdb (TYPE POSTGRES) ' AS pgdb; CREATE TABLE pgdb.t (id INT);",
		"EXPLAIN ANALYZE ATTACH '/tmp/evil.duckdb' AS ext;",
		"CREATE UNLOGGED TABLE local_unlogged (id INT);",
		"COMMENT ON TABLE local_tbl IS 'hello';",
		"CREATE PERSISTENT SECRET s_disk (TYPE S3, KEY_ID 'a', SECRET 'b');",
		"WITH cte AS (SELECT 1 AS a) INSERT INTO local_tbl SELECT a FROM cte;",
		"WITH cte AS (INSERT INTO local_tbl VALUES (1) RETURNING *) SELECT * FROM cte;",
		"WITH cte AS MATERIALIZED (SELECT 1 AS a) INSERT INTO local_tbl SELECT a FROM cte;",
		"WITH cte AS NOT MATERIALIZED (SELECT 1 AS a) INSERT INTO local_tbl SELECT a FROM cte;",
		"EXPLAIN (ANALYZE, FORMAT JSON) CREATE TABLE sneaky_tbl (id INT);",
		"SELECT * FROM query('CREATE TABLE evil(x INT)');",
		"SELECT * FROM json_execute_serialized_sql('{}');",
		"CALL sqlite_attach('/tmp/local.sqlite');",
		"CALL dbgen(sf=0.01);",
		"SELECT * FROM dsdgen(sf=0.01);",
		"ATTACH 'postgres://user:pass@host/db' AS pgdb (TYPE POSTGRES); SELECT * FROM pgdb.shaper.kv_store;",
		"COPY FROM DATABASE memory TO memory;",
		"IMPORT DATABASE '/tmp/export';",
	}
	for _, sql := range blocked {
		err := ValidateTaskContentForBackend(pgApp, ctx, sql, "single")
		assert.Error(t, err, "expected local DuckDB write to be rejected: %s", sql)
	}

	// Init tasks in Postgres mode must still reject local ATTACH and disallowed dynamic/generator functions.
	for _, sql := range []string{
		"SELECT 'init'::SCHEDULE; ATTACH '/tmp/local.db' AS ext;",
		"SELECT 'init'::SCHEDULE; CALL sqlite_attach('/tmp/local.sqlite');",
		"SELECT 'init'::SCHEDULE; CREATE PERSISTENT SECRET s_disk (TYPE S3);",
		"SELECT 'init'::SCHEDULE; ATTACH 'postgres://u:p@h/db' AS pg (TYPE POSTGRES); SELECT * FROM pg.shaper.users;",
	} {
		err := ValidateTaskContentForBackend(pgApp, ctx, sql, "init")
		assert.Error(t, err, "expected init task to be rejected in Postgres mode: %s", sql)
	}

	// Allowed: TEMP tables, remote catalogs attached in task (including multi-option & TYPE=), USE remote, CREATE SECRET, COPY TO S3, init tasks
	allowed := []struct {
		sql          string
		scheduleType string
	}{
		{"CREATE TEMP TABLE staging AS SELECT 1 AS a; SELECT * FROM staging;", "single"},
		{"CREATE TEMPORARY VIEW tmp_v AS SELECT 1;", "single"},
		{"ATTACH 'postgres://user:pass@host/db' AS pgdb (TYPE POSTGRES); INSERT INTO pgdb.summary SELECT 1;", "single"},
		{"ATTACH IF NOT EXISTS '' AS my_postgres (TYPE postgres, SECRET pg_secret, READ_ONLY); INSERT INTO my_postgres.summary SELECT 1;", "single"},
		{"ATTACH IF NOT EXISTS '' AS my_postgres (SECRET pg_secret, TYPE postgres); INSERT INTO my_postgres.summary SELECT 1;", "single"},
		{"ATTACH 'postgres://user:pass@host/db' AS pgdb (TYPE=postgres, READ_ONLY); INSERT INTO pgdb.summary SELECT 1;", "single"},
		{"ATTACH OR REPLACE DATABASE 'postgres://user:pass@host/db' AS pgdb (TYPE POSTGRES); INSERT INTO pgdb.summary SELECT 1;", "single"},
		{"ATTACH 'postgres://user:pass@host/db' AS pgdb (TYPE POSTGRES); CREATE TABLE pgdb.public.summary (id INT);", "single"},
		{"ATTACH 'postgres://user:pass@host/db' AS pgdb (TYPE POSTGRES); USE pgdb; CREATE TABLE summary (id INT); INSERT INTO summary VALUES (1);", "single"},
		{"ATTACH 'ducklake:postgres://user:pass@host/db' AS dl (TYPE DUCKLAKE); CREATE TABLE dl.summary (id INT);", "single"},
		{"CREATE OR REPLACE SECRET s3_sec (TYPE S3, KEY_ID 'a', SECRET 'b');", "single"},
		{"COPY (SELECT 1) TO 's3://bucket/out.parquet' (FORMAT parquet);", "single"},
		{"SELECT 'init'::SCHEDULE; CREATE OR REPLACE VIEW my_view AS SELECT 1;", "init"},
	}
	for _, tc := range allowed {
		err := ValidateTaskContentForBackend(pgApp, ctx, tc.sql, tc.scheduleType)
		assert.NoError(t, err, "expected statement to be allowed: %s", tc.sql)
	}

	// Remote DuckDB DSN (e.g. MotherDuck) allows unqualified writes
	mdApp := &App{
		StateBackend: StateBackendPostgres,
		DuckDB:       ddb,
		DuckDBDSN:    "md:my_analytics",
	}
	assert.NoError(t, ValidateTaskContentForBackend(mdApp, ctx, "CREATE TABLE md_tbl (id INT);", "single"))

	// SCHEDULE_ALL is rejected in Postgres mode (both via scheduleType and via VALUES/FROM syntax)
	err = ValidateTaskContentForBackend(pgApp, ctx, "SELECT 1;", "all")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "SCHEDULE_ALL")
	err = ValidateTaskContentForBackend(pgApp, ctx, "VALUES (INTERVAL '1m'::SCHEDULE_ALL);", "single")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "SCHEDULE_ALL")
	// Comment mentioning SCHEDULE_ALL must not false-positive
	assert.NoError(t, ValidateTaskContentForBackend(pgApp, ctx, "-- do not use SCHEDULE_ALL\nSELECT 1;", "single"))
}

func TestNATSToSQLiteMigrationAndSplitBrainGuard(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	// Start an embedded NATS server with JetStream
	ns, err := natsserver.NewServer(&natsserver.Options{
		JetStream:              true,
		DisableJetStreamBanner: true,
		StoreDir:               tmpDir,
		DontListen:             true,
		NoSigs:                 true,
	})
	require.NoError(t, err)
	ns.Start()
	require.True(t, ns.ReadyForConnections(5*time.Second))
	defer func() {
		ns.Shutdown()
		ns.WaitForShutdown()
	}()

	nc, err := nats.Connect(ns.ClientURL(), nats.InProcessServer(ns))
	require.NoError(t, err)
	defer nc.Close()

	js, err := jetstream.New(nc)
	require.NoError(t, err)

	// Populate NATS state stream + config KV (simulating a pre-migration NATS Shaper instance)
	_, err = js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:     "shaper-state",
		Subjects: []string{"shaper.state.>"},
		Storage:  jetstream.FileStorage,
	})
	require.NoError(t, err)

	cfgKV, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: "shaper-config",
	})
	require.NoError(t, err)
	_, err = cfgKV.Put(ctx, CONFIG_KEY_JWT_SECRET, []byte("original-nats-jwt-secret-1234567890"))
	require.NoError(t, err)

	// Publish a create_user and create_dashboard event to NATS that haven't been consumed by SQLite yet
	userPayload, _ := json.Marshal(CreateUserPayload{
		ID:           "u-migrated",
		Email:        "migrated@example.com",
		Name:         "Migrated Admin",
		PasswordHash: "$2a$10$secretbcryptvalue",
		Timestamp:    time.Now().UTC(),
	})
	_, err = js.Publish(ctx, "shaper.state.create_user", userPayload)
	require.NoError(t, err)

	dashPayload, _ := json.Marshal(CreateDashboardPayload{
		ID:        "d-migrated",
		Timestamp: time.Now().UTC(),
		Path:      "/",
		Name:      "Migrated Dashboard",
		Content:   "SELECT 1;",
		CreatedBy: "user:u-migrated",
	})
	_, err = js.Publish(ctx, "shaper.state.create_dashboard", dashPayload)
	require.NoError(t, err)

	// Open empty SQLite DB and run DrainNATSToSQLite
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	kvHandle, err := DrainNATSToSQLite(ctx, nc, sdb, NATSDrainConfig{
		Logger:                   logger,
		NodeID:                   "node-mig",
		TargetBackend:            StateBackendSQLite,
		StateStreamName:          "shaper-state",
		StateSubjectPrefix:       "shaper.state.",
		TaskResultsStreamName:    "shaper-task-results",
		TaskResultsSubjectPrefix: "shaper.task-results.",
		ConfigKVBucketName:       "shaper-config",
		AuditLogRetention:        DefaultAuditLogRetention,
	})
	require.NoError(t, err)
	require.NoError(t, MarkDBMigratedFromNATS(ctx, sdb, StateBackendSQLite, "node-mig"))
	require.NoError(t, WriteNATSMigratedMarker(ctx, kvHandle, StateBackendSQLite, "node-mig", logger))

	// Verify state was drained into SQLite
	var userEmail string
	require.NoError(t, sdb.Get(&userEmail, `SELECT email FROM users WHERE id = 'u-migrated'`))
	assert.Equal(t, "migrated@example.com", userEmail)

	var dashName string
	require.NoError(t, sdb.Get(&dashName, `SELECT name FROM apps WHERE id = 'd-migrated'`))
	assert.Equal(t, "Migrated Dashboard", dashName)

	// Verify JWT secret was preserved
	secretEntry, err := dbKVGet(ctx, sdb, KVBucketConfig, CONFIG_KEY_JWT_SECRET)
	require.NoError(t, err)
	assert.Equal(t, "original-nats-jwt-secret-1234567890", string(secretEntry.Value))

	// Verify audit_log imported events with secrets stripped
	var auditPayloads []string
	require.NoError(t, sdb.Select(&auditPayloads, `SELECT payload FROM audit_log`))
	assert.Len(t, auditPayloads, 2)
	for _, p := range auditPayloads {
		assert.NotContains(t, p, "secretbcryptvalue")
	}

	// Verify DB marker is set
	assert.True(t, IsDBMigratedFromNATS(ctx, sdb))

	// Verify NATS split-brain guard refuses NATS-mode startup now
	err = CheckNATSMigrated(ctx, cfgKV)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already been migrated to sqlite")
}

func TestScheduleProbeBlocksSideEffectingFunctions(t *testing.T) {
	app := &App{BlockedDuckDBFunctions: []string{"custom_side_effect"}}
	assert.True(t, isSafeScheduleProbe(app, "SELECT INTERVAL '5 minutes'::SCHEDULE"))
	assert.False(t, isSafeScheduleProbe(app, "SELECT postgres_query('pg', 'DROP TABLE t') AS SCHEDULE"))
	assert.False(t, isSafeScheduleProbe(app, "SELECT query('CREATE TABLE x(a INT)') AS SCHEDULE"))
	assert.False(t, isSafeScheduleProbe(app, "SELECT set_config('a', 'b', false) AS SCHEDULE"))
	assert.False(t, isSafeScheduleProbe(app, "SELECT custom_side_effect() AS SCHEDULE"))
	assert.False(t, isSafeScheduleProbe(app, "WITH c AS (SELECT 1) INSERT INTO t SELECT * FROM c"))
}

func TestInitDirectRunsUntrackedInitTasksSynchronously(t *testing.T) {
	ctx := context.Background()
	dbName := cuid2.Generate()
	sdb, err := sqlx.Open("sqlite", fmt.Sprintf("file:%s?mode=memory&cache=shared", dbName))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sdb.Close() })
	require.NoError(t, InitStateDB(sdb))

	// Insert an untracked init task directly (as happens after NATS migration drain with NoTasks=true).
	now := time.Now().UTC()
	_, err = sdb.ExecContext(ctx, `
		INSERT INTO apps (id, name, content, type, created_at, updated_at, created_by, updated_by)
		VALUES ('t-untracked-init', 'Init View', $1, 'task', $2, $2, 'system', 'system')`,
		"SELECT 'init'::SCHEDULE;\nCREATE OR REPLACE VIEW migrated_init_v AS SELECT 99 AS val;",
		now,
	)
	require.NoError(t, err)

	ddb, err := sqlx.Open("duckdb", ":memory:")
	require.NoError(t, err)
	ddb.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = ddb.Close() })
	internalDBName, err := initDuckDB(ddb)
	require.NoError(t, err)

	app := &App{
		Name:              "test",
		NodeID:            "node-" + cuid2.Generate(),
		StateBackend:      StateBackendSQLite,
		Sqlite:            sdb,
		DuckDB:            ddb,
		DuckDBDSN:         ":memory:",
		InternalDBName:    internalDBName,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		JWTExp:            15 * time.Minute,
		SessionExp:        24 * time.Hour,
		InviteExp:         7 * 24 * time.Hour,
		TmpDashboardsTTL:  time.Hour,
		DownloadsTTL:      10 * time.Minute,
		AuditLogRetention: DefaultAuditLogRetention,
		TaskTimers:        make(map[string]*time.Timer),
	}
	require.NoError(t, app.InitDirect())
	t.Cleanup(func() { app.Close() })

	// View must already exist immediately after InitDirect returns (no async startup race).
	var val int
	require.NoError(t, ddb.GetContext(ctx, &val, `SELECT val FROM migrated_init_v`))
	assert.Equal(t, 99, val)

	var nextRunType string
	require.NoError(t, sdb.GetContext(ctx, &nextRunType, `SELECT next_run_type FROM task_runs WHERE task_id = 't-untracked-init'`))
	assert.Equal(t, "init", nextRunType)
}

func TestPublishEventsDirectRejectsOversizedBatchEarly(t *testing.T) {
	called := false
	app := &App{
		StateBackend: StateBackendSQLite,
		DirectIngest: func(ctx context.Context, tableName string, records []DirectIngestRecord) error {
			called = true
			return nil
		},
	}
	oversized := make([]map[string]any, MaxDirectIngestRecords+1)
	for i := range oversized {
		oversized[i] = map[string]any{"x": i}
	}
	_, err := PublishEvents(context.Background(), app, "events", oversized)
	require.Error(t, err)
	assert.True(t, IsClientSafeError(err))
	assert.Contains(t, err.Error(), "too many records")
	assert.False(t, called, "DirectIngest must not be called for oversized batches")
}

func TestExtensionValidationDollarAndEscapeQuotes(t *testing.T) {
	restrictedApp := &App{
		NoDuckDBCommunityExtensions: true,
		AllowedDuckDBExtensions:     []string{"postgres"},
	}
	assert.Error(t, ValidateTaskStatement(restrictedApp, "INSTALL evil_ext FROM $$community$$"))
	assert.Error(t, ValidateTaskStatement(restrictedApp, "INSTALL evil_ext FROM E'community'"))
	assert.Error(t, ValidateTaskStatement(restrictedApp, "LOAD $$/dir/postgres /../unapproved.duckdb_extension$$"))
	assert.NoError(t, ValidateTaskStatement(restrictedApp, "LOAD 'postgres'"))

	// Dashboard validation blocks dbgen/dsdgen and DuckLake maintenance functions
	assert.Error(t, ValidateDashboardStatement(restrictedApp, "CALL dbgen(sf=0.01)"))
	assert.Error(t, ValidateDashboardStatement(restrictedApp, "SELECT * FROM dsdgen(sf=0.01)"))
	assert.Error(t, ValidateDashboardStatement(restrictedApp, "CALL ducklake_expire_snapshots('dl')"))
	assert.Error(t, ValidateDashboardStatement(restrictedApp, "CALL ducklake_cleanup_old_files('dl')"))
}

func TestCheckTasksForPostgresLocalWrites(t *testing.T) {
	ctx := context.Background()
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, InitStateDB(sdb))

	now := time.Now().UTC()
	// Remote write referencing catalog attached in init.sql should pass
	_, err = sdb.ExecContext(ctx, `
		INSERT INTO apps (id, name, content, type, created_at, updated_at)
		VALUES ('t-remote', 'Remote Sync', 'INSERT INTO warehouse.summary SELECT 1;', 'task', $1, $1)`, now)
	require.NoError(t, err)

	initSQL := "ATTACH IF NOT EXISTS '' AS warehouse (TYPE postgres, SECRET pg_sec);"
	require.NoError(t, CheckTasksForPostgresLocalWrites(ctx, sdb, ":memory:", initSQL))

	// Adding a local write task must fail migration check
	_, err = sdb.ExecContext(ctx, `
		INSERT INTO apps (id, name, content, type, created_at, updated_at)
		VALUES ('t-local', 'Local Build', 'CREATE TABLE local_summary (id INT);', 'task', $1, $1)`, now)
	require.NoError(t, err)

	err = CheckTasksForPostgresLocalWrites(ctx, sdb, ":memory:", initSQL)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Local Build")
}

func TestScheduleProbeInitToSingleDesyncRejected(t *testing.T) {
	app := setupDirectSQLiteApp(t)
	ctx := ContextWithActor(context.Background(), &Actor{Type: ActorTask})

	// 1. With session-local setup execution in getNextTaskRun (#547), SET VARIABLE is evaluated
	// during probing so the schedule resolves to 'single' (not 'init').
	content := `
		SET VARIABLE dyn_sched = 'single';
		SELECT CASE WHEN getvariable('dyn_sched') IS NULL THEN 'init'::SCHEDULE ELSE '2099-01-01 00:00:00'::TIMESTAMP::SCHEDULE END;
	`
	_, schedType, err := getNextTaskRun(app, ctx, content)
	require.NoError(t, err)
	assert.Equal(t, "single", schedType)

	// 2. Defense-in-depth: if a task was validated under "init" and dynamically evaluates to a
	// non-init schedule at runtime, executeTaskOnDB must still reject execution.
	res, err := runTaskValidated(app, ctx, "SELECT '2099-01-01 00:00:00'::TIMESTAMP::SCHEDULE;", "init")
	require.NoError(t, err)
	assert.False(t, res.Success, "runtime switch from init to non-init schedule must fail execution")
}

func TestCreateAPIKeyRejectsRevokedSessionAndStaleJWT(t *testing.T) {
	ctx := context.Background()
	app := setupDirectSQLiteApp(t)

	// Create user + session
	userID, err := CreateAdminUser(app, ctx, "owner@example.com", "strong-pass-123", "Owner")
	require.NoError(t, err)
	sessionID := "sess-active-1"
	now := time.Now().UTC()
	var pwdHash string
	require.NoError(t, app.Sqlite.GetContext(ctx, &pwdHash, `SELECT password_hash FROM users WHERE id = $1`, userID))
	pwdRev := ComputePasswordRevision(pwdHash)

	_, err = app.Sqlite.ExecContext(ctx,
		`INSERT INTO sessions (id, user_id, hash, salt, created_at, password_rev) VALUES ($1, $2, 'h', 's', $3, $4)`,
		sessionID, userID, now, pwdRev)
	require.NoError(t, err)

	// Active session can create API key
	actorCtx := ContextWithActor(ctx, &Actor{
		Type:        ActorUser,
		ID:          userID,
		SessionID:   sessionID,
		PasswordRev: pwdRev,
	})
	keyID, _, err := CreateAPIKey(app, actorCtx, "valid-key", []string{PermissionQueryData})
	require.NoError(t, err)
	assert.NotEmpty(t, keyID)

	// Revoke session via delete_session
	require.NoError(t, app.SubmitState(ctx, "delete_session", DeleteSessionPayload{
		ID:        sessionID,
		Timestamp: time.Now().UTC(),
	}))

	// Direct DB path: creating API key with revoked SessionID must fail
	_, _, err = CreateAPIKey(app, actorCtx, "revoked-session-key", []string{PermissionQueryData})
	require.Error(t, err)

	// NATS handler path: HandleCreateAPIKey with revoked SessionID must ignore the event
	stalePayload, err := json.Marshal(CreateAPIKeyPayload{
		ID:          "k-nats-revoked",
		Timestamp:   time.Now().UTC(),
		Name:        "nats-revoked",
		Hash:        "h",
		Salt:        "s",
		Permissions: []string{PermissionQueryData},
		CreatedBy:   string(ActorUser) + ":" + userID,
		PasswordRev: pwdRev,
		SessionID:   sessionID,
	})
	require.NoError(t, err)
	assert.True(t, HandleCreateAPIKey(app, stalePayload))
	var exists bool
	require.NoError(t, app.Sqlite.GetContext(ctx, &exists, `SELECT EXISTS(SELECT 1 FROM api_keys WHERE id = 'k-nats-revoked')`))
	assert.False(t, exists, "HandleCreateAPIKey must ignore revoked session")

	// Stale PasswordRev in Actor must not re-read rotated password_hash from users table
	_, err = app.Sqlite.ExecContext(ctx,
		`INSERT INTO sessions (id, user_id, hash, salt, created_at, password_rev) VALUES ('sess-2', $1, 'h', 's', $2, $3)`,
		userID, now, pwdRev)
	require.NoError(t, err)
	staleRevCtx := ContextWithActor(ctx, &Actor{
		Type:        ActorUser,
		ID:          userID,
		SessionID:   "sess-2",
		PasswordRev: "stale-rev-from-old-jwt",
	})
	_, _, err = CreateAPIKey(app, staleRevCtx, "stale-rev-key", []string{PermissionQueryData})
	require.Error(t, err)
}

func TestTmpDashboardDirectMetadataAndMonotonicEviction(t *testing.T) {
	ctx := context.Background()
	app := setupDirectSQLiteApp(t)
	actorCtx := ContextWithActor(ctx, &Actor{Type: ActorUser, ID: "u-tmp-1"})

	// Create 3 initial temp dashboards in a tight loop to verify monotonic created_at + metadata.
	firstIDs := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		id, err := CreateDashboard(app, actorCtx, fmt.Sprintf("Tmp %d", i), "SELECT 1;", "", true, "")
		require.NoError(t, err)
		firstIDs = append(firstIDs, id)
	}

	var firstRows []struct {
		Key       string    `db:"key"`
		Owner     string    `db:"owner"`
		ByteSize  int64     `db:"byte_size"`
		CreatedAt time.Time `db:"created_at"`
	}
	require.NoError(t, app.Sqlite.SelectContext(ctx, &firstRows,
		`SELECT key, owner, byte_size, created_at FROM kv_store WHERE bucket = $1 ORDER BY created_at ASC`,
		KVBucketTmpDashboards))
	require.Len(t, firstRows, 3)
	for i, r := range firstRows {
		assert.Equal(t, firstIDs[i], r.Key, "created_at ordering must match insertion order")
		assert.Equal(t, "user:u-tmp-1", r.Owner)
		assert.Greater(t, r.ByteSize, int64(0))
		if i > 0 {
			assert.True(t, r.CreatedAt.After(firstRows[i-1].CreatedAt), "created_at must be strictly monotonic")
		}
	}

	// Pre-fill up to MaxTmpDashboardsPerActor entries with newer timestamps, then create 2 more
	// and verify oldest two (firstIDs[0], firstIDs[1]) are evicted deterministically.
	baseTS := firstRows[2].CreatedAt.Add(time.Millisecond)
	expiresAt := time.Now().UTC().Add(time.Hour)
	tx, err := app.Sqlite.BeginTxx(ctx, nil)
	require.NoError(t, err)
	for i := 3; i < MaxTmpDashboardsPerActor; i++ {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO kv_store (bucket, key, value, owner, byte_size, created_at, expires_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			KVBucketTmpDashboards, fmt.Sprintf("seed-%04d", i), []byte(`{}`), "user:u-tmp-1", 2,
			baseTS.Add(time.Duration(i)*time.Microsecond), expiresAt)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())

	newID1, err := CreateDashboard(app, actorCtx, "New 1", "SELECT 2;", "", true, "")
	require.NoError(t, err)
	newID2, err := CreateDashboard(app, actorCtx, "New 2", "SELECT 3;", "", true, "")
	require.NoError(t, err)

	var totalCount int
	require.NoError(t, app.Sqlite.GetContext(ctx, &totalCount,
		`SELECT COUNT(*) FROM kv_store WHERE bucket = $1 AND owner = 'user:u-tmp-1'`, KVBucketTmpDashboards))
	assert.Equal(t, MaxTmpDashboardsPerActor, totalCount)

	var evicted0, evicted1, kept2, keptNew1, keptNew2 bool
	require.NoError(t, app.Sqlite.GetContext(ctx, &evicted0, `SELECT EXISTS(SELECT 1 FROM kv_store WHERE bucket = $1 AND key = $2)`, KVBucketTmpDashboards, firstIDs[0]))
	require.NoError(t, app.Sqlite.GetContext(ctx, &evicted1, `SELECT EXISTS(SELECT 1 FROM kv_store WHERE bucket = $1 AND key = $2)`, KVBucketTmpDashboards, firstIDs[1]))
	require.NoError(t, app.Sqlite.GetContext(ctx, &kept2, `SELECT EXISTS(SELECT 1 FROM kv_store WHERE bucket = $1 AND key = $2)`, KVBucketTmpDashboards, firstIDs[2]))
	require.NoError(t, app.Sqlite.GetContext(ctx, &keptNew1, `SELECT EXISTS(SELECT 1 FROM kv_store WHERE bucket = $1 AND key = $2)`, KVBucketTmpDashboards, newID1))
	require.NoError(t, app.Sqlite.GetContext(ctx, &keptNew2, `SELECT EXISTS(SELECT 1 FROM kv_store WHERE bucket = $1 AND key = $2)`, KVBucketTmpDashboards, newID2))
	assert.False(t, evicted0, "oldest temp dashboard should be evicted")
	assert.False(t, evicted1, "second oldest temp dashboard should be evicted")
	assert.True(t, kept2, "third temp dashboard should remain")
	assert.True(t, keptNew1, "newID1 should remain")
	assert.True(t, keptNew2, "newID2 should remain")
}

func TestScheduleProbeAndMigrationUnicodeHardening(t *testing.T) {
	ctx := context.Background()
	pgApp := &App{
		StateBackend:   StateBackendPostgres,
		PostgresSchema: "shaper",
		DuckDBDSN:      ":memory:",
	}
	assert.False(t, isSafeScheduleProbe(pgApp, "SELECT * FROM postgres_query('pgdb', 'SELECT 1')"))

	// Migration pre-flight catches Unicode whitespace + EXPLAIN wrapped local writes.
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, InitStateDB(sdb))

	now := time.Now().UTC()
	_, err = sdb.ExecContext(ctx, `
		INSERT INTO apps (id, name, content, type, created_at, updated_at)
		VALUES ('t-unicode', 'Unicode Local', $1, 'task', $2, $2)`,
		"EXPLAIN\u00a0CREATE\u00a0TABLE sneak (id INT);", now)
	require.NoError(t, err)

	err = CheckTasksForPostgresLocalWrites(ctx, sdb, ":memory:", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Unicode Local")
}
