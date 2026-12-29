// SPDX-License-Identifier: MPL-2.0

import { Column } from "./types";
import * as echarts from "echarts/core";
import { getComputedCssValue } from "./chartUtils";
import { formatDatePattern } from "./dateUtils";

export type DateFormatOptions = {
  dateFormat?: string;
  datetimeFormat?: string;
};

export function parseCssFormatValue (raw: string | null | undefined): string | undefined {
  if (!raw) return undefined;
  const trimmed = raw.trim();
  if (!trimmed || trimmed.startsWith("var(--")) return undefined;
  let unquoted = trimmed;
  if (
    (unquoted.startsWith("\"") && unquoted.endsWith("\"") && unquoted.length >= 2) ||
    (unquoted.startsWith("'") && unquoted.endsWith("'") && unquoted.length >= 2)
  ) {
    unquoted = unquoted.slice(1, -1);
  }
  const normalized = unquoted.trim();
  if (!normalized || normalized.toLowerCase() === "none" || normalized.toLowerCase() === "auto") {
    return undefined;
  }
  return unquoted;
}

export function getComputedDateFormats (target?: Element | string | null): DateFormatOptions {
  if (typeof document === "undefined") {
    return {};
  }
  const dateFormat = parseCssFormatValue(getComputedCssValue("--shaper-date-format", target));
  const datetimeFormat = parseCssFormatValue(getComputedCssValue("--shaper-datetime-format", target));
  return { dateFormat, datetimeFormat };
}

// We interpret the dates as local time to disaply them the same way no matter which timezone a user is in.
// Two people in the same company should be looking at the same timestamps, no matter where they are right now.
// The backend returns dates as unix timestamp integers in milliseconds, but this function works for strings as well
function parseLocalDate (d: string | number) {
  return new Date(d);
}

export function formatIntegerPart (str: string): string {
  if (str.length < 5) return str;
  return str.replace(/\B(?=(\d{3})+(?!\d))/g, "\u2009");
}

export function formatFractionPart (str: string): string {
  if (str.length < 5) return str;
  const parts: string[] = [];
  for (let i = 0; i < str.length; i += 3) {
    parts.push(str.slice(i, i + 3));
  }
  return parts.join("\u2009");
}

