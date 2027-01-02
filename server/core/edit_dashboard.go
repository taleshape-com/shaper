// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/crypto/bcrypt"
)

type UpdateDashboardContentPayload struct {
	ID        string    `json:"id"`
	TimeStamp time.Time `json:"timestamp"`
	Content   string    `json:"content"`
	UpdatedBy string    `json:"updatedBy"`
}

type UpdateDashboardNamePayload struct {
	ID        string    `json:"id"`
	TimeStamp time.Time `json:"timestamp"`
	Name      string    `json:"name"`
	UpdatedBy string    `json:"updatedBy"`
}

type UpdateDashboardVisibilityPayload struct {
	ID         string    `json:"id"`
	TimeStamp  time.Time `json:"timestamp"`
	Visibility string    `json:"visibility"`
	UpdatedBy  string    `json:"updatedBy"`
}

type UpdateDashboardPasswordPayload struct {
	ID           string    `json:"id"`
	TimeStamp    time.Time `json:"timestamp"`
	PasswordHash string    `json:"passwordHash"`
	UpdatedBy    string    `json:"updatedBy"`
}

func ComputeShareRevision(visibility string, passwordHash *string, shareUpdatedAt *time.Time) string {
	h := sha256.New()
	h.Write([]byte(visibility))
	h.Write([]byte{0})
	if passwordHash != nil {
		h.Write([]byte(*passwordHash))
	}
	h.Write([]byte{0})
	if shareUpdatedAt != nil && !shareUpdatedAt.IsZero() {
		h.Write([]byte(shareUpdatedAt.UTC().Format(time.RFC3339Nano)))
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func GetDashboardInfo(app *App, ctx context.Context, id string) (Dashboard, error) {
	if strings.HasPrefix(id, TMP_DASHBOARD_PREFIX) {
		if app.NoCustomSQL {
			return Dashboard{}, fmt.Errorf("custom SQL is disabled")
		}
		entry, err := app.KVGet(ctx, KVBucketTmpDashboards, id)
		if err != nil {
			if errors.Is(err, ErrKVKeyNotFound) {
				return Dashboard{}, ErrDashboardNotFound
			}
			return Dashboard{}, fmt.Errorf("failed to get dashboard: %w", err)
		}
		var d TmpDashboard
		if err := json.Unmarshal(entry.Value, &d); err != nil {
			return Dashboard{}, fmt.Errorf("failed to unmarshal temporary dashboard: %w", err)
		}
		visibility := "private"
		dashboard := Dashboard{
			ID:         id,
			CreatedAt:  entry.CreatedAt,
			UpdatedAt:  entry.CreatedAt,
			Visibility: &visibility,
			Name:       d.Name,
			Path:       d.Path,
			Content:    d.Content,
		}
		return dashboard, nil
	}
	var dashboard Dashboard
	err := app.Sqlite.GetContext(ctx, &dashboard,
		`SELECT id, folder_id, name, content, created_at, updated_at, created_by, updated_by, visibility, password_hash, share_updated_at
		FROM apps
		WHERE id = $1 AND type = 'dashboard'`, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return dashboard, ErrDashboardNotFound
		}
		return dashboard, fmt.Errorf("failed to get dashboard: %w", err)
	}

	// Resolve folder_id to path
	path, err := ResolveFolderIDToPath(app, ctx, dashboard.FolderID)
	if err != nil {
		// If path resolution fails, default to root
		app.Logger.Warn("failed to resolve folder ID to path, defaulting to root", slog.Any("folder_id", dashboard.FolderID), slog.Any("error", err))
		dashboard.Path = "/"
	} else {
		dashboard.Path = path
	}

	if dashboard.Visibility == nil {
		dashboard.Visibility = new(string)
		*dashboard.Visibility = "private"
	} else if app.NoPublicSharing && *dashboard.Visibility == "public" {
		dashboard.Visibility = nil
	} else if app.NoPasswordProtectedSharing && *dashboard.Visibility == "password-protected" {
		dashboard.Visibility = nil
	}

	if dashboard.Visibility != nil {
		dashboard.ShareRevision = ComputeShareRevision(*dashboard.Visibility, dashboard.PasswordHash, dashboard.ShareUpdatedAt)
	}

	return dashboard, nil
}

type PublicDashboardInfo struct {
	ID        string    `db:"id"`
	Name      string    `db:"name"`
	UpdatedAt time.Time `db:"updated_at"`
}

type DashboardShareInfo struct {
	ID            string
	Visibility    *string
	ShareRevision string
}

// GetDashboardShareInfo fetches only visibility and share-revision metadata for a dashboard,
// avoiding folder-path resolution and content reads on unauthenticated public routes.
func GetDashboardShareInfo(app *App, ctx context.Context, id string) (DashboardShareInfo, error) {
	if strings.HasPrefix(id, TMP_DASHBOARD_PREFIX) {
		return DashboardShareInfo{}, ErrDashboardNotFound
	}
	var row struct {
		ID             string     `db:"id"`
		Visibility     *string    `db:"visibility"`
		PasswordHash   *string    `db:"password_hash"`
		ShareUpdatedAt *time.Time `db:"share_updated_at"`
	}
	err := app.Sqlite.GetContext(ctx, &row,
		`SELECT id, visibility, password_hash, share_updated_at
		FROM apps
		WHERE id = $1 AND type = 'dashboard'`, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DashboardShareInfo{}, ErrDashboardNotFound
		}
		return DashboardShareInfo{}, fmt.Errorf("failed to get dashboard share info: %w", err)
	}
	vis := row.Visibility
	if vis == nil {
		v := "private"
		vis = &v
	} else if app.NoPublicSharing && *vis == "public" {
		vis = nil
	} else if app.NoPasswordProtectedSharing && *vis == "password-protected" {
		vis = nil
	}
	var shareRev string
	if vis != nil {
		shareRev = ComputeShareRevision(*vis, row.PasswordHash, row.ShareUpdatedAt)
	}
	return DashboardShareInfo{
		ID:            row.ID,
		Visibility:    vis,
		ShareRevision: shareRev,
	}, nil
}

