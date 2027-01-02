// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/nrednav/cuid2"
	"golang.org/x/crypto/bcrypt"
)

var (
	ErrUserSetupCompleted     = errors.New("user setup already completed")
	ErrInviteAlreadyClaimed   = errors.New("invite has already been claimed")
	ErrEmailAlreadyRegistered = errors.New("email is already registered")
	ErrCannotDeleteLastUser   = errors.New("cannot delete the last user")
	ErrUserNotFound           = errors.New("user not found")
)

const setupClaimStaleTimeout = 30 * time.Second

func claimSetup(app *App, ctx context.Context) (bool, error) {
	if !app.IsNATSMode() || app.ConfigKV == nil {
		return false, nil
	}

	claimValue := []byte(fmt.Sprintf("%d", time.Now().UnixNano()))
	_, err := app.ConfigKV.Create(ctx, CONFIG_KEY_SETUP_CLAIM, claimValue)
	if err == nil {
		return true, nil
	}

	if !errors.Is(err, jetstream.ErrKeyExists) {
		return false, fmt.Errorf("failed to claim setup: %w", err)
	}

	// Key already exists. Check if setup is already completed or if the claim is stale.
	var userCount int
	dbErr := app.Sqlite.GetContext(ctx, &userCount, `SELECT COUNT(*) FROM users`)
	if dbErr == nil && userCount > 0 {
		return false, ErrUserSetupCompleted
	}

	entry, getErr := app.ConfigKV.Get(ctx, CONFIG_KEY_SETUP_CLAIM)
	if getErr != nil {
		if errors.Is(getErr, jetstream.ErrKeyNotFound) {
			// Key was purged between Create and Get; try claiming again
			_, retryErr := app.ConfigKV.Create(ctx, CONFIG_KEY_SETUP_CLAIM, claimValue)
			if retryErr == nil {
				return true, nil
			}
			if errors.Is(retryErr, jetstream.ErrKeyExists) {
				return false, ErrUserSetupCompleted
			}
			return false, fmt.Errorf("failed to claim setup on retry: %w", retryErr)
		}
		return false, fmt.Errorf("failed to check setup claim: %w", getErr)
	}

	if time.Since(entry.Created()) > setupClaimStaleTimeout {
		if app.Logger != nil {
			app.Logger.Warn("Stale setup claim detected; purging and reclaiming", slog.Duration("age", time.Since(entry.Created())))
		}
		_ = app.ConfigKV.Purge(ctx, CONFIG_KEY_SETUP_CLAIM)
		_, retryErr := app.ConfigKV.Create(ctx, CONFIG_KEY_SETUP_CLAIM, claimValue)
		if retryErr == nil {
			return true, nil
		}
		if errors.Is(retryErr, jetstream.ErrKeyExists) {
			return false, ErrUserSetupCompleted
		}
		return false, fmt.Errorf("failed to reclaim setup: %w", retryErr)
	}

	return false, ErrUserSetupCompleted
}

type User struct {
	ID           string     `db:"id" json:"id"`
	Email        string     `db:"email" json:"email"`
	Name         string     `db:"name" json:"name"`
	PasswordHash string     `db:"password_hash" json:"-"`
	CreatedAt    time.Time  `db:"created_at" json:"createdAt"`
	UpdatedAt    time.Time  `db:"updated_at" json:"updatedAt"`
	DeletedAt    *time.Time `db:"deleted_at" json:"deletedAt,omitempty"`
	CreatedBy    *string    `db:"created_by" json:"-"`
	UpdatedBy    *string    `db:"updated_by" json:"-"`
	DeletedBy    *string    `db:"deleted_by" json:"-"`
}

type CreateUserPayload struct {
	ID           string    `json:"id"`
	Email        string    `json:"email"`
	Name         string    `json:"name"`
	PasswordHash string    `json:"passwordHash"`
	Timestamp    time.Time `json:"timestamp"`
	CreatedBy    string    `json:"createdBy"`
}

