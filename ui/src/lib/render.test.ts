// SPDX-License-Identifier: MPL-2.0

import { describe, it, expect, afterEach } from "vitest";
import {
  formatValue,
  scopeDashboardCSS,
  parseCssFormatValue,
  getComputedDateFormats,
  NULL_DISPLAY,
  NULL_TOOLTIP_HTML,
  isNullValue,
  formatCategoryName,
  formatTooltipValueHtml,
} from "./render";
import { formatDatePattern } from "./dateUtils";

describe("formatValue with numbers", () => {
  const columnType = "number";
  const shouldFormat = true;

  it("should not format integer with <= 4 digits", () => {
    expect(formatValue(0, columnType, shouldFormat)).toBe("0");
    expect(formatValue(12, columnType, shouldFormat)).toBe("12");
    expect(formatValue(123, columnType, shouldFormat)).toBe("123");
    expect(formatValue(1234, columnType, shouldFormat)).toBe("1234");
    expect(formatValue(-1234, columnType, shouldFormat)).toBe("-1234");
  });

  it("should format integer with >= 5 digits using thin space", () => {
    expect(formatValue(12345, columnType, shouldFormat)).toBe("12 345");
    expect(formatValue(123456, columnType, shouldFormat)).toBe("123 456");
    expect(formatValue(1234567, columnType, shouldFormat)).toBe("1 234 567");
    expect(formatValue(-12345, columnType, shouldFormat)).toBe("-12 345");
  });

  it("should not format non-integer with <= 4 digits on both sides", () => {
    expect(formatValue(1234.5678, columnType, shouldFormat)).toBe("1234.5678");
    expect(formatValue(-1234.5678, columnType, shouldFormat)).toBe("-1234.5678");
  });

  it("should format non-integer with >= 5 digits on left side, but <= 4 on right", () => {
    expect(formatValue(12345.5678, columnType, shouldFormat)).toBe("12 345.5678");
    expect(formatValue(-12345.5678, columnType, shouldFormat)).toBe("-12 345.5678");
  });

  it("should format non-integer with <= 4 digits on left side, but >= 5 on right", () => {
    expect(formatValue(1234.56789, columnType, shouldFormat)).toBe("1234.567 89");
    expect(formatValue(1234.567891, columnType, shouldFormat)).toBe("1234.567 891");
    expect(formatValue(1234.5678912, columnType, shouldFormat)).toBe("1234.567 891 2");
    expect(formatValue(-1234.5678912, columnType, shouldFormat)).toBe("-1234.567 891 2");
  });

  it("should format non-integer with >= 5 digits on both sides", () => {
    expect(formatValue(12345.56789, columnType, shouldFormat)).toBe("12 345.567 89");
    expect(formatValue(123456.5678912, columnType, shouldFormat)).toBe("123 456.567 891 2");
    expect(formatValue(-123456.5678912, columnType, shouldFormat)).toBe("-123 456.567 891 2");
  });

  it("should respect shortFormat by rounding to 2 decimal places before formatting", () => {
    // shortFormat = true should round 12345.6789 to 12345.68, then format to 12 345.68
    expect(formatValue(12345.6789, columnType, shouldFormat, true)).toBe("12 345.68");
    expect(formatValue(1234.5678, columnType, shouldFormat, true)).toBe("1234.57");
    expect(formatValue(12.345, columnType, shouldFormat, true)).toBe("12.35");
  });

  it("should not format if shouldFormatNumbers is false or columnType is not number", () => {
    expect(formatValue(12345, "number", false)).toBe(12345);
    expect(formatValue(12345, "year", true)).toBe("1970"); // parsed as timestamp 12345ms -> 1970
  });

  it("should handle exponents safely by leaving them as-is", () => {
    expect(formatValue(1.234567e+10, columnType, shouldFormat)).toBe("12 345 670 000"); // 11 digits, so it formats to 12 345 670 000
    // If it actually returns 'e' in string representation (e.g. 1e+20)
    expect(formatValue(1e21, columnType, shouldFormat)).toBe("1e+21");
  });

  it("should strip IEEE-754 floating-point arithmetic noise", () => {
    expect(formatValue(0.1 + 0.2, columnType, shouldFormat)).toBe("0.3");
    expect(formatValue(0.14 + 0.28 + 0.58, columnType, shouldFormat)).toBe("1");
  });
});