export const formatValue = (
  value: string | number | boolean | null | undefined | Record<string, any>,
  columnType: Column["type"],
  shouldFormatNumbers?: boolean,
  shortFormat?: boolean | number,
  dateFormats?: DateFormatOptions,
): string | number => {
  if (value === null || value === undefined) {
    return "";
  }
  if (columnType === "array" || columnType === "object" || columnType === "struct" || columnType === "map" || typeof value === "object") {
    return JSON.stringify(value);
  }
  if (typeof value === "boolean") {
    return value ? "YES" : "NO";
  }
  const d = parseLocalDate(value);
  if (columnType === "year") {
    return d.getFullYear().toString();
  }
  if (columnType === "month") {
    return d.toLocaleString(navigator.languages, { year: "numeric", month: "short", timeZone: "UTC" });
  }
  if (columnType === "date") {
    const { dateFormat } = dateFormats ?? getComputedDateFormats();
    if (dateFormat && !isNaN(d.getTime())) {
      return formatDatePattern(d, dateFormat);
    }
    return d.toLocaleString(navigator.languages, { year: "numeric", month: shortFormat ? "numeric" : "short", day: "numeric", timeZone: "UTC", weekday: shortFormat ? undefined : "short" });
  }
  if (columnType === "hour") {
    const { dateFormat, datetimeFormat } = dateFormats ?? getComputedDateFormats();
    if (!isNaN(d.getTime())) {
      if (datetimeFormat) {
        return formatDatePattern(d, datetimeFormat);
      }
      if (dateFormat) {
        return formatDatePattern(d, `${dateFormat} HH:mm`);
      }
    }
    return d.toLocaleString(navigator.languages, { year: shortFormat ? undefined : "numeric", month: shortFormat ? "numeric" : "short", day: "numeric", hour: "numeric", minute: shortFormat ? undefined : "2-digit", timeZone: "UTC", weekday: shortFormat ? undefined : "short" });
  }
  if (columnType === "timestamp") {
    const { dateFormat, datetimeFormat } = dateFormats ?? getComputedDateFormats();
    if (!isNaN(d.getTime())) {
      if (datetimeFormat) {
        return formatDatePattern(d, datetimeFormat);
      }
      if (dateFormat) {
        return formatDatePattern(d, shortFormat ? `${dateFormat} HH:mm` : `${dateFormat} HH:mm:ss`);
      }
    }
    return d.toLocaleString(navigator.languages, { year: "numeric", month: shortFormat ? "numeric" : "short", day: "numeric", hour: "numeric", minute: "2-digit", second: shortFormat ? undefined : "2-digit", hourCycle: "h24", timeZone: "UTC" });
  }
  if (columnType === "duration" && !value) {
    return "0";
  }
  if (typeof value === "number") {
    if (shouldFormatNumbers && columnType === "number") {
      const rawValueString = shortFormat
        ? (Math.round(value * 100) / 100).toString()
        : parseFloat(value.toPrecision(15)).toString();

      if (rawValueString.includes("e") || rawValueString.includes("E")) {
        return rawValueString;
      }

      const isNegative = rawValueString.startsWith("-");
      const absString = isNegative ? rawValueString.slice(1) : rawValueString;

      const parts = absString.split(".");
      const integerPart = parts[0];
      const fractionPart = parts[1];

      const formattedInteger = formatIntegerPart(integerPart);
      const formattedFraction = fractionPart !== undefined ? formatFractionPart(fractionPart) : undefined;

      let result = formattedInteger;
      if (formattedFraction !== undefined) {
        result += "." + formattedFraction;
      }
      return isNegative ? "-" + result : result;
    }
    // duration comes in ms
    if (columnType === "duration") {
      const day = Math.floor(value / 86400000);
      const hours = Math.floor((value % 86400000) / 3600000);
      const minutes = Math.floor((value % 3600000) / 60000);
      const seconds = Math.floor((value % 60000) / 1000);
      const ms = Math.floor(value % 1000);
      const mainParts = [];
      if (day > 0) {
        mainParts.push(`${day}d`);
      }
      if (!shortFormat || value < 864000000) {
        if (hours > 0) {
          mainParts.push(`${hours}h`);
        }
      }
      if (!shortFormat || value < 86400000) {
        if (minutes > 0) {
          mainParts.push(`${minutes}m`);
        }
      }
      if (!shortFormat || value < 3600000) {
        if (!shortFormat && ms > 0) {
          mainParts.push(`${seconds}.${ms.toString().padStart(3, "0")}s`);
        } else if (seconds > 0) {
          mainParts.push(`${seconds}s`);
        } else if (minutes >= 0 && hours <= 0 && day <= 0) {
          mainParts.push("0s");
        }
      }
      if (mainParts.length === 0) {
        return "0s";
      }
      return mainParts.join(" ");
    }
    if (columnType === "time") {
      const hours = Math.floor(value / 3600000);
      const minutes = Math.floor((value % 3600000) / 60000);
      const seconds = Math.floor((value % 60000) / 1000);
      const ms = Math.floor(value % 1000);
      const timeString = `${String(hours).padStart(2, "0")}:${String(minutes).padStart(2, "0")}${shortFormat ? "" : `:${String(seconds).padStart(2, "0")}`}`;
      return !shortFormat && ms > 0 ? `${timeString}.${String(ms).padStart(3, "0")}` : timeString;
    }
    if (columnType === "percent") {
      return `${Math.round(value * 10000) / 100}%`;
    }
  }
  if (typeof value === "string" && shortFormat) {
    const maxLen = typeof shortFormat === "number" ? Math.max(Math.round(shortFormat), 12) : 30;
    if (value.length > maxLen) {
      return value.slice(0, maxLen) + "…";
    }
  }
  return value;
};

