// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"modernc.org/sqlite"
)

func init() {
	// Ensure per-connection SQLite pragmas (foreign_keys, busy_timeout, synchronous)
	// are applied to every physical connection opened by database/sql's pool.
	sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
		_, err := conn.ExecContext(context.Background(), `
			PRAGMA foreign_keys = on;
			PRAGMA busy_timeout = 5000;
			PRAGMA synchronous = NORMAL;
		`, nil)
		return err
	})
}

// SQLiteDSN appends standard connection-level _pragma parameters for modernc.org/sqlite.
func SQLiteDSN(filePath string) string {
	if filePath == "" {
		return ""
	}
	sep := "?"
	if strings.Contains(filePath, "?") {
		sep = "&"
	}
	return filePath + sep + "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=auto_vacuum(INCREMENTAL)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate"
}

// InitSQLite initializes the state database schema. Kept for backwards compatibility;
// delegates to InitStateDB which supports both SQLite and PostgreSQL.
func InitSQLite(sdb *sqlx.DB) error {
	return InitStateDB(sdb)
}

// InitStateDB initializes and migrates the system state database (SQLite or PostgreSQL).
func InitStateDB(sdb *sqlx.DB) error {
	if IsPostgresDB(sdb) {
		return initPostgresStateDB(sdb)
	}
	return initSQLiteStateDB(sdb)
}

