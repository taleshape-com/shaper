// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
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