describe("formatValue with timestamp", () => {
  it("should include hour and minute when shortFormat is true", () => {
    const formatted = formatValue("2024-01-15T08:30:00Z", "timestamp", true, true);
    expect(formatted).toContain("08:30");
    expect(formatted).not.toContain(":00");
  });

  it("should include seconds when shortFormat is false", () => {
    const formatted = formatValue("2024-01-15T08:30:45Z", "timestamp", true, false);
    expect(formatted).toContain("08:30:45");
  });
});

describe("formatValue with struct, map, object", () => {
  it("should stringify struct object value", () => {
    const val = { name: "Alice", age: 30 };
    expect(formatValue(val, "struct")).toBe(JSON.stringify(val));
    expect(formatValue(val, "map")).toBe(JSON.stringify(val));
    expect(formatValue(val, "object")).toBe(JSON.stringify(val));
  });
});

describe("scopeDashboardCSS", () => {
  it("should return empty string for empty input", () => {
    expect(scopeDashboardCSS("", "shaper-instance-123")).toBe("");
  });

  it("should scope rules to the specific instance class", () => {
    const css = ".card { padding: 16px; }\nh1 { color: red; }";
    const scoped = scopeDashboardCSS(css, "shaper-instance-123");
    expect(scoped).toContain("@scope (.shaper-instance-123)");
    expect(scoped).toContain(".shaper-instance-123 {");
    expect(scoped).toContain(".card { padding: 16px; }");
    expect(scoped).toContain("h1 { color: red; }");
  });

  it("should drop @import rules (including escaped/uppercase variants) instead of hoisting them", () => {
    const css = `@import url("https://fonts.googleapis.com/css?family=Inter");
@IMPORT "https://evil.example/a.css";
@\\69 mport url("https://evil.example/b.css");
.card { border-radius: 4px; }`;
    const scoped = scopeDashboardCSS(css, "shaper-instance-abc");
    expect(scoped).not.toContain("@import");
    expect(scoped).not.toContain("fonts.googleapis.com");
    expect(scoped).not.toContain("evil.example");
    expect(scoped.startsWith("@supports")).toBe(true);
    expect(scoped).toContain("@scope (.shaper-instance-abc)");
    expect(scoped).toContain(".card { border-radius: 4px; }");
  });

  it("should prevent unbalanced braces and malformed strings from escaping the scope wrapper", () => {
    const payloads = [
      "} } body { background: red !important; } {",
      ".card { color: red; } } } html { display: none; }",
      ".card { color: red;",
      ".a { content: \"unclosed\n} } body { background: red; }\"; }",
      "@media print { .a { color: red; }",
    ];
    for (const payload of payloads) {
      const scoped = scopeDashboardCSS(payload, "shaper-instance-safe");
      if (!scoped) continue;
      // Count braces outside strings to verify wrapper stays strictly balanced
      let depth = 0;
      let inStr: string | null = null;
      for (let i = 0; i < scoped.length; i++) {
        const c = scoped[i];
        if (inStr) {
          if (c === "\\") { i++; continue; }
          if (c === inStr) inStr = null;
          continue;
        }
        if (c === "\"" || c === "'") { inStr = c; continue; }
        if (c === "{") depth++;
        if (c === "}") {
          depth--;
          expect(depth).toBeGreaterThanOrEqual(0);
        }
      }
      expect(depth).toBe(0);
      expect(scoped).not.toContain("body {");
      expect(scoped).not.toContain("html {");
    }
  });

  it("should block hash and dimension token differential breakouts (10url(/*), #url(/*))", () => {
    const payloads = [
      ".a { --x: 10url(/*); --y: \"*/ ) } } } body { background: red !important; } @media all { .b { --z: \"; }",
      ".a { --x: #url(/*); --y: \"*/ ) } } } body { background: red !important; } @media all { .b { --z: \"; }",
      ".a { --x: #0url(/*); --y: \"*/ ) } } } body { background: red !important; } @media all { .b { --z: \"; }",
      ".a { --x: .5url(/*); --y: \"*/ ) } } } body { background: red !important; } @media all { .b { --z: \"; }",
      ".a { --x: -1url(/*); --y: \"*/ ) } } } body { background: red !important; } @media all { .b { --z: \"; }",
      ".a { --x: 1e2url(/*); --y: \"*/ ) } } } body { background: red !important; } @media all { .b { --z: \"; }",
    ];
    for (const payload of payloads) {
      const scoped = scopeDashboardCSS(payload, "shaper-instance-diff");
      expect(scoped).not.toContain("body { background: red");
    }
  });

  it("should not corrupt CSS escapes or re-synthesize </style> via HTML comment markers", () => {
    const resynth1 = scopeDashboardCSS(".a { content: \"</st<-->!--yle><script>alert(1)</script>\"; }", "shaper-instance-s");
    expect(resynth1.toLowerCase()).not.toContain("</style");

    const resynth2 = scopeDashboardCSS(".a { --x: </st---->>yle><script>alert(1)</script>; }", "shaper-instance-s");
    expect(resynth2.toLowerCase()).not.toContain("</style");

    const escBreak = scopeDashboardCSS(".a { content: \"\\-->\"; --x: \" } } } body { background: red !important; } @media all { .c { --y: \"; }", "shaper-instance-s");
    expect(escBreak).not.toContain("\"\\\"\"");
    expect(escBreak).toContain("\\--\\>");

    const bangEnd = scopeDashboardCSS(".a { content: \"--!>\"; }", "shaper-instance-s");
    expect(bangEnd).not.toContain("--!>");
    expect(bangEnd).toContain("--!\\>");
  });

  it("should block CSS nesting fallback escapes (&, nested :has(&), :has(:root), :not(html), :root + *)", () => {
    const css = [
      "*:has(&) { background: red; }",
      "div:has(&) { display: none; }",
      "div { body:has(&) { background: red; } }",
      ":root { *:has(&) { background: red; } }",
      ":root { & + * { display: none; } }",
      "*:has(:root) { background: red; }",
      "*:not(html) { background: red; }",
      "div:not(body) { display: none; }",
      ":is(div, :root) { background: red; }",
      ":root + * { display: none; }",
      "body ~ * { background: red; }",
      "html.dark + nav { display: none; }",
      "+ * { display: none; }",
      "~ nav { background: red; }",
      ".a, + * { display: none; }",
      "@media all { + * { display: none; } }",
      ":root { + * { display: none; } }",
      ":root { color: blue; ~ * { background: red; } }",
      ".ok { color: green; &:hover { color: lime; } }",
    ].join("\n");
    const scoped = scopeDashboardCSS(css, "shaper-instance-nest");
    expect(scoped).not.toContain("background: red");
    expect(scoped).not.toContain("display: none");
    expect(scoped).toContain(".ok { color: green; &:hover { color: lime; } }");
  });

  it("should drop disallowed global at-rules (@charset, @page, @property, @font-face, @keyframes, @layer) and escape closing style tags", () => {
    const css = `@charset "UTF-8";
@page { margin: 0; }
@property --x { syntax: "*"; inherits: false; }
@font-face { font-family: "Inter"; src: url("https://evil.example/blank.woff2"); }
@keyframes spin { from { opacity: 0; } to { opacity: 1; } }
@layer base { body { color: red; } }
.card { content: "</style><script>alert(1)</script>"; }`;
    const scoped = scopeDashboardCSS(css, "shaper-instance-at");
    expect(scoped).not.toContain("@charset");
    expect(scoped).not.toContain("@page");
    expect(scoped).not.toContain("@property");
    expect(scoped).not.toContain("@font-face");
    expect(scoped).not.toContain("@keyframes");
    expect(scoped).not.toContain("@layer");
    expect(scoped).not.toContain("evil.example");
    expect(scoped).not.toContain("</style>");
    expect(scoped).toContain("<\\/style>");
  });

  it("should not rewrite body/html inside class names, attribute values, functional args, or declaration values", () => {
    const css = ".card-body { content: \"body\"; font-family: body; }\n[data-part=\"html\"] { color: red; }\n.el::part(body) { color: blue; }\nhtml.dark .card { color: white; }";
    const scoped = scopeDashboardCSS(css, "shaper-instance-sel");
    expect(scoped).toContain(".card-body { content: \"body\"; font-family: body; }");
    expect(scoped).toContain("[data-part=\"html\"] { color: red; }");
    expect(scoped).toContain(".el::part(body) { color: blue; }");
    expect(scoped).toContain(":scope.dark .card { color: white; }");
    expect(scoped).toContain("&.dark .card { color: white; }");
  });

  it("should reject invalid scopeClass values", () => {
    expect(scopeDashboardCSS(".a { color: red; }", "bad) { } body {")).toBe("");
  });

  it("should map body, html, :root to :scope in @scope block and & in nesting block", () => {
    const css = "body { background: #121212; }\nhtml { font-size: 16px; }\n:root { --accent: blue; }";
    const scoped = scopeDashboardCSS(css, "shaper-instance-xyz");
    // Under @scope block
    expect(scoped).toContain(":scope { background: #121212; }");
    expect(scoped).toContain(":scope { font-size: 16px; }");
    expect(scoped).toContain(":scope { --accent: blue; }");
    // Under nesting fallback block
    expect(scoped).toContain("& { background: #121212; }");
    expect(scoped).toContain("& { font-size: 16px; }");
    expect(scoped).toContain("& { --accent: blue; }");
  });

  it("should scope @media print with :root rules", () => {
    const css = `:root { --shaper-date-format: "DD.MM.YYYY"; }
@media print {
  :root { --shaper-date-format: "YYYY-MM-DD"; }
}`;
    const scoped = scopeDashboardCSS(css, "shaper-instance-print");
    expect(scoped).toContain("@media print {\n  :scope { --shaper-date-format: \"YYYY-MM-DD\"; }");
    expect(scoped).toContain("@media print {\n  & { --shaper-date-format: \"YYYY-MM-DD\"; }");
  });
});

