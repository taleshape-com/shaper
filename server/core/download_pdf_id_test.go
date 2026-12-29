// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"io"
	"log/slog"
	"net/url"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func TestExtractStaticDownloadPDFID(t *testing.T) {
	validCases := []struct {
		name     string
		sql      string
		idIdx    int
		colCount int
		want     string
	}{
		{
			name:     "simple double-colon cast",
			sql:      "SELECT 'target-dash'::ID, 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "second column with AS alias",
			sql:      "SELECT 'Report'::DOWNLOAD_PDF, 'target-dash-1'::ID AS PDF",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash-1",
		},
		{
			name:     "bare unquoted alias",
			sql:      "SELECT 'Report'::DOWNLOAD_PDF, 'target-dash'::ID my_pdf",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "bare quoted alias",
			sql:      `SELECT 'Report'::DOWNLOAD_PDF, 'target-dash'::ID "My PDF"`,
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "AS alias named ID",
			sql:      "SELECT 'Report'::DOWNLOAD_PDF, 'target-dash'::ID AS ID",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "bare alias named ID",
			sql:      "SELECT 'Report'::DOWNLOAD_PDF, 'target-dash'::ID ID",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "CAST syntax",
			sql:      "SELECT 'Report'::DOWNLOAD_PDF, CAST('target-dash' AS ID) AS pdf",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "TRY_CAST syntax with bare alias",
			sql:      "SELECT 'Report'::DOWNLOAD_PDF, TRY_CAST('target-dash' AS id) pdf",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "quoted type name and lowercase",
			sql:      `SELECT 'Report'::DOWNLOAD_PDF, 'target-dash'::"id"`,
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "parenthesized literal and cast",
			sql:      "SELECT 'Report'::DOWNLOAD_PDF, ((('target-dash')::ID)) AS pdf",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "escaped single quote inside literal",
			sql:      "SELECT 'Report'::DOWNLOAD_PDF, 'abc''123'::ID",
			idIdx:    1,
			colCount: 2,
			want:     "abc'123",
		},
		{
			name:     "dynamic filename with static ID",
			sql:      "SELECT ('sessions-' || today())::DOWNLOAD_PDF AS \"PDF\", 'xdek0446xo2oijlxlodvpo2g'::ID",
			idIdx:    1,
			colCount: 2,
			want:     "xdek0446xo2oijlxlodvpo2g",
		},
		{
			name:     "conditional WHERE with subquery containing UNION",
			sql:      "SELECT 'Admin'::DOWNLOAD_PDF, 'secret-pdf'::ID WHERE getvariable('role') IN (SELECT 'admin' UNION SELECT 'owner')",
			idIdx:    1,
			colCount: 2,
			want:     "secret-pdf",
		},
		{
			name:     "WITH CTE and static outer ID",
			sql:      "WITH perms AS (SELECT 'admin' AS role) SELECT 'Report'::DOWNLOAD_PDF, 'target-dash'::ID FROM perms WHERE role = 'admin'",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "trailing comma before FROM",
			sql:      "SELECT 'Report'::DOWNLOAD_PDF, 'target-dash'::ID, FROM (SELECT 1)",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "SELECT DISTINCT",
			sql:      "SELECT DISTINCT 'Report'::DOWNLOAD_PDF, 'target-dash'::ID",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "inline block comment",
			sql:      "SELECT 'Report'::DOWNLOAD_PDF, 'target-dash' /* static */ ::ID",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "nested block comments and line comment",
			sql:      "SELECT 'Report'::DOWNLOAD_PDF, /* outer /* inner */ */ 'target-dash' -- comment\n::ID",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "WITH AS MATERIALIZED CTE",
			sql:      "WITH perms AS MATERIALIZED (SELECT 'admin' AS role) SELECT 'Report'::DOWNLOAD_PDF, 'target-dash'::ID FROM perms",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "WITH AS NOT MATERIALIZED CTE",
			sql:      "WITH perms AS NOT MATERIALIZED (SELECT 'admin' AS role) SELECT 'Report'::DOWNLOAD_PDF, 'target-dash'::ID FROM perms",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "CTE named recursive",
			sql:      "WITH recursive AS (SELECT 1 AS x) SELECT 'Report'::DOWNLOAD_PDF, 'target-dash'::ID FROM recursive",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "SELECT ALL",
			sql:      "SELECT ALL 'Report'::DOWNLOAD_PDF, 'target-dash'::ID",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "SELECT DISTINCT ON",
			sql:      "SELECT DISTINCT ON (x) 'Report'::DOWNLOAD_PDF, 'target-dash'::ID FROM (SELECT 1 AS x)",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "unreserved column name settings",
			sql:      "SELECT (settings || '-report')::DOWNLOAD_PDF, 'target-dash'::ID FROM app_config",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "single-quoted alias after AS",
			sql:      "SELECT 'Report'::DOWNLOAD_PDF, 'target-dash'::ID AS 'PDF'",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
		{
			name:     "trailing-dot float literal before FROM with multiple tables",
			sql:      "SELECT 'Report'::DOWNLOAD_PDF, 'target-dash'::ID, 1. FROM t1, t2",
			idIdx:    1,
			colCount: 3,
			want:     "target-dash",
		},
		{
			name:     "DuckDB prefix alias #id",
			sql:      `SELECT 'Report' AS "#download.pdf", "#id": 'abc'`,
			idIdx:    1,
			colCount: 2,
			want:     "abc",
		},
		{
			name:     "DuckDB prefix alias #id parenthesized",
			sql:      `SELECT "#id": ('abc'), 'Report' AS "#download.pdf"`,
			idIdx:    0,
			colCount: 2,
			want:     "abc",
		},
		{
			name:     "UNION type cast in WHERE clause",
			sql:      "SELECT 'Report'::DOWNLOAD_PDF, 'target-dash'::ID WHERE x = 'a'::UNION(a VARCHAR)",
			idIdx:    1,
			colCount: 2,
			want:     "target-dash",
		},
	}

	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			got, err := extractStaticDownloadPDFID(tc.sql, tc.idIdx, tc.colCount)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	invalidCases := []struct {
		name     string
		sql      string
		idIdx    int
		colCount int
	}{
		{
			name:     "DuckDB prefix alias #id with dynamic value",
			sql:      `SELECT 'Report' AS "#download.pdf", "#id": getvariable('tid')`,
			idIdx:    1,
			colCount: 2,
		},
		{
			name:     "DuckDB prefix alias combined with trailing alias",
			sql:      `SELECT 'Report' AS "#download.pdf", "x": 'abc' AS "#id"`,
			idIdx:    1,
			colCount: 2,
		},
		{
			name:     "stray single colon",
			sql:      `SELECT 'Report' AS "#download.pdf", 'a' : 'abc' AS "#id"`,
			idIdx:    1,
			colCount: 2,
		},
		{
			name:     "getvariable double-colon cast",
			sql:      "SELECT getvariable('target_id')::ID, 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "getvariable CAST",
			sql:      "SELECT CAST(getvariable('target_id') AS ID), 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "getvariable TRY_CAST",
			sql:      "SELECT TRY_CAST(getvariable('target_id') AS ID), 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "string concatenation",
			sql:      "SELECT ('a' || 'b')::ID, 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "concat function",
			sql:      "SELECT concat('a', getvariable('x'))::ID, 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "CASE expression",
			sql:      "SELECT CASE WHEN true THEN 'a' ELSE 'b' END::ID, 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "NULL cast to ID",
			sql:      "SELECT NULL::ID, 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "column reference from CTE",
			sql:      "WITH c AS (SELECT getvariable('x')::ID AS id) SELECT id, 'Download'::DOWNLOAD_PDF FROM c",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "SELECT star from subquery",
			sql:      "SELECT * FROM (SELECT getvariable('x')::ID, 'Download'::DOWNLOAD_PDF)",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "top-level UNION ALL",
			sql:      "SELECT 'a'::ID, 'Download'::DOWNLOAD_PDF WHERE false UNION ALL SELECT getvariable('x')::ID, 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "parenthesized UNION ALL",
			sql:      "(SELECT 'a'::ID, 'Download'::DOWNLOAD_PDF WHERE false) UNION ALL (SELECT getvariable('x')::ID, 'Download'::DOWNLOAD_PDF)",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "FROM-first syntax",
			sql:      "FROM (SELECT getvariable('x')::ID, 'Download'::DOWNLOAD_PDF)",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "VALUES statement",
			sql:      "VALUES (getvariable('x')::ID, 'Download'::DOWNLOAD_PDF)",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "UNION_VALUE construction",
			sql:      "SELECT union_value(id_varchar := getvariable('x')), 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "escape string E literal",
			sql:      "SELECT E'target-dash'::ID, 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "dollar-quoted string literal",
			sql:      "SELECT $$target-dash$$::ID, 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "adjacent string literals",
			sql:      "SELECT 'foo' 'bar'::ID, 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "star expansion before ID column",
			sql:      "SELECT *, 'harmless'::ID FROM (SELECT 'Download'::DOWNLOAD_PDF, getvariable('x')::ID)",
			idIdx:    1,
			colCount: 3,
		},
		{
			name:     "COLUMNS expansion before ID column",
			sql:      "SELECT COLUMNS('.*'), 'harmless'::ID FROM (SELECT 'Download'::DOWNLOAD_PDF)",
			idIdx:    1,
			colCount: 2,
		},
		{
			name:     "chained cast",
			sql:      "SELECT 'target-dash'::VARCHAR::ID, 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "trailing-dot float before UNION ALL",
			sql:      "SELECT 'allowed'::ID, 'Download'::DOWNLOAD_PDF WHERE 1 = 0.\nUNION ALL\nSELECT getvariable('target_id')::ID, 'Download'::DOWNLOAD_PDF",
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "raw UNION type cast",
			sql:      `SELECT CAST(getvariable('target_id') AS UNION("id_varchar" VARCHAR)), 'Download'::DOWNLOAD_PDF`,
			idIdx:    0,
			colCount: 2,
		},
		{
			name:     "nested COLUMNS expansion",
			sql:      "SELECT (COLUMNS('.*')), 'harmless'::ID FROM (SELECT 'Download'::DOWNLOAD_PDF)",
			idIdx:    1,
			colCount: 2,
		},
		{
			name:     "quoted COLUMNS expansion",
			sql:      `SELECT "COLUMNS"('.*'), 'harmless'::ID FROM (SELECT 'Download'::DOWNLOAD_PDF)`,
			idIdx:    1,
			colCount: 2,
		},
	}

	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			_, err := extractStaticDownloadPDFID(tc.sql, tc.idIdx, tc.colCount)
			assert.ErrorIs(t, err, ErrDynamicDownloadPDFID)
		})
	}
}

