// SPDX-License-Identifier: MPL-2.0

import type { DeprecatedSyntaxSummary } from "./types";

// Keep in sync with dbTypes in server/core/custom_types.go.
const LEGACY_TYPE_NAMES = [
  "BARCHART_STACKED_PERCENT",
  "BARCHART_PERCENT_STACKED",
  "SCATTERPLOT_CATEGORY",
  "SCATTERPLOT_PERCENT",
  "DONUTCHART_CATEGORY",
  "DONUTCHART_PERCENT",
  "LINECHART_CATEGORY",
  "LINECHART_PERCENT",
  "BARCHART_CATEGORY",
  "PIECHART_CATEGORY",
  "SCATTERPLOT_COLOR",
  "BARCHART_PERCENT",
  "BARCHART_STACKED",
  "PIECHART_PERCENT",
  "LINECHART_COLOR",
  "DATEPICKER_FROM",
  "BARCHART_COLOR",
  "DROPDOWN_MULTI",
  "PIECHART_COLOR",
  "DATEPICKER_TO",
  "DOWNLOAD_JSON",
  "DOWNLOAD_XLSX",
  "GAUGE_PERCENT",
  "DOWNLOAD_CSV",
  "DOWNLOAD_PDF",
  "HEADER_IMAGE",
  "SCHEDULE_ALL",
  "FOOTER_LINK",
  "LINK_NEWTAB",
  "PLACEHOLDER",
  "SCATTERPLOT",
  "TEXT_MEDIUM",
  "BAND_LOWER",
  "BAND_UPPER",
  "DATEPICKER",
  "DONUTCHART",
  "TEXT_LARGE",
  "TEXT_SMALL",
  "LINECHART",
  "BARCHART",
  "CATEGORY",
  "DROPDOWN",
  "PIECHART",
  "SCHEDULE",
  "SUBTITLE",
  "COMPARE",
  "PERCENT",
  "SECTION",
  "TAB_END",
  "TOOLTIP",
  "COLORS",
  "LABELS",
  "RELOAD",
  "CLASS",
  "COLOR",
  "GAUGE",
  "INPUT",
  "LABEL",
  "RANGE",
  "TREND",
  "XAXIS",
  "XLINE",
  "YAXIS",
  "YLINE",
  "HINT",
  "LINK",
  "CSS",
  "TAB",
  "ID",
];