describe("formatDatePattern and custom CSS date/datetime formats", () => {
  const sampleDate = new Date("2026-01-05T15:04:09.007Z"); // Monday

  it("formats common Moment/Day.js date and datetime tokens in UTC", () => {
    expect(formatDatePattern(sampleDate, "YYYY-MM-DD")).toBe("2026-01-05");
    expect(formatDatePattern(sampleDate, "DD.MM.YYYY")).toBe("05.01.2026");
    expect(formatDatePattern(sampleDate, "MM/DD/YYYY")).toBe("01/05/2026");
    expect(formatDatePattern(sampleDate, "yyyy-MM-dd")).toBe("2026-01-05");
    expect(formatDatePattern(sampleDate, "YY-M-D")).toBe("26-1-5");
    expect(formatDatePattern(sampleDate, "D MMM YYYY")).toBe("5 Jan 2026");
    expect(formatDatePattern(sampleDate, "MMMM D, YYYY")).toBe("January 5, 2026");
    expect(formatDatePattern(sampleDate, "ddd, MMM D, YYYY")).toBe("Mon, Jan 5, 2026");
    expect(formatDatePattern(sampleDate, "dddd")).toBe("Monday");
    expect(formatDatePattern(sampleDate, "YYYY-MM-DD HH:mm:ss")).toBe("2026-01-05 15:04:09");
    expect(formatDatePattern(sampleDate, "YYYY-MM-DD hh:mm:ss A")).toBe("2026-01-05 03:04:09 PM");
    expect(formatDatePattern(sampleDate, "h:m:s a")).toBe("3:4:9 pm");
    expect(formatDatePattern(sampleDate, "YYYY-MM-DD[T]HH:mm:ss.SSS[Z]")).toBe("2026-01-05T15:04:09.007Z");
  });

  it("handles midnight and noon in 12-hour format", () => {
    expect(formatDatePattern(new Date("2026-01-05T00:05:00Z"), "HH:mm / hh:mm A")).toBe("00:05 / 12:05 AM");
    expect(formatDatePattern(new Date("2026-01-05T12:05:00Z"), "HH:mm / hh:mm A")).toBe("12:05 / 12:05 PM");
  });

  it("formats strftime-style specifiers", () => {
    expect(formatDatePattern(sampleDate, "%Y-%m-%d")).toBe("2026-01-05");
    expect(formatDatePattern(sampleDate, "%d.%m.%Y %H:%M:%S")).toBe("05.01.2026 15:04:09");
    expect(formatDatePattern(sampleDate, "%a, %b %e, %Y %I:%M %p %%")).toBe("Mon, Jan 5, 2026 03:04 PM %");
  });

  it("applies dateFormat and datetimeFormat in formatValue", () => {
    const ts = Date.UTC(2026, 0, 5, 15, 4, 9);
    expect(formatValue(ts, "date", true, false, { dateFormat: "YYYY-MM-DD" })).toBe("2026-01-05");
    expect(formatValue(ts, "date", true, true, { dateFormat: "DD/MM/YYYY" })).toBe("05/01/2026");
    expect(formatValue(ts, "timestamp", true, false, { datetimeFormat: "YYYY-MM-DD HH:mm:ss" })).toBe("2026-01-05 15:04:09");
    expect(formatValue(ts, "hour", true, false, { datetimeFormat: "YYYY-MM-DD HH:mm" })).toBe("2026-01-05 15:04");

    // When only dateFormat is set, timestamp and hour derive deterministic UTC formats
    expect(formatValue(ts, "timestamp", true, false, { dateFormat: "YYYY-MM-DD" })).toBe("2026-01-05 15:04:09");
    expect(formatValue(ts, "timestamp", true, true, { dateFormat: "YYYY-MM-DD" })).toBe("2026-01-05 15:04");
    expect(formatValue(ts, "hour", true, false, { dateFormat: "DD.MM.YYYY" })).toBe("05.01.2026 15:04");

    // Explicit datetimeFormat takes precedence over dateFormat for timestamp
    expect(formatValue(ts, "timestamp", true, false, {
      dateFormat: "YYYY-MM-DD",
      datetimeFormat: "DD.MM.YYYY HH:mm",
    })).toBe("05.01.2026 15:04");
  });

  it("parses CSS custom property values with or without quotes and keywords", () => {
    expect(parseCssFormatValue("YYYY-MM-DD")).toBe("YYYY-MM-DD");
    expect(parseCssFormatValue(" \"YYYY-MM-DD\" ")).toBe("YYYY-MM-DD");
    expect(parseCssFormatValue("'DD.MM.YYYY HH:mm'")).toBe("DD.MM.YYYY HH:mm");
    expect(parseCssFormatValue("")).toBeUndefined();
    expect(parseCssFormatValue("\"\"")).toBeUndefined();
    expect(parseCssFormatValue("none")).toBeUndefined();
    expect(parseCssFormatValue("AUTO")).toBeUndefined();
    expect(parseCssFormatValue("var(--shaper-date-format)")).toBeUndefined();
  });

  describe("reading --shaper-date-format and --shaper-datetime-format from computed CSS", () => {
    const origDocument = global.document;
    const origWindow = global.window;

    afterEach(() => {
      global.document = origDocument;
      global.window = origWindow;
    });

    it("reads scoped CSS variables and allows resetting with auto", () => {
      const mockRoot = { id: "root" } as any;
      const mockScope = {
        id: "scope",
        closest: (sel: string) => (sel === ".shaper-scope" ? mockScope : null),
      } as any;

      global.document = {
        documentElement: mockRoot,
        querySelector: (sel: string) => (sel.includes(".shaper-scope") ? mockScope : null),
      } as any;

      let scopeDateFmt = "\"DD.MM.YYYY\"";
      let scopeDatetimeFmt = "\"DD.MM.YYYY HH:mm\"";
      global.window = {
        getComputedStyle: (el: any) => ({
          getPropertyValue: (prop: string) => {
            if (el === mockScope) {
              if (prop === "--shaper-date-format") return scopeDateFmt;
              if (prop === "--shaper-datetime-format") return scopeDatetimeFmt;
            }
            if (el === mockRoot) {
              if (prop === "--shaper-date-format") return "\"YYYY-MM-DD\"";
            }
            return "";
          },
        }),
      } as any;

      expect(getComputedDateFormats(mockScope)).toEqual({
        dateFormat: "DD.MM.YYYY",
        datetimeFormat: "DD.MM.YYYY HH:mm",
      });

      const ts = Date.UTC(2026, 0, 5, 15, 4, 9);
      // Fallback call to formatValue without explicit dateFormats reads computed CSS
      expect(formatValue(ts, "date")).toBe("05.01.2026");
      expect(formatValue(ts, "timestamp")).toBe("05.01.2026 15:04");

      // Scoped auto resets even when :root has a value
      scopeDateFmt = "auto";
      scopeDatetimeFmt = "none";
      expect(getComputedDateFormats(mockScope)).toEqual({
        dateFormat: undefined,
        datetimeFormat: undefined,
      });
    });
  });
});

