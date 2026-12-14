// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	_ "modernc.org/sqlite"

	_ "github.com/duckdb/duckdb-go/v2"
	_ "github.com/lib/pq"
)

func setupPostgresContainer(t *testing.T) (connStr string, cleanup func()) {
	t.Helper()
	ctx := context.Background()

	pgContainer, err := tcpostgres.Run(ctx,
		"postgres:16-alpine",
		tcpostgres.WithDatabase("testdb"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30*time.Second)),
	)
	require.NoError(t, err)

	connStr, err = pgContainer.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)

	return connStr, func() {
		require.NoError(t, testcontainers.TerminateContainer(pgContainer))
	}
}

func setupRLSSchema(t *testing.T, connStr string) {
	t.Helper()
	db, err := sql.Open("postgres", connStr)
	require.NoError(t, err)
	defer db.Close()

	stmts := []string{
		`CREATE ROLE shaper_reader LOGIN PASSWORD 'shaper_pass'`,
		`CREATE TABLE tenants (id SERIAL PRIMARY KEY, tenant_id TEXT NOT NULL, data TEXT NOT NULL)`,
		`INSERT INTO tenants (tenant_id, data) VALUES ('tenant-a', 'data-a1'), ('tenant-a', 'data-a2'), ('tenant-b', 'data-b1'), ('tenant-c', 'data-c1')`,
		`ALTER TABLE tenants ENABLE ROW LEVEL SECURITY`,
		`CREATE POLICY tenant_isolation ON tenants USING (tenant_id = current_setting('shaper.tenant_id'))`,
		`GRANT SELECT ON tenants TO shaper_reader`,
		`ALTER TABLE tenants FORCE ROW LEVEL SECURITY`,
	}
	for _, stmt := range stmts {
		_, err := db.Exec(stmt)
		require.NoError(t, err, "failed: %s", stmt)
	}
}

func readerConnStr(adminConnStr string) string {
	u, err := url.Parse(adminConnStr)
	if err != nil {
		panic(err)
	}
	u.User = url.UserPassword("shaper_reader", "shaper_pass")
	return u.String()
}

func newTestAppWithPg(t *testing.T, pgConnStr string, opts ...func(*App)) *App {
	t.Helper()

	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { sdb.Close() })

	require.NoError(t, InitSQLite(sdb))

	duckdbPath := t.TempDir() + "/test.duckdb"
	ddb, err := sqlx.Open("duckdb", duckdbPath)
	require.NoError(t, err)
	t.Cleanup(func() { ddb.Close() })

	initSQL := fmt.Sprintf("INSTALL postgres; LOAD postgres; ATTACH '%s' AS pgdb (TYPE POSTGRES);", pgConnStr)
	_, err = ddb.Exec(initSQL)
	require.NoError(t, err)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := &App{
		Sqlite:              sdb,
		DuckDB:              ddb,
		DuckDBDSN:           duckdbPath,
		Logger:              logger,
		PgSessionVarsPrefix: "shaper",
	}
	for _, opt := range opts {
		opt(app)
	}
	return app
}

func TestPgSessionVarsIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	connStr, pgCleanup := setupPostgresContainer(t)
	defer pgCleanup()

	setupRLSSchema(t, connStr)
	readerConn := readerConnStr(connStr)

	t.Run("tenant A sees only its data", func(t *testing.T) {
		app := newTestAppWithPg(t, readerConn)
		ctx := context.Background()
		dashSQL := "SELECT tenant_id, data FROM pgdb.public.tenants ORDER BY data;"
		result, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "rls-a", Content: dashSQL,
		}, url.Values{}, map[string]any{"tenant_id": "tenant-a"})
		require.NoError(t, err)
		require.Len(t, result.Sections, 1)
		rows := result.Sections[0].Queries[0].Rows
		assert.Len(t, rows, 2)
		for _, row := range rows {
			assert.Equal(t, "tenant-a", row[0])
		}
	})

	t.Run("tenant B sees only its data", func(t *testing.T) {
		app := newTestAppWithPg(t, readerConn)
		ctx := context.Background()
		dashSQL := "SELECT tenant_id, data FROM pgdb.public.tenants ORDER BY data;"
		result, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "rls-b", Content: dashSQL,
		}, url.Values{}, map[string]any{"tenant_id": "tenant-b"})
		require.NoError(t, err)
		require.Len(t, result.Sections, 1)
		rows := result.Sections[0].Queries[0].Rows
		assert.Len(t, rows, 1)
		assert.Equal(t, "tenant-b", rows[0][0])
	})

	t.Run("no variable leakage between requests", func(t *testing.T) {
		ctx := context.Background()
		dashSQL := "SELECT tenant_id, data FROM pgdb.public.tenants ORDER BY data;"

		app1 := newTestAppWithPg(t, readerConn)
		result1, err := QueryDashboard(app1, ctx, DashboardQuery{
			ID: "leak-1", Content: dashSQL,
		}, url.Values{}, map[string]any{"tenant_id": "tenant-a"})
		require.NoError(t, err)
		require.Len(t, result1.Sections, 1)
		assert.Len(t, result1.Sections[0].Queries[0].Rows, 2)

		app2 := newTestAppWithPg(t, readerConn)
		result2, err := QueryDashboard(app2, ctx, DashboardQuery{
			ID: "leak-2", Content: dashSQL,
		}, url.Values{}, map[string]any{"tenant_id": "tenant-c"})
		require.NoError(t, err)
		require.Len(t, result2.Sections, 1)
		assert.Len(t, result2.Sections[0].Queries[0].Rows, 1)
		assert.Equal(t, "tenant-c", result2.Sections[0].Queries[0].Rows[0][0])
	})

	t.Run("disabled with NoPgSessionVars", func(t *testing.T) {
		app := newTestAppWithPg(t, readerConn, func(a *App) {
			a.NoPgSessionVars = true
		})
		ctx := context.Background()
		dashSQL := "SELECT * FROM pgdb.public.tenants ORDER BY data;"

		// Without session vars, the RLS policy will fail because current_setting
		// returns an error when the variable is not set (no default).
		_, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "disabled", Content: dashSQL,
		}, url.Values{}, map[string]any{"tenant_id": "tenant-a"})
		assert.Error(t, err)
	})

	t.Run("custom prefix", func(t *testing.T) {
		// Set up a separate policy using a custom prefix
		db, err := sql.Open("postgres", connStr)
		require.NoError(t, err)
		defer db.Close()

		stmts := []string{
			`CREATE TABLE custom_tenants (id SERIAL PRIMARY KEY, tenant_id TEXT NOT NULL, data TEXT NOT NULL)`,
			`INSERT INTO custom_tenants (tenant_id, data) VALUES ('t1', 'custom-1'), ('t2', 'custom-2')`,
			`ALTER TABLE custom_tenants ENABLE ROW LEVEL SECURITY`,
			`CREATE POLICY custom_isolation ON custom_tenants USING (tenant_id = current_setting('myapp.tenant_id'))`,
			`GRANT SELECT ON custom_tenants TO shaper_reader`,
			`ALTER TABLE custom_tenants FORCE ROW LEVEL SECURITY`,
		}
		for _, stmt := range stmts {
			_, err := db.Exec(stmt)
			require.NoError(t, err, "failed: %s", stmt)
		}

		app := newTestAppWithPg(t, readerConn, func(a *App) {
			a.PgSessionVarsPrefix = "myapp"
		})
		ctx := context.Background()
		dashSQL := "SELECT tenant_id, data FROM pgdb.public.custom_tenants ORDER BY data;"
		result, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "custom-prefix", Content: dashSQL,
		}, url.Values{}, map[string]any{"tenant_id": "t1"})
		require.NoError(t, err)
		require.Len(t, result.Sections, 1)
		assert.Len(t, result.Sections[0].Queries[0].Rows, 1)
		assert.Equal(t, "t1", result.Sections[0].Queries[0].Rows[0][0])
	})
}
