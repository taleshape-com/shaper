// SPDX-License-Identifier: MPL-2.0

package core

import (
	"bytes"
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

	"github.com/jmoiron/sqlx"
	"github.com/nrednav/cuid2"
	"golang.org/x/crypto/bcrypt"
)

type contextKey string

const ACTOR_CONTEXT_KEY contextKey = "actor"

type ActorType string

const (
	ActorUser     ActorType = "user"
	ActorAPIKey   ActorType = "api_key"
	ActorAPIToken ActorType = "api_token"
	ActorNoAuth   ActorType = "no_auth"
	ActorTask     ActorType = "task"
	ActorPublic   ActorType = "public"
)

type Actor struct {
	Type        ActorType
	ID          string
	Permissions []string // nil = unrestricted; non-nil = token-scoped upper bound
	SessionID   string   // populated for built-in user session JWTs
	PasswordRev string   // populated for built-in user session JWTs
}

// IsScoped reports whether this actor's token carries an explicit permission scope.
func (a Actor) IsScoped() bool {
	return a.Permissions != nil
}

func permissionsContain(perms []string, permission string) bool {
	for _, p := range perms {
		if p == permission {
			return true
		}
		// deploy implies deploy:validate; deploy:dry-run is its legacy name.
		if permission == PermissionDeployValidate && (p == PermissionDeploy || p == PermissionDeployDryRunLegacy) {
			return true
		}
	}
	return false
}

func (a Actor) HasPermission(ctx context.Context, db *sqlx.DB, permission string) bool {
	if a.Permissions != nil && !permissionsContain(a.Permissions, permission) {
		return false
	}
	switch a.Type {
	case ActorUser, ActorNoAuth, ActorTask, ActorAPIToken:
		return true // Users and internal actors have all permissions (within any token scope)
	case ActorPublic:
		return permission == PermissionReadDashboard
	case ActorAPIKey:
		// Checked against stored API key permissions below.
	default:
		return false
	}
	if db == nil {
		return false
	}

	var permissions *string
	err := db.GetContext(ctx, &permissions, "SELECT permissions FROM api_keys WHERE id = $1", a.ID)
	if err != nil {
		return false
	}

	if permissions == nil || *permissions == "" {
		return false
	}
	var perms []string
	err = json.Unmarshal([]byte(*permissions), &perms)
	if err != nil {
		return false
	}
	return permissionsContain(perms, permission)
}

// CanReadData reports whether this actor has permission to read arbitrary query
// or dashboard data directly (excluding public single-dashboard tokens and unknown actor types).
func (a Actor) CanReadData(ctx context.Context, db *sqlx.DB) bool {
	if a.Type == ActorPublic {
		return false
	}
	return a.HasPermission(ctx, db, PermissionQueryData) ||
		a.HasPermission(ctx, db, PermissionReadDashboard)
}

func (a Actor) String() string {
	if a.ID == "" {
		return string(a.Type)
	}
	return fmt.Sprintf("%s:%s", a.Type, a.ID)
}

func ActorFromContext(ctx context.Context) *Actor {
	if ctx == nil {
		return nil
	}
	if actor, ok := ctx.Value(ACTOR_CONTEXT_KEY).(*Actor); ok {
		return actor
	}
	return nil
}

func ActorFromString(s string) *Actor {
	if s == "" {
		return nil
	}
	parts := strings.SplitN(s, ":", 2)
	if len(parts) == 1 {
		return &Actor{
			Type: ActorType(parts[0]),
		}
	}
	return &Actor{
		Type: ActorType(parts[0]),
		ID:   parts[1],
	}
}

func ContextWithActor(ctx context.Context, actor *Actor) context.Context {
	return context.WithValue(ctx, ACTOR_CONTEXT_KEY, actor)
}

const SESSION_TOKEN_PREFIX = "shapersession."

const MinAPITokenLength = 16

type Session struct {
	Hash      string    `db:"hash"`
	Salt      string    `db:"salt"`
	CreatedAt time.Time `db:"created_at"`
}

type CreateSessionPayload struct {
	ID          string    `json:"id"`
	UserID      string    `json:"userId"`
	Hash        string    `json:"hash"`
	Salt        string    `json:"salt"`
	PasswordRev string    `json:"passwordRev,omitempty"`
	Timestamp   time.Time `json:"timestamp"`
}
type DeleteSessionPayload struct {
	ID        string    `json:"id"`
	Timestamp time.Time `json:"timestamp"`
}

