// SPDX-License-Identifier: MPL-2.0

package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
	_ "modernc.org/sqlite"
)

func setupQueryLimitsTestApp(t *testing.T) *App {
	t.Helper()
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sdb.Close() })
	require.NoError(t, InitSQLite(sdb))

	ddb, err := sqlx.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ddb.Close() })
	_, err = initDuckDB(ddb)
	require.NoError(t, err)

	return &App{
		Sqlite: sdb,
		DuckDB: ddb,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func seedTestDashboard(t *testing.T, app *App, id, content string) {
	t.Helper()
	_, err := app.Sqlite.Exec(`
		INSERT INTO apps (id, type, name, content, created_at, updated_at, visibility)
		VALUES (?, 'dashboard', ?, ?, datetime('now'), datetime('now'), 'public')
	`, id, id, content)
	require.NoError(t, err)
}

const slowDuckDBQuery = `SELECT count(*) AS n FROM range(20000000) a, range(20000000) b WHERE (a.range + b.range) % 997 = 0`

func TestRenderQueryLimits(t *testing.T) {
	t.Run("caps render rows at QueryMaxRows", func(t *testing.T) {
		app := setupQueryLimitsTestApp(t)
		app.QueryMaxRows = 5

		res, err := QueryDashboard(app, t.Context(), DashboardQuery{
			ID:      "row-cap",
			Content: "SELECT range AS i FROM range(25);",
		}, nil, nil)
		require.NoError(t, err)
		require.Len(t, res.Sections, 1)
		require.Len(t, res.Sections[0].Queries, 1)
		assert.Len(t, res.Sections[0].Queries[0].Rows, 5)
	})

	t.Run("caps render result by per-query bytes (single large row and multi-row)", func(t *testing.T) {
		app := setupQueryLimitsTestApp(t)
		app.QueryMaxBytes = 1024

		// Single giant cell exceeding 1024 bytes
		_, err := QueryDashboard(app, t.Context(), DashboardQuery{
			ID:      "byte-cap-single",
			Content: "SELECT repeat('A', 4096) AS big;",
		}, nil, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQueryResultTooLarge)

		// Many smaller rows cumulatively exceeding 1024 bytes
		_, err = QueryDashboard(app, t.Context(), DashboardQuery{
			ID:      "byte-cap-multi",
			Content: "SELECT repeat('B', 200) AS chunk FROM range(20);",
		}, nil, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQueryResultTooLarge)

		// Under the limit succeeds
		res, err := QueryDashboard(app, t.Context(), DashboardQuery{
			ID:      "byte-cap-ok",
			Content: "SELECT repeat('C', 100) AS chunk FROM range(3);",
		}, nil, nil)
		require.NoError(t, err)
		require.Len(t, res.Sections, 1)
		assert.Len(t, res.Sections[0].Queries[0].Rows, 3)
	})

	t.Run("caps cumulative bytes across multiple queries in one dashboard render", func(t *testing.T) {
		app := setupQueryLimitsTestApp(t)
		app.QueryMaxBytes = 1000
		app.DashboardMaxBytes = 1600

		content := `
			SELECT repeat('X', 700) AS a;
			SELECT repeat('Y', 700) AS b;
			SELECT repeat('Z', 700) AS c;
		`
		_, err := QueryDashboard(app, t.Context(), DashboardQuery{
			ID:      "dash-byte-cap",
			Content: content,
		}, nil, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQueryResultTooLarge)
	})

	t.Run("enforces statement timeout on render queries", func(t *testing.T) {
		app := setupQueryLimitsTestApp(t)
		app.QueryTimeout = 50 * time.Millisecond

		start := time.Now()
		_, err := QueryDashboard(app, t.Context(), DashboardQuery{
			ID:      "render-timeout",
			Content: slowDuckDBQuery + ";",
		}, nil, nil)
		elapsed := time.Since(start)

		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQueryTimeout)
		assert.Less(t, elapsed, 5*time.Second, "query should have been interrupted promptly")
	})

	t.Run("ValidateDashboard with RedactDataErrors enforces byte limit and timeout safely", func(t *testing.T) {
		app := setupQueryLimitsTestApp(t)
		app.QueryMaxBytes = 512
		app.QueryTimeout = 50 * time.Millisecond

		err := ValidateDashboard(app, t.Context(), "SELECT repeat('SECRET_DATA', 200) AS v;", ValidateOptions{RedactDataErrors: true})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeded maximum size limit")
		assert.NotContains(t, err.Error(), "SECRET_DATA")

		err = ValidateDashboard(app, t.Context(), slowDuckDBQuery+";", ValidateOptions{RedactDataErrors: true})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timed out")

		// Cumulative DashboardMaxBytes is also enforced cleanly under RedactDataErrors
		appCum := setupQueryLimitsTestApp(t)
		appCum.QueryMaxBytes = 1000
		appCum.DashboardMaxBytes = 1400
		err = ValidateDashboard(appCum, t.Context(), `
			SELECT repeat('S1', 400) AS a;
			SELECT repeat('S2', 400) AS b;
		`, ValidateOptions{RedactDataErrors: true})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeded maximum size limit")
		assert.NotContains(t, err.Error(), "S1")
	})

	t.Run("rejects deeply nested (>16 levels) large values and oversized SET VARIABLE", func(t *testing.T) {
		app := setupQueryLimitsTestApp(t)
		app.QueryMaxBytes = 1024

		// 20-level nested list containing a 4096-byte string must NOT bypass byte estimation
		nestedSQL := "SELECT [[[[[[[[[[[[[[[[[[[[repeat('N', 4096)]]]]]]]]]]]]]]]]]]]] AS deep;"
		_, err := QueryDashboard(app, t.Context(), DashboardQuery{
			ID:      "deep-nested",
			Content: nestedSQL,
		}, nil, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQueryResultTooLarge)

		// Oversized SET VARIABLE must also be caught by readSQLVariables
		_, err = QueryDashboard(app, t.Context(), DashboardQuery{
			ID:      "big-var",
			Content: "SET VARIABLE huge = repeat('V', 4096); SELECT 1 AS ok;",
		}, nil, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQueryResultTooLarge)
	})

	t.Run("varCleanup succeeds after query statement timeout", func(t *testing.T) {
		app := setupQueryLimitsTestApp(t)
		app.QueryTimeout = 50 * time.Millisecond

		conn, err := app.DuckDB.Connx(t.Context())
		require.NoError(t, err)
		defer conn.Close()

		_, _, err = app.runDashboardQuery(
			t.Context(),
			conn,
			slowDuckDBQuery,
			0,
			"cleanup-test",
			map[string]string{"tmp_secret_var": "'sensitive'"},
			nil,
		)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQueryTimeout)

		// Verify tmp_secret_var was reset even though the statement timed out
		var val any
		err = conn.QueryRowContext(t.Context(), "SELECT getvariable('tmp_secret_var');").Scan(&val)
		require.NoError(t, err)
		assert.Nil(t, val, "variable should have been reset after timed-out query")
	})

	t.Run("auto-discovered download (queryID=-1) exceeding render QueryMaxBytes succeeds under DownloadMaxBytes", func(t *testing.T) {
		app := setupQueryLimitsTestApp(t)
		app.QueryMaxBytes = 512
		app.DashboardMaxBytes = 512
		app.DownloadMaxBytes = 100 * 1024

		// Single-query dashboard (like DownloadSQL) returning ~4 KiB (> 512B render cap, < 100KiB download cap)
		seedTestDashboard(t, app, "dl-auto-single", "SELECT range AS id, repeat('D', 200) AS v FROM range(20);")
		bufSingle := &bytes.Buffer{}
		require.NoError(t, StreamQueryCSV(app, t.Context(), "dl-auto-single", url.Values{}, -1, nil, bufSingle))
		assert.Greater(t, bufSingle.Len(), 4000)

		// Multi-query dashboard with LABEL + content query returning ~4 KiB
		seedTestDashboard(t, app, "dl-auto-multi", "SELECT 'Report'::LABEL;\nSELECT range AS id, repeat('M', 200) AS v FROM range(20);")
		bufMulti := &bytes.Buffer{}
		require.NoError(t, StreamQueryCSV(app, t.Context(), "dl-auto-multi", url.Values{}, -1, nil, bufMulti))
		assert.Greater(t, bufMulti.Len(), 4000)
	})
}