// GetPublicDashboardInfo returns metadata for a dashboard only when its visibility is "public"
// and public sharing is enabled. Private and password-protected dashboards return nil.
func GetPublicDashboardInfo(app *App, ctx context.Context, id string) *PublicDashboardInfo {
	if app == nil || app.Sqlite == nil || app.NoPublicSharing {
		return nil
	}
	var row struct {
		ID         string    `db:"id"`
		Name       string    `db:"name"`
		Visibility *string   `db:"visibility"`
		UpdatedAt  time.Time `db:"updated_at"`
	}
	err := app.Sqlite.GetContext(ctx, &row,
		`SELECT id, name, visibility, updated_at FROM apps WHERE id = $1 AND type = 'dashboard'`, id)
	if err != nil {
		return nil
	}
	if row.Visibility == nil || *row.Visibility != "public" {
		return nil
	}
	return &PublicDashboardInfo{
		ID:        row.ID,
		Name:      row.Name,
		UpdatedAt: row.UpdatedAt,
	}
}

func GetPublicDashboardName(app *App, ctx context.Context, id string) string {
	info := GetPublicDashboardInfo(app, ctx, id)
	if info == nil {
		return ""
	}
	return info.Name
}

func SaveDashboardName(app *App, ctx context.Context, id string, name string) error {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("dashboard name cannot be empty")
	}
	if len(name) > MaxObjectNameLength {
		return fmt.Errorf("dashboard name exceeds maximum length (%d characters)", MaxObjectNameLength)
	}
	// Get current dashboard to find its folder
	var folderID *string
	err := app.Sqlite.GetContext(ctx, &folderID, `SELECT folder_id FROM apps WHERE id = $1 AND type = 'dashboard'`, id)
	if err != nil {
		return ErrDashboardNotFound
	}
	// Check for duplicate name in same folder (excluding current dashboard)
	var count int
	if folderID == nil {
		err = app.Sqlite.GetContext(ctx, &count,
			`SELECT COUNT(*) FROM apps WHERE name = $1 AND folder_id IS NULL AND type = 'dashboard' AND id != $2`, name, id)
	} else {
		err = app.Sqlite.GetContext(ctx, &count,
			`SELECT COUNT(*) FROM apps WHERE name = $1 AND folder_id = $2 AND type = 'dashboard' AND id != $3`, name, *folderID, id)
	}
	if err != nil {
		return fmt.Errorf("failed to check for duplicate name: %w", err)
	}
	if count > 0 {
		return fmt.Errorf("a dashboard with this name already exists in this folder")
	}
	err = app.SubmitState(ctx, "update_dashboard_name", UpdateDashboardNamePayload{
		ID:        id,
		TimeStamp: time.Now(),
		Name:      name,
		UpdatedBy: actor.String(),
	})
	if err != nil {
		return fmt.Errorf("failed to submit dashboard name update: %w", err)
	}
	return nil
}

