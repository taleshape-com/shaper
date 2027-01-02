// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nrednav/cuid2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

type parityBackendFactory struct {
	name   string
	newApp func(t *testing.T) *App
}

func setupNATSParityApp(t *testing.T) *App {
	t.Helper()
	tmpDir := t.TempDir()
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
	t.Cleanup(func() {
		ns.Shutdown()
		ns.WaitForShutdown()
	})

	nc, err := nats.Connect(ns.ClientURL(), nats.InProcessServer(ns))
	require.NoError(t, err)
	t.Cleanup(func() { nc.Close() })

	sdb, err := sqlx.Open("sqlite", SQLiteDSN(filepath.Join(tmpDir, "state.sqlite")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sdb.Close() })
	require.NoError(t, InitStateDB(sdb))

	ddb, err := sqlx.Open("duckdb", ":memory:")
	require.NoError(t, err)
	ddb.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = ddb.Close() })
	dbName, err := initDuckDB(ddb)
	require.NoError(t, err)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := &App{
		Name:                      "parity-nats",
		NodeID:                    "node-" + cuid2.Generate(),
		StateBackend:              StateBackendNATS,
		Sqlite:                    sdb,
		DuckDB:                    ddb,
		DuckDBDSN:                 ":memory:",
		InternalDBName:            dbName,
		Logger:                    logger,
		JWTExp:                    15 * time.Minute,
		SessionExp:                24 * time.Hour,
		InviteExp:                 7 * 24 * time.Hour,
		TmpDashboardsTTL:          time.Hour,
		DownloadsTTL:              10 * time.Minute,
		StateSubjectPrefix:        "shaper.state.",
		IngestSubjectPrefix:       "shaper.ingest.",
		StateStreamName:           "shaper-state",
		ConfigKVBucketName:        "shaper-config",
		TmpDashboardsKVBucketName: "shaper-tmp-dashboards",
		DownloadsKVBucketName:     "shaper-downloads",
		TasksStreamName:           "shaper-tasks",
		TasksSubjectPrefix:        "shaper.tasks.",
		TaskQueueConsumerName:     "shaper-task-queue",
		TaskResultsStreamName:     "shaper-task-results",
		TaskResultsSubjectPrefix:  "shaper.task-results.",
		TaskBroadcastSubject:      "shaper.task-broadcast",
		TaskTimers:                make(map[string]*time.Timer),
	}
	require.NoError(t, app.Init(nc))
	t.Cleanup(func() { app.Close() })
	return app
}