func CreateAdminUser(app *App, ctx context.Context, email string, password string, name string) (string, error) {
	if app.SSOLoginURL != "" {
		return "", ErrUserSetupCompleted
	}

	email = strings.TrimSpace(strings.ToLower(email))
	name = strings.TrimSpace(name)
	if name == "" {
		name = email
	}

	// Check if any users have ever been created (fail closed even if rows were soft-deleted)
	var count int
	err := app.Sqlite.GetContext(ctx, &count, `SELECT COUNT(*) FROM users`)
	if err != nil {
		return "", fmt.Errorf("failed to check existing users: %w", err)
	}
	if count > 0 {
		return "", ErrUserSetupCompleted
	}

	claimed, err := claimSetup(app, ctx)
	if err != nil {
		return "", err
	}

	var success bool
	if claimed {
		defer func() {
			if !success {
				rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = app.ConfigKV.Purge(rollbackCtx, CONFIG_KEY_SETUP_CLAIM)
			}
		}()
	}

	// Generate password hash
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("failed to hash password: %w", err)
	}

	actor := ActorFromContext(ctx)
	createdBy := ""
	if actor != nil {
		createdBy = actor.String()
	}

	id := cuid2.Generate()
	payload := CreateUserPayload{
		ID:           id,
		Email:        email,
		Name:         name,
		PasswordHash: string(passwordHash),
		Timestamp:    time.Now(),
		CreatedBy:    createdBy,
	}

	err = app.SubmitState(ctx, "create_user", payload)
	if err != nil {
		return "", err
	}

	// Verify that this user was actually created and not rejected by invariant enforcement
	var exists bool
	err = app.Sqlite.GetContext(ctx, &exists, `SELECT EXISTS(SELECT 1 FROM users WHERE id = $1 AND deleted_at IS NULL)`, id)
	if err != nil {
		return "", fmt.Errorf("failed to verify user creation: %w", err)
	}
	if !exists {
		return "", ErrUserSetupCompleted
	}

	success = true
	return id, nil
}

func logIgnoredAdminFlags(app *App, ctx context.Context) {
	if app.Logger == nil {
		return
	}

	email := strings.TrimSpace(strings.ToLower(app.AdminEmail))

	var passwordHash sql.NullString
	err := app.Sqlite.GetContext(ctx, &passwordHash, `SELECT password_hash FROM users WHERE lower(trim(email)) = $1 AND deleted_at IS NULL`, email)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			var userCount int
			if countErr := app.Sqlite.GetContext(ctx, &userCount, `SELECT COUNT(*) FROM users WHERE deleted_at IS NULL`); countErr == nil && userCount == 0 {
				app.Logger.Info("Skipping initial admin user creation because user setup is already in progress", slog.String("email", email))
				return
			}
			app.Logger.Warn("Ignoring --admin-email and --admin-password because users already exist; configured email does not match any existing user", slog.String("email", email))
			return
		}
		app.Logger.Warn("Ignoring --admin-email and --admin-password because user setup is already completed", slog.String("email", email), slog.Any("error", err))
		return
	}

	if !passwordHash.Valid || bcrypt.CompareHashAndPassword([]byte(passwordHash.String), []byte(app.AdminPassword)) != nil {
		app.Logger.Warn("Ignoring --admin-email and --admin-password because users already exist; configured password does not match the existing user", slog.String("email", email))
		return
	}

	app.Logger.Info("Skipping initial admin user creation because users already exist; --admin-email and --admin-password are only used on first startup and can be removed", slog.String("email", email))
}

func HandleCreateUser(app *App, data []byte) bool {
	var payload CreateUserPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to unmarshal create user payload", slog.Any("error", err))
		}
		return false
	}

	tx, err := app.Sqlite.Begin()
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to begin transaction", slog.Any("error", err))
		}
		return false
	}
	defer func() { _ = tx.Rollback() }()

	// Ensure database invariant: only the initial user can be created via create_user
	var existingCount int
	err = tx.QueryRow(`SELECT COUNT(*) FROM users WHERE id != $1`, payload.ID).Scan(&existingCount)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to check existing users in HandleCreateUser", slog.Any("error", err))
		}
		return false
	}
	if existingCount > 0 {
		if app.Logger != nil {
			app.Logger.Warn("ignoring create_user event because an active user already exists", slog.String("id", payload.ID))
		}
		return true
	}

	email := strings.TrimSpace(strings.ToLower(payload.Email))
	_, err = tx.Exec(
		`INSERT INTO users (
			id, email, name, password_hash, created_at, updated_at, created_by, updated_by
		) VALUES ($1, $2, $3, $4, $5, $5, $6, $6) ON CONFLICT DO NOTHING`,
		payload.ID, email, payload.Name, payload.PasswordHash, payload.Timestamp, payload.CreatedBy,
	)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to insert user into DB", slog.Any("error", err))
		}
		return false
	}

	err = tx.Commit()
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to commit transaction", slog.Any("error", err))
		}
		return false
	}

	if !app.IsLoginRequired() {
		app.SetLoginRequired(true)
		if err := loadJWTSecretForce(app); err != nil {
			if app.Logger != nil {
				app.Logger.Error("Failed to load JWT secret", slog.Any("error", err))
			}
			return false
		}
	}
	return true
}

type DeleteInvitePayload struct {
	Email string `json:"email,omitempty"`
	// Code is kept for backwards compatibility when replaying older NATS state events
	Code      string    `json:"code,omitempty"`
	Timestamp time.Time `json:"timestamp"`
	// NOTE: Not used, but might want to log this in the future
	DeletedBy string `json:"deletedBy"`
}

