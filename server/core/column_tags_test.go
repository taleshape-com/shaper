// SPDX-License-Identifier: MPL-2.0

package core

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"math/big"
	"net/url"
	"testing"
	"time"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseColumnTagName(t *testing.T) {
	t.Run("valid tags and modifiers", func(t *testing.T) {
		tests := []struct {
			input       string
			canonical   string
			displayName string
		}{
			{"#label", "LABEL", ""},
			{"#label:", "LABEL", ""},
			{"#xaxis:Week", "XAXIS", "Week"},
			{"#xaxis: Week ", "XAXIS", " Week "},
			{"#xaxis:Time (HH:MM:SS)", "XAXIS", "Time (HH:MM:SS)"},
			{"#barchart.stacked", "BARCHART_STACKED", ""},
			{"#barchart.stacked.percent:Sales %", "BARCHART_STACKED_PERCENT", "Sales %"},
			{"#barchart.percent.stacked:Sales %", "BARCHART_STACKED_PERCENT", "Sales %"},
			{"#linechart.percent:Margin", "LINECHART_PERCENT", "Margin"},
			{"#linechart.category", "LINECHART_CATEGORY", ""},
			{"#linechart.color", "LINECHART_COLOR", ""},
			{"#scatterplot.category", "SCATTERPLOT_CATEGORY", ""},
			{"#scatterplot.color", "SCATTERPLOT_COLOR", ""},
			{"#barchart.category", "BARCHART_CATEGORY", ""},
			{"#barchart.color", "BARCHART_COLOR", ""},
			{"#piechart.category", "PIECHART_CATEGORY", ""},
			{"#piechart.color", "PIECHART_COLOR", ""},
			{"#donutchart.category", "DONUTCHART_CATEGORY", ""},
			{"#donutchart.color", "DONUTCHART_COLOR", ""},
			{"#dropdown:region", "DROPDOWN", "region"},
			{"#dropdown.multi:categories", "DROPDOWN_MULTI", "categories"},
			{"#datepicker:start_date", "DATEPICKER", "start_date"},
			{"#datepicker.from:from_dt", "DATEPICKER_FROM", "from_dt"},
			{"#datepicker.to:to_dt", "DATEPICKER_TO", "to_dt"},
			{"#download.csv:Export CSV", "DOWNLOAD_CSV", "Export CSV"},
			{"#download.xlsx", "DOWNLOAD_XLSX", ""},
			{"#download.json:JSON", "DOWNLOAD_JSON", "JSON"},
			{"#download.pdf:Report", "DOWNLOAD_PDF", "Report"},
			{"#id", "ID", ""},
			{"#tab", "TAB", ""},
			{"#tab:active_tab", "TAB", "active_tab"},
			{"#tab.end", "TAB_END", ""},
			{"#link", "LINK", ""},
			{"#link.newtab", "LINK_NEWTAB", ""},
			{"#band.lower:Lower Bound", "BAND_LOWER", "Lower Bound"},
			{"#band.upper:Upper Bound", "BAND_UPPER", "Upper Bound"},
			{"#text.small", "TEXT_SMALL", ""},
			{"#text.medium", "TEXT_MEDIUM", ""},
			{"#text.large", "TEXT_LARGE", ""},
			{"#header.image", "HEADER_IMAGE", ""},
			{"#footer.link:Privacy Policy", "FOOTER_LINK", "Privacy Policy"},
			{"#boxplot:Latency (ms)", "BOXPLOT", "Latency (ms)"},
			{"#schedule", "SCHEDULE", ""},
			{"#reload", "RELOAD", ""},
		}

		for _, tc := range tests {
			t.Run(tc.input, func(t *testing.T) {
				canon, _, _, display, isTag, err := parseColumnTagName(tc.input)
				require.NoError(t, err)
				assert.True(t, isTag)
				assert.Equal(t, tc.canonical, canon)
				assert.Equal(t, tc.displayName, display)
			})
		}
	})

	t.Run("non-tags treated as literal column names", func(t *testing.T) {
		literals := []string{
			"",
			"regular_col",
			"#",
			"# Users",
			"# Orders",
			"#1",
			"#ID",
			"#Total",
			"#BARCHART",
			"#Label",
			"#users per day",
			"##label",
			"col#label",
		}
		for _, lit := range literals {
			t.Run(lit, func(t *testing.T) {
				canon, _, _, display, isTag, err := parseColumnTagName(lit)
				require.NoError(t, err)
				assert.False(t, isTag)
				assert.Empty(t, canon)
				assert.Equal(t, lit, display)
			})
		}
	})

	t.Run("invalid tags and reserved characters return errors", func(t *testing.T) {
		badInputs := []struct {
			input       string
			errContains string
		}{
			{"#barchrat", "unknown column tag"},
			{"#unknown:Label", "unknown column tag"},
			{"#barchart.STACKED", "lowercase"},
			{"#barchart.stacked.stacked", "duplicate modifier"},
			{"#barchart.", "empty modifier"},
			{"#barchart..stacked", "empty modifier"},
			{"#linechart.stacked", "invalid modifier"},
			{"#barchart.category.percent", "invalid modifier"},
			{"#download", "requires a modifier"},
			{"#band", "requires a modifier"},
			{"#text", "requires a modifier"},
			{"#header", "requires a modifier"},
			{"#footer", "requires a modifier"},
			{"#schedule.all", "invalid modifier"},
			{"#barchart.decimals=2", "reserved"},
			{"#barchart.decimals=2:Price", "reserved"},
			{"#barchart.fn(1)", "reserved"},
			{"#barchart(2):Price", "reserved"},
		}
		for _, tc := range badInputs {
			t.Run(tc.input, func(t *testing.T) {
				_, _, _, _, isTag, err := parseColumnTagName(tc.input)
				assert.True(t, isTag)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.errContains)
			})
		}
	})
}