func TestDownloadQueryLimits_CSV(t *testing.T) {
	app := setupQueryLimitsTestApp(t)
	seedTestDashboard(t, app, "csv-rows", "SELECT range AS id, 'val' AS v FROM range(6);")
	seedTestDashboard(t, app, "csv-exact", "SELECT range AS id, 'val' AS v FROM range(5);")
	seedTestDashboard(t, app, "csv-big-row", "SELECT repeat('A', 2048) AS payload;")
	seedTestDashboard(t, app, "csv-multi-bytes", "SELECT range AS id, repeat('B', 100) AS payload FROM range(20);")
	seedTestDashboard(t, app, "csv-slow", slowDuckDBQuery+";")

	t.Run("allows exact DownloadMaxRows and rejects DownloadMaxRows+1", func(t *testing.T) {
		app.DownloadMaxRows = 5
		app.DownloadMaxBytes = 0

		buf := &bytes.Buffer{}
		err := StreamQueryCSV(app, t.Context(), "csv-exact", url.Values{}, 0, nil, buf)
		require.NoError(t, err)

		bufOver := &bytes.Buffer{}
		err = StreamQueryCSV(app, t.Context(), "csv-rows", url.Values{}, 0, nil, bufOver)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDownloadTooManyRows)
	})

	t.Run("enforces DownloadMaxBytes on single large row (0 bytes written) and multi-row stream", func(t *testing.T) {
		app.DownloadMaxRows = 1000
		app.DownloadMaxBytes = 512

		bufSingle := &bytes.Buffer{}
		err := StreamQueryCSV(app, t.Context(), "csv-big-row", url.Values{}, 0, nil, bufSingle)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDownloadTooLarge)
		assert.Equal(t, 0, bufSingle.Len(), "oversized first row should fail before committing bytes")

		bufMulti := &bytes.Buffer{}
		err = StreamQueryCSV(app, t.Context(), "csv-multi-bytes", url.Values{}, 0, nil, bufMulti)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDownloadTooLarge)
		assert.LessOrEqual(t, int64(bufMulti.Len()), app.DownloadMaxBytes)

		// Also verify StreamSQLToCSV (/api/sql path)
		bufSQL := &bytes.Buffer{}
		err = StreamSQLToCSV(app, t.Context(), "SELECT repeat('Z', 2048) AS payload;", bufSQL)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDownloadTooLarge)
		assert.Equal(t, 0, bufSQL.Len())
	})

	t.Run("enforces DownloadTimeout on CSV download", func(t *testing.T) {
		app.DownloadMaxRows = 1000
		app.DownloadMaxBytes = 1024 * 1024
		app.DownloadTimeout = 50 * time.Millisecond

		buf := &bytes.Buffer{}
		err := StreamQueryCSV(app, t.Context(), "csv-slow", url.Values{}, 0, nil, buf)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQueryTimeout)
		assert.Equal(t, 0, buf.Len())
	})
}

