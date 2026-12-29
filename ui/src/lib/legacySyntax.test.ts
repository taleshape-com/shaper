// SPDX-License-Identifier: MPL-2.0

import { describe, it, expect } from "vitest";
import {
  containsLegacyTypeTagSyntax,
  formatDeprecatedSyntaxSummary,
  stripSqlCommentsAndStrings,
} from "./legacySyntax";

describe("containsLegacyTypeTagSyntax", () => {
  it.each([
    ["legacy ::SECTION", "SELECT 'Hello'::SECTION"],
    ["legacy ::barchart with space", "SELECT y:: barchart FROM t"],
    ["legacy ::BARCHART_STACKED_PERCENT", "SELECT y::BARCHART_STACKED_PERCENT FROM t"],
    ["legacy ::SCHEDULE", "SELECT INTERVAL '1h'::SCHEDULE;"],
    ["legacy ::SCHEDULE_ALL", "SELECT 'init'::SCHEDULE_ALL;"],
    ["legacy CAST", "SELECT CAST(x AS LABEL) FROM t"],
    ["legacy TRY_CAST with nested parens", "SELECT TRY_CAST(COALESCE(x, '2026-01-01') AS DATEPICKER_FROM) FROM t"],
    ["legacy BOXPLOT macro", "SELECT cat::XAXIS, BOXPLOT(val) FROM t GROUP BY cat"],
    ["legacy lowercase boxplot call", "SELECT boxplot(val, {'id': id}) FROM t"],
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
    ["double-quoted identifier", "SELECT x AS \"foo::BARCHART\" FROM t"],
    ["dollar-quoted string", "SELECT $$ x::BARCHART BOXPLOT(v) $$ AS \"#text.small\""],
    ["non-legacy CAST followed by unrelated AS LABEL", "SELECT CAST(a AS VARCHAR), (SELECT 1 AS LABEL) FROM t"],
    ["column named boxplot without call", "SELECT boxplot AS \"#barchart\" FROM t"],
  ])("does not flag %s", (_label, sql) => {
    expect(containsLegacyTypeTagSyntax(sql)).toBe(false);
  });

  it("strips SQL comments and string literals accurately", () => {
    const out = stripSqlCommentsAndStrings(
      "SELECT 'a::LABEL' -- b::BARCHART\n, \"c::XAXIS\" /* d::SECTION */ FROM t",
    );
    expect(out).not.toContain("LABEL");
    expect(out).not.toContain("BARCHART");
    expect(out).not.toContain("XAXIS");
    expect(out).not.toContain("SECTION");
    expect(out).toContain("FROM t");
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
    ).toBe("2 dashboards, 4 tasks, and init-sql (--init-sql / --init-sql-file)");
    expect(
      formatDeprecatedSyntaxSummary({ dashboards: 0, tasks: 0, initSql: true }),
    ).toBe("init-sql (--init-sql / --init-sql-file)");
  });
});