func SaveDashboardVisibility(app *App, ctx context.Context, id string, visibility string) error {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}
	var count int
	err := app.Sqlite.GetContext(ctx, &count, `SELECT COUNT(*) FROM apps WHERE id = $1 AND type = 'dashboard'`, id)
	if err != nil {
		return fmt.Errorf("failed to query dashboard: %w", err)
	}
	if count == 0 {
		return ErrDashboardNotFound
	}
	if visibility == "" {
		visibility = "private"
	}
	if visibility != "public" && visibility != "private" && visibility != "password-protected" {
		return fmt.Errorf("invalid visibility value: %s", visibility)
	}
	if app.NoPublicSharing && visibility == "public" {
		return fmt.Errorf("Public dashboard sharing is disabled")
	}
	if app.NoPasswordProtectedSharing && visibility == "password-protected" {
		return fmt.Errorf("Password-protected dashboard sharing is disabled")
	}
	err = app.SubmitState(ctx, "update_dashboard_visibility", UpdateDashboardVisibilityPayload{
		ID:         id,
		TimeStamp:  time.Now(),
		Visibility: visibility,
		UpdatedBy:  actor.String(),
	})
	if err != nil {
		return fmt.Errorf("failed to submit dashboard visibility update: %w", err)
	}
	return nil
}

func SaveDashboardQuery(app *App, ctx context.Context, id string, content string) error {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}

	if strings.HasPrefix(id, TMP_DASHBOARD_PREFIX) {
		if app.NoCustomSQL {
			return fmt.Errorf("custom SQL is disabled")
		}
		if !app.KVHasBucket(KVBucketTmpDashboards) {
			return ErrDashboardNotFound
		}
		if !app.IsNATSMode() {
			return putTmpDashboardDirect(app, ctx, actor, id, "", "", content, true)
		}
		tracker := app.getTmpDashboardTracker()
		tracker.mu.Lock()
		defer tracker.mu.Unlock()
		entry, err := app.TmpDashboardsKv.Get(ctx, id)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				tracker.deleteLocked(id)
				return ErrDashboardNotFound
			}
			return fmt.Errorf("failed to get dashboard: %w", err)
		}
		var d TmpDashboard
		if err := json.Unmarshal(entry.Value(), &d); err != nil {
			return fmt.Errorf("failed to unmarshal temporary dashboard: %w", err)
		}
		isRestrictedCaller := actor.Type == ActorAPIKey || actor.Type == ActorAPIToken || actor.IsScoped()
		if isRestrictedCaller && d.CreatedBy != "" && d.CreatedBy != actor.String() {
			return fmt.Errorf("%w: cannot modify temporary dashboard owned by another caller", ErrForbidden)
		}
		d.Content = content
		j, err := json.Marshal(d)
		if err != nil {
			return err
		}
		ownerKey := d.CreatedBy
		if ownerKey == "" {
			ownerKey = actor.String()
		}
		if err := tracker.enforceQuotaAndEvictLocked(app, ctx, ownerKey, id, int64(len(j)), true); err != nil {
			return err
		}
		_, err = app.TmpDashboardsKv.Put(ctx, id, j)
		if err != nil {
			return err
		}
		tracker.recordLocked(id, ownerKey, int64(len(j)))
		return nil
	}

	var count int
	err := app.Sqlite.GetContext(ctx, &count, `SELECT COUNT(*) FROM apps WHERE id = $1 AND type = 'dashboard'`, id)
	if err != nil {
		return fmt.Errorf("failed to query dashboard: %w", err)
	}
	if count == 0 {
		return ErrDashboardNotFound
	}

	err = app.SubmitState(ctx, "update_dashboard_content", UpdateDashboardContentPayload{
		ID:        id,
		TimeStamp: time.Now(),
		Content:   content,
		UpdatedBy: actor.String(),
	})
	if err != nil {
		return fmt.Errorf("failed to submit dashboard content update: %w", err)
	}
	return nil
}

const MinSharePasswordLength = 8

