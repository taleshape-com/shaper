// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	_ "modernc.org/sqlite"
)

func TestValidateDashboardDownload(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer sdb.Close()

	if err := InitSQLite(sdb); err != nil {
		t.Fatalf("failed to init sqlite: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := &App{
		Sqlite:    sdb,
		DuckDBDSN: ":memory:",
		Logger:    logger,
	}

	ctx := context.Background()

	// Insert a dashboard that has a DOWNLOAD_PDF button
	_, err = sdb.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at, visibility)
		VALUES (?, ?, ?, ?, datetime('now'), datetime('now'), ?)`,
		"source-dash", "dashboard", "Source", "SELECT 'target-dash'::ID, 'Download'::DOWNLOAD_PDF", "public")
	if err != nil {
		t.Fatalf("failed to insert dashboard: %v", err)
	}

	t.Run("Valid download reference", func(t *testing.T) {
		allowed, err := ValidateDashboardDownload(app, ctx, "source-dash", "target-dash", url.Values{}, nil)
		assert.NoError(t, err)
		assert.True(t, allowed)
	})

	t.Run("Invalid download reference", func(t *testing.T) {
		allowed, err := ValidateDashboardDownload(app, ctx, "source-dash", "other-dash", url.Values{}, nil)
		assert.NoError(t, err)
		assert.False(t, allowed)
	})

	// Dashboard with dynamic variable ID (disallowed for security)
	_, err = sdb.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at, visibility)
		VALUES (?, ?, ?, ?, datetime('now'), datetime('now'), ?)`,
		"source-var-dash", "dashboard", "Source Var", "SELECT getvariable('target_id')::ID, 'Download'::DOWNLOAD_PDF", "public")
	if err != nil {
		t.Fatalf("failed to insert dashboard: %v", err)
	}

	t.Run("Rejects dynamic download reference with token variable", func(t *testing.T) {
		allowed, err := ValidateDashboardDownload(app, ctx, "source-var-dash", "target-dash", url.Values{}, map[string]any{"target_id": "target-dash"})
		assert.ErrorIs(t, err, ErrDynamicDownloadPDFID)
		assert.False(t, allowed)
	})

	// Dashboard with viewer-controlled input variable ID (Strix CWE-639 PoC)
	_, err = sdb.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at, visibility)
		VALUES (?, ?, ?, ?, datetime('now'), datetime('now'), ?)`,
		"source-input-dash", "dashboard", "Source Input",
		"SELECT ''::INPUT AS target_id;\nSELECT getvariable('target_id')::ID, 'Download'::DOWNLOAD_PDF;", "public")
	if err != nil {
		t.Fatalf("failed to insert dashboard: %v", err)
	}

	t.Run("Rejects viewer-controlled input variable as PDF download target", func(t *testing.T) {
		allowed, err := ValidateDashboardDownload(app, ctx, "source-input-dash", "target-dash", url.Values{"target_id": []string{"target-dash"}}, nil)
		assert.ErrorIs(t, err, ErrDynamicDownloadPDFID)
		assert.False(t, allowed)
	})
}

func TestQueryDashboard(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer sdb.Close()

	if err := InitSQLite(sdb); err != nil {
		t.Fatalf("failed to init sqlite: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := &App{
		Sqlite:    sdb,
		DuckDBDSN: ":memory:",
		Logger:    logger,
	}

	ctx := context.Background()

	t.Run("Basic query", func(t *testing.T) {
		dq := DashboardQuery{
			Content: "SELECT 1 AS val",
			ID:      "test-dash",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 1, len(result.Sections[0].Queries))
		assert.Equal(t, 1, len(result.Sections[0].Queries[0].Rows))
		// DuckDB returns int32 for small numbers by default in go-duckdb
		assert.Equal(t, int32(1), result.Sections[0].Queries[0].Rows[0][0])
	})

	t.Run("Linechart with confidence band", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT
					'2026-01-01'::TIMESTAMP::XAXIS AS ts,
					10.0::LINECHART AS val,
					8.0::BAND_LOWER AS confidence_lower,
					12.0::BAND_UPPER AS confidence_upper
			`,
			ID: "test-dash-band",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 1, len(result.Sections[0].Queries))
		q := result.Sections[0].Queries[0]
		assert.Equal(t, "linechart", q.Render.Type)

		// Verify tags are correct
		assert.Equal(t, "index", q.Columns[0].Tag)
		assert.Equal(t, "value", q.Columns[1].Tag)
		assert.Equal(t, "band_lower", q.Columns[2].Tag)
		assert.Equal(t, "band_upper", q.Columns[3].Tag)
		assert.False(t, q.Render.ClipYAxis)
	})

	t.Run("LINECHART_CLIP sets clipYAxis and keeps value tag", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT
					2005::XAXIS AS year,
					14763.0::LINECHART_CLIP AS "Area (ha)"
			`,
			ID: "test-dash-linechart-clip",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		q := result.Sections[0].Queries[0]
		assert.Equal(t, "linechart", q.Render.Type)
		assert.True(t, q.Render.ClipYAxis)
		assert.Equal(t, "index", q.Columns[0].Tag)
		assert.Equal(t, "number", q.Columns[0].Type)
		assert.Equal(t, "value", q.Columns[1].Tag)
		assert.Equal(t, "number", q.Columns[1].Type)
		assert.Equal(t, 1, len(q.Rows))
	})

	t.Run("Scatterplot", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT
					'2026-01-01'::TIMESTAMP::XAXIS AS ts,
					10.0::SCATTERPLOT AS val,
					'my-category'::SCATTERPLOT_CATEGORY AS cat,
					'#ff0000'::SCATTERPLOT_COLOR AS col
			`,
			ID: "test-dash-scatter",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 1, len(result.Sections[0].Queries))
		q := result.Sections[0].Queries[0]
		assert.Equal(t, "scatterplot", q.Render.Type)

		// Verify tags are correct
		assert.Equal(t, "index", q.Columns[0].Tag)
		assert.Equal(t, "value", q.Columns[1].Tag)
		assert.Equal(t, "category", q.Columns[2].Tag)
		assert.Equal(t, "color", q.Columns[3].Tag)
	})

	t.Run("Query with variables", func(t *testing.T) {
		dq := DashboardQuery{
			Content: "SELECT getvariable('myvar') AS val",
			ID:      "test-dash-vars",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, map[string]any{"myvar": "hello"})
		assert.NoError(t, err)
		assert.Equal(t, "hello", result.Sections[0].Queries[0].Rows[0][0])
	})

	t.Run("Variable precedence - query param must NOT overwrite variables", func(t *testing.T) {
		// This test fails if query params can overwrite secure variables.
		// We have two queries:
		// 1. A dropdown that defines 'myvar'
		// 2. A query that uses 'myvar'
		dq := DashboardQuery{
			Content: `
				SELECT 'secure_val'::DROPDOWN AS myvar, 'Secure'::LABEL AS label UNION ALL SELECT 'malicious_val', 'Malicious';
				SELECT getvariable('myvar') AS val;
			`,
			ID: "test-precedence",
		}

		// Secure variable set to 'secure_val'
		variables := map[string]any{"myvar": "secure_val"}
		// Query param tries to set 'myvar' to 'malicious_val'
		queryParams := url.Values{"myvar": []string{"malicious_val"}}

		result, err := QueryDashboard(app, ctx, dq, queryParams, variables)
		assert.NoError(t, err)

		// The second query (result.Sections[1]) should still see 'secure_val'
		assert.Equal(t, 2, len(result.Sections))
		assert.Equal(t, "secure_val", result.Sections[1].Queries[0].Rows[0][0], "Secure variable was overwritten by query parameter!")
	})

	t.Run("Variable precedence - normal query param should still work", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'val1'::DROPDOWN AS myvar, 'Val 1'::LABEL AS label UNION ALL SELECT 'val2', 'Val 2';
				SELECT getvariable('myvar') AS val;
			`,
			ID: "test-normal",
		}

		// No secure variable
		variables := map[string]any{}
		// Query param sets 'myvar' to 'val2'
		queryParams := url.Values{"myvar": []string{"val2"}}

		result, err := QueryDashboard(app, ctx, dq, queryParams, variables)
		assert.NoError(t, err)

		// The second query should see 'val2'
		assert.Equal(t, 2, len(result.Sections))
		assert.Equal(t, "val2", result.Sections[1].Queries[0].Rows[0][0])
	})

	t.Run("Detects unset variables accurately", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT getvariable('already_set') AS v1, getvariable('missing_var1') AS v2;
				SET VARIABLE local_var = 'foo';
				SELECT getvariable('local_var') AS v3, getvariable('missing_var2') AS v4;
			`,
			ID: "test-unset-vars",
		}

		variables := map[string]any{"already_set": "hello"}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, variables)
		assert.NoError(t, err)
		assert.Equal(t, []string{"missing_var1", "missing_var2"}, result.UnsetVariables)
	})

	t.Run("TIMESTAMPTZ support in custom types and standalone columns", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT '2026-08-04 10:00:00+00'::TIMESTAMPTZ::XLINE;
				SELECT
					'2026-08-04 12:00:00+00'::TIMESTAMPTZ::XAXIS AS ts_xaxis,
					10.0::LINECHART AS val;
				SELECT '2026-08-04 10:00:00+00'::TIMESTAMPTZ::YLINE;
				SELECT
					5.0::BARCHART AS bval,
					'2026-08-04 12:00:00+00'::TIMESTAMPTZ::YAXIS AS ts_yaxis;
				SELECT
					'2026-08-04 12:00:00+00'::TIMESTAMPTZ AS standalone_tz;
				SELECT
					'2026-08-04 12:00:00+00'::TIMESTAMPTZ::DATEPICKER AS dp;
				SELECT
					'2026-08-04 12:00:00+00'::TIMESTAMPTZ::RELOAD;
			`,
			ID: "test-timestamptz",
		}

		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.GreaterOrEqual(t, len(result.Sections), 1)

		// First query: linechart with XAXIS (TIMESTAMPTZ) and XLINE (TIMESTAMPTZ)
		q1 := result.Sections[0].Queries[0]
		assert.Equal(t, "linechart", q1.Render.Type)
		assert.Equal(t, "timestamp", q1.Columns[0].Type)
		assert.Equal(t, 1, len(q1.Render.MarkLines))
		assert.False(t, q1.Render.MarkLines[0].IsYaxis)
		assert.Equal(t, int64(1785837600000), q1.Render.MarkLines[0].Value) // 2026-08-04 10:00:00 UTC = 1785837600000 ms

		// Second query: barchartVertical with YAXIS (TIMESTAMPTZ) and YLINE (TIMESTAMPTZ)
		q2 := result.Sections[0].Queries[1]
		assert.Equal(t, "barchartVertical", q2.Render.Type)
		assert.Equal(t, "timestamp", q2.Columns[1].Type)
		assert.Equal(t, 1, len(q2.Render.MarkLines))
		assert.True(t, q2.Render.MarkLines[0].IsYaxis)

		// Third query: standalone TIMESTAMPTZ
		q3 := result.Sections[0].Queries[2]
		assert.Equal(t, "timestamp", q3.Columns[0].Type)

		// Fourth query: DATEPICKER with TIMESTAMPTZ
		q4 := result.Sections[1].Queries[0] // Header section for datepicker
		assert.Equal(t, "datepicker", q4.Render.Type)

		// Reload check
		assert.Equal(t, int64(1785844800000), result.ReloadAt) // 2026-08-04 12:00:00 UTC = 1785844800000 ms
	})

	t.Run("VARCHAR and int in YLINE and XLINE", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Target Category'::YLINE;
				SELECT 10.0::BARCHART AS bval, 'Cat A'::YAXIS AS y;
				SELECT 100::XLINE;
				SELECT 1::XAXIS AS x, 20.0::LINECHART AS val;
			`,
			ID: "test-varchar-yline",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.GreaterOrEqual(t, len(result.Sections), 1)
		q1 := result.Sections[0].Queries[0]
		assert.Equal(t, 1, len(q1.Render.MarkLines))
		assert.True(t, q1.Render.MarkLines[0].IsYaxis)
		assert.Equal(t, "Target Category", q1.Render.MarkLines[0].Value)

		q2 := result.Sections[0].Queries[1]
		assert.Equal(t, 1, len(q2.Render.MarkLines))
		assert.False(t, q2.Render.MarkLines[0].IsYaxis)
		assert.Equal(t, float64(100), q2.Render.MarkLines[0].Value)
	})

	t.Run("Rejects invalid variable names in token variables", func(t *testing.T) {
		dq := DashboardQuery{
			Content: "SELECT 1 AS val",
			ID:      "test-invalid-var-name",
		}
		// Semicolon/SQL injection attempt in var name
		invalidVars := map[string]any{"bad;name": "val"}
		_, err := QueryDashboard(app, ctx, dq, url.Values{}, invalidVars)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid variable name")

		// Name starting with number
		invalidVars2 := map[string]any{"123var": "val"}
		_, err = QueryDashboard(app, ctx, dq, url.Values{}, invalidVars2)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid variable name")
	})

	t.Run("Rejects token variable string exceeding maximum length", func(t *testing.T) {
		dq := DashboardQuery{
			Content: "SELECT 1 AS val",
			ID:      "test-oversized-var",
		}
		oversizedVars := map[string]any{"my_var": strings.Repeat("a", 4097)}
		_, err := QueryDashboard(app, ctx, dq, url.Values{}, oversizedVars)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds maximum allowed length")
	})

	t.Run("Rejects token variable array exceeding maximum count", func(t *testing.T) {
		dq := DashboardQuery{
			Content: "SELECT 1 AS val",
			ID:      "test-oversized-array",
		}
		hugeArray := make([]any, 501)
		for i := range hugeArray {
			hugeArray[i] = "opt"
		}
		oversizedVars := map[string]any{"my_multi_var": hugeArray}
		_, err := QueryDashboard(app, ctx, dq, url.Values{}, oversizedVars)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds maximum allowed count")
	})

	t.Run("Rejects input variable exceeding maximum length in query param", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Enter name'::INPUT AS search_term;
				SELECT getvariable('search_term') AS res;
			`,
			ID: "test-oversized-input-param",
		}
		oversizedParam := url.Values{"search_term": []string{strings.Repeat("a", 4097)}}
		_, err := QueryDashboard(app, ctx, dq, oversizedParam, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds maximum allowed length")
	})

	t.Run("Rejects invalid variable name in dashboard query column", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Enter name'::INPUT AS "invalid-name";
			`,
			ID: "test-invalid-col-name",
		}
		_, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid variable name")
	})

	t.Run("Accepts valid input variable within limit", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Enter name'::INPUT AS search_term;
				SELECT getvariable('search_term') AS res;
			`,
			ID: "test-valid-input-param",
		}
		validParam := url.Values{"search_term": []string{"hello world"}}
		result, err := QueryDashboard(app, ctx, dq, validParam, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(result.Sections))
		assert.Equal(t, "hello world", result.Sections[1].Queries[0].Rows[0][0])
	})

	t.Run("Defaults unset input variable to empty string and does not flag as unset", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Enter name'::INPUT AS search_term;
				SELECT getvariable('search_term') AS res;
			`,
			ID: "test-unset-input-default",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(result.Sections))
		assert.Equal(t, "", result.Sections[1].Queries[0].Rows[0][0])
		assert.Empty(t, result.UnsetVariables)
	})

	t.Run("Section and Label with Subtitle", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'My Section'::SECTION, 'This is my section'::SUBTITLE;
				SELECT 'My Label'::LABEL, 'Explanation for chart'::SUBTITLE;
				SELECT 1::XAXIS, 10::LINECHART;
			`,
			ID: "test-section-label-subtitle",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(result.Sections))

		// Check Section Title and Subtitle
		assert.Equal(t, "header", result.Sections[0].Type)
		assert.NotNil(t, result.Sections[0].Title)
		assert.Equal(t, "My Section", *result.Sections[0].Title)
		assert.NotNil(t, result.Sections[0].Subtitle)
		assert.Equal(t, "This is my section", *result.Sections[0].Subtitle)

		// Check Render Label and Subtitle on content query
		assert.Equal(t, "content", result.Sections[1].Type)
		assert.Equal(t, 1, len(result.Sections[1].Queries))
		q := result.Sections[1].Queries[0]
		assert.Equal(t, "linechart", q.Render.Type)
		assert.NotNil(t, q.Render.Label)
		assert.Equal(t, "My Label", *q.Render.Label)
		assert.NotNil(t, q.Render.Subtitle)
		assert.Equal(t, "Explanation for chart", *q.Render.Subtitle)
	})

	t.Run("Section and Label Subtitle with links", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Overview'::SECTION, 'Check docs at https://example.com/docs'::SUBTITLE;
				SELECT 'Active Users'::LABEL, 'Source: [User API](https://api.example.com/users)'::SUBTITLE;
				SELECT 42;
			`,
			ID: "test-subtitle-with-links",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(result.Sections))
		assert.NotNil(t, result.Sections[0].Subtitle)
		assert.Equal(t, "Check docs at https://example.com/docs", *result.Sections[0].Subtitle)
		assert.NotNil(t, result.Sections[1].Queries[0].Render.Subtitle)
		assert.Equal(t, "Source: [User API](https://api.example.com/users)", *result.Sections[1].Queries[0].Render.Subtitle)
	})

	t.Run("Section and Label with reversed column order for Subtitle", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'This is my section'::SUBTITLE, 'My Section'::SECTION;
				SELECT 'Explanation for chart'::SUBTITLE, 'My Label'::LABEL;
				SELECT 42;
			`,
			ID: "test-subtitle-order",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(result.Sections))

		// Check Section Title and Subtitle
		assert.NotNil(t, result.Sections[0].Title)
		assert.Equal(t, "My Section", *result.Sections[0].Title)
		assert.NotNil(t, result.Sections[0].Subtitle)
		assert.Equal(t, "This is my section", *result.Sections[0].Subtitle)

		// Check Render Label and Subtitle on value query
		q := result.Sections[1].Queries[0]
		assert.Equal(t, "value", q.Render.Type)
		assert.NotNil(t, q.Render.Label)
		assert.Equal(t, "My Label", *q.Render.Label)
		assert.NotNil(t, q.Render.Subtitle)
		assert.Equal(t, "This is my section", *result.Sections[0].Subtitle)
	})

	t.Run("Section and Label with Tooltip", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'My Section'::SECTION, 'Info about section'::TOOLTIP;
				SELECT 'My Label'::LABEL, 'Tooltip details'::TOOLTIP;
				SELECT 1::XAXIS, 10::LINECHART;
			`,
			ID: "test-section-label-tooltip",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(result.Sections))

		// Check Section Title and Tooltip
		assert.Equal(t, "header", result.Sections[0].Type)
		assert.NotNil(t, result.Sections[0].Title)
		assert.Equal(t, "My Section", *result.Sections[0].Title)
		assert.NotNil(t, result.Sections[0].Tooltip)
		assert.Equal(t, "Info about section", *result.Sections[0].Tooltip)
		assert.Nil(t, result.Sections[0].Subtitle)

		// Check Render Label and Tooltip on linechart query
		assert.Equal(t, "content", result.Sections[1].Type)
		assert.Equal(t, 1, len(result.Sections[1].Queries))
		q := result.Sections[1].Queries[0]
		assert.Equal(t, "linechart", q.Render.Type)
		assert.NotNil(t, q.Render.Label)
		assert.Equal(t, "My Label", *q.Render.Label)
		assert.NotNil(t, q.Render.Tooltip)
		assert.Equal(t, "Tooltip details", *q.Render.Tooltip)
		assert.Nil(t, q.Render.Subtitle)
	})

	t.Run("Section and Label with Subtitle and Tooltip with markdown links", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Overview'::SECTION, 'Section subtitle'::SUBTITLE, 'Section info with [link](https://example.com)'::TOOLTIP;
				SELECT 'Metrics'::LABEL, 'Metric subtitle'::SUBTITLE, 'Detailed documentation at [docs](https://docs.example.com)'::TOOLTIP;
				SELECT 42;
			`,
			ID: "test-subtitle-tooltip-links",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(result.Sections))

		assert.NotNil(t, result.Sections[0].Title)
		assert.Equal(t, "Overview", *result.Sections[0].Title)
		assert.NotNil(t, result.Sections[0].Subtitle)
		assert.Equal(t, "Section subtitle", *result.Sections[0].Subtitle)
		assert.NotNil(t, result.Sections[0].Tooltip)
		assert.Equal(t, "Section info with [link](https://example.com)", *result.Sections[0].Tooltip)

		q := result.Sections[1].Queries[0]
		assert.Equal(t, "value", q.Render.Type)
		assert.NotNil(t, q.Render.Label)
		assert.Equal(t, "Metrics", *q.Render.Label)
		assert.NotNil(t, q.Render.Subtitle)
		assert.Equal(t, "Metric subtitle", *q.Render.Subtitle)
		assert.NotNil(t, q.Render.Tooltip)
		assert.Equal(t, "Detailed documentation at [docs](https://docs.example.com)", *q.Render.Tooltip)
	})

	t.Run("Card with separate TOOLTIP query", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Card Label'::LABEL;
				SELECT 'Separate tooltip text'::TOOLTIP;
				SELECT 100;
			`,
			ID: "test-separate-tooltip",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		q := result.Sections[0].Queries[0]
		assert.NotNil(t, q.Render.Label)
		assert.Equal(t, "Card Label", *q.Render.Label)
		assert.NotNil(t, q.Render.Tooltip)
		assert.Equal(t, "Separate tooltip text", *q.Render.Tooltip)
	})

	t.Run("Section and Label with Class", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'My Section'::SECTION, 'my-section-class'::CLASS;
				SELECT 'My Label'::LABEL, 'featured-card,  highlighted-card '::CLASS;
				SELECT 42;
			`,
			ID: "test-section-label-class",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(result.Sections))

		// Check Section Title and Class
		assert.Equal(t, "header", result.Sections[0].Type)
		assert.NotNil(t, result.Sections[0].Title)
		assert.Equal(t, "My Section", *result.Sections[0].Title)
		assert.Nil(t, result.Sections[0].Subtitle)
		assert.NotNil(t, result.Sections[0].Class)
		assert.Equal(t, "my-section-class", *result.Sections[0].Class)

		// Check Render Label and Class on value query
		q := result.Sections[1].Queries[0]
		assert.Equal(t, "value", q.Render.Type)
		assert.NotNil(t, q.Render.Label)
		assert.Equal(t, "My Label", *q.Render.Label)
		assert.Nil(t, q.Render.Subtitle)
		assert.NotNil(t, q.Render.Class)
		assert.Equal(t, "featured-card highlighted-card", *q.Render.Class)
	})

	t.Run("Section and Label with Subtitle and Class in arbitrary column order", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'custom-sec-1, custom-sec-2'::CLASS, 'Sec Sub'::SUBTITLE, 'Sec Title'::SECTION;
				SELECT 'card-c1, card-c2'::CLASS, 'Card Title'::LABEL, 'Card Sub'::SUBTITLE;
				SELECT 100;
			`,
			ID: "test-arbitrary-column-order-class",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(result.Sections))

		// Check Section
		assert.NotNil(t, result.Sections[0].Title)
		assert.Equal(t, "Sec Title", *result.Sections[0].Title)
		assert.NotNil(t, result.Sections[0].Subtitle)
		assert.Equal(t, "Sec Sub", *result.Sections[0].Subtitle)
		assert.NotNil(t, result.Sections[0].Class)
		assert.Equal(t, "custom-sec-1 custom-sec-2", *result.Sections[0].Class)

		// Check Render
		q := result.Sections[1].Queries[0]
		assert.NotNil(t, q.Render.Label)
		assert.Equal(t, "Card Title", *q.Render.Label)
		assert.NotNil(t, q.Render.Subtitle)
		assert.Equal(t, "Card Sub", *q.Render.Subtitle)
		assert.NotNil(t, q.Render.Class)
		assert.Equal(t, "card-c1 card-c2", *q.Render.Class)
	})

	t.Run("Empty Section Title with Class", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT ''::SECTION, 'empty-title-sec'::CLASS;
				SELECT 1;
			`,
			ID: "test-empty-section-class",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(result.Sections))

		assert.Nil(t, result.Sections[0].Title)
		assert.NotNil(t, result.Sections[0].Class)
		assert.Equal(t, "empty-title-sec", *result.Sections[0].Class)
	})

	t.Run("Whitespace-only Class results in nil Class", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Title'::SECTION, '   ,   '::CLASS;
				SELECT 'Label'::LABEL, '   '::CLASS;
				SELECT 1;
			`,
			ID: "test-whitespace-class",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(result.Sections))

		assert.Nil(t, result.Sections[0].Class)
		assert.Nil(t, result.Sections[1].Queries[0].Render.Class)
	})

	t.Run("Card with Class without Label", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'my-standalone-card-class'::CLASS;
				SELECT 42 AS "Total Users";
			`,
			ID: "test-card-class-without-label",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 1, len(result.Sections[0].Queries))

		q := result.Sections[0].Queries[0]
		assert.Equal(t, "value", q.Render.Type)
		assert.Nil(t, q.Render.Label)
		assert.Nil(t, q.Render.Subtitle)
		assert.NotNil(t, q.Render.Class)
		assert.Equal(t, "my-standalone-card-class", *q.Render.Class)
	})

	t.Run("Separate Label and Class queries for Card", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Active Users'::LABEL;
				SELECT 'card-border-green, shadow-lg'::CLASS;
				SELECT 100;
			`,
			ID: "test-separate-label-and-class",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 1, len(result.Sections[0].Queries))

		q := result.Sections[0].Queries[0]
		assert.Equal(t, "value", q.Render.Type)
		assert.NotNil(t, q.Render.Label)
		assert.Equal(t, "Active Users", *q.Render.Label)
		assert.Nil(t, q.Render.Subtitle)
		assert.NotNil(t, q.Render.Class)
		assert.Equal(t, "card-border-green shadow-lg", *q.Render.Class)
	})

	t.Run("Separate Class and Label queries for Card in reverse order", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'reverse-order-class'::CLASS;
				SELECT 'Reversed Label'::LABEL;
				SELECT 200;
			`,
			ID: "test-reverse-class-label-order",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 1, len(result.Sections[0].Queries))

		q := result.Sections[0].Queries[0]
		assert.NotNil(t, q.Render.Label)
		assert.Equal(t, "Reversed Label", *q.Render.Label)
		assert.NotNil(t, q.Render.Class)
		assert.Equal(t, "reverse-order-class", *q.Render.Class)
	})

	t.Run("Separate Class and Subtitle queries without Label", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'custom-class'::CLASS, 'Explanation without label'::SUBTITLE;
				SELECT 300;
			`,
			ID: "test-class-subtitle-without-label",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 1, len(result.Sections[0].Queries))

		q := result.Sections[0].Queries[0]
		assert.Nil(t, q.Render.Label)
		assert.NotNil(t, q.Render.Subtitle)
		assert.Equal(t, "Explanation without label", *q.Render.Subtitle)
		assert.NotNil(t, q.Render.Class)
		assert.Equal(t, "custom-class", *q.Render.Class)
	})

	t.Run("Separate Class before Section query", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'separate-sec-class'::CLASS;
				SELECT 'My Section'::SECTION;
				SELECT 400;
			`,
			ID: "test-separate-class-before-section",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(result.Sections))

		// Section gets the class
		assert.NotNil(t, result.Sections[0].Title)
		assert.Equal(t, "My Section", *result.Sections[0].Title)
		assert.NotNil(t, result.Sections[0].Class)
		assert.Equal(t, "separate-sec-class", *result.Sections[0].Class)

		// The card does not inherit the section's class
		q := result.Sections[1].Queries[0]
		assert.Nil(t, q.Render.Class)
	})


	t.Run("Struct column type", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `SELECT {'name': 'Alice', 'age': 30, 'created': '2026-01-01'::DATE, 'active': true} AS user_info;`,
			ID:      "test-struct",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		q := result.Sections[0].Queries[0]
		assert.Equal(t, "struct", q.Columns[0].Type)
		assert.Equal(t, "value", q.Render.Type)
		t.Logf("Query columns: %+v", q.Columns)
		t.Logf("Query rows: %+v", q.Rows)
	})

	t.Run("Map column type", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `SELECT map(['k1', 'k2'], [10, 20]) AS my_map;`,
			ID:      "test-map",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		q := result.Sections[0].Queries[0]
		assert.Equal(t, "object", q.Columns[0].Type)
		assert.Equal(t, "value", q.Render.Type)
		assert.Equal(t, map[string]any{"k1": int32(10), "k2": int32(20)}, q.Rows[0][0])
	})

	t.Run("JSON object column type", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `SELECT '{"name": "Bob", "count": 5}'::JSON AS my_json;`,
			ID:      "test-json",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		q := result.Sections[0].Queries[0]
		assert.Equal(t, "object", q.Columns[0].Type)
		assert.Equal(t, "value", q.Render.Type)
		assert.Equal(t, "Bob", q.Rows[0][0].(map[string]any)["name"])
	})

	t.Run("JSON array column type", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `SELECT '[1, 2, 3]'::JSON AS my_json_arr;`,
			ID:      "test-json-arr",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		q := result.Sections[0].Queries[0]
		assert.Equal(t, "array", q.Columns[0].Type)
		assert.Equal(t, "value", q.Render.Type)
		assert.Equal(t, []any{float64(1), float64(2), float64(3)}, q.Rows[0][0])
	})

	t.Run("Footer link without custom text", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `SELECT 'https://example.com'::FOOTER_LINK`,
			ID:      "test-footer-link-default",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.NotNil(t, result.FooterLink)
		assert.Equal(t, "https://example.com", *result.FooterLink)
		assert.Nil(t, result.FooterLinkText)
	})

	t.Run("Footer link with custom text using AS alias", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `SELECT 'https://example.com'::FOOTER_LINK AS "my custom text"`,
			ID:      "test-footer-link-custom-text",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.NotNil(t, result.FooterLink)
		assert.Equal(t, "https://example.com", *result.FooterLink)
		assert.NotNil(t, result.FooterLinkText)
		assert.Equal(t, "my custom text", *result.FooterLinkText)
	})

	t.Run("Charts with COLOR and no CATEGORY using VALUES", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
SELECT 'Fruit Sales'::LABEL;
SELECT
  fruit::XAXIS,
  sales::BARCHART,
  color::COLOR
FROM (VALUES
  ('Apples', 45, '#ef4444'),
  ('Bananas', 80, '#eab308'),
  ('Blueberries', 30, '#3b82f6'),
  ('Kiwis', 55, '#22c55e')
) AS t(fruit, sales, color);

SELECT 'Project Velocity'::LABEL;
SELECT
  x::XAXIS,
  y::SCATTERPLOT,
  color::COLOR
FROM (VALUES
  (10, 25, '#ef4444'),
  (20, 45, '#eab308'),
  (30, 15, '#3b82f6'),
  (40, 60, '#22c55e')
) AS t(x, y, color);

SELECT 'Server Latency'::LABEL;
SELECT
  time_val::XAXIS,
  latency::LINECHART,
  color::COLOR
FROM (VALUES
  ('2026-01-01'::DATE, 10, '#ef4444'),
  ('2026-01-02'::DATE, 25, '#eab308'),
  ('2026-01-03'::DATE, 18, '#3b82f6'),
  ('2026-01-04'::DATE, 30, '#22c55e')
) AS t(time_val, latency, color);
`,
			ID: "test-charts-color",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 3, len(result.Sections[0].Queries))

		// Bar chart
		qBar := result.Sections[0].Queries[0]
		assert.Equal(t, "barchartHorizontal", qBar.Render.Type)
		assert.Equal(t, "index", qBar.Columns[0].Tag)
		assert.Equal(t, "value", qBar.Columns[1].Tag)
		assert.Equal(t, "color", qBar.Columns[2].Tag)
		assert.Equal(t, 4, len(qBar.Rows))

		// Scatter plot
		qScatter := result.Sections[0].Queries[1]
		assert.Equal(t, "scatterplot", qScatter.Render.Type)
		assert.Equal(t, "index", qScatter.Columns[0].Tag)
		assert.Equal(t, "value", qScatter.Columns[1].Tag)
		assert.Equal(t, "color", qScatter.Columns[2].Tag)
		assert.Equal(t, 4, len(qScatter.Rows))

		// Line chart
		qLine := result.Sections[0].Queries[2]
		assert.Equal(t, "linechart", qLine.Render.Type)
		assert.Equal(t, "index", qLine.Columns[0].Tag)
		assert.Equal(t, "value", qLine.Columns[1].Tag)
		assert.Equal(t, "color", qLine.Columns[2].Tag)
		assert.Equal(t, 4, len(qLine.Rows))
	})

	t.Run("Single CSS query", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `SELECT 'body { background-color: #fafafa; }'::CSS;`,
			ID:      "test-css-single",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.NotNil(t, result.CSS)
		assert.Equal(t, "body { background-color: #fafafa; }", *result.CSS)
		assert.Equal(t, 0, len(result.Sections))
	})

	t.Run("Multiple CSS queries in order", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
SELECT 'body { color: red; }'::CSS;
SELECT 'h1 { color: blue; }'::CSS;
SELECT 'body { color: green; }'::CSS;
`,
			ID: "test-css-multiple",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.NotNil(t, result.CSS)
		expected := "body { color: red; }\nh1 { color: blue; }\nbody { color: green; }"
		assert.Equal(t, expected, *result.CSS)
		assert.Equal(t, 0, len(result.Sections))
	})

	t.Run("CSS queries anywhere in dashboard SQL", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
SELECT 'body { margin: 0; }'::CSS;

SELECT 'Overview'::SECTION;

SELECT 'Total'::LABEL;
SELECT '.card { padding: 16px; }'::CSS;
SELECT 42 AS count;

SELECT '.footer { opacity: 0.8; }'::CSS;
`,
			ID: "test-css-anywhere",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.NotNil(t, result.CSS)
		expected := "body { margin: 0; }\n.card { padding: 16px; }\n.footer { opacity: 0.8; }"
		assert.Equal(t, expected, *result.CSS)

		// Assert section and queries are intact and LABEL is not consumed by intermediate CSS query
		assert.Equal(t, 2, len(result.Sections))
		assert.Equal(t, "Overview", *result.Sections[0].Title)
		assert.Equal(t, 1, len(result.Sections[1].Queries))
		q := result.Sections[1].Queries[0]
		assert.NotNil(t, q.Render.Label)
		assert.Equal(t, "Total", *q.Render.Label)
		assert.Equal(t, int32(42), q.Rows[0][0])
	})

	t.Run("CSS with UNION ALL multiple rows", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
SELECT 'div { color: red; }'::CSS
UNION ALL
SELECT 'div { color: blue; }'::CSS;
`,
			ID: "test-css-union",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.NotNil(t, result.CSS)
		expected := "div { color: red; }\ndiv { color: blue; }"
		assert.Equal(t, expected, *result.CSS)
	})

	t.Run("CSS query with 0 rows does not set result.CSS", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `SELECT 'body { color: red; }'::CSS WHERE false;`,
			ID:      "test-css-empty",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Nil(t, result.CSS)
		assert.Equal(t, 0, len(result.Sections))
	})

	t.Run("CSS in conditionally hidden section still applies", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
SELECT 'Hidden'::SECTION WHERE false;
SELECT 'body { color: purple; }'::CSS;
SELECT 100 AS val;
`,
			ID: "test-css-hidden-section",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.NotNil(t, result.CSS)
		assert.Equal(t, "body { color: purple; }", *result.CSS)
		// Section should remain hidden
		if len(result.Sections) > 0 {
			assert.Equal(t, 0, len(result.Sections[0].Queries))
		}
	})

	t.Run("CSS sanitizes closing style tags and drops non-CSS markup", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `SELECT '</style><script>alert(1)</script>'::CSS;`,
			ID:      "test-css-sanitization",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Nil(t, result.CSS)

		dqInString := DashboardQuery{
			Content: `SELECT '.card { content: "</style><script>alert(1)</script>"; }'::CSS;`,
			ID:      "test-css-sanitization-string",
		}
		result2, err := QueryDashboard(app, ctx, dqInString, url.Values{}, nil)
		assert.NoError(t, err)
		assert.NotNil(t, result2.CSS)
		assert.Equal(t, `.card { content: "<\/style><script>alert(1)</script>"; }`, *result2.CSS)
	})

	t.Run("Card with LINK in same SELECT as LABEL", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
SELECT 'User Metrics'::LABEL, 'https://example.com/metrics'::LINK;
SELECT 1234 AS users;
`,
			ID: "test-card-link-with-label",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 1, len(result.Sections[0].Queries))
		query := result.Sections[0].Queries[0]
		assert.NotNil(t, query.Render.Label)
		assert.Equal(t, "User Metrics", *query.Render.Label)
		assert.NotNil(t, query.Render.Link)
		assert.Equal(t, "https://example.com/metrics", *query.Render.Link)
		assert.False(t, query.Render.LinkNewTab)
	})

	t.Run("Card with LINK_NEWTAB in same SELECT as LABEL", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
SELECT 'External Docs'::LABEL, 'https://example.com/docs'::LINK_NEWTAB;
SELECT 'Documentation' AS info;
`,
			ID: "test-card-link-newtab-with-label",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 1, len(result.Sections[0].Queries))
		query := result.Sections[0].Queries[0]
		assert.NotNil(t, query.Render.Label)
		assert.Equal(t, "External Docs", *query.Render.Label)
		assert.NotNil(t, query.Render.Link)
		assert.Equal(t, "https://example.com/docs", *query.Render.Link)
		assert.True(t, query.Render.LinkNewTab)
	})

	t.Run("Card with LINK without LABEL", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
SELECT '/dashboard/sub'::LINK;
SELECT 42 AS value;
`,
			ID: "test-card-link-without-label",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 1, len(result.Sections[0].Queries))
		query := result.Sections[0].Queries[0]
		assert.Nil(t, query.Render.Label)
		assert.NotNil(t, query.Render.Link)
		assert.Equal(t, "/dashboard/sub", *query.Render.Link)
		assert.False(t, query.Render.LinkNewTab)
	})

	t.Run("Card with LINK_NEWTAB without LABEL", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
SELECT 'https://example.com/newtab'::LINK_NEWTAB;
SELECT 99 AS count;
`,
			ID: "test-card-link-newtab-without-label",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 1, len(result.Sections[0].Queries))
		query := result.Sections[0].Queries[0]
		assert.Nil(t, query.Render.Label)
		assert.NotNil(t, query.Render.Link)
		assert.Equal(t, "https://example.com/newtab", *query.Render.Link)
		assert.True(t, query.Render.LinkNewTab)
	})

	t.Run("Card with separate LABEL and LINK queries", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
SELECT 'Card Title'::LABEL;
SELECT 'https://example.com/card'::LINK;
SELECT 50 AS val;
`,
			ID: "test-separate-label-and-link",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 1, len(result.Sections[0].Queries))
		query := result.Sections[0].Queries[0]
		assert.NotNil(t, query.Render.Label)
		assert.Equal(t, "Card Title", *query.Render.Label)
		assert.NotNil(t, query.Render.Link)
		assert.Equal(t, "https://example.com/card", *query.Render.Link)
		assert.False(t, query.Render.LinkNewTab)
	})

	t.Run("Card with LABEL, SUBTITLE, CLASS, and LINK in same query", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
SELECT 'my-custom-card'::CLASS, 'Clickable Card'::LABEL, 'Card description'::SUBTITLE, 'https://example.com/target'::LINK_NEWTAB;
SELECT 777 AS lucky;
`,
			ID: "test-all-card-tags",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 1, len(result.Sections[0].Queries))
		query := result.Sections[0].Queries[0]
		assert.NotNil(t, query.Render.Label)
		assert.Equal(t, "Clickable Card", *query.Render.Label)
		assert.NotNil(t, query.Render.Subtitle)
		assert.Equal(t, "Card description", *query.Render.Subtitle)
		assert.NotNil(t, query.Render.Class)
		assert.Equal(t, "my-custom-card", *query.Render.Class)
		assert.NotNil(t, query.Render.Link)
		assert.Equal(t, "https://example.com/target", *query.Render.Link)
		assert.True(t, query.Render.LinkNewTab)
	})

	t.Run("FLOAT values in custom types and plain columns", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
SELECT 0.33::FLOAT::YLINE, 'Target'::LABEL;
SELECT 'point'::YAXIS, col0::CATEGORY, col1::FLOAT::BARCHART_STACKED_PERCENT
FROM (
  VALUES
  ('A', 0.33),
  ('B', 0.67)
);
SELECT 0.33::FLOAT::GAUGE_PERCENT, [0.0::FLOAT, 0.33::FLOAT, 0.67::FLOAT, 1.0::FLOAT]::RANGE;
SELECT 0.33::FLOAT AS plain_float, 'NaN'::FLOAT AS nan_float, 'Infinity'::FLOAT AS inf_float, 'NaN'::DOUBLE AS nan_double, 'Infinity'::DOUBLE AS inf_double;
`,
			ID: "test-float-precision",
		}
		result, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(result.Sections))
		assert.Equal(t, 3, len(result.Sections[0].Queries))

		// 1. Stacked percent barchart with YLINE
		barQuery := result.Sections[0].Queries[0]
		assert.Equal(t, "barchartVerticalStacked", barQuery.Render.Type)
		assert.Equal(t, 0.33, barQuery.Rows[0][2])
		assert.Equal(t, 0.67, barQuery.Rows[1][2])
		assert.Equal(t, 1, len(barQuery.Render.MarkLines))
		assert.Equal(t, 0.33, barQuery.Render.MarkLines[0].Value)

		// 2. Gauge with FLOAT range
		gaugeQuery := result.Sections[0].Queries[1]
		assert.Equal(t, "gauge", gaugeQuery.Render.Type)
		assert.Equal(t, 0.33, gaugeQuery.Rows[0][0])
		assert.Equal(t, 3, len(gaugeQuery.Render.GaugeCategories))
		assert.Equal(t, 0.0, gaugeQuery.Render.GaugeCategories[0].From)
		assert.Equal(t, 0.33, gaugeQuery.Render.GaugeCategories[0].To)
		assert.Equal(t, 0.33, gaugeQuery.Render.GaugeCategories[1].From)
		assert.Equal(t, 0.67, gaugeQuery.Render.GaugeCategories[1].To)
		assert.Equal(t, 0.67, gaugeQuery.Render.GaugeCategories[2].From)
		assert.Equal(t, 1.0, gaugeQuery.Render.GaugeCategories[2].To)

		// 3. Plain FLOAT and NaN/Inf handling
		tableQuery := result.Sections[0].Queries[2]
		assert.Equal(t, 0.33, tableQuery.Rows[0][0])
		assert.Nil(t, tableQuery.Rows[0][1])
		assert.Nil(t, tableQuery.Rows[0][2])
		assert.Nil(t, tableQuery.Rows[0][3])
		assert.Nil(t, tableQuery.Rows[0][4])
	})

	t.Run("SET VARIABLE defaults for DROPDOWN_MULTI, DROPDOWN, and INPUT", func(t *testing.T) {
		// 1. DROPDOWN_MULTI with empty default []
		dqMultiEmpty := DashboardQuery{
			Content: `
				SET VARIABLE category = [];
				SELECT 'a'::DROPDOWN_MULTI AS category UNION ALL SELECT 'b';
				SELECT getvariable('category') AS selected;
			`,
			ID: "test-multi-empty",
		}
		res, err := QueryDashboard(app, ctx, dqMultiEmpty, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(res.Sections))
		assert.Equal(t, []string{}, res.Sections[0].Queries[0].Render.DefaultValue)
		assert.Equal(t, "", res.Sections[1].Queries[0].Rows[0][0])

		// Overriding with queryParams selects 'a'
		resOverride, err := QueryDashboard(app, ctx, dqMultiEmpty, url.Values{"category": []string{"a"}}, nil)
		assert.NoError(t, err)
		assert.Equal(t, []string{}, resOverride.Sections[0].Queries[0].Render.DefaultValue)
		assert.Equal(t, "a", resOverride.Sections[1].Queries[0].Rows[0][0])

		// 2. DROPDOWN_MULTI with subset default ['b', 'c', 'invalid']
		dqMultiSubset := DashboardQuery{
			Content: `
				SET VARIABLE category = ['b', 'c', 'invalid'];
				SELECT 'a'::DROPDOWN_MULTI AS category UNION ALL SELECT 'b' UNION ALL SELECT 'c';
				SELECT getvariable('category') AS selected;
			`,
			ID: "test-multi-subset",
		}
		resSubset, err := QueryDashboard(app, ctx, dqMultiSubset, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, []string{"b", "c"}, resSubset.Sections[0].Queries[0].Render.DefaultValue)
		assert.Equal(t, "b, c", resSubset.Sections[1].Queries[0].Rows[0][0])

		// 3. Single DROPDOWN with SET VARIABLE default
		dqSingle := DashboardQuery{
			Content: `
				SET VARIABLE my_drop = 'val2';
				SELECT 'val1'::DROPDOWN AS my_drop UNION ALL SELECT 'val2';
				SELECT getvariable('my_drop') AS selected;
			`,
			ID: "test-single-default",
		}
		resSingle, err := QueryDashboard(app, ctx, dqSingle, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, "val2", resSingle.Sections[0].Queries[0].Render.DefaultValue)
		assert.Equal(t, "val2", resSingle.Sections[1].Queries[0].Rows[0][0])

		// Overriding single DROPDOWN with queryParams
		resSingleOverride, err := QueryDashboard(app, ctx, dqSingle, url.Values{"my_drop": []string{"val1"}}, nil)
		assert.NoError(t, err)
		assert.Equal(t, "val2", resSingleOverride.Sections[0].Queries[0].Render.DefaultValue)
		assert.Equal(t, "val1", resSingleOverride.Sections[1].Queries[0].Rows[0][0])

		// 4. INPUT with SET VARIABLE default
		dqInput := DashboardQuery{
			Content: `
				SET VARIABLE search = 'initial query';
				SELECT 'Type here...'::INPUT AS search;
				SELECT getvariable('search') AS search_val;
			`,
			ID: "test-input-default",
		}
		resInput, err := QueryDashboard(app, ctx, dqInput, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, "initial query", resInput.Sections[0].Queries[0].Render.DefaultValue)
		assert.Equal(t, "initial query", resInput.Sections[1].Queries[0].Rows[0][0])

		// Clearing INPUT via empty query param overrides the SET VARIABLE default
		resInputCleared, err := QueryDashboard(app, ctx, dqInput, url.Values{"search": []string{""}}, nil)
		assert.NoError(t, err)
		assert.Equal(t, "initial query", resInputCleared.Sections[0].Queries[0].Render.DefaultValue)
		assert.Equal(t, "", resInputCleared.Sections[1].Queries[0].Rows[0][0])
	})

	t.Run("_shaper_render_mode built-in variable", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT getvariable('_shaper_render_mode') AS mode;
			`,
			ID: "test-render-mode",
		}

		// Default is interactive and not reported as unset
		res, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Empty(t, res.UnsetVariables)
		assert.Equal(t, "interactive", res.Sections[0].Queries[0].Rows[0][0])

		// Explicit pdf mode via variables
		resPdf, err := QueryDashboard(app, ctx, dq, url.Values{}, map[string]any{RenderModeVarName: "pdf"})
		assert.NoError(t, err)
		assert.Empty(t, resPdf.UnsetVariables)
		assert.Equal(t, "pdf", resPdf.Sections[0].Queries[0].Rows[0][0])

		// Cannot be overridden by URL query params or dropdown named _shaper_render_mode
		dqOverride := DashboardQuery{
			Content: `
				SELECT 'interactive'::DROPDOWN AS _shaper_render_mode UNION ALL SELECT 'pdf';
				SELECT getvariable('_shaper_render_mode') AS mode;
			`,
			ID: "test-render-mode-protected",
		}
		resProtected, err := QueryDashboard(app, ctx, dqOverride, url.Values{"_shaper_render_mode": []string{"pdf"}}, nil)
		assert.NoError(t, err)
		assert.Empty(t, resProtected.UnsetVariables)
		assert.Equal(t, "interactive", resProtected.Sections[1].Queries[0].Rows[0][0])

		// Conditional date formatting based on _shaper_render_mode
		dqDate := DashboardQuery{
			Content: `
				SELECT strftime(DATE '2026-12-01', CASE WHEN getvariable('_shaper_render_mode') = 'pdf' THEN '%Y-%m-%d' ELSE getvariable('date_fmt') END) AS formatted;
			`,
			ID: "test-render-mode-date",
		}
		resScreenDate, err := QueryDashboard(app, ctx, dqDate, url.Values{}, map[string]any{"date_fmt": "%d.%m.%Y"})
		assert.NoError(t, err)
		assert.Equal(t, "01.12.2026", resScreenDate.Sections[0].Queries[0].Rows[0][0])

		resPdfDate, err := QueryDashboard(app, ctx, dqDate, url.Values{}, map[string]any{"date_fmt": "%d.%m.%Y", RenderModeVarName: "pdf"})
		assert.NoError(t, err)
		assert.Equal(t, "2026-12-01", resPdfDate.Sections[0].Queries[0].Rows[0][0])
	})

	t.Run("Tabs - top-level basic, default variable, switching, and multiple sections", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Sales Dashboard'::SECTION;
				SELECT 'Overview'::TAB;
				SELECT 100 AS "Orders";
				SELECT 'Details'::SECTION;
				SELECT getvariable('current_tab') AS active_tab;
				SELECT 'Revenue'::TAB;
				SELECT 200 AS "Revenue";
			`,
			ID: "test-tabs-basic",
		}

		// Default selects first tab ('Overview')
		res, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Empty(t, res.UnsetVariables)
		assert.Equal(t, 2, len(res.Sections))
		assert.Equal(t, "header", res.Sections[0].Type)
		tabSec := res.Sections[1]
		assert.Equal(t, "tabs", tabSec.Type)
		assert.True(t, tabSec.IsTopLevel)
		assert.Equal(t, "current_tab", tabSec.Variable)
		assert.Equal(t, "Overview", tabSec.ActiveTab)
		assert.Equal(t, 2, len(tabSec.Tabs))
		assert.Equal(t, "Overview", tabSec.Tabs[0].Value)
		assert.Equal(t, "Revenue", tabSec.Tabs[1].Value)
		// Overview has 3 inner sections: content(100), header('Details'), content('Overview')
		assert.Equal(t, 3, len(tabSec.Sections))
		assert.Equal(t, int32(100), tabSec.Sections[0].Queries[0].Rows[0][0])
		assert.Equal(t, "Details", *tabSec.Sections[1].Title)
		assert.Equal(t, "Overview", tabSec.Sections[2].Queries[0].Rows[0][0])

		// Switch to 'Revenue' via URL param
		resRev, err := QueryDashboard(app, ctx, dq, url.Values{"current_tab": []string{"Revenue"}}, nil)
		assert.NoError(t, err)
		assert.Empty(t, resRev.UnsetVariables)
		tabSecRev := resRev.Sections[1]
		assert.Equal(t, "Revenue", tabSecRev.ActiveTab)
		assert.Equal(t, 2, len(tabSecRev.Tabs))
		assert.Equal(t, 1, len(tabSecRev.Sections))
		assert.Equal(t, int32(200), tabSecRev.Sections[0].Queries[0].Rows[0][0])
	})

	t.Run("Tabs - skips inactive tab side effects and queries, and hidden section side effects", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Hidden'::SECTION WHERE FALSE;
				CREATE TEMP TABLE shared_tmp AS (SELECT 999 AS v);
				SET VARIABLE hidden_var = 'nope';
				SELECT * FROM nonexistent_table_in_hidden_section;

				SELECT 'Tab A'::TAB AS view;
				CREATE TEMP TABLE shared_tmp AS (SELECT 1 AS v);
				SELECT v FROM shared_tmp;

				SELECT 'Tab B'::TAB AS view;
				CREATE TEMP TABLE shared_tmp AS (SELECT 2 AS v);
				SELECT * FROM nonexistent_table_in_tab_b;
				SELECT v FROM shared_tmp;
			`,
			ID: "test-tabs-skip-side-effects",
		}

		// Tab A active: hidden section's shared_tmp and Tab B's shared_tmp + nonexistent table are skipped
		resA, err := QueryDashboard(app, ctx, dq, url.Values{"view": []string{"Tab A"}}, nil)
		assert.NoError(t, err)
		assert.Empty(t, resA.UnsetVariables)
		var tabSec *Section
		for i := range resA.Sections {
			if resA.Sections[i].Type == "tabs" {
				tabSec = &resA.Sections[i]
				break
			}
		}
		assert.NotNil(t, tabSec)
		assert.Equal(t, "Tab A", tabSec.ActiveTab)
		assert.Equal(t, int32(1), tabSec.Sections[0].Queries[0].Rows[0][0])
	})

	t.Run("Tabs - fallback to first tab on unknown URL param or SET VARIABLE, but not JWT", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Alpha'::TAB AS my_tab;
				SELECT 'alpha_val' AS val, getvariable('my_tab') AS tab_var;
				SELECT 'Beta'::TAB AS my_tab;
				SELECT 'beta_val' AS val;
			`,
			ID: "test-tabs-fallback",
		}

		// Stale URL param falls back to first tab ('Alpha')
		res, err := QueryDashboard(app, ctx, dq, url.Values{"my_tab": []string{"NonExistent"}}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(res.Sections))
		assert.Equal(t, "Alpha", res.Sections[0].ActiveTab)
		assert.Equal(t, 2, len(res.Sections[0].Tabs))
		assert.Equal(t, 1, len(res.Sections[0].Sections))
		assert.Equal(t, "alpha_val", res.Sections[0].Sections[0].Queries[0].Rows[0][0])
		assert.Equal(t, "Alpha", res.Sections[0].Sections[0].Queries[0].Rows[0][1])

		// Custom default via SET VARIABLE selects 'Beta'
		dqDefault := DashboardQuery{
			Content: `
				SET VARIABLE my_tab = 'Beta';
				SELECT 'Alpha'::TAB AS my_tab;
				SELECT 'alpha_val' AS val;
				SELECT 'Beta'::TAB AS my_tab;
				SELECT 'beta_val' AS val;
			`,
			ID: "test-tabs-default",
		}
		resDef, err := QueryDashboard(app, ctx, dqDefault, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, "Beta", resDef.Sections[0].ActiveTab)
		assert.Equal(t, "beta_val", resDef.Sections[0].Sections[0].Queries[0].Rows[0][0])

		// JWT preset variable overrides URL param
		resJWT, err := QueryDashboard(app, ctx, dq, url.Values{"my_tab": []string{"Alpha"}}, map[string]any{"my_tab": "Beta"})
		assert.NoError(t, err)
		assert.Equal(t, "Beta", resJWT.Sections[0].ActiveTab)
		assert.Equal(t, "beta_val", resJWT.Sections[0].Sections[0].Queries[0].Rows[0][0])

		// JWT preset variable that matches no tab does NOT fall back to first tab
		resJWTMiss, err := QueryDashboard(app, ctx, dq, url.Values{}, map[string]any{"my_tab": "Unauthorized"})
		assert.NoError(t, err)
		assert.Equal(t, "", resJWTMiss.Sections[0].ActiveTab)
		assert.Equal(t, 0, len(resJWTMiss.Sections[0].Sections))
	})

	t.Run("Tabs - LABEL, HINT, TOOLTIP, CLASS, and conditional tabs", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'overview'::TAB AS view, 'Overview'::LABEL, '3'::HINT, 'Summary metrics'::TOOLTIP, 'tab-primary, bold'::CLASS;
				SELECT 1 AS a;
				SELECT 'admin'::TAB AS view, 'Admin'::LABEL WHERE FALSE;
				SELECT 999 AS secret;
				SELECT 'details'::TAB AS view, 'Details'::LABEL, 42::VARCHAR::HINT;
				SELECT 2 AS b;
			`,
			ID: "test-tabs-metadata",
		}

		res, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		tabSec := res.Sections[0]
		assert.Equal(t, 2, len(tabSec.Tabs))
		assert.Equal(t, "overview", tabSec.Tabs[0].Value)
		assert.Equal(t, "Overview", tabSec.Tabs[0].Label)
		assert.NotNil(t, tabSec.Tabs[0].Hint)
		assert.Equal(t, "3", *tabSec.Tabs[0].Hint)
		assert.NotNil(t, tabSec.Tabs[0].Tooltip)
		assert.Equal(t, "Summary metrics", *tabSec.Tabs[0].Tooltip)
		assert.NotNil(t, tabSec.Tabs[0].Class)
		assert.Equal(t, "tab-primary bold", *tabSec.Tabs[0].Class)

		assert.Equal(t, "details", tabSec.Tabs[1].Value)
		assert.Equal(t, "Details", tabSec.Tabs[1].Label)
		assert.NotNil(t, tabSec.Tabs[1].Hint)
		assert.Equal(t, "42", *tabSec.Tabs[1].Hint)
	})

	t.Run("Tabs - multi-row dynamic TAB queries", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'All'::TAB AS region;
				SELECT 'all_regions' AS result;

				SELECT r::TAB AS region, upper(r)::LABEL
				FROM (VALUES ('us'), ('eu'), ('apac')) t(r);
				SELECT 'region:' || getvariable('region') AS result;
			`,
			ID: "test-tabs-multirow",
		}

		// Default picks 'All'
		resAll, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.NoError(t, err)
		tabSec := resAll.Sections[0]
		assert.Equal(t, "All", tabSec.ActiveTab)
		assert.Equal(t, 4, len(tabSec.Tabs))
		assert.Equal(t, "US", tabSec.Tabs[1].Label)
		assert.Equal(t, "all_regions", tabSec.Sections[0].Queries[0].Rows[0][0])

		// Selecting 'eu' activates the multi-row block with region='eu'
		resEU, err := QueryDashboard(app, ctx, dq, url.Values{"region": []string{"eu"}}, nil)
		assert.NoError(t, err)
		tabSecEU := resEU.Sections[0]
		assert.Equal(t, "eu", tabSecEU.ActiveTab)
		assert.Equal(t, 4, len(tabSecEU.Tabs))
		assert.Equal(t, "region:eu", tabSecEU.Sections[0].Queries[0].Rows[0][0])

		// Invalid param falls back to 'All'
		resFallback, err := QueryDashboard(app, ctx, dq, url.Values{"region": []string{"mars"}}, nil)
		assert.NoError(t, err)
		assert.Equal(t, "All", resFallback.Sections[0].ActiveTab)
		assert.Equal(t, "all_regions", resFallback.Sections[0].Sections[0].Queries[0].Rows[0][0])
	})

	t.Run("Tabs - nested in-page tabs, TAB_END, auto-close, and inactive outer temp table safety", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Dashboard'::SECTION;
				SELECT 42 AS "KPI";

				SELECT 'Sales'::TAB;
				CREATE TEMP TABLE sales_regions AS (SELECT r FROM (VALUES ('North'), ('South')) t(r));
				SELECT r::TAB AS sub_tab FROM sales_regions;
				SELECT 'sales:' || getvariable('sub_tab') AS val;
				SELECT ''::TAB_END;
				SELECT 'After Inline Tabs'::SECTION;
				SELECT 'footer_in_sales' AS val;

				SELECT 'Customers'::TAB;
				SELECT 'List'::TAB AS cust_view;
				SELECT 'cust_list' AS val;
				SELECT 'Chart'::TAB AS cust_view;
				SELECT 'cust_chart' AS val;
			`,
			ID: "test-tabs-nested",
		}

		// Sales active (with KPI row above -> still top-level!), sub_tab='South'
		resSales, err := QueryDashboard(app, ctx, dq, url.Values{"current_tab": []string{"Sales"}, "sub_tab": []string{"South"}}, nil)
		assert.NoError(t, err)
		// Root sections: header('Dashboard'), content(KPI 42), tabs(top-level)
		assert.Equal(t, 3, len(resSales.Sections))
		topTabs := resSales.Sections[2]
		assert.Equal(t, "tabs", topTabs.Type)
		assert.True(t, topTabs.IsTopLevel)
		assert.Equal(t, "Sales", topTabs.ActiveTab)
		// Inside Sales: nested tabs, header('After Inline Tabs'), content('footer_in_sales')
		assert.Equal(t, 3, len(topTabs.Sections))
		innerTabs := topTabs.Sections[0]
		assert.Equal(t, "tabs", innerTabs.Type)
		assert.False(t, innerTabs.IsTopLevel)
		assert.Equal(t, "sub_tab", innerTabs.Variable)
		assert.Equal(t, "South", innerTabs.ActiveTab)
		assert.Equal(t, 2, len(innerTabs.Tabs))
		assert.Equal(t, "sales:South", innerTabs.Sections[0].Queries[0].Rows[0][0])
		assert.Equal(t, "footer_in_sales", topTabs.Sections[2].Queries[0].Rows[0][0])

		// Customers active: Sales's sales_regions temp table AND nested dynamic TAB query are skipped without crashing!
		resCust, err := QueryDashboard(app, ctx, dq, url.Values{"current_tab": []string{"Customers"}, "cust_view": []string{"Chart"}}, nil)
		assert.NoError(t, err)
		topTabsCust := resCust.Sections[2]
		assert.True(t, topTabsCust.IsTopLevel)
		assert.Equal(t, "Customers", topTabsCust.ActiveTab)
		assert.Equal(t, 2, len(topTabsCust.Tabs))
		assert.Equal(t, 1, len(topTabsCust.Sections))
		assert.Equal(t, "Chart", topTabsCust.Sections[0].ActiveTab)
		assert.Equal(t, "cust_chart", topTabsCust.Sections[0].Sections[0].Queries[0].Rows[0][0])
	})

	t.Run("Tabs - isTopLevel rules, synced groups, and max nesting depth error", func(t *testing.T) {
		// Early close with content after -> NOT top-level
		dqEarlyClose := DashboardQuery{
			Content: `
				SELECT 'A'::TAB;
				SELECT 1;
				SELECT 'B'::TAB;
				SELECT 2;
				SELECT ''::TAB_END;
				SELECT 'Always visible'::SECTION;
				SELECT 3;
			`,
			ID: "test-tabs-early-close",
		}
		resEarly, err := QueryDashboard(app, ctx, dqEarlyClose, url.Values{}, nil)
		assert.NoError(t, err)
		assert.Equal(t, "tabs", resEarly.Sections[0].Type)
		assert.False(t, resEarly.Sections[0].IsTopLevel)
		assert.Equal(t, int32(3), resEarly.Sections[2].Queries[0].Rows[0][0])

		// Two sequential tab groups sharing the same variable -> both in-page and synced
		dqSynced := DashboardQuery{
			Content: `
				SELECT 'Day'::TAB AS period;
				SELECT 'g1_day';
				SELECT 'Week'::TAB AS period;
				SELECT 'g1_week';
				SELECT ''::TAB_END;

				SELECT 'Day'::TAB AS period;
				SELECT 'g2_day';
				SELECT 'Week'::TAB AS period;
				SELECT 'g2_week';
				SELECT ''::TAB_END;
			`,
			ID: "test-tabs-synced",
		}
		resSynced, err := QueryDashboard(app, ctx, dqSynced, url.Values{"period": []string{"Week"}}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(resSynced.Sections))
		assert.False(t, resSynced.Sections[0].IsTopLevel)
		assert.False(t, resSynced.Sections[1].IsTopLevel)
		assert.Equal(t, "Week", resSynced.Sections[0].ActiveTab)
		assert.Equal(t, "g1_week", resSynced.Sections[0].Sections[0].Queries[0].Rows[0][0])
		assert.Equal(t, "Week", resSynced.Sections[1].ActiveTab)
		assert.Equal(t, "g2_week", resSynced.Sections[1].Sections[0].Queries[0].Rows[0][0])

		// Depth 3 nesting returns error
		dqDepth3 := DashboardQuery{
			Content: `
				SELECT 'L1'::TAB AS t1;
				SELECT 'L2'::TAB AS t2;
				SELECT 'L3'::TAB AS t3;
				SELECT 1;
			`,
			ID: "test-tabs-depth3",
		}
		_, err = QueryDashboard(app, ctx, dqDepth3, url.Values{}, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "maximum tab nesting depth")
	})

	t.Run("Tabs - ValidateDashboardDownload respects active tab", func(t *testing.T) {
		sdb, err := sqlx.Open("sqlite", ":memory:")
		assert.NoError(t, err)
		defer sdb.Close()
		assert.NoError(t, InitSQLite(sdb))

		testApp := &App{
			Sqlite:    sdb,
			DuckDBDSN: ":memory:",
			Logger:    app.Logger,
		}
		content := `
			SELECT 'Tab 1'::TAB;
			SELECT 'Report 1'::DOWNLOAD_PDF, 'target-dash-1'::ID AS PDF;
			SELECT 'Tab 2'::TAB;
			SELECT 'Report 2'::DOWNLOAD_PDF, 'target-dash-2'::ID AS PDF;
		`
		_, err = sdb.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at, visibility)
			VALUES (?, ?, ?, ?, datetime('now'), datetime('now'), ?)`,
			"src-tab-dash", "dashboard", "Tab PDF Source", content, "public")
		assert.NoError(t, err)

		ok1, err := ValidateDashboardDownload(testApp, ctx, "src-tab-dash", "target-dash-1", url.Values{}, nil)
		assert.NoError(t, err)
		assert.True(t, ok1)

		ok2Inactive, err := ValidateDashboardDownload(testApp, ctx, "src-tab-dash", "target-dash-2", url.Values{}, nil)
		assert.NoError(t, err)
		assert.False(t, ok2Inactive)

		ok2Active, err := ValidateDashboardDownload(testApp, ctx, "src-tab-dash", "target-dash-2", url.Values{"current_tab": []string{"Tab 2"}}, nil)
		assert.NoError(t, err)
		assert.True(t, ok2Active)
	})

	t.Run("Tabs - string literals, subqueries, and CASE ELSE inside inactive tabs", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Docs'::TAB;
				SELECT 'Use ::TAB_END to close a tab' AS help_text;
				SELECT 'Literal ::TAB inside string' AS help_text2;
				SELECT (SELECT 1 AS tab) AS subq;
				SELECT CASE WHEN TRUE THEN 'a' ELSE 'b' END::TAB;
				SELECT 'Other'::TAB;
				SELECT 'from_other' AS other_val;
			`,
			ID: "test-tabs-literals",
		}
		res, err := QueryDashboard(app, ctx, dq, url.Values{"current_tab": []string{"Other"}}, nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(res.Sections))
		assert.Equal(t, "Other", res.Sections[0].ActiveTab)
		assert.Equal(t, 1, len(res.Sections[0].Sections))
		assert.Equal(t, 1, len(res.Sections[0].Sections[0].Queries))
		assert.Equal(t, "from_other", res.Sections[0].Sections[0].Queries[0].Rows[0][0])
	})

	t.Run("Tabs - depth-3 nesting inside inactive tab returns error", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'First'::TAB AS t1;
				SELECT 'first_val';
				SELECT 'L1'::TAB AS t1;
				SELECT 'L2'::TAB AS t2;
				SELECT 'L3'::TAB AS t3;
				SELECT 'deep';
				SELECT ''::TAB_END;
				SELECT ''::TAB_END;
				SELECT 'LEAKED_FROM_INACTIVE_L1' AS leak;
				SELECT 'Other'::TAB AS t1;
				SELECT 'from_other' AS val;
			`,
			ID: "test-tabs-depth3-inactive",
		}
		_, err := QueryDashboard(app, ctx, dq, url.Values{"t1": []string{"First"}}, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "maximum tab nesting depth")
	})

	t.Run("Tabs - array JWT variable does not match NULL::TAB", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT NULL::VARCHAR::TAB AS region;
				SELECT 'MATCHED_NULL_TAB' AS leaked;
				SELECT 'us'::TAB AS region;
				SELECT 'us_val' AS v;
			`,
			ID: "test-tabs-jwt-array",
		}
		res, err := QueryDashboard(app, ctx, dq, url.Values{}, map[string]any{"region": []any{"us", "eu"}})
		assert.NoError(t, err)
		assert.Equal(t, 1, len(res.Sections))
		assert.Empty(t, res.Sections[0].ActiveTab)
		assert.Empty(t, res.Sections[0].Sections)
	})

	t.Run("Tabs - empty tab JSON serializes sections as empty array", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Alpha'::TAB AS my_tab;
				SELECT 1;
			`,
			ID: "test-tabs-empty-json",
		}
		res, err := QueryDashboard(app, ctx, dq, url.Values{}, map[string]any{"my_tab": "Unauthorized"})
		assert.NoError(t, err)
		assert.Equal(t, 1, len(res.Sections))
		raw, err := json.Marshal(res.Sections[0])
		assert.NoError(t, err)
		assert.Contains(t, string(raw), `"sections":[]`)
		assert.Contains(t, string(raw), `"tabs":[`)
	})

	t.Run("Tabs - hidden section followed by dropdown resets hideNextContentSection", func(t *testing.T) {
		sdb, err := sqlx.Open("sqlite", ":memory:")
		assert.NoError(t, err)
		defer sdb.Close()
		assert.NoError(t, InitSQLite(sdb))

		testApp := &App{
			Sqlite:    sdb,
			DuckDBDSN: ":memory:",
			Logger:    app.Logger,
		}
		content := `
			SELECT 'Hidden'::SECTION WHERE FALSE;
			SELECT 'opt1'::DROPDOWN AS filt;
			CREATE TEMP TABLE after_hidden AS (SELECT 'ok' AS val);
			SELECT val FROM after_hidden;
			SELECT 'Report'::DOWNLOAD_PDF, 'target-after-hidden'::ID AS PDF;
		`
		_, err = sdb.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at, visibility)
			VALUES (?, ?, ?, ?, datetime('now'), datetime('now'), ?)`,
			"hidden-reset-dash", "dashboard", "Hidden Reset", content, "public")
		assert.NoError(t, err)

		res, err := QueryDashboard(testApp, ctx, DashboardQuery{Content: content, ID: "hidden-reset-dash"}, url.Values{}, nil)
		assert.NoError(t, err)
		// Content section after dropdown should be present with 'ok'
		foundContent := false
		for _, sec := range res.Sections {
			if sec.Type == "content" && len(sec.Queries) > 0 && len(sec.Queries[0].Rows) > 0 {
				assert.Equal(t, "ok", sec.Queries[0].Rows[0][0])
				foundContent = true
			}
		}
		assert.True(t, foundContent, "content section after dropdown following hidden section must render")

		valid, err := ValidateDashboardDownload(testApp, ctx, "hidden-reset-dash", "target-after-hidden", url.Values{}, nil)
		assert.NoError(t, err)
		assert.True(t, valid)
	})

	t.Run("Tabs - ValidateDashboardDownload enforces JWT-locked tab without fallback", func(t *testing.T) {
		sdb, err := sqlx.Open("sqlite", ":memory:")
		assert.NoError(t, err)
		defer sdb.Close()
		assert.NoError(t, InitSQLite(sdb))

		testApp := &App{
			Sqlite:    sdb,
			DuckDBDSN: ":memory:",
			Logger:    app.Logger,
		}
		content := `
			SELECT 'Admin'::TAB AS view;
			SELECT 'Admin Report'::DOWNLOAD_PDF, 'secret-admin-pdf'::ID AS PDF;
			SELECT 'Viewer'::TAB AS view;
			SELECT 'Viewer Report'::DOWNLOAD_PDF, 'viewer-pdf'::ID AS PDF;
		`
		_, err = sdb.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at, visibility)
			VALUES (?, ?, ?, ?, datetime('now'), datetime('now'), ?)`,
			"jwt-pdf-dash", "dashboard", "JWT PDF", content, "public")
		assert.NoError(t, err)

		// Unmatched JWT must NOT fall back to Admin tab
		okMismatch, err := ValidateDashboardDownload(testApp, ctx, "jwt-pdf-dash", "secret-admin-pdf", url.Values{}, map[string]any{"view": "Other"})
		assert.NoError(t, err)
		assert.False(t, okMismatch)

		// Matching JWT Viewer must NOT allow Admin PDF, must allow Viewer PDF
		okViewerAdmin, err := ValidateDashboardDownload(testApp, ctx, "jwt-pdf-dash", "secret-admin-pdf", url.Values{"view": []string{"Admin"}}, map[string]any{"view": "Viewer"})
		assert.NoError(t, err)
		assert.False(t, okViewerAdmin)

		okViewerSelf, err := ValidateDashboardDownload(testApp, ctx, "jwt-pdf-dash", "viewer-pdf", url.Values{}, map[string]any{"view": "Viewer"})
		assert.NoError(t, err)
		assert.True(t, okViewerSelf)
	})

	t.Run("Tabs - active JWT-locked tab does not copy protected variable into downloadLinkParams", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Admin'::TAB AS view;
				SELECT 'export'::DOWNLOAD_CSV AS CSV;
				SELECT 1 AS a;
			`,
			ID: "test-tabs-jwt-download-params",
		}
		res, err := QueryDashboard(app, ctx, dq, url.Values{}, map[string]any{"view": "Admin"})
		assert.NoError(t, err)
		assert.Equal(t, 1, len(res.Sections))
		assert.Equal(t, 1, len(res.Sections[0].Sections))
		link, ok := res.Sections[0].Sections[0].Queries[0].Rows[0][0].(string)
		assert.True(t, ok)
		parsed, err := url.Parse(link)
		assert.NoError(t, err)
		varsB64 := parsed.Query().Get("vars")
		rawVars, err := base64.StdEncoding.DecodeString(varsB64)
		assert.NoError(t, err)
		var decoded url.Values
		assert.NoError(t, json.Unmarshal(rawVars, &decoded))
		assert.False(t, decoded.Has("view"), "JWT-protected tab variable must not be placed into downloadLinkParams")
	})

	t.Run("Tabs - disallowed SQL inside inactive tab is rejected", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Tab 1'::TAB;
				SELECT 1 AS a;
				SELECT 'Tab 2'::TAB;
				DROP TABLE some_table;
			`,
			ID: "test-tabs-disallowed-inactive",
		}
		_, err := QueryDashboard(app, ctx, dq, url.Values{"current_tab": []string{"Tab 1"}}, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "Disallowed SQL statement")
	})

	t.Run("Tabs - invalid tab variable name is rejected", func(t *testing.T) {
		dq := DashboardQuery{
			Content: `
				SELECT 'Tab 1'::TAB AS "bad-name";
				SELECT 1 AS a;
			`,
			ID: "test-tabs-invalid-varname",
		}
		_, err := QueryDashboard(app, ctx, dq, url.Values{}, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid variable name")
	})
}
