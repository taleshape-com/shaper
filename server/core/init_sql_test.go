// SPDX-License-Identifier: MPL-2.0

package core

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/nrednav/cuid2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func TestInitSQLConfigurationOption(t *testing.T) {
	tempDir := t.TempDir()
	duckdbPath := filepath.Join(tempDir, "test.duckdb")

	dbName := cuid2.Generate()
	sdb, err := sqlx.Open("sqlite", fmt.Sprintf("file:%s?mode=memory&cache=shared", dbName))
	require.NoError(t, err)
	defer sdb.Close()

	ddb, err := sqlx.Open("duckdb", duckdbPath)
	require.NoError(t, err)
	defer ddb.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// initSQL includes setting a configuration option
	initSQL := "SET threads = 2;\n"

	app, err := New(
		"test",
		"node-1",
		"dev",
		sdb,
		ddb,
		duckdbPath,
		"",
		"",
		"",
		false,
		initSQL,
		"_shaper",
		logger,
		"/",
		15*time.Minute,
		24*time.Hour,
		7*24*time.Hour,
		false,
		false,
		true,
		false,
		false,
		false,
		false,
		true,
		"shaper.ingest.",
		"shaper.state.",
		"state-stream",
		0,
		"config-bucket",
		"dash-bucket",
		24*time.Hour,
		"dl-bucket",
		10*time.Minute,
		"tasks-stream",
		"shaper.tasks.",
		"task-consumer",
		"results-stream",
		"shaper.task-results.",
		0,
		"broadcast",
		"",
		"",
		"",
		"",
		"",
		false,
		"",
		"",
		"",
		false,
	)
	require.NoError(t, err)
	require.NotNil(t, app)

	// Verify the option was set
	var threads int64
	err = ddb.Get(&threads, "SELECT current_setting('threads')::BIGINT")
	require.NoError(t, err)
	assert.Equal(t, int64(2), threads)

	// Verify configuration is locked afterwards
	_, err = ddb.Exec("SET threads = 4")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the configuration has been locked")
}

func TestInitSQLConfigurationOptionMemoryMode(t *testing.T) {
	dbName := cuid2.Generate()
	sdb, err := sqlx.Open("sqlite", fmt.Sprintf("file:%s?mode=memory&cache=shared", dbName))
	require.NoError(t, err)
	defer sdb.Close()

	ddb, err := sqlx.Open("duckdb", ":memory:")
	require.NoError(t, err)
	defer ddb.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	initSQL := "SET threads = 2;\n"

	app, err := New(
		"test",
		"node-1",
		"dev",
		sdb,
		ddb,
		":memory:",
		"",
		"",
		"",
		false,
		initSQL,
		"_shaper",
		logger,
		"/",
		15*time.Minute,
		24*time.Hour,
		7*24*time.Hour,
		false,
		false,
		true,
		false,
		false,
		false,
		false,
		true,
		"shaper.ingest.",
		"shaper.state.",
		"state-stream",
		0,
		"config-bucket",
		"dash-bucket",
		24*time.Hour,
		"dl-bucket",
		10*time.Minute,
		"tasks-stream",
		"shaper.tasks.",
		"task-consumer",
		"results-stream",
		"shaper.task-results.",
		0,
		"broadcast",
		"",
		"",
		"",
		"",
		"",
		false,
		"",
		"",
		"",
		false,
	)
	require.NoError(t, err)
	require.NotNil(t, app)

	// In memory mode, GetDuckDB provisions a fresh DB per session and runs initSQL
	db, cleanup, err := app.GetDuckDB(context.Background())
	require.NoError(t, err)
	defer cleanup()

	var threads int64
	err = db.Get(&threads, "SELECT current_setting('threads')::BIGINT")
	require.NoError(t, err)
	assert.Equal(t, int64(2), threads)

	// Verify configuration is locked on the memory DB
	_, err = db.Exec("SET threads = 4")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the configuration has been locked")

	// Verify the base ddb passed to New is also locked
	_, err = ddb.Exec("SET threads = 4")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the configuration has been locked")
}

