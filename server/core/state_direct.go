// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

const (
	pgNotifyTask             = "task"
	pgNotifyLoginRequired    = "login_required"
	pgNotifyJWTSecret        = "jwt_secret"
	pgNotifyThumbnailPrefix  = "thumbnail:"
	pgNotifyThumbnailCleanup = "thumbnail_cleanup"
)

func (app *App) notifyPostgres(ctx context.Context, event string) {
	if !app.IsPostgres() || app.Sqlite == nil {
		return
	}
	if ctx == nil || ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
	}
	// Best-effort notification: polling remains the baseline for PgBouncer / pooler compatibility.
	channel := pgNotifyChannelForSchema(app.PostgresSchema)
	if _, err := app.Sqlite.ExecContext(ctx, `SELECT pg_notify($1, $2)`, channel, event); err != nil {
		if app.Logger != nil {
			app.Logger.Debug("Failed to send postgres NOTIFY", slog.String("event", event), slog.Any("error", err))
		}
	}
}

func resolveFolderPathTx(ctx context.Context, tx *sqlx.Tx, path string) (*string, error) {
	if path == "" || path == "/" {
		return nil, nil
	}
	if path[0] == '/' {
		path = path[1:]
	}
	if len(path) > 0 && path[len(path)-1] == '/' {
		path = path[:len(path)-1]
	}
	if path == "" {
		return nil, nil
	}
	var components []string
	for _, component := range strings.Split(path, "/") {
		if component != "" {
			components = append(components, component)
		}
	}
	if len(components) == 0 {
		return nil, nil
	}
	var currentFolderID *string
	for _, folderName := range components {
		var folderID string
		err := tx.GetContext(ctx, &folderID,
			`SELECT id FROM folders WHERE parent_folder_id IS NOT DISTINCT FROM $1 AND name = $2`,
			currentFolderID, folderName,
		)
		if err != nil {
			return nil, fmt.Errorf("folder not found in path '%s': %w", path, err)
		}
		currentFolderID = &folderID
	}
	return currentFolderID, nil
}

