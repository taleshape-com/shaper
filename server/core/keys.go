// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"shaper/server/util"
	"strings"
	"time"

	"github.com/nrednav/cuid2"
)

const API_KEY_PREFIX = "shaperkey."

const (
	PermissionGenerateJWT = "jwt"
	PermissionDeploy      = "deploy"
	// PermissionDeployValidate allows validating dashboards before deploying
	// them and listing deployed apps (e.g. for "shaper pull"). Validation runs
	// the dashboard SQL against the database and only redacts errors; it is not
	// a strict read-only boundary.
	PermissionDeployValidate = "deploy:validate"
	// PermissionDeployDryRunLegacy is the former name of
	// PermissionDeployValidate. Existing API keys and CLI tokens may still
	// carry it, so it grants the same access. New keys use the new name.
	PermissionDeployDryRunLegacy = "deploy:dry-run"
	PermissionQueryData          = "data:query"
	PermissionIngestData         = "data:ingest"
	PermissionReadMetrics        = "metrics"
	PermissionReadDashboard      = "dashboard:read"
	PermissionDashboardPreview   = "dashboard:preview"
	PermissionReadSchema         = "schema:read"
)

var AllPermissions = []string{
	PermissionGenerateJWT,
	PermissionDeploy,
	PermissionDeployValidate,
	PermissionQueryData,
	PermissionIngestData,
	PermissionReadMetrics,
	PermissionReadDashboard,
	PermissionDashboardPreview,
	PermissionReadSchema,
}

// CLIDevPermissions are the non-deploy permissions granted to CLI tokens:
// schema inspection, validation and temporary previews. These cannot read
// query results, but validation does run the dashboard SQL.
var CLIDevPermissions = []string{
	PermissionReadSchema,
	PermissionDeployValidate,
	PermissionDashboardPreview,
}

// CLIFullPermissions adds deploy access to CLIDevPermissions for interactive
// CLI sessions when editing is enabled on the server.
var CLIFullPermissions = []string{
	PermissionReadSchema,
	PermissionDeployValidate,
	PermissionDashboardPreview,
	PermissionDeploy,
}

// IsAllowedCLIPermission reports whether p is permitted on a long-lived CLI token.
func IsAllowedCLIPermission(p string) bool {
	switch p {
	case PermissionReadSchema, PermissionDeployValidate, PermissionDeployDryRunLegacy, PermissionDashboardPreview, PermissionDeploy:
		return true
	default:
		return false
	}
}

// NormalizePermissions replaces legacy permission names with their current
// names and removes duplicates.
func NormalizePermissions(perms []string) []string {
	if perms == nil {
		return nil
	}
	seen := make(map[string]bool, len(perms))
	result := make([]string, 0, len(perms))
	for _, p := range perms {
		if p == PermissionDeployDryRunLegacy {
			p = PermissionDeployValidate
		}
		if !seen[p] {
			seen[p] = true
			result = append(result, p)
		}
	}
	return result
}

type APIKey struct {
	ID              string    `db:"id" json:"id"`
	Name            string    `db:"name" json:"name"`
	Hash            string    `db:"hash" json:"-"`
	Salt            string    `db:"salt" json:"-"`
	PermissionsList []string  `db:"-" json:"permissions"`
	CreatedAt       time.Time `db:"created_at" json:"createdAt"`
	CreatedBy       *string   `db:"created_by" json:"createdBy,omitempty"`
}

type APIKeyListResult struct {
	Keys []APIKey `json:"keys"`
}

type CreateAPIKeyPayload struct {
	ID          string    `json:"id"`
	Timestamp   time.Time `json:"timestamp"`
	Name        string    `json:"name"`
	Hash        string    `json:"hash"`
	Salt        string    `json:"salt"`
	Permissions []string  `json:"permissions"`
	CreatedBy   string    `json:"createdBy"`
	PasswordRev string    `json:"passwordRev,omitempty"`
	SessionID   string    `json:"sessionId,omitempty"`
}