func DeleteInvite(app *App, ctx context.Context, email string) error {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" {
		return fmt.Errorf("invite not found")
	}
	// Check if invite exists
	var exists bool
	err := app.Sqlite.GetContext(ctx, &exists,
		`SELECT EXISTS(SELECT 1 FROM invites WHERE lower(trim(email)) = $1)`,
		email)
	if err != nil {
		return fmt.Errorf("failed to check invite existence: %w", err)
	}
	if !exists {
		return fmt.Errorf("invite not found")
	}

	payload := DeleteInvitePayload{
		Email:     email,
		Timestamp: time.Now(),
		DeletedBy: actor.String(),
	}

	return app.SubmitState(ctx, "delete_invite", payload)
}

func HandleDeleteInvite(app *App, data []byte) bool {
	var payload DeleteInvitePayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal delete invite payload", slog.Any("error", err))
		return false
	}

	if payload.Email != "" {
		_, err = app.Sqlite.Exec(
			`DELETE FROM invites WHERE lower(trim(email)) = $1`,
			strings.TrimSpace(strings.ToLower(payload.Email)),
		)
	} else {
		_, err = app.Sqlite.Exec(
			`DELETE FROM invites WHERE code_hash = $1`,
			normalizeInviteCodeHash(payload.Code),
		)
	}
	if err != nil {
		app.Logger.Error("failed to delete invite from DB", slog.Any("error", err))
		return false
	}
	return true
}

type UpdateUserPasswordPayload struct {
	UserID              string    `json:"userId"`
	PasswordHash        string    `json:"passwordHash"`
	PreviousPasswordRev string    `json:"previousPasswordRev,omitempty"`
	Timestamp           time.Time `json:"timestamp"`
	UpdatedBy           string    `json:"updatedBy"`
	ExcludeSessionID    string    `json:"excludeSessionId,omitempty"`
	RevokeAPIKeys       bool      `json:"revokeApiKeys,omitempty"`
}

func getUser(app *App, ctx context.Context, id string) (*User, error) {
	var user User
	err := app.Sqlite.GetContext(ctx, &user, `SELECT * FROM users WHERE id = $1 AND deleted_at IS NULL`, id)
	if err != nil {
		return nil, fmt.Errorf("user not found: %w", err)
	}
	return &user, nil
}

func UpdateUserPassword(app *App, ctx context.Context, userID string, currentPassword string, newPassword string, excludeSessionID string, revokeAPIKeys bool) error {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}

	// Get current user to check password
	user, err := getUser(app, ctx, userID)
	if err != nil {
		return err
	}

	// Validate current password
	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(currentPassword)); err != nil {
		return fmt.Errorf("invalid current password")
	}

	// Generate new password hash
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("failed to hash password: %w", err)
	}

	payload := UpdateUserPasswordPayload{
		UserID:              userID,
		PasswordHash:        string(passwordHash),
		PreviousPasswordRev: ComputePasswordRevision(user.PasswordHash),
		Timestamp:           time.Now(),
		UpdatedBy:           actor.String(),
		ExcludeSessionID:    excludeSessionID,
		RevokeAPIKeys:       revokeAPIKeys,
	}

	if err := app.SubmitState(ctx, "update_user_password", payload); err != nil {
		return err
	}

	var storedHash string
	if err := app.Sqlite.GetContext(ctx, &storedHash, `SELECT password_hash FROM users WHERE id = $1 AND deleted_at IS NULL`, userID); err != nil {
		return fmt.Errorf("failed to verify password update: %w", err)
	}
	if storedHash != string(passwordHash) {
		return fmt.Errorf("invalid current password")
	}
	return nil
}