func TestDownloadPDFStaticIDEnforcement(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, InitSQLite(sdb))

	app := &App{
		Sqlite:    sdb,
		DuckDBDSN: ":memory:",
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx := context.Background()

	insertDash := func(id, content string) {
		t.Helper()
		_, err := sdb.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at, visibility)
			VALUES (?, ?, ?, ?, datetime('now'), datetime('now'), ?)`,
			id, "dashboard", id, content, "public")
		require.NoError(t, err)
	}

	t.Run("QueryDashboard allows static ID and builds expected download URL", func(t *testing.T) {
		res, err := QueryDashboard(app, ctx, DashboardQuery{
			ID:      "src-static",
			Content: "SELECT ('rep-' || '2026')::DOWNLOAD_PDF AS \"PDF\", 'target-static'::ID;",
		}, url.Values{}, nil)
		require.NoError(t, err)
		require.Len(t, res.Sections, 1)
		require.Len(t, res.Sections[0].Queries, 1)
		assert.Equal(t, "api/dashboards/target-static/download/rep-2026.pdf", res.Sections[0].Queries[0].Rows[0][0])
	})

	t.Run("QueryDashboard allows DOWNLOAD_PDF without ID column", func(t *testing.T) {
		res, err := QueryDashboard(app, ctx, DashboardQuery{
			ID:      "src-self",
			Content: "SELECT 'My Report'::DOWNLOAD_PDF AS \"PDF\";",
		}, url.Values{}, nil)
		require.NoError(t, err)
		require.Len(t, res.Sections, 1)
		assert.Equal(t, "api/dashboards/src-self/download/My+Report.pdf", res.Sections[0].Queries[0].Rows[0][0])
	})

	t.Run("QueryDashboard rejects dynamic ID even when WHERE hides row", func(t *testing.T) {
		_, err := QueryDashboard(app, ctx, DashboardQuery{
			ID:      "src-hidden-dyn",
			Content: "SELECT ''::INPUT AS target_id;\nSELECT getvariable('target_id')::ID, 'Download'::DOWNLOAD_PDF WHERE false;",
		}, url.Values{}, nil)
		assert.ErrorIs(t, err, ErrDynamicDownloadPDFID)
	})

	t.Run("ValidateDashboard preserves clear error under RedactDataErrors", func(t *testing.T) {
		err := ValidateDashboard(app, ctx,
			"SELECT ''::INPUT AS target_id;\nSELECT getvariable('target_id')::ID, 'Download'::DOWNLOAD_PDF;",
			ValidateOptions{RedactDataErrors: true},
		)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDynamicDownloadPDFID)
	})

	bypassDashboards := []struct {
		id  string
		sql string
	}{
		{
			id:  "bypass-input-var",
			sql: "SELECT ''::INPUT AS target_id;\nSELECT getvariable('target_id')::ID, 'Download'::DOWNLOAD_PDF;",
		},
		{
			id:  "bypass-union-all",
			sql: "SELECT ''::INPUT AS target_id;\nSELECT 'allowed'::ID, 'Download'::DOWNLOAD_PDF WHERE false UNION ALL SELECT getvariable('target_id')::ID, 'Download'::DOWNLOAD_PDF;",
		},
		{
			id:  "bypass-cte-star",
			sql: "SELECT ''::INPUT AS target_id;\nWITH t AS (SELECT getvariable('target_id')::ID AS id, 'Download'::DOWNLOAD_PDF AS dl) SELECT * FROM t;",
		},
		{
			id:  "bypass-from-first",
			sql: "SELECT ''::INPUT AS target_id;\nFROM (SELECT getvariable('target_id')::ID, 'Download'::DOWNLOAD_PDF);",
		},
		{
			id:  "bypass-values",
			sql: "SELECT ''::INPUT AS target_id;\nVALUES (getvariable('target_id')::ID, 'Download'::DOWNLOAD_PDF);",
		},
		{
			id:  "bypass-union-value",
			sql: "SELECT ''::INPUT AS target_id;\nSELECT union_value(id_varchar := getvariable('target_id')), 'Download'::DOWNLOAD_PDF;",
		},
		{
			id:  "bypass-macro",
			sql: "SELECT ''::INPUT AS target_id;\nCREATE TEMP MACRO pick_id() AS getvariable('target_id')::ID;\nSELECT pick_id(), 'Download'::DOWNLOAD_PDF;",
		},
		{
			id:  "bypass-case",
			sql: "SELECT ''::INPUT AS target_id;\nSELECT CASE WHEN getvariable('target_id') <> '' THEN getvariable('target_id') ELSE 'x' END::ID, 'Download'::DOWNLOAD_PDF;",
		},
		{
			id:  "bypass-second-id-col",
			sql: "SELECT ''::INPUT AS target_id;\nSELECT 'allowed'::ID, getvariable('target_id')::ID, 'Download'::DOWNLOAD_PDF;",
		},
		{
			id:  "bypass-trailing-dot-union",
			sql: "SELECT ''::INPUT AS target_id;\nSELECT ''::ID, 'Download'::DOWNLOAD_PDF WHERE 1 = 0.\nUNION ALL\nSELECT getvariable('target_id')::ID, 'Download'::DOWNLOAD_PDF;",
		},
		{
			id:  "bypass-raw-union-cast",
			sql: "SELECT ''::INPUT AS target_id;\nSELECT CAST(getvariable('target_id') AS UNION(\"id_varchar\" VARCHAR)), 'Download'::DOWNLOAD_PDF;",
		},
	}

	for _, tc := range bypassDashboards {
		insertDash(tc.id, tc.sql)

		t.Run("QueryDashboard/"+tc.id, func(t *testing.T) {
			_, err := QueryDashboard(app, ctx, DashboardQuery{
				ID:      tc.id,
				Content: tc.sql,
			}, url.Values{"target_id": []string{"private-secret-dash"}}, nil)
			assert.ErrorIs(t, err, ErrDynamicDownloadPDFID)
		})

		t.Run("ValidateDashboardDownload/"+tc.id, func(t *testing.T) {
			allowed, err := ValidateDashboardDownload(app, ctx, tc.id, "private-secret-dash", url.Values{"target_id": []string{"private-secret-dash"}}, nil)
			assert.ErrorIs(t, err, ErrDynamicDownloadPDFID)
			assert.False(t, allowed)
		})
	}

	t.Run("ValidateDashboard rejects trailing-dot float UNION ALL even when default value matches", func(t *testing.T) {
		err := ValidateDashboard(app, ctx,
			"SELECT ''::INPUT AS target_id;\nSELECT ''::ID, 'Download'::DOWNLOAD_PDF WHERE 1 = 0.\nUNION ALL\nSELECT getvariable('target_id')::ID, 'Download'::DOWNLOAD_PDF;",
			ValidateOptions{RedactDataErrors: true},
		)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDynamicDownloadPDFID)
	})

	t.Run("ValidateDashboardDownload allows conditional static ID only when row is returned", func(t *testing.T) {
		insertDash("cond-static", "SELECT 'Admin Report'::DOWNLOAD_PDF, 'secret-admin-pdf'::ID WHERE getvariable('role') = 'admin';")

		allowed, err := ValidateDashboardDownload(app, ctx, "cond-static", "secret-admin-pdf", url.Values{}, map[string]any{"role": "viewer"})
		require.NoError(t, err)
		assert.False(t, allowed)

		allowed, err = ValidateDashboardDownload(app, ctx, "cond-static", "secret-admin-pdf", url.Values{}, map[string]any{"role": "admin"})
		require.NoError(t, err)
		assert.True(t, allowed)
	})
}