func TestDownloadQueryLimits_JSON(t *testing.T) {
	app := setupQueryLimitsTestApp(t)
	seedTestDashboard(t, app, "json-empty", "SELECT 1 AS id WHERE FALSE;")
	seedTestDashboard(t, app, "json-exact", "SELECT range AS id FROM range(5);")
	seedTestDashboard(t, app, "json-rows", "SELECT range AS id FROM range(6);")
	seedTestDashboard(t, app, "json-big-row", "SELECT repeat('A', 2048) AS payload;")
	seedTestDashboard(t, app, "json-multi-bytes", "SELECT range AS id, repeat('B', 100) AS payload FROM range(20);")
	seedTestDashboard(t, app, "json-slow", slowDuckDBQuery+";")

	t.Run("empty result outputs valid [] and exact DownloadMaxRows outputs valid JSON array", func(t *testing.T) {
		app.DownloadMaxRows = 5
		app.DownloadMaxBytes = 1024 * 1024

		bufEmpty := &bytes.Buffer{}
		require.NoError(t, StreamQueryJSON(app, t.Context(), "json-empty", url.Values{}, 0, nil, bufEmpty))
		assert.Equal(t, "[]", bufEmpty.String())

		bufExact := &bytes.Buffer{}
		require.NoError(t, StreamQueryJSON(app, t.Context(), "json-exact", url.Values{}, 0, nil, bufExact))
		var parsed []map[string]any
		require.NoError(t, json.Unmarshal(bufExact.Bytes(), &parsed))
		assert.Len(t, parsed, 5)

		bufOver := &bytes.Buffer{}
		err := StreamQueryJSON(app, t.Context(), "json-rows", url.Values{}, 0, nil, bufOver)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDownloadTooManyRows)
	})

	t.Run("enforces DownloadMaxBytes on JSON stream", func(t *testing.T) {
		app.DownloadMaxRows = 1000
		app.DownloadMaxBytes = 512

		bufSingle := &bytes.Buffer{}
		err := StreamQueryJSON(app, t.Context(), "json-big-row", url.Values{}, 0, nil, bufSingle)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDownloadTooLarge)
		assert.Equal(t, 0, bufSingle.Len(), "oversized first JSON row should fail before committing '['")

		bufMulti := &bytes.Buffer{}
		err = StreamQueryJSON(app, t.Context(), "json-multi-bytes", url.Values{}, 0, nil, bufMulti)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDownloadTooLarge)
		assert.LessOrEqual(t, int64(bufMulti.Len()), app.DownloadMaxBytes)
	})

	t.Run("enforces DownloadTimeout on JSON download", func(t *testing.T) {
		app.DownloadMaxRows = 1000
		app.DownloadMaxBytes = 1024 * 1024
		app.DownloadTimeout = 50 * time.Millisecond

		buf := &bytes.Buffer{}
		err := StreamQueryJSON(app, t.Context(), "json-slow", url.Values{}, 0, nil, buf)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQueryTimeout)
		assert.Equal(t, 0, buf.Len())
	})
}