func TestNormalizeBoxplotCell(t *testing.T) {
	t.Run("accepts median and integer/decimal types", func(t *testing.T) {
		res, err := normalizeBoxplotCell(map[string]any{
			"min":    int64(1),
			"q1":     int32(2),
			"median": duckdb.Decimal{Width: 10, Scale: 2, Value: big.NewInt(350)},
			"q3":     float32(4.5),
			"max":    int(10),
		})
		require.NoError(t, err)
		assert.Equal(t, float64(1), res["min"])
		assert.Equal(t, float64(2), res["q1"])
		assert.Equal(t, float64(3.5), res["q2"])
		assert.Equal(t, float64(4.5), res["q3"])
		assert.Equal(t, float64(10), res["max"])
		assert.Equal(t, []any{}, res["outliers"])
	})

	t.Run("accepts q2 alias", func(t *testing.T) {
		res, err := normalizeBoxplotCell(map[string]any{
			"min": 1, "q1": 2, "q2": 3, "q3": 4, "max": 5,
		})
		require.NoError(t, err)
		assert.Equal(t, float64(3), res["q2"])
	})

	t.Run("rejects both median and q2", func(t *testing.T) {
		_, err := normalizeBoxplotCell(map[string]any{
			"min": 1, "q1": 2, "median": 3, "q2": 3, "q3": 4, "max": 5,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not both")
	})

	t.Run("rejects missing required fields", func(t *testing.T) {
		_, err := normalizeBoxplotCell(map[string]any{
			"min": 1, "q1": 2, "median": 3, "q3": 4,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "max")
	})

	t.Run("supports plain numeric, flat struct, and nested info outliers", func(t *testing.T) {
		res, err := normalizeBoxplotCell(map[string]any{
			"min": 1, "q1": 2, "median": 3, "q3": 4, "max": 5,
			"outliers": []any{
				99,
				map[string]any{"value": 105.5, "id": "req-1", "user": "alice"},
				map[string]any{"value": 120, "info": map[string]any{"id": "req-2"}},
			},
		})
		require.NoError(t, err)
		outliers := res["outliers"].([]any)
		require.Len(t, outliers, 3)
		assert.Equal(t, map[string]any{"value": float64(99), "info": map[string]any{}}, outliers[0])
		assert.Equal(t, map[string]any{"value": float64(105.5), "info": map[string]any{"id": "req-1", "user": "alice"}}, outliers[1])
		assert.Equal(t, map[string]any{"value": float64(120), "info": map[string]any{"id": "req-2"}}, outliers[2])
	})

	t.Run("supports JSON string object", func(t *testing.T) {
		res, err := normalizeBoxplotCell(`{"min": 1, "q1": 2, "median": 3, "q3": 4, "max": 5}`)
		require.NoError(t, err)
		assert.Equal(t, float64(3), res["q2"])
	})
}

func setupNewSyntaxTestApp(t *testing.T, noTypeTagSyntax bool) (*App, func()) {
	t.Helper()
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	require.NoError(t, InitSQLite(sdb))

	ddb, err := sqlx.Open("duckdb", ":memory:")
	require.NoError(t, err)
	ddb.SetMaxOpenConns(1)

	internalDBName := ""
	if !noTypeTagSyntax {
		internalDBName, err = initDuckDB(ddb)
		require.NoError(t, err)
	}

	app := &App{
		Sqlite:          sdb,
		DuckDB:          ddb,
		DuckDBDSN:       "test",
		InternalDBName:  internalDBName,
		NoTypeTagSyntax: noTypeTagSyntax,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		TaskTimers:      make(map[string]*time.Timer),
	}
	return app, func() {
		_ = sdb.Close()
		_ = ddb.Close()
	}
}

func TestColumnTagSyntaxEndToEnd(t *testing.T) {
	for _, noTypeTags := range []bool{false, true} {
		modeName := "parallel_mode"
		if noTypeTags {
			modeName = "no_type_tag_syntax_mode"
		}
		t.Run(modeName, func(t *testing.T) {
			app, cleanup := setupNewSyntaxTestApp(t, noTypeTags)
			defer cleanup()
			ctx := context.Background()

			t.Run("sections, labels, links, metadata, and hidden section skipping", func(t *testing.T) {
				sql := `
					SELECT 'https://example.com/logo.png' AS "#header.image";
					SELECT 'https://example.com/privacy' AS "#footer.link:Privacy Policy";
					SELECT INTERVAL '5 minutes' AS "#reload";
					SELECT '.my-class { color: red; }' AS "#css";

					SELECT 'Main Section' AS "#section", 'Overview' AS "#subtitle", 'Help text' AS "#tooltip", 'cls-a, cls-b' AS "#class";
					SELECT 'Revenue' AS "#label", 'Monthly' AS "#subtitle", 'Sum of sales' AS "#tooltip", 'card-cls' AS "#class", 'https://example.com/rev' AS "#link.newtab";
					SELECT 0.42 AS "#percent:Conversion", 0.35 AS "#compare:Last Week";

					SELECT 'Hidden' AS "#section" WHERE false;
					SELECT * FROM this_table_does_not_exist_hidden_section;
					SELECT '.kept { opacity: 1; }' AS "#css";

					SELECT 'Visible Again' AS "#section";
					SELECT 'Compact note' AS "#text.small";
				`
				res, err := QueryDashboard(app, ctx, DashboardQuery{Content: sql, ID: "d1"}, url.Values{}, nil)
				require.NoError(t, err)
				assert.Equal(t, "Main Section", res.Name)
				require.NotNil(t, res.HeaderImage)
				assert.Equal(t, "https://example.com/logo.png", *res.HeaderImage)
				require.NotNil(t, res.FooterLink)
				assert.Equal(t, "https://example.com/privacy", *res.FooterLink)
				require.NotNil(t, res.FooterLinkText)
				assert.Equal(t, "Privacy Policy", *res.FooterLinkText)
				assert.Greater(t, res.ReloadAt, int64(0))
				require.NotNil(t, res.CSS)
				assert.Contains(t, *res.CSS, ".my-class")
				assert.Contains(t, *res.CSS, ".kept")

				// Find the value query
				var foundValue, foundSmall bool
				for _, sec := range res.Sections {
					for _, q := range sec.Queries {
						if q.Render.Type == "value" && q.Render.Label != nil && *q.Render.Label == "Revenue" {
							foundValue = true
							assert.Equal(t, "Monthly", *q.Render.Subtitle)
							assert.Equal(t, "Sum of sales", *q.Render.Tooltip)
							assert.Equal(t, "card-cls", *q.Render.Class)
							assert.Equal(t, "https://example.com/rev", *q.Render.Link)
							assert.True(t, q.Render.LinkNewTab)
							require.Len(t, q.Columns, 2)
							assert.Equal(t, "Conversion", q.Columns[0].Name)
							assert.Equal(t, "percent", q.Columns[0].Type)
							assert.Equal(t, "value", q.Columns[0].Tag)
							assert.Equal(t, float64(0.42), q.Rows[0][0])
							assert.Equal(t, "Last Week", q.Columns[1].Name)
							assert.Equal(t, "compare", q.Columns[1].Tag)
							assert.Equal(t, float64(0.35), q.Rows[0][1])
						}
						if q.Render.Type == "value" && len(q.Columns) == 1 && q.Columns[0].Tag == "small" {
							foundSmall = true
							assert.Equal(t, "", q.Columns[0].Name)
							assert.Equal(t, "Compact note", q.Rows[0][0])
						}
					}
				}
				assert.True(t, foundValue, "expected Revenue value query")
				assert.True(t, foundSmall, "expected Visible Again text.small query")
			})

			t.Run("charts, modifiers, native DATE axis, legacy aliases, bands, marklines, and gauge", func(t *testing.T) {
				sql := `
					SELECT 15 AS "#yline", 'Target' AS "#label";
					SELECT
						d AS "#xaxis:Day",
						cat_id AS "#category",
						val AS "#linechart:Requests",
						val - 2 AS "#band.lower:Min",
						val + 2 AS "#band.upper:Max",
						'#ff0000' AS "#color"
					FROM (VALUES
						(DATE '2025-01-01', 101, 10),
						(DATE '2025-01-02', 102, 20)
					) t(d, cat_id, val);

					SELECT
						col0 AS "#xaxis",
						col1 AS "#barchart.category",
						col2 AS "#barchart.percent.stacked:Share",
						'#00ff00' AS "#barchart.color"
					FROM (VALUES ('A', 'x', 0.25), ('B', 'y', 0.75));

					SELECT
						col0 AS "#yaxis:Region",
						col1 AS "#barchart.stacked:Count"
					FROM (VALUES ('EU', 5), ('US', 8));

					SELECT
						col0 AS "#xaxis",
						col1 AS "#scatterplot.percent:Rate",
						col2 AS "#scatterplot.category",
						'#0000ff' AS "#scatterplot.color"
					FROM (VALUES (1, 0.5, 'g1'), (2, 0.8, 'g2'));

					SELECT
						col0 AS "#donutchart.category",
						col1 AS "#donutchart:Slices",
						'#123456' AS "#donutchart.color"
					FROM (VALUES ('A', 30), ('B', 70));

					SELECT
						75 AS "#gauge:CPU",
						[0, 50, 80, 100] AS "#range",
						['OK', 'Warn', 'Crit'] AS "#labels",
						['green', 'yellow', 'red'] AS "#colors";
				`
				res, err := QueryDashboard(app, ctx, DashboardQuery{Content: sql, ID: "d-charts"}, url.Values{}, nil)
				require.NoError(t, err)
				require.Len(t, res.Sections, 1)
				queries := res.Sections[0].Queries
				require.Len(t, queries, 6)

				// 1. Linechart with DATE axis, integer category auto-cast to string, bands, marklines
				qLine := queries[0]
				assert.Equal(t, "linechart", qLine.Render.Type)
				require.Len(t, qLine.Render.MarkLines, 1)
				assert.True(t, qLine.Render.MarkLines[0].IsYaxis)
				assert.Equal(t, float64(15), qLine.Render.MarkLines[0].Value)
				assert.Equal(t, "Target", qLine.Render.MarkLines[0].Label)
				assert.Equal(t, "date", qLine.Columns[0].Type)
				assert.Equal(t, "Day", qLine.Columns[0].Name)
				assert.Equal(t, "string", qLine.Columns[1].Type)
				assert.Equal(t, "101", qLine.Rows[0][1])
				assert.Equal(t, "band_lower", qLine.Columns[3].Tag)
				assert.Equal(t, "band_upper", qLine.Columns[4].Tag)

				// 2. Stacked percent barchart with order-independent modifiers & empty xaxis name
				qBar := queries[1]
				assert.Equal(t, "barchartHorizontalStacked", qBar.Render.Type)
				assert.Equal(t, "", qBar.Columns[0].Name)
				assert.Equal(t, "category", qBar.Columns[1].Tag)
				assert.Equal(t, "percent", qBar.Columns[2].Type)
				assert.Equal(t, "Share", qBar.Columns[2].Name)
				assert.Equal(t, "color", qBar.Columns[3].Tag)

				// 3. Vertical stacked barchart via #yaxis
				assert.Equal(t, "barchartVerticalStacked", queries[2].Render.Type)

				// 4. Scatterplot percent
				assert.Equal(t, "scatterplot", queries[3].Render.Type)
				assert.Equal(t, "percent", queries[3].Columns[1].Type)

				// 5. Donutchart with #donutchart.color
				assert.Equal(t, "donutchart", queries[4].Render.Type)
				assert.Equal(t, "color", queries[4].Columns[2].Tag)

				// 6. Gauge with INTEGER[] #range
				qGauge := queries[5]
				assert.Equal(t, "gauge", qGauge.Render.Type)
				require.Len(t, qGauge.Render.GaugeCategories, 3)
				assert.Equal(t, float64(0), qGauge.Render.GaugeCategories[0].From)
				assert.Equal(t, float64(50), qGauge.Render.GaugeCategories[0].To)
				assert.Equal(t, "OK", qGauge.Render.GaugeCategories[0].Label)
				assert.Equal(t, "green", qGauge.Render.GaugeCategories[0].Color)
			})

			t.Run("boxplot pre-aggregated struct with GROUP BY ALL, median/q2, outliers, and extra columns", func(t *testing.T) {
				sql := `
					WITH raw AS (
						SELECT * FROM (VALUES
							('api', 10, 'r1'), ('api', 12, 'r2'), ('api', 15, 'r3'), ('api', 18, 'r4'), ('api', 90, 'r5'),
							('web', 20, 'r6'), ('web', 22, 'r7'), ('web', 25, 'r8'), ('web', 28, 'r9'), ('web', 120, 'r10')
						) t(service, ms, req_id)
					)
					SELECT
						service AS "#xaxis:Service",
						{
							min: min(ms),
							q1: quantile_cont(ms, 0.25),
							median: quantile_cont(ms, 0.5),
							q3: quantile_cont(ms, 0.75),
							max: max(ms),
							outliers: list({value: ms, id: req_id}) FILTER (WHERE ms > 50)
						} AS "#boxplot:Latency (ms)",
						count() AS "Samples"
					FROM raw
					GROUP BY ALL
					ORDER BY ALL;
				`
				res, err := QueryDashboard(app, ctx, DashboardQuery{Content: sql, ID: "d-bp"}, url.Values{}, nil)
				require.NoError(t, err)
				require.Len(t, res.Sections, 1)
				q := res.Sections[0].Queries[0]
				assert.Equal(t, "boxplot", q.Render.Type)
				assert.Equal(t, "Service", q.Columns[0].Name)
				assert.Equal(t, "index", q.Columns[0].Tag)
				assert.Equal(t, "Latency (ms)", q.Columns[1].Name)
				assert.Equal(t, "value", q.Columns[1].Tag)
				assert.Equal(t, "Samples", q.Columns[2].Name)
				require.Len(t, q.Rows, 2)

				cell, ok := q.Rows[0][1].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, float64(10), cell["min"])
				assert.Equal(t, float64(15), cell["q2"])
				assert.Equal(t, float64(90), cell["max"])
				outliers := cell["outliers"].([]any)
				require.Len(t, outliers, 1)
				assert.Equal(t, map[string]any{"value": float64(90), "info": map[string]any{"id": "r5"}}, outliers[0])
			})

			t.Run("controls, variables, datepicker ISO auto-cast, and tabs with inactive skipping", func(t *testing.T) {
				sql := `
					SELECT id AS "#dropdown:region_id", name AS "#label"
					FROM (VALUES (1, 'North'), (2, 'South')) t(id, name);

					SELECT tag AS "#dropdown.multi:tags"
					FROM (VALUES ('a'), ('b')) t(tag);

					SELECT '2025-02-15' AS "#datepicker:target_date";

					SELECT DATE '2025-01-01' AS "#datepicker.from:from_dt", DATE '2025-01-31' AS "#datepicker.to:to_dt";

					SELECT 'Search...' AS "#input:query_text";

					SELECT 'tab1' AS "#tab:view_tab", 'Tab One' AS "#label";
					SELECT
						getvariable('region_id') AS region,
						getvariable('target_date')::VARCHAR AS dt,
						getvariable('query_text') AS q;

					SELECT 'tab2' AS "#tab:view_tab", 'Tab Two' AS "#label";
					SELECT * FROM nonexistent_table_in_inactive_tab;

					SELECT NULL AS "#tab.end";
				`
				params := url.Values{
					"region_id":  {"2"},
					"query_text": {"hello"},
				}
				res, err := QueryDashboard(app, ctx, DashboardQuery{Content: sql, ID: "d-ctrl"}, params, nil)
				require.NoError(t, err)

				// Verify tab section rendered tab1 and skipped tab2 without executing nonexistent_table_in_inactive_tab
				var tabSec *Section
				for i := range res.Sections {
					if res.Sections[i].Type == "tabs" {
						tabSec = &res.Sections[i]
						break
					}
				}
				require.NotNil(t, tabSec)
				assert.Equal(t, "view_tab", tabSec.Variable)
				assert.Equal(t, "tab1", tabSec.ActiveTab)
				require.Len(t, tabSec.Tabs, 2)
				require.Len(t, tabSec.Sections, 1)
				row := tabSec.Sections[0].Queries[0].Rows[0]
				assert.Equal(t, "2", row[0])
				assert.Equal(t, "2025-02-15", row[1])
				assert.Equal(t, "hello", row[2])
			})

			t.Run("literal uppercase and spaced hash column names stay normal table headers", func(t *testing.T) {
				sql := `SELECT 10 AS "# Users", 20 AS "#ID", 30 AS "#Total", 40 AS "#BARCHART", 50 AS "#1", 60 AS "#users per day";`
				res, err := QueryDashboard(app, ctx, DashboardQuery{Content: sql, ID: "d-lit"}, url.Values{}, nil)
				require.NoError(t, err)
				q := res.Sections[0].Queries[0]
				assert.Equal(t, "table", q.Render.Type)
				assert.Equal(t, "# Users", q.Columns[0].Name)
				assert.Equal(t, "#ID", q.Columns[1].Name)
				assert.Equal(t, "#Total", q.Columns[2].Name)
				assert.Equal(t, "#BARCHART", q.Columns[3].Name)
				assert.Equal(t, "#1", q.Columns[4].Name)
				assert.Equal(t, "#users per day", q.Columns[5].Name)
			})

			t.Run("static PDF download #id allowed and dynamic #id rejected", func(t *testing.T) {
				res, err := QueryDashboard(app, ctx, DashboardQuery{
					Content: `SELECT 'target-dash' AS "#id", 'report' AS "#download.pdf:Export PDF";`,
					ID:      "src-dash",
				}, url.Values{}, nil)
				require.NoError(t, err)
				q := res.Sections[0].Queries[0]
				assert.Equal(t, "button", q.Render.Type)
				assert.Equal(t, "download", q.Columns[1].Tag)
				assert.Equal(t, "Export PDF", q.Columns[1].Name)
				assert.Equal(t, "api/dashboards/target-dash/download/report.pdf", q.Rows[0][1])

				// Dynamic #id must be rejected with ErrDynamicDownloadPDFID
				_, err = QueryDashboard(app, ctx, DashboardQuery{
					Content: `SELECT '' AS "#input:tid"; SELECT getvariable('tid') AS "#id", 'report' AS "#download.pdf";`,
					ID:      "src-dash",
				}, url.Values{"tid": {"secret-dash"}}, nil)
				require.ErrorIs(t, err, ErrDynamicDownloadPDFID)
			})

			t.Run("validation errors on bad tags, missing control var names, and wrong types", func(t *testing.T) {
				badSQLs := []struct {
					sql         string
					errContains string
				}{
					{`SELECT 1 AS "#barchrat";`, "unknown column tag #barchrat"},
					{`SELECT 1 AS "#barchart.decimals=2";`, "reserved"},
					{`SELECT 'not-a-number' AS "#linechart", 1 AS "#xaxis";`, "incompatible type for column tag #linechart"},
					{`SELECT 'not-a-date' AS "#datepicker:d";`, "incompatible value for column tag #datepicker"},
					{`SELECT 'a' AS "#dropdown";`, "missing value column for dropdown"},
					{`SELECT 1 AS "#xaxis", {min: 1, q1: 2} AS "#boxplot";`, "missing required field"},
				}
				for _, tc := range badSQLs {
					_, err := QueryDashboard(app, ctx, DashboardQuery{Content: tc.sql, ID: "d-bad"}, url.Values{}, nil)
					require.Error(t, err, "expected error for SQL: %s", tc.sql)
					assert.Contains(t, err.Error(), tc.errContains)
				}
			})
		})
	}
}

func TestParallelAndMixedSyntaxRules(t *testing.T) {
	app, cleanup := setupNewSyntaxTestApp(t, false)
	defer cleanup()
	ctx := context.Background()

	t.Run("mixing legacy and new syntax across different columns works", func(t *testing.T) {
		sql := `
			SELECT 'Mixed' AS "#section";
			SELECT 'Old Label'::LABEL;
			SELECT col0::XAXIS AS "Day", col1 AS "#barchart.stacked:Count"
			FROM (VALUES ('Mon', 5), ('Tue', 10));
		`
		res, err := QueryDashboard(app, ctx, DashboardQuery{Content: sql, ID: "d-mix"}, url.Values{}, nil)
		require.NoError(t, err)
		assert.Equal(t, "Mixed", res.Name)
		q := res.Sections[1].Queries[0]
		assert.Equal(t, "barchartHorizontalStacked", q.Render.Type)
		assert.Equal(t, "Old Label", *q.Render.Label)
		assert.Equal(t, "Day", q.Columns[0].Name)
		assert.Equal(t, "Count", q.Columns[1].Name)
	})

	t.Run("combining both syntaxes on the same column errors", func(t *testing.T) {
		_, err := QueryDashboard(app, ctx, DashboardQuery{
			Content: `SELECT 1::XAXIS, 10::BARCHART AS "#barchart";`,
			ID:      "d-conflict",
		}, url.Values{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot combine type-tag syntax")

		_, err = QueryDashboard(app, ctx, DashboardQuery{
			Content: `SELECT 'a' AS "#xaxis", BOXPLOT(10) AS "#boxplot";`,
			ID:      "d-conflict-bp",
		}, url.Values{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot combine type-tag syntax")
	})
}

func TestNoTypeTagSyntaxFlagAndExternalDatabase(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer func() { _ = sdb.Close() }()

	ddb, err := sqlx.Open("duckdb", ":memory:")
	require.NoError(t, err)
	defer func() { _ = ddb.Close() }()
	ddb.SetMaxOpenConns(1)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app, err := New(
		"test", "node-1", "dev", sdb, ddb, "test-persistent",
		"", "", "", false, "", "_shaper", logger, "/",
		15*time.Minute, 24*time.Hour, 7*24*time.Hour,
		false, false, true, false, false, false, false, true,
		"shaper.ingest.", "shaper.state.", "state-stream", 0,
		"config-bucket", "dash-bucket", 24*time.Hour, "dl-bucket", 10*time.Minute,
		"tasks-stream", "shaper.tasks.", "task-consumer",
		"results-stream", "shaper.task-results.", 0, "broadcast",
		"", "", "", "", "", false, "", "", "", true,
	)
	require.NoError(t, err)
	assert.True(t, app.NoTypeTagSyntax)
	assert.Empty(t, app.InternalDBName)

	// Verify no custom Shaper types or BOXPLOT macro were created in DuckDB
	var customTypeCount int
	err = ddb.Get(&customTypeCount, `SELECT count(*) FROM duckdb_types() WHERE type_name IN ('BARCHART', 'LABEL', 'XAXIS', 'SCHEDULE')`)
	require.NoError(t, err)
	assert.Equal(t, 0, customTypeCount)

	var boxplotMacroCount int
	err = ddb.Get(&boxplotMacroCount, `SELECT count(*) FROM duckdb_functions() WHERE lower(function_name) = 'boxplot'`)
	require.NoError(t, err)
	assert.Equal(t, 0, boxplotMacroCount)

	ctx := context.Background()

	// Legacy type-tag syntax fails because types were never created
	_, err = QueryDashboard(app, ctx, DashboardQuery{Content: `SELECT 'hi'::LABEL;`, ID: "d-old"}, url.Values{}, nil)
	require.Error(t, err)

	// New syntax works cleanly even after USEing another attached database
	_, err = ddb.Exec(`ATTACH ':memory:' AS external_db; CREATE TABLE external_db.metrics AS SELECT 'A' AS k, 42 AS v;`)
	require.NoError(t, err)
	res, err := QueryDashboard(app, ctx, DashboardQuery{
		Content: `USE external_db; SELECT k AS "#xaxis", v AS "#barchart:Val" FROM metrics;`,
		ID:      "d-ext",
	}, url.Values{}, nil)
	require.NoError(t, err)
	require.Len(t, res.Sections, 1)
	assert.Equal(t, "barchartHorizontal", res.Sections[0].Queries[0].Render.Type)
	assert.Equal(t, "Val", res.Sections[0].Queries[0].Columns[1].Name)
}

func TestTaskScheduleNewSyntax(t *testing.T) {
	app, cleanup := setupNewSyntaxTestApp(t, false)
	defer cleanup()
	ctx := context.Background()

	t.Run("init task with #schedule", func(t *testing.T) {
		content := `
			SELECT 'init' AS "#schedule";
			SELECT 1 AS "#unrelated_etl_col";
		`
		nextRun, runType, err := getNextTaskRun(app, ctx, content)
		require.NoError(t, err)
		assert.Nil(t, nextRun)
		assert.Equal(t, "init", runType)

		res, err := RunTask(app, ctx, content)
		require.NoError(t, err)
		assert.True(t, res.Success)
		assert.Equal(t, int64(-1), res.NextRunAt)
		require.Len(t, res.Queries, 1)
		assert.Equal(t, []string{"#unrelated_etl_col"}, res.Queries[0].ResultColumns)
	})

	t.Run("interval task with #schedule", func(t *testing.T) {
		content := `SELECT INTERVAL '30 minutes' AS "#schedule"; SELECT 1;`
		nextRun, runType, err := getNextTaskRun(app, ctx, content)
		require.NoError(t, err)
		require.NotNil(t, nextRun)
		assert.Equal(t, "single", runType)

		res, err := RunTask(app, ctx, content)
		require.NoError(t, err)
		assert.True(t, res.Success)
		assert.Greater(t, res.NextRunAt, int64(0))
	})

	t.Run("rejects #schedule.all, bad values, and mixed syntax", func(t *testing.T) {
		for _, bad := range []string{
			`SELECT 'init' AS "#schedule.all";`,
			`SELECT 'not-valid' AS "#schedule";`,
			`SELECT 123 AS "#schedule";`,
			`SELECT 'init'::SCHEDULE AS "#schedule";`,
			`SELECT 'init' AS "#schedule", 1 AS extra;`,
		} {
			_, _, err := getNextTaskRun(app, ctx, bad)
			require.Error(t, err, "expected getNextTaskRun error for: %s", bad)

			res, err := RunTask(app, ctx, bad)
			require.NoError(t, err)
			assert.False(t, res.Success, "expected RunTask failure for: %s", bad)
		}
	})
}

func TestStreamQueryStripsColumnTagHeaders(t *testing.T) {
	app, cleanup := setupNewSyntaxTestApp(t, true)
	defer cleanup()
	ctx := context.Background()

	_, err := app.Sqlite.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at)
		VALUES ('dl-new', 'dashboard', 'DL New', ?, datetime('now'), datetime('now'))`,
		`SELECT 'export' AS "#download.csv:Download";
		 SELECT 'Alpha' AS "Name", 0.5 AS "#percent:Margin";`)
	require.NoError(t, err)

	var csvBuf bytes.Buffer
	err = StreamQueryCSV(app, ctx, "dl-new", url.Values{}, -1, nil, &csvBuf)
	require.NoError(t, err)
	assert.Equal(t, "Name,Margin\nAlpha,0.5\n", csvBuf.String())

	var jsonBuf bytes.Buffer
	err = StreamQueryJSON(app, ctx, "dl-new", url.Values{}, 1, nil, &jsonBuf)
	require.NoError(t, err)
	assert.Contains(t, jsonBuf.String(), `"Margin":0.5`)
	assert.NotContains(t, jsonBuf.String(), `#percent`)
}

func TestValidateDashboardRedactedWithColumnTags(t *testing.T) {
	app, cleanup := setupNewSyntaxTestApp(t, true)
	defer cleanup()
	ctx := context.Background()

	_, err := app.DuckDB.Exec(`CREATE TABLE pivot_secrets (k VARCHAR, v INT); INSERT INTO pivot_secrets VALUES ('#secretval999', 1);`)
	require.NoError(t, err)

	opts := ValidateOptions{RedactDataErrors: true}

	// Literal user typo in SQL is surfaced clearly
	err = ValidateDashboard(app, ctx, `SELECT 1 AS "#barchrat";`, opts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown column tag #barchrat")

	// Dynamic PIVOT-generated unknown tag name must NOT leak cell data
	err = ValidateDashboard(app, ctx, `PIVOT pivot_secrets ON k USING sum(v);`, opts)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secretval999")
	assert.Contains(t, err.Error(), "unknown column tag (name redacted)")

	// Incompatible type and boxplot errors surface cleanly
	err = ValidateDashboard(app, ctx, `SELECT 'abc' AS "#linechart", 1 AS "#xaxis";`, opts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "incompatible type for column tag #linechart")

	err = ValidateDashboard(app, ctx, `SELECT 1 AS "#xaxis", {min: 1} AS "#boxplot";`, opts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid #boxplot struct")
}