func initPostgresStateDB(sdb *sqlx.DB) error {
	ctx := context.Background()
	var currentSchema string
	if err := sdb.GetContext(ctx, &currentSchema, `SELECT COALESCE(current_schema(), $1)`, DefaultPostgresSchema); err != nil {
		currentSchema = DefaultPostgresSchema
	}
	tx, err := beginWriteTx(ctx, sdb, pgLockKeyForSchema(currentSchema, pgLockNameSchemaMigration))
	if err != nil {
		return fmt.Errorf("error beginning postgres migration transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL
		)
	`); err != nil {
		return fmt.Errorf("error creating schema_migrations table: %w", err)
	}

	var currentVersion int
	if err := tx.GetContext(ctx, &currentVersion, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`); err != nil {
		return fmt.Errorf("error reading schema_migrations version: %w", err)
	}

	if currentVersion < 1 {
		stmts := []string{
			`CREATE TABLE IF NOT EXISTS folders (
				id TEXT PRIMARY KEY,
				parent_folder_id TEXT REFERENCES folders(id) ON DELETE CASCADE,
				name TEXT NOT NULL,
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ NOT NULL,
				created_by TEXT,
				updated_by TEXT
			)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_folders_parent_name
				ON folders (COALESCE(parent_folder_id, ''), name)`,
			`CREATE TABLE IF NOT EXISTS apps (
				id TEXT PRIMARY KEY,
				name TEXT NOT NULL,
				content TEXT NOT NULL,
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ NOT NULL,
				created_by TEXT,
				updated_by TEXT,
				visibility TEXT,
				type TEXT NOT NULL,
				password_hash TEXT,
				share_updated_at TIMESTAMPTZ,
				folder_id TEXT REFERENCES folders(id) ON DELETE CASCADE
			)`,
			`CREATE TABLE IF NOT EXISTS api_keys (
				id TEXT PRIMARY KEY,
				hash TEXT NOT NULL,
				salt TEXT NOT NULL,
				name TEXT NOT NULL,
				permissions TEXT,
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ NOT NULL,
				created_by TEXT,
				updated_by TEXT
			)`,
			`CREATE TABLE IF NOT EXISTS users (
				id TEXT PRIMARY KEY,
				email TEXT NOT NULL,
				password_hash TEXT,
				name TEXT NOT NULL,
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ NOT NULL,
				created_by TEXT,
				updated_by TEXT,
				deleted_at TIMESTAMPTZ,
				deleted_by TEXT
			)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_active_email
				ON users (lower(trim(email)))
				WHERE deleted_at IS NULL`,
			`CREATE TABLE IF NOT EXISTS sessions (
				id TEXT PRIMARY KEY,
				user_id TEXT NOT NULL REFERENCES users(id),
				hash TEXT NOT NULL,
				salt TEXT NOT NULL,
				created_at TIMESTAMPTZ NOT NULL,
				password_rev TEXT
			)`,
			`CREATE TABLE IF NOT EXISTS invites (
				code_hash TEXT PRIMARY KEY,
				email TEXT NOT NULL,
				created_at TIMESTAMPTZ NOT NULL,
				created_by TEXT
			)`,
			`CREATE TABLE IF NOT EXISTS task_runs (
				task_id TEXT PRIMARY KEY NOT NULL,
				last_run_at TIMESTAMPTZ,
				last_run_success BOOLEAN,
				last_run_duration BIGINT,
				next_run_at TIMESTAMPTZ,
				next_run_type TEXT NOT NULL DEFAULT 'single',
				locked_until TIMESTAMPTZ,
				locked_by TEXT
			)`,
			`CREATE TABLE IF NOT EXISTS consumer_state (
				name TEXT PRIMARY KEY,
				last_processed_stream_seq BIGINT,
				updated_at TIMESTAMPTZ NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS kv_store (
				bucket TEXT NOT NULL,
				key TEXT NOT NULL,
				value BYTEA NOT NULL,
				created_at TIMESTAMPTZ NOT NULL,
				expires_at TIMESTAMPTZ,
				owner TEXT,
				byte_size BIGINT NOT NULL DEFAULT 0,
				PRIMARY KEY (bucket, key)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_kv_store_expires_at
				ON kv_store (expires_at)
				WHERE expires_at IS NOT NULL`,
			`CREATE INDEX IF NOT EXISTS idx_kv_store_bucket_owner
				ON kv_store (bucket, owner, created_at)`,
			`CREATE TABLE IF NOT EXISTS audit_log (
				id BIGSERIAL PRIMARY KEY,
				action TEXT NOT NULL,
				actor TEXT,
				payload TEXT NOT NULL,
				created_at TIMESTAMPTZ NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_audit_log_created_at
				ON audit_log (created_at)`,
		}
		for _, stmt := range stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("error executing postgres schema statement: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (1, $1)`, time.Now().UTC()); err != nil {
			return fmt.Errorf("error recording schema migration v1: %w", err)
		}
	}

	if currentVersion < 2 {
		if err := migratePostgresFoldersTx(ctx, tx); err != nil {
			return fmt.Errorf("error migrating postgres folders table: %w", err)
		}
		v2Stmts := []string{
			`ALTER TABLE sessions ADD COLUMN IF NOT EXISTS password_rev TEXT`,
			`ALTER TABLE kv_store ADD COLUMN IF NOT EXISTS owner TEXT`,
			`ALTER TABLE kv_store ADD COLUMN IF NOT EXISTS byte_size BIGINT NOT NULL DEFAULT 0`,
			`UPDATE kv_store SET byte_size = octet_length(value) WHERE byte_size = 0`,
			`CREATE INDEX IF NOT EXISTS idx_kv_store_bucket_owner
				ON kv_store (bucket, owner, created_at)`,
			`DELETE FROM api_keys
				WHERE created_by LIKE 'user:%'
				AND substr(created_by, 6) IN (SELECT id FROM users WHERE deleted_at IS NOT NULL)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_folders_parent_name
				ON folders (COALESCE(parent_folder_id, ''), name)`,
		}
		for _, stmt := range v2Stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("error executing postgres schema v2 statement: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (2, $1)`, time.Now().UTC()); err != nil {
			return fmt.Errorf("error recording schema migration v2: %w", err)
		}
	}

	return tx.Commit()
}

