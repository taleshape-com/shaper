// SPDX-License-Identifier: MPL-2.0

package core

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/url"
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

func TestContainsLegacyTypeTagSyntax(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want bool
	}{
		{name: "empty", sql: "", want: false},
		{name: "whitespace only", sql: "   \n\t ", want: false},
		{name: "new column tag syntax", sql: `SELECT x AS "#xaxis", y AS "#barchart.stacked.percent:Revenue" FROM t`, want: false},
		{name: "new boxplot struct syntax", sql: `SELECT {'min': 1, 'q1': 2, 'median': 3, 'q3': 4, 'max': 5} AS "#boxplot"`, want: false},
		{name: "new task schedule syntax", sql: `SELECT INTERVAL '1h' AS "#schedule";`, want: false},
		{name: "standard duckdb casts", sql: `SELECT x::INTEGER, y::VARCHAR, CAST(z AS DOUBLE) FROM t`, want: false},
		{name: "legacy colon cast", sql: `SELECT 'Title'::SECTION`, want: true},
		{name: "legacy colon cast with space and lowercase", sql: `SELECT y:: barchart FROM t`, want: true},
		{name: "legacy multi-word type", sql: `SELECT y::BARCHART_STACKED_PERCENT FROM t`, want: true},
		{name: "legacy schema-qualified colon cast", sql: `SELECT 'Hi'::main.SECTION`, want: true},
		{name: "legacy catalog-qualified colon cast", sql: `SELECT x::memory.main.BARCHART FROM t`, want: true},
		{name: "legacy double-quoted colon cast", sql: `SELECT 'Hi'::"SECTION"`, want: true},
		{name: "legacy array colon cast", sql: `SELECT [1]::LABEL[]`, want: true},
		{name: "legacy schedule cast", sql: `SELECT INTERVAL '1h'::SCHEDULE;`, want: true},
		{name: "legacy schedule_all cast", sql: `SELECT 'init'::SCHEDULE_ALL;`, want: true},
		{name: "legacy CAST syntax", sql: `SELECT CAST(x AS LABEL) FROM t`, want: true},
		{name: "legacy schema-qualified CAST", sql: `SELECT CAST(x AS main.LABEL) FROM t`, want: true},
		{name: "legacy double-quoted CAST", sql: `SELECT CAST(x AS "LABEL") FROM t`, want: true},
		{name: "legacy array CAST", sql: `SELECT CAST(x AS LABEL[]) FROM t`, want: true},
		{name: "legacy TRY_CAST with nested parens", sql: `SELECT TRY_CAST(COALESCE(x, '2026-01-01') AS DATEPICKER_FROM) FROM t`, want: true},
		{name: "legacy BOXPLOT macro call", sql: `SELECT cat::XAXIS, BOXPLOT(val) FROM t GROUP BY cat`, want: true},
		{name: "legacy lowercase boxplot call", sql: `SELECT boxplot(val, {'id': id}) FROM t`, want: true},
		{name: "dollar inside identifier does not swallow rest", sql: `SELECT foo$a$bar, x::BARCHART FROM t`, want: true},
		{name: "double dollar inside identifier does not swallow rest", sql: `SELECT a$$, x::BARCHART FROM t`, want: true},
		{name: "positional dollar param does not swallow rest", sql: `SELECT $1$, x::BARCHART FROM t`, want: true},
		{name: "digit dollar in identifier does not swallow rest", sql: `SELECT col$1$2, x::BARCHART FROM t`, want: true},
		{name: "ignored in line comment", sql: "-- SELECT x::BARCHART, BOXPLOT(val)\nSELECT x AS \"#barchart\" FROM t", want: false},
		{name: "ignored in block comment", sql: "/* SELECT CAST(x AS LABEL), x::SECTION */\nSELECT x AS \"#label\" FROM t", want: false},
		{name: "ignored in single-quoted string", sql: `SELECT 'use x::BARCHART or CAST(x AS LABEL) or BOXPLOT(x)' AS "#label"`, want: false},
		{name: "ignored in escape string", sql: `SELECT E'escaped \' x::BARCHART' AS "#label"`, want: false},
		{name: "ignored in double-quoted alias", sql: `SELECT x AS "foo::BARCHART" FROM t`, want: false},
		{name: "ignored in dollar-quoted string", sql: `SELECT $$ x::BARCHART BOXPLOT(v) $$ AS "#text.small"`, want: false},
		{name: "non-legacy CAST followed by unrelated AS LABEL", sql: `SELECT CAST(a AS VARCHAR), (SELECT 1 AS LABEL) FROM t`, want: false},
		{name: "non-legacy CAST wrapping subquery with AS LABEL", sql: `SELECT CAST((SELECT 1 AS LABEL) AS VARCHAR) FROM t`, want: false},
		{name: "column named boxplot without call parens", sql: `SELECT boxplot AS "#barchart" FROM t`, want: false},
		{name: "CREATE TABLE boxplot is not macro call", sql: `CREATE TABLE boxplot (a INT, b DOUBLE);`, want: false},
		{name: "CREATE TEMP TABLE IF NOT EXISTS boxplot is not macro call", sql: `CREATE TEMP TABLE IF NOT EXISTS boxplot (a INT);`, want: false},
		{name: "INSERT INTO boxplot is not macro call", sql: `INSERT INTO boxplot (a, b) VALUES (1, 2);`, want: false},
		{name: "CTE named boxplot is not macro call", sql: `WITH boxplot (min, q1, q2, q3, max) AS (SELECT 1, 2, 3, 4, 5) SELECT * FROM boxplot`, want: false},
		{name: "table alias boxplot is not macro call", sql: `SELECT * FROM (VALUES (1)) AS boxplot(x)`, want: false},
		{name: "external schema boxplot call is not legacy macro", sql: `SELECT other_schema.boxplot(x) FROM t`, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ContainsLegacyTypeTagSyntax(tc.sql))
		})
	}
}