type AuthInfo struct {
	Valid       bool
	IsUser      bool
	IsAPIToken  bool
	UserID      string
	UserEmail   string
	UserName    string
	SessionID   string
	PasswordRev string
	APIKeyID    string
	APIKeyName  string
}

func ComputePasswordRevision(passwordHash string) string {
	if passwordHash == "" {
		return ""
	}
	h := sha256.Sum256([]byte(passwordHash))
	return hex.EncodeToString(h[:16])
}

func ComputeAPITokenRevision(apiToken string) string {
	if apiToken == "" {
		return ""
	}
	h := sha256.Sum256([]byte(apiToken))
	return hex.EncodeToString(h[:16])
}

func ValidateUserSession(app *App, ctx context.Context, userID string, sessionID string, pwdRev string) bool {
	if app == nil || app.Sqlite == nil || userID == "" || sessionID == "" {
		return false
	}
	var row struct {
		CreatedAt          time.Time `db:"created_at"`
		SessionPasswordRev *string   `db:"password_rev"`
		PasswordHash       *string   `db:"password_hash"`
	}
	err := app.Sqlite.GetContext(ctx, &row,
		`SELECT s.created_at, s.password_rev, u.password_hash
		 FROM sessions s
		 JOIN users u ON s.user_id = u.id
		 WHERE s.id = $1 AND u.id = $2 AND u.deleted_at IS NULL`,
		sessionID, userID,
	)
	if err != nil {
		return false
	}
	if time.Since(row.CreatedAt) > app.SessionExp {
		return false
	}
	expectedPwdRev := ""
	if row.PasswordHash != nil {
		expectedPwdRev = ComputePasswordRevision(*row.PasswordHash)
	}
	if row.SessionPasswordRev != nil && *row.SessionPasswordRev != "" {
		if subtle.ConstantTimeCompare([]byte(expectedPwdRev), []byte(*row.SessionPasswordRev)) != 1 {
			return false
		}
	}
	return subtle.ConstantTimeCompare([]byte(expectedPwdRev), []byte(pwdRev)) == 1
}

// isAPIKeyOwnerActive returns false if the API key was created by a user actor
// whose account has been soft-deleted. Keys created by non-user actors or SSO
// users (who have no local users table row) remain valid.
func isAPIKeyOwnerActive(sdb *sqlx.DB, ctx context.Context, createdBy *string) (bool, error) {
	if createdBy == nil || !strings.HasPrefix(*createdBy, string(ActorUser)+":") {
		return true, nil
	}
	ownerID := strings.TrimPrefix(*createdBy, string(ActorUser)+":")
	if ownerID == "" {
		return false, nil
	}
	var softDeleted bool
	err := sdb.GetContext(ctx, &softDeleted,
		`SELECT EXISTS(SELECT 1 FROM users WHERE id = $1 AND deleted_at IS NOT NULL)`,
		ownerID,
	)
	if err != nil {
		return false, err
	}
	return !softDeleted, nil
}

func ValidateAPIKeyActor(app *App, ctx context.Context, apiKeyID string, dashboardID string) bool {
	if app == nil || app.Sqlite == nil || apiKeyID == "" || dashboardID == "" || app.NoAPIKeys {
		return false
	}
	var row struct {
		CreatedBy *string `db:"created_by"`
	}
	err := app.Sqlite.GetContext(ctx, &row,
		`SELECT created_by FROM api_keys WHERE id = $1`,
		apiKeyID,
	)
	if err != nil {
		return false
	}
	active, err := isAPIKeyOwnerActive(app.Sqlite, ctx, row.CreatedBy)
	if err != nil || !active {
		return false
	}
	actor := Actor{Type: ActorAPIKey, ID: apiKeyID}
	if strings.HasPrefix(dashboardID, TMP_DASHBOARD_PREFIX) {
		if app.NoCustomSQL {
			return false
		}
		return actor.HasPermission(ctx, app.Sqlite, PermissionGenerateJWT) ||
			actor.HasPermission(ctx, app.Sqlite, PermissionReadDashboard) ||
			actor.HasPermission(ctx, app.Sqlite, PermissionQueryData)
	}
	return actor.HasPermission(ctx, app.Sqlite, PermissionGenerateJWT) ||
		actor.HasPermission(ctx, app.Sqlite, PermissionReadDashboard)
}