func HandleUpdateUserPassword(app *App, data []byte) bool {
	var payload UpdateUserPasswordPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to unmarshal update user password payload", slog.Any("error", err))
		}
		return false
	}

	tx, err := app.Sqlite.Begin()
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to begin transaction", slog.Any("error", err))
		}
		return false
	}
	defer func() { _ = tx.Rollback() }()

	// Verify user is active and (when PreviousPasswordRev is provided) password has not changed concurrently.
	var currentHash sql.NullString
	var deletedAt sql.NullTime
	err = tx.QueryRow(`SELECT password_hash, deleted_at FROM users WHERE id = $1`, payload.UserID).Scan(&currentHash, &deletedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if app.Logger != nil {
				app.Logger.Warn("ignoring update_user_password event for unknown user", slog.String("user_id", payload.UserID))
			}
			return true
		}
		if app.Logger != nil {
			app.Logger.Error("failed to check user in HandleUpdateUserPassword", slog.Any("error", err))
		}
		return false
	}
	if deletedAt.Valid {
		if app.Logger != nil {
			app.Logger.Warn("ignoring update_user_password event for deleted user", slog.String("user_id", payload.UserID))
		}
		return true
	}
	if payload.PreviousPasswordRev != "" {
		currentRev := ""
		if currentHash.Valid {
			currentRev = ComputePasswordRevision(currentHash.String)
		}
		if subtle.ConstantTimeCompare([]byte(currentRev), []byte(payload.PreviousPasswordRev)) != 1 {
			if app.Logger != nil {
				app.Logger.Warn("ignoring stale update_user_password event after concurrent password change", slog.String("user_id", payload.UserID))
			}
			return true
		}
	}

	// Update password hash
	_, err = tx.Exec(
		`UPDATE users SET password_hash = $1, updated_at = $2, updated_by = $3 WHERE id = $4`,
		payload.PasswordHash, payload.Timestamp, payload.UpdatedBy, payload.UserID,
	)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to update user password in DB", slog.Any("error", err))
		}
		return false
	}

	// Invalidate other sessions for this user
	query := `DELETE FROM sessions WHERE user_id = $1`
	args := []any{payload.UserID}
	if payload.ExcludeSessionID != "" {
		query += ` AND id != $2`
		args = append(args, payload.ExcludeSessionID)
	}
	_, err = tx.Exec(query, args...)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to delete user sessions", slog.Any("error", err))
		}
		return false
	}

	// Keep the session that initiated the password change bound to the new password revision
	if payload.ExcludeSessionID != "" {
		newRev := ComputePasswordRevision(payload.PasswordHash)
		_, err = tx.Exec(
			`UPDATE sessions SET password_rev = $1 WHERE id = $2 AND user_id = $3`,
			newRev, payload.ExcludeSessionID, payload.UserID,
		)
		if err != nil {
			if app.Logger != nil {
				app.Logger.Error("failed to update session password revision", slog.Any("error", err))
			}
			return false
		}
	}

	// Optionally revoke API keys created by this user on password change (opt-in)
	if payload.RevokeAPIKeys {
		_, err = tx.Exec(
			`DELETE FROM api_keys WHERE created_by = $1`,
			(&Actor{Type: ActorUser, ID: payload.UserID}).String(),
		)
		if err != nil {
			if app.Logger != nil {
				app.Logger.Error("failed to delete user api keys on password change", slog.Any("error", err))
			}
			return false
		}
	}

	err = tx.Commit()
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to commit transaction", slog.Any("error", err))
		}
		return false
	}
	return true
}

type UpdateUserNamePayload struct {
	UserID    string    `json:"userId"`
	Name      string    `json:"name"`
	Timestamp time.Time `json:"timestamp"`
	UpdatedBy string    `json:"updatedBy"`
}

func UpdateUserName(app *App, ctx context.Context, userID string, newName string) error {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}

	newName = strings.TrimSpace(newName)
	if newName == "" {
		return fmt.Errorf("name cannot be empty")
	}

	payload := UpdateUserNamePayload{
		UserID:    userID,
		Name:      newName,
		Timestamp: time.Now(),
		UpdatedBy: actor.String(),
	}

	return app.SubmitState(ctx, "update_user_name", payload)
}

func HandleUpdateUserName(app *App, data []byte) bool {
	var payload UpdateUserNamePayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal update user name payload", slog.Any("error", err))
		return false
	}

	_, err = app.Sqlite.Exec(
		`UPDATE users SET name = $1, updated_at = $2, updated_by = $3 WHERE id = $4`,
		payload.Name, payload.Timestamp, payload.UpdatedBy, payload.UserID,
	)
	if err != nil {
		app.Logger.Error("failed to update user name in DB", slog.Any("error", err))
		return false
	}

	return true
}

type UserList struct {
	Users                    []User   `json:"users"`
	Invites                  []Invite `json:"invites"`
	InviteValidTimeInSeconds int64    `json:"inviteValidTimeInSeconds"`
}

func ListUsers(app *App, ctx context.Context, sort string, order string) (UserList, error) {
	var orderBy string
	switch sort {
	case "name":
		orderBy = "name"
	case "email":
		orderBy = "email"
	default:
		orderBy = "created_at"
	}

	if order != "asc" && order != "desc" {
		order = "desc"
	}

	users := []User{}
	err := app.Sqlite.SelectContext(ctx, &users,
		fmt.Sprintf(`SELECT *
		 FROM users
		 WHERE deleted_at IS NULL
		 ORDER BY %s %s`, orderBy, order))
	if err != nil {
		return UserList{}, fmt.Errorf("error listing users: %w", err)
	}

	// Get invites ordered by creation date
	invites := []Invite{}
	err = app.Sqlite.SelectContext(ctx, &invites,
		`SELECT email, created_at
		 FROM invites
		 ORDER BY created_at DESC`)
	if err != nil {
		return UserList{}, fmt.Errorf("error listing invites: %w", err)
	}

	return UserList{
		Users:                    users,
		Invites:                  invites,
		InviteValidTimeInSeconds: int64(app.InviteExp.Seconds()),
	}, nil
}

type DeleteUserPayload struct {
	ID          string    `json:"id"`
	Timestamp   time.Time `json:"timestamp"`
	DeletedBy   string    `json:"deletedBy"`
	KeepAPIKeys bool      `json:"keepApiKeys,omitempty"`
}