func TestDownloadQueryLimits_XLSX(t *testing.T) {
	app := setupQueryLimitsTestApp(t)
	seedTestDashboard(t, app, "xlsx-exact", "SELECT range AS id, 'ok' AS v FROM range(5);")
	seedTestDashboard(t, app, "xlsx-rows", "SELECT range AS id, 'ok' AS v FROM range(6);")
	seedTestDashboard(t, app, "xlsx-bytes", "SELECT range AS id, repeat('X', 200) AS v FROM range(10);")
	seedTestDashboard(t, app, "xlsx-slow", slowDuckDBQuery+";")

	t.Run("enforces row cap on XLSX without writing partial output", func(t *testing.T) {
		app.DownloadMaxRows = 5
		app.DownloadMaxBytes = 1024 * 1024

		bufExact := &bytes.Buffer{}
		require.NoError(t, StreamQueryXLSX(app, t.Context(), "xlsx-exact", url.Values{}, 0, nil, bufExact))
		f, err := excelize.OpenReader(bufExact)
		require.NoError(t, err)
		_ = f.Close()

		bufOver := &bytes.Buffer{}
		err = StreamQueryXLSX(app, t.Context(), "xlsx-rows", url.Values{}, 0, nil, bufOver)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDownloadTooManyRows)
		assert.Equal(t, 0, bufOver.Len())
	})

	t.Run("enforces byte cap on XLSX without writing partial output", func(t *testing.T) {
		app.DownloadMaxRows = 1000
		app.DownloadMaxBytes = 512

		buf := &bytes.Buffer{}
		err := StreamQueryXLSX(app, t.Context(), "xlsx-bytes", url.Values{}, 0, nil, buf)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDownloadTooLarge)
		assert.Equal(t, 0, buf.Len())
	})

	t.Run("enforces timeout on XLSX download", func(t *testing.T) {
		app.DownloadMaxRows = 1000
		app.DownloadMaxBytes = 1024 * 1024
		app.DownloadTimeout = 50 * time.Millisecond

		buf := &bytes.Buffer{}
		err := StreamQueryXLSX(app, t.Context(), "xlsx-slow", url.Values{}, 0, nil, buf)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQueryTimeout)
		assert.Equal(t, 0, buf.Len())
	})
}

func TestWithQueryTimeoutRespectsTighterCallerDeadline(t *testing.T) {
	parentCtx, parentCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer parentCancel()

	childCtx, childCancel := withQueryTimeout(parentCtx, 10*time.Second)
	defer childCancel()

	parentDeadline, _ := parentCtx.Deadline()
	childDeadline, ok := childCtx.Deadline()
	require.True(t, ok)
	assert.Equal(t, parentDeadline, childDeadline)

	// Before deadline expires, non-deadline error is unchanged
	err := wrapQueryTimeoutErr(childCtx, context.Background(), errors.New("INTERRUPT Error: Interrupted!"))
	assert.NotErrorIs(t, err, ErrQueryTimeout)

	// After deadline expires, DuckDB interrupt error is normalized into ErrQueryTimeout without double-wrapping
	<-childCtx.Done()
	wrapped := wrapQueryTimeoutErr(childCtx, context.Background(), errors.New("INTERRUPT Error: Interrupted!"))
	assert.ErrorIs(t, wrapped, ErrQueryTimeout)
	assert.Equal(t, wrapped, wrapQueryTimeoutErr(childCtx, context.Background(), wrapped), "should not double-wrap ErrQueryTimeout")
}