func ListAPIKeys(app *App, ctx context.Context) (APIKeyListResult, error) {
	if app.NoAPIKeys {
		return APIKeyListResult{}, fmt.Errorf("API keys are disabled")
	}
	type dbKey struct {
		APIKey
		Permissions *string `db:"permissions"`
	}
	keys := []dbKey{}
	err := app.Sqlite.SelectContext(ctx, &keys,
		`SELECT id, name, permissions, created_at, created_by
		 FROM api_keys
		 ORDER BY created_at desc`)
	if err != nil {
		return APIKeyListResult{}, fmt.Errorf("error listing api keys: %w", err)
	}

	result := make([]APIKey, len(keys))
	for i := range keys {
		result[i] = keys[i].APIKey
		if keys[i].Permissions == nil || *keys[i].Permissions == "" {
			result[i].PermissionsList = []string{}
		} else {
			_ = json.Unmarshal([]byte(*keys[i].Permissions), &result[i].PermissionsList)
			result[i].PermissionsList = NormalizePermissions(result[i].PermissionsList)
		}
	}

	return APIKeyListResult{Keys: result}, nil
}

func validateAPIKeyPermissions(app *App, permissions []string, existing map[string]bool) ([]string, error) {
	normalized := NormalizePermissions(permissions)
	allowed := make(map[string]bool, len(AllPermissions))
	for _, p := range AllPermissions {
		allowed[p] = true
	}
	for _, p := range normalized {
		if !allowed[p] {
			return nil, fmt.Errorf("invalid permission %q", p)
		}
		if existing != nil && existing[p] {
			continue
		}
		if app.NoIngest && p == PermissionIngestData {
			return nil, fmt.Errorf("permission %q is not allowed when data ingestion is disabled", p)
		}
		if app.NoCustomSQL && (p == PermissionQueryData || p == PermissionDashboardPreview) {
			return nil, fmt.Errorf("permission %q is not allowed when custom SQL is disabled", p)
		}
	}
	return normalized, nil
}

func CreateAPIKey(app *App, ctx context.Context, name string, permissions []string) (string, string, error) {
	if app.NoAPIKeys {
		return "", "", fmt.Errorf("API keys are disabled")
	}
	actor := ActorFromContext(ctx)
	if actor == nil {
		return "", "", fmt.Errorf("no actor in context")
	}
	validatedPerms, err := validateAPIKeyPermissions(app, permissions, nil)
	if err != nil {
		return "", "", err
	}
	name = strings.TrimSpace(name)
	id := cuid2.Generate()
	suffix := util.GenerateRandomString(32)
	key := fmt.Sprintf("%s%s.%s", API_KEY_PREFIX, id, suffix)

	salt := util.GenerateRandomString(32)
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte(key))
	hash := hex.EncodeToString(mac.Sum(nil))

	var passwordRev string
	var sessionID string
	if actor.Type == ActorUser {
		if actor.PasswordRev != "" || actor.SessionID != "" {
			// Bind directly to the caller's validated JWT credentials so an in-flight request
			// from a concurrently revoked session cannot re-read a rotated password_hash.
			passwordRev = actor.PasswordRev
			sessionID = actor.SessionID
		} else if app.Sqlite != nil {
			var passwordHash sql.NullString
			err := app.Sqlite.GetContext(ctx, &passwordHash, `SELECT password_hash FROM users WHERE id = $1 AND deleted_at IS NULL`, actor.ID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", "", fmt.Errorf("failed to verify user state: %w", err)
			}
			if passwordHash.Valid {
				passwordRev = ComputePasswordRevision(passwordHash.String)
			}
		}
	}

	payload := CreateAPIKeyPayload{
		ID:          id,
		Timestamp:   time.Now(),
		Name:        name,
		Hash:        hash,
		Salt:        salt,
		Permissions: validatedPerms,
		CreatedBy:   actor.String(),
		PasswordRev: passwordRev,
		SessionID:   sessionID,
	}
	err = app.SubmitState(ctx, "create_api_key", payload)
	if err != nil {
		return "", "", err
	}
	if app.Sqlite != nil {
		var exists bool
		if checkErr := app.Sqlite.GetContext(ctx, &exists, `SELECT EXISTS(SELECT 1 FROM api_keys WHERE id = $1)`, id); checkErr != nil {
			return "", "", fmt.Errorf("failed to verify api key creation: %w", checkErr)
		}
		if !exists {
			return "", "", fmt.Errorf("api key could not be created because account credentials changed")
		}
	}
	return id, key, nil
}