func SaveDashboardPassword(app *App, ctx context.Context, id string, password string) error {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}
	if len(password) < MinSharePasswordLength {
		return fmt.Errorf("password must be at least %d characters long", MinSharePasswordLength)
	}
	var count int
	err := app.Sqlite.GetContext(ctx, &count, `SELECT COUNT(*) FROM apps WHERE id = $1 AND type = 'dashboard'`, id)
	if err != nil {
		return fmt.Errorf("failed to query dashboard: %w", err)
	}
	if count == 0 {
		return ErrDashboardNotFound
	}
	// Hash the password using bcrypt
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("failed to hash password: %w", err)
	}
	err = app.SubmitState(ctx, "update_dashboard_password", UpdateDashboardPasswordPayload{
		ID:           id,
		TimeStamp:    time.Now(),
		PasswordHash: string(passwordHash),
		UpdatedBy:    actor.String(),
	})
	if err != nil {
		return fmt.Errorf("failed to submit dashboard password update: %w", err)
	}
	return nil
}

func VerifyDashboardPassword(app *App, ctx context.Context, id string, password string) (bool, error) {
	var passwordHash string
	err := app.Sqlite.GetContext(ctx, &passwordHash,
		`SELECT password_hash FROM apps WHERE id = $1 AND type = 'dashboard' AND password_hash IS NOT NULL`, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrDashboardNotFound
		}
		return false, fmt.Errorf("failed to get dashboard password hash: %w", err)
	}

	// Compare the provided password with the stored hash
	err = bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(password))
	if err != nil {
		if err == bcrypt.ErrMismatchedHashAndPassword {
			return false, nil // Invalid password, but not an error
		}
		return false, fmt.Errorf("failed to verify password: %w", err)
	}

	return true, nil
}

func HandleUpdateDashboardContent(app *App, data []byte) bool {
	var payload UpdateDashboardContentPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal update dashboard content payload", slog.Any("error", err))
		return false
	}
	_, err = app.Sqlite.Exec(
		`UPDATE apps
		 SET content = $1, updated_at = $2, updated_by = $3
		 WHERE id = $4 AND type = 'dashboard'`,
		payload.Content, payload.TimeStamp, payload.UpdatedBy, payload.ID)
	if err != nil {
		app.Logger.Error("failed to execute UPDATE statement", slog.Any("error", err))
		return false
	}
	return true
}

func HandleUpdateDashboardName(app *App, data []byte) bool {
	var payload UpdateDashboardNamePayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal update dashboard name payload", slog.Any("error", err))
		return false
	}
	_, err = app.Sqlite.Exec(
		`UPDATE apps
		 SET name = $1, updated_at = $2, updated_by = $3
		 WHERE id = $4 AND type = 'dashboard'`,
		payload.Name, payload.TimeStamp, payload.UpdatedBy, payload.ID)
	if err != nil {
		app.Logger.Error("failed to execute UPDATE statement", slog.Any("error", err))
		return false
	}
	return true
}

func HandleUpdateDashboardVisibility(app *App, data []byte) bool {
	var payload UpdateDashboardVisibilityPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal update dashboard visibility payload", slog.Any("error", err))
		return false
	}
	visibility := "private"
	if payload.Visibility == "public" {
		visibility = "public"
	} else if payload.Visibility == "password-protected" {
		visibility = "password-protected"
	}
	_, err = app.Sqlite.Exec(
		`UPDATE apps
		 SET visibility = $1, updated_at = $2, updated_by = $3, share_updated_at = $2
		 WHERE id = $4 AND type = 'dashboard'`,
		visibility, payload.TimeStamp, payload.UpdatedBy, payload.ID)
	if err != nil {
		app.Logger.Error("failed to execute UPDATE statement", slog.Any("error", err))
		return false
	}
	if visibility != "public" {
		app.InvalidateDashboardThumbnail(payload.ID)
	}
	return true
}

func HandleUpdateDashboardPassword(app *App, data []byte) bool {
	var payload UpdateDashboardPasswordPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal update dashboard password payload", slog.Any("error", err))
		return false
	}
	_, err = app.Sqlite.Exec(
		`UPDATE apps
		 SET password_hash = $1, updated_at = $2, updated_by = $3, share_updated_at = $2
		 WHERE id = $4 AND type = 'dashboard'`,
		payload.PasswordHash, payload.TimeStamp, payload.UpdatedBy, payload.ID)
	if err != nil {
		app.Logger.Error("failed to execute UPDATE statement", slog.Any("error", err))
		return false
	}
	return true
}