func TestThreeBackendParitySuite(t *testing.T) {
	factories := []parityBackendFactory{
		{name: "nats", newApp: setupNATSParityApp},
		{name: "sqlite_direct", newApp: setupDirectSQLiteApp},
	}

	if !testing.Short() {
		connStr, pgCleanup := setupPostgresContainer(t)
		t.Cleanup(pgCleanup)
		factories = append(factories, parityBackendFactory{
			name: "postgres",
			newApp: func(t *testing.T) *App {
				schema := "parity_" + cuid2.Generate()[:10]
				return newTestPostgresApp(t, connStr, schema, "node-"+cuid2.Generate(), "")
			},
		})
	}

	for _, bf := range factories {
		bf := bf
		t.Run(bf.name, func(t *testing.T) {
			t.Run("auth_concurrency_password_revocation_and_fail_closed", func(t *testing.T) {
				app := bf.newApp(t)
				ctx := context.Background()

				// Concurrent initial admin setup: exactly 1 succeeds
				var wg sync.WaitGroup
				var wins atomic.Int32
				var alreadyDone atomic.Int32
				var adminID string
				var idMu sync.Mutex
				for i := 0; i < 4; i++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						id, err := CreateAdminUser(app, ctx, fmt.Sprintf("admin%d@example.com", idx), "strong-pass-123", "Admin")
						if err == nil {
							wins.Add(1)
							idMu.Lock()
							adminID = id
							idMu.Unlock()
						} else if err == ErrUserSetupCompleted {
							alreadyDone.Add(1)
						} else {
							t.Errorf("unexpected setup error: %v", err)
						}
					}(i)
				}
				wg.Wait()
				assert.Equal(t, int32(1), wins.Load())
				assert.Equal(t, int32(3), alreadyDone.Load())
				require.NotEmpty(t, adminID)
				assert.True(t, app.IsLoginRequired())
				assert.NotEmpty(t, app.GetJWTSecret())

				// Login with winning admin email
				var adminEmail string
				require.NoError(t, app.Sqlite.GetContext(ctx, &adminEmail, `SELECT email FROM users WHERE id = $1`, adminID))
				sess1, err := Login(app, ctx, adminEmail, "strong-pass-123")
				require.NoError(t, err)
				sess2, err := Login(app, ctx, adminEmail, "strong-pass-123")
				require.NoError(t, err)

				info1, err := ValidToken(app, ctx, sess1)
				require.NoError(t, err)
				require.True(t, info1.Valid)
				info2, err := ValidToken(app, ctx, sess2)
				require.NoError(t, err)
				require.True(t, info2.Valid)

				assert.True(t, ValidateUserSession(app, ctx, adminID, info1.SessionID, info1.PasswordRev))
				assert.True(t, ValidateUserSession(app, ctx, adminID, info2.SessionID, info2.PasswordRev))

				// Password change excluding sess1 keeps sess1 in DB (with updated pwdRev) and deletes sess2.
				// With revokeAPIKeys=false, user-created API keys are preserved; with revokeAPIKeys=true, they are revoked.
				actorCtx := ContextWithActor(ctx, &Actor{Type: ActorUser, ID: adminID})
				keyIDKeep, keyTokenKeep, err := CreateAPIKey(app, actorCtx, "keep-me", []string{PermissionQueryData})
				require.NoError(t, err)
				valid, err := ValidateAPIKey(app.Sqlite, ctx, keyTokenKeep)
				require.NoError(t, err)
				assert.True(t, valid)

				require.NoError(t, UpdateUserPassword(app, actorCtx, adminID, "strong-pass-123", "newer-strong-pass-456", info1.SessionID, false))
				valid, err = ValidateAPIKey(app.Sqlite, ctx, keyTokenKeep)
				require.NoError(t, err)
				assert.True(t, valid, "API key should remain valid when revokeAPIKeys=false")
				// Old password revision is invalidated
				assert.False(t, ValidateUserSession(app, ctx, adminID, info1.SessionID, info1.PasswordRev))
				// Re-checking sess1 via ValidToken succeeds (excluded session preserved), while sess2 is revoked
				info1After, err := ValidToken(app, ctx, sess1)
				require.NoError(t, err)
				assert.True(t, info1After.Valid, "excluded session should remain valid after password update")
				assert.True(t, ValidateUserSession(app, ctx, adminID, info1After.SessionID, info1After.PasswordRev))
				info2After, err := ValidToken(app, ctx, sess2)
				require.NoError(t, err)
				assert.False(t, info2After.Valid, "other session should be revoked on password change")

				// Opt-in API key revocation on password change removes the user's API keys
				require.NoError(t, UpdateUserPassword(app, actorCtx, adminID, "newer-strong-pass-456", "newest-strong-pass-789", info1.SessionID, true))
				valid, err = ValidateAPIKey(app.Sqlite, ctx, keyTokenKeep)
				require.NoError(t, err)
				assert.False(t, valid, "API key should be revoked when revokeAPIKeys=true")
				_ = keyIDKeep

				// Concurrent invite claim: exactly 1 succeeds
				inv, err := CreateInvite(app, actorCtx, "invitee@example.com")
				require.NoError(t, err)
				var claimWins atomic.Int32
				var user2ID string
				for i := 0; i < 4; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						uid, err := ClaimInvite(app, ctx, inv.Code, "Invitee", "invitee-pass-789")
						if err == nil {
							claimWins.Add(1)
							idMu.Lock()
							user2ID = uid
							idMu.Unlock()
						}
					}()
				}
				wg.Wait()
				assert.Equal(t, int32(1), claimWins.Load())
				require.NotEmpty(t, user2ID)

				// Create a 3rd user to test DeleteUser with KeepAPIKeys=true (revokeAPIKeys=false)
				inv3, err := CreateInvite(app, actorCtx, "keepkeys@example.com")
				require.NoError(t, err)
				user3ID, err := ClaimInvite(app, ctx, inv3.Code, "KeepKeys", "keepkeys-pass-123")
				require.NoError(t, err)
				actor3Ctx := ContextWithActor(ctx, &Actor{Type: ActorUser, ID: user3ID})
				_, detachedKeyToken, err := CreateAPIKey(app, actor3Ctx, "workspace-key", []string{PermissionQueryData})
				require.NoError(t, err)
				require.NoError(t, DeleteUser(app, actorCtx, user3ID, false))
				valid, err = ValidateAPIKey(app.Sqlite, ctx, detachedKeyToken)
				require.NoError(t, err)
				assert.True(t, valid, "detached workspace API key should remain valid when DeleteUser has revokeAPIKeys=false")

				// Concurrent DeleteUser on the last 2 users: at least 1 active user must survive
				actor2Ctx := ContextWithActor(ctx, &Actor{Type: ActorUser, ID: user2ID})
				wg.Add(2)
				go func() {
					defer wg.Done()
					_ = DeleteUser(app, actorCtx, user2ID, true)
				}()
				go func() {
					defer wg.Done()
					_ = DeleteUser(app, actor2Ctx, adminID, true)
				}()
				wg.Wait()
				var activeCount int
				require.NoError(t, app.Sqlite.GetContext(ctx, &activeCount, `SELECT COUNT(*) FROM users WHERE deleted_at IS NULL`))
				assert.GreaterOrEqual(t, activeCount, 1, "concurrent deletions must never leave zero active users")
			})

			t.Run("folders_cycles_cascade_and_list_apps_matrix", func(t *testing.T) {
				app := bf.newApp(t)
				ctx := ContextWithActor(context.Background(), &Actor{Type: ActorUser, ID: "u1"})

				// Duplicate folder rejection at root and nested levels (IS NOT DISTINCT FROM)
				fA, err := CreateFolder(app, ctx, CreateFolderRequest{Name: "Alpha", Path: "/"})
				require.NoError(t, err)
				_, err = CreateFolder(app, ctx, CreateFolderRequest{Name: "Alpha", Path: "/"})
				assert.Error(t, err, "duplicate root folder must fail")

				fB, err := CreateFolder(app, ctx, CreateFolderRequest{Name: "Beta", Path: "/Alpha"})
				require.NoError(t, err)
				_, err = CreateFolder(app, ctx, CreateFolderRequest{Name: "Beta", Path: "/Alpha"})
				assert.Error(t, err, "duplicate nested folder must fail")

				// Self-move and subtree-move must be rejected
				err = MoveItems(app, ctx, MoveItemsRequest{Folders: []string{fA.ID}, Path: "/Alpha"})
				assert.Error(t, err, "self-move must fail")
				err = MoveItems(app, ctx, MoveItemsRequest{Folders: []string{fA.ID}, Path: "/Alpha/Beta"})
				assert.Error(t, err, "moving parent into child subtree must fail")

				// Create dashboards across root, /Alpha, /Alpha/Beta
				dRoot, err := CreateDashboard(app, ctx, "Sales", "SELECT 1", "/", false, "")
				require.NoError(t, err)
				dAlpha, err := CreateDashboard(app, ctx, "Sales Summary", "SELECT 2", "/Alpha", false, "")
				require.NoError(t, err)
				dBeta, err := CreateDashboard(app, ctx, "Global Sales Report", "SELECT 3", "/Alpha/Beta", false, "")
				require.NoError(t, err)

				// Public share token validation + revocation on visibility change
				require.NoError(t, SaveDashboardVisibility(app, ctx, dRoot, "public"))
				var shareUpdated *time.Time
				require.NoError(t, app.Sqlite.GetContext(ctx, &shareUpdated, `SELECT share_updated_at FROM apps WHERE id = $1`, dRoot))
				shareRev := ComputeShareRevision("public", nil, shareUpdated)
				assert.True(t, ValidatePublicShareToken(app, ctx, dRoot, "public", shareRev))
				require.NoError(t, SaveDashboardVisibility(app, ctx, dRoot, "private"))
				assert.False(t, ValidatePublicShareToken(app, ctx, dRoot, "public", shareRev))

				// Search relevance: exact ("Sales") -> prefix ("Sales Summary") -> contains ("Global Sales Report")
				searchRes, err := ListApps(app, ctx, ListAppsOptions{Query: "sales"})
				require.NoError(t, err)
				require.Len(t, searchRes.Apps, 3)
				assert.Equal(t, "Sales", searchRes.Apps[0].Name)
				assert.Equal(t, "Sales Summary", searchRes.Apps[1].Name)
				assert.Equal(t, "Global Sales Report", searchRes.Apps[2].Name)

				// Search with Offset without Limit
				searchOff, err := ListApps(app, ctx, ListAppsOptions{Query: "sales", Offset: 1})
				require.NoError(t, err)
				assert.Len(t, searchOff.Apps, 2)

				// IncludeSubfolders false at /Alpha returns Beta folder + Sales Summary dashboard
				nonRec, err := ListApps(app, ctx, ListAppsOptions{Path: "/Alpha/", IncludeSubfolders: false, Sort: "name", Order: "asc"})
				require.NoError(t, err)
				assert.Len(t, nonRec.Apps, 2)

				// IncludeSubfolders true at /Alpha/ returns Beta folder + Sales Summary + Global Sales Report
				rec, err := ListApps(app, ctx, ListAppsOptions{Path: "/Alpha/", IncludeSubfolders: true, Sort: "name", Order: "asc"})
				require.NoError(t, err)
				assert.Len(t, rec.Apps, 3)

				// Limit + Offset pagination
				paged, err := ListApps(app, ctx, ListAppsOptions{Path: "/Alpha/", IncludeSubfolders: true, Limit: 2, Offset: 1})
				require.NoError(t, err)
				assert.Len(t, paged.Apps, 2)

				// Task inside /Alpha/Beta -> DeleteFolder(/Alpha) must cascade apps AND clean up task_runs
				taskID, err := CreateTask(app, ctx, "nested-task", "SELECT (now() + INTERVAL '1 hour')::SCHEDULE; SELECT 1;", "/Alpha/Beta", "")
				require.NoError(t, err)
				var trCount int
				require.NoError(t, app.Sqlite.GetContext(ctx, &trCount, `SELECT COUNT(*) FROM task_runs WHERE task_id = $1`, taskID))
				assert.Equal(t, 1, trCount)

				require.NoError(t, DeleteFolder(app, ctx, fA.ID))
				_, err = GetDashboardInfo(app, ctx, dAlpha)
				assert.ErrorIs(t, err, ErrDashboardNotFound)
				_, err = GetDashboardInfo(app, ctx, dBeta)
				assert.ErrorIs(t, err, ErrDashboardNotFound)
				require.NoError(t, app.Sqlite.GetContext(ctx, &trCount, `SELECT COUNT(*) FROM task_runs WHERE task_id = $1`, taskID))
				assert.Equal(t, 0, trCount, "deleting folder must clean up orphaned task_runs")
				_ = fB
			})

			t.Run("kv_temp_dashboard_and_download_intents", func(t *testing.T) {
				app := bf.newApp(t)
				key1Ctx := ContextWithActor(context.Background(), &Actor{Type: ActorAPIKey, ID: "key-1"})
				key2Ctx := ContextWithActor(context.Background(), &Actor{Type: ActorAPIKey, ID: "key-2"})

				tmpID, err := CreateDashboard(app, key1Ctx, "Ephemeral", "SELECT 99", "/", true, "")
				require.NoError(t, err)
				info, err := GetDashboardInfo(app, key1Ctx, tmpID)
				require.NoError(t, err)
				assert.Equal(t, "SELECT 99", info.Content)

				// Update by owner succeeds; update/delete by another API key returns ErrForbidden
				require.NoError(t, SaveDashboardQuery(app, key1Ctx, tmpID, "SELECT 100"))
				info, err = GetDashboardInfo(app, key1Ctx, tmpID)
				require.NoError(t, err)
				assert.Equal(t, "SELECT 100", info.Content)

				err = SaveDashboardQuery(app, key2Ctx, tmpID, "SELECT 999")
				assert.ErrorIs(t, err, ErrForbidden)
				err = DeleteDashboard(app, key2Ctx, tmpID)
				assert.ErrorIs(t, err, ErrForbidden)

				// Delete by owner removes the temporary dashboard
				require.NoError(t, DeleteDashboard(app, key1Ctx, tmpID))
				_, err = GetDashboardInfo(app, key1Ctx, tmpID)
				assert.ErrorIs(t, err, ErrDashboardNotFound)

				// PurgeTmpDashboard removes temporary dashboard (used by DownloadSQL cleanup)
				tmpID2, err := CreateDashboard(app, key1Ctx, "Download", "SELECT 1", "/", true, "")
				require.NoError(t, err)
				require.NoError(t, PurgeTmpDashboard(app, key1Ctx, tmpID2))
				_, err = GetDashboardInfo(app, key1Ctx, tmpID2)
				assert.ErrorIs(t, err, ErrDashboardNotFound)

				// Oversized temporary dashboard hits ErrTmpDashboardQuotaExceeded
				oversized := make([]byte, MaxTmpDashboardValueSize+10)
				for i := range oversized {
					oversized[i] = 'a'
				}
				_, err = CreateDashboard(app, key1Ctx, "Huge", string(oversized), "/", true, "")
				assert.ErrorIs(t, err, ErrTmpDashboardQuotaExceeded)

				require.NoError(t, app.KVPut(key1Ctx, KVBucketDownloads, "dl-key-1", []byte(`{"file":"a.csv"}`)))
				entry, err := app.KVGet(key1Ctx, KVBucketDownloads, "dl-key-1")
				require.NoError(t, err)
				assert.Equal(t, `{"file":"a.csv"}`, string(entry.Value))
			})
		})
	}
}