func initSQLiteStateDB(sdb *sqlx.DB) error {
	// Settings
	_, err := sdb.Exec(`
		PRAGMA journal_mode = WAL;
		PRAGMA synchronous = NORMAL;
		PRAGMA auto_vacuum = INCREMENTAL;
		PRAGMA foreign_keys = on;
		PRAGMA busy_timeout = 5000;
	`)
	if err != nil {
		return fmt.Errorf("error setting pragmas: %w", err)
	}

	if _, err := sdb.Exec(`
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at DATETIME NOT NULL
		)
	`); err != nil {
		return fmt.Errorf("error creating schema_migrations table: %w", err)
	}

	var currentVersion int
	if err := sdb.Get(&currentVersion, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`); err != nil {
		return fmt.Errorf("error reading schema_migrations version: %w", err)
	}
	if currentVersion >= 1 {
		if currentVersion < 2 {
			// Upgrade v1 SQLite databases: add sessions.password_rev, kv_store metadata columns, and enforce folder uniqueness/cycle repair.
			_, _ = sdb.Exec(`ALTER TABLE sessions ADD COLUMN password_rev TEXT`)
			_, _ = sdb.Exec(`ALTER TABLE kv_store ADD COLUMN owner TEXT`)
			_, _ = sdb.Exec(`ALTER TABLE kv_store ADD COLUMN byte_size INTEGER NOT NULL DEFAULT 0`)
			_, _ = sdb.Exec(`UPDATE kv_store SET byte_size = length(value) WHERE byte_size = 0`)
			if _, err := sdb.Exec(`CREATE INDEX IF NOT EXISTS idx_kv_store_bucket_owner ON kv_store (bucket, owner, created_at)`); err != nil {
				return fmt.Errorf("error creating idx_kv_store_bucket_owner: %w", err)
			}
		}
		// Still run idempotent legacy data fixups on SQLite in case a caller inserted legacy rows.
		allPerms, _ := json.Marshal(AllPermissions)
		_, _ = sdb.Exec(`UPDATE api_keys SET permissions = $1 WHERE permissions IS NULL OR permissions = ''`, string(allPerms))
		if err := migrateFoldersTable(sdb); err != nil {
			return fmt.Errorf("error migrating folders table: %w", err)
		}
		if err := migrateInvitesTable(sdb); err != nil {
			return fmt.Errorf("error migrating invites table: %w", err)
		}
		if err := migrateUsersTable(sdb); err != nil {
			return fmt.Errorf("error migrating users table: %w", err)
		}
		if currentVersion < 2 {
			if _, err := sdb.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (2, $1) ON CONFLICT DO NOTHING`, time.Now().UTC()); err != nil {
				return fmt.Errorf("error recording sqlite schema migration v2: %w", err)
			}
		}
		return nil
	}

	// Create folders table first (since apps references it)
	_, err = sdb.Exec(`
		CREATE TABLE IF NOT EXISTS folders (
			id TEXT PRIMARY KEY,
			parent_folder_id TEXT,
			name TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			created_by TEXT,
			updated_by TEXT,
			FOREIGN KEY(parent_folder_id) REFERENCES folders(id) ON DELETE CASCADE
		)
	`)
	if err != nil {
		return fmt.Errorf("error creating folders table: %w", err)
	}

	// Create apps table
	_, err = sdb.Exec(`
		CREATE TABLE IF NOT EXISTS apps (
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
			folder_id TEXT,
			FOREIGN KEY(folder_id) REFERENCES folders(id) ON DELETE CASCADE
		)
	`)
	if err != nil {
		return fmt.Errorf("error creating apps table: %w", err)
	}
	// Ignore errors if column already exists
	_, _ = sdb.Exec(`ALTER TABLE apps ADD COLUMN folder_id TEXT REFERENCES folders(id) ON DELETE CASCADE`)
	_, _ = sdb.Exec(`ALTER TABLE apps ADD COLUMN share_updated_at DATETIME`)
	// Ignore errors if column does not exist
	_, _ = sdb.Exec(`ALTER TABLE apps DROP COLUMN path`)

	// Create api_keys table
	_, err = sdb.Exec(`
		CREATE TABLE IF NOT EXISTS api_keys (
			id TEXT PRIMARY KEY,
			hash TEXT NOT NULL,
			salt TEXT NOT NULL,
			name TEXT NOT NULL,
			permissions TEXT,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			created_by TEXT,
			updated_by TEXT
		)
	`)
	if err != nil {
		return fmt.Errorf("error creating config table: %w", err)
	}
	// Ignore errors if column already exists
	_, _ = sdb.Exec(`ALTER TABLE api_keys ADD COLUMN permissions TEXT`)

	// Give all permissions to legacy keys
	allPerms, _ := json.Marshal(AllPermissions)
	_, _ = sdb.Exec(`UPDATE api_keys SET permissions = $1 WHERE permissions IS NULL OR permissions = ''`, string(allPerms))

	// Create users table
	_, err = sdb.Exec(`
		CREATE TABLE IF NOT EXISTS users (
			id TEXT PRIMARY KEY,
			email TEXT NOT NULL,
			password_hash TEXT,
			name TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			created_by TEXT,
			updated_by TEXT,
			deleted_at DATETIME,
			deleted_by TEXT
		)
	`)
	if err != nil {
		return fmt.Errorf("error creating users table: %w", err)
	}
	// Create sessions table
	_, err = sdb.Exec(`
		CREATE TABLE IF NOT EXISTS sessions (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			hash TEXT NOT NULL,
			salt TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			password_rev TEXT,
			FOREIGN KEY(user_id) REFERENCES users(id)
		)
	`)
	if err != nil {
		return fmt.Errorf("error creating sessions table: %w", err)
	}
	// Ignore error if column already exists on migrated databases
	_, _ = sdb.Exec(`ALTER TABLE sessions ADD COLUMN password_rev TEXT`)

	// Create invites table
	_, err = sdb.Exec(`
		CREATE TABLE IF NOT EXISTS invites (
			code_hash TEXT PRIMARY KEY,
			email TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			created_by TEXT
		)
	`)
	if err != nil {
		return fmt.Errorf("error creating invites table: %w", err)
	}
	if err := migrateFoldersTable(sdb); err != nil {
		return fmt.Errorf("error migrating folders table: %w", err)
	}
	if err := migrateInvitesTable(sdb); err != nil {
		return fmt.Errorf("error migrating invites table: %w", err)
	}
	if err := migrateUsersTable(sdb); err != nil {
		return fmt.Errorf("error migrating users table: %w", err)
	}

	// Create task_runs table
	_, err = sdb.Exec(`
		CREATE TABLE IF NOT EXISTS task_runs (
			task_id TEXT PRIMARY KEY NOT NULL,
			last_run_at DATETIME,
			last_run_success BOOLEAN,
			last_run_duration INTEGER,
			next_run_at DATETIME,
			next_run_type TEXT NOT NULL DEFAULT 'single',
			locked_until DATETIME,
			locked_by TEXT
		)
	`)
	if err != nil {
		return fmt.Errorf("error creating task_runs table: %w", err)
	}
	// Ignore errors if columns already exist on legacy SQLite databases
	_, _ = sdb.Exec(`ALTER TABLE task_runs ADD COLUMN locked_until DATETIME`)
	_, _ = sdb.Exec(`ALTER TABLE task_runs ADD COLUMN locked_by TEXT`)

	// Create state_consumer table
	_, err = sdb.Exec(`
		CREATE TABLE IF NOT EXISTS consumer_state (
			name TEXT PRIMARY KEY,
			last_processed_stream_seq INTEGER,
			updated_at DATETIME NOT NULL
		)
	`)
	if err != nil {
		return fmt.Errorf("error creating state_consumer table: %w", err)
	}

	// Create kv_store table (replaces NATS KV buckets in non-NATS modes)
	_, err = sdb.Exec(`
		CREATE TABLE IF NOT EXISTS kv_store (
			bucket TEXT NOT NULL,
			key TEXT NOT NULL,
			value BLOB NOT NULL,
			created_at DATETIME NOT NULL,
			expires_at DATETIME,
			owner TEXT,
			byte_size INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (bucket, key)
		)
	`)
	if err != nil {
		return fmt.Errorf("error creating kv_store table: %w", err)
	}
	_, _ = sdb.Exec(`ALTER TABLE kv_store ADD COLUMN owner TEXT`)
	_, _ = sdb.Exec(`ALTER TABLE kv_store ADD COLUMN byte_size INTEGER NOT NULL DEFAULT 0`)
	if _, err := sdb.Exec(`
		CREATE INDEX IF NOT EXISTS idx_kv_store_expires_at
		ON kv_store (expires_at)
		WHERE expires_at IS NOT NULL
	`); err != nil {
		return fmt.Errorf("error creating idx_kv_store_expires_at: %w", err)
	}
	if _, err := sdb.Exec(`
		CREATE INDEX IF NOT EXISTS idx_kv_store_bucket_owner
		ON kv_store (bucket, owner, created_at)
	`); err != nil {
		return fmt.Errorf("error creating idx_kv_store_bucket_owner: %w", err)
	}

	// Create audit_log table
	_, err = sdb.Exec(`
		CREATE TABLE IF NOT EXISTS audit_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			action TEXT NOT NULL,
			actor TEXT,
			payload TEXT NOT NULL,
			created_at DATETIME NOT NULL
		)
	`)
	if err != nil {
		return fmt.Errorf("error creating audit_log table: %w", err)
	}
	if _, err := sdb.Exec(`
		CREATE INDEX IF NOT EXISTS idx_audit_log_created_at
		ON audit_log (created_at)
	`); err != nil {
		return fmt.Errorf("error creating idx_audit_log_created_at: %w", err)
	}

	if _, err := sdb.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (1, $1) ON CONFLICT DO NOTHING`, time.Now().UTC()); err != nil {
		return fmt.Errorf("error recording sqlite schema migration v1: %w", err)
	}
	if _, err := sdb.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (2, $1) ON CONFLICT DO NOTHING`, time.Now().UTC()); err != nil {
		return fmt.Errorf("error recording sqlite schema migration v2: %w", err)
	}

	return nil
}

