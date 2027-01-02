// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"shaper/server/util"
	"strings"
	"time"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// MigrationMarker is persisted in both NATS ConfigKV (as "migrated-to") and the target DB's
// kv_store (as "migrated-from-nats") to prevent split-brain and redundant migrations.
type MigrationMarker struct {
	Backend    StateBackend `json:"backend"`
	MigratedAt time.Time    `json:"migratedAt"`
	NodeID     string       `json:"nodeId"`
}

// CheckNATSMigrated checks NATS ConfigKV for a "migrated-to" marker and returns an error if
// the NATS store has already been migrated to another backend.
func CheckNATSMigrated(ctx context.Context, configKV jetstream.KeyValue) error {
	if configKV == nil {
		return nil
	}
	entry, err := configKV.Get(ctx, CONFIG_KEY_MIGRATED_TO)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil
		}
		return fmt.Errorf("failed to check NATS migration marker: %w", err)
	}
	var marker MigrationMarker
	if err := json.Unmarshal(entry.Value(), &marker); err != nil {
		return fmt.Errorf("this NATS store has already been migrated to another backend; do not start Shaper in NATS mode")
	}
	return fmt.Errorf("this NATS store has already been migrated to %s at %s (by node %s); start Shaper with --postgres or --no-nats instead",
		marker.Backend, marker.MigratedAt.UTC().Format(time.RFC3339), marker.NodeID)
}

// HasLocalNATSData reports whether an embedded JetStream store exists under natsDir.
func HasLocalNATSData(natsDir string) bool {
	if natsDir == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(natsDir, "jetstream"))
	if err != nil {
		return false
	}
	return info.IsDir()
}

// NATSDrainConfig configures draining pending NATS state, KV, and audit data into SQLite.
type NATSDrainConfig struct {
	Logger                   *slog.Logger
	NodeID                   string
	TargetBackend            StateBackend
	StateStreamName          string
	StateSubjectPrefix       string
	TaskResultsStreamName    string
	TaskResultsSubjectPrefix string
	ConfigKVBucketName       string
	AuditLogRetention        time.Duration
	AuditLogRetentionSet     bool
	SessionExp               time.Duration
	JWTSecretStatic          bool
}

