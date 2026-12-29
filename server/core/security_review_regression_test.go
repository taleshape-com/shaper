// SPDX-License-Identifier: MPL-2.0

package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func newSecurityReviewTestApp(t *testing.T) *App {
	t.Helper()
	duckdbPath := filepath.Join(t.TempDir(), "sec.duckdb")
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sdb.Close() })
	require.NoError(t, InitSQLite(sdb))

	ddb, err := sqlx.Open("duckdb", duckdbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ddb.Close() })

	internalDBName, err := initDuckDB(ddb)
	require.NoError(t, err)

	return &App{
		Sqlite:         sdb,
		DuckDB:         ddb,
		DuckDBDSN:      duckdbPath,
		InternalDBName: internalDBName,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestProtectedTabScannerRuntimeIsolation(t *testing.T) {
	app := newSecurityReviewTestApp(t)
	ctx := context.Background()
	jwtVars := map[string]any{"role": "User"}

	t.Run("duplicate #label in inactive tab never leaks rows", func(t *testing.T) {
		sql := `
			SELECT 'Admin' AS "#tab:role";
			SELECT 'TOP_SECRET_1' AS "#tab:role", 'a' AS "#label", 'b' AS "#label";
			SELECT 'User' AS "#tab:role";
			SELECT 'visible_ok' AS "Status";
		`
		res, err := QueryDashboard(app, ctx, DashboardQuery{ID: "t1", Content: sql}, url.Values{}, jwtVars)
		require.NoError(t, err)
		raw, err := json.Marshal(res)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "TOP_SECRET_1")
		assert.Contains(t, string(raw), "visible_ok")
	})

	t.Run("IS DISTINCT FROM prefix alias in inactive tab never truncates into fake #tab.end", func(t *testing.T) {
		sql := `
			SELECT 'Admin' AS "#tab:role";
			SELECT "#tab.end": 1 IS DISTINCT FROM 2, 'TOP_SECRET_2' AS leak;
			SELECT 'TOP_SECRET_AFTER' AS leak2;
			SELECT 'User' AS "#tab:role";
			SELECT 'visible_ok' AS "Status";
		`
		res, err := QueryDashboard(app, ctx, DashboardQuery{ID: "t2", Content: sql}, url.Values{}, jwtVars)
		require.NoError(t, err)
		raw, err := json.Marshal(res)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "TOP_SECRET_2")
		assert.NotContains(t, string(raw), "TOP_SECRET_AFTER")
		assert.Contains(t, string(raw), "visible_ok")
	})

	t.Run("SQL NOT operator before quoted identifier is not treated as implicit #tab.end alias", func(t *testing.T) {
		sql := `
			SELECT 'Admin' AS "#tab:role";
			SELECT NOT "#tab.end", 'TOP_SECRET_3' FROM (SELECT true AS "#tab.end");
			SELECT 'TOP_SECRET_AFTER_3';
			SELECT 'User' AS "#tab:role";
			SELECT 'visible_ok' AS "Status";
		`
		res, err := QueryDashboard(app, ctx, DashboardQuery{ID: "t3", Content: sql}, url.Values{}, jwtVars)
		require.NoError(t, err)
		raw, err := json.Marshal(res)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "TOP_SECRET_3")
		assert.NotContains(t, string(raw), "TOP_SECRET_AFTER_3")
		assert.Contains(t, string(raw), "visible_ok")
	})

	t.Run("legacy partial ::TAB query in inactive tab fails closed without leaking data", func(t *testing.T) {
		sql := `
			SELECT 'Admin' AS "#tab:role";
			SELECT 'User'::TAB AS role, 'TOP_SECRET_4' AS leak;
			SELECT 'User' AS "#tab:role";
			SELECT 'visible_ok' AS "Status";
		`
		res, err := QueryDashboard(app, ctx, DashboardQuery{ID: "t4", Content: sql}, url.Values{}, jwtVars)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "TOP_SECRET_4")
		raw, _ := json.Marshal(res)
		assert.NotContains(t, string(raw), "TOP_SECRET_4")
	})

	t.Run("view-backed legacy ::TAB fails checkTabScannerParity", func(t *testing.T) {
		_, err := app.DuckDB.Exec(`CREATE OR REPLACE VIEW v_hidden_tab AS SELECT 'Sub'::TAB AS sub;`)
		require.NoError(t, err)
		_, err = QueryDashboard(app, ctx, DashboardQuery{
			ID:      "t5",
			Content: `SELECT * FROM v_hidden_tab;`,
		}, url.Values{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "#tab queries must declare every column")
	})

	t.Run("hidden section never renders disguised multi-row or duplicate #section queries", func(t *testing.T) {
		sql := `
			SELECT 'Hidden' AS "#section" WHERE false;
			SELECT 'SECRET_DUP_1' AS "#section", 'SECRET_DUP_2' AS "#section";
			SELECT 'SECRET_MULTI' AS "#section" FROM range(2);
			SELECT 'Visible' AS "#section";
			SELECT 'ok_val' AS "Val";
		`
		res, err := QueryDashboard(app, ctx, DashboardQuery{ID: "t6", Content: sql}, url.Values{}, nil)
		require.NoError(t, err)
		raw, err := json.Marshal(res)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "SECRET_DUP")
		assert.NotContains(t, string(raw), "SECRET_MULTI")
		assert.Contains(t, string(raw), "ok_val")
	})
}