func ValidatePublicShareToken(app *App, ctx context.Context, dashboardID string, shareMode string, shareRev string) bool {
	if app == nil || app.Sqlite == nil || dashboardID == "" || shareRev == "" {
		return false
	}
	if shareMode != "public" && shareMode != "password-protected" {
		return false
	}
	if app.NoPublicSharing && shareMode == "public" {
		return false
	}
	if app.NoPasswordProtectedSharing && shareMode == "password-protected" {
		return false
	}
	var row struct {
		Visibility     *string    `db:"visibility"`
		PasswordHash   *string    `db:"password_hash"`
		ShareUpdatedAt *time.Time `db:"share_updated_at"`
	}
	err := app.Sqlite.GetContext(ctx, &row,
		`SELECT visibility, password_hash, share_updated_at
		 FROM apps
		 WHERE id = $1 AND type = 'dashboard'`,
		dashboardID,
	)
	if err != nil {
		return false
	}
	visibility := "private"
	if row.Visibility != nil {
		visibility = *row.Visibility
	}
	if visibility != shareMode {
		return false
	}
	if shareMode == "password-protected" && (row.PasswordHash == nil || *row.PasswordHash == "") {
		return false
	}
	expectedRev := ComputeShareRevision(visibility, row.PasswordHash, row.ShareUpdatedAt)
	return subtle.ConstantTimeCompare([]byte(expectedRev), []byte(shareRev)) == 1
}

func parsePermissionsClaim(claims map[string]any) ([]string, bool) {
	raw, exists := claims["permissions"]
	if !exists || raw == nil {
		return nil, true
	}
	switch v := raw.(type) {
	case []string:
		perms := make([]string, 0, len(v))
		for _, s := range v {
			if s == "" {
				return nil, false
			}
			perms = append(perms, s)
		}
		return perms, true
	case []any:
		perms := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok || s == "" {
				return nil, false
			}
			perms = append(perms, s)
		}
		return perms, true
	default:
		return nil, false
	}
}