func DeleteUser(app *App, ctx context.Context, id string, revokeAPIKeys bool) error {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}
	var count int
	err := app.Sqlite.GetContext(ctx, &count, `SELECT COUNT(*) FROM users WHERE id = $1 AND deleted_at IS NULL`, id)
	if err != nil {
		return fmt.Errorf("failed to query user: %w", err)
	}
	if count == 0 {
		return ErrUserNotFound
	}

	// Don't allow deleting the last active user
	err = app.Sqlite.GetContext(ctx, &count, `SELECT COUNT(*) FROM users WHERE deleted_at IS NULL`)
	if err != nil {
		return fmt.Errorf("failed to check remaining users: %w", err)
	}
	if count <= 1 {
		return ErrCannotDeleteLastUser
	}

	err = app.SubmitState(ctx, "delete_user", DeleteUserPayload{
		ID:          id,
		Timestamp:   time.Now(),
		DeletedBy:   actor.String(),
		KeepAPIKeys: !revokeAPIKeys,
	})
	if err != nil {
		return fmt.Errorf("failed to submit delete user state: %w", err)
	}

	// Verify that the user was actually deleted and not rejected by the last-user invariant
	var stillActive bool
	err = app.Sqlite.GetContext(ctx, &stillActive, `SELECT EXISTS(SELECT 1 FROM users WHERE id = $1 AND deleted_at IS NULL)`, id)
	if err != nil {
		return fmt.Errorf("failed to verify user deletion: %w", err)
	}
	if stillActive {
		return ErrCannotDeleteLastUser
	}
	return nil
}

func HandleDeleteUser(app *App, data []byte) bool {
	var payload DeleteUserPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to unmarshal delete user payload", slog.Any("error", err))
		}
		return false
	}

	tx, err := app.Sqlite.Begin()
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to begin transaction", slog.Any("error", err))
		}
		return false
	}
	defer func() { _ = tx.Rollback() }()

	// Check whether the target user exists and whether it is already soft-deleted (idempotent replay)
	var alreadyDeleted bool
	err = tx.QueryRow(`SELECT deleted_at IS NOT NULL FROM users WHERE id = $1`, payload.ID).Scan(&alreadyDeleted)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if app.Logger != nil {
				app.Logger.Warn("ignoring delete_user event because user does not exist", slog.String("user_id", payload.ID))
			}
			return true
		}
		if app.Logger != nil {
			app.Logger.Error("failed to check target user in HandleDeleteUser", slog.Any("error", err))
		}
		return false
	}

	if !alreadyDeleted {
		// Enforce invariant atomically: never delete the last active user.
		var otherActiveCount int
		err = tx.QueryRow(`SELECT COUNT(*) FROM users WHERE deleted_at IS NULL AND id != $1`, payload.ID).Scan(&otherActiveCount)
		if err != nil {
			if app.Logger != nil {
				app.Logger.Error("failed to count remaining active users in HandleDeleteUser", slog.Any("error", err))
			}
			return false
		}
		if otherActiveCount < 1 {
			if app.Logger != nil {
				app.Logger.Warn("ignoring delete_user event because it would delete the last active user", slog.String("user_id", payload.ID))
			}
			return true
		}
	}

	// Delete user's sessions first
	_, err = tx.Exec(
		`DELETE FROM sessions WHERE user_id = $1`,
		payload.ID,
	)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to delete user sessions", slog.Any("error", err))
		}
		return false
	}

	// Delete invites created by this user
	_, err = tx.Exec(
		`DELETE FROM invites WHERE created_by = $1`,
		(&Actor{Type: ActorUser, ID: payload.ID}).String(),
	)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to delete user invites", slog.Any("error", err))
		}
		return false
	}

	// Revoke API keys created by this user by default, or detach them into
	// workspace-level keys if the admin explicitly opted out (KeepAPIKeys=true).
	userActor := (&Actor{Type: ActorUser, ID: payload.ID}).String()
	if payload.KeepAPIKeys {
		_, err = tx.Exec(
			`UPDATE api_keys SET created_by = NULL, updated_at = $1, updated_by = $2 WHERE created_by = $3`,
			payload.Timestamp,
			payload.DeletedBy,
			userActor,
		)
		if err != nil {
			if app.Logger != nil {
				app.Logger.Error("failed to detach user api keys on user deletion", slog.Any("error", err))
			}
			return false
		}
	} else {
		_, err = tx.Exec(
			`DELETE FROM api_keys WHERE created_by = $1`,
			userActor,
		)
		if err != nil {
			if app.Logger != nil {
				app.Logger.Error("failed to delete user api keys", slog.Any("error", err))
			}
			return false
		}
	}

	// Then soft delete the user if not already soft-deleted
	if !alreadyDeleted {
		_, err = tx.Exec(
			`UPDATE users SET deleted_at = $1, deleted_by = $2 WHERE id = $3 AND deleted_at IS NULL`,
			payload.Timestamp,
			payload.DeletedBy,
			payload.ID,
		)
		if err != nil {
			if app.Logger != nil {
				app.Logger.Error("failed to soft delete user", slog.Any("error", err))
			}
			return false
		}
	}

	err = tx.Commit()
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to commit transaction", slog.Any("error", err))
		}
		return false
	}
	return true
}

