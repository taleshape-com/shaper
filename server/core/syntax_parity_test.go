// SPDX-License-Identifier: MPL-2.0

package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"shaper/server/util"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

// normalizeParityResult marshals a GetResult to JSON and back so numeric Go types
// (e.g., int64 from count() vs float64 from UNION DOUBLE cast) compare identically
// as JSON numbers — matching the exact HTTP API contract consumed by the frontend.
// When stripLegacyCastNames is true, DuckDB auto-generated `CAST(... AS TYPE)` column
// names on legacy queries are normalized via getNameIfSet so unaliased columns compare
// directly against unnamed `#tag` columns (which have DisplayName == "").
func normalizeParityResult(t *testing.T, res GetResult, stripLegacyCastNames bool) map[string]any {
	t.Helper()
	b, err := json.Marshal(res)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	if stripLegacyCastNames {
		normalizeSectionColumnNames(m)
	}
	return m
}

func normalizeSectionColumnNames(node map[string]any) {
	sections, ok := node["sections"].([]any)
	if !ok {
		return
	}
	for _, s := range sections {
		sec, ok := s.(map[string]any)
		if !ok {
			continue
		}
		if queries, ok := sec["queries"].([]any); ok {
			for _, q := range queries {
				qm, ok := q.(map[string]any)
				if !ok {
					continue
				}
				if cols, ok := qm["columns"].([]any); ok {
					for _, c := range cols {
						cm, ok := c.(map[string]any)
						if !ok {
							continue
						}
						if name, ok := cm["name"].(string); ok {
							cm["name"] = getNameIfSet(name)
						}
					}
				}
			}
		}
		normalizeSectionColumnNames(sec)
	}
}

func assertDashboardParity(
	t *testing.T,
	app *App,
	legacySQL string,
	newSQL string,
	params url.Values,
	jwtVars map[string]any,
	stripLegacyCastNames bool,
) (GetResult, GetResult) {
	t.Helper()
	ctx := context.Background()
	if params == nil {
		params = url.Values{}
	}
	legacyRes, err := QueryDashboard(app, ctx, DashboardQuery{Content: legacySQL, ID: "parity-dash"}, params, jwtVars)
	require.NoError(t, err, "legacy SQL failed")
	newRes, err := QueryDashboard(app, ctx, DashboardQuery{Content: newSQL, ID: "parity-dash"}, params, jwtVars)
	require.NoError(t, err, "new #tag SQL failed")

	assert.True(t, legacyRes.UsesLegacySyntax, "expected legacy SQL to flag UsesLegacySyntax")
	assert.False(t, newRes.UsesLegacySyntax, "expected new #tag SQL not to flag UsesLegacySyntax")

	legacyForParity := legacyRes
	legacyForParity.UsesLegacySyntax = false
	legacyNorm := normalizeParityResult(t, legacyForParity, stripLegacyCastNames)
	newNorm := normalizeParityResult(t, newRes, false)
	assert.Equal(t, legacyNorm, newNorm)
	return legacyRes, newRes
}