// ValidateJWTClaims validates the claims of a parsed JWT against current server state
// (user existence and password revision, session existence and expiry, API key existence
// and permissions, or public dashboard share visibility and share revision) and returns
// the resolved Actor if valid.
func ValidateJWTClaims(app *App, ctx context.Context, claims map[string]any) *Actor {
	if app == nil {
		return nil
	}

	tokenPermissions, validPerms := parsePermissionsClaim(claims)
	if !validPerms {
		return nil
	}

	if rawDashID, hasDashID := claims["dashboardId"]; hasDashID {
		dashID, ok := rawDashID.(string)
		if !ok || dashID == "" {
			return nil
		}
	}
	if rawShareDashID, hasShareDashID := claims["shareDashboardId"]; hasShareDashID {
		shareDashID, ok := rawShareDashID.(string)
		if !ok || shareDashID == "" {
			return nil
		}
	}

	if rawAPIToken, hasAPIToken := claims["apiToken"]; hasAPIToken {
		isAPIToken, ok := rawAPIToken.(bool)
		if !ok || !isAPIToken || app.APIToken == "" {
			return nil
		}
		dashboardID, _ := claims["dashboardId"].(string)
		if dashboardID == "" {
			return nil
		}
		if app.NoCustomSQL && strings.HasPrefix(dashboardID, TMP_DASHBOARD_PREFIX) {
			return nil
		}
		tokenRev, _ := claims["tokenRev"].(string)
		expectedRev := ComputeAPITokenRevision(app.APIToken)
		if subtle.ConstantTimeCompare([]byte(expectedRev), []byte(tokenRev)) != 1 {
			return nil
		}
		return &Actor{
			Type:        ActorAPIToken,
			Permissions: tokenPermissions,
		}
	}

	if rawUser, hasUser := claims["userId"]; hasUser {
		userID, ok := rawUser.(string)
		if !ok || userID == "" {
			return nil
		}
		sessionID, _ := claims["sessionId"].(string)
		_, hasSessionKey := claims["sessionId"]
		var verifiedSessionID, verifiedPwdRev string
		if app.SSOLoginURL != "" {
			// Built-in Shaper session JWTs (carrying both sessionId and pwdRev) are never accepted
			// when external SSO is active, while still allowing external IdPs that include their own sessionId claim.
			if _, hasPwdRev := claims["pwdRev"]; hasSessionKey && hasPwdRev {
				return nil
			}
		} else {
			requiresDBSession := true
			if !hasSessionKey && app.JWTSecretStatic && app.Sqlite != nil {
				// Allow external backends using --jwt-secret (without --sso-login-url) to sign
				// stateless JWTs directly for external user IDs, while still enforcing full
				// session + password-revision checks for every built-in SQLite user (active or deleted).
				var isBuiltInUser bool
				if err := app.Sqlite.GetContext(ctx, &isBuiltInUser, `SELECT EXISTS(SELECT 1 FROM users WHERE id = $1)`, userID); err == nil && !isBuiltInUser {
					requiresDBSession = false
				}
			}
			if requiresDBSession {
				pwdRev, _ := claims["pwdRev"].(string)
				if !ValidateUserSession(app, ctx, userID, sessionID, pwdRev) {
					return nil
				}
				verifiedSessionID = sessionID
				verifiedPwdRev = pwdRev
			}
		}
		return &Actor{
			Type:        ActorUser,
			ID:          userID,
			Permissions: tokenPermissions,
			SessionID:   verifiedSessionID,
			PasswordRev: verifiedPwdRev,
		}
	}

	if rawAPIKey, hasAPIKey := claims["apiKeyId"]; hasAPIKey {
		apiKeyID, ok := rawAPIKey.(string)
		if !ok || apiKeyID == "" || app.NoAPIKeys {
			return nil
		}
		dashboardID, _ := claims["dashboardId"].(string)
		if !ValidateAPIKeyActor(app, ctx, apiKeyID, dashboardID) {
			return nil
		}
		return &Actor{
			Type:        ActorAPIKey,
			ID:          apiKeyID,
			Permissions: tokenPermissions,
		}
	}

	if rawPublic, hasPublic := claims["public"]; hasPublic {
		shareMode, ok := rawPublic.(string)
		if !ok {
			return nil
		}
		dashboardID, _ := claims["dashboardId"].(string)
		if dashboardID == "" {
			return nil
		}
		if shareDashID, ok := claims["shareDashboardId"].(string); ok && shareDashID != "" {
			dashboardID = shareDashID
		}
		shareRev, _ := claims["shareRev"].(string)
		if !ValidatePublicShareToken(app, ctx, dashboardID, shareMode, shareRev) {
			return nil
		}
		return &Actor{
			Type: ActorPublic,
		}
	}

	if !app.SyncLoginRequired(ctx) {
		return &Actor{
			Type:        ActorNoAuth,
			Permissions: tokenPermissions,
		}
	}

	return nil
}

func HandleDeleteSession(app *App, data []byte) bool {
	var payload DeleteSessionPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal delete session payload", slog.Any("error", err))
		return false
	}

	_, err = app.Sqlite.Exec(`DELETE FROM sessions WHERE id = $1`, payload.ID)
	if err != nil {
		app.Logger.Error("failed to delete session from DB", slog.Any("error", err))
		return false
	}
	return true
}