// DrainNATSToSQLite drains any unapplied state and task-result messages from NATS into sqliteDbx,
// copies the dynamic JWT secret from NATS ConfigKV into kv_store, and imports recent state events
// into audit_log with secrets stripped. It returns the NATS ConfigKV handle so the caller can write
// the "migrated-to" marker after the final target DB transaction commits.
func DrainNATSToSQLite(ctx context.Context, nc *nats.Conn, sqliteDbx *sqlx.DB, cfg NATSDrainConfig) (jetstream.KeyValue, error) {
	if err := InitStateDB(sqliteDbx); err != nil {
		return nil, fmt.Errorf("failed to initialize sqlite for NATS drain: %w", err)
	}

	js, err := jetstream.New(nc)
	if err != nil {
		return nil, fmt.Errorf("failed to create JetStream client for migration: %w", err)
	}

	// 0. Check NATS ConfigKV first to prevent re-migrating an already-migrated NATS cluster.
	var configKV jetstream.KeyValue
	kv, err := js.KeyValue(ctx, cfg.ConfigKVBucketName)
	if err != nil {
		if !errors.Is(err, jetstream.ErrBucketNotFound) {
			return nil, fmt.Errorf("failed to access NATS config KV %q: %w", cfg.ConfigKVBucketName, err)
		}
	} else {
		configKV = kv
		if err := CheckNATSMigrated(ctx, configKV); err != nil {
			return nil, err
		}
	}

	sessionExp := cfg.SessionExp
	if sessionExp <= 0 {
		sessionExp = 30 * 24 * time.Hour
	}

	// Build a minimal App for replaying state handlers into SQLite (NoTasks=true so no timers/executions run).
	replayApp := &App{
		Sqlite:             sqliteDbx,
		Logger:             cfg.Logger,
		NoTasks:            true,
		SessionExp:         sessionExp,
		StateSubjectPrefix: cfg.StateSubjectPrefix,
		TaskTimers:         make(map[string]*time.Timer),
		LoginRequired:      true, // avoid calling LoadJWTSecret during replay
		runtime:            &appRuntime{},
	}
	replayApp.SetLoginRequired(true)

	retention := cfg.AuditLogRetention
	if !cfg.AuditLogRetentionSet && retention == 0 {
		retention = DefaultAuditLogRetention
	}

	// 1. Drain state stream into SQLite & capture recent audit entries
	stream, err := js.Stream(ctx, cfg.StateStreamName)
	if err != nil {
		if !errors.Is(err, jetstream.ErrStreamNotFound) {
			return nil, fmt.Errorf("failed to access NATS state stream %q: %w", cfg.StateStreamName, err)
		}
	} else {
		info := stream.CachedInfo()
		if info != nil && info.State.Msgs > 0 {
			startSeq, err := getConsumerStartSeq(ctx, replayApp, INTERNAL_STATE_CONSUMER_NAME)
			if err != nil {
				return nil, fmt.Errorf("failed to read state consumer sequence: %w", err)
			}
			if startSeq <= info.State.LastSeq {
				if cfg.Logger != nil {
					cfg.Logger.Info("Draining pending NATS state messages",
						slog.Uint64("from_seq", startSeq), slog.Uint64("to_seq", info.State.LastSeq))
				}
				if err := drainStream(ctx, stream, startSeq, info.State.LastSeq, func(msg jetstream.Msg) error {
					return replayApp.handleStateChecked(msg)
				}); err != nil {
					return nil, fmt.Errorf("failed to drain NATS state stream: %w", err)
				}
			}

			// Import recent state events into audit_log if audit_log is currently empty
			var auditCount int
			if err := sqliteDbx.GetContext(ctx, &auditCount, `SELECT COUNT(*) FROM audit_log`); err == nil && auditCount == 0 {
				var cutoff time.Time
				if retention > 0 {
					cutoff = time.Now().UTC().Add(-retention)
				}
				if err := importStateStreamAuditLog(ctx, stream, sqliteDbx, cfg.StateSubjectPrefix, cutoff, cfg.Logger); err != nil {
					if cfg.Logger != nil {
						cfg.Logger.Warn("Failed to import NATS state stream into audit_log (continuing migration)", slog.Any("error", err))
					}
				}
			}
		}
	}

	// 2. Drain task results stream into SQLite
	trStream, err := js.Stream(ctx, cfg.TaskResultsStreamName)
	if err != nil {
		if !errors.Is(err, jetstream.ErrStreamNotFound) {
			return nil, fmt.Errorf("failed to access NATS task results stream %q: %w", cfg.TaskResultsStreamName, err)
		}
	} else {
		info := trStream.CachedInfo()
		if info != nil && info.State.Msgs > 0 {
			startSeq, err := getConsumerStartSeq(ctx, replayApp, INTERNAL_TASK_RESULTS_CONSUMER_NAME)
			if err != nil {
				return nil, fmt.Errorf("failed to read task results consumer sequence: %w", err)
			}
			if startSeq <= info.State.LastSeq {
				if err := drainStream(ctx, trStream, startSeq, info.State.LastSeq, func(msg jetstream.Msg) error {
					var payload TaskResultPayload
					if err := json.Unmarshal(msg.Data(), &payload); err != nil {
						return fmt.Errorf("failed to unmarshal task result payload: %w", err)
					}
					// Skip results for tasks that have since been deleted so we never resurrect orphan task_runs.
					var taskExists bool
					if err := sqliteDbx.GetContext(ctx, &taskExists, `SELECT EXISTS(SELECT 1 FROM apps WHERE id = $1 AND type = 'task')`, payload.TaskID); err != nil {
						return fmt.Errorf("failed to check task existence for %s: %w", payload.TaskID, err)
					}
					if taskExists {
						trackTaskRun(replayApp, ctx, payload)
					}
					if meta, err := msg.Metadata(); err == nil {
						if err := trackConsumerState(replayApp, INTERNAL_TASK_RESULTS_CONSUMER_NAME, meta.Sequence.Stream); err != nil {
							return err
						}
					}
					_ = msg.Ack()
					return nil
				}); err != nil {
					return nil, fmt.Errorf("failed to drain NATS task results stream: %w", err)
				}
			}
		}
	}

	// Normalize any legacy local-timezone task_runs timestamps in SQLite to UTC so text comparison works cleanly.
	if err := NormalizeSQLiteTaskRunsTimestamps(ctx, sqliteDbx); err != nil {
		return nil, fmt.Errorf("failed to normalize task_runs timestamps: %w", err)
	}

	// 3. Copy dynamic JWT secret from NATS ConfigKV into SQLite kv_store
	if configKV != nil && !cfg.JWTSecretStatic {
		if _, existingErr := dbKVGet(ctx, sqliteDbx, KVBucketConfig, CONFIG_KEY_JWT_SECRET); errors.Is(existingErr, ErrKVKeyNotFound) {
			entry, err := configKV.Get(ctx, CONFIG_KEY_JWT_SECRET)
			if err != nil {
				if !errors.Is(err, jetstream.ErrKeyNotFound) {
					return nil, fmt.Errorf("failed to read JWT secret from NATS ConfigKV: %w", err)
				}
			} else if len(entry.Value()) > 0 {
				if err := dbKVPut(ctx, sqliteDbx, KVBucketConfig, CONFIG_KEY_JWT_SECRET, entry.Value(), 0); err != nil {
					return nil, fmt.Errorf("failed to copy JWT secret into kv_store: %w", err)
				}
				if cfg.Logger != nil {
					cfg.Logger.Info("Migrated JWT secret from NATS ConfigKV")
				}
			}
		}
	}

	// Ensure ConfigKV exists so WriteNATSMigratedMarker can record the "migrated-to" guard even
	// on NATS stores that used a static JWT secret and never previously created the ConfigKV bucket.
	if configKV == nil && cfg.ConfigKVBucketName != "" {
		kv, createErr := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
			Bucket: cfg.ConfigKVBucketName,
		})
		if createErr != nil {
			if cfg.Logger != nil {
				cfg.Logger.Warn("Failed to create NATS ConfigKV bucket for migration marker", slog.String("bucket", cfg.ConfigKVBucketName), slog.Any("error", createErr))
			}
		} else {
			configKV = kv
		}
	}

	return configKV, nil
}

// NormalizeSQLiteTaskRunsTimestamps converts any legacy local-timezone task_runs, apps, and
// folders timestamps in SQLite into canonical UTC format so string-based SQLite timestamp
// comparisons and ORDER BY updated_at sorting are accurate on non-UTC hosts.
func NormalizeSQLiteTaskRunsTimestamps(ctx context.Context, sqliteDbx *sqlx.DB) error {
	type trTS struct {
		TaskID    string     `db:"task_id"`
		LastRunAt *time.Time `db:"last_run_at"`
		NextRunAt *time.Time `db:"next_run_at"`
	}
	var rows []trTS
	if err := sqliteDbx.SelectContext(ctx, &rows, `SELECT task_id, last_run_at, next_run_at FROM task_runs`); err != nil {
		return err
	}
	for _, r := range rows {
		var lastUTC, nextUTC *time.Time
		if r.LastRunAt != nil {
			u := r.LastRunAt.UTC()
			lastUTC = &u
		}
		if r.NextRunAt != nil {
			u := r.NextRunAt.UTC()
			nextUTC = &u
		}
		if _, err := sqliteDbx.ExecContext(ctx,
			`UPDATE task_runs SET last_run_at = $1, next_run_at = $2 WHERE task_id = $3`,
			lastUTC, nextUTC, r.TaskID,
		); err != nil {
			return err
		}
	}

	type entityTS struct {
		ID        string    `db:"id"`
		CreatedAt time.Time `db:"created_at"`
		UpdatedAt time.Time `db:"updated_at"`
	}
	var appRows []entityTS
	if err := sqliteDbx.SelectContext(ctx, &appRows, `SELECT id, created_at, updated_at FROM apps`); err == nil {
		for _, r := range appRows {
			if _, err := sqliteDbx.ExecContext(ctx,
				`UPDATE apps SET created_at = $1, updated_at = $2 WHERE id = $3`,
				r.CreatedAt.UTC(), r.UpdatedAt.UTC(), r.ID,
			); err != nil {
				return err
			}
		}
	}
	var folderRows []entityTS
	if err := sqliteDbx.SelectContext(ctx, &folderRows, `SELECT id, created_at, updated_at FROM folders`); err == nil {
		for _, r := range folderRows {
			if _, err := sqliteDbx.ExecContext(ctx,
				`UPDATE folders SET created_at = $1, updated_at = $2 WHERE id = $3`,
				r.CreatedAt.UTC(), r.UpdatedAt.UTC(), r.ID,
			); err != nil {
				return err
			}
		}
	}
	return nil
}