func TestDirectSchedulerExecutionLeaseRecoveryAndConditionalUpdate(t *testing.T) {
	runForApp := func(t *testing.T, app *App) {
		ctx := ContextWithActor(context.Background(), &Actor{Type: ActorUser, ID: "admin"})

		// 1. Due single task runs via background scheduler, records success, clears lock, and schedules next run
		taskID, err := CreateTask(app, ctx, "due-job", "SELECT (now() + INTERVAL '1 hour')::SCHEDULE; SELECT 123 AS ok;", "/", "")
		require.NoError(t, err)
		// Force task to be immediately due
		_, err = app.Sqlite.ExecContext(ctx, `UPDATE task_runs SET next_run_at = $1 WHERE task_id = $2`, time.Now().UTC().Add(-2*time.Second), taskID)
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			var row struct {
				LastRunSuccess *bool      `db:"last_run_success"`
				NextRunAt      *time.Time `db:"next_run_at"`
				LockedBy       *string    `db:"locked_by"`
			}
			if err := app.Sqlite.GetContext(ctx, &row, `SELECT last_run_success, next_run_at, locked_by FROM task_runs WHERE task_id = $1`, taskID); err != nil {
				return false
			}
			return row.LastRunSuccess != nil && *row.LastRunSuccess && row.LockedBy == nil && row.NextRunAt != nil && row.NextRunAt.After(time.Now().UTC().Add(30*time.Minute))
		}, 5*time.Second, 100*time.Millisecond, "due task should be claimed, executed, updated, and unlocked")

		// 2. Crashed-lease recovery: expired lock from another node is reclaimed and executed
		_, err = app.Sqlite.ExecContext(ctx,
			`UPDATE task_runs SET next_run_at = $1, locked_until = $2, locked_by = 'dead-node', last_run_at = NULL WHERE task_id = $3`,
			time.Now().UTC().Add(-2*time.Second), time.Now().UTC().Add(-1*time.Second), taskID,
		)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			var lastRun *time.Time
			if err := app.Sqlite.GetContext(ctx, &lastRun, `SELECT last_run_at FROM task_runs WHERE task_id = $1`, taskID); err != nil {
				return false
			}
			return lastRun != nil
		}, 5*time.Second, 100*time.Millisecond, "expired lease from dead node should be reclaimed")

		// 3. Task audit log redacts SQL content (never stores embedded secrets)
		_, err = CreateTask(app, ctx, "secret-task", "SELECT 'init'::SCHEDULE; CREATE OR REPLACE SECRET my_s (TYPE S3, KEY_ID 'AKIA', SECRET 'super-secret-sql-cred');", "/", "")
		require.NoError(t, err)
		var auditPayload string
		require.NoError(t, app.Sqlite.GetContext(ctx, &auditPayload, `SELECT payload FROM audit_log WHERE action = 'create_task' ORDER BY id DESC LIMIT 1`))
		assert.NotContains(t, auditPayload, "super-secret-sql-cred")
		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(auditPayload), &parsed))
		_, hasRawContent := parsed["content"]
		assert.False(t, hasRawContent, "raw task SQL content must not be stored in audit_log")
		assert.NotEmpty(t, parsed["contentSha256"])

		// 4. AuditLogRetentionSet=true with 0 disables audit log pruning
		app.AuditLogRetention = 0
		app.AuditLogRetentionSet = true
		_, err = app.Sqlite.ExecContext(ctx, `UPDATE audit_log SET created_at = $1`, time.Now().UTC().Add(-90*24*time.Hour))
		require.NoError(t, err)
		app.runPeriodicCleanup(ctx)
		var auditCount int
		require.NoError(t, app.Sqlite.GetContext(ctx, &auditCount, `SELECT COUNT(*) FROM audit_log`))
		assert.Greater(t, auditCount, 0, "explicit --audit-log-retention 0 must keep audit_log rows")
	}

	t.Run("sqlite_direct", func(t *testing.T) {
		runForApp(t, setupDirectSQLiteApp(t))
	})
	if !testing.Short() {
		connStr, pgCleanup := setupPostgresContainer(t)
		t.Cleanup(pgCleanup)
		t.Run("postgres", func(t *testing.T) {
			runForApp(t, newTestPostgresApp(t, connStr, "sched_"+cuid2.Generate()[:8], "node-sched", ""))
		})
	}
}