func migrateInvitesTable(sdb *sqlx.DB) error {
	// Rename legacy `code` column to `code_hash` if it exists
	_, _ = sdb.Exec(`ALTER TABLE invites RENAME COLUMN code TO code_hash`)

	// Hash any existing plaintext invite codes (legacy codes are 12 chars, SHA-256 hex is 64 chars)
	var codes []string
	if err := sdb.Select(&codes, `SELECT code_hash FROM invites WHERE length(code_hash) != 64`); err != nil {
		return err
	}
	if len(codes) == 0 {
		return nil
	}

	tx, err := sdb.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, c := range codes {
		if _, err := tx.Exec(`UPDATE invites SET code_hash = $1 WHERE code_hash = $2`, hashInviteCode(c), c); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func migrateUsersTable(sdb *sqlx.DB) error {
	tx, err := sdb.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Clean up any pre-existing duplicate active users for the same normalized email,
	// preserving the oldest active row (smallest rowid, matching Login's resolution order)
	// before enforcing the partial unique index.
	var dupIDs []string
	rows, err := tx.Query(`
		SELECT id FROM users
		WHERE deleted_at IS NULL
		AND rowid NOT IN (
			SELECT MIN(rowid)
			FROM users
			WHERE deleted_at IS NULL
			GROUP BY lower(trim(email))
		)
	`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		dupIDs = append(dupIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	for _, id := range dupIDs {
		if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = $1`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM invites WHERE created_by = $1`, (&Actor{Type: ActorUser, ID: id}).String()); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM api_keys WHERE created_by = $1`, (&Actor{Type: ActorUser, ID: id}).String()); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE users SET deleted_at = CURRENT_TIMESTAMP, deleted_by = 'migration:dedup_email' WHERE id = $1 AND deleted_at IS NULL`,
			id,
		); err != nil {
			return err
		}
	}

	// Normalize remaining active user emails so exact-match lookups (e.g. Login)
	// remain consistent with idx_users_active_email.
	if _, err := tx.Exec(`
		UPDATE users
		SET email = lower(trim(email))
		WHERE deleted_at IS NULL
		AND email != lower(trim(email))
	`); err != nil {
		return err
	}

	// Clean up any orphaned API keys owned by already soft-deleted users.
	if _, err := tx.Exec(`
		DELETE FROM api_keys
		WHERE created_by LIKE 'user:%'
		AND substr(created_by, 6) IN (SELECT id FROM users WHERE deleted_at IS NOT NULL)
	`); err != nil {
		return err
	}

	if _, err := tx.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS idx_users_active_email
		ON users (lower(trim(email)))
		WHERE deleted_at IS NULL
	`); err != nil {
		return err
	}

	return tx.Commit()
}

func migrateFoldersTable(sdb *sqlx.DB) error {
	tx, err := sdb.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// 1. Detect and break any pre-existing folder parent cycles or dangling parent links
	// so recursive queries and path resolution cannot loop indefinitely.
	type folderNode struct {
		id       string
		parentID sql.NullString
	}
	rows, err := tx.Query(`SELECT id, parent_folder_id FROM folders ORDER BY rowid ASC`)
	if err != nil {
		return err
	}
	var nodes []folderNode
	parentMap := make(map[string]*string)
	for rows.Next() {
		var n folderNode
		if err := rows.Scan(&n.id, &n.parentID); err != nil {
			_ = rows.Close()
			return err
		}
		nodes = append(nodes, n)
		if n.parentID.Valid {
			p := n.parentID.String
			parentMap[n.id] = &p
		} else {
			parentMap[n.id] = nil
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	var toDetach []string
	for _, n := range nodes {
		visited := make(map[string]struct{})
		curr := n.id
		for {
			visited[curr] = struct{}{}
			p := parentMap[curr]
			if p == nil {
				break
			}
			if _, seen := visited[*p]; seen {
				toDetach = append(toDetach, curr)
				parentMap[curr] = nil
				break
			}
			if _, exists := parentMap[*p]; !exists {
				toDetach = append(toDetach, curr)
				parentMap[curr] = nil
				break
			}
			curr = *p
		}
	}

	if len(toDetach) > 0 {
		// Temporarily drop the uniqueness index if it exists so detaching a cyclic folder
		// to root cannot fail before the deduplication pass merges any name collisions.
		if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_folders_parent_name`); err != nil {
			return err
		}
		for _, id := range toDetach {
			if _, err := tx.Exec(`UPDATE folders SET parent_folder_id = NULL WHERE id = $1`, id); err != nil {
				return err
			}
		}
	}

	// 2. Deduplicate any pre-existing folders sharing the same (parent_folder_id, name).
	// Keep the oldest folder (smallest rowid, matching ResolveFolderPath's resolution order)
	// and merge apps and child folders from duplicates into it.
	for {
		dupRows, err := tx.Query(`
			SELECT f.id, keep.keep_id
			FROM folders f
			JOIN (
				SELECT COALESCE(parent_folder_id, '') AS parent_key, name,
				       (SELECT id FROM folders f2
				        WHERE COALESCE(f2.parent_folder_id, '') = COALESCE(f1.parent_folder_id, '')
				          AND f2.name = f1.name
				        ORDER BY f2.rowid ASC LIMIT 1) AS keep_id
				FROM folders f1
				GROUP BY COALESCE(parent_folder_id, ''), name
				HAVING COUNT(*) > 1
			) keep ON COALESCE(f.parent_folder_id, '') = keep.parent_key
			      AND f.name = keep.name
			      AND f.id != keep.keep_id
		`)
		if err != nil {
			return err
		}
		type dupPair struct {
			dupID  string
			keepID string
		}
		var dups []dupPair
		for dupRows.Next() {
			var d dupPair
			if err := dupRows.Scan(&d.dupID, &d.keepID); err != nil {
				_ = dupRows.Close()
				return err
			}
			dups = append(dups, d)
		}
		if err := dupRows.Err(); err != nil {
			_ = dupRows.Close()
			return err
		}
		_ = dupRows.Close()
		if len(dups) == 0 {
			break
		}
		if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_folders_parent_name`); err != nil {
			return err
		}
		for _, d := range dups {
			if _, err := tx.Exec(`UPDATE apps SET folder_id = $1 WHERE folder_id = $2`, d.keepID, d.dupID); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE folders SET parent_folder_id = $1 WHERE parent_folder_id = $2`, d.keepID, d.dupID); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM folders WHERE id = $1`, d.dupID); err != nil {
				return err
			}
		}
	}

	if _, err := tx.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS idx_folders_parent_name
		ON folders (COALESCE(parent_folder_id, ''), name)
	`); err != nil {
		return err
	}

	return tx.Commit()
}