func HandleCreateAPIKey(app *App, data []byte) bool {
	var payload CreateAPIKeyPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to unmarshal create api key payload", slog.Any("error", err))
		}
		return false
	}

	perms, err := json.Marshal(payload.Permissions)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to marshal api key permissions", slog.Any("error", err))
		}
		return false
	}

	tx, err := app.Sqlite.Begin()
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to begin transaction for api key creation", slog.Any("error", err))
		}
		return false
	}
	defer func() { _ = tx.Rollback() }()

	if strings.HasPrefix(payload.CreatedBy, string(ActorUser)+":") {
		ownerID := strings.TrimPrefix(payload.CreatedBy, string(ActorUser)+":")
		var passwordHash sql.NullString
		var deletedAt sql.NullTime
		err := tx.QueryRow(`SELECT password_hash, deleted_at FROM users WHERE id = $1`, ownerID).Scan(&passwordHash, &deletedAt)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				if app.Logger != nil {
					app.Logger.Error("failed to check user in HandleCreateAPIKey", slog.Any("error", err))
				}
				return false
			}
			// No local user row: valid for SSO users (PasswordRev is empty); reject if bound to a local password revision.
			if payload.PasswordRev != "" {
				if app.Logger != nil {
					app.Logger.Warn("ignoring create_api_key event for missing user", slog.String("user_id", ownerID))
				}
				return true
			}
		} else {
			if deletedAt.Valid {
				if app.Logger != nil {
					app.Logger.Warn("ignoring create_api_key event for deleted user", slog.String("user_id", ownerID))
				}
				return true
			}
			if payload.PasswordRev != "" {
				currentRev := ""
				if passwordHash.Valid {
					currentRev = ComputePasswordRevision(passwordHash.String)
				}
				if subtle.ConstantTimeCompare([]byte(currentRev), []byte(payload.PasswordRev)) != 1 {
					if app.Logger != nil {
						app.Logger.Warn("ignoring stale create_api_key event after password rotation", slog.String("user_id", ownerID))
					}
					return true
				}
			}
			if payload.SessionID != "" {
				var sessCreatedAt time.Time
				sessErr := tx.QueryRow(`SELECT created_at FROM sessions WHERE id = $1 AND user_id = $2`, payload.SessionID, ownerID).Scan(&sessCreatedAt)
				if sessErr != nil {
					if errors.Is(sessErr, sql.ErrNoRows) {
						if app.Logger != nil {
							app.Logger.Warn("ignoring create_api_key event for revoked session", slog.String("user_id", ownerID))
						}
						return true
					}
					if app.Logger != nil {
						app.Logger.Error("failed to verify session in HandleCreateAPIKey", slog.Any("error", sessErr))
					}
					return false
				}
				if app.SessionExp > 0 && payload.Timestamp.Sub(sessCreatedAt) > app.SessionExp {
					if app.Logger != nil {
						app.Logger.Warn("ignoring create_api_key event for expired session", slog.String("user_id", ownerID))
					}
					return true
				}
			}
		}
	}

	// Insert into DB
	_, err = tx.Exec(
		`INSERT INTO api_keys (
			id, hash, salt, name, permissions, created_at, updated_at, created_by, updated_by
		) VALUES ($1, $2, $3, $4, $5, $6, $6, $7, $7) ON CONFLICT DO NOTHING`,
		payload.ID, payload.Hash, payload.Salt, payload.Name, string(perms), payload.Timestamp, payload.CreatedBy,
	)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to insert api key into DB", slog.Any("error", err))
		}
		return false
	}
	if err := tx.Commit(); err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to commit api key creation", slog.Any("error", err))
		}
		return false
	}
	return true
}