func TestContainsLegacyTypeTagSyntaxLinearTimeOnAdversarialCast(t *testing.T) {
	unclosed := strings.Repeat("CAST(", 50000)
	start := time.Now()
	assert.False(t, ContainsLegacyTypeTagSyntax(unclosed))
	assert.Less(t, time.Since(start), time.Second, "unclosed nested CAST scanning must be linear")

	balanced := strings.Repeat("CAST(", 20000) + "1" + strings.Repeat(" AS INT)", 20000)
	start = time.Now()
	assert.False(t, ContainsLegacyTypeTagSyntax(balanced))
	assert.Less(t, time.Since(start), time.Second, "balanced nested CAST scanning must be linear")
}

func TestInitSQLUsesLegacySyntaxDetection(t *testing.T) {
	openPair := func(t *testing.T) (*sqlx.DB, *sqlx.DB, string) {
		t.Helper()
		duckdbPath := filepath.Join(t.TempDir(), "test.duckdb")
		sdb, err := sqlx.Open("sqlite", fmt.Sprintf("file:%s?mode=memory&cache=shared", cuid2.Generate()))
		require.NoError(t, err)
		t.Cleanup(func() { _ = sdb.Close() })

		ddb, err := sqlx.Open("duckdb", duckdbPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = ddb.Close() })
		return sdb, ddb, duckdbPath
	}

	newTestApp := func(t *testing.T, sdb, ddb *sqlx.DB, duckdbDSN, initSQL string, noTypeTagSyntax bool, logBuf *bytes.Buffer) *App {
		t.Helper()
		logger := slog.New(slog.NewTextHandler(logBuf, nil))
		app, err := New(
			"test", "node-1", "dev",
			sdb, ddb, duckdbDSN,
			"", "", "", false,
			initSQL, "_shaper", logger, "/",
			15*time.Minute, 24*time.Hour, 7*24*time.Hour,
			false, false, false, false, false, false, false, true,
			"shaper.ingest.", "shaper.state.", "state-stream", 0,
			"config-bucket", "dash-bucket", 24*time.Hour, "dl-bucket", 10*time.Minute,
			"tasks-stream", "shaper.tasks.", "task-consumer",
			"results-stream", "shaper.task-results.", 0, "broadcast",
			"", "", "", "", "",
			false, "", "", "",
			noTypeTagSyntax,
		)
		require.NoError(t, err)
		return app
	}

	t.Run("detects legacy syntax in init-sql and logs warning", func(t *testing.T) {
		sdb, ddb, duckdbPath := openPair(t)
		var logBuf bytes.Buffer
		app := newTestApp(t, sdb, ddb, duckdbPath, "CREATE VIEW legacy_v AS SELECT 1::BARCHART AS v;", false, &logBuf)
		assert.True(t, app.InitSQLUsesLegacySyntax)
		assert.Contains(t, logBuf.String(), "Deprecated SQL type-tag syntax")
	})

	t.Run("does not flag clean init-sql", func(t *testing.T) {
		sdb, ddb, duckdbPath := openPair(t)
		var logBuf bytes.Buffer
		app := newTestApp(t, sdb, ddb, duckdbPath, `CREATE VIEW clean_v AS SELECT 1 AS "#barchart";`, false, &logBuf)
		assert.False(t, app.InitSQLUsesLegacySyntax)
		assert.NotContains(t, logBuf.String(), "Deprecated SQL type-tag syntax")
	})

	t.Run("suppressed when noTypeTagSyntax is enabled even with legacy SQL text", func(t *testing.T) {
		sdb, err := sqlx.Open("sqlite", fmt.Sprintf("file:%s?mode=memory&cache=shared", cuid2.Generate()))
		require.NoError(t, err)
		t.Cleanup(func() { _ = sdb.Close() })

		ddb, err := sqlx.Open("duckdb", ":memory:")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ddb.Close() })

		var logBuf bytes.Buffer
		app := newTestApp(t, sdb, ddb, ":memory:", "CREATE VIEW legacy_v AS SELECT 1::BARCHART AS v;", true, &logBuf)
		assert.False(t, app.InitSQLUsesLegacySyntax)
		assert.NotContains(t, logBuf.String(), "Deprecated SQL type-tag syntax")
	})
}