// migratePostgresFoldersTx repairs any pre-existing folder parent cycles, dangling parent links,
// or duplicate sibling folder names inside an active Postgres schema migration transaction.
func migratePostgresFoldersTx(ctx context.Context, tx *sqlx.Tx) error {
	type folderNode struct {
		ID       string         `db:"id"`
		ParentID sql.NullString `db:"parent_folder_id"`
	}
	var nodes []folderNode
	if err := tx.SelectContext(ctx, &nodes, `SELECT id, parent_folder_id FROM folders ORDER BY created_at ASC, id ASC`); err != nil {
		return err
	}
	parentMap := make(map[string]*string, len(nodes))
	for _, n := range nodes {
		if n.ParentID.Valid {
			p := n.ParentID.String
			parentMap[n.ID] = &p
		} else {
			parentMap[n.ID] = nil
		}
	}

	var toDetach []string
	for _, n := range nodes {
		visited := make(map[string]struct{})
		curr := n.ID
		for {
			visited[curr] = struct{}{}
			p := parentMap[curr]
			if p == nil {
				break
			}
			if _, seen := visited[*p]; seen {
				toDetach = append(toDetach, curr)
				parentMap[curr] = nil
				break
			}
			if _, exists := parentMap[*p]; !exists {
				toDetach = append(toDetach, curr)
				parentMap[curr] = nil
				break
			}
			curr = *p
		}
	}

	if len(toDetach) > 0 {
		if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_folders_parent_name`); err != nil {
			return err
		}
		for _, id := range toDetach {
			if _, err := tx.ExecContext(ctx, `UPDATE folders SET parent_folder_id = NULL WHERE id = $1`, id); err != nil {
				return err
			}
		}
	}

	for {
		type dupPair struct {
			DupID  string `db:"dup_id"`
			KeepID string `db:"keep_id"`
		}
		var dups []dupPair
		if err := tx.SelectContext(ctx, &dups, `
			SELECT id AS dup_id, keep_id
			FROM (
				SELECT id,
				       FIRST_VALUE(id) OVER (
				           PARTITION BY COALESCE(parent_folder_id, ''), name
				           ORDER BY created_at ASC, id ASC
				       ) AS keep_id
				FROM folders
			) ranked
			WHERE id != keep_id
		`); err != nil {
			return err
		}
		if len(dups) == 0 {
			break
		}
		if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_folders_parent_name`); err != nil {
			return err
		}
		for _, d := range dups {
			if _, err := tx.ExecContext(ctx, `UPDATE apps SET folder_id = $1 WHERE folder_id = $2`, d.KeepID, d.DupID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE folders SET parent_folder_id = $1 WHERE parent_folder_id = $2`, d.KeepID, d.DupID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM folders WHERE id = $1`, d.DupID); err != nil {
				return err
			}
		}
	}
	return nil
}