func TestFailClosedSyncLoginRequiredAndJWTSigningKey(t *testing.T) {
	ctx := context.Background()
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	require.NoError(t, InitStateDB(sdb))
	// Close DB to force query error
	require.NoError(t, sdb.Close())

	pgLikeApp := &App{
		StateBackend: StateBackendPostgres,
		Sqlite:       sdb,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	// SyncLoginRequired must fail CLOSED (true) on DB error
	assert.True(t, pgLikeApp.SyncLoginRequired(ctx))

	// GetJWTSigningKey must reject empty HS256 secret when login is required
	_, err = pgLikeApp.GetJWTSigningKey(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "JWT signing secret")
}

// TestRestoredSnapshotSQLitePlusNATSDeltaReplayMigration verifies the exact scenario where a node
// starts with a SQLite DB restored from an S3 snapshot (with consumer_state.last_processed_stream_seq = N)
// and replays only the remaining NATS events (N+1..M) onto that snapshot before migrating to
// direct SQLite (--no-nats) or PostgreSQL (--postgres).
func TestRestoredSnapshotSQLitePlusNATSDeltaReplayMigration(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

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

	_, err = js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:     "shaper-state",
		Subjects: []string{"shaper.state.>"},
		Storage:  jetstream.FileStorage,
	})
	require.NoError(t, err)
	_, err = js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:     "shaper-task-results",
		Subjects: []string{"shaper.task-results.>"},
		Storage:  jetstream.FileStorage,
	})
	require.NoError(t, err)
	cfgKV, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: "shaper-config",
	})
	require.NoError(t, err)
	_, err = cfgKV.Put(ctx, CONFIG_KEY_JWT_SECRET, []byte("snapshot-jwt-secret-value"))
	require.NoError(t, err)

	now := time.Now().UTC()

	// Publish 4 state events to NATS:
	// Seq 1 & 2 were already captured in the S3 snapshot; Seq 3 & 4 happened AFTER the snapshot.
	ev1, _ := json.Marshal(CreateUserPayload{ID: "u-snap", Email: "snap@example.com", Name: "Snap Admin", PasswordHash: "h1", Timestamp: now.Add(-2 * time.Hour)})
	ack1, err := js.Publish(ctx, "shaper.state.create_user", ev1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), ack1.Sequence)

	ev2, _ := json.Marshal(CreateDashboardPayload{ID: "d-snap", Path: "/", Name: "Before Snapshot", Content: "SELECT 1", Timestamp: now.Add(-90 * time.Minute), CreatedBy: "user:u-snap"})
	ack2, err := js.Publish(ctx, "shaper.state.create_dashboard", ev2)
	require.NoError(t, err)
	require.Equal(t, uint64(2), ack2.Sequence)

	// Post-snapshot events (Seq 3, 4, 5): update existing dashboard, create new dashboard, create active session
	ev3, _ := json.Marshal(UpdateDashboardContentPayload{ID: "d-snap", Content: "SELECT 2 AS updated_after_snapshot", TimeStamp: now.Add(-10 * time.Minute), UpdatedBy: "user:u-snap"})
	_, err = js.Publish(ctx, "shaper.state.update_dashboard_content", ev3)
	require.NoError(t, err)

	ev4, _ := json.Marshal(CreateDashboardPayload{ID: "d-delta", Path: "/", Name: "After Snapshot", Content: "SELECT 42", Timestamp: now.Add(-5 * time.Minute), CreatedBy: "user:u-snap"})
	_, err = js.Publish(ctx, "shaper.state.create_dashboard", ev4)
	require.NoError(t, err)

	ev5, _ := json.Marshal(CreateSessionPayload{ID: "sess-active", UserID: "u-snap", Hash: "sh", Salt: "ss", Timestamp: now.Add(-2 * time.Minute)})
	_, err = js.Publish(ctx, "shaper.state.create_session", ev5)
	require.NoError(t, err)

	// Also publish a task result for a deleted task to verify it is NOT resurrected during drain
	trDel, _ := json.Marshal(TaskResultPayload{TaskID: "deleted-task", StartedAt: now, Success: true, NextRunType: "single"})
	_, err = js.Publish(ctx, "shaper.task-results.deleted-task", trDel)
	require.NoError(t, err)

	// Build a SQLite DB simulating a restored S3 snapshot at seq=2 (including an older dashboard
	// whose original NATS create event was already pruned by NATS retention).
	snapDB, err := sqlx.Open("sqlite", SQLiteDSN(filepath.Join(tmpDir, "restored_snapshot.sqlite")))
	require.NoError(t, err)
	defer snapDB.Close()
	require.NoError(t, InitStateDB(snapDB))

	_, err = snapDB.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES ('u-snap', 'snap@example.com', 'Snap Admin', 'h1', ?, ?)`, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	require.NoError(t, err)
	_, err = snapDB.Exec(`INSERT INTO apps (id, name, content, type, created_at, updated_at) VALUES ('d-ancient', 'Only In Snapshot', 'SELECT 0', 'dashboard', ?, ?)`, now.Add(-48*time.Hour), now.Add(-48*time.Hour))
	require.NoError(t, err)
	_, err = snapDB.Exec(`INSERT INTO apps (id, name, content, type, created_at, updated_at) VALUES ('d-snap', 'Before Snapshot', 'SELECT 1', 'dashboard', ?, ?)`, now.Add(-90*time.Minute), now.Add(-90*time.Minute))
	require.NoError(t, err)
	_, err = snapDB.Exec(`INSERT INTO consumer_state (name, last_processed_stream_seq, updated_at) VALUES (?, 2, ?)`, INTERNAL_STATE_CONSUMER_NAME, now.Add(-89*time.Minute))
	require.NoError(t, err)

	// Drain NATS delta onto the restored snapshot SQLite
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	kvHandle, err := DrainNATSToSQLite(ctx, nc, snapDB, NATSDrainConfig{
		Logger:                   logger,
		NodeID:                   "node-snap-mig",
		TargetBackend:            StateBackendSQLite,
		StateStreamName:          "shaper-state",
		StateSubjectPrefix:       "shaper.state.",
		TaskResultsStreamName:    "shaper-task-results",
		TaskResultsSubjectPrefix: "shaper.task-results.",
		ConfigKVBucketName:       "shaper-config",
		AuditLogRetention:        DefaultAuditLogRetention,
		SessionExp:               24 * time.Hour,
	})
	require.NoError(t, err)
	require.NotNil(t, kvHandle)

	// Verify snapshot-only row survived, snapshot row received delta update, post-snapshot row arrived,
	// active session survived (not wiped by zero SessionExp), and deleted task was NOT resurrected.
	var ancientName, snapContent, deltaName string
	require.NoError(t, snapDB.Get(&ancientName, `SELECT name FROM apps WHERE id = 'd-ancient'`))
	assert.Equal(t, "Only In Snapshot", ancientName)

	require.NoError(t, snapDB.Get(&snapContent, `SELECT content FROM apps WHERE id = 'd-snap'`))
	assert.Equal(t, "SELECT 2 AS updated_after_snapshot", snapContent)

	require.NoError(t, snapDB.Get(&deltaName, `SELECT name FROM apps WHERE id = 'd-delta'`))
	assert.Equal(t, "After Snapshot", deltaName)

	var sessCount int
	require.NoError(t, snapDB.Get(&sessCount, `SELECT COUNT(*) FROM sessions WHERE id = 'sess-active'`))
	assert.Equal(t, 1, sessCount, "active session must be preserved during NATS replay")

	var ghostTaskRuns int
	require.NoError(t, snapDB.Get(&ghostTaskRuns, `SELECT COUNT(*) FROM task_runs WHERE task_id = 'deleted-task'`))
	assert.Equal(t, 0, ghostTaskRuns, "deleted task results must not be resurrected into task_runs")

	var lastSeq uint64
	require.NoError(t, snapDB.Get(&lastSeq, `SELECT last_processed_stream_seq FROM consumer_state WHERE name = ?`, INTERNAL_STATE_CONSUMER_NAME))
	assert.Equal(t, uint64(5), lastSeq)

	// Verify legacy local DuckDB WAL check works without mutating original files
	walDuckPath := filepath.Join(tmpDir, "uncheckpointed.duckdb")
	conn, err := duckdb.NewConnector(walDuckPath, nil)
	require.NoError(t, err)
	rawDuck := sql.OpenDB(conn)
	_, err = rawDuck.Exec(`SET checkpoint_threshold = '10GB'; CREATE TABLE wal_only_tbl (id INT); INSERT INTO wal_only_tbl VALUES (1);`)
	require.NoError(t, err)
	// Even if DuckDB checkpoints on close, simulate presence of a .wal sidecar file as well.
	_ = rawDuck.Close()
	if _, statErr := os.Stat(walDuckPath + ".wal"); os.IsNotExist(statErr) {
		require.NoError(t, os.WriteFile(walDuckPath+".wal", []byte{}, 0600))
	}
	err = CheckLegacyLocalDuckDBForPostgresMigration(ctx, walDuckPath, "_shaper")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "wal_only_tbl")

	// When not in short mode, also verify migrating that snapshot+delta SQLite cleanly into Postgres
	// (including sanitizing a dangling folder_id and orphaned session).
	if !testing.Short() {
		connStr, pgCleanup := setupPostgresContainer(t)
		defer pgCleanup()
		pgDB, _, err := OpenPostgres(ctx, connStr, "snap_mig")
		require.NoError(t, err)
		defer pgDB.Close()
		require.NoError(t, InitStateDB(pgDB))

		// Inject a dangling folder_id and an orphaned session into snapDB (with FK off) to verify sanitizer
		_, err = snapDB.Exec(`PRAGMA foreign_keys = off`)
		require.NoError(t, err)
		_, err = snapDB.Exec(`INSERT INTO apps (id, folder_id, name, content, type, created_at, updated_at) VALUES ('d-orphan-folder', 'missing-folder', 'Orphaned', 'SELECT 1', 'dashboard', ?, ?)`, now, now)
		require.NoError(t, err)
		_, err = snapDB.Exec(`INSERT INTO sessions (id, user_id, hash, salt, created_at) VALUES ('sess-orphan', 'missing-user', 'h', 's', ?)`, now)
		require.NoError(t, err)
		_, err = snapDB.Exec(`PRAGMA foreign_keys = on`)
		require.NoError(t, err)

		migrated, err := MigrateSQLiteToPostgres(ctx, pgDB, snapDB, "node-snap-mig", logger)
		require.NoError(t, err)
		assert.True(t, migrated)

		var pgAppCount, pgSessCount int
		require.NoError(t, pgDB.Get(&pgAppCount, `SELECT COUNT(*) FROM apps`))
		require.NoError(t, pgDB.Get(&pgSessCount, `SELECT COUNT(*) FROM sessions`))
		assert.Equal(t, 4, pgAppCount)
		assert.Equal(t, 1, pgSessCount, "orphaned session should be skipped while valid session migrates")

		var orphanFolderID *string
		require.NoError(t, pgDB.Get(&orphanFolderID, `SELECT folder_id FROM apps WHERE id = 'd-orphan-folder'`))
		assert.Nil(t, orphanFolderID, "dangling folder_id should be sanitized to NULL")

		require.NoError(t, WriteNATSMigratedMarker(ctx, kvHandle, StateBackendPostgres, "node-snap-mig", logger))
		// Attempting a second DrainNATSToSQLite against already-migrated NATS must fail!
		_, err = DrainNATSToSQLite(ctx, nc, snapDB, NATSDrainConfig{
			Logger:             logger,
			ConfigKVBucketName: "shaper-config",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already been migrated")
	}
}