type Invite struct {
	Code      string    `db:"-" json:"code,omitempty"`
	CodeHash  string    `db:"code_hash" json:"-"`
	Email     string    `db:"email" json:"email"`
	CreatedAt time.Time `db:"created_at" json:"createdAt"`
	CreatedBy *string   `db:"created_by" json:"-"`
}

func hashInviteCode(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

func normalizeInviteCodeHash(codeOrHash string) string {
	if len(codeOrHash) == 64 {
		if _, err := hex.DecodeString(codeOrHash); err == nil {
			return strings.ToLower(codeOrHash)
		}
	}
	return hashInviteCode(codeOrHash)
}

func isInviteExpired(createdAt time.Time, expiration time.Duration) bool {
	return time.Since(createdAt) > expiration
}

func GetInvite(app *App, ctx context.Context, code string) (*Invite, error) {
	var invite Invite
	err := app.Sqlite.GetContext(ctx, &invite,
		`SELECT email, created_at FROM invites WHERE code_hash = $1`,
		hashInviteCode(code))
	if err != nil {
		return nil, fmt.Errorf("invite not found")
	}
	if isInviteExpired(invite.CreatedAt, app.InviteExp) {
		return nil, fmt.Errorf("invite has expired")
	}
	return &invite, nil
}

type CreateInvitePayload struct {
	CodeHash string `json:"codeHash,omitempty"`
	// Code is kept for backwards compatibility when replaying older NATS state events
	Code      string    `json:"code,omitempty"`
	Email     string    `json:"email"`
	Timestamp time.Time `json:"timestamp"`
	CreatedBy string    `json:"createdBy"`
}

func CreateInvite(app *App, ctx context.Context, email string) (*Invite, error) {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return nil, fmt.Errorf("no actor in context")
	}
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" {
		return nil, fmt.Errorf("email is required")
	}

	// Check if email is already registered
	var existingUser bool
	err := app.Sqlite.GetContext(ctx, &existingUser,
		`SELECT EXISTS(SELECT 1 FROM users WHERE lower(trim(email)) = $1 AND deleted_at IS NULL)`,
		email)
	if err != nil {
		return nil, fmt.Errorf("failed to check existing user: %w", err)
	}
	if existingUser {
		return nil, ErrEmailAlreadyRegistered
	}

	// Check if there's already a pending invite
	var existingInvite bool
	err = app.Sqlite.GetContext(ctx, &existingInvite,
		`SELECT EXISTS(SELECT 1 FROM invites WHERE lower(trim(email)) = $1)`,
		email)
	if err != nil {
		return nil, fmt.Errorf("failed to check existing invite: %w", err)
	}
	if existingInvite {
		return nil, fmt.Errorf("invite already exists for this email")
	}

	code := generateInviteCode()
	codeHash := hashInviteCode(code)
	var exists bool
	err = app.Sqlite.GetContext(ctx, &exists,
		`SELECT EXISTS(SELECT 1 FROM invites WHERE code_hash = $1)`,
		codeHash)
	if err != nil {
		return nil, fmt.Errorf("failed to check invite code uniqueness: %w", err)
	}
	if exists {
		return nil, fmt.Errorf("failed to generate unique invite code, please try again")
	}

	payload := CreateInvitePayload{
		CodeHash:  codeHash,
		Email:     email,
		Timestamp: time.Now(),
		CreatedBy: actor.String(),
	}

	err = app.SubmitState(ctx, "create_invite", payload)
	if err != nil {
		return nil, err
	}

	// Verify that this invite was actually created and not rejected by invariant enforcement
	var created bool
	err = app.Sqlite.GetContext(ctx, &created, `SELECT EXISTS(SELECT 1 FROM invites WHERE code_hash = $1)`, codeHash)
	if err != nil {
		return nil, fmt.Errorf("failed to verify invite creation: %w", err)
	}
	if !created {
		var nowRegistered bool
		if checkErr := app.Sqlite.GetContext(ctx, &nowRegistered,
			`SELECT EXISTS(SELECT 1 FROM users WHERE lower(trim(email)) = $1 AND deleted_at IS NULL)`,
			email); checkErr == nil && nowRegistered {
			return nil, ErrEmailAlreadyRegistered
		}
		return nil, fmt.Errorf("invite already exists for this email")
	}

	return &Invite{
		Code:      code,
		Email:     email,
		CreatedAt: payload.Timestamp,
	}, nil
}