func TestSyntaxParity_LegacyVsColumnTags(t *testing.T) {
	app, cleanup := setupNewSyntaxTestApp(t, false)
	defer cleanup()

	t.Run("tables: percent and trend", func(t *testing.T) {
		legacySQL := `
			SELECT
				'Alpha' AS "Name",
				0.42::PERCENT AS "Margin",
				1.15::TREND AS "Growth"
			UNION ALL
			SELECT 'Beta', 0.18::PERCENT, 0.85::TREND;
		`
		newSQL := `
			SELECT
				'Alpha' AS "Name",
				0.42 AS "#percent:Margin",
				1.15 AS "#trend:Growth"
			UNION ALL
			SELECT 'Beta', 0.18, 0.85;
		`
		assertDashboardParity(t, app, legacySQL, newSQL, nil, nil, false)
	})

	t.Run("single value: percent, compare, and text sizes", func(t *testing.T) {
		legacySQL := `
			SELECT 0.85::PERCENT AS "Conversion", 0.70::COMPARE AS "Last Week";
			SELECT 'Small'::TEXT_SMALL;
			SELECT 'Medium'::TEXT_MEDIUM;
			SELECT 'Large'::TEXT_LARGE;
		`
		newSQL := `
			SELECT 0.85 AS "#percent:Conversion", 0.70 AS "#compare:Last Week";
			SELECT 'Small' AS "#text.small";
			SELECT 'Medium' AS "#text.medium";
			SELECT 'Large' AS "#text.large";
		`
		assertDashboardParity(t, app, legacySQL, newSQL, nil, nil, true)
	})

	t.Run("bar charts: horizontal, vertical, stacked, percent, category, color, legacy aliases", func(t *testing.T) {
		legacySQL := `
			SELECT col0::XAXIS AS "Month", col1::BARCHART AS "Sales", col2::COLOR
			FROM (VALUES ('Jan', 10, '#111111'), ('Feb', 20, '#222222'));

			SELECT col0::XAXIS, col1::BARCHART_PERCENT AS "Rate"
			FROM (VALUES ('Jan', 0.25), ('Feb', 0.75));

			SELECT col0::XAXIS, col1::BARCHART_STACKED, col2::BARCHART_CATEGORY, col3::BARCHART_COLOR
			FROM (VALUES ('Q1', 10, 'A', '#ff0000'), ('Q1', 20, 'B', '#00ff00'));

			SELECT col0::XAXIS, col1::BARCHART_STACKED_PERCENT AS "Share", col2::CATEGORY
			FROM (VALUES (5, 0.7, 'Yes'), (1, 0.3, NULL));

			SELECT col0::YAXIS AS "Region", col1::BARCHART AS "Users"
			FROM (VALUES ('EU', 100), ('US', 200));

			SELECT col0::YAXIS AS "Region", col1::BARCHART_STACKED AS "Users", col2::CATEGORY
			FROM (VALUES ('EU', 60, 'Pro'), ('EU', 40, 'Free'));
		`
		newSQL := `
			SELECT col0 AS "#xaxis:Month", col1 AS "#barchart:Sales", col2 AS "#color"
			FROM (VALUES ('Jan', 10, '#111111'), ('Feb', 20, '#222222'));

			SELECT col0 AS "#xaxis", col1 AS "#barchart.percent:Rate"
			FROM (VALUES ('Jan', 0.25), ('Feb', 0.75));

			SELECT col0 AS "#xaxis", col1 AS "#barchart.stacked", col2 AS "#barchart.category", col3 AS "#barchart.color"
			FROM (VALUES ('Q1', 10, 'A', '#ff0000'), ('Q1', 20, 'B', '#00ff00'));

			SELECT col0 AS "#xaxis", col1 AS "#barchart.percent.stacked:Share", col2 AS "#category"
			FROM (VALUES (5, 0.7, 'Yes'), (1, 0.3, NULL));

			SELECT col0 AS "#yaxis:Region", col1 AS "#barchart:Users"
			FROM (VALUES ('EU', 100), ('US', 200));

			SELECT col0 AS "#yaxis:Region", col1 AS "#barchart.stacked:Users", col2 AS "#category"
			FROM (VALUES ('EU', 60, 'Pro'), ('EU', 40, 'Free'));
		`
		assertDashboardParity(t, app, legacySQL, newSQL, nil, nil, true)
	})

	t.Run("line charts: basic, percent, bands, marklines, legacy aliases", func(t *testing.T) {
		legacySQL := `
			SELECT TIMESTAMP '2025-01-02 00:00:00'::XLINE, 'Launch'::LABEL;
			SELECT 15::YLINE, 'Target'::LABEL;
			SELECT
				ts::XAXIS AS "Date",
				val::LINECHART AS "Value",
				cat::LINECHART_CATEGORY,
				lo::BAND_LOWER AS "-1 SD",
				hi::BAND_UPPER AS "+1 SD",
				clr::LINECHART_COLOR
			FROM (VALUES
				(TIMESTAMP '2025-01-01 00:00:00', 10.0, 'Actual', 8.0, 12.0, '#19b2ee'),
				(TIMESTAMP '2025-01-02 00:00:00', 20.0, 'Actual', NULL, NULL, '#19b2ee')
			) t(ts, val, cat, lo, hi, clr);

			SELECT d::XAXIS, p::LINECHART_PERCENT AS "Rate"
			FROM (VALUES (1, 0.4), (2, 0.6)) t(d, p);
		`
		newSQL := `
			SELECT TIMESTAMP '2025-01-02 00:00:00' AS "#xline", 'Launch' AS "#label";
			SELECT 15 AS "#yline", 'Target' AS "#label";
			SELECT
				ts AS "#xaxis:Date",
				val AS "#linechart:Value",
				cat AS "#linechart.category",
				lo AS "#band.lower:-1 SD",
				hi AS "#band.upper:+1 SD",
				clr AS "#linechart.color"
			FROM (VALUES
				(TIMESTAMP '2025-01-01 00:00:00', 10.0, 'Actual', 8.0, 12.0, '#19b2ee'),
				(TIMESTAMP '2025-01-02 00:00:00', 20.0, 'Actual', NULL, NULL, '#19b2ee')
			) t(ts, val, cat, lo, hi, clr);

			SELECT d AS "#xaxis", p AS "#linechart.percent:Rate"
			FROM (VALUES (1, 0.4), (2, 0.6)) t(d, p);
		`
		assertDashboardParity(t, app, legacySQL, newSQL, nil, nil, true)
	})

	t.Run("scatterplots: basic, percent, category, color, legacy aliases", func(t *testing.T) {
		legacySQL := `
			SELECT x::XAXIS, y::SCATTERPLOT AS "Latency", c::SCATTERPLOT_CATEGORY, clr::SCATTERPLOT_COLOR
			FROM (VALUES (1, 12.5, 'A', '#ff0000'), (2, 18.0, 'B', '#00ff00')) t(x, y, c, clr);

			SELECT x::XAXIS, y::SCATTERPLOT_PERCENT AS "Score"
			FROM (VALUES (1, 0.5), (2, 0.9)) t(x, y);
		`
		newSQL := `
			SELECT x AS "#xaxis", y AS "#scatterplot:Latency", c AS "#scatterplot.category", clr AS "#scatterplot.color"
			FROM (VALUES (1, 12.5, 'A', '#ff0000'), (2, 18.0, 'B', '#00ff00')) t(x, y, c, clr);

			SELECT x AS "#xaxis", y AS "#scatterplot.percent:Score"
			FROM (VALUES (1, 0.5), (2, 0.9)) t(x, y);
		`
		assertDashboardParity(t, app, legacySQL, newSQL, nil, nil, true)
	})

	t.Run("pie and donut charts: basic, percent, category, color, legacy aliases", func(t *testing.T) {
		legacySQL := `
			SELECT val::PIECHART AS "Visitors", cat::PIECHART_CATEGORY, clr::PIECHART_COLOR
			FROM (VALUES ('US', 60, '#111'), ('DE', 40, '#222')) t(cat, val, clr);

			SELECT val::PIECHART_PERCENT AS "Share", cat::CATEGORY
			FROM (VALUES ('US', 0.6), ('DE', 0.4)) t(cat, val);

			SELECT val::DONUTCHART AS "Visitors", cat::DONUTCHART_CATEGORY, clr::COLOR
			FROM (VALUES ('US', 60, '#111'), ('DE', 40, '#222')) t(cat, val, clr);

			SELECT val::DONUTCHART_PERCENT AS "Share", cat::CATEGORY
			FROM (VALUES ('US', 0.6), ('DE', 0.4)) t(cat, val);
		`
		newSQL := `
			SELECT val AS "#piechart:Visitors", cat AS "#piechart.category", clr AS "#piechart.color"
			FROM (VALUES ('US', 60, '#111'), ('DE', 40, '#222')) t(cat, val, clr);

			SELECT val AS "#piechart.percent:Share", cat AS "#category"
			FROM (VALUES ('US', 0.6), ('DE', 0.4)) t(cat, val);

			SELECT val AS "#donutchart:Visitors", cat AS "#donutchart.category", clr AS "#color"
			FROM (VALUES ('US', 60, '#111'), ('DE', 40, '#222')) t(cat, val, clr);

			SELECT val AS "#donutchart.percent:Share", cat AS "#category"
			FROM (VALUES ('US', 0.6), ('DE', 0.4)) t(cat, val);
		`
		assertDashboardParity(t, app, legacySQL, newSQL, nil, nil, true)
	})

	t.Run("gauge: basic, percent, multi-segment, empty range, interval range", func(t *testing.T) {
		legacySQL := `
			SELECT 4::GAUGE, [0, 10]::RANGE;
			SELECT 0.22::GAUGE_PERCENT;
			SELECT 75::GAUGE, [0, 33, 66, 100]::RANGE, ['#ee5674', '#ffd26a', '#6cbc87']::COLORS, ['Bad', 'Okay', 'Good']::LABELS;
			SELECT 50::GAUGE, []::RANGE;
			SELECT (INTERVAL '15 minutes')::GAUGE, [INTERVAL '0 minutes', INTERVAL '30 minutes', INTERVAL '60 minutes']::RANGE;
		`
		newSQL := `
			SELECT 4 AS "#gauge", [0, 10] AS "#range";
			SELECT 0.22 AS "#gauge.percent";
			SELECT 75 AS "#gauge", [0, 33, 66, 100] AS "#range", ['#ee5674', '#ffd26a', '#6cbc87'] AS "#colors", ['Bad', 'Okay', 'Good'] AS "#labels";
			SELECT 50 AS "#gauge", [] AS "#range";
			SELECT INTERVAL '15 minutes' AS "#gauge", [INTERVAL '0 minutes', INTERVAL '30 minutes', INTERVAL '60 minutes'] AS "#range";
		`
		assertDashboardParity(t, app, legacySQL, newSQL, nil, nil, true)
	})

	t.Run("boxplot: basic and Tukey 1.5x IQR with outlier_info produce identical GetResult", func(t *testing.T) {
		legacySQL := `
			SELECT
				grp::XAXIS AS "Group",
				BOXPLOT(val) AS "Dist"
			FROM (VALUES
				('One', 10), ('One', 20), ('One', 30), ('One', 40), ('One', 50),
				('Two', 15), ('Two', 25), ('Two', 40), ('Two', 45), ('Two', 65)
			) t(grp, val)
			GROUP BY grp
			ORDER BY grp;

			SELECT
				grp::XAXIS AS "Group",
				BOXPLOT(val, outlier_info := MAP {'Customer': cust}) AS "Latency",
				'#19b2ee'::COLOR,
				count() AS "Samples"
			FROM (VALUES
				('One', 10, ''), ('One', 20, ''), ('One', 30, ''), ('One', 40, ''), ('One', 50, ''), ('One', 90, 'Unicorn Inc.'),
				('Two', 15, ''), ('Two', 25, ''), ('Two', 40, ''), ('Two', 45, ''), ('Two', 65, '')
			) t(grp, val, cust)
			GROUP BY grp
			ORDER BY grp;
		`
		newSQL := `
			SELECT
				grp AS "#xaxis:Group",
				{
					'min': min(val),
					'q1': quantile_cont(val, 0.25),
					'median': median(val),
					'q3': quantile_cont(val, 0.75),
					'max': max(val)
				} AS "#boxplot:Dist"
			FROM (VALUES
				('One', 10), ('One', 20), ('One', 30), ('One', 40), ('One', 50),
				('Two', 15), ('Two', 25), ('Two', 40), ('Two', 45), ('Two', 65)
			) t(grp, val)
			GROUP BY grp
			ORDER BY grp;

			WITH raw(grp, val, cust) AS (
				VALUES
				('One', 10, ''), ('One', 20, ''), ('One', 30, ''), ('One', 40, ''), ('One', 50, ''), ('One', 90, 'Unicorn Inc.'),
				('Two', 15, ''), ('Two', 25, ''), ('Two', 40, ''), ('Two', 45, ''), ('Two', 65, '')
			),
			stats AS (
				SELECT
					grp,
					quantile_cont(val, 0.25) AS q1,
					median(val) AS med,
					quantile_cont(val, 0.75) AS q3,
					quantile_cont(val, 0.75) - quantile_cont(val, 0.25) AS iqr
				FROM raw
				GROUP BY grp
			)
			SELECT
				r.grp AS "#xaxis:Group",
				{
					'min': min(r.val) FILTER (WHERE r.val >= s.q1 - 1.5 * s.iqr),
					'q1': any_value(s.q1),
					'median': any_value(s.med),
					'q3': any_value(s.q3),
					'max': max(r.val) FILTER (WHERE r.val <= s.q3 + 1.5 * s.iqr),
					'outliers': coalesce(
						list({'value': r.val, 'Customer': r.cust})
							FILTER (WHERE r.val < s.q1 - 1.5 * s.iqr OR r.val > s.q3 + 1.5 * s.iqr),
						[]
					)
				} AS "#boxplot:Latency",
				'#19b2ee' AS "#color",
				count() AS "Samples"
			FROM raw r
			JOIN stats s ON r.grp = s.grp
			GROUP BY r.grp
			ORDER BY r.grp;
		`
		assertDashboardParity(t, app, legacySQL, newSQL, nil, nil, true)
	})

	t.Run("DATE axis granularity parity: daily, monthly, yearly", func(t *testing.T) {
		legacySQL := `
			SELECT d::XAXIS AS "Day", v::BARCHART AS "Val"
			FROM (VALUES (DATE '2025-01-01', 10), (DATE '2025-01-02', 20)) t(d, v);

			SELECT d::XAXIS AS "Month", v::LINECHART AS "Val"
			FROM (VALUES (DATE '2025-01-01', 10), (DATE '2025-02-01', 20)) t(d, v);

			SELECT d::XAXIS AS "Year", v::LINECHART AS "Val"
			FROM (VALUES (DATE '2024-01-01', 10), (DATE '2025-01-01', 20)) t(d, v);
		`
		newSQL := `
			SELECT d AS "#xaxis:Day", v AS "#barchart:Val"
			FROM (VALUES (DATE '2025-01-01', 10), (DATE '2025-01-02', 20)) t(d, v);

			SELECT d AS "#xaxis:Month", v AS "#linechart:Val"
			FROM (VALUES (DATE '2025-01-01', 10), (DATE '2025-02-01', 20)) t(d, v);

			SELECT d AS "#xaxis:Year", v AS "#linechart:Val"
			FROM (VALUES (DATE '2024-01-01', 10), (DATE '2025-01-01', 20)) t(d, v);
		`
		_, newRes := assertDashboardParity(t, app, legacySQL, newSQL, nil, nil, false)
		assert.Equal(t, "date", newRes.Sections[0].Queries[0].Columns[0].Type)
		assert.Equal(t, "month", newRes.Sections[0].Queries[1].Columns[0].Type)
		assert.Equal(t, "year", newRes.Sections[0].Queries[2].Columns[0].Type)
	})

	t.Run("controls, SET VARIABLE defaults, URL params, and downloads", func(t *testing.T) {
		legacySQL := `
			SET VARIABLE region = 'eu';
			SELECT code::DROPDOWN AS region, label::LABEL
			FROM (VALUES ('us', 'United States'), ('eu', 'Europe')) t(code, label);

			SET VARIABLE tags = ['b'];
			SELECT tag::DROPDOWN_MULTI AS tags, lbl::LABEL, cnt::VARCHAR::HINT
			FROM (VALUES ('a', 'Alpha', 3), ('b', 'Beta', 7)) t(tag, lbl, cnt);

			SELECT DATE '2025-03-01'::DATEPICKER AS dt;
			SELECT DATE '2025-01-01'::DATEPICKER_FROM AS start_dt, DATE '2025-01-31'::DATEPICKER_TO AS end_dt;

			SET VARIABLE search = 'init';
			SELECT 'Type here'::INPUT AS search;

			SELECT 'export-csv'::DOWNLOAD_CSV AS "CSV";
			SELECT getvariable('region') AS r, getvariable('tags') AS t, getvariable('dt')::VARCHAR AS d, getvariable('search') AS s;

			SELECT 'export-xlsx'::DOWNLOAD_XLSX AS "Excel";
			SELECT 1 AS a;

			SELECT 'export-json'::DOWNLOAD_JSON AS "JSON";
			SELECT 2 AS b;

			SELECT 'report'::DOWNLOAD_PDF AS "PDF", 'target-123'::ID;

			SELECT getvariable('region') AS r, getvariable('search') AS s, getvariable('dt')::VARCHAR AS d;
		`
		newSQL := `
			SET VARIABLE region = 'eu';
			SELECT code AS "#dropdown:region", label AS "#label"
			FROM (VALUES ('us', 'United States'), ('eu', 'Europe')) t(code, label);

			SET VARIABLE tags = ['b'];
			SELECT tag AS "#dropdown.multi:tags", lbl AS "#label", cnt AS "#hint"
			FROM (VALUES ('a', 'Alpha', 3), ('b', 'Beta', 7)) t(tag, lbl, cnt);

			SELECT DATE '2025-03-01' AS "#datepicker:dt";
			SELECT DATE '2025-01-01' AS "#datepicker.from:start_dt", DATE '2025-01-31' AS "#datepicker.to:end_dt";

			SET VARIABLE search = 'init';
			SELECT 'Type here' AS "#input:search";

			SELECT 'export-csv' AS "#download.csv:CSV";
			SELECT getvariable('region') AS r, getvariable('tags') AS t, getvariable('dt')::VARCHAR AS d, getvariable('search') AS s;

			SELECT 'export-xlsx' AS "#download.xlsx:Excel";
			SELECT 1 AS a;

			SELECT 'export-json' AS "#download.json:JSON";
			SELECT 2 AS b;

			SELECT 'report' AS "#download.pdf:PDF", 'target-123' AS "#id";

			SELECT getvariable('region') AS r, getvariable('search') AS s, getvariable('dt')::VARCHAR AS d;
		`
		assertDashboardParity(t, app, legacySQL, newSQL, nil, nil, true)

		// Also verify with explicit URL query params overriding defaults
		params := url.Values{
			"region": {"us"},
			"tags":   {"a", "b"},
			"dt":     {"2025-04-10"},
			"search": {"custom"},
		}
		assertDashboardParity(t, app, legacySQL, newSQL, params, nil, true)
	})

	t.Run("layout, sections, metadata, links, placeholder, css, reload, and nested tabs", func(t *testing.T) {
		legacySQL := `
			SELECT 'https://example.com/logo.png'::HEADER_IMAGE;
			SELECT 'https://example.com/terms'::FOOTER_LINK AS "Terms";
			SELECT TIMESTAMP '2099-01-01 00:00:00'::RELOAD;
			SELECT '.a { color: red; }'::CSS;
			SELECT '.b { color: blue; }'::CSS;

			SELECT 'Overview'::SECTION, 'Sub'::SUBTITLE, 'Tip'::TOOLTIP, 'sec-a, sec-b'::CLASS;
			SELECT 'Card'::LABEL, 'Card sub'::SUBTITLE, 'Card tip'::TOOLTIP, 'card-a'::CLASS, '/details'::LINK;
			SELECT 100 AS "Metric";
			SELECT ''::PLACEHOLDER;

			SELECT 'Hidden'::SECTION WHERE false;
			SELECT * FROM nonexistent_hidden_table;

			SELECT 'Main'::TAB AS main_tab, 'Main Tab'::LABEL, '3'::HINT, 'Main tip'::TOOLTIP, 'tab-cls'::CLASS;
			  SELECT 'Sub1'::TAB AS sub_tab;
			  SELECT 'In Sub1' AS "State";
			  SELECT 'Sub2'::TAB AS sub_tab;
			  SELECT * FROM nonexistent_inactive_subtab;
			  SELECT ''::TAB_END;
			SELECT 'After Inner'::SECTION;
			SELECT 'Still in Main' AS "Footer";

			SELECT 'Other'::TAB AS main_tab;
			SELECT * FROM nonexistent_inactive_maintab;
		`
		newSQL := `
			SELECT 'https://example.com/logo.png' AS "#header.image";
			SELECT 'https://example.com/terms' AS "#footer.link:Terms";
			SELECT TIMESTAMP '2099-01-01 00:00:00' AS "#reload";
			SELECT '.a { color: red; }' AS "#css";
			SELECT '.b { color: blue; }' AS "#css";

			SELECT 'Overview' AS "#section", 'Sub' AS "#subtitle", 'Tip' AS "#tooltip", 'sec-a, sec-b' AS "#class";
			SELECT 'Card' AS "#label", 'Card sub' AS "#subtitle", 'Card tip' AS "#tooltip", 'card-a' AS "#class", '/details' AS "#link";
			SELECT 100 AS "Metric";
			SELECT '' AS "#placeholder";

			SELECT 'Hidden' AS "#section" WHERE false;
			SELECT * FROM nonexistent_hidden_table;

			SELECT 'Main' AS "#tab:main_tab", 'Main Tab' AS "#label", '3' AS "#hint", 'Main tip' AS "#tooltip", 'tab-cls' AS "#class";
			  SELECT 'Sub1' AS "#tab:sub_tab";
			  SELECT 'In Sub1' AS "State";
			  SELECT 'Sub2' AS "#tab:sub_tab";
			  SELECT * FROM nonexistent_inactive_subtab;
			  SELECT '' AS "#tab.end";
			SELECT 'After Inner' AS "#section";
			SELECT 'Still in Main' AS "Footer";

			SELECT 'Other' AS "#tab:main_tab";
			SELECT * FROM nonexistent_inactive_maintab;
		`
		assertDashboardParity(t, app, legacySQL, newSQL, nil, nil, true)
	})

	t.Run("ValidateDashboardDownload and StreamQuery CSV/JSON/XLSX parity", func(t *testing.T) {
		ctx := context.Background()
		legacyDash := `
			SELECT 'report'::DOWNLOAD_PDF AS "PDF", 'target-xyz'::ID;
			SELECT 'data'::DOWNLOAD_CSV AS "CSV";
			SELECT 'Alpha' AS "Name", 0.5::PERCENT AS "Margin", 10 AS "Count";
			SELECT 'data'::DOWNLOAD_JSON AS "JSON";
			SELECT 'Alpha' AS "Name", 0.5::PERCENT AS "Margin", 10 AS "Count";
			SELECT 'data'::DOWNLOAD_XLSX AS "Excel";
			SELECT 'Alpha' AS "Name", 0.5::PERCENT AS "Margin", 10 AS "Count";
		`
		newDash := `
			SELECT 'report' AS "#download.pdf:PDF", 'target-xyz' AS "#id";
			SELECT 'data' AS "#download.csv:CSV";
			SELECT 'Alpha' AS "Name", 0.5 AS "#percent:Margin", 10 AS "Count";
			SELECT 'data' AS "#download.json:JSON";
			SELECT 'Alpha' AS "Name", 0.5 AS "#percent:Margin", 10 AS "Count";
			SELECT 'data' AS "#download.xlsx:Excel";
			SELECT 'Alpha' AS "Name", 0.5 AS "#percent:Margin", 10 AS "Count";
		`
		_, err := app.Sqlite.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at)
			VALUES ('dl-legacy', 'dashboard', 'DL Legacy', ?, datetime('now'), datetime('now')),
			       ('dl-new-p', 'dashboard', 'DL New', ?, datetime('now'), datetime('now'))`,
			legacyDash, newDash)
		require.NoError(t, err)

		// ValidateDashboardDownload parity
		okLegacy, err := ValidateDashboardDownload(app, ctx, "dl-legacy", "target-xyz", url.Values{}, nil)
		require.NoError(t, err)
		okNew, err := ValidateDashboardDownload(app, ctx, "dl-new-p", "target-xyz", url.Values{}, nil)
		require.NoError(t, err)
		assert.True(t, okLegacy)
		assert.Equal(t, okLegacy, okNew)

		// CSV parity
		var csvLegacy, csvNew bytes.Buffer
		require.NoError(t, StreamQueryCSV(app, ctx, "dl-legacy", url.Values{}, -1, nil, &csvLegacy))
		require.NoError(t, StreamQueryCSV(app, ctx, "dl-new-p", url.Values{}, -1, nil, &csvNew))
		assert.Equal(t, csvLegacy.String(), csvNew.String())
		assert.Equal(t, "Name,Margin,Count\nAlpha,0.5,10\n", csvNew.String())

		// JSON parity
		var jsonLegacy, jsonNew bytes.Buffer
		require.NoError(t, StreamQueryJSON(app, ctx, "dl-legacy", url.Values{}, -1, nil, &jsonLegacy))
		require.NoError(t, StreamQueryJSON(app, ctx, "dl-new-p", url.Values{}, -1, nil, &jsonNew))
		var arrLegacy, arrNew []map[string]any
		require.NoError(t, json.Unmarshal(jsonLegacy.Bytes(), &arrLegacy))
		require.NoError(t, json.Unmarshal(jsonNew.Bytes(), &arrNew))
		assert.Equal(t, arrLegacy, arrNew)

		// XLSX parity
		var xlsxLegacy, xlsxNew bytes.Buffer
		require.NoError(t, StreamQueryXLSX(app, ctx, "dl-legacy", url.Values{}, -1, nil, &xlsxLegacy))
		require.NoError(t, StreamQueryXLSX(app, ctx, "dl-new-p", url.Values{}, -1, nil, &xlsxNew))
		fLegacy, err := excelize.OpenReader(&xlsxLegacy)
		require.NoError(t, err)
		defer func() { _ = fLegacy.Close() }()
		fNew, err := excelize.OpenReader(&xlsxNew)
		require.NoError(t, err)
		defer func() { _ = fNew.Close() }()
		rowsLegacy, err := fLegacy.GetRows("Sheet1")
		require.NoError(t, err)
		rowsNew, err := fNew.GetRows("Sheet1")
		require.NoError(t, err)
		assert.Equal(t, rowsLegacy, rowsNew)
		assert.Equal(t, []string{"Name", "Margin", "Count"}, rowsNew[0])
	})

	t.Run("task schedule parity: init, timestamp, interval, and 1969 epoch sentinel", func(t *testing.T) {
		ctx := context.Background()

		// Init task
		tLegacy, typeLegacy, err := getNextTaskRun(app, ctx, `SELECT 'init'::SCHEDULE; SELECT 1;`)
		require.NoError(t, err)
		tNew, typeNew, err := getNextTaskRun(app, ctx, `SELECT 'init' AS "#schedule"; SELECT 1;`)
		require.NoError(t, err)
		assert.Equal(t, tLegacy, tNew)
		assert.Equal(t, typeLegacy, typeNew)
		assert.Equal(t, "init", typeNew)

		// Fixed future timestamp
		tLegacy, typeLegacy, err = getNextTaskRun(app, ctx, `SELECT TIMESTAMP '2099-06-15 12:00:00'::SCHEDULE;`)
		require.NoError(t, err)
		tNew, typeNew, err = getNextTaskRun(app, ctx, `SELECT TIMESTAMP '2099-06-15 12:00:00' AS "#schedule";`)
		require.NoError(t, err)
		assert.Equal(t, tLegacy, tNew)
		assert.Equal(t, typeLegacy, typeNew)

		// Timestamp equal to -1ms before Unix epoch must NOT be mistaken for 'init'
		nextRun, runType, err := getNextTaskRun(app, ctx, `SELECT TIMESTAMPTZ '1969-12-31 23:59:59.999+00'::SCHEDULE;`)
		require.NoError(t, err)
		assert.Nil(t, nextRun)
		assert.NotEqual(t, "init", runType)

		nextRun, runType, err = getNextTaskRun(app, ctx, `SELECT TIMESTAMPTZ '1969-12-31 23:59:59.999+00' AS "#schedule";`)
		require.NoError(t, err)
		assert.Nil(t, nextRun)
		assert.NotEqual(t, "init", runType)

		runRes, err := RunTask(app, ctx, `SELECT TIMESTAMPTZ '1969-12-31 23:59:59.999+00' AS "#schedule"; SELECT 1;`)
		require.NoError(t, err)
		assert.True(t, runRes.Success)
		assert.Equal(t, "single", runRes.ScheduleType)
		assert.Equal(t, int64(0), runRes.NextRunAt)
	})
}

func TestDuckDBTypeMatrixColumnTags(t *testing.T) {
	app, cleanup := setupNewSyntaxTestApp(t, true)
	defer cleanup()
	ctx := context.Background()

	t.Run("BOOLEAN and BLOB on #xaxis stringify properly, INTERVAL works on string tags", func(t *testing.T) {
		sql := `
			SELECT INTERVAL '2 hours' AS "#label";
			SELECT b AS "#xaxis", v AS "#barchart"
			FROM (VALUES (true, 10), (false, 20)) t(b, v);

			SELECT '\x41\x42'::BLOB AS "#xaxis", 5 AS "#barchart";

			SELECT INTERVAL '5 minutes' AS "#dropdown:dur";
			SELECT getvariable('dur') AS "Selected";
		`
		res, err := QueryDashboard(app, ctx, DashboardQuery{Content: sql, ID: "d-types"}, url.Values{}, nil)
		require.NoError(t, err)

		// Content section: boolean xaxis -> "true"/"false", blob xaxis -> "AB" (not base64)
		var contentQueries []Query
		for _, sec := range res.Sections {
			if sec.Type == "content" {
				contentQueries = append(contentQueries, sec.Queries...)
			}
		}
		require.Len(t, contentQueries, 3)
		assert.Equal(t, "2h", *contentQueries[0].Render.Label)
		assert.Equal(t, "string", contentQueries[0].Columns[0].Type)
		assert.Equal(t, "true", contentQueries[0].Rows[0][0])
		assert.Equal(t, "false", contentQueries[0].Rows[1][0])

		assert.Equal(t, "string", contentQueries[1].Columns[0].Type)
		assert.Equal(t, "AB", contentQueries[1].Rows[0][0])

		assert.Equal(t, "5m", contentQueries[2].Rows[0][0])
	})

	t.Run("gauge #range with NULL or NaN does not panic and produces valid JSON", func(t *testing.T) {
		for _, sql := range []string{
			`SELECT 50 AS "#gauge", [0, 50, NULL, 100] AS "#range";`,
			`SELECT 50 AS "#gauge", [0.0, 50.0, 'nan'::DOUBLE] AS "#range";`,
			`SELECT 50 AS "#gauge", [0.0, 50.0, 'inf'::DOUBLE] AS "#range";`,
			`SELECT 50 AS "#gauge", [] AS "#range";`,
		} {
			res, err := QueryDashboard(app, ctx, DashboardQuery{Content: sql, ID: "d-gauge-edge"}, url.Values{}, nil)
			require.NoError(t, err, "SQL failed: %s", sql)
			b, err := json.Marshal(res)
			require.NoError(t, err, "JSON marshal failed for: %s", sql)
			assert.Contains(t, string(b), `"type":"gauge"`)
		}
	})

	t.Run("gauge #labels with DATE[] and UUID[] format element types properly", func(t *testing.T) {
		sql := `
			SELECT
				50 AS "#gauge",
				[0, 50, 100] AS "#range",
				[DATE '2025-01-01', DATE '2025-06-01'] AS "#labels";
			SELECT
				50 AS "#gauge",
				[0, 50, 100] AS "#range",
				[UUID '12345678-1234-5678-1234-567812345678', UUID 'abcdefab-cdef-abcd-efab-cdefabcdefab'] AS "#labels";
		`
		res, err := QueryDashboard(app, ctx, DashboardQuery{Content: sql, ID: "d-gauge-lbl"}, url.Values{}, nil)
		require.NoError(t, err)
		qDate := res.Sections[0].Queries[0]
		assert.Equal(t, "2025-01-01", qDate.Render.GaugeCategories[0].Label)
		assert.Equal(t, "2025-06-01", qDate.Render.GaugeCategories[1].Label)
		qUUID := res.Sections[0].Queries[1]
		assert.Equal(t, "12345678-1234-5678-1234-567812345678", qUUID.Render.GaugeCategories[0].Label)
	})

	t.Run("datepicker ISO string with non-UTC offset normalizes consistently to UTC", func(t *testing.T) {
		sql := `
			SELECT '2025-02-15T23:30:00-05:00' AS "#datepicker:d";
			SELECT getvariable('d')::VARCHAR AS "Picked";
		`
		res, err := QueryDashboard(app, ctx, DashboardQuery{Content: sql, ID: "d-tz"}, url.Values{}, nil)
		require.NoError(t, err)
		dpCell := res.Sections[0].Queries[0].Rows[0][0].(int64)
		expectedDate := time.UnixMilli(dpCell).UTC().Format(time.DateOnly)
		assert.Equal(t, "2025-02-16", expectedDate)
		assert.Equal(t, expectedDate, res.Sections[1].Queries[0].Rows[0][0])
	})

	t.Run("SET VARIABLE defaults match DATE and UUID #dropdown values", func(t *testing.T) {
		sql := `
			SET VARIABLE pick_dt = DATE '2025-02-01';
			SELECT dt AS "#dropdown:pick_dt"
			FROM (VALUES (DATE '2025-01-01'), (DATE '2025-02-01')) t(dt);

			SET VARIABLE pick_id = UUID '12345678-1234-5678-1234-567812345678';
			SELECT uid AS "#dropdown:pick_id"
			FROM (VALUES (UUID '00000000-0000-0000-0000-000000000001'), (UUID '12345678-1234-5678-1234-567812345678')) t(uid);

			SELECT getvariable('pick_dt') AS dt, getvariable('pick_id') AS uid;
		`
		res, err := QueryDashboard(app, ctx, DashboardQuery{Content: sql, ID: "d-setvar"}, url.Values{}, nil)
		require.NoError(t, err)
		row := res.Sections[1].Queries[0].Rows[0]
		assert.Equal(t, "2025-02-01", row[0])
		assert.Equal(t, "12345678-1234-5678-1234-567812345678", row[1])
	})

	t.Run("DECIMAL(38,18) precision, HUGEINT, TIME subsecond, and #boxplot typed outlier info", func(t *testing.T) {
		sql := `
			SELECT
				'12345678901234567890.123456789012345678'::DECIMAL(38,18) AS "#dropdown:bigdec";
			SELECT
				'a' AS "#xaxis",
				{
					min: 1,
					q1: 2,
					median: 3,
					q3: 4,
					max: 5,
					outliers: [{
						value: 99,
						req_id: UUID '12345678-1234-5678-1234-567812345678',
						dur: INTERVAL '1 hour',
						dt: DATE '2025-05-01'
					}]
				} AS "#boxplot:Latency";
			SELECT
				TIME '12:34:56.789' AS "#category",
				1 AS "#xaxis",
				sum(1000000000000000::BIGINT) AS "#barchart";
			SELECT INTERVAL '5 minutes' AS "#reload", 1 AS extra;
		`
		res, err := QueryDashboard(app, ctx, DashboardQuery{Content: sql, ID: "d-prec"}, url.Values{}, nil)
		require.NoError(t, err)

		// DECIMAL(38,18) lossless stringification
		assert.Equal(t, "12345678901234567890.123456789012345678", res.Sections[0].Queries[0].Rows[0][0])

		// Boxplot typed outlier info formatting
		bpCell := res.Sections[1].Queries[0].Rows[0][1].(map[string]any)
		outliers := bpCell["outliers"].([]any)
		require.Len(t, outliers, 1)
		info := outliers[0].(map[string]any)["info"].(map[string]any)
		assert.Equal(t, "12345678-1234-5678-1234-567812345678", info["req_id"])
		assert.Equal(t, "1h", info["dur"])
		assert.Equal(t, "2025-05-01", info["dt"])

		// TIME subsecond preserved in #category
		assert.Equal(t, "12:34:56.789", res.Sections[1].Queries[1].Rows[0][0])

		// Multi-column #reload interval fallback maps to duration
		assert.Equal(t, "duration", res.Sections[1].Queries[2].Columns[0].Type)
		assert.Equal(t, int64(300000), res.Sections[1].Queries[2].Rows[0][0])
	})

	t.Run("StreamQueryJSON handles unnamed #tag columns without dropping data and serializes nested DECIMAL in #boxplot", func(t *testing.T) {
		_, err := app.Sqlite.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at)
			VALUES ('dl-unnamed', 'dashboard', 'DL Unnamed', ?, datetime('now'), datetime('now')),
			       ('dl-bp-json', 'dashboard', 'DL BP JSON', ?, datetime('now'), datetime('now'))`,
			`SELECT col0 AS "#xaxis", col1 AS "#barchart", col2 AS "#barchart"
			 FROM (VALUES ('A', 10, 20), ('B', 30, 40));`,
			`SELECT 'api' AS "#xaxis:Service",
			        {min: 1.5, q1: 2.5, median: 3.5, q3: 4.5, max: 5.5} AS "#boxplot:Latency";`)
		require.NoError(t, err)

		var buf bytes.Buffer
		require.NoError(t, StreamQueryJSON(app, ctx, "dl-unnamed", url.Values{}, -1, nil, &buf))
		var rows []map[string]any
		require.NoError(t, json.Unmarshal(buf.Bytes(), &rows))
		require.Len(t, rows, 2)
		assert.Equal(t, "A", rows[0]["xaxis"])
		assert.Equal(t, float64(10), rows[0]["barchart"])
		assert.Equal(t, float64(20), rows[0]["barchart_2"])

		var bpBuf bytes.Buffer
		require.NoError(t, StreamQueryJSON(app, ctx, "dl-bp-json", url.Values{}, -1, nil, &bpBuf))
		var bpRows []map[string]any
		require.NoError(t, json.Unmarshal(bpBuf.Bytes(), &bpRows))
		require.Len(t, bpRows, 1)
		latency := bpRows[0]["Latency"].(map[string]any)
		assert.Equal(t, float64(1.5), latency["min"])
		assert.Equal(t, float64(3.5), latency["median"])
		assert.Equal(t, float64(5.5), latency["max"])
	})
}