func TestNewAdminEmailValidation(t *testing.T) {
	dbName := cuid2.Generate()
	sdb, err := sqlx.Open("sqlite", fmt.Sprintf("file:%s?mode=memory&cache=shared", dbName))
	require.NoError(t, err)
	defer sdb.Close()

	ddb, err := sqlx.Open("duckdb", ":memory:")
	require.NoError(t, err)
	defer ddb.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	newApp := func(ssoLoginURL, adminEmail, adminPassword string) (*App, error) {
		return New(
			"test",
			"node-1",
			"dev",
			sdb,
			ddb,
			":memory:",
			"",
			"",
			"",
			false,
			"",
			"_shaper",
			logger,
			"/",
			15*time.Minute,
			24*time.Hour,
			7*24*time.Hour,
			false,
			false,
			true,
			false,
			false,
			false,
			false,
			true,
			"shaper.ingest.",
			"shaper.state.",
			"state-stream",
			0,
			"config-bucket",
			"dash-bucket",
			24*time.Hour,
			"dl-bucket",
			10*time.Minute,
			"tasks-stream",
			"shaper.tasks.",
			"task-consumer",
			"results-stream",
			"shaper.task-results.",
			0,
			"broadcast",
			ssoLoginURL,
			"",
			"",
			adminEmail,
			adminPassword,
			false,
			"",
			"",
			"",
			false,
		)
	}

	t.Run("fails when only adminEmail is set", func(t *testing.T) {
		_, err := newApp("", "admin@example.com", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "both admin-email and admin-password must be set")
	})

	t.Run("fails when only adminPassword is set", func(t *testing.T) {
		_, err := newApp("", "", "secret")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "both admin-email and admin-password must be set")
	})

	t.Run("fails when adminEmail is not a valid email address", func(t *testing.T) {
		for _, invalid := range []string{"admin", "not-an-email@", "@example.com", "Admin <admin@example.com>"} {
			_, err := newApp("", invalid, "secret")
			require.Error(t, err, "expected error for invalid email %q", invalid)
			assert.Contains(t, err.Error(), "admin-email must be a valid email address")
		}
	})

	t.Run("fails when adminEmail and ssoLoginURL are both set", func(t *testing.T) {
		_, err := newApp("https://sso.example.com/login", "admin@example.com", "secret")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot set admin-email and sso-login-url at the same time")
	})

	t.Run("succeeds and sets LoginRequired true when both adminEmail and adminPassword are set", func(t *testing.T) {
		app, err := newApp("", "admin@example.com", "secret")
		require.NoError(t, err)
		require.NotNil(t, app)
		assert.True(t, app.LoginRequired)
		assert.Equal(t, "admin@example.com", app.AdminEmail)
		assert.Equal(t, "secret", app.AdminPassword)
	})
}