func (app *App) submitStateDirect(ctx context.Context, action string, rawPayload []byte) error {
	if app.Sqlite == nil {
		return fmt.Errorf("state database is not initialized")
	}

	actorStr := ""
	if actor := ActorFromContext(ctx); actor != nil {
		actorStr = actor.String()
	}

	var lockName string
	switch action {
	case "create_user", "delete_user", "update_user_password", "create_session", "delete_session", "create_api_key", "create_invite", "claim_invite", "delete_invite":
		lockName = pgLockNameAuthMutation
	case "create_folder", "delete_folder", "move_items", "rename_folder":
		lockName = pgLockNameFolderMutation
	}
	var lockKey int64
	if lockName != "" {
		lockKey = pgLockKeyForSchema(app.PostgresSchema, lockName)
	}

	// Pre-compute task schedule before acquiring DB locks/transactions so apps and task_runs
	// can be updated atomically in the same transaction without holding sqliteWriteMu across DuckDB probes.
	var preTaskNextRunAt *time.Time
	preTaskScheduleType := "single"
	preTaskScheduleReady := false
	if !app.NoTasks && (action == "create_task" || action == "update_task_content") {
		var content string
		if action == "create_task" {
			var p CreateTaskPayload
			if err := json.Unmarshal(rawPayload, &p); err == nil {
				content = p.Content
			}
		} else {
			var p UpdateTaskContentPayload
			if err := json.Unmarshal(rawPayload, &p); err == nil {
				content = p.Content
			}
		}
		nextRunAt, schedType, schedErr := getNextTaskRun(app, ctx, content)
		if schedErr != nil && app.Logger != nil {
			app.Logger.WithGroup("tasks").Error("Error getting next task run", slog.Any("error", schedErr))
		}
		if schedType == "" {
			schedType = "single"
		}
		preTaskScheduleType = schedType
		if schedType != "init" && nextRunAt != nil {
			u := nextRunAt.UTC()
			preTaskNextRunAt = &u
		}
		preTaskScheduleReady = true
	}

	// Serialize SQLite direct writes at the Go level in addition to _txlock=immediate so
	// concurrent pooled writes (and :memory: SQLite databases) never hit SQLITE_BUSY_SNAPSHOT.
	var unlockSQLite func()
	if !IsPostgresDB(app.Sqlite) {
		rt := app.rt()
		rt.sqliteWriteMu.Lock()
		released := false
		unlockSQLite = func() {
			if !released {
				released = true
				rt.sqliteWriteMu.Unlock()
			}
		}
		defer unlockSQLite()
	}

	tx, err := beginWriteTx(ctx, app.Sqlite, lockKey)
	if err != nil {
		return fmt.Errorf("failed to begin state transaction for %s: %w", action, err)
	}
	defer func() { _ = tx.Rollback() }()

	var postCommit func() error
	var beforeCommit func() func()
	recordAudit := true
	var auditTS time.Time

	switch action {
	case "create_dashboard":
		var payload CreateDashboardPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal create_dashboard payload: %w", err)
		}
		auditTS = payload.Timestamp
		folderID, err := resolveFolderPathTx(ctx, tx, payload.Path)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("failed to resolve folder path: %w", err)
			}
			folderID = nil
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO apps (
				id, folder_id, name, content, created_at, updated_at, created_by, updated_by, type
			) VALUES ($1, $2, $3, $4, $5, $5, $6, $6, 'dashboard') ON CONFLICT DO NOTHING`,
			payload.ID, folderID, payload.Name, payload.Content, payload.Timestamp.UTC(), payload.CreatedBy,
		); err != nil {
			return fmt.Errorf("failed to insert dashboard: %w", err)
		}

	case "update_dashboard_content":
		var payload UpdateDashboardContentPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal update_dashboard_content payload: %w", err)
		}
		auditTS = payload.TimeStamp
		if _, err := tx.ExecContext(ctx,
			`UPDATE apps SET content = $1, updated_at = $2, updated_by = $3 WHERE id = $4 AND type = 'dashboard'`,
			payload.Content, payload.TimeStamp.UTC(), payload.UpdatedBy, payload.ID,
		); err != nil {
			return fmt.Errorf("failed to update dashboard content: %w", err)
		}

	case "update_dashboard_name":
		var payload UpdateDashboardNamePayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal update_dashboard_name payload: %w", err)
		}
		auditTS = payload.TimeStamp
		if _, err := tx.ExecContext(ctx,
			`UPDATE apps SET name = $1, updated_at = $2, updated_by = $3 WHERE id = $4 AND type = 'dashboard'`,
			payload.Name, payload.TimeStamp.UTC(), payload.UpdatedBy, payload.ID,
		); err != nil {
			return fmt.Errorf("failed to update dashboard name: %w", err)
		}

	case "update_dashboard_visibility":
		var payload UpdateDashboardVisibilityPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal update_dashboard_visibility payload: %w", err)
		}
		auditTS = payload.TimeStamp
		visibility := "private"
		if payload.Visibility == "public" || payload.Visibility == "password-protected" {
			visibility = payload.Visibility
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE apps SET visibility = $1, updated_at = $2, updated_by = $3, share_updated_at = $2 WHERE id = $4 AND type = 'dashboard'`,
			visibility, payload.TimeStamp.UTC(), payload.UpdatedBy, payload.ID,
		); err != nil {
			return fmt.Errorf("failed to update dashboard visibility: %w", err)
		}
		if visibility != "public" {
			dashboardID := payload.ID
			postCommit = func() error {
				app.InvalidateDashboardThumbnail(dashboardID)
				app.notifyPostgres(ctx, pgNotifyThumbnailPrefix+dashboardID)
				return nil
			}
		}

	case "update_dashboard_password":
		var payload UpdateDashboardPasswordPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal update_dashboard_password payload: %w", err)
		}
		auditTS = payload.TimeStamp
		if _, err := tx.ExecContext(ctx,
			`UPDATE apps SET password_hash = $1, updated_at = $2, updated_by = $3, share_updated_at = $2 WHERE id = $4 AND type = 'dashboard'`,
			payload.PasswordHash, payload.TimeStamp.UTC(), payload.UpdatedBy, payload.ID,
		); err != nil {
			return fmt.Errorf("failed to update dashboard password: %w", err)
		}

	case "delete_dashboard":
		var payload DeleteDashboardPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal delete_dashboard payload: %w", err)
		}
		auditTS = payload.TimeStamp
		if _, err := tx.ExecContext(ctx, `DELETE FROM apps WHERE id = $1 AND type = 'dashboard'`, payload.ID); err != nil {
			return fmt.Errorf("failed to delete dashboard: %w", err)
		}
		dashboardID := payload.ID
		postCommit = func() error {
			app.InvalidateDashboardThumbnail(dashboardID)
			app.notifyPostgres(ctx, pgNotifyThumbnailPrefix+dashboardID)
			return nil
		}

	case "create_task":
		var payload CreateTaskPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal create_task payload: %w", err)
		}
		auditTS = payload.Timestamp
		folderID, err := resolveFolderPathTx(ctx, tx, payload.Path)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("failed to resolve folder path: %w", err)
			}
			folderID = nil
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO apps (
				id, folder_id, name, content, created_at, updated_at, created_by, updated_by, type
			) VALUES ($1, $2, $3, $4, $5, $5, $6, $6, 'task') ON CONFLICT DO NOTHING`,
			payload.ID, folderID, payload.Name, payload.Content, payload.Timestamp.UTC(), payload.CreatedBy,
		); err != nil {
			return fmt.Errorf("failed to insert task: %w", err)
		}
		if preTaskScheduleReady {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO task_runs (task_id, next_run_at, next_run_type, locked_until, locked_by)
				 VALUES ($1, $2, $3, NULL, NULL)
				 ON CONFLICT(task_id) DO UPDATE SET next_run_at = $2, next_run_type = $3, locked_until = NULL, locked_by = NULL`,
				payload.ID, preTaskNextRunAt, preTaskScheduleType,
			); err != nil {
				return fmt.Errorf("failed to upsert task schedule: %w", err)
			}
			if preTaskScheduleType == "init" {
				taskID, taskContent := payload.ID, payload.Content
				beforeCommit = func() func() {
					return app.recordInitTaskSeenWithRollback(taskID, taskContent)
				}
			}
		}
		postCommit = func() error {
			if !app.NoTasks {
				if preTaskScheduleReady && preTaskScheduleType == "init" {
					taskCtx := ContextWithActor(context.Background(), ActorFromString(payload.CreatedBy))
					runInitTaskAsync(app, taskCtx, payload.ID, payload.Content)
				} else {
					app.forgetInitTaskSeen(payload.ID)
				}
				app.notifyPostgres(ctx, pgNotifyTask)
			}
			return nil
		}

	case "update_task_content":
		var payload UpdateTaskContentPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal update_task_content payload: %w", err)
		}
		auditTS = payload.TimeStamp
		if _, err := tx.ExecContext(ctx,
			`UPDATE apps SET content = $1, updated_at = $2, updated_by = $3 WHERE id = $4 AND type = 'task'`,
			payload.Content, payload.TimeStamp.UTC(), payload.UpdatedBy, payload.ID,
		); err != nil {
			return fmt.Errorf("failed to update task content: %w", err)
		}
		if preTaskScheduleReady {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO task_runs (task_id, next_run_at, next_run_type, locked_until, locked_by)
				 VALUES ($1, $2, $3, NULL, NULL)
				 ON CONFLICT(task_id) DO UPDATE SET next_run_at = $2, next_run_type = $3, locked_until = NULL, locked_by = NULL`,
				payload.ID, preTaskNextRunAt, preTaskScheduleType,
			); err != nil {
				return fmt.Errorf("failed to update task schedule: %w", err)
			}
			if preTaskScheduleType == "init" {
				taskID, taskContent := payload.ID, payload.Content
				beforeCommit = func() func() {
					return app.recordInitTaskSeenWithRollback(taskID, taskContent)
				}
			}
		}
		postCommit = func() error {
			if !app.NoTasks {
				if preTaskScheduleReady && preTaskScheduleType == "init" {
					taskCtx := ContextWithActor(context.Background(), ActorFromString(payload.UpdatedBy))
					runInitTaskAsync(app, taskCtx, payload.ID, payload.Content)
				} else {
					app.forgetInitTaskSeen(payload.ID)
				}
				app.notifyPostgres(ctx, pgNotifyTask)
			}
			return nil
		}

	case "update_task_name":
		var payload UpdateTaskNamePayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal update_task_name payload: %w", err)
		}
		auditTS = payload.TimeStamp
		if _, err := tx.ExecContext(ctx,
			`UPDATE apps SET name = $1, updated_at = $2, updated_by = $3 WHERE id = $4 AND type = 'task'`,
			payload.Name, payload.TimeStamp.UTC(), payload.UpdatedBy, payload.ID,
		); err != nil {
			return fmt.Errorf("failed to update task name: %w", err)
		}

	case "delete_task":
		var payload DeleteTaskPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal delete_task payload: %w", err)
		}
		auditTS = payload.TimeStamp
		if _, err := tx.ExecContext(ctx, `DELETE FROM apps WHERE id = $1 AND type = 'task'`, payload.ID); err != nil {
			return fmt.Errorf("failed to delete task: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_runs WHERE task_id = $1`, payload.ID); err != nil {
			return fmt.Errorf("failed to delete task_runs: %w", err)
		}
		postCommit = func() error {
			unscheduleTask(app, payload.ID)
			app.forgetInitTaskSeen(payload.ID)
			app.notifyPostgres(ctx, pgNotifyTask)
			return nil
		}

	case "create_api_key":
		var payload CreateAPIKeyPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal create_api_key payload: %w", err)
		}
		auditTS = payload.Timestamp
		if strings.HasPrefix(payload.CreatedBy, string(ActorUser)+":") {
			ownerID := strings.TrimPrefix(payload.CreatedBy, string(ActorUser)+":")
			var userRow struct {
				PasswordHash sql.NullString `db:"password_hash"`
				DeletedAt    sql.NullTime   `db:"deleted_at"`
			}
			err := tx.GetContext(ctx, &userRow, `SELECT password_hash, deleted_at FROM users WHERE id = $1`, ownerID)
			if err != nil {
				if !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("failed to check user for api key creation: %w", err)
				}
				if payload.PasswordRev != "" {
					recordAudit = false
					break
				}
			} else {
				if userRow.DeletedAt.Valid {
					recordAudit = false
					break
				}
				if payload.PasswordRev != "" {
					currentRev := ""
					if userRow.PasswordHash.Valid {
						currentRev = ComputePasswordRevision(userRow.PasswordHash.String)
					}
					if subtle.ConstantTimeCompare([]byte(currentRev), []byte(payload.PasswordRev)) != 1 {
						recordAudit = false
						break
					}
				}
				if payload.SessionID != "" {
					var sessCreatedAt time.Time
					sessErr := tx.GetContext(ctx, &sessCreatedAt, `SELECT created_at FROM sessions WHERE id = $1 AND user_id = $2`, payload.SessionID, ownerID)
					if sessErr != nil {
						if errors.Is(sessErr, sql.ErrNoRows) {
							recordAudit = false
							break
						}
						return fmt.Errorf("failed to verify session for api key creation: %w", sessErr)
					}
					if app.SessionExp > 0 && time.Since(sessCreatedAt) > app.SessionExp {
						recordAudit = false
						break
					}
				}
			}
		}
		perms, err := json.Marshal(payload.Permissions)
		if err != nil {
			return fmt.Errorf("failed to marshal api key permissions: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO api_keys (
				id, hash, salt, name, permissions, created_at, updated_at, created_by, updated_by
			) VALUES ($1, $2, $3, $4, $5, $6, $6, $7, $7) ON CONFLICT DO NOTHING`,
			payload.ID, payload.Hash, payload.Salt, payload.Name, string(perms), payload.Timestamp.UTC(), payload.CreatedBy,
		); err != nil {
			return fmt.Errorf("failed to insert api key: %w", err)
		}

	case "delete_api_key":
		var payload DeleteAPIKeyPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal delete_api_key payload: %w", err)
		}
		auditTS = payload.TimeStamp
		if _, err := tx.ExecContext(ctx, `DELETE FROM api_keys WHERE id = $1`, payload.ID); err != nil {
			return fmt.Errorf("failed to delete api key: %w", err)
		}

	case "update_api_key_permissions":
		var payload UpdateAPIKeyPermissionsPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal update_api_key_permissions payload: %w", err)
		}
		auditTS = payload.Timestamp
		perms, err := json.Marshal(payload.Permissions)
		if err != nil {
			return fmt.Errorf("failed to marshal api key permissions: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE api_keys SET permissions = $1, updated_at = $2, updated_by = $3 WHERE id = $4`,
			string(perms), payload.Timestamp.UTC(), payload.UpdatedBy, payload.ID,
		); err != nil {
			return fmt.Errorf("failed to update api key permissions: %w", err)
		}

	case "create_user":
		var payload CreateUserPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal create_user payload: %w", err)
		}
		auditTS = payload.Timestamp
		var existingCount int
		if err := tx.GetContext(ctx, &existingCount, `SELECT COUNT(*) FROM users WHERE id != $1`, payload.ID); err != nil {
			return fmt.Errorf("failed to check existing users: %w", err)
		}
		if existingCount > 0 {
			recordAudit = false
			break
		}
		email := strings.TrimSpace(strings.ToLower(payload.Email))
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO users (
				id, email, name, password_hash, created_at, updated_at, created_by, updated_by
			) VALUES ($1, $2, $3, $4, $5, $5, $6, $6) ON CONFLICT DO NOTHING`,
			payload.ID, email, payload.Name, payload.PasswordHash, payload.Timestamp.UTC(), payload.CreatedBy,
		); err != nil {
			return fmt.Errorf("failed to insert user: %w", err)
		}
		postCommit = func() error {
			rt := app.rt()
			rt.loginCheckMu.Lock()
			var secretErr error
			if !app.IsLoginRequired() || len(app.GetJWTSecret()) == 0 {
				// Always latch LoginRequired=true once the user row committed so direct SQLite mode
				// can never fail open to ActorNoAuth on a transient secret-load error.
				app.SetLoginRequired(true)
				if err := loadJWTSecretForce(app); err != nil {
					secretErr = fmt.Errorf("failed to load JWT secret: %w", err)
				}
			}
			rt.loginCheckMu.Unlock()
			app.notifyPostgres(ctx, pgNotifyLoginRequired)
			return secretErr
		}

	case "create_session":
		var payload CreateSessionPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal create_session payload: %w", err)
		}
		auditTS = payload.Timestamp.UTC()
		var userRow struct {
			PasswordHash sql.NullString `db:"password_hash"`
			DeletedAt    sql.NullTime   `db:"deleted_at"`
		}
		if err := tx.GetContext(ctx, &userRow, `SELECT password_hash, deleted_at FROM users WHERE id = $1`, payload.UserID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				recordAudit = false
				break
			}
			return fmt.Errorf("failed to verify active user for session: %w", err)
		}
		if userRow.DeletedAt.Valid {
			recordAudit = false
			break
		}
		if payload.PasswordRev != "" {
			currentRev := ""
			if userRow.PasswordHash.Valid {
				currentRev = ComputePasswordRevision(userRow.PasswordHash.String)
			}
			if subtle.ConstantTimeCompare([]byte(currentRev), []byte(payload.PasswordRev)) != 1 {
				recordAudit = false
				break
			}
		}
		if app.SessionExp > 0 {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM sessions WHERE user_id = $1 AND created_at < $2`,
				payload.UserID, time.Now().UTC().Add(-app.SessionExp),
			); err != nil {
				return fmt.Errorf("failed to delete expired sessions: %w", err)
			}
		}
		var pwdRevArg any
		if payload.PasswordRev != "" {
			pwdRevArg = payload.PasswordRev
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO sessions (id, user_id, hash, salt, created_at, password_rev) VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
			payload.ID, payload.UserID, payload.Hash, payload.Salt, payload.Timestamp.UTC(), pwdRevArg,
		); err != nil {
			return fmt.Errorf("failed to insert session: %w", err)
		}

	case "delete_session":
		var payload DeleteSessionPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal delete_session payload: %w", err)
		}
		auditTS = payload.Timestamp
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = $1`, payload.ID); err != nil {
			return fmt.Errorf("failed to delete session: %w", err)
		}

	case "delete_user":
		var payload DeleteUserPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal delete_user payload: %w", err)
		}
		auditTS = payload.Timestamp
		var alreadyDeleted bool
		err := tx.GetContext(ctx, &alreadyDeleted, `SELECT deleted_at IS NOT NULL FROM users WHERE id = $1`, payload.ID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				recordAudit = false
				break
			}
			return fmt.Errorf("failed to check target user: %w", err)
		}
		if !alreadyDeleted {
			var otherActiveCount int
			if err := tx.GetContext(ctx, &otherActiveCount, `SELECT COUNT(*) FROM users WHERE deleted_at IS NULL AND id != $1`, payload.ID); err != nil {
				return fmt.Errorf("failed to count remaining active users: %w", err)
			}
			if otherActiveCount < 1 {
				recordAudit = false
				break
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = $1`, payload.ID); err != nil {
			return fmt.Errorf("failed to delete user sessions: %w", err)
		}
		userActor := (&Actor{Type: ActorUser, ID: payload.ID}).String()
		if _, err := tx.ExecContext(ctx, `DELETE FROM invites WHERE created_by = $1`, userActor); err != nil {
			return fmt.Errorf("failed to delete user invites: %w", err)
		}
		if payload.KeepAPIKeys {
			if _, err := tx.ExecContext(ctx,
				`UPDATE api_keys SET created_by = NULL, updated_at = $1, updated_by = $2 WHERE created_by = $3`,
				payload.Timestamp.UTC(), payload.DeletedBy, userActor,
			); err != nil {
				return fmt.Errorf("failed to detach user api keys: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, `DELETE FROM api_keys WHERE created_by = $1`, userActor); err != nil {
				return fmt.Errorf("failed to delete user api keys: %w", err)
			}
		}
		if !alreadyDeleted {
			if _, err := tx.ExecContext(ctx,
				`UPDATE users SET deleted_at = $1, deleted_by = $2 WHERE id = $3 AND deleted_at IS NULL`,
				payload.Timestamp.UTC(), payload.DeletedBy, payload.ID,
			); err != nil {
				return fmt.Errorf("failed to soft delete user: %w", err)
			}
		}

	case "update_user_password":
		var payload UpdateUserPasswordPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal update_user_password payload: %w", err)
		}
		auditTS = payload.Timestamp
		var userRow struct {
			PasswordHash sql.NullString `db:"password_hash"`
			DeletedAt    sql.NullTime   `db:"deleted_at"`
		}
		if err := tx.GetContext(ctx, &userRow, `SELECT password_hash, deleted_at FROM users WHERE id = $1`, payload.UserID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				recordAudit = false
				break
			}
			return fmt.Errorf("failed to check user for password update: %w", err)
		}
		if userRow.DeletedAt.Valid {
			recordAudit = false
			break
		}
		if payload.PreviousPasswordRev != "" {
			currentRev := ""
			if userRow.PasswordHash.Valid {
				currentRev = ComputePasswordRevision(userRow.PasswordHash.String)
			}
			if subtle.ConstantTimeCompare([]byte(currentRev), []byte(payload.PreviousPasswordRev)) != 1 {
				recordAudit = false
				break
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET password_hash = $1, updated_at = $2, updated_by = $3 WHERE id = $4`,
			payload.PasswordHash, payload.Timestamp.UTC(), payload.UpdatedBy, payload.UserID,
		); err != nil {
			return fmt.Errorf("failed to update user password: %w", err)
		}
		query := `DELETE FROM sessions WHERE user_id = $1`
		args := []any{payload.UserID}
		if payload.ExcludeSessionID != "" {
			query += ` AND id != $2`
			args = append(args, payload.ExcludeSessionID)
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("failed to delete user sessions: %w", err)
		}
		if payload.ExcludeSessionID != "" {
			newRev := ComputePasswordRevision(payload.PasswordHash)
			if _, err := tx.ExecContext(ctx,
				`UPDATE sessions SET password_rev = $1 WHERE id = $2 AND user_id = $3`,
				newRev, payload.ExcludeSessionID, payload.UserID,
			); err != nil {
				return fmt.Errorf("failed to update session password revision: %w", err)
			}
		}
		if payload.RevokeAPIKeys {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM api_keys WHERE created_by = $1`,
				(&Actor{Type: ActorUser, ID: payload.UserID}).String(),
			); err != nil {
				return fmt.Errorf("failed to delete user api keys on password change: %w", err)
			}
		}

	case "update_user_name":
		var payload UpdateUserNamePayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal update_user_name payload: %w", err)
		}
		auditTS = payload.Timestamp
		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET name = $1, updated_at = $2, updated_by = $3 WHERE id = $4`,
			payload.Name, payload.Timestamp.UTC(), payload.UpdatedBy, payload.UserID,
		); err != nil {
			return fmt.Errorf("failed to update user name: %w", err)
		}

	case "create_invite":
		var payload CreateInvitePayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal create_invite payload: %w", err)
		}
		auditTS = payload.Timestamp
		codeHash := payload.CodeHash
		if codeHash == "" {
			codeHash = normalizeInviteCodeHash(payload.Code)
		}
		// Reject if the inviting user was concurrently soft-deleted (users are only soft-deleted;
		// SSO users may not have a local users row, so sql.ErrNoRows is allowed).
		if creator := ActorFromString(payload.CreatedBy); creator != nil && creator.Type == ActorUser && creator.ID != "" {
			var deletedAt sql.NullTime
			err := tx.GetContext(ctx, &deletedAt, `SELECT deleted_at FROM users WHERE id = $1`, creator.ID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("failed to verify invite creator: %w", err)
			}
			if err == nil && deletedAt.Valid {
				recordAudit = false
				break
			}
		}
		email := strings.TrimSpace(strings.ToLower(payload.Email))
		var sameCodeExists bool
		if err := tx.GetContext(ctx, &sameCodeExists, `SELECT EXISTS(SELECT 1 FROM invites WHERE code_hash = $1)`, codeHash); err != nil {
			return fmt.Errorf("failed to check invite code: %w", err)
		}
		if sameCodeExists {
			recordAudit = false
			break
		}
		var activeUserExists bool
		if err := tx.GetContext(ctx, &activeUserExists, `SELECT EXISTS(SELECT 1 FROM users WHERE lower(trim(email)) = $1 AND deleted_at IS NULL)`, email); err != nil {
			return fmt.Errorf("failed to check active user: %w", err)
		}
		if activeUserExists {
			recordAudit = false
			break
		}
		var pendingInviteExists bool
		if err := tx.GetContext(ctx, &pendingInviteExists, `SELECT EXISTS(SELECT 1 FROM invites WHERE lower(trim(email)) = $1)`, email); err != nil {
			return fmt.Errorf("failed to check pending invite: %w", err)
		}
		if pendingInviteExists {
			recordAudit = false
			break
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO invites (code_hash, email, created_at, created_by) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
			codeHash, email, payload.Timestamp.UTC(), payload.CreatedBy,
		); err != nil {
			return fmt.Errorf("failed to insert invite: %w", err)
		}

	case "claim_invite":
		var payload ClaimInvitePayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal claim_invite payload: %w", err)
		}
		auditTS = payload.Timestamp
		codeHash := payload.CodeHash
		if codeHash == "" {
			codeHash = normalizeInviteCodeHash(payload.Code)
		}
		email := strings.TrimSpace(strings.ToLower(payload.Email))
		var alreadyCreated bool
		if err := tx.GetContext(ctx, &alreadyCreated, `SELECT EXISTS(SELECT 1 FROM users WHERE id = $1)`, payload.UserId); err != nil {
			return fmt.Errorf("failed to check existing user id: %w", err)
		}
		if alreadyCreated {
			if _, err := tx.ExecContext(ctx, `DELETE FROM invites WHERE code_hash = $1`, codeHash); err != nil {
				return fmt.Errorf("failed to delete invite: %w", err)
			}
			recordAudit = false
			break
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM invites WHERE code_hash = $1 AND lower(trim(email)) = $2`, codeHash, email)
		if err != nil {
			return fmt.Errorf("failed to delete invite: %w", err)
		}
		rowsDeleted, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("failed to check deleted invite rows: %w", err)
		}
		if rowsDeleted == 0 {
			recordAudit = false
			break
		}
		var activeEmailExists bool
		if err := tx.GetContext(ctx, &activeEmailExists, `SELECT EXISTS(SELECT 1 FROM users WHERE lower(trim(email)) = $1 AND deleted_at IS NULL)`, email); err != nil {
			return fmt.Errorf("failed to check active email: %w", err)
		}
		if activeEmailExists {
			if _, err := tx.ExecContext(ctx, `DELETE FROM invites WHERE lower(trim(email)) = $1`, email); err != nil {
				return fmt.Errorf("failed to clean up stale invites: %w", err)
			}
			recordAudit = false
			break
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM invites WHERE lower(trim(email)) = $1`, email); err != nil {
			return fmt.Errorf("failed to clean up duplicate invites: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $5)`,
			payload.UserId, email, payload.Name, payload.PasswordHash, payload.Timestamp.UTC(),
		); err != nil {
			return fmt.Errorf("failed to insert claimed user: %w", err)
		}

	case "delete_invite":
		var payload DeleteInvitePayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal delete_invite payload: %w", err)
		}
		auditTS = payload.Timestamp
		if payload.Email != "" {
			_, err = tx.ExecContext(ctx, `DELETE FROM invites WHERE lower(trim(email)) = $1`, strings.TrimSpace(strings.ToLower(payload.Email)))
		} else {
			_, err = tx.ExecContext(ctx, `DELETE FROM invites WHERE code_hash = $1`, normalizeInviteCodeHash(payload.Code))
		}
		if err != nil {
			return fmt.Errorf("failed to delete invite: %w", err)
		}

	case "create_folder":
		var payload CreateFolderPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal create_folder payload: %w", err)
		}
		auditTS = payload.Timestamp
		if payload.ParentFolderID != nil {
			var parentExists bool
			if err := tx.GetContext(ctx, &parentExists, `SELECT EXISTS(SELECT 1 FROM folders WHERE id = $1)`, *payload.ParentFolderID); err != nil {
				return fmt.Errorf("failed to verify parent folder: %w", err)
			}
			if !parentExists {
				return fmt.Errorf("parent folder no longer exists")
			}
			parentDepth, err := getFolderDepth(tx, ctx, payload.ParentFolderID)
			if err != nil {
				return fmt.Errorf("failed to check parent folder depth: %w", err)
			}
			if parentDepth >= maxFolderDepth {
				return fmt.Errorf("folder nesting depth exceeds maximum (%d)", maxFolderDepth)
			}
		}
		var dupExists bool
		if err := tx.GetContext(ctx, &dupExists,
			`SELECT EXISTS(SELECT 1 FROM folders WHERE parent_folder_id IS NOT DISTINCT FROM $1 AND name = $2 AND id != $3)`,
			payload.ParentFolderID, payload.Name, payload.ID,
		); err != nil {
			return fmt.Errorf("failed to check duplicate folder: %w", err)
		}
		if dupExists {
			return fmt.Errorf("folder %q already exists", payload.Name)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO folders (id, parent_folder_id, name, created_at, updated_at, created_by, updated_by)
			 VALUES ($1, $2, $3, $4, $4, $5, $5) ON CONFLICT DO NOTHING`,
			payload.ID, payload.ParentFolderID, payload.Name, payload.Timestamp.UTC(), payload.CreatedBy,
		); err != nil {
			return fmt.Errorf("failed to insert folder: %w", err)
		}

	case "delete_folder":
		var payload DeleteFolderPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal delete_folder payload: %w", err)
		}
		auditTS = payload.Timestamp
		var deletedApps []struct {
			ID   string `db:"id"`
			Type string `db:"type"`
		}
		if err := tx.SelectContext(ctx, &deletedApps, `
			WITH RECURSIVE folder_tree(id) AS (
				SELECT id FROM folders WHERE id = $1
				UNION
				SELECT f.id FROM folders f JOIN folder_tree ft ON f.parent_folder_id = ft.id
			)
			DELETE FROM apps WHERE folder_id IN (SELECT id FROM folder_tree)
			RETURNING id, type
		`, payload.ID); err != nil {
			return fmt.Errorf("failed to delete apps in folder: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			WITH RECURSIVE folder_tree(id) AS (
				SELECT id FROM folders WHERE id = $1
				UNION
				SELECT f.id FROM folders f JOIN folder_tree ft ON f.parent_folder_id = ft.id
			)
			DELETE FROM folders WHERE id IN (SELECT id FROM folder_tree)
		`, payload.ID); err != nil {
			return fmt.Errorf("failed to delete folder: %w", err)
		}
		var orphanedTaskIDs []string
		if err := tx.SelectContext(ctx, &orphanedTaskIDs, `
			SELECT task_id FROM task_runs
			WHERE task_id NOT IN (SELECT id FROM apps WHERE type = 'task')
		`); err != nil {
			return fmt.Errorf("failed to find orphaned task_runs: %w", err)
		}
		if len(orphanedTaskIDs) > 0 {
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM task_runs
				WHERE task_id NOT IN (SELECT id FROM apps WHERE type = 'task')
			`); err != nil {
				return fmt.Errorf("failed to clean up orphaned task_runs: %w", err)
			}
		}
		postCommit = func() error {
			var deletedDashboardIDs []string
			for _, deleted := range deletedApps {
				if deleted.Type == "dashboard" {
					app.InvalidateDashboardThumbnail(deleted.ID)
					deletedDashboardIDs = append(deletedDashboardIDs, deleted.ID)
				}
			}
			if len(deletedDashboardIDs) > 32 {
				app.notifyPostgres(ctx, pgNotifyThumbnailCleanup)
			} else {
				for _, id := range deletedDashboardIDs {
					app.notifyPostgres(ctx, pgNotifyThumbnailPrefix+id)
				}
			}
			for _, tid := range orphanedTaskIDs {
				unscheduleTask(app, tid)
				app.forgetInitTaskSeen(tid)
			}
			if len(orphanedTaskIDs) > 0 {
				app.notifyPostgres(ctx, pgNotifyTask)
			}
			return nil
		}

	case "move_items":
		var payload MoveItemsPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal move_items payload: %w", err)
		}
		auditTS = payload.Timestamp
		if payload.ToFolderID != nil {
			var destExists bool
			if err := tx.GetContext(ctx, &destExists, `SELECT EXISTS(SELECT 1 FROM folders WHERE id = $1)`, *payload.ToFolderID); err != nil {
				return fmt.Errorf("failed to check destination folder existence: %w", err)
			}
			if !destExists {
				return fmt.Errorf("destination folder no longer exists")
			}
		}
		destDepth, err := getFolderDepth(tx, ctx, payload.ToFolderID)
		if err != nil {
			return fmt.Errorf("failed to check destination folder depth: %w", err)
		}
		for _, appID := range payload.Apps {
			if appID == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE apps SET folder_id = $1, updated_at = $2, updated_by = $3 WHERE id = $4`,
				payload.ToFolderID, payload.Timestamp.UTC(), payload.MovedBy, appID,
			); err != nil {
				return fmt.Errorf("failed to move app %s: %w", appID, err)
			}
		}
		for _, folderID := range payload.Folders {
			if folderID == "" {
				continue
			}
			var folderName string
			if err := tx.GetContext(ctx, &folderName, `SELECT name FROM folders WHERE id = $1`, folderID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return fmt.Errorf("failed to look up folder %s: %w", folderID, err)
			}
			if payload.ToFolderID != nil {
				isCircular, err := isFolderInSubtree(tx, ctx, folderID, *payload.ToFolderID)
				if err != nil {
					return fmt.Errorf("failed to check circular reference for folder %s: %w", folderID, err)
				}
				if isCircular {
					return fmt.Errorf("cannot move folder into its own subtree")
				}
			}
			subHeight, err := getFolderSubtreeHeight(tx, ctx, folderID)
			if err != nil {
				return fmt.Errorf("failed to check subtree height for folder %s: %w", folderID, err)
			}
			if destDepth+1+subHeight > maxFolderDepth {
				return fmt.Errorf("folder nesting depth exceeds maximum (%d)", maxFolderDepth)
			}
			var dupExists bool
			if err := tx.GetContext(ctx, &dupExists,
				`SELECT EXISTS(SELECT 1 FROM folders WHERE parent_folder_id IS NOT DISTINCT FROM $1 AND name = $2 AND id != $3)`,
				payload.ToFolderID, folderName, folderID,
			); err != nil {
				return fmt.Errorf("failed to check duplicate folder name for %s: %w", folderID, err)
			}
			if dupExists {
				return fmt.Errorf("folder %q already exists in target folder", folderName)
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE folders SET parent_folder_id = $1, updated_at = $2, updated_by = $3 WHERE id = $4`,
				payload.ToFolderID, payload.Timestamp.UTC(), payload.MovedBy, folderID,
			); err != nil {
				return fmt.Errorf("failed to move folder %s: %w", folderID, err)
			}
		}

	case "rename_folder":
		var payload RenameFolderPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal rename_folder payload: %w", err)
		}
		auditTS = payload.Timestamp
		var parentID *string
		if err := tx.GetContext(ctx, &parentID, `SELECT parent_folder_id FROM folders WHERE id = $1`, payload.ID); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("failed to look up folder parent: %w", err)
			}
		} else {
			var dupExists bool
			if err := tx.GetContext(ctx, &dupExists,
				`SELECT EXISTS(SELECT 1 FROM folders WHERE parent_folder_id IS NOT DISTINCT FROM $1 AND name = $2 AND id != $3)`,
				parentID, payload.Name, payload.ID,
			); err != nil {
				return fmt.Errorf("failed to check duplicate folder name: %w", err)
			}
			if dupExists {
				return fmt.Errorf("folder %q already exists", payload.Name)
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE folders SET name = $1, updated_at = $2, updated_by = $3 WHERE id = $4`,
			payload.Name, payload.Timestamp.UTC(), payload.RenamedBy, payload.ID,
		); err != nil {
			return fmt.Errorf("failed to rename folder: %w", err)
		}

	default:
		return fmt.Errorf("unknown state action: %s", action)
	}

	if recordAudit {
		if err := insertAuditLogTx(ctx, tx, action, actorStr, rawPayload, auditTS); err != nil {
			return fmt.Errorf("failed to write audit_log for %s: %w", action, err)
		}
	}

	var revertBeforeCommit func()
	if beforeCommit != nil {
		revertBeforeCommit = beforeCommit()
	}

	if err := tx.Commit(); err != nil {
		if revertBeforeCommit != nil {
			revertBeforeCommit()
		}
		return fmt.Errorf("failed to commit state transaction for %s: %w", action, err)
	}
	// Release SQLite write mutex before running postCommit hooks (which may execute DB reads/writes).
	if unlockSQLite != nil {
		unlockSQLite()
	}

	if postCommit != nil {
		if err := postCommit(); err != nil {
			return err
		}
	}

	return nil
}