const legacyNamesPattern = LEGACY_TYPE_NAMES.join("|");
const legacyColonTypeRegex = new RegExp(`::\\s*(?:${legacyNamesPattern})\\b`, "i");
const legacyCastOpenRegex = /\b(?:TRY_)?CAST\s*\(/gi;
const legacyCastAsSuffixRegex = new RegExp(`\\bAS\\s+(?:${legacyNamesPattern})\\s*$`, "i");
const legacyBoxplotCallRegex = /\bBOXPLOT\s*\(/i;

function matchDollarTag (sql: string, start: number): string | null {
  if (sql[start] !== "$") return null;
  let i = start + 1;
  while (i < sql.length) {
    const ch = sql[i];
    if (ch === "$") {
      return sql.slice(start, i + 1);
    }
    const isValid =
      (ch >= "a" && ch <= "z") ||
      (ch >= "A" && ch <= "Z") ||
      ch === "_" ||
      (i > start + 1 && ch >= "0" && ch <= "9");
    if (!isValid) {
      return null;
    }
    i++;
  }
  return null;
}

/**
 * Strips SQL comments (-- and /* ... *\/) and the interiors of single-quoted,
 * double-quoted, and dollar-quoted literals so legacy syntax scanning does not
 * false-positive on comments or string constants.
 */
export function stripSqlCommentsAndStrings (sql: string): string {
  const out: string[] = [];
  let i = 0;
  const n = sql.length;

  while (i < n) {
    const ch = sql[i];
    const next = i + 1 < n ? sql[i + 1] : "";

    // Line comment
    if (ch === "-" && next === "-") {
      out.push(" ");
      i += 2;
      while (i < n && sql[i] !== "\n" && sql[i] !== "\r") {
        i++;
      }
      continue;
    }

    // Block comment (supports nesting)
    if (ch === "/" && next === "*") {
      out.push(" ");
      i += 2;
      let depth = 1;
      while (i < n && depth > 0) {
        if (sql[i] === "/" && i + 1 < n && sql[i + 1] === "*") {
          depth++;
          i += 2;
        } else if (sql[i] === "*" && i + 1 < n && sql[i + 1] === "/") {
          depth--;
          i += 2;
        } else {
          i++;
        }
      }
      continue;
    }

    // E'...' escape string
    if ((ch === "e" || ch === "E") && next === "'") {
      const prev = i > 0 ? sql[i - 1] : "";
      const isIdentChar = /[a-zA-Z0-9_$]/.test(prev);
      if (!isIdentChar) {
        out.push("''");
        i += 2;
        while (i < n) {
          if (sql[i] === "\\" && i + 1 < n) {
            i += 2;
            continue;
          }
          if (sql[i] === "'") {
            if (i + 1 < n && sql[i + 1] === "'") {
              i += 2;
              continue;
            }
            i++;
            break;
          }
          i++;
        }
        continue;
      }
    }

    // Single-quoted string
    if (ch === "'") {
      out.push("''");
      i++;
      while (i < n) {
        if (sql[i] === "'") {
          if (i + 1 < n && sql[i + 1] === "'") {
            i += 2;
            continue;
          }
          i++;
          break;
        }
        i++;
      }
      continue;
    }

    // Double-quoted identifier
    if (ch === "\"") {
      out.push("\"\"");
      i++;
      while (i < n) {
        if (sql[i] === "\"") {
          if (i + 1 < n && sql[i + 1] === "\"") {
            i += 2;
            continue;
          }
          i++;
          break;
        }
        i++;
      }
      continue;
    }

    // Dollar-quoted string
    if (ch === "$") {
      const tag = matchDollarTag(sql, i);
      if (tag) {
        out.push("''");
        const endIdx = sql.indexOf(tag, i + tag.length);
        if (endIdx === -1) {
          break;
        }
        i = endIdx + tag.length;
        continue;
      }
    }

    out.push(ch);
    i++;
  }

  return out.join("");
}

/**
 * Returns true if the SQL text uses deprecated Shaper SQL type-tag syntax
 * (::TYPE, CAST(... AS TYPE), TRY_CAST(... AS TYPE), or BOXPLOT(...)).
 */
export function containsLegacyTypeTagSyntax (sql: string): boolean {
  if (!sql || !sql.trim()) {
    return false;
  }
  const stripped = stripSqlCommentsAndStrings(sql);
  if (legacyColonTypeRegex.test(stripped)) {
    return true;
  }
  if (legacyBoxplotCallRegex.test(stripped)) {
    return true;
  }

  legacyCastOpenRegex.lastIndex = 0;
  let match: RegExpExecArray | null;
  while ((match = legacyCastOpenRegex.exec(stripped)) !== null) {
    const openIdx = match.index + match[0].length - 1;
    let depth = 1;
    for (let i = openIdx + 1; i < stripped.length; i++) {
      if (stripped[i] === "(") {
        depth++;
      } else if (stripped[i] === ")") {
        depth--;
        if (depth === 0) {
          const inner = stripped.slice(openIdx + 1, i);
          if (legacyCastAsSuffixRegex.test(inner)) {
            return true;
          }
          break;
        }
      }
    }
  }
  return false;
}

export function formatDeprecatedSyntaxSummary (summary: DeprecatedSyntaxSummary): string {
  const parts: string[] = [];
  if (summary.dashboards > 0) {
    parts.push(`${summary.dashboards} ${summary.dashboards === 1 ? "dashboard" : "dashboards"}`);
  }
  if (summary.tasks > 0) {
    parts.push(`${summary.tasks} ${summary.tasks === 1 ? "task" : "tasks"}`);
  }
  if (summary.initSql) {
    parts.push("init-sql (--init-sql / --init-sql-file)");
  }
  if (parts.length === 0) {
    return "";
  }
  if (parts.length === 1) {
    return parts[0];
  }
  if (parts.length === 2) {
    return `${parts[0]} and ${parts[1]}`;
  }
  return `${parts.slice(0, -1).join(", ")}, and ${parts[parts.length - 1]}`;
}