func HandleCreateInvite(app *App, data []byte) bool {
	var payload CreateInvitePayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to unmarshal create invite payload", slog.Any("error", err))
		}
		return false
	}

	codeHash := payload.CodeHash
	if codeHash == "" {
		codeHash = normalizeInviteCodeHash(payload.Code)
	}
	email := strings.TrimSpace(strings.ToLower(payload.Email))

	tx, err := app.Sqlite.Begin()
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to begin transaction", slog.Any("error", err))
		}
		return false
	}
	defer func() { _ = tx.Rollback() }()

	// Reject if the inviting user was concurrently soft-deleted (users are only soft-deleted;
	// SSO users may not have a local users row, so sql.ErrNoRows is allowed).
	if creator := ActorFromString(payload.CreatedBy); creator != nil && creator.Type == ActorUser && creator.ID != "" {
		var deletedAt sql.NullTime
		err := tx.QueryRow(`SELECT deleted_at FROM users WHERE id = $1`, creator.ID).Scan(&deletedAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			if app.Logger != nil {
				app.Logger.Error("failed to verify invite creator in HandleCreateInvite", slog.Any("error", err))
			}
			return false
		}
		if err == nil && deletedAt.Valid {
			if app.Logger != nil {
				app.Logger.Warn("ignoring create_invite event from deleted user", slog.String("user_id", creator.ID))
			}
			return true
		}
	}

	// Idempotent replay of the exact same invite
	var sameCodeExists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM invites WHERE code_hash = $1)`, codeHash).Scan(&sameCodeExists); err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to check existing invite code", slog.Any("error", err))
		}
		return false
	}
	if sameCodeExists {
		return true
	}

	// Enforce invariants: do not create an invite for an already-active user or duplicate pending invite
	var activeUserExists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM users WHERE lower(trim(email)) = $1 AND deleted_at IS NULL)`, email).Scan(&activeUserExists); err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to check existing user in HandleCreateInvite", slog.Any("error", err))
		}
		return false
	}
	if activeUserExists {
		if app.Logger != nil {
			app.Logger.Warn("ignoring create_invite event because email is already registered")
		}
		return true
	}

	var pendingInviteExists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM invites WHERE lower(trim(email)) = $1)`, email).Scan(&pendingInviteExists); err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to check existing invite in HandleCreateInvite", slog.Any("error", err))
		}
		return false
	}
	if pendingInviteExists {
		if app.Logger != nil {
			app.Logger.Warn("ignoring create_invite event because pending invite already exists")
		}
		return true
	}

	_, err = tx.Exec(
		`INSERT INTO invites (
			code_hash, email, created_at, created_by
		) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
		codeHash, email, payload.Timestamp, payload.CreatedBy,
	)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to insert invite into DB", slog.Any("error", err))
		}
		return false
	}

	if err := tx.Commit(); err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to commit transaction", slog.Any("error", err))
		}
		return false
	}
	return true
}

// generateInviteCode creates a secure random 12-character invite code using
// characters that are unambiguous (no 0/O or 1/l confusion)
func generateInviteCode() string {
	const charset = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
	const length = 12

	b := make([]byte, length)
	for i := range b {
		// Use crypto/rand for secure random numbers
		randomNum, err := rand.Int(rand.Reader, big.NewInt(int64(len(charset))))
		if err != nil {
			// This should never happen in practice - indicates a serious system error
			fmt.Printf("Error generating random string: %v\n", err)
			os.Exit(1)
		}
		b[i] = charset[randomNum.Int64()]
	}
	return string(b)
}

type ClaimInvitePayload struct {
	CodeHash string `json:"codeHash,omitempty"`
	// Code is kept for backwards compatibility when replaying older NATS state events
	Code         string    `json:"code,omitempty"`
	Email        string    `json:"email"`
	Name         string    `json:"name"`
	PasswordHash string    `json:"passwordHash"`
	UserId       string    `json:"userId"`
	Timestamp    time.Time `json:"timestamp"`
}

func ClaimInvite(app *App, ctx context.Context, code string, name string, password string) (string, error) {
	codeHash := hashInviteCode(code)
	// Get invite details
	var invite Invite
	err := app.Sqlite.GetContext(ctx, &invite,
		`SELECT * FROM invites WHERE code_hash = $1`,
		codeHash)
	if err != nil {
		return "", fmt.Errorf("invalid invite code")
	}
	if isInviteExpired(invite.CreatedAt, app.InviteExp) {
		return "", fmt.Errorf("invite has expired")
	}

	// Check if email is already registered
	email := strings.TrimSpace(strings.ToLower(invite.Email))
	var existingUser bool
	err = app.Sqlite.GetContext(ctx, &existingUser,
		`SELECT EXISTS(SELECT 1 FROM users WHERE lower(trim(email)) = $1 AND deleted_at IS NULL)`,
		email)
	if err != nil {
		return "", fmt.Errorf("failed to check existing user: %w", err)
	}
	if existingUser {
		return "", ErrEmailAlreadyRegistered
	}

	// Generate password hash
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("failed to hash password: %w", err)
	}

	userId := cuid2.Generate()
	payload := ClaimInvitePayload{
		CodeHash:     codeHash,
		Email:        email,
		Name:         name,
		PasswordHash: string(passwordHash),
		UserId:       userId,
		Timestamp:    time.Now(),
	}

	err = app.SubmitState(ctx, "claim_invite", payload)
	if err != nil {
		return "", fmt.Errorf("failed to submit claim invite state: %w", err)
	}

	// Verify that this user was actually created and not rejected by invariant enforcement
	var created bool
	err = app.Sqlite.GetContext(ctx, &created, `SELECT EXISTS(SELECT 1 FROM users WHERE id = $1 AND deleted_at IS NULL)`, userId)
	if err != nil {
		return "", fmt.Errorf("failed to verify user creation: %w", err)
	}
	if !created {
		return "", ErrInviteAlreadyClaimed
	}
	return userId, nil
}