func TestSecurityRegressionsColumnTags(t *testing.T) {
	app, cleanup := setupNewSyntaxTestApp(t, true)
	defer cleanup()
	ctx := context.Background()

	t.Run("ValidateDashboard redacted mode blocks PIVOT exfiltration via duplicate modifier, invalid variable name, and comment oracle", func(t *testing.T) {
		const secret = "s3cr3t_tok3n_999"
		_, err := app.DuckDB.Exec(`CREATE TABLE sec_tbl (secret VARCHAR); INSERT INTO sec_tbl VALUES (?);`, secret)
		require.NoError(t, err)

		opts := ValidateOptions{RedactDataErrors: true}

		// 1. PIVOT + duplicate modifier exfiltration attempt
		err = ValidateDashboard(app, ctx, `
			PIVOT (
				SELECT '#barchart.a' || lower(hex(secret)) || '.a' || lower(hex(secret)) AS k, 1 AS v
				FROM sec_tbl LIMIT 1
			) ON k USING sum(v);
		`, opts)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "73336372")
		assert.NotContains(t, err.Error(), secret)

		// 2. PIVOT + invalid variable name (#dropdown:!secret) via temp table and direct PIVOT
		err = ValidateDashboard(app, ctx, `
			CREATE TEMP TABLE t_dd AS PIVOT (
				SELECT '#dropdown:!' || secret AS k, 'x' AS v FROM sec_tbl LIMIT 1
			) ON k USING first(v);
			SELECT * FROM t_dd;
		`, opts)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secret)
		assert.Contains(t, err.Error(), "name redacted")

		err = ValidateDashboard(app, ctx, `
			PIVOT (
				SELECT '#tab:!' || secret AS k, 'x' AS v FROM sec_tbl LIMIT 1
			) ON k USING first(v);
		`, opts)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secret)
		assert.Contains(t, err.Error(), "#tab queries must declare")

		// 3/4. Unknown `#name` columns are plain columns, so PIVOT-generated names
		// produce no error and therefore no error-message oracle.
		err = ValidateDashboard(app, ctx, `
			-- #a73 #a74 #a75
			PIVOT (
				SELECT '#a' || lower(substr(hex(secret), 1, 2)) AS k, 1 AS v
				FROM sec_tbl LIMIT 1
			) ON k USING sum(v);
		`, opts)
		require.NoError(t, err)

		err = ValidateDashboard(app, ctx, `
			CREATE TEMP TABLE t_piv_oracle AS (
				PIVOT (SELECT '#a' || lower(substr(hex(secret), 1, 2)) AS k, 1 AS v FROM sec_tbl LIMIT 1) ON k USING sum(v)
			);
			-- #a73
			SELECT * FROM t_piv_oracle;
		`, opts)
		require.NoError(t, err)

		// 5. Legitimate non-PIVOT invalid variable name in literal SQL still gives helpful error
		err = ValidateDashboard(app, ctx, `SELECT 'x' AS "#dropdown:bad var!";`, opts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bad var!")
	})

	t.Run("inactive JWT-protected tabs and hidden sections cannot be bypassed by single-quoted aliases or non-alias #tag identifiers", func(t *testing.T) {
		jwtVars := map[string]any{"role": "User"}

		// 1. Nested tab using single-quoted alias AS '#tab:sub' followed by AS "#tab.end"
		// must NOT prematurely close the outer JWT-protected 'Admin' tab!
		sqlSingleQuotedNested := `
			SELECT 'Admin' AS "#tab:role";
				SELECT 'Audit' AS '#tab:sub';
				SELECT 'admin_nested_secret' AS "Leak";
				SELECT '' AS "#tab.end";
				SELECT 'ADMIN_SECRET_AFTER_NESTED' AS "Leak";

			SELECT 'User' AS "#tab:role";
				SELECT 'safe_user_view' AS "OK";
		`
		res, err := QueryDashboard(app, ctx, DashboardQuery{Content: sqlSingleQuotedNested, ID: "d-jwt-tab"}, url.Values{}, jwtVars)
		require.NoError(t, err)
		b, err := json.Marshal(res)
		require.NoError(t, err)
		assert.NotContains(t, string(b), "ADMIN_SECRET_AFTER_NESTED")
		assert.NotContains(t, string(b), "admin_nested_secret")
		assert.Contains(t, string(b), "safe_user_view")

		// 2. Non-alias "#tab.end", "#section", "#css" inside CTE/multi-column/WHERE
		// inside an inactive JWT tab or hidden section must remain skipped.
		sqlNonAlias := `
			SELECT 'Admin' AS "#tab:role";
				WITH helper AS (SELECT '' AS "#tab.end") SELECT 'LEAK_FROM_CTE' AS "X" FROM helper;
				SELECT 1 AS a, 'x' AS "#tab:role", 'LEAK_FROM_MULTICOL' AS secret;
				SELECT '' AS "#css", 'LEAK_FROM_CSS_MULTICOL' AS secret;
			SELECT 'User' AS "#tab:role";
				SELECT 'safe_user_only' AS "OK";

			SELECT 'Hidden' AS "#section" WHERE false;
				WITH helper AS (SELECT '' AS "#section") SELECT 'LEAK_HIDDEN_CTE' AS "X" FROM helper;
				SELECT '' AS "#section", 'LEAK_HIDDEN_MULTICOL' AS secret;
				SELECT '' AS "#css", 'LEAK_HIDDEN_CSS' AS secret;
				CREATE TEMP TABLE "#input" AS SELECT 'LEAK_HIDDEN_DDL' AS x;
		`
		res, err = QueryDashboard(app, ctx, DashboardQuery{Content: sqlNonAlias, ID: "d-non-alias"}, url.Values{}, jwtVars)
		require.NoError(t, err)
		b, err = json.Marshal(res)
		require.NoError(t, err)
		assert.NotContains(t, string(b), "LEAK_")
		assert.Contains(t, string(b), "safe_user_only")

		// 3. StreamQueryCSV must reject downloading a query inside an inactive JWT tab
		// even if that query embeds "#tab.end" in a CTE!
		_, err = app.Sqlite.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at)
			VALUES ('dl-jwt-bypass', 'dashboard', 'JWT Tab', ?, datetime('now'), datetime('now'))`,
			sqlNonAlias)
		require.NoError(t, err)
		var csvBuf bytes.Buffer
		err = StreamQueryCSV(app, ctx, "dl-jwt-bypass", url.Values{}, 1, jwtVars, &csvBuf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not active")
	})

	t.Run("nested tabs only visible at runtime cannot close an outer JWT-protected tab", func(t *testing.T) {
		nestedForms := map[string]string{
			"column reference": `
				CREATE TEMP TABLE sub_tabs AS SELECT 'Audit' AS "#tab:sub";
				SELECT "#tab:sub" FROM sub_tabs;`,
			"select star subquery": `
				SELECT * FROM (SELECT 'Audit' AS "#tab:sub");`,
			"from-first subquery": `
				FROM (SELECT 'Audit' AS "#tab:sub");`,
		}
		for name, nested := range nestedForms {
			t.Run(name, func(t *testing.T) {
				content := `
					SELECT 'User' AS "#tab:role";
						SELECT 'safe_user_view' AS "OK";
					SELECT 'Admin' AS "#tab:role";
						` + nested + `
						SELECT 'admin_nested_secret' AS "Leak";
						SELECT '' AS "#tab.end";
						SELECT 'ADMIN_SECRET_AFTER_NESTED' AS "Leak";
				`
				// Inactive outer tab: must fail closed rather than leak.
				res, err := QueryDashboard(app, ctx, DashboardQuery{Content: content, ID: "d-rt-tab"}, url.Values{}, map[string]any{"role": "User"})
				if err == nil {
					b, mErr := json.Marshal(res)
					require.NoError(t, mErr)
					assert.NotContains(t, string(b), "ADMIN_SECRET_AFTER_NESTED")
					assert.NotContains(t, string(b), "admin_nested_secret")
				} else {
					assert.Contains(t, err.Error(), "#tab")
				}

				// Active outer tab: runtime-only tab is rejected.
				_, err = QueryDashboard(app, ctx, DashboardQuery{Content: content, ID: "d-rt-tab"}, url.Values{}, map[string]any{"role": "Admin"})
				require.Error(t, err)
				assert.Contains(t, err.Error(), "#tab queries must declare")

				// Download of the trailing secret must not succeed for the User viewer.
				appID := "dl-rt-tab-" + strings.ReplaceAll(name, " ", "-")
				_, err = app.Sqlite.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at)
					VALUES (?, 'dashboard', 'RT Tab', ?, datetime('now'), datetime('now'))`, appID, content)
				require.NoError(t, err)
				var csvBuf bytes.Buffer
				queries, splitErr := util.SplitSQLQueries(content)
				require.NoError(t, splitErr)
				lastIdx := len(queries) - 1
				_ = StreamQueryCSV(app, ctx, appID, url.Values{}, lastIdx, map[string]any{"role": "User"}, &csvBuf)
				assert.NotContains(t, csvBuf.String(), "ADMIN_SECRET_AFTER_NESTED")
			})
		}
	})

	t.Run("unknown #name columns are plain columns", func(t *testing.T) {
		res, err := QueryDashboard(app, ctx, DashboardQuery{
			Content: `SELECT 42 AS "#orders", 'x' AS "#id_old";`,
			ID:      "d-plain-hash",
		}, url.Values{}, nil)
		require.NoError(t, err)
		b, err := json.Marshal(res)
		require.NoError(t, err)
		assert.Contains(t, string(b), "#orders")
		assert.Contains(t, string(b), "#id_old")
	})

	t.Run("static PDF #id with DuckDB prefix alias", func(t *testing.T) {
		_, err := QueryDashboard(app, ctx, DashboardQuery{
			Content: `SELECT 'Report' AS "#download.pdf", "#id": 'abc';`,
			ID:      "d-prefix-id",
		}, url.Values{}, nil)
		require.NoError(t, err)
	})

	t.Run("static PDF #id edge cases: implicit alias and parens allowed; CTE/UNION/variable rejected", func(t *testing.T) {
		res, err := QueryDashboard(app, ctx, DashboardQuery{
			Content: `SELECT ('dash-ok') "#id", 'report' AS "#download.pdf:PDF";`,
			ID:      "src",
		}, url.Values{}, nil)
		require.NoError(t, err)
		assert.Equal(t, "api/dashboards/dash-ok/download/report.pdf", res.Sections[0].Queries[0].Rows[0][1])

		for _, dynamicSQL := range []string{
			`SELECT 'a' || 'b' AS "#id", 'r' AS "#download.pdf";`,
			`SELECT 'safe' AS "#id", 'r' AS "#download.pdf" UNION ALL SELECT 'evil', 'r';`,
			`WITH c AS (SELECT 'evil' AS x) SELECT x AS "#id", 'r' AS "#download.pdf" FROM c;`,
			`SELECT * FROM (SELECT 'evil' AS "#id", 'r' AS "#download.pdf");`,
		} {
			_, err := QueryDashboard(app, ctx, DashboardQuery{Content: dynamicSQL, ID: "src"}, url.Values{}, nil)
			require.ErrorIs(t, err, ErrDynamicDownloadPDFID, "expected dynamic PDF ID rejection for: %s", dynamicSQL)
		}
	})
}