func TestListAppsDeprecatedSyntax(t *testing.T) {
	app := setupListAppsTestApp(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// Update seeded dashboards: root is legacy, folderA is new syntax, folderB is legacy
	_, err := app.Sqlite.Exec(`UPDATE apps SET content = 'SELECT ''Hi''::SECTION;' WHERE id = 'dash-root'`)
	require.NoError(t, err)
	_, err = app.Sqlite.Exec(`UPDATE apps SET content = 'SELECT ''Hi'' AS "#section";' WHERE id = 'dash-a'`)
	require.NoError(t, err)
	_, err = app.Sqlite.Exec(`UPDATE apps SET content = 'SELECT BOXPLOT(v) FROM (VALUES (1),(2)) t(v);' WHERE id = 'dash-b'`)
	require.NoError(t, err)

	// Add a legacy task in folderA and a migrated task at root
	_, err = app.Sqlite.Exec(`INSERT INTO apps (id, folder_id, name, content, created_at, updated_at, type) VALUES
		('task-legacy', 'folderA', 'Legacy Task', 'SELECT INTERVAL ''1h''::SCHEDULE; SELECT 1;', ?, ?, 'task'),
		('task-clean', NULL, 'Clean Task', 'SELECT INTERVAL ''1h'' AS "#schedule"; SELECT 1;', ?, ?, 'task')`,
		now, now, now, now)
	require.NoError(t, err)

	app.InitSQLUsesLegacySyntax = true

	// By default (IncludeDeprecatedSummary: false), DeprecatedSyntax is omitted while per-row LegacySyntax is populated
	defaultResp, err := ListApps(app, ctx, ListAppsOptions{Path: "/", Sort: "name", Order: "asc"})
	require.NoError(t, err)
	assert.Nil(t, defaultResp.DeprecatedSyntax)

	byID := make(map[string]bool)
	for _, a := range defaultResp.Apps {
		byID[a.ID] = a.LegacySyntax
	}
	assert.True(t, byID["dash-root"])
	assert.False(t, byID["task-clean"])

	// With IncludeDeprecatedSummary: true, non-recursive listing at "/" returns full cross-folder summary
	resp, err := ListApps(app, ctx, ListAppsOptions{Path: "/", Sort: "name", Order: "asc", IncludeDeprecatedSummary: true})
	require.NoError(t, err)
	require.NotNil(t, resp.DeprecatedSyntax)
	assert.Equal(t, 2, resp.DeprecatedSyntax.Dashboards)
	assert.Equal(t, 1, resp.DeprecatedSyntax.Tasks)
	assert.True(t, resp.DeprecatedSyntax.InitSQL)

	// Subfolder listing with pagination still returns full instance-wide summary when requested
	subResp, err := ListApps(app, ctx, ListAppsOptions{Path: "/FolderA/", Limit: 1, Offset: 0, IncludeDeprecatedSummary: true})
	require.NoError(t, err)
	require.NotNil(t, subResp.DeprecatedSyntax)
	assert.Equal(t, 2, subResp.DeprecatedSyntax.Dashboards)
	assert.Equal(t, 1, subResp.DeprecatedSyntax.Tasks)
	assert.True(t, subResp.DeprecatedSyntax.InitSQL)

	// Recursive root unpaginated listing reuses in-memory app flags cleanly
	recResp, err := ListApps(app, ctx, ListAppsOptions{Path: "/", IncludeSubfolders: true, IncludeDeprecatedSummary: true})
	require.NoError(t, err)
	require.NotNil(t, recResp.DeprecatedSyntax)
	assert.Equal(t, 2, recResp.DeprecatedSyntax.Dashboards)
	assert.Equal(t, 1, recResp.DeprecatedSyntax.Tasks)
	assert.True(t, recResp.DeprecatedSyntax.InitSQL)

	// Search path populates LegacySyntax and respects IncludeDeprecatedSummary
	searchResp, err := ListApps(app, ctx, ListAppsOptions{Query: "Legacy", IncludeDeprecatedSummary: true})
	require.NoError(t, err)
	require.Len(t, searchResp.Apps, 1)
	assert.Equal(t, "task-legacy", searchResp.Apps[0].ID)
	assert.True(t, searchResp.Apps[0].LegacySyntax)
	require.NotNil(t, searchResp.DeprecatedSyntax)
	assert.Equal(t, 2, searchResp.DeprecatedSyntax.Dashboards)
	assert.Equal(t, 1, searchResp.DeprecatedSyntax.Tasks)

	// NoTasks excludes tasks from summary
	app.NoTasks = true
	noTasksResp, err := ListApps(app, ctx, ListAppsOptions{Path: "/", IncludeDeprecatedSummary: true})
	require.NoError(t, err)
	require.NotNil(t, noTasksResp.DeprecatedSyntax)
	assert.Equal(t, 2, noTasksResp.DeprecatedSyntax.Dashboards)
	assert.Equal(t, 0, noTasksResp.DeprecatedSyntax.Tasks)
	app.NoTasks = false

	// NoTypeTagSyntax suppresses both per-row flags and summary
	app.NoTypeTagSyntax = true
	disabledResp, err := ListApps(app, ctx, ListAppsOptions{Path: "/", IncludeDeprecatedSummary: true})
	require.NoError(t, err)
	assert.Nil(t, disabledResp.DeprecatedSyntax)
	for _, a := range disabledResp.Apps {
		assert.False(t, a.LegacySyntax)
	}
	app.NoTypeTagSyntax = false

	// When all apps are migrated and init-sql is clean, DeprecatedSyntax is omitted (nil)
	app.InitSQLUsesLegacySyntax = false
	_, err = app.Sqlite.Exec(`UPDATE apps SET content = 'SELECT 1 AS "#barchart";'`)
	require.NoError(t, err)
	cleanResp, err := ListApps(app, ctx, ListAppsOptions{Path: "/", IncludeDeprecatedSummary: true})
	require.NoError(t, err)
	assert.Nil(t, cleanResp.DeprecatedSyntax)
}

func TestRuntimeUsesLegacySyntaxDashboardAndTask(t *testing.T) {
	duckdbPath := filepath.Join(t.TempDir(), "runtime.duckdb")
	ddb, err := sqlx.Open("duckdb", duckdbPath)
	require.NoError(t, err)
	defer func() { _ = ddb.Close() }()

	internalDBName, err := initDuckDB(ddb)
	require.NoError(t, err)

	_, err = ddb.Exec(`CREATE VIEW legacy_view AS SELECT 'A'::XAXIS AS x, 10::BARCHART AS y;`)
	require.NoError(t, err)

	app := &App{
		DuckDB:         ddb,
		InternalDBName: internalDBName,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx := context.Background()

	// Legacy dashboard
	resLegacy, err := QueryDashboard(app, ctx, DashboardQuery{
		ID:      "d1",
		Content: `SELECT 'A'::XAXIS, 10::BARCHART;`,
	}, url.Values{}, nil)
	require.NoError(t, err)
	assert.True(t, resLegacy.UsesLegacySyntax)

	// Dashboard querying a legacy view (runtime detection catches indirect usage!)
	resView, err := QueryDashboard(app, ctx, DashboardQuery{
		ID:      "d2",
		Content: `SELECT * FROM legacy_view;`,
	}, url.Values{}, nil)
	require.NoError(t, err)
	assert.True(t, resView.UsesLegacySyntax)

	// Migrated dashboard using #tag syntax
	resNew, err := QueryDashboard(app, ctx, DashboardQuery{
		ID:      "d3",
		Content: `SELECT 'A' AS "#xaxis", 10 AS "#barchart";`,
	}, url.Values{}, nil)
	require.NoError(t, err)
	assert.False(t, resNew.UsesLegacySyntax)

	// Legacy task
	taskLegacy, err := executeTaskOnDB(app, ctx, ddb, `SELECT INTERVAL '1h'::SCHEDULE; SELECT 1;`)
	require.NoError(t, err)
	assert.True(t, taskLegacy.Success)
	assert.True(t, taskLegacy.UsesLegacySyntax)

	// Migrated task
	taskNew, err := executeTaskOnDB(app, ctx, ddb, `SELECT INTERVAL '1h' AS "#schedule"; SELECT 1;`)
	require.NoError(t, err)
	assert.True(t, taskNew.Success)
	assert.False(t, taskNew.UsesLegacySyntax)
}