func TestQueryLimitDefaults(t *testing.T) {
	app := &App{}

	assert.Equal(t, 5*time.Minute, app.queryTimeout())
	assert.Equal(t, 15*time.Minute, app.downloadTimeout())
	assert.Equal(t, 3000, app.queryMaxRows())
	assert.Equal(t, int64(25*1024*1024), app.queryMaxBytes())
	assert.Equal(t, int64(50*1024*1024), app.dashboardMaxBytes())
	assert.Equal(t, 10_000_000, app.downloadMaxRows())
	assert.Equal(t, int64(1024*1024*1024), app.downloadMaxBytes())
	assert.Equal(t, 1_000_000, app.xlsxMaxRows())
	assert.Equal(t, int64(250*1024*1024), app.xlsxMaxBytes())

	// Raising QueryMaxBytes above DefaultDashboardMaxBytes scales dashboardMaxBytes automatically
	app.QueryMaxBytes = 100 * 1024 * 1024
	assert.Equal(t, int64(100*1024*1024), app.dashboardMaxBytes())

	// Lowering DownloadMaxRows / DownloadMaxBytes below XLSX defaults also lowers XLSX limits
	app.DownloadMaxRows = 500
	app.DownloadMaxBytes = 1024
	assert.Equal(t, 500, app.xlsxMaxRows())
	assert.Equal(t, int64(1024), app.xlsxMaxBytes())
}

func TestInEngineBoundedQueryAndXLSXOverhead(t *testing.T) {
	t.Run("large range query is bounded in DuckDB by pushed-down LIMIT", func(t *testing.T) {
		app := setupQueryLimitsTestApp(t)
		start := time.Now()
		res, err := QueryDashboard(app, t.Context(), DashboardQuery{
			ID:      "range-10m",
			Content: "SELECT * FROM range(10000000) t(i);",
		}, nil, nil)
		require.NoError(t, err)
		require.Len(t, res.Sections, 1)
		assert.Len(t, res.Sections[0].Queries[0].Rows, QUERY_MAX_ROWS)
		assert.Less(t, time.Since(start), 5*time.Second)
	})

	t.Run("oversized dashboard query is aborted inside DuckDB before materializing into Go", func(t *testing.T) {
		app := setupQueryLimitsTestApp(t)
		app.QueryMaxBytes = 25 * 1024 * 1024
		_, err := QueryDashboard(app, t.Context(), DashboardQuery{
			ID:      "repeat-30mb",
			Content: "SELECT repeat('x', 10000) AS s FROM range(3000) t(i);",
		}, nil, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQueryResultTooLarge)
	})

	t.Run("XLSX accounting includes per-cell overhead for small and NULL cells", func(t *testing.T) {
		app := setupQueryLimitsTestApp(t)
		app.DownloadMaxRows = 100_000
		app.DownloadMaxBytes = 50 * 1024 // 50 KiB
		// 1000 NULL cells would be only 8 KB under value-only accounting,
		// but with per-cell overhead (128 B/cell) it exceeds 50 KiB.
		seedTestDashboard(t, app, "xlsx-null-cells", "SELECT NULL AS a, NULL AS b, NULL AS c, NULL AS d, NULL AS e FROM range(200);")

		buf := &bytes.Buffer{}
		err := StreamQueryXLSX(app, t.Context(), "xlsx-null-cells", url.Values{}, 0, nil, buf)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDownloadTooLarge)
		assert.Equal(t, 0, buf.Len())
	})

	t.Run("budget guard resists column-name shadowing, temp macro strlen shadowing, and handles SHOW/DESCRIBE", func(t *testing.T) {
		app := setupQueryLimitsTestApp(t)
		app.QueryMaxBytes = 1024

		// Column named _shaper_lim must not shadow the randomized outer wrapper alias
		_, err := QueryDashboard(app, t.Context(), DashboardQuery{
			ID:      "shadow-alias",
			Content: "SELECT 1 AS _shaper_lim, repeat('x', 4096) AS payload;",
		}, nil, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQueryResultTooLarge)

		// User-defined temp macro strlen(x) AS 0 must not bypass Go-side byte measurement
		_, err = QueryDashboard(app, t.Context(), DashboardQuery{
			ID:      "shadow-strlen",
			Content: "CREATE TEMP MACRO strlen(x) AS 0; SELECT repeat('y', 4096) AS payload;",
		}, nil, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrQueryResultTooLarge)

		// SHOW TABLES and DESCRIBE must execute cleanly without subquery-wrap errors
		_, err = QueryDashboard(app, t.Context(), DashboardQuery{
			ID:      "show-describe",
			Content: "SHOW TABLES;\nDESCRIBE SELECT 1 AS a;",
		}, nil, nil)
		require.NoError(t, err)
	})
}
