// SPDX-License-Identifier: MPL-2.0

package core

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"sync"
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
	_ "github.com/jackc/pgx/v5/stdlib"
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
	db, err := sql.Open("pgx", connStr)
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

		// Table with array-based RLS policy to verify PG text[] literal quoting
		`CREATE TABLE tenant_regions (id SERIAL PRIMARY KEY, region TEXT NOT NULL, data TEXT NOT NULL)`,
		`INSERT INTO tenant_regions (region, data) VALUES ('us-east', 'r1'), ('eu-west', 'r2'), ('admin', 'secret')`,
		`ALTER TABLE tenant_regions ENABLE ROW LEVEL SECURITY`,
		`CREATE POLICY region_isolation ON tenant_regions USING (region = ANY(current_setting('shaper.regions')::text[]))`,
		`GRANT SELECT ON tenant_regions TO shaper_reader`,
		`ALTER TABLE tenant_regions FORCE ROW LEVEL SECURITY`,

		// Table with RLS policy using PostgreSQL reserved keyword variable name ("user")
		`CREATE TABLE user_docs (id SERIAL PRIMARY KEY, owner TEXT NOT NULL, title TEXT NOT NULL)`,
		`INSERT INTO user_docs (owner, title) VALUES ('alice', 'alice-doc'), ('bob', 'bob-doc')`,
		`ALTER TABLE user_docs ENABLE ROW LEVEL SECURITY`,
		`CREATE POLICY user_isolation ON user_docs USING (owner = current_setting('shaper.user'))`,
		`GRANT SELECT ON user_docs TO shaper_reader`,
		`ALTER TABLE user_docs FORCE ROW LEVEL SECURITY`,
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

func newTestAppWithPgAttach(t *testing.T, pgConnStr string, attachOptions string, opts ...func(*App)) *App {
	t.Helper()
	return newTestAppWithPgInitSQL(t, pgConnStr, attachOptions, "", opts...)
}

func newTestAppWithPgInitSQL(t *testing.T, pgConnStr string, attachOptions string, extraInitSQL string, opts ...func(*App)) *App {
	t.Helper()

	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { sdb.Close() })

	require.NoError(t, InitSQLite(sdb))

	duckdbPath := t.TempDir() + "/test.duckdb"
	ddb, err := sqlx.Open("duckdb", duckdbPath)
	require.NoError(t, err)
	// Match production: never reuse DuckDB connections across requests.
	ddb.SetMaxIdleConns(0)
	t.Cleanup(func() { ddb.Close() })

	initSQL := fmt.Sprintf("INSTALL postgres; LOAD postgres; ATTACH '%s' AS pgdb (%s); %s", pgConnStr, attachOptions, extraInitSQL)
	_, err = ddb.Exec(initSQL)
	require.NoError(t, err)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := &App{
		Sqlite:              sdb,
		DuckDB:              ddb,
		DuckDBDSN:           duckdbPath,
		Logger:              logger,
		PgSessionVarsPrefix: DefaultPgSessionVarsPrefix,
	}
	for _, opt := range opts {
		opt(app)
	}

	// Match production initialization order: disable pg_use_ctid_scan before
	// locking DuckDB configuration.
	if !app.NoPgSessionVars {
		require.NoError(t, disablePgCtidScanIfAvailable(context.Background(), ddb))
	}
	_, err = ddb.Exec("SET lock_configuration = true")
	require.NoError(t, err)

	return app
}

func newTestAppWithPg(t *testing.T, pgConnStr string, opts ...func(*App)) *App {
	t.Helper()
	return newTestAppWithPgAttach(t, pgConnStr, "TYPE POSTGRES", opts...)
}

func TestPgSessionVarsIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	connStr, pgCleanup := setupPostgresContainer(t)
	defer pgCleanup()

	setupRLSSchema(t, connStr)
	readerConn := readerConnStr(connStr)

	t.Run("tenant isolation and no variable leakage on shared App", func(t *testing.T) {
		app := newTestAppWithPg(t, readerConn)
		ctx := context.Background()
		dashSQL := "SELECT tenant_id, data FROM pgdb.public.tenants ORDER BY data;"

		// Request 1: tenant-a
		resultA, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "rls-a", Content: dashSQL,
		}, url.Values{}, map[string]any{"tenant_id": "tenant-a"})
		require.NoError(t, err)
		require.Len(t, resultA.Sections, 1)
		rowsA := resultA.Sections[0].Queries[0].Rows
		assert.Len(t, rowsA, 2)
		for _, row := range rowsA {
			assert.Equal(t, "tenant-a", row[0])
		}

		// Request 2 on SAME App: tenant-b
		resultB, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "rls-b", Content: dashSQL,
		}, url.Values{}, map[string]any{"tenant_id": "tenant-b"})
		require.NoError(t, err)
		require.Len(t, resultB.Sections, 1)
		rowsB := resultB.Sections[0].Queries[0].Rows
		assert.Len(t, rowsB, 1)
		assert.Equal(t, "tenant-b", rowsB[0][0])

		// Request 3 on SAME App: no variables -> must NOT inherit tenant-b.
		// Note: In PostgreSQL, once a custom placeholder GUC (shaper.tenant_id)
		// has been set via SET LOCAL on a backend connection and rolled back,
		// PostgreSQL resets its value to '' (empty string) rather than removing
		// the placeholder, so current_setting('shaper.tenant_id') either errors
		// (fresh connection) or returns '' (0 matching rows, never tenant-b).
		resultNone, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "rls-none", Content: dashSQL,
		}, url.Values{}, map[string]any{})
		if err == nil {
			require.Len(t, resultNone.Sections, 1)
			assert.Empty(t, resultNone.Sections[0].Queries[0].Rows, "expected 0 rows when no tenant_id variable is passed, got leaked rows: %v", resultNone.Sections[0].Queries[0].Rows)
		}
	})

	t.Run("concurrent requests on shared App stay isolated", func(t *testing.T) {
		app := newTestAppWithPg(t, readerConn)
		ctx := context.Background()
		dashSQL := "SELECT tenant_id, data FROM pgdb.public.tenants ORDER BY data;"

		type testCase struct {
			tenant   string
			expected int
		}
		cases := []testCase{
			{"tenant-a", 2},
			{"tenant-b", 1},
			{"tenant-c", 1},
		}

		var wg sync.WaitGroup
		for i := 0; i < 12; i++ {
			tc := cases[i%len(cases)]
			wg.Add(1)
			go func(idx int, tc testCase) {
				defer wg.Done()
				res, err := QueryDashboard(app, ctx, DashboardQuery{
					ID: fmt.Sprintf("conc-%d", idx), Content: dashSQL,
				}, url.Values{}, map[string]any{"tenant_id": tc.tenant})
				if !assert.NoError(t, err) {
					return
				}
				if !assert.Len(t, res.Sections, 1) {
					return
				}
				rows := res.Sections[0].Queries[0].Rows
				assert.Len(t, rows, tc.expected)
				for _, row := range rows {
					assert.Equal(t, tc.tenant, row[0])
				}
			}(i, tc)
		}
		wg.Wait()
	})

	t.Run("query error cleans up transaction without leaking to next request", func(t *testing.T) {
		app := newTestAppWithPg(t, readerConn)
		ctx := context.Background()

		_, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "err-q", Content: "SELECT * FROM pgdb.public.nonexistent_table;",
		}, url.Values{}, map[string]any{"tenant_id": "tenant-a"})
		assert.Error(t, err)

		res, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "after-err", Content: "SELECT tenant_id, data FROM pgdb.public.tenants ORDER BY data;",
		}, url.Values{}, map[string]any{"tenant_id": "tenant-c"})
		require.NoError(t, err)
		require.Len(t, res.Sections, 1)
		assert.Len(t, res.Sections[0].Queries[0].Rows, 1)
		assert.Equal(t, "tenant-c", res.Sections[0].Queries[0].Rows[0][0])
	})

	t.Run("transaction control statements are rejected when PG session vars are active", func(t *testing.T) {
		app := newTestAppWithPg(t, readerConn)
		ctx := context.Background()

		for _, txStmt := range []string{"COMMIT;", "ROLLBACK;", "BEGIN;", "ABORT;", "EXPLAIN ANALYZE COMMIT;", "EXPLAIN ANALYZE ROLLBACK;"} {
			_, err := QueryDashboard(app, ctx, DashboardQuery{
				ID:      "tx-block",
				Content: txStmt + " SELECT tenant_id FROM pgdb.public.tenants;",
			}, url.Values{}, map[string]any{"tenant_id": "tenant-a"})
			require.Error(t, err, "expected %s to be rejected", txStmt)
			assert.Contains(t, err.Error(), "Disallowed SQL statement")
		}
	})

	t.Run("reserved keyword variable names work with RLS", func(t *testing.T) {
		app := newTestAppWithPg(t, readerConn)
		ctx := context.Background()
		dashSQL := "SELECT owner, title FROM pgdb.public.user_docs ORDER BY title;"

		res, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "reserved-kw", Content: dashSQL,
		}, url.Values{}, map[string]any{"user": "alice", "group": "eng", "order": "asc"})
		require.NoError(t, err)
		require.Len(t, res.Sections, 1)
		rows := res.Sections[0].Queries[0].Rows
		require.Len(t, rows, 1)
		assert.Equal(t, "alice", rows[0][0])
		assert.Equal(t, "alice-doc", rows[0][1])
	})

	t.Run("READ_ONLY attached PostgreSQL database enforces RLS session variables", func(t *testing.T) {
		app := newTestAppWithPgAttach(t, readerConn, "TYPE POSTGRES, READ_ONLY")
		ctx := context.Background()
		dashSQL := "SELECT tenant_id, data FROM pgdb.public.tenants ORDER BY data;"

		resA, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "ro-a", Content: dashSQL,
		}, url.Values{}, map[string]any{"tenant_id": "tenant-a"})
		require.NoError(t, err)
		require.Len(t, resA.Sections, 1)
		rowsA := resA.Sections[0].Queries[0].Rows
		require.Len(t, rowsA, 2)
		for _, row := range rowsA {
			assert.Equal(t, "tenant-a", row[0])
		}

		resB, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "ro-b", Content: dashSQL,
		}, url.Values{}, map[string]any{"tenant_id": "tenant-b"})
		require.NoError(t, err)
		require.Len(t, resB.Sections, 1)
		rowsB := resB.Sections[0].Queries[0].Rows
		require.Len(t, rowsB, 1)
		assert.Equal(t, "tenant-b", rowsB[0][0])
	})

	t.Run("works with enable_external_access disabled in init-sql", func(t *testing.T) {
		app := newTestAppWithPgInitSQL(t, readerConn, "TYPE POSTGRES", "SET enable_external_access = false;")
		ctx := context.Background()

		var externalAccess, ctidScan string
		require.NoError(t, app.DuckDB.QueryRowContext(ctx,
			"SELECT value FROM duckdb_settings() WHERE name = 'enable_external_access'").Scan(&externalAccess))
		require.Equal(t, "false", externalAccess)
		require.NoError(t, app.DuckDB.QueryRowContext(ctx,
			"SELECT value FROM duckdb_settings() WHERE name = 'pg_use_ctid_scan'").Scan(&ctidScan))
		assert.Equal(t, "false", ctidScan)

		conn, err := app.DuckDB.Connx(ctx)
		require.NoError(t, err)
		defer conn.Close()
		_, err = conn.ExecContext(ctx, "BEGIN READ ONLY;")
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, "SELECT * FROM postgres_query('pgdb', 'SELECT set_config(''shaper.tenant_id'', ''tenant-b'', true)')")
		require.NoError(t, err)
		var count int
		require.NoError(t, conn.QueryRowContext(ctx, "SELECT count(*) FROM pgdb.public.tenants").Scan(&count))
		assert.Equal(t, 1, count)
		_, err = conn.ExecContext(ctx, "ROLLBACK;")
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, "BEGIN;")
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, "COMMIT;")
		require.NoError(t, err)

		dashSQL := "SELECT tenant_id, data FROM pgdb.public.tenants ORDER BY data;"
		res, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "noext-a", Content: dashSQL,
		}, url.Values{}, map[string]any{"tenant_id": "tenant-a"})
		require.NoError(t, err)
		require.Len(t, res.Sections, 1)
		rows := res.Sections[0].Queries[0].Rows
		require.Len(t, rows, 2)
		for _, row := range rows {
			assert.Equal(t, "tenant-a", row[0])
		}
	})

	t.Run("array variables prevent comma injection into PG text[] RLS", func(t *testing.T) {
		app := newTestAppWithPg(t, readerConn)
		ctx := context.Background()
		dashSQL := "SELECT region, data FROM pgdb.public.tenant_regions ORDER BY region;"

		// Attempt comma injection to gain access to 'admin'
		res, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "arr-inj", Content: dashSQL,
		}, url.Values{}, map[string]any{
			"regions": []any{"us-east,admin", "eu-west"},
		})
		require.NoError(t, err)
		require.Len(t, res.Sections, 1)
		rows := res.Sections[0].Queries[0].Rows
		// Only 'eu-west' matches; 'us-east,admin' is treated as one literal element, NOT 'us-east' + 'admin'.
		require.Len(t, rows, 1)
		assert.Equal(t, "eu-west", rows[0][0])
	})

	t.Run("SQL injection payload in variable value is safely escaped", func(t *testing.T) {
		app := newTestAppWithPg(t, readerConn)
		ctx := context.Background()
		dashSQL := "SELECT tenant_id, data FROM pgdb.public.tenants ORDER BY data;"

		res, err := QueryDashboard(app, ctx, DashboardQuery{
			ID: "sqli-var", Content: dashSQL,
		}, url.Values{}, map[string]any{
			"tenant_id": `\'; SET LOCAL shaper.tenant_id = 'tenant-b'; --`,
		})
		require.NoError(t, err)
		require.Len(t, res.Sections, 1)
		assert.Empty(t, res.Sections[0].Queries[0].Rows)
	})

	t.Run("CSV download enforces RLS session variables", func(t *testing.T) {
		app := newTestAppWithPg(t, readerConn)
		ctx := context.Background()
		dashSQL := "SELECT tenant_id, data FROM pgdb.public.tenants ORDER BY data;"
		_, err := app.Sqlite.Exec(`INSERT INTO apps (id, name, content, type, created_at, updated_at) VALUES ('dl-rls', 'DL RLS', ?, 'dashboard', datetime('now'), datetime('now'))`, dashSQL)
		require.NoError(t, err)

		var buf bytes.Buffer
		err = StreamQueryCSV(app, ctx, "dl-rls", url.Values{}, 0, map[string]any{"tenant_id": "tenant-b"}, &buf)
		require.NoError(t, err)
		assert.Contains(t, buf.String(), "tenant-b,data-b1")
		assert.NotContains(t, buf.String(), "tenant-a")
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
		db, err := sql.Open("pgx", connStr)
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