describe("NULL display helpers", () => {
  it("formatValue continues returning empty string for null and undefined", () => {
    expect(formatValue(null, "string")).toBe("");
    expect(formatValue(undefined, "number", true)).toBe("");
  });

  it("isNullValue distinguishes null/undefined from falsy non-null values", () => {
    expect(isNullValue(null)).toBe(true);
    expect(isNullValue(undefined)).toBe(true);
    expect(isNullValue("")).toBe(false);
    expect(isNullValue(0)).toBe(false);
    expect(isNullValue(false)).toBe(false);
    expect(isNullValue(NaN)).toBe(false);
  });

  it("formatCategoryName renders em-dash for null/undefined and preserves other values", () => {
    expect(formatCategoryName(null)).toBe(NULL_DISPLAY);
    expect(formatCategoryName(undefined)).toBe(NULL_DISPLAY);
    expect(formatCategoryName("")).toBe("");
    expect(formatCategoryName(0)).toBe("0");
    expect(formatCategoryName(false)).toBe("false");
    expect(formatCategoryName("Line 1\nLine 2")).toBe("Line 1 Line 2");
  });

  it("formatTooltipValueHtml renders .shaper-null span for null/undefined and encodes values", () => {
    expect(formatTooltipValueHtml(null, "string")).toBe(NULL_TOOLTIP_HTML);
    expect(formatTooltipValueHtml(undefined, "number")).toBe(NULL_TOOLTIP_HTML);
    expect(formatTooltipValueHtml(0, "number")).toBe("0");
    expect(formatTooltipValueHtml(false, "boolean")).toBe("NO");
    expect(formatTooltipValueHtml("<script>", "string")).toBe("&lt;script&gt;");
  });
});