type DeleteAPIKeyPayload struct {
	ID        string    `json:"id"`
	TimeStamp time.Time `json:"timestamp"`
	// NOTE: Not used, but might want to log this in the future
	DeletedBy string `json:"deletedBy"`
}

func DeleteAPIKey(app *App, ctx context.Context, id string) error {
	if app.NoAPIKeys {
		return fmt.Errorf("API keys are disabled")
	}
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}
	var count int
	err := app.Sqlite.GetContext(ctx, &count, `SELECT COUNT(*) FROM api_keys WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("failed to query api key: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("api key not found")
	}
	err = app.SubmitState(ctx, "delete_api_key", DeleteAPIKeyPayload{
		ID:        id,
		TimeStamp: time.Now(),
		DeletedBy: actor.String(),
	})
	if err != nil {
		return fmt.Errorf("failed to submit API key deletion: %w", err)
	}
	return nil
}

func HandleDeleteAPIKey(app *App, data []byte) bool {
	var payload DeleteAPIKeyPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal delete api key payload", slog.Any("error", err))
		return false
	}
	_, err = app.Sqlite.Exec(
		`DELETE FROM api_keys WHERE id = $1`, payload.ID)
	if err != nil {
		app.Logger.Error("failed to execute DELETE statement", slog.Any("error", err))
		return false
	}
	return true
}

type UpdateAPIKeyPermissionsPayload struct {
	ID          string    `json:"id"`
	Permissions []string  `json:"permissions"`
	Timestamp   time.Time `json:"timestamp"`
	UpdatedBy   string    `json:"updatedBy"`
}

func UpdateAPIKeyPermissions(app *App, ctx context.Context, id string, permissions []string) error {
	if app.NoAPIKeys {
		return fmt.Errorf("API keys are disabled")
	}
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}

	var existingPerms map[string]bool
	if app.Sqlite != nil {
		var rawPerms *string
		if err := app.Sqlite.GetContext(ctx, &rawPerms, `SELECT permissions FROM api_keys WHERE id = $1`, id); err == nil && rawPerms != nil && *rawPerms != "" {
			var parsed []string
			if json.Unmarshal([]byte(*rawPerms), &parsed) == nil {
				existingPerms = make(map[string]bool, len(parsed))
				for _, p := range NormalizePermissions(parsed) {
					existingPerms[p] = true
				}
			}
		}
	}

	validatedPerms, err := validateAPIKeyPermissions(app, permissions, existingPerms)
	if err != nil {
		return err
	}

	payload := UpdateAPIKeyPermissionsPayload{
		ID:          id,
		Permissions: validatedPerms,
		Timestamp:   time.Now(),
		UpdatedBy:   actor.String(),
	}

	return app.SubmitState(ctx, "update_api_key_permissions", payload)
}

func HandleUpdateAPIKeyPermissions(app *App, data []byte) bool {
	var payload UpdateAPIKeyPermissionsPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal update api key permissions payload", slog.Any("error", err))
		return false
	}

	perms, err := json.Marshal(payload.Permissions)
	if err != nil {
		app.Logger.Error("failed to marshal api key permissions", slog.Any("error", err))
		return false
	}

	_, err = app.Sqlite.Exec(
		`UPDATE api_keys SET permissions = $1, updated_at = $2, updated_by = $3 WHERE id = $4`,
		string(perms), payload.Timestamp, payload.UpdatedBy, payload.ID,
	)
	if err != nil {
		app.Logger.Error("failed to update api key permissions in DB", slog.Any("error", err))
		return false
	}
	return true
}