func drainStream(ctx context.Context, stream jetstream.Stream, startSeq, lastSeq uint64, fn func(jetstream.Msg) error) error {
	if startSeq == 0 {
		startSeq = 1
	}
	consumer, err := stream.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{
		DeliverPolicy: jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:   startSeq,
	})
	if err != nil {
		return err
	}
	for {
		batch, err := consumer.FetchNoWait(256)
		if err != nil {
			return err
		}
		count := 0
		var maxSeq uint64
		for msg := range batch.Messages() {
			count++
			if meta, err := msg.Metadata(); err == nil && meta.Sequence.Stream > maxSeq {
				maxSeq = meta.Sequence.Stream
			}
			if err := fn(msg); err != nil {
				return err
			}
		}
		if err := batch.Error(); err != nil && !errors.Is(err, jetstream.ErrNoMessages) {
			return err
		}
		if count == 0 || maxSeq >= lastSeq {
			return nil
		}
	}
}

func importStateStreamAuditLog(ctx context.Context, stream jetstream.Stream, sqliteDbx *sqlx.DB, subjectPrefix string, cutoff time.Time, logger *slog.Logger) error {
	cfg := jetstream.OrderedConsumerConfig{
		DeliverPolicy: jetstream.DeliverAllPolicy,
	}
	if !cutoff.IsZero() {
		cfg.DeliverPolicy = jetstream.DeliverByStartTimePolicy
		cfg.OptStartTime = &cutoff
	}
	consumer, err := stream.OrderedConsumer(ctx, cfg)
	if err != nil {
		return err
	}
	tx, err := sqliteDbx.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	imported := 0
	for {
		batch, err := consumer.FetchNoWait(256)
		if err != nil {
			return err
		}
		count := 0
		for msg := range batch.Messages() {
			count++
			action := strings.TrimPrefix(msg.Subject(), subjectPrefix)
			ts := time.Now().UTC()
			if meta, err := msg.Metadata(); err == nil {
				ts = meta.Timestamp.UTC()
			}
			if err := insertAuditLogTx(ctx, tx, action, "", msg.Data(), ts); err != nil {
				return err
			}
			imported++
		}
		if err := batch.Error(); err != nil && !errors.Is(err, jetstream.ErrNoMessages) {
			return err
		}
		if count == 0 {
			break
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if imported > 0 && logger != nil {
		logger.Info("Imported recent NATS state events into audit_log", slog.Int("count", imported))
	}
	return nil
}

// WriteNATSMigratedMarker writes the "migrated-to" marker to NATS ConfigKV after migration commits.
func WriteNATSMigratedMarker(ctx context.Context, configKV jetstream.KeyValue, backend StateBackend, nodeID string, logger *slog.Logger) error {
	if configKV == nil {
		return nil
	}
	marker := MigrationMarker{
		Backend:    backend,
		MigratedAt: time.Now().UTC(),
		NodeID:     nodeID,
	}
	b, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	var putErr error
	for attempt := 0; attempt < 2; attempt++ {
		if _, putErr = configKV.Put(ctx, CONFIG_KEY_MIGRATED_TO, b); putErr == nil {
			return nil
		}
		if attempt == 0 {
			select {
			case <-ctx.Done():
				break
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	if logger != nil {
		logger.Warn("Failed to write migrated-to marker in NATS ConfigKV", slog.Any("error", putErr))
	}
	return putErr
}

// MarkDBMigratedFromNATS persists the migration marker in the target state DB's kv_store.
func MarkDBMigratedFromNATS(ctx context.Context, db *sqlx.DB, backend StateBackend, nodeID string) error {
	marker := MigrationMarker{
		Backend:    backend,
		MigratedAt: time.Now().UTC(),
		NodeID:     nodeID,
	}
	b, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	return dbKVPut(ctx, db, KVBucketConfig, CONFIG_KEY_MIGRATED_FROM_NATS, b, 0)
}

// IsDBMigratedFromNATS reports whether the target DB already records a completed NATS migration.
func IsDBMigratedFromNATS(ctx context.Context, db *sqlx.DB) bool {
	_, err := dbKVGet(ctx, db, KVBucketConfig, CONFIG_KEY_MIGRATED_FROM_NATS)
	return err == nil
}

// SQLiteHasExistingData reports whether the SQLite state database contains any existing
// application data (users, apps, folders, api_keys, or a persisted dynamic JWT secret).
func SQLiteHasExistingData(ctx context.Context, sqliteDbx *sqlx.DB) (bool, error) {
	var hasData bool
	err := sqliteDbx.GetContext(ctx, &hasData, `
		SELECT EXISTS(SELECT 1 FROM users)
		    OR EXISTS(SELECT 1 FROM apps)
		    OR EXISTS(SELECT 1 FROM folders)
		    OR EXISTS(SELECT 1 FROM api_keys)
		    OR EXISTS(SELECT 1 FROM kv_store WHERE bucket = 'config' AND key = 'jwt-secret')
	`)
	return hasData, err
}

// PostgresHasDataOrMigrated reports whether the Postgres state database already has a migration
// marker or any existing application data (users, apps, folders, api_keys).
func PostgresHasDataOrMigrated(ctx context.Context, pgDbx *sqlx.DB) (bool, error) {
	if IsDBMigratedFromNATS(ctx, pgDbx) {
		return true, nil
	}
	var pgHasData bool
	err := pgDbx.GetContext(ctx, &pgHasData, `
		SELECT EXISTS(SELECT 1 FROM users)
		    OR EXISTS(SELECT 1 FROM apps)
		    OR EXISTS(SELECT 1 FROM folders)
		    OR EXISTS(SELECT 1 FROM api_keys)
	`)
	return pgHasData, err
}

// CheckTasksForDirectMigration verifies that no existing tasks use SCHEDULE_ALL, which is not supported
// by the direct DB backends. target is a human-readable name of the migration target (e.g. "Postgres").
func CheckTasksForDirectMigration(ctx context.Context, sqliteDbx *sqlx.DB, target string) error {
	type taskCheckRow struct {
		ID          string `db:"id"`
		Name        string `db:"name"`
		Content     string `db:"content"`
		NextRunType string `db:"next_run_type"`
	}
	var rows []taskCheckRow
	err := sqliteDbx.SelectContext(ctx, &rows, `
		SELECT a.id, a.name, a.content, COALESCE(t.next_run_type, '') AS next_run_type
		FROM apps a
		LEFT JOIN task_runs t ON t.task_id = a.id
		WHERE a.type = 'task'
	`)
	if err != nil {
		return fmt.Errorf("failed to inspect existing tasks for migration: %w", err)
	}

	var offending []string
	for _, r := range rows {
		if r.NextRunType == "all" || containsScheduleAllToken(r.Content) {
			offending = append(offending, fmt.Sprintf("%s (%s)", r.Name, r.ID))
		}
	}
	if len(offending) > 0 {
		return fmt.Errorf("cannot migrate to %s because the following tasks use SCHEDULE_ALL (which is not supported without NATS). Change or delete these tasks before migrating: %s", target, strings.Join(offending, ", "))
	}
	return nil
}

// CheckTasksForPostgresLocalWrites verifies that no existing non-init tasks in sqliteDbx write to
// local DuckDB when migrating to Postgres with a local/:memory: DuckDB DSN. Remote catalogs
// attached in initSQL or in existing init tasks are recognized as remote targets.
func CheckTasksForPostgresLocalWrites(ctx context.Context, sqliteDbx *sqlx.DB, duckDBDSN string, initSQL string) error {
	if IsRemoteDuckDBDSN(duckDBDSN) {
		return nil
	}
	type taskCheckRow struct {
		ID          string `db:"id"`
		Name        string `db:"name"`
		Content     string `db:"content"`
		NextRunType string `db:"next_run_type"`
	}
	var rows []taskCheckRow
	err := sqliteDbx.SelectContext(ctx, &rows, `
		SELECT a.id, a.name, a.content, COALESCE(t.next_run_type, '') AS next_run_type
		FROM apps a
		LEFT JOIN task_runs t ON t.task_id = a.id
		WHERE a.type = 'task'
	`)
	if err != nil {
		return fmt.Errorf("failed to inspect existing tasks for Postgres migration: %w", err)
	}
	if len(rows) == 0 {
		return nil
	}

	localCatalog := "memory"
	localCatalogs := map[string]bool{"memory": true, "system": true, "main": true}
	baseRemote := make(map[string]bool)

	collectRemoteAliases := func(sqlText string) {
		if strings.TrimSpace(sqlText) == "" {
			return
		}
		clean := util.StripSQLComments(sqlText)
		stmts, err := util.SplitSQLQueries(clean)
		if err != nil {
			return
		}
		for _, s := range stmts {
			trimmed := strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(s))
			if matchesPrefix(strings.ToUpper(trimmed), []string{"EXPLAIN"}) {
				trimmed = unwrapExplainStatement(trimmed)
			}
			if matchesPrefix(strings.ToUpper(trimmed), []string{"ATTACH"}) {
				if alias, _, aErr := validateTaskAttachForPostgres(trimmed, localCatalogs, DefaultPostgresSchema); aErr == nil && alias != "" {
					baseRemote[strings.ToLower(alias)] = true
				}
			}
		}
	}

	collectRemoteAliases(initSQL)
	isInitRow := func(r taskCheckRow) bool {
		if r.NextRunType == "init" {
			return true
		}
		stripped := strings.ToUpper(stripStringsAndComments(r.Content))
		return strings.Contains(stripped, "'INIT'::SCHEDULE") || strings.Contains(r.Content, "'init'::SCHEDULE") || strings.Contains(strings.ToLower(r.Content), "'init'::schedule")
	}
	for _, r := range rows {
		if isInitRow(r) {
			collectRemoteAliases(r.Content)
		}
	}

	var offending []string
	for _, r := range rows {
		if isInitRow(r) {
			continue
		}
		clean := util.StripSQLComments(r.Content)
		stmts, err := util.SplitSQLQueries(clean)
		if err != nil {
			continue
		}
		remoteCatalogs := make(map[string]bool, len(baseRemote))
		for k, v := range baseRemote {
			remoteCatalogs[k] = v
		}
		currentCatalog := localCatalog
		writesLocal := false
		for _, s := range stmts {
			trimmed := strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(s))
			if trimmed == "" {
				continue
			}
			upper := strings.ToUpper(trimmed)
			unwrapped := trimmed
			wasExplain := false
			if matchesPrefix(upper, []string{"EXPLAIN"}) {
				wasExplain = true
				unwrapped = unwrapExplainStatement(trimmed)
			}
			unwrappedUpper := strings.ToUpper(unwrapped)
			if matchesPrefix(unwrappedUpper, []string{"ATTACH"}) {
				if wasExplain {
					writesLocal = true
					break
				}
				alias, _, aErr := validateTaskAttachForPostgres(unwrapped, localCatalogs, DefaultPostgresSchema)
				if aErr != nil {
					writesLocal = true
					break
				}
				if alias != "" {
					remoteCatalogs[strings.ToLower(alias)] = true
				}
				continue
			}
			if matchesPrefix(unwrappedUpper, []string{"DETACH"}) {
				if wasExplain {
					writesLocal = true
					break
				}
				if alias := parseDetachAlias(unwrapped); alias != "" {
					la := strings.ToLower(alias)
					delete(remoteCatalogs, la)
					if currentCatalog == la {
						currentCatalog = localCatalog
					}
				}
				continue
			}
			if matchesPrefix(unwrappedUpper, []string{"USE"}) {
				if wasExplain {
					writesLocal = true
					break
				}
				rest := strings.TrimSpace(unwrapped[len("USE"):])
				if tok, _, uErr := readQualifiedIdentifier(rest); uErr == nil && len(tok) > 0 {
					cand := strings.ToLower(tok[0])
					if cand == "temp" {
						currentCatalog = "temp"
					} else if remoteCatalogs[cand] && !localCatalogs[cand] {
						currentCatalog = cand
					} else {
						currentCatalog = localCatalog
					}
				}
				continue
			}
			target, isWrite := extractWriteTarget(trimmed)
			if !isWrite {
				continue
			}
			targetCatalog := resolveWriteTargetCatalog(target, currentCatalog, localCatalog, remoteCatalogs, localCatalogs)
			if targetCatalog != "temp" && (targetCatalog == "" || localCatalogs[targetCatalog] || !remoteCatalogs[targetCatalog]) {
				writesLocal = true
				break
			}
		}
		if writesLocal {
			offending = append(offending, fmt.Sprintf("%s (%s)", r.Name, r.ID))
		}
	}
	if len(offending) > 0 {
		return fmt.Errorf("cannot migrate to Postgres because the following tasks write to local DuckDB (which is not supported in multi-node Postgres mode). Update them to target a remote database or delete them before migrating: %s", strings.Join(offending, ", "))
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// CheckLegacyLocalDuckDBForPostgresMigration opens a legacy local DuckDB file without mutating
// the original and returns an error if it contains user tables (views created by init-sql are allowed).
// If an uncheckpointed .wal file is present, it copies both files to a temporary directory first so
// DuckDB can replay the WAL cleanly during inspection.
func CheckLegacyLocalDuckDBForPostgresMigration(ctx context.Context, duckdbPath string, deprecatedSchema string) error {
	if duckdbPath == "" || duckdbPath == ":memory:" || IsRemoteDuckDBDSN(duckdbPath) {
		return nil
	}
	if _, err := os.Stat(duckdbPath); os.IsNotExist(err) {
		return nil
	}

	openDSN := duckdbPath + "?access_mode=READ_ONLY"
	if _, walErr := os.Stat(duckdbPath + ".wal"); walErr == nil {
		tmpDir, err := os.MkdirTemp("", "shaper-duckdb-check-*")
		if err != nil {
			return fmt.Errorf("failed to create temp dir for DuckDB WAL check: %w", err)
		}
		defer os.RemoveAll(tmpDir)
		tmpDB := filepath.Join(tmpDir, filepath.Base(duckdbPath))
		if err := copyFile(duckdbPath, tmpDB); err != nil {
			return fmt.Errorf("failed to copy local DuckDB for WAL check: %w", err)
		}
		if err := copyFile(duckdbPath+".wal", tmpDB+".wal"); err != nil {
			return fmt.Errorf("failed to copy local DuckDB WAL for check: %w", err)
		}
		openDSN = tmpDB
	}

	connector, err := duckdb.NewConnector(openDSN, nil)
	if err != nil {
		return fmt.Errorf("failed to open existing local DuckDB %s for migration check: %w", duckdbPath, err)
	}
	sqlDB := sql.OpenDB(connector)
	defer sqlDB.Close()
	dbx := sqlx.NewDb(sqlDB, "duckdb")

	type tblRow struct {
		Schema string `db:"schema_name"`
		Name   string `db:"table_name"`
	}
	var tables []tblRow
	if err := dbx.SelectContext(ctx, &tables, `SELECT schema_name, table_name FROM duckdb_tables() WHERE NOT internal`); err != nil {
		return fmt.Errorf("failed to inspect local DuckDB tables: %w", err)
	}

	var userTables []string
	for _, t := range tables {
		if deprecatedSchema != "" && t.Schema == deprecatedSchema {
			continue
		}
		if t.Schema != "" && t.Schema != "main" {
			userTables = append(userTables, t.Schema+"."+t.Name)
		} else {
			userTables = append(userTables, t.Name)
		}
	}
	if len(userTables) > 0 {
		return fmt.Errorf("cannot migrate to Postgres because local DuckDB (%s) contains user tables that cannot be synced across nodes: %s (move data to a remote database or remove local tables before migrating)",
			duckdbPath, strings.Join(userTables, ", "))
	}
	return nil
}

// MigrateSQLiteToPostgres copies all state tables from sqliteDbx into pgDbx inside a single
// advisory-locked transaction when Postgres is empty. Returns (migrated, error).
func MigrateSQLiteToPostgres(ctx context.Context, pgDbx *sqlx.DB, sqliteDbx *sqlx.DB, nodeID string, logger *slog.Logger) (bool, error) {
	if IsDBMigratedFromNATS(ctx, pgDbx) {
		return false, nil
	}

	var currentSchema string
	if err := pgDbx.GetContext(ctx, &currentSchema, `SELECT COALESCE(current_schema(), $1)`, DefaultPostgresSchema); err != nil {
		currentSchema = DefaultPostgresSchema
	}

	tx, err := beginWriteTx(ctx, pgDbx, pgLockKeyForSchema(currentSchema, pgLockNameNATSMigration))
	if err != nil {
		return false, fmt.Errorf("failed to acquire postgres migration lock: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Re-check marker inside lock in case another node just finished migrating.
	var hasMarker bool
	if err := tx.GetContext(ctx, &hasMarker,
		`SELECT EXISTS(SELECT 1 FROM kv_store WHERE bucket = $1 AND key = $2)`,
		KVBucketConfig, CONFIG_KEY_MIGRATED_FROM_NATS,
	); err != nil {
		return false, fmt.Errorf("failed to check postgres migration marker: %w", err)
	}
	if hasMarker {
		return false, nil
	}

	// Check if Postgres already has data
	var pgHasData bool
	if err := tx.GetContext(ctx, &pgHasData, `
		SELECT EXISTS(SELECT 1 FROM users)
		    OR EXISTS(SELECT 1 FROM apps)
		    OR EXISTS(SELECT 1 FROM folders)
		    OR EXISTS(SELECT 1 FROM api_keys)
	`); err != nil {
		return false, fmt.Errorf("failed to check existing postgres data: %w", err)
	}

	// Check if SQLite has any data to migrate
	var sqliteHasData bool
	if err := sqliteDbx.GetContext(ctx, &sqliteHasData, `
		SELECT EXISTS(SELECT 1 FROM users)
		    OR EXISTS(SELECT 1 FROM apps)
		    OR EXISTS(SELECT 1 FROM folders)
		    OR EXISTS(SELECT 1 FROM api_keys)
		    OR EXISTS(SELECT 1 FROM kv_store WHERE bucket = 'config' AND key = 'jwt-secret')
	`); err != nil {
		return false, fmt.Errorf("failed to check existing sqlite data: %w", err)
	}

	if pgHasData {
		if sqliteHasData && logger != nil {
			logger.Warn("Both Postgres and local SQLite contain data; skipping automatic migration and using Postgres as-is.")
		}
		return false, nil
	}
	if !sqliteHasData {
		return false, nil
	}

	// Pre-flight check: reject SCHEDULE_ALL tasks before copying anything
	if err := CheckTasksForDirectMigration(ctx, sqliteDbx, "Postgres"); err != nil {
		return false, err
	}

	if logger != nil {
		logger.Info("Migrating state data from SQLite to Postgres...")
	}

	// 1. folders (topological parent-before-child order for self-referencing FK)
	validFolders, err := copyFoldersToPostgres(ctx, tx, sqliteDbx)
	if err != nil {
		return false, err
	}
	// 2. apps (sanitizing any dangling folder_id references)
	validTasks, err := copyAppsToPostgres(ctx, tx, sqliteDbx, validFolders)
	if err != nil {
		return false, err
	}
	// 3. api_keys
	if err := copyAPIKeysToPostgres(ctx, tx, sqliteDbx); err != nil {
		return false, err
	}
	// 4. users
	validUsers, err := copyUsersToPostgres(ctx, tx, sqliteDbx)
	if err != nil {
		return false, err
	}
	// 5. sessions (skipping any orphaned sessions referencing missing users)
	if err := copySessionsToPostgres(ctx, tx, sqliteDbx, validUsers); err != nil {
		return false, err
	}
	// 6. invites
	if err := copyInvitesToPostgres(ctx, tx, sqliteDbx); err != nil {
		return false, err
	}
	// 7. task_runs (skipping any orphaned rows whose task no longer exists)
	if err := copyTaskRunsToPostgres(ctx, tx, sqliteDbx, validTasks); err != nil {
		return false, err
	}
	// 8. kv_store (skipping expired entries)
	if err := copyKVStoreToPostgres(ctx, tx, sqliteDbx); err != nil {
		return false, err
	}
	// 9. audit_log
	if err := copyAuditLogToPostgres(ctx, tx, sqliteDbx); err != nil {
		return false, err
	}

	// 10. Write migration marker in Postgres kv_store
	marker := MigrationMarker{
		Backend:    StateBackendPostgres,
		MigratedAt: time.Now().UTC(),
		NodeID:     nodeID,
	}
	markerBytes, err := json.Marshal(marker)
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO kv_store (bucket, key, value, created_at, expires_at)
		 VALUES ($1, $2, $3, $4, NULL)
		 ON CONFLICT(bucket, key) DO UPDATE SET value = $3, created_at = $4, expires_at = NULL`,
		KVBucketConfig, CONFIG_KEY_MIGRATED_FROM_NATS, markerBytes, time.Now().UTC(),
	); err != nil {
		return false, fmt.Errorf("failed to write migration marker in postgres: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("failed to commit postgres migration transaction: %w", err)
	}

	if logger != nil {
		logger.Info("Successfully migrated state data from SQLite to Postgres. Local SQLite/NATS files were left untouched as a backup.")
	}
	return true, nil
}

func isSQLiteNoSuchTableErr(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "no such table")
}

func copyFoldersToPostgres(ctx context.Context, tx *sqlx.Tx, sqliteDbx *sqlx.DB) (map[string]bool, error) {
	type folderRow struct {
		ID             string    `db:"id"`
		ParentFolderID *string   `db:"parent_folder_id"`
		Name           string    `db:"name"`
		CreatedAt      time.Time `db:"created_at"`
		UpdatedAt      time.Time `db:"updated_at"`
		CreatedBy      *string   `db:"created_by"`
		UpdatedBy      *string   `db:"updated_by"`
	}
	var all []folderRow
	if err := sqliteDbx.SelectContext(ctx, &all, `SELECT id, parent_folder_id, name, created_at, updated_at, created_by, updated_by FROM folders`); err != nil {
		return nil, fmt.Errorf("failed to read folders from sqlite: %w", err)
	}
	inserted := make(map[string]bool, len(all))
	if len(all) == 0 {
		return inserted, nil
	}

	// Sort topologically (parents before children)
	ordered := make([]folderRow, 0, len(all))
	remaining := all
	for len(remaining) > 0 {
		var next []folderRow
		progressed := false
		for _, f := range remaining {
			if f.ParentFolderID == nil || inserted[*f.ParentFolderID] {
				ordered = append(ordered, f)
				inserted[f.ID] = true
				progressed = true
			} else {
				next = append(next, f)
			}
		}
		if !progressed {
			// Orphaned parent references or cycles: clear dangling parent_folder_id so FK insert succeeds.
			for _, f := range next {
				f.ParentFolderID = nil
				ordered = append(ordered, f)
				inserted[f.ID] = true
			}
			break
		}
		remaining = next
	}

	actualInserted := make(map[string]bool, len(ordered))
	for _, f := range ordered {
		if f.ParentFolderID != nil && !actualInserted[*f.ParentFolderID] {
			f.ParentFolderID = nil
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO folders (id, parent_folder_id, name, created_at, updated_at, created_by, updated_by)
			 VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT DO NOTHING`,
			f.ID, f.ParentFolderID, f.Name, f.CreatedAt.UTC(), f.UpdatedAt.UTC(), f.CreatedBy, f.UpdatedBy,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to copy folder %s to postgres: %w", f.ID, err)
		}
		if rowsAffected, _ := res.RowsAffected(); rowsAffected > 0 {
			actualInserted[f.ID] = true
		}
	}
	return actualInserted, nil
}

func copyAppsToPostgres(ctx context.Context, tx *sqlx.Tx, sqliteDbx *sqlx.DB, validFolders map[string]bool) (map[string]bool, error) {
	type appRow struct {
		ID             string     `db:"id"`
		Name           string     `db:"name"`
		Content        string     `db:"content"`
		CreatedAt      time.Time  `db:"created_at"`
		UpdatedAt      time.Time  `db:"updated_at"`
		CreatedBy      *string    `db:"created_by"`
		UpdatedBy      *string    `db:"updated_by"`
		Visibility     *string    `db:"visibility"`
		Type           string     `db:"type"`
		PasswordHash   *string    `db:"password_hash"`
		ShareUpdatedAt *time.Time `db:"share_updated_at"`
		FolderID       *string    `db:"folder_id"`
	}
	var rows []appRow
	if err := sqliteDbx.SelectContext(ctx, &rows,
		`SELECT id, name, content, created_at, updated_at, created_by, updated_by, visibility, type, password_hash, share_updated_at, folder_id FROM apps`,
	); err != nil {
		return nil, fmt.Errorf("failed to read apps from sqlite: %w", err)
	}
	validTasks := make(map[string]bool)
	for _, r := range rows {
		folderID := r.FolderID
		if folderID != nil && !validFolders[*folderID] {
			folderID = nil
		}
		if r.Type == "task" {
			validTasks[r.ID] = true
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO apps (id, name, content, created_at, updated_at, created_by, updated_by, visibility, type, password_hash, share_updated_at, folder_id)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) ON CONFLICT DO NOTHING`,
			r.ID, r.Name, r.Content, r.CreatedAt.UTC(), r.UpdatedAt.UTC(), r.CreatedBy, r.UpdatedBy, r.Visibility, r.Type, r.PasswordHash, r.ShareUpdatedAt, folderID,
		); err != nil {
			return nil, fmt.Errorf("failed to copy app %s to postgres: %w", r.ID, err)
		}
	}
	return validTasks, nil
}

func copyAPIKeysToPostgres(ctx context.Context, tx *sqlx.Tx, sqliteDbx *sqlx.DB) error {
	type keyRow struct {
		ID          string    `db:"id"`
		Hash        string    `db:"hash"`
		Salt        string    `db:"salt"`
		Name        string    `db:"name"`
		Permissions *string   `db:"permissions"`
		CreatedAt   time.Time `db:"created_at"`
		UpdatedAt   time.Time `db:"updated_at"`
		CreatedBy   *string   `db:"created_by"`
		UpdatedBy   *string   `db:"updated_by"`
	}
	var rows []keyRow
	if err := sqliteDbx.SelectContext(ctx, &rows,
		`SELECT id, hash, salt, name, permissions, created_at, updated_at, created_by, updated_by FROM api_keys`,
	); err != nil {
		return fmt.Errorf("failed to read api_keys from sqlite: %w", err)
	}
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO api_keys (id, hash, salt, name, permissions, created_at, updated_at, created_by, updated_by)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT DO NOTHING`,
			r.ID, r.Hash, r.Salt, r.Name, r.Permissions, r.CreatedAt.UTC(), r.UpdatedAt.UTC(), r.CreatedBy, r.UpdatedBy,
		); err != nil {
			return fmt.Errorf("failed to copy api_key %s to postgres: %w", r.ID, err)
		}
	}
	return nil
}

func copyUsersToPostgres(ctx context.Context, tx *sqlx.Tx, sqliteDbx *sqlx.DB) (map[string]bool, error) {
	type userRow struct {
		ID           string     `db:"id"`
		Email        string     `db:"email"`
		PasswordHash *string    `db:"password_hash"`
		Name         string     `db:"name"`
		CreatedAt    time.Time  `db:"created_at"`
		UpdatedAt    time.Time  `db:"updated_at"`
		CreatedBy    *string    `db:"created_by"`
		UpdatedBy    *string    `db:"updated_by"`
		DeletedAt    *time.Time `db:"deleted_at"`
		DeletedBy    *string    `db:"deleted_by"`
	}
	var rows []userRow
	if err := sqliteDbx.SelectContext(ctx, &rows,
		`SELECT id, email, password_hash, name, created_at, updated_at, created_by, updated_by, deleted_at, deleted_by FROM users`,
	); err != nil {
		return nil, fmt.Errorf("failed to read users from sqlite: %w", err)
	}
	validUsers := make(map[string]bool, len(rows))
	for _, r := range rows {
		validUsers[r.ID] = true
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO users (id, email, password_hash, name, created_at, updated_at, created_by, updated_by, deleted_at, deleted_by)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT DO NOTHING`,
			r.ID, r.Email, r.PasswordHash, r.Name, r.CreatedAt.UTC(), r.UpdatedAt.UTC(), r.CreatedBy, r.UpdatedBy, r.DeletedAt, r.DeletedBy,
		); err != nil {
			return nil, fmt.Errorf("failed to copy user %s to postgres: %w", r.ID, err)
		}
	}
	return validUsers, nil
}

func copySessionsToPostgres(ctx context.Context, tx *sqlx.Tx, sqliteDbx *sqlx.DB, validUsers map[string]bool) error {
	type sessRow struct {
		ID          string    `db:"id"`
		UserID      string    `db:"user_id"`
		Hash        string    `db:"hash"`
		Salt        string    `db:"salt"`
		CreatedAt   time.Time `db:"created_at"`
		PasswordRev *string   `db:"password_rev"`
	}
	var rows []sessRow
	if err := sqliteDbx.SelectContext(ctx, &rows,
		`SELECT id, user_id, hash, salt, created_at, password_rev FROM sessions`,
	); err != nil {
		return fmt.Errorf("failed to read sessions from sqlite: %w", err)
	}
	for _, r := range rows {
		if !validUsers[r.UserID] {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO sessions (id, user_id, hash, salt, created_at, password_rev)
			 VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
			r.ID, r.UserID, r.Hash, r.Salt, r.CreatedAt.UTC(), r.PasswordRev,
		); err != nil {
			return fmt.Errorf("failed to copy session %s to postgres: %w", r.ID, err)
		}
	}
	return nil
}

func copyInvitesToPostgres(ctx context.Context, tx *sqlx.Tx, sqliteDbx *sqlx.DB) error {
	type invRow struct {
		CodeHash  string    `db:"code_hash"`
		Email     string    `db:"email"`
		CreatedAt time.Time `db:"created_at"`
		CreatedBy *string   `db:"created_by"`
	}
	var rows []invRow
	if err := sqliteDbx.SelectContext(ctx, &rows,
		`SELECT code_hash, email, created_at, created_by FROM invites`,
	); err != nil {
		return fmt.Errorf("failed to read invites from sqlite: %w", err)
	}
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO invites (code_hash, email, created_at, created_by)
			 VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
			r.CodeHash, r.Email, r.CreatedAt.UTC(), r.CreatedBy,
		); err != nil {
			return fmt.Errorf("failed to copy invite to postgres: %w", err)
		}
	}
	return nil
}

func copyTaskRunsToPostgres(ctx context.Context, tx *sqlx.Tx, sqliteDbx *sqlx.DB, validTasks map[string]bool) error {
	type runRow struct {
		TaskID          string     `db:"task_id"`
		LastRunAt       *time.Time `db:"last_run_at"`
		LastRunSuccess  *bool      `db:"last_run_success"`
		LastRunDuration *int64     `db:"last_run_duration"`
		NextRunAt       *time.Time `db:"next_run_at"`
		NextRunType     string     `db:"next_run_type"`
	}
	var rows []runRow
	if err := sqliteDbx.SelectContext(ctx, &rows,
		`SELECT task_id, last_run_at, last_run_success, last_run_duration, next_run_at, next_run_type FROM task_runs`,
	); err != nil {
		return fmt.Errorf("failed to read task_runs from sqlite: %w", err)
	}
	for _, r := range rows {
		if !validTasks[r.TaskID] {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO task_runs (task_id, last_run_at, last_run_success, last_run_duration, next_run_at, next_run_type)
			 VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
			r.TaskID, r.LastRunAt, r.LastRunSuccess, r.LastRunDuration, r.NextRunAt, r.NextRunType,
		); err != nil {
			return fmt.Errorf("failed to copy task_run %s to postgres: %w", r.TaskID, err)
		}
	}
	return nil
}

func copyKVStoreToPostgres(ctx context.Context, tx *sqlx.Tx, sqliteDbx *sqlx.DB) error {
	type kvRow struct {
		Bucket    string     `db:"bucket"`
		Key       string     `db:"key"`
		Value     []byte     `db:"value"`
		CreatedAt time.Time  `db:"created_at"`
		ExpiresAt *time.Time `db:"expires_at"`
	}
	var rows []kvRow
	if err := sqliteDbx.SelectContext(ctx, &rows,
		`SELECT bucket, key, value, created_at, expires_at FROM kv_store WHERE expires_at IS NULL OR expires_at > $1`,
		time.Now().UTC(),
	); err != nil {
		if isSQLiteNoSuchTableErr(err) {
			return nil
		}
		return fmt.Errorf("failed to read kv_store from sqlite: %w", err)
	}
	for _, r := range rows {
		if r.Bucket == KVBucketConfig && r.Key == CONFIG_KEY_MIGRATED_FROM_NATS {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO kv_store (bucket, key, value, created_at, expires_at)
			 VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`,
			r.Bucket, r.Key, r.Value, r.CreatedAt.UTC(), r.ExpiresAt,
		); err != nil {
			return fmt.Errorf("failed to copy kv_store entry %s/%s to postgres: %w", r.Bucket, r.Key, err)
		}
	}
	return nil
}

func copyAuditLogToPostgres(ctx context.Context, tx *sqlx.Tx, sqliteDbx *sqlx.DB) error {
	type auditRow struct {
		Action    string    `db:"action"`
		Actor     *string   `db:"actor"`
		Payload   string    `db:"payload"`
		CreatedAt time.Time `db:"created_at"`
	}
	var rows []auditRow
	if err := sqliteDbx.SelectContext(ctx, &rows,
		`SELECT action, actor, payload, created_at FROM audit_log ORDER BY id ASC`,
	); err != nil {
		if isSQLiteNoSuchTableErr(err) {
			return nil
		}
		return fmt.Errorf("failed to read audit_log from sqlite: %w", err)
	}
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO audit_log (action, actor, payload, created_at) VALUES ($1, $2, $3, $4)`,
			r.Action, r.Actor, r.Payload, r.CreatedAt.UTC(),
		); err != nil {
			return fmt.Errorf("failed to copy audit_log row to postgres: %w", err)
		}
	}
	return nil
}
