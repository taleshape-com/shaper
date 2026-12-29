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

const LEGACY_TYPE_NAME_SET = new Set(LEGACY_TYPE_NAMES);

const BOXPLOT_NON_CALL_PREV_KEYWORDS = new Set([
  "TABLE",
  "VIEW",
  "INTO",
  "WITH",
  "AS",
  "MACRO",
  "FUNCTION",
  "EXISTS",
  "FROM",
  "JOIN",
  "CREATE",
  "REPLACE",
  "DROP",
  "ALTER",
  "TEMP",
  "TEMPORARY",
  "RECURSIVE",
]);

function isSqlIdentChar (ch: string): boolean {
  return (
    (ch >= "a" && ch <= "z") ||
    (ch >= "A" && ch <= "Z") ||
    (ch >= "0" && ch <= "9") ||
    ch === "_"
  );
}

function isWordStart (ch: string): boolean {
  return (ch >= "a" && ch <= "z") || (ch >= "A" && ch <= "Z") || ch === "_";
}

function isAllDigits (s: string): boolean {
  if (s.length === 0) return false;
  for (let i = 0; i < s.length; i++) {
    if (s[i] < "0" || s[i] > "9") return false;
  }
  return true;
}

function matchDollarTag (sql: string, start: number): string | null {
  if (sql[start] !== "$") return null;
  if (start > 0 && (isSqlIdentChar(sql[start - 1]) || sql[start - 1] === "$")) {
    return null;
  }
  let i = start + 1;
  if (i < sql.length && sql[i] >= "0" && sql[i] <= "9") {
    return null;
  }
  while (i < sql.length) {
    const ch = sql[i];
    if (ch === "$") {
      return sql.slice(start, i + 1);
    }
    if (!isSqlIdentChar(ch)) {
      return null;
    }
    i++;
  }
  return null;
}

function skipSingleQuoted (sql: string, start: number, isEscape: boolean): number {
  let i = start + 1;
  const n = sql.length;
  while (i < n) {
    if (isEscape && sql[i] === "\\" && i + 1 < n) {
      i += 2;
      continue;
    }
    if (sql[i] === "'") {
      if (i + 1 < n && sql[i + 1] === "'") {
        i += 2;
        continue;
      }
      return i + 1;
    }
    i++;
  }
  return n;
}

function readDoubleQuoted (sql: string, start: number): { value: string; end: number } {
  const parts: string[] = [];
  let i = start + 1;
  const n = sql.length;
  while (i < n) {
    if (sql[i] === "\"") {
      if (i + 1 < n && sql[i + 1] === "\"") {
        parts.push("\"");
        i += 2;
        continue;
      }
      return { value: parts.join(""), end: i + 1 };
    }
    parts.push(sql[i]);
    i++;
  }
  return { value: parts.join(""), end: n };
}

/**
 * Strips SQL comments (-- and /* ... *\/) and the interiors of single-quoted,
 * double-quoted, and dollar-quoted literals.
 */