func HandleCreateSession(app *App, data []byte) bool {
	var payload CreateSessionPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to unmarshal create session payload", slog.Any("error", err))
		}
		return false
	}

	tx, err := app.Sqlite.Begin()
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to begin transaction for session creation", slog.Any("error", err))
		}
		return false
	}
	defer func() { _ = tx.Rollback() }()

	// Verify user is still active and, if bound to a password revision, that the
	// password has not changed since credentials were verified (closing login-vs-rotation race).
	var passwordHash sql.NullString
	var deletedAt sql.NullTime
	err = tx.QueryRow(`SELECT password_hash, deleted_at FROM users WHERE id = $1`, payload.UserID).Scan(&passwordHash, &deletedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if app.Logger != nil {
				app.Logger.Warn("ignoring create_session event for unknown user", slog.String("user_id", payload.UserID))
			}
			return true
		}
		if app.Logger != nil {
			app.Logger.Error("failed to load user in HandleCreateSession", slog.Any("error", err))
		}
		return false
	}
	if deletedAt.Valid {
		if app.Logger != nil {
			app.Logger.Warn("ignoring create_session event for deleted user", slog.String("user_id", payload.UserID))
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
				app.Logger.Warn("ignoring stale create_session event after password rotation", slog.String("user_id", payload.UserID))
			}
			return true
		}
	}

	// Delete expired sessions before creating new one
	if app.SessionExp > 0 {
		expirationTime := time.Now().Add(-app.SessionExp)
		res, delErr := tx.Exec(`DELETE FROM sessions WHERE user_id = $1 AND created_at < $2`, payload.UserID, expirationTime)
		if delErr != nil {
			if app.Logger != nil {
				app.Logger.Error("failed to delete expired sessions", slog.Any("error", delErr))
			}
			return false
		}
		if deletedCount, _ := res.RowsAffected(); deletedCount > 0 && app.Logger != nil {
			app.Logger.Info("deleted expired sessions",
				slog.String("user_id", payload.UserID),
				slog.Int64("count", deletedCount))
		}
	}

	var pwdRevArg any
	if payload.PasswordRev != "" {
		pwdRevArg = payload.PasswordRev
	}
	_, err = tx.Exec(
		`INSERT INTO sessions (
			id, user_id, hash, salt, created_at, password_rev
		) VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
		payload.ID, payload.UserID, payload.Hash, payload.Salt, payload.Timestamp, pwdRevArg,
	)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to insert session into DB", slog.Any("error", err))
		}
		return false
	}

	if err := tx.Commit(); err != nil {
		if app.Logger != nil {
			app.Logger.Error("failed to commit session creation", slog.Any("error", err))
		}
		return false
	}
	return true
}

func Logout(app *App, ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("session ID is required")
	}

	payload := DeleteSessionPayload{
		ID:        sessionID,
		Timestamp: time.Now(),
	}

	return app.SubmitState(ctx, "delete_session", payload)
}

var ErrInvalidCredentials = errors.New("invalid email or password")

// dummyPasswordHash is a valid bcrypt hash at bcrypt.DefaultCost (10) generated from
// random bytes. Login compares against it when an email is not found (or has no stored
// hash) so unknown-email and wrong-password attempts perform equivalent bcrypt work.
var dummyPasswordHash = []byte("$2a$10$UL0N1zeEKo6.wMepln/6M.hQVMUSPRbUEja2ZxH2NKDYx/Rjb9yKm")

func Login(app *App, ctx context.Context, email string, password string) (string, error) {
	email = strings.TrimSpace(strings.ToLower(email))

	var user struct {
		ID           string         `db:"id"`
		PasswordHash sql.NullString `db:"password_hash"`
	}

	err := app.Sqlite.GetContext(ctx, &user,
		`SELECT id, password_hash
		 FROM users
		 WHERE deleted_at IS NULL
		 AND email = $1`,
		email,
	)

	hashToCompare := dummyPasswordHash
	userFound := false
	if err == nil {
		if user.PasswordHash.Valid && user.PasswordHash.String != "" {
			hashToCompare = []byte(user.PasswordHash.String)
			userFound = true
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("error finding user: %w", err)
	}

	compareErr := bcrypt.CompareHashAndPassword(hashToCompare, []byte(password))
	if !userFound || compareErr != nil {
		// If a stored hash was malformed and rejected before running Blowfish rounds,
		// run a dummy comparison so timing remains uniform.
		if userFound && compareErr != nil && !errors.Is(compareErr, bcrypt.ErrMismatchedHashAndPassword) {
			_ = bcrypt.CompareHashAndPassword(dummyPasswordHash, []byte(password))
		}
		return "", ErrInvalidCredentials
	}

	pwdRev := ComputePasswordRevision(user.PasswordHash.String)
	return CreateSessionForUserWithPasswordRev(app, ctx, user.ID, pwdRev)
}

func CreateSessionForUser(app *App, ctx context.Context, userID string) (string, error) {
	var passwordHash sql.NullString
	if err := app.Sqlite.GetContext(ctx, &passwordHash, `SELECT password_hash FROM users WHERE id = $1 AND deleted_at IS NULL`, userID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("failed to load user password revision: %w", err)
	}
	pwdRev := ""
	if passwordHash.Valid {
		pwdRev = ComputePasswordRevision(passwordHash.String)
	}
	return CreateSessionForUserWithPasswordRev(app, ctx, userID, pwdRev)
}

func CreateSessionForUserWithPasswordRev(app *App, ctx context.Context, userID string, passwordRev string) (string, error) {
	// Generate session token
	id := cuid2.Generate()
	suffix := util.GenerateRandomString(32)
	token := fmt.Sprintf("%s%s.%s", SESSION_TOKEN_PREFIX, id, suffix)

	salt := util.GenerateRandomString(32)
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte(token))
	hash := hex.EncodeToString(mac.Sum(nil))

	payload := CreateSessionPayload{
		ID:          id,
		UserID:      userID,
		Hash:        hash,
		Salt:        salt,
		PasswordRev: passwordRev,
		Timestamp:   time.Now(),
	}

	if err := app.SubmitState(ctx, "create_session", payload); err != nil {
		return "", fmt.Errorf("failed to create session: %w", err)
	}

	// Verify the session was actually created and not rejected due to a concurrent
	// password rotation or account deletion.
	var created bool
	if err := app.Sqlite.GetContext(ctx, &created, `SELECT EXISTS(SELECT 1 FROM sessions WHERE id = $1)`, id); err != nil {
		return "", fmt.Errorf("failed to verify session creation: %w", err)
	}
	if !created {
		return "", ErrInvalidCredentials
	}

	return token, nil
}

// ValidateAPIKey checks if an API key is valid by querying the database
func ValidateAPIKey(sdb *sqlx.DB, ctx context.Context, token string) (bool, error) {
	if !strings.HasPrefix(token, API_KEY_PREFIX) {
		return false, nil
	}

	id := GetAPIKeyID(token)
	if id == "" {
		return false, nil
	}

	var stored struct {
		Hash      string  `db:"hash"`
		Salt      string  `db:"salt"`
		CreatedBy *string `db:"created_by"`
	}
	err := sdb.GetContext(ctx, &stored,
		`SELECT hash, salt, created_by FROM api_keys WHERE id = $1`, id)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}

	active, err := isAPIKeyOwnerActive(sdb, ctx, stored.CreatedBy)
	if err != nil {
		return false, err
	}
	if !active {
		return false, nil
	}

	// Validate using HMAC with stored salt
	mac := hmac.New(sha256.New, []byte(stored.Salt))
	mac.Write([]byte(token))
	hash := hex.EncodeToString(mac.Sum(nil))

	return subtle.ConstantTimeCompare([]byte(hash), []byte(stored.Hash)) == 1, nil
}

func validateSessionToken(app *App, ctx context.Context, token string) (bool, error) {
	if !strings.HasPrefix(token, SESSION_TOKEN_PREFIX) {
		return false, nil
	}

	parts := strings.Split(strings.TrimPrefix(token, SESSION_TOKEN_PREFIX), ".")
	if len(parts) != 2 {
		return false, nil
	}
	id := parts[0]

	var storedSession Session
	err := app.Sqlite.GetContext(ctx, &storedSession,
		`SELECT hash, salt, created_at FROM sessions WHERE id = $1`, id)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	// Check if session has expired
	if time.Since(storedSession.CreatedAt) > app.SessionExp {
		return false, nil
	}

	// Validate using HMAC with stored salt
	mac := hmac.New(sha256.New, []byte(storedSession.Salt))
	mac.Write([]byte(token))
	hash := hex.EncodeToString(mac.Sum(nil))

	return subtle.ConstantTimeCompare([]byte(hash), []byte(storedSession.Hash)) == 1, nil
}

func GetAPIKeyID(token string) string {
	parts := strings.Split(strings.TrimPrefix(token, API_KEY_PREFIX), ".")
	if len(parts) != 2 {
		return ""
	}
	return parts[0]
}

func IsAPIKeyToken(token string) bool {
	return strings.HasPrefix(token, API_KEY_PREFIX)
}

// ValidateAPIToken checks whether the given token matches the static API token
// configured via --api-token / SHAPER_API_TOKEN using constant-time digest comparison.
func ValidateAPIToken(app *App, token string) bool {
	if app == nil || app.APIToken == "" || token == "" {
		return false
	}
	tokenDigest := sha256.Sum256([]byte(token))
	expectedDigest := sha256.Sum256([]byte(app.APIToken))
	return subtle.ConstantTimeCompare(tokenDigest[:], expectedDigest[:]) == 1
}

func ValidToken(app *App, ctx context.Context, token string) (AuthInfo, error) {
	if !app.SyncLoginRequired(ctx) && (token == "" || strings.HasPrefix(token, SESSION_TOKEN_PREFIX)) {
		return AuthInfo{Valid: true}, nil
	}

	// Check static API token (SHAPER_API_TOKEN)
	if ValidateAPIToken(app, token) {
		return AuthInfo{Valid: true, IsAPIToken: true}, nil
	}

	// Check session token first (only when built-in auth is active)
	if app.SSOLoginURL == "" && strings.HasPrefix(token, SESSION_TOKEN_PREFIX) {
		sessionID := strings.Split(strings.TrimPrefix(token, SESSION_TOKEN_PREFIX), ".")[0]
		var user struct {
			ID                 string  `db:"id"`
			Email              string  `db:"email"`
			Name               string  `db:"name"`
			PasswordHash       *string `db:"password_hash"`
			SessionPasswordRev *string `db:"password_rev"`
		}
		err := app.Sqlite.GetContext(ctx, &user,
			`SELECT u.id, u.email, u.name, u.password_hash, s.password_rev
			 FROM sessions s
			 JOIN users u ON s.user_id = u.id
			 WHERE s.id = $1 AND u.deleted_at IS NULL`, sessionID)
		if err == nil {
			ok, err := validateSessionToken(app, ctx, token)
			if err != nil {
				return AuthInfo{}, err
			}
			if ok {
				pwdRev := ""
				if user.PasswordHash != nil {
					pwdRev = ComputePasswordRevision(*user.PasswordHash)
				}
				if user.SessionPasswordRev != nil && *user.SessionPasswordRev != "" {
					if subtle.ConstantTimeCompare([]byte(pwdRev), []byte(*user.SessionPasswordRev)) != 1 {
						return AuthInfo{Valid: false}, nil
					}
				}
				return AuthInfo{
					Valid:       true,
					IsUser:      true,
					UserID:      user.ID,
					UserEmail:   user.Email,
					UserName:    user.Name,
					SessionID:   sessionID,
					PasswordRev: pwdRev,
				}, nil
			}
		}
	}

	// Check API key
	if !app.NoAPIKeys && strings.HasPrefix(token, API_KEY_PREFIX) {
		ok, err := ValidateAPIKey(app.Sqlite, ctx, token)
		if err != nil {
			return AuthInfo{}, err
		}
		if ok {
			id := GetAPIKeyID(token)
			var name string
			_ = app.Sqlite.GetContext(ctx, &name, `SELECT name FROM api_keys WHERE id = $1`, id)

			return AuthInfo{
				Valid:      true,
				IsUser:     false,
				APIKeyID:   id,
				APIKeyName: name,
			}, nil
		}
	}

	return AuthInfo{Valid: false}, nil
}

func ResetJWTSecret(app *App, ctx context.Context) ([]byte, error) {
	if app.JWTSecretStatic {
		return nil, errors.New("cannot reset JWT secret: a static JWT secret is configured")
	}
	secret := util.GenerateRandomString(64)
	b := []byte(secret)
	if err := app.KVPut(ctx, KVBucketConfig, CONFIG_KEY_JWT_SECRET, b); err != nil {
		return nil, err
	}
	app.SetJWTSecret(b)
	if app.IsDirectDB() {
		if app.Sqlite != nil {
			actorStr := ""
			if actor := ActorFromContext(ctx); actor != nil {
				actorStr = actor.String()
			}
			now := time.Now().UTC()
			auditPayload, _ := json.Marshal(map[string]any{"timestamp": now})
			var unlock func()
			if !IsPostgresDB(app.Sqlite) {
				rt := app.rt()
				rt.sqliteWriteMu.Lock()
				unlock = rt.sqliteWriteMu.Unlock
			}
			if tx, txErr := app.Sqlite.BeginTxx(ctx, nil); txErr == nil {
				if err := insertAuditLogTx(ctx, tx, "reset_jwt_secret", actorStr, auditPayload, now); err == nil {
					_ = tx.Commit()
				} else {
					_ = tx.Rollback()
				}
			}
			if unlock != nil {
				unlock()
			}
		}
		app.notifyPostgres(ctx, pgNotifyJWTSecret)
	}
	return b, nil
}

func LoadJWTSecret(app *App) error {
	// If a static JWT secret is configured, use it directly
	if len(app.GetJWTSecret()) > 0 {
		return nil
	}
	// Empty secret until login is required
	if !app.IsLoginRequired() {
		app.SetJWTSecret([]byte{})
		return nil
	}
	return loadJWTSecretForce(app)
}

func loadJWTSecretForce(app *App) error {
	if len(app.GetJWTSecret()) > 0 {
		return nil
	}
	if app.IsNATSMode() {
		if app.ConfigKV == nil {
			return nil
		}
		entry, err := app.KVGet(context.Background(), KVBucketConfig, CONFIG_KEY_JWT_SECRET)
		if errors.Is(err, ErrKVKeyNotFound) {
			secret, err := ResetJWTSecret(app, context.Background())
			if err != nil {
				return fmt.Errorf("failed to reset JWT secret: %w", err)
			}
			app.SetJWTSecret(secret)
		} else if err != nil {
			return fmt.Errorf("failed to get JWT secret from config KV: %w", err)
		} else {
			app.SetJWTSecret(entry.Value)
		}
		return nil
	}

	if app.Sqlite == nil {
		return nil
	}
	ctx := context.Background()
	// Atomically insert a generated secret if none exists yet so concurrent multi-node startups agree on one secret.
	candidate := []byte(util.GenerateRandomString(64))
	if !IsPostgresDB(app.Sqlite) {
		rt := app.rt()
		rt.sqliteWriteMu.Lock()
		_, err := app.Sqlite.ExecContext(ctx,
			`INSERT INTO kv_store (bucket, key, value, created_at, expires_at)
			 VALUES ($1, $2, $3, $4, NULL)
			 ON CONFLICT(bucket, key) DO NOTHING`,
			KVBucketConfig, CONFIG_KEY_JWT_SECRET, candidate, time.Now().UTC(),
		)
		rt.sqliteWriteMu.Unlock()
		if err != nil {
			return fmt.Errorf("failed to ensure JWT secret in kv_store: %w", err)
		}
	} else {
		_, err := app.Sqlite.ExecContext(ctx,
			`INSERT INTO kv_store (bucket, key, value, created_at, expires_at)
			 VALUES ($1, $2, $3, $4, NULL)
			 ON CONFLICT(bucket, key) DO NOTHING`,
			KVBucketConfig, CONFIG_KEY_JWT_SECRET, candidate, time.Now().UTC(),
		)
		if err != nil {
			return fmt.Errorf("failed to ensure JWT secret in kv_store: %w", err)
		}
	}
	entry, err := dbKVGet(ctx, app.Sqlite, KVBucketConfig, CONFIG_KEY_JWT_SECRET)
	if err != nil {
		return fmt.Errorf("failed to load JWT secret from kv_store: %w", err)
	}
	app.SetJWTSecret(entry.Value)
	if app.IsPostgres() && !app.JWTSecretStatic && app.Logger != nil {
		app.Logger.Warn("Using auto-generated JWT secret stored in Postgres. Setting SHAPER_JWT_SECRET (--jwt-secret) is recommended for production deployments.")
	}
	return nil
}

// ReloadJWTSecretFromDB reloads the dynamic JWT secret from kv_store (used in Postgres mode after ResetJWTSecret).
func ReloadJWTSecretFromDB(app *App, ctx context.Context) error {
	if app == nil || app.JWTSecretStatic || !app.IsDirectDB() || app.Sqlite == nil {
		return nil
	}
	entry, err := dbKVGet(ctx, app.Sqlite, KVBucketConfig, CONFIG_KEY_JWT_SECRET)
	if err != nil {
		if errors.Is(err, ErrKVKeyNotFound) {
			return nil
		}
		return err
	}
	if !bytes.Equal(app.GetJWTSecret(), entry.Value) {
		app.SetJWTSecret(entry.Value)
	}
	return nil
}