export const formatCellValue = (value: string | number | boolean | null | undefined | Record<string, any>): string | number => {
  if (value === null || value === undefined) {
    return "";
  }
  if (typeof value === "boolean") {
    return value ? 0 : 1;
  }
  if (typeof value === "object") {
    return JSON.stringify(value);
  }
  return value;
};

export const isJSONType = (columnType: Column["type"]) => {
  return columnType === "array" || columnType === "object" || columnType === "struct" || columnType === "map";
};

export const echartsEncode = (v: string | number) => {
  return echarts.format.encodeHTML(v.toString());
};

export function toCssId (v: string | number) {
  return "shaper-" + (v.toString()
    // Replace spaces and special characters with hyphens
    .replace(/[^a-zA-Z0-9_-]/g, "-")
    // Remove consecutive hyphens
    .replace(/-+/g, "-")
    // Remove leading/trailing hyphens
    .replace(/^-+|-+$/g, "")
    // Handle empty string case
    || Math.random().toString(36).substring(2, 10)).toLowerCase();
}

export function queryTypeToCardCssClass (queryType: string) {
  const t = queryType.startsWith("barchart") ? "barchart" : queryType;
  return `shaper-${t}`;
}

function balanceCSSBraces (css: string): string {
  const out: string[] = [];
  let depth = 0;
  let i = 0;
  const n = css.length;
  while (i < n) {
    const ch = css[i];
    const next = i + 1 < n ? css[i + 1] : "";
    if (ch === "/" && next === "*") {
      const end = css.indexOf("*/", i + 2);
      if (end === -1) {
        out.push(css.slice(i));
        break;
      }
      out.push(css.slice(i, end + 2));
      i = end + 2;
      continue;
    }
    if (ch === "'" || ch === "\"") {
      const quote = ch;
      out.push(ch);
      i++;
      while (i < n) {
        if (css[i] === "\\" && i + 1 < n) {
          out.push(css[i], css[i + 1]);
          i += 2;
          continue;
        }
        out.push(css[i]);
        if (css[i] === quote) {
          i++;
          break;
        }
        i++;
      }
      continue;
    }
    if (ch === "{") {
      depth++;
      out.push(ch);
    } else if (ch === "}") {
      if (depth > 0) {
        depth--;
        out.push(ch);
      }
    } else {
      out.push(ch);
    }
    i++;
  }
  if (depth > 0) {
    out.push("}".repeat(depth));
  }
  return out.join("");
}

export function scopeDashboardCSS (rawCSS: string, scopeClass: string): string {
  if (!rawCSS) return "";

  // 1. Separate @import rules (replace with a space so surrounding tokens never concatenate)
  const importRules: string[] = [];
  const withoutImports = rawCSS.replace(/@import\s+[^;]+;/g, (match) => {
    importRules.push(match);
    return " ";
  });

  const balanced = balanceCSSBraces(withoutImports);

  // 2. Map body, html, :root to :scope so authors writing e.g. "body { background: ... }" target the dashboard root container
  const scopedBody = balanced.replace(
    /(^|[\s,{}])(body|html|:root)(?=[\s,{]|$)/g,
    "$1:scope",
  );

  // 3. For nesting fallback, map body, html, :root to & (the nesting parent selector)
  const nestingBody = balanced.replace(
    /(^|[\s,{}])(body|html|:root)(?=[\s,{]|$)/g,
    "$1&",
  );

  const imports = importRules.length > 0 ? importRules.join("\n") + "\n" : "";

  const combined = `${imports}@supports (@scope (div) {}) {
  @scope (.${scopeClass}) {
${scopedBody}
  }
}
@supports not (@scope (div) {}) {
  .${scopeClass} {
${nestingBody}
  }
}`;
  return combined.replace(/<\s*\/\s*style/gi, "<\\/style");
}