func TestNewAPITokenValidation(t *testing.T) {
	validToken := "valid-static-api-token-123456"

	newApp := func(t *testing.T, logBuf *strings.Builder, ssoLoginURL, apiToken, adminEmail, adminPassword string) (*App, error) {
		t.Helper()
		sdb, err := sqlx.Open("sqlite", ":memory:")
		require.NoError(t, err)
		t.Cleanup(func() { _ = sdb.Close() })

		ddb, err := sqlx.Open("duckdb", ":memory:")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ddb.Close() })

		logger := slog.New(slog.NewTextHandler(logBuf, nil))
		return New(
			"test",
			"node-1",
			"dev",
			sdb,
			ddb,
			":memory:",
			"",
			"",
			"",
			false,
			"",
			"_shaper",
			logger,
			"/",
			15*time.Minute,
			24*time.Hour,
			7*24*time.Hour,
			false,
			false,
			true,
			false,
			false,
			false,
			false,
			true,
			"shaper.ingest.",
			"shaper.state.",
			"state-stream",
			0,
			"config-bucket",
			"dash-bucket",
			24*time.Hour,
			"dl-bucket",
			10*time.Minute,
			"tasks-stream",
			"shaper.tasks.",
			"task-consumer",
			"results-stream",
			"shaper.task-results.",
			0,
			"broadcast",
			ssoLoginURL,
			"",
			apiToken,
			adminEmail,
			adminPassword,
			false,
			"",
			"",
			"",
			false,
		)
	}

	t.Run("fails when apiToken is set without sso or admin credentials", func(t *testing.T) {
		var logs strings.Builder
		_, err := newApp(t, &logs, "", validToken, "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "api-token requires either sso-login-url or both admin-email and admin-password")
	})

	t.Run("fails when apiToken is too short", func(t *testing.T) {
		var logs strings.Builder
		_, err := newApp(t, &logs, "https://sso.example.com/login", "short", "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "at least")
	})

	t.Run("fails when apiToken has leading or trailing whitespace", func(t *testing.T) {
		for _, bad := range []string{" " + validToken, validToken + " ", "                "} {
			var logs strings.Builder
			_, err := newApp(t, &logs, "https://sso.example.com/login", bad, "", "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "whitespace")
		}
	})

	t.Run("succeeds with ssoLoginURL without logging auth-disabled warning", func(t *testing.T) {
		var logs strings.Builder
		app, err := newApp(t, &logs, "https://sso.example.com/login", validToken, "", "")
		require.NoError(t, err)
		require.NotNil(t, app)
		assert.True(t, app.LoginRequired)
		assert.Equal(t, validToken, app.APIToken)
		assert.NotContains(t, logs.String(), "Authentication is disabled")
	})

	t.Run("succeeds with admin credentials without logging auth-disabled warning", func(t *testing.T) {
		var logs strings.Builder
		app, err := newApp(t, &logs, "", validToken, "admin@example.com", "secret-password")
		require.NoError(t, err)
		require.NotNil(t, app)
		assert.True(t, app.LoginRequired)
		assert.Equal(t, validToken, app.APIToken)
		assert.NotContains(t, logs.String(), "Authentication is disabled")
	})
}

func TestNewPgSessionVarsPrefixValidation(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	newApp := func(prefix string) (*App, error) {
		ddb, err := sqlx.Open("duckdb", ":memory:")
		require.NoError(t, err)
		t.Cleanup(func() { ddb.Close() })
		return New(
			"test", "node-1", "dev", sdb, ddb, ":memory:",
			"", "", "", false, "", "_shaper", logger, "/",
			15*time.Minute, 24*time.Hour, 7*24*time.Hour,
			false, false, true, false, false, false, false, true,
			"shaper.ingest.", "shaper.state.", "state-stream", 0,
			"config-bucket", "dash-bucket", 24*time.Hour, "dl-bucket", 10*time.Minute,
			"tasks-stream", "shaper.tasks.", "task-consumer",
			"results-stream", "shaper.task-results.", 0, "broadcast",
			"", "", "", "", "", false, prefix, "", "", false,
		)
	}

	app, err := newApp("")
	require.NoError(t, err)
	assert.Equal(t, "shaper", app.PgSessionVarsPrefix)

	app, err = newApp("MyTenant_App")
	require.NoError(t, err)
	assert.Equal(t, "mytenant_app", app.PgSessionVarsPrefix)

	for _, invalid := range []string{"my-app", "bad prefix", "shaper; DROP TABLE x;--", "1invalid"} {
		_, err := newApp(invalid)
		require.Error(t, err, "expected error for invalid prefix %q", invalid)
		assert.Contains(t, err.Error(), "invalid pg-session-vars-prefix")
	}
}

func TestNewAllowedSQLFunctionsParsingAndWarning(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()

	ddb, err := sqlx.Open("duckdb", ":memory:")
	require.NoError(t, err)
	defer ddb.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	app, err := New(
		"test", "node-1", "dev", sdb, ddb, ":memory:",
		"", "", "", false, "", "_shaper", logger, "/",
		15*time.Minute, 24*time.Hour, 7*24*time.Hour,
		false, false, true, false, false, false, false, true,
		"shaper.ingest.", "shaper.state.", "state-stream", 0,
		"config-bucket", "dash-bucket", 24*time.Hour, "dl-bucket", 10*time.Minute,
		"tasks-stream", "shaper.tasks.", "task-consumer",
		"results-stream", "shaper.task-results.", 0, "broadcast",
		"", "", "", "", "", false, "", " Query , , postgres_query ", "", false,
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"query", "postgres_query"}, app.AllowedSQLFunctions)
	assert.True(t, app.IsSQLFunctionAllowed("query"))
	assert.True(t, app.IsSQLFunctionAllowed("POSTGRES_QUERY"))
	assert.False(t, app.IsSQLFunctionAllowed("postgres_execute"))
	assert.Contains(t, logBuf.String(), "DEPRECATED: --allowed-sql-functions")
}

func TestNewBlockedDuckDBFunctionsParsing(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()

	ddb, err := sqlx.Open("duckdb", ":memory:")
	require.NoError(t, err)
	defer ddb.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	app, err := New(
		"test", "node-1", "dev", sdb, ddb, ":memory:",
		"", "", "", false, "", "_shaper", logger, "/",
		15*time.Minute, 24*time.Hour, 7*24*time.Hour,
		false, false, true, false, false, false, false, true,
		"shaper.ingest.", "shaper.state.", "state-stream", 0,
		"config-bucket", "dash-bucket", 24*time.Hour, "dl-bucket", 10*time.Minute,
		"tasks-stream", "shaper.tasks.", "task-consumer",
		"results-stream", "shaper.task-results.", 0, "broadcast",
		"", "", "", "", "", false, "", "", " Query_Table , read_text ", false,
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"query_table", "read_text"}, app.BlockedDuckDBFunctions)
	assert.Contains(t, logBuf.String(), "Blocked DuckDB functions configured")

	ddb2, err := sqlx.Open("duckdb", ":memory:")
	require.NoError(t, err)
	defer ddb2.Close()

	_, err = New(
		"test", "node-1", "dev", sdb, ddb2, ":memory:",
		"", "", "", false, "", "_shaper", logger, "/",
		15*time.Minute, 24*time.Hour, 7*24*time.Hour,
		false, false, true, false, false, false, false, true,
		"shaper.ingest.", "shaper.state.", "state-stream", 0,
		"config-bucket", "dash-bucket", 24*time.Hour, "dl-bucket", 10*time.Minute,
		"tasks-stream", "shaper.tasks.", "task-consumer",
		"results-stream", "shaper.task-results.", 0, "broadcast",
		"", "", "", "", "", false, "", "", "bad-func!", false,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --blocked-duckdb-functions")
}
func TestNewNoCustomSQLImpliesNoEdit(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()

	ddb, err := sqlx.Open("duckdb", ":memory:")
	require.NoError(t, err)
	defer ddb.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	app, err := New(
		"test", "node-1", "dev", sdb, ddb, ":memory:",
		"", "", "", false, "", "_shaper", logger, "/",
		15*time.Minute, 24*time.Hour, 7*24*time.Hour,
		false, false, true, false, true, false, false, true,
		"shaper.ingest.", "shaper.state.", "state-stream", 0,
		"config-bucket", "dash-bucket", 24*time.Hour, "dl-bucket", 10*time.Minute,
		"tasks-stream", "shaper.tasks.", "task-consumer",
		"results-stream", "shaper.task-results.", 0, "broadcast",
		"", "", "", "", "", false, "", "", "", false,
	)
	require.NoError(t, err)
	assert.True(t, app.NoCustomSQL)
	assert.True(t, app.NoEdit)
	assert.Contains(t, logBuf.String(), "Running custom SQL disabled")
}