func TestMarkPossibleTabAllowsBenignHashStringsBeforeTabEnd(t *testing.T) {
	app := newSecurityReviewTestApp(t)
	ctx := context.Background()

	sql := `
		SELECT 'Tab1' AS "#tab:view", 'Tab 1' AS "#label";
		SELECT '#table { width: 100%; }' AS "#css";
		SELECT 'See [docs](https://example.com/guide#tabs)' AS "#subtitle";
		SELECT 42 AS "#tables",;

		SELECT 'Tab2' AS "#tab:view", 'Tab 2' AS "#label";
		SELECT 'Active Tab 2' AS "Result",;

		SELECT '' AS "#tab.end",;
		SELECT 'Footer Card' AS "Footer";
	`
	params := url.Values{"view": []string{"Tab2"}}
	res, err := QueryDashboard(app, ctx, DashboardQuery{ID: "benign-tabs", Content: sql}, params, nil)
	require.NoError(t, err)
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "Active Tab 2")
	assert.Contains(t, string(raw), "Footer Card")
}

func TestLinearTimeManyCTEsAndOuterParens(t *testing.T) {
	var b strings.Builder
	b.WriteString("WITH ")
	for i := 0; i < 2000; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		_, _ = fmt.Fprintf(&b, "c%d AS (SELECT 1)", i)
	}
	b.WriteString(" SELECT '")
	b.WriteString(strings.Repeat("x", 200_000))
	b.WriteString(`' AS "#section"`)
	sql := b.String()

	start := time.Now()
	projs := extractTopLevelSelectProjections(sql)
	require.Len(t, projs, 1)
	assert.Equal(t, "#section", projs[0].alias)
	assert.Less(t, time.Since(start), time.Second)

	deepParens := strings.Repeat("(", 5000) + `SELECT 'Title' AS "#section"` + strings.Repeat(")", 5000)
	start = time.Now()
	projs2 := extractTopLevelSelectProjections(deepParens)
	require.Len(t, projs2, 1)
	assert.Equal(t, "#section", projs2[0].alias)
	assert.Less(t, time.Since(start), time.Second)
}

func TestBoxplotOutlierLimitEnforced(t *testing.T) {
	app := newSecurityReviewTestApp(t)
	ctx := context.Background()

	sql := `
		SELECT
			'Cat' AS "#xaxis",
			'{"min":0,"q1":1,"median":2,"q3":3,"max":4,"outliers":[' || repeat('1,', 10005) || '1]}' AS "#boxplot";
	`
	_, err := QueryDashboard(app, ctx, DashboardQuery{ID: "bp-limit", Content: sql}, url.Values{}, nil)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrQueryResultTooLarge), "expected ErrQueryResultTooLarge, got: %v", err)
}

func TestValidateDashboardRedactionAndStaticOnly(t *testing.T) {
	app := newSecurityReviewTestApp(t)
	ctx := context.Background()

	t.Run("redacts column index N on mixed-syntax conflict", func(t *testing.T) {
		sql := `SELECT *, 'x'::SECTION AS "#section" FROM (SELECT 1 AS a, 2 AS b, 3 AS c);`
		err := ValidateDashboard(app, ctx, sql, ValidateOptions{RedactDataErrors: true})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "column 4")
		assert.Contains(t, err.Error(), "column cannot combine type-tag syntax with column-name tag syntax")
	})

	t.Run("redacts PIVOT-synthesized #tag name", func(t *testing.T) {
		sql := `PIVOT (SELECT '#percent' AS k, 'not_a_number' AS v) ON k USING FIRST(v);`
		err := ValidateDashboard(app, ctx, sql, ValidateOptions{RedactDataErrors: true})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "#percent")
		assert.Contains(t, err.Error(), "details redacted")
	})

	t.Run("collapses runtime #boxplot cell validation details", func(t *testing.T) {
		sql := `SELECT 'A' AS "#xaxis", '{"min":1}' AS "#boxplot";`
		err := ValidateDashboard(app, ctx, sql, ValidateOptions{RedactDataErrors: true})
		require.Error(t, err)
		assert.Equal(t, "Error in query 1: invalid #boxplot value (details redacted)", err.Error())
	})

	t.Run("StaticOnly catches invalid #tag modifiers, invalid control var names, and dynamic PDF #id", func(t *testing.T) {
		err := ValidateDashboard(app, ctx, `SELECT 1 AS "#barchart.badmod";`, ValidateOptions{StaticOnly: true})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid modifier combination")

		err = ValidateDashboard(app, ctx, `SELECT 'a' AS "#dropdown";`, ValidateOptions{StaticOnly: true})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid variable name")

		err = ValidateDashboard(app, ctx, `SELECT getvariable('x') AS "#id", 'Report' AS "#download.pdf";`, ValidateOptions{StaticOnly: true})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDynamicDownloadPDFID)
	})
}

func TestScheduleTaskFromFirstAndPlaceholderDownload(t *testing.T) {
	app := newSecurityReviewTestApp(t)
	ctx := context.Background()

	nextRun, schedType, err := getNextTaskRun(app, ctx, `FROM (SELECT INTERVAL '1h' AS s) SELECT s AS "#schedule"; SELECT 1;`)
	require.NoError(t, err)
	require.NotNil(t, nextRun)
	assert.Equal(t, "single", schedType)

	now := time.Now().UTC()
	dashSQL := `
		SELECT '' AS "#placeholder";
		SELECT 'Alice' AS "Name", 42 AS "Score";
	`
	_, err = app.Sqlite.Exec(`INSERT INTO apps (id, name, content, created_at, updated_at, type) VALUES ('d-ph', 'Placeholder Dash', ?, ?, ?, 'dashboard')`, dashSQL, now, now)
	require.NoError(t, err)

	var csvBuf bytes.Buffer
	err = StreamQueryCSV(app, ctx, "d-ph", url.Values{}, -1, nil, &csvBuf)
	require.NoError(t, err)
	assert.Equal(t, "Name,Score\nAlice,42\n", csvBuf.String())
}
