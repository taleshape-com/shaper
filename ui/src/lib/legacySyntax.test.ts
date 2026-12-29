// SPDX-License-Identifier: MPL-2.0

import { describe, it, expect } from "vitest";
import {
  containsLegacyTypeTagSyntax,
  formatDeprecatedSyntaxSummary,
} from "./legacySyntax";

describe("containsLegacyTypeTagSyntax", () => {
  it.each([
    ["legacy ::SECTION", "SELECT 'Hello'::SECTION"],
    ["legacy ::barchart with space", "SELECT y:: barchart FROM t"],
    ["legacy ::BARCHART_STACKED_PERCENT", "SELECT y::BARCHART_STACKED_PERCENT FROM t"],
    ["legacy chained cast ::DATE::DATEPICKER_FROM", "SELECT min(ts)::DATE::DATEPICKER_FROM FROM t"],
    ["legacy schema-qualified ::main.SECTION", "SELECT 'Hi'::main.SECTION"],
    ["legacy catalog-qualified ::memory.main.BARCHART", "SELECT x::memory.main.BARCHART FROM t"],
    ["legacy double-quoted ::SECTION", "SELECT 'Hi'::\"SECTION\""],
    ["legacy array ::LABEL[]", "SELECT [1]::LABEL[]"],
    ["legacy ::SCHEDULE", "SELECT INTERVAL '1h'::SCHEDULE;"],
    ["legacy ::SCHEDULE_ALL", "SELECT 'init'::SCHEDULE_ALL;"],
    ["legacy CAST", "SELECT CAST(x AS LABEL) FROM t"],
    ["legacy schema-qualified CAST", "SELECT CAST(x AS main.LABEL) FROM t"],
    ["legacy double-quoted CAST", "SELECT CAST(x AS \"LABEL\") FROM t"],
    ["legacy array CAST", "SELECT CAST(x AS LABEL[]) FROM t"],
    ["legacy TRY_CAST with nested parens", "SELECT TRY_CAST(COALESCE(x, '2026-01-01') AS DATEPICKER_FROM) FROM t"],
    ["legacy BOXPLOT macro", "SELECT cat::XAXIS, BOXPLOT(val) FROM t GROUP BY cat"],
    ["legacy lowercase boxplot call", "SELECT boxplot(val, {'id': id}) FROM t"],
    ["dollar in identifier does not swallow rest", "SELECT foo$a$bar, x::BARCHART FROM t"],
    ["double dollar in identifier does not swallow rest", "SELECT a$$, x::BARCHART FROM t"],
    ["positional $1$ does not swallow rest", "SELECT $1$, x::BARCHART FROM t"],
    ["digit dollar in identifier does not swallow rest", "SELECT col$1$2, x::BARCHART FROM t"],
    ["non-ASCII identifier ending in e before string literal", "SELECT äe, 'str', x::BARCHART FROM t"],
  ])("detects %s", (_label, sql) => {
    expect(containsLegacyTypeTagSyntax(sql)).toBe(true);
  });

  it.each([
    ["empty string", ""],
    ["new #tag syntax", "SELECT x AS \"#xaxis\", y AS \"#barchart.stacked.percent:Revenue\" FROM t"],
    ["new #boxplot struct syntax", "SELECT {'min': 1, 'q1': 2, 'median': 3, 'q3': 4, 'max': 5} AS \"#boxplot\""],
    ["new #schedule syntax", "SELECT INTERVAL '1h' AS \"#schedule\";"],
    ["standard DuckDB casts", "SELECT x::INTEGER, y::VARCHAR, CAST(z AS DOUBLE) FROM t"],
    ["line comment", "-- SELECT x::BARCHART, BOXPLOT(v)\nSELECT x AS \"#barchart\" FROM t"],
    ["block comment", "/* SELECT CAST(x AS LABEL) */\nSELECT x AS \"#label\" FROM t"],
    ["nested block comment", "/* outer /* inner x::LABEL */ still comment x::SECTION */\nSELECT 1"],
    ["single-quoted string", "SELECT 'x::BARCHART CAST(x AS LABEL) BOXPLOT(x)' AS \"#label\""],
    ["escape single-quoted string", "SELECT E'escaped \\' x::BARCHART' AS \"#label\""],
    ["non-ASCII identifier before single quote is not E-string", "SELECT äe'\\' || x::INTEGER FROM t"],
    ["double-quoted alias", "SELECT x AS \"foo::BARCHART\" FROM t"],
    ["unclosed double quote after ::", "SELECT x::\"SECTION"],
    ["dollar-quoted string", "SELECT $$ x::BARCHART BOXPLOT(v) $$ AS \"#text.small\""],
    ["non-legacy CAST followed by unrelated AS LABEL", "SELECT CAST(a AS VARCHAR), (SELECT 1 AS LABEL) FROM t"],
    ["non-legacy CAST wrapping subquery with AS LABEL", "SELECT CAST((SELECT 1 AS LABEL) AS VARCHAR) FROM t"],
    ["column named boxplot without call", "SELECT boxplot AS \"#barchart\" FROM t"],
    ["CREATE TABLE boxplot", "CREATE TABLE boxplot (a INT, b DOUBLE);"],
    ["CREATE TEMP TABLE IF NOT EXISTS boxplot", "CREATE TEMP TABLE IF NOT EXISTS boxplot (a INT);"],
    ["INSERT INTO boxplot", "INSERT INTO boxplot (a, b) VALUES (1, 2);"],
    ["CTE named boxplot", "WITH boxplot (min, q1, q2, q3, max) AS (SELECT 1, 2, 3, 4, 5) SELECT * FROM boxplot"],
    ["second CTE named boxplot with column list", "WITH raw AS (SELECT 1), boxplot(min, q1, q2, q3, max) AS (SELECT 1, 2, 3, 4, 5) SELECT * FROM boxplot"],
    ["table alias boxplot with AS", "SELECT * FROM (VALUES (1)) AS boxplot(x)"],
    ["table alias boxplot without AS", "SELECT * FROM (VALUES (1)) boxplot(x)"],
    ["external schema boxplot call", "SELECT other_schema.boxplot(x) FROM t"],
  ])("does not flag %s", (_label, sql) => {
    expect(containsLegacyTypeTagSyntax(sql)).toBe(false);
  });

  it("handles adversarial nested/unclosed CAST in linear time", () => {
    const start = performance.now();
    expect(containsLegacyTypeTagSyntax("CAST(".repeat(50000))).toBe(false);
    expect(
      containsLegacyTypeTagSyntax("CAST(".repeat(20000) + "1" + " AS INT)".repeat(20000)),
    ).toBe(false);
    expect(performance.now() - start).toBeLessThan(1000);
  });
});

describe("formatDeprecatedSyntaxSummary", () => {
  it("formats singular and plural combinations cleanly", () => {
    expect(
      formatDeprecatedSyntaxSummary({ dashboards: 0, tasks: 0, initSql: false }),
    ).toBe("");
    expect(
      formatDeprecatedSyntaxSummary({ dashboards: 1, tasks: 0, initSql: false }),
    ).toBe("1 dashboard");
    expect(
      formatDeprecatedSyntaxSummary({ dashboards: 3, tasks: 1, initSql: false }),
    ).toBe("3 dashboards and 1 task");
    expect(
      formatDeprecatedSyntaxSummary({ dashboards: 2, tasks: 4, initSql: true }),
    ).toBe("2 dashboards, 4 tasks, and server init-sql (--init-sql / --init-sql-file)");
    expect(
      formatDeprecatedSyntaxSummary({ dashboards: 0, tasks: 0, initSql: true }),
    ).toBe("server init-sql (--init-sql / --init-sql-file)");
  });
});
