// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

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
	return filePath + sep + "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=auto_vacuum(INCREMENTAL)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
}

// TODO: The DB init costs us ~12ms on startup. Does it make sense to not do this every time?
func InitSQLite(sdb *sqlx.DB) error {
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
			FOREIGN KEY(user_id) REFERENCES users(id)
		)
	`)
	if err != nil {
		return fmt.Errorf("error creating sessions table: %w", err)
	}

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
			next_run_type TEXT NOT NULL DEFAULT 'single'
		)
	`)
	if err != nil {
		return fmt.Errorf("error creating task_runs table: %w", err)
	}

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

	if _, err := tx.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS idx_users_active_email
		ON users (lower(trim(email)))
		WHERE deleted_at IS NULL
	`); err != nil {
		return err
	}

	return tx.Commit()
}
