// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

func TestActorHasPermission(t *testing.T) {
	db, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	if err := InitSQLite(db); err != nil {
		t.Fatalf("failed to init sqlite: %v", err)
	}

	ctx := context.Background()
	now := time.Now().UTC()

	// 1. Test User actor (always has permission)
	userActor := Actor{Type: ActorUser, ID: "user-1"}
	if !userActor.HasPermission(ctx, db, "any-permission") {
		t.Errorf("User actor should always have permission")
	}

	// 2. Test API Key with specific permissions
	apiKeyID := "key-1"
	perms := []string{PermissionReadMetrics, PermissionIngestData}
	permsJSON, _ := json.Marshal(perms)
	_, err = db.Exec(`INSERT INTO api_keys (id, hash, salt, name, permissions, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		apiKeyID, "hash", "salt", "Test Key", string(permsJSON), now, now)
	if err != nil {
		t.Fatalf("failed to insert api key: %v", err)
	}

	keyActor := Actor{Type: ActorAPIKey, ID: apiKeyID}
	if !keyActor.HasPermission(ctx, db, PermissionReadMetrics) {
		t.Errorf("API Key should have PermissionReadMetrics")
	}
	if !keyActor.HasPermission(ctx, db, PermissionIngestData) {
		t.Errorf("API Key should have PermissionIngestData")
	}
	if keyActor.HasPermission(ctx, db, PermissionDeploy) {
		t.Errorf("API Key should NOT have PermissionDeploy")
	}
	if keyActor.HasPermission(ctx, db, PermissionDeployValidate) {
		t.Errorf("API Key should NOT have PermissionDeployValidate")
	}

	// 2a. Test API Key with PermissionDeploy (can deploy AND validate)
	deployKeyID := "key-deploy"
	deployPermsJSON, _ := json.Marshal([]string{PermissionDeploy})
	_, err = db.Exec(`INSERT INTO api_keys (id, hash, salt, name, permissions, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		deployKeyID, "hash", "salt", "Deploy Key", string(deployPermsJSON), now, now)
	if err != nil {
		t.Fatalf("failed to insert deploy api key: %v", err)
	}

	deployKeyActor := Actor{Type: ActorAPIKey, ID: deployKeyID}
	if !deployKeyActor.HasPermission(ctx, db, PermissionDeploy) {
		t.Errorf("Deploy API Key should have PermissionDeploy")
	}
	if !deployKeyActor.HasPermission(ctx, db, PermissionDeployValidate) {
		t.Errorf("Deploy API Key should have PermissionDeployValidate (deploy permission allows validation)")
	}

	// 2b. Test API Key with PermissionDeployValidate (can validate, but NOT actual deploy)
	validateKeyID := "key-validate"
	validatePermsJSON, _ := json.Marshal([]string{PermissionDeployValidate})
	_, err = db.Exec(`INSERT INTO api_keys (id, hash, salt, name, permissions, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		validateKeyID, "hash", "salt", "Validate Key", string(validatePermsJSON), now, now)
	if err != nil {
		t.Fatalf("failed to insert validate api key: %v", err)
	}

	validateKeyActor := Actor{Type: ActorAPIKey, ID: validateKeyID}
	if !validateKeyActor.HasPermission(ctx, db, PermissionDeployValidate) {
		t.Errorf("Validate API Key should have PermissionDeployValidate")
	}
	if validateKeyActor.HasPermission(ctx, db, PermissionDeploy) {
		t.Errorf("Validate API Key should NOT have PermissionDeploy")
	}

	// 2c. Existing API keys with the legacy deploy:dry-run name keep working
	dryRunLegacyKeyID := "key-legacy-dry-run"
	dryRunLegacyPermsJSON, _ := json.Marshal([]string{PermissionDeployDryRunLegacy})
	_, err = db.Exec(`INSERT INTO api_keys (id, hash, salt, name, permissions, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		dryRunLegacyKeyID, "hash", "salt", "Legacy Dry Run Key", string(dryRunLegacyPermsJSON), now, now)
	if err != nil {
		t.Fatalf("failed to insert legacy api key: %v", err)
	}
	dryRunLegacyKeyActor := Actor{Type: ActorAPIKey, ID: dryRunLegacyKeyID}
	if !dryRunLegacyKeyActor.HasPermission(ctx, db, PermissionDeployValidate) {
		t.Errorf("Legacy deploy:dry-run API Key should have PermissionDeployValidate")
	}
	if dryRunLegacyKeyActor.HasPermission(ctx, db, PermissionDeploy) {
		t.Errorf("Legacy deploy:dry-run API Key should NOT have PermissionDeploy")
	}

	// 3. Test API Key with NO permissions (empty array)
	emptyKeyID := "key-empty"
	emptyPermsJSON, _ := json.Marshal([]string{})
	_, err = db.Exec(`INSERT INTO api_keys (id, hash, salt, name, permissions, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		emptyKeyID, "hash", "salt", "Empty Key", string(emptyPermsJSON), now, now)
	if err != nil {
		t.Fatalf("failed to insert empty api key: %v", err)
	}

	emptyKeyActor := Actor{Type: ActorAPIKey, ID: emptyKeyID}
	if emptyKeyActor.HasPermission(ctx, db, PermissionReadMetrics) {
		t.Errorf("Empty API Key should NOT have any permissions")
	}

	// 4. Test API Key with null/empty string permissions (Legacy)
	// We manually insert them without using InitSQLite again to see if HasPermission handles it correctly (it should return false now)
	legacyKeyID := "key-legacy"
	_, err = db.Exec(`INSERT INTO api_keys (id, hash, salt, name, permissions, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		legacyKeyID, "hash", "salt", "Legacy Key", nil, now, now)
	if err != nil {
		t.Fatalf("failed to insert legacy api key: %v", err)
	}

	legacyKeyActor := Actor{Type: ActorAPIKey, ID: legacyKeyID}
	if legacyKeyActor.HasPermission(ctx, db, PermissionReadMetrics) {
		t.Errorf("Legacy API Key (null) should NOT have permissions in HasPermission directly (it should be migrated by InitSQLite)")
	}

	// 5. Test Migration in InitSQLite
	// Re-run InitSQLite to trigger migration
	if err := InitSQLite(db); err != nil {
		t.Fatalf("failed to re-init sqlite: %v", err)
	}

	// Now legacyKey should have all permissions
	if !legacyKeyActor.HasPermission(ctx, db, PermissionReadMetrics) {
		t.Errorf("Legacy API Key should have all permissions after migration")
	}
	if !legacyKeyActor.HasPermission(ctx, db, PermissionDeploy) {
		t.Errorf("Legacy API Key should have all permissions after migration")
	}
}

func TestListAPIKeysLegacyMigration(t *testing.T) {
	db, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	// Initial init
	if err := InitSQLite(db); err != nil {
		t.Fatalf("failed to init sqlite: %v", err)
	}

	app := &App{Sqlite: db}
	ctx := context.Background()
	now := time.Now().UTC()

	// Insert a legacy key manually (bypassing CreateAPIKey which would add permissions)
	legacyKeyID := "legacy-1"
	_, err = db.Exec(`INSERT INTO api_keys (id, hash, salt, name, permissions, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		legacyKeyID, "hash", "salt", "Legacy", "", now, now)
	if err != nil {
		t.Fatalf("failed to insert legacy key: %v", err)
	}

	// List keys before migration
	keys, err := ListAPIKeys(app, ctx)
	if err != nil {
		t.Fatalf("ListAPIKeys failed: %v", err)
	}
	if len(keys.Keys) != 1 {
		t.Fatalf("expected 1 key, got %d", len(keys.Keys))
	}
	if len(keys.Keys[0].PermissionsList) != 0 {
		t.Errorf("expected 0 permissions for unmigrated legacy key, got %d", len(keys.Keys[0].PermissionsList))
	}

	// Run migration
	if err := InitSQLite(db); err != nil {
		t.Fatalf("InitSQLite failed: %v", err)
	}

	// List keys after migration
	keys, err = ListAPIKeys(app, ctx)
	if err != nil {
		t.Fatalf("ListAPIKeys failed: %v", err)
	}
	if len(keys.Keys[0].PermissionsList) != len(AllPermissions) {
		t.Errorf("expected %d permissions after migration, got %d", len(AllPermissions), len(keys.Keys[0].PermissionsList))
	}
}

func TestStateAwareValidationGuards(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, InitSQLite(sdb))

	pwHashBytes, err := bcrypt.GenerateFromPassword([]byte("Pass123!"), bcrypt.MinCost)
	require.NoError(t, err)
	pwHash := string(pwHashBytes)
	pwdRev := ComputePasswordRevision(pwHash)

	sessID := "sess-active"
	sessToken := SESSION_TOKEN_PREFIX + sessID + ".0123456789abcdef0123456789abcdef"
	salt := "saltsaltsaltsaltsaltsaltsaltsalt"
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte(sessToken))
	sessHash := hex.EncodeToString(mac.Sum(nil))

	now := time.Now().UTC()
	_, err = sdb.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES ('u1', 'u1@example.com', 'User 1', ?, ?, ?)`, pwHash, now, now)
	require.NoError(t, err)
	_, err = sdb.Exec(`INSERT INTO sessions (id, user_id, hash, salt, created_at) VALUES (?, 'u1', ?, ?, ?)`, sessID, sessHash, salt, now.Add(-2*time.Hour))
	require.NoError(t, err)

	t.Run("ValidateUserSession enforces SessionExp expiry and matches validateSessionToken on zero SessionExp", func(t *testing.T) {
		appValid := &App{
			LoginRequired: true,
			SessionExp:    3 * time.Hour,
			Sqlite:        sdb,
		}
		assert.True(t, ValidateUserSession(appValid, t.Context(), "u1", sessID, pwdRev))

		appExpired := &App{
			LoginRequired: true,
			SessionExp:    time.Hour,
			Sqlite:        sdb,
		}
		assert.False(t, ValidateUserSession(appExpired, t.Context(), "u1", sessID, pwdRev))

		appZeroExp := &App{
			LoginRequired: true,
			SessionExp:    0,
			Sqlite:        sdb,
		}
		info, err := ValidToken(appZeroExp, t.Context(), sessToken)
		require.NoError(t, err)
		assert.False(t, info.Valid)
		assert.False(t, ValidateUserSession(appZeroExp, t.Context(), "u1", sessID, pwdRev))
	})

	t.Run("ValidateUserSession and ValidToken reject soft-deleted user even if session row remains", func(t *testing.T) {
		delSessID := "sess-soft-deleted"
		delSessToken := SESSION_TOKEN_PREFIX + delSessID + ".fedcba9876543210fedcba9876543210"
		delMac := hmac.New(sha256.New, []byte(salt))
		delMac.Write([]byte(delSessToken))
		delHash := hex.EncodeToString(delMac.Sum(nil))

		_, err := sdb.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at, deleted_at) VALUES ('u-del', 'del@example.com', 'Deleted', ?, ?, ?, ?)`, pwHash, now, now, now)
		require.NoError(t, err)
		_, err = sdb.Exec(`INSERT INTO sessions (id, user_id, hash, salt, created_at) VALUES (?, 'u-del', ?, ?, ?)`, delSessID, delHash, salt, now)
		require.NoError(t, err)

		app := &App{
			LoginRequired: true,
			SessionExp:    24 * time.Hour,
			Sqlite:        sdb,
		}
		assert.False(t, ValidateUserSession(app, t.Context(), "u-del", delSessID, pwdRev))

		info, err := ValidToken(app, t.Context(), delSessToken)
		require.NoError(t, err)
		assert.False(t, info.Valid)
	})

	t.Run("ValidateAPIKeyActor scopes data:query permission strictly to TMP_DASHBOARD_PREFIX and rejects empty dashboardID", func(t *testing.T) {
		_, err := sdb.Exec(
			`INSERT INTO api_keys (id, hash, salt, name, permissions, created_at, updated_at) VALUES ('key-query-only', 'h', 's', 'Query Key', '["data:query"]', ?, ?)`,
			now, now,
		)
		require.NoError(t, err)

		app := &App{
			LoginRequired: true,
			Sqlite:        sdb,
		}
		assert.False(t, ValidateAPIKeyActor(app, t.Context(), "key-query-only", ""), "empty dashboardID must fail closed")
		assert.False(t, ValidateAPIKeyActor(app, t.Context(), "key-query-only", "regular-dash-id"), "data:query key must not validate on regular dashboard")
		assert.True(t, ValidateAPIKeyActor(app, t.Context(), "key-query-only", TMP_DASHBOARD_PREFIX+"123"), "data:query key is valid on temporary SQL download dashboard")
	})

	t.Run("ValidatePublicShareToken rejects password-protected share when password_hash is NULL or empty", func(t *testing.T) {
		_, err := sdb.Exec(
			`INSERT INTO apps (id, name, content, created_at, updated_at, visibility, password_hash, type) VALUES ('dash-no-pw', 'No PW Dash', 'SELECT 1;', ?, ?, 'password-protected', NULL, 'dashboard')`,
			now, now,
		)
		require.NoError(t, err)

		app := &App{
			LoginRequired: true,
			Sqlite:        sdb,
		}
		dash, err := GetDashboardInfo(app, t.Context(), "dash-no-pw")
		require.NoError(t, err)
		assert.False(t, ValidatePublicShareToken(app, t.Context(), "dash-no-pw", "password-protected", dash.ShareRevision))
	})

	t.Run("SQLiteDSN guards empty path and enables INCREMENTAL auto_vacuum on new DB", func(t *testing.T) {
		assert.Equal(t, "", SQLiteDSN(""))

		p := filepath.Join(t.TempDir(), "fresh.sqlite")
		freshDB, err := sqlx.Connect("sqlite", SQLiteDSN(p))
		require.NoError(t, err)
		defer freshDB.Close()
		require.NoError(t, InitSQLite(freshDB))

		var autoVacuum int
		require.NoError(t, freshDB.Get(&autoVacuum, "PRAGMA auto_vacuum"))
		assert.Equal(t, 2, autoVacuum, "expected PRAGMA auto_vacuum = 2 (INCREMENTAL)")
	})

	t.Run("ValidateJWTClaims fails closed on malformed claim types and unscoped shareDashboardId", func(t *testing.T) {
		noLoginApp := &App{
			LoginRequired: false,
			SessionExp:    24 * time.Hour,
			Sqlite:        sdb,
		}
		assert.Nil(t, ValidateJWTClaims(noLoginApp, t.Context(), map[string]any{"userId": 123}))
		assert.Nil(t, ValidateJWTClaims(noLoginApp, t.Context(), map[string]any{"userId": ""}))
		assert.Nil(t, ValidateJWTClaims(noLoginApp, t.Context(), map[string]any{"apiKeyId": 123}))
		assert.Nil(t, ValidateJWTClaims(noLoginApp, t.Context(), map[string]any{"public": true}))
		assert.Nil(t, ValidateJWTClaims(noLoginApp, t.Context(), map[string]any{"dashboardId": 123}))
		assert.Nil(t, ValidateJWTClaims(noLoginApp, t.Context(), map[string]any{"dashboardId": ""}))
		assert.Nil(t, ValidateJWTClaims(noLoginApp, t.Context(), map[string]any{"shareDashboardId": 123}))

		// Public token with shareDashboardId but missing dashboardId must fail closed
		nowShare := time.Now().UTC()
		_, err := sdb.Exec(
			`INSERT INTO apps (id, name, content, created_at, updated_at, visibility, share_updated_at, type) VALUES ('dash-pub-1', 'Pub Dash', 'SELECT 1;', ?, ?, 'public', ?, 'dashboard')`,
			nowShare, nowShare, nowShare,
		)
		require.NoError(t, err)
		rev := ComputeShareRevision("public", nil, &nowShare)
		assert.Nil(t, ValidateJWTClaims(&App{LoginRequired: true, Sqlite: sdb}, t.Context(), map[string]any{
			"public":           "public",
			"shareDashboardId": "dash-pub-1",
			"shareRev":         rev,
		}))
		act := ValidateJWTClaims(&App{LoginRequired: true, Sqlite: sdb}, t.Context(), map[string]any{
			"public":           "public",
			"dashboardId":      "target-pdf-dash",
			"shareDashboardId": "dash-pub-1",
			"shareRev":         rev,
		})
		require.NotNil(t, act)
		assert.Equal(t, ActorPublic, act.Type)
	})

	t.Run("ValidateJWTClaims supports stateless external userId with JWTSecretStatic while enforcing DB session for built-in users and rejecting sessionId in SSO mode", func(t *testing.T) {
		staticApp := &App{
			LoginRequired:   true,
			JWTSecretStatic: true,
			SessionExp:      24 * time.Hour,
			Sqlite:          sdb,
		}
		// External userId not in SQLite users table and without sessionId succeeds when JWTSecretStatic is true
		extActor := ValidateJWTClaims(staticApp, t.Context(), map[string]any{
			"userId":      "external-tenant-user-42",
			"dashboardId": "dash-pub-1",
		})
		require.NotNil(t, extActor)
		assert.Equal(t, ActorUser, extActor.Type)
		assert.Equal(t, "external-tenant-user-42", extActor.ID)

		// Built-in SQLite user (active or soft-deleted) WITHOUT sessionId is rejected even when JWTSecretStatic is true
		assert.Nil(t, ValidateJWTClaims(staticApp, t.Context(), map[string]any{"userId": "u1"}))
		assert.Nil(t, ValidateJWTClaims(staticApp, t.Context(), map[string]any{"userId": "u-del"}))

		// Built-in SQLite user WITH valid sessionId and pwdRev succeeds, and fails on wrong pwdRev
		validBuiltIn := ValidateJWTClaims(staticApp, t.Context(), map[string]any{
			"userId":    "u1",
			"sessionId": sessID,
			"pwdRev":    pwdRev,
		})
		require.NotNil(t, validBuiltIn)
		assert.Nil(t, ValidateJWTClaims(staticApp, t.Context(), map[string]any{
			"userId":    "u1",
			"sessionId": sessID,
			"pwdRev":    "stale-rev",
		}))

		// When JWTSecretStatic is false, external userId without session is rejected
		dynamicApp := &App{
			LoginRequired:   true,
			JWTSecretStatic: false,
			SessionExp:      24 * time.Hour,
			Sqlite:          sdb,
		}
		assert.Nil(t, ValidateJWTClaims(dynamicApp, t.Context(), map[string]any{
			"userId": "external-tenant-user-42",
		}))

		// In SSO mode, built-in Shaper session JWTs (carrying sessionId + pwdRev) are rejected,
		// while external SSO JWTs (even if the IdP includes its own sessionId) are allowed.
		ssoApp := &App{
			LoginRequired: true,
			SSOLoginURL:   "https://sso.example.com/login",
			SessionExp:    24 * time.Hour,
			Sqlite:        sdb,
		}
		assert.Nil(t, ValidateJWTClaims(ssoApp, t.Context(), map[string]any{
			"userId":    "u1",
			"sessionId": sessID,
			"pwdRev":    pwdRev,
		}))
		assert.NotNil(t, ValidateJWTClaims(ssoApp, t.Context(), map[string]any{
			"userId":    "sso-user-99",
			"sessionId": "external-idp-session-id",
		}))
	})

	t.Run("HandleDeleteFolder deletes nested folders and child apps atomically and is idempotent", func(t *testing.T) {
		silentLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
		folderApp := &App{Sqlite: sdb, Logger: silentLogger}
		_, err := sdb.Exec(`INSERT INTO folders (id, parent_folder_id, name, created_at, updated_at) VALUES ('f-root', NULL, 'Root', ?, ?)`, now, now)
		require.NoError(t, err)
		_, err = sdb.Exec(`INSERT INTO folders (id, parent_folder_id, name, created_at, updated_at) VALUES ('f-child', 'f-root', 'Child', ?, ?)`, now, now)
		require.NoError(t, err)
		_, err = sdb.Exec(`INSERT INTO apps (id, folder_id, name, content, created_at, updated_at, visibility, type) VALUES ('app-in-child', 'f-child', 'Child Dash', 'SELECT 1;', ?, ?, 'public', 'dashboard')`, now, now)
		require.NoError(t, err)

		delBytes, err := json.Marshal(DeleteFolderPayload{ID: "f-root", Timestamp: now, DeletedBy: "user:u1"})
		require.NoError(t, err)
		require.True(t, HandleDeleteFolder(folderApp, delBytes))

		var remaining int
		require.NoError(t, sdb.Get(&remaining, `SELECT COUNT(*) FROM apps WHERE id = 'app-in-child'`))
		assert.Equal(t, 0, remaining)
		require.NoError(t, sdb.Get(&remaining, `SELECT COUNT(*) FROM folders WHERE id IN ('f-root', 'f-child')`))
		assert.Equal(t, 0, remaining)

		// Repeating delete on already-deleted folder remains idempotent
		require.True(t, HandleDeleteFolder(folderApp, delBytes))
	})

	t.Run("Scoped Actor permissions attenuate user and API key permissions and reject malformed claims", func(t *testing.T) {
		_, err := sdb.Exec(
			`INSERT INTO api_keys (id, hash, salt, name, permissions, created_at, updated_at) VALUES ('key-preview-only', 'h', 's', 'Preview Key', '["dashboard:preview","schema:read"]', ?, ?)`,
			now, now,
		)
		require.NoError(t, err)

		app := &App{
			LoginRequired: true,
			Sqlite:        sdb,
		}

		// dashboard:preview key must NOT be able to read even temporary dashboards
		assert.False(t, ValidateAPIKeyActor(app, t.Context(), "key-preview-only", TMP_DASHBOARD_PREFIX+"abc"))
		assert.False(t, ValidateAPIKeyActor(app, t.Context(), "key-preview-only", "regular-dash"))

		// Scoped user actor is restricted to its token permissions
		scopedUser := Actor{
			Type:        ActorUser,
			ID:          "u1",
			Permissions: []string{PermissionReadSchema, PermissionDeploy},
		}
		assert.True(t, scopedUser.IsScoped())
		assert.True(t, scopedUser.HasPermission(t.Context(), sdb, PermissionReadSchema))
		assert.True(t, scopedUser.HasPermission(t.Context(), sdb, PermissionDeploy))
		assert.True(t, scopedUser.HasPermission(t.Context(), sdb, PermissionDeployValidate), "deploy implies deploy:validate")
		assert.False(t, scopedUser.HasPermission(t.Context(), sdb, PermissionReadDashboard))
		assert.False(t, scopedUser.HasPermission(t.Context(), sdb, PermissionQueryData))

		// Empty non-nil permission slice denies everything
		emptyScoped := Actor{Type: ActorUser, ID: "u1", Permissions: []string{}}
		assert.True(t, emptyScoped.IsScoped())
		assert.False(t, emptyScoped.HasPermission(t.Context(), sdb, PermissionReadSchema))

		// Unscoped user actor retains full access
		unscopedUser := Actor{Type: ActorUser, ID: "u1"}
		assert.False(t, unscopedUser.IsScoped())
		assert.True(t, unscopedUser.HasPermission(t.Context(), sdb, PermissionReadDashboard))

		// Scoped API key intersects token scope with DB permissions
		scopedKey := Actor{
			Type:        ActorAPIKey,
			ID:          "key-preview-only",
			Permissions: []string{PermissionReadSchema, PermissionQueryData},
		}
		assert.True(t, scopedKey.HasPermission(t.Context(), sdb, PermissionReadSchema))
		assert.False(t, scopedKey.HasPermission(t.Context(), sdb, PermissionDashboardPreview), "not in token scope")
		assert.False(t, scopedKey.HasPermission(t.Context(), sdb, PermissionQueryData), "not in DB permissions")

		// ValidateJWTClaims parses valid permissions claim and rejects malformed ones
		noLoginApp := &App{LoginRequired: false, Sqlite: sdb}
		validActor := ValidateJWTClaims(noLoginApp, t.Context(), map[string]any{
			"permissions": []any{PermissionReadSchema, PermissionDashboardPreview},
		})
		require.NotNil(t, validActor)
		assert.True(t, validActor.IsScoped())
		assert.Equal(t, []string{PermissionReadSchema, PermissionDashboardPreview}, validActor.Permissions)

		assert.Nil(t, ValidateJWTClaims(noLoginApp, t.Context(), map[string]any{"permissions": "schema:read"}))
		assert.Nil(t, ValidateJWTClaims(noLoginApp, t.Context(), map[string]any{"permissions": []any{123}}))
		assert.Nil(t, ValidateJWTClaims(noLoginApp, t.Context(), map[string]any{"permissions": []any{""}}))
	})

	t.Run("ValidateAPIToken and ValidToken handle static API token", func(t *testing.T) {
		assert.False(t, ValidateAPIToken(nil, "token"))
		assert.False(t, ValidateAPIToken(&App{}, "token"))
		assert.False(t, ValidateAPIToken(&App{APIToken: "secret"}, ""))
		assert.False(t, ValidateAPIToken(&App{APIToken: "secret"}, "wrong"))
		assert.False(t, ValidateAPIToken(&App{APIToken: "secret"}, "much-longer-wrong-token"))
		assert.True(t, ValidateAPIToken(&App{APIToken: "secret"}, "secret"))

		appWithToken := &App{
			LoginRequired: true,
			APIToken:      "my-api-token-value-1234",
			SessionExp:    24 * time.Hour,
			Sqlite:        sdb,
		}
		info, err := ValidToken(appWithToken, t.Context(), "my-api-token-value-1234")
		require.NoError(t, err)
		assert.True(t, info.Valid)
		assert.True(t, info.IsAPIToken)
		assert.False(t, info.IsUser)
		assert.Empty(t, info.APIKeyID)

		info, err = ValidToken(appWithToken, t.Context(), "wrong-token")
		require.NoError(t, err)
		assert.False(t, info.Valid)
	})

	t.Run("ValidateJWTClaims validates apiToken claim value, dashboardId, and tokenRev", func(t *testing.T) {
		tokenVal := "configured-token-value-1234"
		appWithToken := &App{
			LoginRequired: true,
			APIToken:      tokenVal,
			Sqlite:        sdb,
		}
		rev := ComputeAPITokenRevision(tokenVal)

		actor := ValidateJWTClaims(appWithToken, t.Context(), map[string]any{
			"apiToken":    true,
			"dashboardId": "dash-1",
			"tokenRev":    rev,
		})
		require.NotNil(t, actor)
		assert.Equal(t, ActorAPIToken, actor.Type)

		// Reject when APIToken is not configured
		appNoToken := &App{
			LoginRequired: true,
			Sqlite:        sdb,
		}
		assert.Nil(t, ValidateJWTClaims(appNoToken, t.Context(), map[string]any{
			"apiToken":    true,
			"dashboardId": "dash-1",
			"tokenRev":    rev,
		}))

		// Reject non-true apiToken values even if userId is also present
		for _, badVal := range []any{false, "", nil, 1, "true"} {
			assert.Nil(t, ValidateJWTClaims(appWithToken, t.Context(), map[string]any{
				"apiToken":    badVal,
				"dashboardId": "dash-1",
				"tokenRev":    rev,
				"userId":      "user-1",
			}), "expected nil for apiToken=%v", badVal)
		}

		// Reject apiToken JWT without dashboardId
		assert.Nil(t, ValidateJWTClaims(appWithToken, t.Context(), map[string]any{
			"apiToken": true,
			"tokenRev": rev,
		}))

		// Reject apiToken JWT with missing or rotated tokenRev
		assert.Nil(t, ValidateJWTClaims(appWithToken, t.Context(), map[string]any{
			"apiToken":    true,
			"dashboardId": "dash-1",
		}))
		assert.Nil(t, ValidateJWTClaims(appWithToken, t.Context(), map[string]any{
			"apiToken":    true,
			"dashboardId": "dash-1",
			"tokenRev":    ComputeAPITokenRevision("rotated-different-token-value"),
		}))

		// Reject apiToken JWT for temporary dashboard when NoCustomSQL is enabled
		appNoCustomSQL := &App{
			LoginRequired: true,
			APIToken:      tokenVal,
			NoCustomSQL:   true,
			Sqlite:        sdb,
		}
		assert.Nil(t, ValidateJWTClaims(appNoCustomSQL, t.Context(), map[string]any{
			"apiToken":    true,
			"dashboardId": TMP_DASHBOARD_PREFIX + "123",
			"tokenRev":    rev,
		}))
		assert.NotNil(t, ValidateJWTClaims(appNoCustomSQL, t.Context(), map[string]any{
			"apiToken":    true,
			"dashboardId": "dash-1",
			"tokenRev":    rev,
		}))
	})

	t.Run("ActorAPIToken has all permissions without DB lookup", func(t *testing.T) {
		actor := Actor{Type: ActorAPIToken}
		assert.True(t, actor.HasPermission(t.Context(), sdb, PermissionDeploy))
		assert.True(t, actor.HasPermission(t.Context(), sdb, PermissionReadMetrics))
		assert.True(t, actor.HasPermission(t.Context(), sdb, PermissionGenerateJWT))
		assert.True(t, actor.HasPermission(t.Context(), sdb, PermissionQueryData))
	})
}

func TestNormalizePermissions(t *testing.T) {
	assert.Nil(t, NormalizePermissions(nil))
	assert.Equal(t,
		[]string{PermissionReadSchema, PermissionDeployValidate, PermissionDashboardPreview},
		NormalizePermissions([]string{PermissionReadSchema, PermissionDeployDryRunLegacy, PermissionDashboardPreview, PermissionDeployValidate}),
	)
	assert.True(t, IsAllowedCLIPermission(PermissionDeployDryRunLegacy))
}

func TestActorCanReadDataAndFailClosed(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	_, err = sdb.Exec(`CREATE TABLE api_keys (id TEXT PRIMARY KEY, permissions TEXT)`)
	require.NoError(t, err)
	_, err = sdb.Exec(`INSERT INTO api_keys (id, permissions) VALUES
		('k-validate', '["deploy:validate"]'),
		('k-query', '["data:query"]'),
		('k-dash', '["dashboard:read"]')`)
	require.NoError(t, err)

	ctx := t.Context()

	// Unscoped privileged actors can read data
	assert.True(t, (Actor{Type: ActorUser, ID: "u1"}).CanReadData(ctx, sdb))
	assert.True(t, (Actor{Type: ActorNoAuth}).CanReadData(ctx, sdb))
	assert.True(t, (Actor{Type: ActorTask}).CanReadData(ctx, sdb))

	// Scoped CLI user cannot read data
	assert.False(t, (Actor{Type: ActorUser, ID: "u1", Permissions: CLIDevPermissions}).CanReadData(ctx, sdb))
	assert.False(t, (Actor{Type: ActorUser, ID: "u1", Permissions: CLIFullPermissions}).CanReadData(ctx, sdb))

	// Public actor can only read its dashboard, never arbitrary data or other permissions
	pub := Actor{Type: ActorPublic}
	assert.True(t, pub.HasPermission(ctx, sdb, PermissionReadDashboard))
	assert.False(t, pub.HasPermission(ctx, sdb, PermissionQueryData))
	assert.False(t, pub.HasPermission(ctx, sdb, PermissionDeployValidate))
	assert.False(t, pub.CanReadData(ctx, sdb))

	// Zero-value and unknown actor types fail closed
	for _, unknown := range []Actor{{}, {Type: ActorType("unknown")}} {
		assert.False(t, unknown.HasPermission(ctx, sdb, PermissionReadDashboard))
		assert.False(t, unknown.HasPermission(ctx, sdb, PermissionQueryData))
		assert.False(t, unknown.CanReadData(ctx, sdb))
	}

	// API key checks + nil DB guard
	assert.False(t, (Actor{Type: ActorAPIKey, ID: "k-validate"}).CanReadData(ctx, sdb))
	assert.True(t, (Actor{Type: ActorAPIKey, ID: "k-query"}).CanReadData(ctx, sdb))
	assert.True(t, (Actor{Type: ActorAPIKey, ID: "k-dash"}).CanReadData(ctx, sdb))
	assert.False(t, (Actor{Type: ActorAPIKey, ID: "k-query", Permissions: CLIDevPermissions}).CanReadData(ctx, sdb))
	assert.False(t, (Actor{Type: ActorAPIKey, ID: "k-query"}).HasPermission(ctx, nil, PermissionQueryData))
	assert.False(t, (Actor{Type: ActorAPIKey, ID: "k-query"}).CanReadData(ctx, nil))
}

func TestLogin_AccountEnumerationProtection(t *testing.T) {
	// Ensure dummyPasswordHash is a valid bcrypt hash matching bcrypt.DefaultCost
	// and executes full Blowfish verification rounds.
	cost, err := bcrypt.Cost(dummyPasswordHash)
	require.NoError(t, err, "dummyPasswordHash must be a valid bcrypt hash")
	assert.Equal(t, bcrypt.DefaultCost, cost, "dummyPasswordHash cost must match bcrypt.DefaultCost")
	assert.ErrorIs(t, bcrypt.CompareHashAndPassword(dummyPasswordHash, []byte("probe")), bcrypt.ErrMismatchedHashAndPassword)

	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, InitSQLite(sdb))

	pwHash, err := bcrypt.GenerateFromPassword([]byte("CorrectPassword123!"), bcrypt.DefaultCost)
	require.NoError(t, err)

	now := time.Now().UTC()
	_, err = sdb.Exec(`
		INSERT INTO users (id, email, name, password_hash, created_at, updated_at)
		VALUES ('u-active', 'active@example.com', 'Active User', ?, ?, ?);
		INSERT INTO users (id, email, name, password_hash, created_at, updated_at, deleted_at)
		VALUES ('u-deleted', 'deleted@example.com', 'Deleted User', ?, ?, ?, ?);
		INSERT INTO users (id, email, name, password_hash, created_at, updated_at)
		VALUES ('u-nopw', 'nopw@example.com', 'No Password User', NULL, ?, ?);
		INSERT INTO users (id, email, name, password_hash, created_at, updated_at)
		VALUES ('u-emptypw', 'emptypw@example.com', 'Empty Password User', '', ?, ?);
		INSERT INTO users (id, email, name, password_hash, created_at, updated_at)
		VALUES ('u-badhash', 'badhash@example.com', 'Malformed Hash User', 'not-a-valid-bcrypt-hash', ?, ?);
	`, string(pwHash), now, now, string(pwHash), now, now, now, now, now, now, now, now, now)
	require.NoError(t, err)

	app := &App{
		LoginRequired: true,
		Sqlite:        sdb,
	}
	ctx := t.Context()

	longPassword := strings.Repeat("a", 100)

	// All invalid credential scenarios must return identical ErrInvalidCredentials
	cases := []struct {
		name     string
		email    string
		password string
	}{
		{"unknown email", "nobody@example.com", "WrongPassword123!"},
		{"existing email wrong password", "active@example.com", "WrongPassword123!"},
		{"existing email >72-byte password", "active@example.com", longPassword},
		{"unknown email >72-byte password", "nobody@example.com", longPassword},
		{"soft-deleted email right password", "deleted@example.com", "CorrectPassword123!"},
		{"user with null password_hash", "nopw@example.com", "WrongPassword123!"},
		{"user with empty password_hash", "emptypw@example.com", "WrongPassword123!"},
		{"user with malformed password_hash", "badhash@example.com", "WrongPassword123!"},
	}

	var firstErrMsg string
	for _, tc := range cases {
		tok, err := Login(app, ctx, tc.email, tc.password)
		assert.Empty(t, tok, tc.name)
		require.Error(t, err, tc.name)
		assert.True(t, errors.Is(err, ErrInvalidCredentials), "%s: expected ErrInvalidCredentials, got %v", tc.name, err)
		if firstErrMsg == "" {
			firstErrMsg = err.Error()
		} else {
			assert.Equal(t, firstErrMsg, err.Error(), "%s: error string must match across all failure modes", tc.name)
		}
	}

	// Verify unknown-email and malformed-hash logins perform equivalent bcrypt work
	// (no fast-path timing gap). Interleaving samples avoids correlated CPU burst bias,
	// and taking the minimum over 3 samples filters out OS scheduling jitter.
	var minWrongPw, minUnknown, minBadHash time.Duration
	for i := range 3 {
		start := time.Now()
		_, _ = Login(app, ctx, "active@example.com", "WrongPassword123!")
		if d := time.Since(start); i == 0 || d < minWrongPw {
			minWrongPw = d
		}

		start = time.Now()
		_, _ = Login(app, ctx, "nobody@example.com", "WrongPassword123!")
		if d := time.Since(start); i == 0 || d < minUnknown {
			minUnknown = d
		}

		start = time.Now()
		_, _ = Login(app, ctx, "badhash@example.com", "WrongPassword123!")
		if d := time.Since(start); i == 0 || d < minBadHash {
			minBadHash = d
		}
	}

	assert.GreaterOrEqual(t, minUnknown, minWrongPw/3,
		"unknown-email login (%v) was significantly faster than wrong-password login (%v)", minUnknown, minWrongPw)
	assert.LessOrEqual(t, minUnknown, minWrongPw*3,
		"unknown-email login (%v) was significantly slower than wrong-password login (%v)", minUnknown, minWrongPw)
	assert.GreaterOrEqual(t, minBadHash, minWrongPw/3,
		"malformed-hash login (%v) was significantly faster than wrong-password login (%v)", minBadHash, minWrongPw)
	assert.LessOrEqual(t, minBadHash, minWrongPw*3,
		"malformed-hash login (%v) was significantly slower than wrong-password login (%v)", minBadHash, minWrongPw)
}
func TestResetJWTSecretRejectsStaticSecret(t *testing.T) {
	app := &App{JWTSecretStatic: true}
	app.SetJWTSecret([]byte("static-secret"))
	_, err := ResetJWTSecret(app, context.Background())
	require.Error(t, err)
	assert.Equal(t, []byte("static-secret"), app.GetJWTSecret())
}

func TestAPIKeysRevokedOnPasswordChangeAndUserDeletion(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, InitSQLite(sdb))

	app := &App{
		Sqlite:        sdb,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		LoginRequired: true,
		SessionExp:    time.Hour,
	}
	ctx := context.Background()
	now := time.Now().UTC()

	// Seed two active users so deleting user-1 is allowed (not last active user)
	oldHash, err := bcrypt.GenerateFromPassword([]byte("OldPass123!"), bcrypt.MinCost)
	require.NoError(t, err)
	newHash, err := bcrypt.GenerateFromPassword([]byte("NewPass123!"), bcrypt.MinCost)
	require.NoError(t, err)

	_, err = sdb.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES
		('u1', 'u1@example.com', 'User 1', ?, ?, ?),
		('u2', 'u2@example.com', 'User 2', ?, ?, ?)`,
		string(oldHash), now, now, string(oldHash), now, now)
	require.NoError(t, err)

	insertKey := func(id, createdBy string) string {
		tok := API_KEY_PREFIX + id + ".secretpart1234567890"
		salt := "testsalt"
		mac := hmac.New(sha256.New, []byte(salt))
		mac.Write([]byte(tok))
		h := hex.EncodeToString(mac.Sum(nil))
		_, err := sdb.Exec(`INSERT INTO api_keys (id, hash, salt, name, permissions, created_at, updated_at, created_by) VALUES (?, ?, ?, ?, '["data:query","jwt","dashboard:read"]', ?, ?, ?)`,
			id, h, salt, "key-"+id, now, now, createdBy)
		require.NoError(t, err)
		return tok
	}

	k1 := insertKey("k1", "user:u1")
	k2 := insertKey("k2", "user:u2")

	// Baseline: both keys validate and pass actor checks
	ok, err := ValidateAPIKey(sdb, ctx, k1)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.True(t, ValidateAPIKeyActor(app, ctx, "k1", "dash-1"))

	// 1a. Password change for u1 without opt-in leaves u1's API keys intact
	pwKeepPayload, err := json.Marshal(UpdateUserPasswordPayload{
		UserID:       "u1",
		PasswordHash: string(newHash),
		Timestamp:    now,
		UpdatedBy:    "user:u1",
	})
	require.NoError(t, err)
	assert.True(t, HandleUpdateUserPassword(app, pwKeepPayload))

	ok, err = ValidateAPIKey(sdb, ctx, k1)
	require.NoError(t, err)
	assert.True(t, ok, "u1 key must remain valid on password change unless revokeApiKeys is requested")

	// 1b. Password change for u1 with RevokeAPIKeys=true revokes u1's API keys and leaves u2's intact
	pwRevokePayload, err := json.Marshal(UpdateUserPasswordPayload{
		UserID:        "u1",
		PasswordHash:  string(oldHash),
		Timestamp:     now,
		UpdatedBy:     "user:u1",
		RevokeAPIKeys: true,
	})
	require.NoError(t, err)
	assert.True(t, HandleUpdateUserPassword(app, pwRevokePayload))

	ok, err = ValidateAPIKey(sdb, ctx, k1)
	require.NoError(t, err)
	assert.False(t, ok, "u1 key must be revoked when revokeApiKeys is true")
	assert.False(t, ValidateAPIKeyActor(app, ctx, "k1", "dash-1"))

	ok, err = ValidateAPIKey(sdb, ctx, k2)
	require.NoError(t, err)
	assert.True(t, ok, "u2 key must remain valid when u1 revokes their own keys on password change")

	// 2. Deleting u1 revokes a new API key created by u1 by default (KeepAPIKeys=false)
	k1b := insertKey("k1b", "user:u1")
	ok, err = ValidateAPIKey(sdb, ctx, k1b)
	require.NoError(t, err)
	assert.True(t, ok)

	delPayload, err := json.Marshal(DeleteUserPayload{
		ID:        "u1",
		Timestamp: now,
		DeletedBy: "user:u2",
	})
	require.NoError(t, err)
	assert.True(t, HandleDeleteUser(app, delPayload))

	ok, err = ValidateAPIKey(sdb, ctx, k1b)
	require.NoError(t, err)
	assert.False(t, ok, "u1 key must be revoked after user deletion")
	assert.False(t, ValidateAPIKeyActor(app, ctx, "k1b", "dash-1"))

	// 2b. Deleting a user with KeepAPIKeys=true detaches their API keys so they remain active
	_, err = sdb.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES ('u3', 'u3@example.com', 'User 3', ?, ?, ?)`,
		string(oldHash), now, now)
	require.NoError(t, err)
	k3 := insertKey("k3", "user:u3")
	delKeepPayload, err := json.Marshal(DeleteUserPayload{
		ID:          "u3",
		Timestamp:   now,
		DeletedBy:   "user:u2",
		KeepAPIKeys: true,
	})
	require.NoError(t, err)
	assert.True(t, HandleDeleteUser(app, delKeepPayload))

	ok, err = ValidateAPIKey(sdb, ctx, k3)
	require.NoError(t, err)
	assert.True(t, ok, "u3 key must remain valid when KeepAPIKeys=true")
	assert.True(t, ValidateAPIKeyActor(app, ctx, "k3", "dash-1"))

	var k3Owner *string
	require.NoError(t, sdb.Get(&k3Owner, `SELECT created_by FROM api_keys WHERE id = 'k3'`))
	assert.Nil(t, k3Owner, "kept API key should be detached from deleted user")

	// 3. Defense in depth: even if an orphaned key row exists for a soft-deleted user,
	// ValidateAPIKey and ValidateAPIKeyActor must reject it.
	kOrphan := insertKey("k-orphan", "user:u1")
	ok, err = ValidateAPIKey(sdb, ctx, kOrphan)
	require.NoError(t, err)
	assert.False(t, ok, "orphaned key owned by soft-deleted user must be rejected")
	assert.False(t, ValidateAPIKeyActor(app, ctx, "k-orphan", "dash-1"))

	// And migration cleans up orphaned keys while preserving intentionally detached keys
	require.NoError(t, InitSQLite(sdb))
	var orphanCount, keptCount int
	require.NoError(t, sdb.Get(&orphanCount, `SELECT COUNT(*) FROM api_keys WHERE id = 'k-orphan'`))
	require.NoError(t, sdb.Get(&keptCount, `SELECT COUNT(*) FROM api_keys WHERE id = 'k3'`))
	assert.Equal(t, 0, orphanCount)
	assert.Equal(t, 1, keptCount)
}

func TestLoginRacingPasswordChangeCannotSurvive(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, InitSQLite(sdb))

	app := &App{
		Sqlite:        sdb,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		LoginRequired: true,
		SessionExp:    time.Hour,
	}
	ctx := context.Background()
	now := time.Now().UTC()

	oldHashBytes, err := bcrypt.GenerateFromPassword([]byte("OldPass123!"), bcrypt.MinCost)
	require.NoError(t, err)
	newHashBytes, err := bcrypt.GenerateFromPassword([]byte("NewPass123!"), bcrypt.MinCost)
	require.NoError(t, err)
	oldHash := string(oldHashBytes)
	newHash := string(newHashBytes)
	oldRev := ComputePasswordRevision(oldHash)
	newRev := ComputePasswordRevision(newHash)

	_, err = sdb.Exec(`INSERT INTO users (id, email, name, password_hash, created_at, updated_at) VALUES ('u1', 'u1@example.com', 'User 1', ?, ?, ?)`,
		oldHash, now, now)
	require.NoError(t, err)

	makeSessionPayload := func(id, pwdRev string) (string, []byte) {
		tok := SESSION_TOKEN_PREFIX + id + ".randomsuffix1234567890"
		salt := "salt123"
		mac := hmac.New(sha256.New, []byte(salt))
		mac.Write([]byte(tok))
		h := hex.EncodeToString(mac.Sum(nil))
		b, err := json.Marshal(CreateSessionPayload{
			ID:          id,
			UserID:      "u1",
			Hash:        h,
			Salt:        salt,
			PasswordRev: pwdRev,
			Timestamp:   now,
		})
		require.NoError(t, err)
		return tok, b
	}

	// Create the legitimate session that will initiate the password change
	ownerTok, ownerPayload := makeSessionPayload("sess-owner", oldRev)
	assert.True(t, HandleCreateSession(app, ownerPayload))

	// Owner rotates password (excluding sess-owner)
	pwPayload, err := json.Marshal(UpdateUserPasswordPayload{
		UserID:           "u1",
		PasswordHash:     newHash,
		Timestamp:        now,
		UpdatedBy:        "user:u1",
		ExcludeSessionID: "sess-owner",
	})
	require.NoError(t, err)
	assert.True(t, HandleUpdateUserPassword(app, pwPayload))

	// Owner's own session must have its password_rev updated and remain valid
	authOwner, err := ValidToken(app, ctx, ownerTok)
	require.NoError(t, err)
	assert.True(t, authOwner.Valid)
	assert.Equal(t, newRev, authOwner.PasswordRev)
	assert.True(t, ValidateUserSession(app, ctx, "u1", "sess-owner", newRev))

	// Now a racing Login that verified oldHash before the rotation commits its create_session event:
	// HandleCreateSession must reject the stale PasswordRev (returning true to ACK without inserting).
	racerTok, racerPayload := makeSessionPayload("sess-racer", oldRev)
	assert.True(t, HandleCreateSession(app, racerPayload))

	var racerExists bool
	require.NoError(t, sdb.Get(&racerExists, `SELECT EXISTS(SELECT 1 FROM sessions WHERE id = 'sess-racer')`))
	assert.False(t, racerExists, "racing login session with old password revision must not be inserted")

	authRacer, err := ValidToken(app, ctx, racerTok)
	require.NoError(t, err)
	assert.False(t, authRacer.Valid)

	// Defense in depth: even if a session row with stale password_rev existed in DB,
	// ValidToken and ValidateUserSession must reject it.
	_, err = sdb.Exec(`INSERT INTO sessions (id, user_id, hash, salt, created_at, password_rev) VALUES ('sess-stale', 'u1', 'h', 's', ?, ?)`, now, oldRev)
	require.NoError(t, err)
	assert.False(t, ValidateUserSession(app, ctx, "u1", "sess-stale", newRev))
	assert.False(t, ValidateUserSession(app, ctx, "u1", "sess-stale", oldRev))

	// Racing create_api_key with stale PasswordRev after password rotation must be ignored (ACK without inserting).
	staleKeyPayload, err := json.Marshal(CreateAPIKeyPayload{
		ID:          "k-racer",
		Timestamp:   now,
		Name:        "Racer Key",
		Hash:        "h",
		Salt:        "s",
		Permissions: []string{PermissionReadDashboard},
		CreatedBy:   "user:u1",
		PasswordRev: oldRev,
	})
	require.NoError(t, err)
	assert.True(t, HandleCreateAPIKey(app, staleKeyPayload))
	var racerKeyExists bool
	require.NoError(t, sdb.Get(&racerKeyExists, `SELECT EXISTS(SELECT 1 FROM api_keys WHERE id = 'k-racer')`))
	assert.False(t, racerKeyExists, "racing API key with old password revision must not be inserted")

	// Racing update_user_password with stale PreviousPasswordRev must be ignored without overwriting newHash.
	attackerHashBytes, err := bcrypt.GenerateFromPassword([]byte("AttackerPass123!"), bcrypt.MinCost)
	require.NoError(t, err)
	stalePwPayload, err := json.Marshal(UpdateUserPasswordPayload{
		UserID:              "u1",
		PasswordHash:        string(attackerHashBytes),
		PreviousPasswordRev: oldRev,
		Timestamp:           now,
		UpdatedBy:           "user:u1",
	})
	require.NoError(t, err)
	assert.True(t, HandleUpdateUserPassword(app, stalePwPayload))
	var currentHash string
	require.NoError(t, sdb.Get(&currentHash, `SELECT password_hash FROM users WHERE id = 'u1'`))
	assert.Equal(t, newHash, currentHash, "stale password update must not overwrite newer password")
}