export function stripSqlCommentsAndStrings (sql: string): string {
  const out: string[] = [];
  let i = 0;
  const n = sql.length;

  while (i < n) {
    const ch = sql[i];
    const next = i + 1 < n ? sql[i + 1] : "";

    if (ch === "-" && next === "-") {
      out.push(" ");
      i += 2;
      while (i < n && sql[i] !== "\n" && sql[i] !== "\r") {
        i++;
      }
      continue;
    }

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

    if ((ch === "e" || ch === "E") && next === "'") {
      const prev = i > 0 ? sql[i - 1] : "";
      if (!isSqlIdentChar(prev) && prev !== "$") {
        out.push("''");
        i = skipSingleQuoted(sql, i + 1, true);
        continue;
      }
    }

    if (ch === "'") {
      out.push("''");
      i = skipSingleQuoted(sql, i, false);
      continue;
    }

    if (ch === "\"") {
      out.push("\"\"");
      i = readDoubleQuoted(sql, i).end;
      continue;
    }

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

type TokKind =
  | "none"
  | "word"
  | "quotedIdent"
  | "colonColon"
  | "lparen"
  | "rparen"
  | "dot"
  | "lbracket"
  | "rbracket"
  | "other";

type CastState = "none" | "afterAs" | "hasType" | "inArrayBracket";

interface ParenFrame {
  isCast: boolean;
  state: CastState;
  typeName: string;
}

/**
 * Returns true if the SQL text uses deprecated Shaper SQL type-tag syntax
 * (::TYPE, CAST(... AS TYPE), TRY_CAST(... AS TYPE), or BOXPLOT(...)).
 * Uses a single-pass O(n) tokenizer matching server/core/column_tags.go.
 */
export function containsLegacyTypeTagSyntax (sql: string): boolean {
  if (!sql || !sql.trim()) {
    return false;
  }

  const n = sql.length;
  let prevKind: TokKind = "none";
  let prevVal = "";
  let prevPrevKind: TokKind = "none";
  let prevPrevVal = "";

  let afterColonColon = false;
  let colonTypeName = "";

  const parenStack: ParenFrame[] = [];

  const updateTopCastFrame = (kind: TokKind, val: string) => {
    if (parenStack.length === 0) return;
    const top = parenStack[parenStack.length - 1];
    if (!top.isCast) return;

    switch (top.state) {
    case "none":
      if (kind === "word" && val === "AS") {
        top.state = "afterAs";
        top.typeName = "";
      }
      break;
    case "afterAs":
      if (kind === "word" || kind === "quotedIdent") {
        top.state = "hasType";
        top.typeName = val;
      } else {
        top.state = "none";
        top.typeName = "";
      }
      break;
    case "hasType":
      if (kind === "dot") {
        top.state = "afterAs";
        top.typeName = "";
      } else if (kind === "lbracket") {
        top.state = "inArrayBracket";
      } else if (kind === "word" && val === "AS") {
        top.state = "afterAs";
        top.typeName = "";
      } else {
        top.state = "none";
        top.typeName = "";
      }
      break;
    case "inArrayBracket":
      if (kind === "rbracket") {
        top.state = "hasType";
      } else if (kind !== "other" || !isAllDigits(val)) {
        top.state = "none";
        top.typeName = "";
      }
      break;
    }
  };

  let i = 0;
  while (i < n) {
    const ch = sql[i];

    // Whitespace
    if (
      ch === " " ||
      ch === "\t" ||
      ch === "\n" ||
      ch === "\r" ||
      ch === "\f" ||
      ch === "\v"
    ) {
      i++;
      continue;
    }

    const next = i + 1 < n ? sql[i + 1] : "";

    // Line comment
    if (ch === "-" && next === "-") {
      i += 2;
      while (i < n && sql[i] !== "\n" && sql[i] !== "\r") {
        i++;
      }
      continue;
    }

    // Block comment (supports nesting)
    if (ch === "/" && next === "*") {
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

    let kind: TokKind;
    let val = "";

    if ((ch === "e" || ch === "E") && next === "'") {
      const prev = i > 0 ? sql[i - 1] : "";
      if (!isSqlIdentChar(prev) && prev !== "$") {
        kind = "other";
        i = skipSingleQuoted(sql, i + 1, true);
      } else {
        kind = "word";
        val = "E";
        i++;
      }
    } else if (ch === "'") {
      kind = "other";
      i = skipSingleQuoted(sql, i, false);
    } else if (ch === "\"") {
      const res = readDoubleQuoted(sql, i);
      kind = "quotedIdent";
      val = res.value.toUpperCase();
      i = res.end;
    } else if (ch === "$") {
      const tag = matchDollarTag(sql, i);
      if (tag) {
        kind = "other";
        const endIdx = sql.indexOf(tag, i + tag.length);
        i = endIdx === -1 ? n : endIdx + tag.length;
      } else {
        kind = "other";
        i++;
      }
    } else if (ch === ":" && next === ":") {
      kind = "colonColon";
      i += 2;
    } else if (ch === "(") {
      kind = "lparen";
      i++;
    } else if (ch === ")") {
      kind = "rparen";
      i++;
    } else if (ch === ".") {
      kind = "dot";
      i++;
    } else if (ch === "[") {
      kind = "lbracket";
      i++;
    } else if (ch === "]") {
      kind = "rbracket";
      i++;
    } else if (isWordStart(ch)) {
      const start = i;
      i++;
      while (i < n && (isSqlIdentChar(sql[i]) || sql[i] === "$")) {
        i++;
      }
      kind = "word";
      val = sql.slice(start, i).toUpperCase();
    } else if (ch >= "0" && ch <= "9") {
      const start = i;
      i++;
      while (i < n && sql[i] >= "0" && sql[i] <= "9") {
        i++;
      }
      kind = "other";
      val = sql.slice(start, i);
    } else {
      kind = "other";
      i++;
    }

    // Handle ::TYPE / ::main.TYPE / ::"TYPE"
    if (afterColonColon) {
      if (colonTypeName === "") {
        if (kind === "word" || kind === "quotedIdent") {
          colonTypeName = val;
        } else {
          afterColonColon = false;
        }
      } else if (kind === "dot") {
        colonTypeName = "";
      } else {
        if (LEGACY_TYPE_NAME_SET.has(colonTypeName)) {
          return true;
        }
        afterColonColon = false;
        colonTypeName = "";
      }
    }
    if (kind === "colonColon") {
      afterColonColon = true;
      colonTypeName = "";
    }

    // Handle BOXPLOT(...) macro calls (excluding DDL/DML/CTE/alias/other-schema calls)
    if (kind === "lparen" && prevKind === "word" && prevVal === "BOXPLOT") {
      const isNonCall =
        (prevPrevKind === "word" && BOXPLOT_NON_CALL_PREV_KEYWORDS.has(prevPrevVal)) ||
        prevPrevKind === "dot";
      if (!isNonCall) {
        return true;
      }
    }

    // Handle CAST(... AS TYPE) / TRY_CAST(... AS TYPE) via O(n) paren stack
    if (kind === "lparen") {
      if (parenStack.length > 0 && parenStack[parenStack.length - 1].isCast) {
        parenStack[parenStack.length - 1].state = "none";
        parenStack[parenStack.length - 1].typeName = "";
      }
      const isCast =
        prevKind === "word" &&
        (prevVal === "CAST" || prevVal === "TRY_CAST") &&
        prevPrevKind !== "dot";
      parenStack.push({ isCast, state: "none", typeName: "" });
    } else if (kind === "rparen") {
      if (parenStack.length > 0) {
        const top = parenStack.pop()!;
        if (top.isCast && top.state === "hasType" && LEGACY_TYPE_NAME_SET.has(top.typeName)) {
          return true;
        }
        if (parenStack.length > 0 && parenStack[parenStack.length - 1].isCast) {
          parenStack[parenStack.length - 1].state = "none";
          parenStack[parenStack.length - 1].typeName = "";
        }
      }
    } else {
      updateTopCastFrame(kind, val);
    }

    prevPrevKind = prevKind;
    prevPrevVal = prevVal;
    prevKind = kind;
    prevVal = val;
  }

  if (afterColonColon && colonTypeName !== "" && LEGACY_TYPE_NAME_SET.has(colonTypeName)) {
    return true;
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
    parts.push("server init-sql (--init-sql / --init-sql-file)");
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

export const LEGACY_SYNTAX_DISMISS_STORAGE_KEY =
  "shaper-dismiss-legacy-syntax-warning";

export function isLegacySyntaxBannerDismissed (summary: DeprecatedSyntaxSummary): boolean {
  try {
    const raw = localStorage.getItem(LEGACY_SYNTAX_DISMISS_STORAGE_KEY);
    if (!raw) return false;
    const parsed = JSON.parse(raw) as Partial<DeprecatedSyntaxSummary>;
    if (
      typeof parsed.dashboards !== "number" ||
      typeof parsed.tasks !== "number" ||
      typeof parsed.initSql !== "boolean"
    ) {
      return false;
    }
    return (
      summary.dashboards <= parsed.dashboards &&
      summary.tasks <= parsed.tasks &&
      (!summary.initSql || parsed.initSql)
    );
  } catch {
    return false;
  }
}

export function dismissLegacySyntaxBanner (summary: DeprecatedSyntaxSummary): void {
  try {
    localStorage.setItem(
      LEGACY_SYNTAX_DISMISS_STORAGE_KEY,
      JSON.stringify({
        dashboards: summary.dashboards,
        tasks: summary.tasks,
        initSql: summary.initSql,
      }),
    );
  } catch {
    // Ignore localStorage errors
  }
}

export function clearLegacySyntaxBannerDismissal (): void {
  try {
    localStorage.removeItem(LEGACY_SYNTAX_DISMISS_STORAGE_KEY);
  } catch {
    // Ignore localStorage errors
  }
}