func HandleClaimInvite(app *App, data []byte) bool {
	var payload ClaimInvitePayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to unmarshal claim invite payload", slog.Any("error", err))
		}
		return false
	}

	tx, err := app.Sqlite.Begin()
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to begin transaction", slog.Any("error", err))
		}
		return false
	}
	defer func() { _ = tx.Rollback() }()

	codeHash := payload.CodeHash
	if codeHash == "" {
		codeHash = normalizeInviteCodeHash(payload.Code)
	}
	email := strings.TrimSpace(strings.ToLower(payload.Email))

	// Idempotent replay: if this exact user ID already exists, ensure the invite is removed and ack.
	var alreadyCreated bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM users WHERE id = $1)`, payload.UserId).Scan(&alreadyCreated)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to check existing user id in HandleClaimInvite", slog.Any("error", err))
		}
		return false
	}
	if alreadyCreated {
		if _, err := tx.Exec(`DELETE FROM invites WHERE code_hash = $1`, codeHash); err != nil {
			if app.Logger != nil {
				app.Logger.Error("failed to delete invite during replay", slog.Any("error", err))
			}
			return false
		}
		if err := tx.Commit(); err != nil {
			if app.Logger != nil {
				app.Logger.Error("failed to commit transaction", slog.Any("error", err))
			}
			return false
		}
		return true
	}

	// Atomically consume the single-use invite inside the transaction.
	res, err := tx.Exec(
		`DELETE FROM invites WHERE code_hash = $1 AND lower(trim(email)) = $2`,
		codeHash, email,
	)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to delete invite", slog.Any("error", err))
		}
		return false
	}
	rowsDeleted, err := res.RowsAffected()
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to check deleted invite rows", slog.Any("error", err))
		}
		return false
	}
	if rowsDeleted == 0 {
		if app.Logger != nil {
			app.Logger.Warn("ignoring claim_invite event because invite no longer exists", slog.String("user_id", payload.UserId))
		}
		return true
	}

	// Enforce active-email uniqueness invariant before inserting.
	// The partial unique index idx_users_active_email also enforces this at the schema level.
	var activeEmailExists bool
	err = tx.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM users WHERE lower(trim(email)) = $1 AND deleted_at IS NULL)`,
		email,
	).Scan(&activeEmailExists)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to check existing email in HandleClaimInvite", slog.Any("error", err))
		}
		return false
	}
	if activeEmailExists {
		if app.Logger != nil {
			app.Logger.Warn("ignoring claim_invite event because email is already registered", slog.String("user_id", payload.UserId))
		}
		// Clean up any lingering invites for this already-registered email.
		if _, err := tx.Exec(`DELETE FROM invites WHERE lower(trim(email)) = $1`, email); err != nil {
			if app.Logger != nil {
				app.Logger.Error("failed to clean up stale invites", slog.Any("error", err))
			}
			return false
		}
		if err := tx.Commit(); err != nil {
			if app.Logger != nil {
				app.Logger.Error("failed to commit transaction", slog.Any("error", err))
			}
			return false
		}
		return true
	}

	// Clean up any other pending invites for the same email (e.g. legacy duplicates)
	if _, err := tx.Exec(`DELETE FROM invites WHERE lower(trim(email)) = $1`, email); err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to clean up duplicate invites for email", slog.Any("error", err))
		}
		return false
	}

	// Create the user
	_, err = tx.Exec(
		`INSERT INTO users (
			id, email, name, password_hash, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $5)`,
		payload.UserId, email, payload.Name, payload.PasswordHash, payload.Timestamp,
	)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to insert user into DB", slog.Any("error", err))
		}
		return false
	}

	err = tx.Commit()
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to commit transaction", slog.Any("error", err))
		}
		return false
	}

	return true
}

type InviteList struct {
	Invites []Invite `json:"invites"`
}

func ListInvites(app *App, ctx context.Context) (InviteList, error) {
	var invites []Invite
	err := app.Sqlite.SelectContext(ctx,
		&invites,
		`SELECT email, created_at
			 FROM invites
			 ORDER BY created_at DESC`)
	if err != nil {
		return InviteList{}, fmt.Errorf("failed to list invites: %w", err)
	}
	return InviteList{Invites: invites}, nil
}
