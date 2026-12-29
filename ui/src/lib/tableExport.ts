// SPDX-License-Identifier: MPL-2.0

import type { Column } from "./types";

export type TableExportFormat = "csv" | "xlsx" | "json";

export type TableCellValue =
  | string
  | number
  | boolean
  | null
  | undefined
  | Record<string, any>;

const MS_PER_DAY = 86_400_000;
const EXCEL_EPOCH_OFFSET = 25_569; // Days between 1899-12-30 and 1970-01-01
const EXCEL_MIN_DATE_MS = Date.UTC(1900, 0, 1);
const EXCEL_MAX_DATE_MS = Date.UTC(10000, 0, 1);
const EXCEL_LEAP_BUG_THRESHOLD_MS = Date.UTC(1900, 2, 1);
const EXCEL_MAX_CELL_CHARS = 32_767;
const EXCEL_MAX_ROWS = 1_048_576; // Including header row
const EXCEL_MAX_COLS = 16_384; // Column XFD
const MAX_ZIP32_SIZE = 0xffffffff;
const MAX_FILENAME_LENGTH = 120;

const FORMULA_TRIGGER_REGEX = /^[\t\r]|^[ \t]*[=+\-@]/;
const WINDOWS_RESERVED_NAME_REGEX = /^(con|prn|aux|nul|com[1-9]|lpt[1-9])(\..*)?$/i;
const OOXML_XSTRING_ESCAPE_REGEX = /_x([0-9A-Fa-f]{4})_/g;

function pad2 (n: number): string {
  return String(n).padStart(2, "0");
}

function pad3 (n: number): string {
  return String(n).padStart(3, "0");
}

function formatYear (year: number): string {
  if (year < 0) {
    return `-${String(-year).padStart(4, "0")}`;
  }
  return String(year).padStart(4, "0");
}

export function sanitizeFilename (label?: string): string {
  if (!label) {
    return "table";
  }
  let cleaned = "";
  for (const ch of label) {
    const code = ch.charCodeAt(0);
    // Strip ASCII and C1 control characters
    if (code <= 0x1f || (code >= 0x7f && code <= 0x9f)) {
      continue;
    }
    cleaned += ch;
  }
  // Strip Unicode format/bidi override characters (e.g., U+202E RTLO)
  cleaned = cleaned.replace(/\p{Cf}/gu, "");
  // Replace filesystem-unsafe characters
  cleaned = cleaned.replace(/[<>:"/\\|?*]+/g, "_");
  // Trim whitespace and leading/trailing dots
  cleaned = cleaned.trim().replace(/^\.+|\.+$/g, "").trim();
  if (!cleaned) {
    return "table";
  }
  if (cleaned.length > MAX_FILENAME_LENGTH) {
    cleaned = cleaned.slice(0, MAX_FILENAME_LENGTH).replace(/\.+$/g, "").trim();
    if (!cleaned) {
      return "table";
    }
  }
  if (WINDOWS_RESERVED_NAME_REGEX.test(cleaned)) {
    cleaned = `_${cleaned}`;
  }
  return cleaned;
}

export function formatTimeOfDay (ms: number): string {
  if (!Number.isFinite(ms)) {
    return "";
  }
  const isNegative = ms < 0;
  const abs = Math.abs(ms);
  const hours = Math.floor(abs / 3_600_000);
  const minutes = Math.floor((abs % 3_600_000) / 60_000);
  const seconds = Math.floor((abs % 60_000) / 1_000);
  const millis = Math.floor(abs % 1_000);
  const prefix = isNegative ? "-" : "";
  const base = `${prefix}${pad2(hours)}:${pad2(minutes)}:${pad2(seconds)}`;
  return millis > 0 ? `${base}.${pad3(millis)}` : base;
}

// Matches server/core/stream_query.go intervalToString (e.g. "10d 5h 30m 15.068s", "0.000s").
export function formatDuration (ms: number): string {
  if (!Number.isFinite(ms)) {
    return "";
  }
  if (ms === 0) {
    return "0.000s";
  }
  const isNegative = ms < 0;
  const abs = Math.abs(ms);
  const days = Math.floor(abs / MS_PER_DAY);
  const hours = Math.floor((abs % MS_PER_DAY) / 3_600_000);
  const minutes = Math.floor((abs % 3_600_000) / 60_000);
  const seconds = (abs % 60_000) / 1_000;

  const parts: string[] = [];
  if (days !== 0) parts.push(`${isNegative ? -days : days}d`);
  if (hours !== 0) parts.push(`${isNegative ? -hours : hours}h`);
  if (minutes !== 0) parts.push(`${isNegative ? -minutes : minutes}m`);
  if (seconds !== 0 || parts.length === 0) {
    const signedSeconds = isNegative ? -seconds : seconds;
    parts.push(`${signedSeconds.toFixed(3)}s`);
  }

  return parts.join(" ");
}

// Matches Go's time.Time.Format(time.RFC3339) used by server/core/stream_query.go.
function formatRFC3339 (ms: number): string {
  const d = new Date(ms);
  if (Number.isNaN(d.getTime())) {
    return "";
  }
  const year = formatYear(d.getUTCFullYear());
  const month = pad2(d.getUTCMonth() + 1);
  const day = pad2(d.getUTCDate());
  const hours = pad2(d.getUTCHours());
  const minutes = pad2(d.getUTCMinutes());
  const seconds = pad2(d.getUTCSeconds());
  const millis = d.getUTCMilliseconds();
  const base = `${year}-${month}-${day}T${hours}:${minutes}:${seconds}`;
  return millis > 0 ? `${base}.${pad3(millis)}Z` : `${base}Z`;
}

function isTimestampColumnType (colType?: Column["type"]): boolean {
  return (
    colType === "year" ||
    colType === "month" ||
    colType === "date" ||
    colType === "hour" ||
    colType === "timestamp"
  );
}

// Matches server/core/stream_query.go formatValue for text/CSV/XLSX fallback values.
function formatExportTextValue (value: TableCellValue, column?: Column): string {
  if (value === null || value === undefined) {
    return "";
  }
  if (Array.isArray(value)) {
    return value.map((item) => formatExportTextValue(item)).join(", ");
  }
  if (typeof value === "object") {
    return JSON.stringify(value);
  }
  const colType = column?.type;
  if (typeof value === "number") {
    if (!Number.isFinite(value)) {
      return "";
    }
    if (isTimestampColumnType(colType)) {
      return formatRFC3339(value);
    }
    if (colType === "time") {
      return formatTimeOfDay(value);
    }
    if (colType === "duration") {
      return formatDuration(value);
    }
  }
  return String(value);
}

function serializeValueForCSV (value: TableCellValue, column?: Column): { text: string; isNumericLiteral: boolean } {
  if (value === null || value === undefined) {
    return { text: "", isNumericLiteral: false };
  }
  const colType = column?.type;
  if (
    typeof value === "number" &&
    Number.isFinite(value) &&
    !isTimestampColumnType(colType) &&
    colType !== "time" &&
    colType !== "duration"
  ) {
    return { text: String(value), isNumericLiteral: true };
  }
  return { text: formatExportTextValue(value, column), isNumericLiteral: false };
}

function serializeValueForJSON (value: TableCellValue, column?: Column): unknown {
  if (value === null || value === undefined) {
    return null;
  }
  if (typeof value === "object") {
    return value;
  }
  const colType = column?.type;
  if (typeof value === "number") {
    if (!Number.isFinite(value)) {
      return null;
    }
    if (isTimestampColumnType(colType)) {
      return formatRFC3339(value);
    }
    if (colType === "time") {
      return formatTimeOfDay(value);
    }
    if (colType === "duration") {
      return formatDuration(value);
    }
  }
  return value;
}

// Neutralize spreadsheet formula injection (CWE-1236) on non-numeric cells/headers
// and apply RFC 4180 quoting.
function escapeCSV (value: string, isNumericLiteral = false): string {
  const safe = !isNumericLiteral && FORMULA_TRIGGER_REGEX.test(value) ? `'${value}` : value;
  if (
    safe.includes(",") ||
    safe.includes("\"") ||
    safe.includes("\n") ||
    safe.includes("\r")
  ) {
    return `"${safe.replace(/"/g, "\"\"")}"`;
  }
  return safe;
}

// Matches Go's encoding/csv output in server/core/stream_query.go (LF-terminated rows).
export function generateTableCSV (
  headers: Column[],
  data: TableCellValue[][],
): string {
  const headerNames = buildUniqueColumnKeys(headers);
  const rows = [
    headerNames.map((name) => escapeCSV(name)),
    ...data.map((row) =>
      headers.map((h, i) => {
        const { text, isNumericLiteral } = serializeValueForCSV(row[i], h);
        return escapeCSV(text, isNumericLiteral);
      }),
    ),
  ];
  return rows.map((row) => row.join(",")).join("\n") + "\n";
}

function defaultColumnHeaderName (h: Column, idx: number): string {
  if (h.name !== "") {
    return h.name;
  }
  if (h.tag === "trend") {
    return "trend";
  }
  if (h.type === "percent") {
    return "percent";
  }
  return `column_${idx + 1}`;
}

function buildUniqueColumnKeys (headers: Column[]): string[] {
  const used = new Set<string>();
  const nextSuffix = new Map<string, number>();
  return headers.map((h, idx) => {
    const base = defaultColumnHeaderName(h, idx);
    let key = base;
    if (used.has(key)) {
      let suffix = nextSuffix.get(base) ?? 2;
      while (used.has(`${base}_${suffix}`)) {
        suffix++;
      }
      key = `${base}_${suffix}`;
      nextSuffix.set(base, suffix + 1);
    }
    used.add(key);
    return key;
  });
}

// Matches server/core/stream_query.go StreamSQLToJSONWithConn (array of typed row objects).
export function generateTableJSON (
  headers: Column[],
  data: TableCellValue[][],
): string {
  const keys = buildUniqueColumnKeys(headers);
  const records = data.map((row) => {
    const obj: Record<string, unknown> = Object.create(null);
    for (let i = 0; i < headers.length; i++) {
      obj[keys[i]] = serializeValueForJSON(row[i], headers[i]);
    }
    return obj;
  });
  return JSON.stringify(records, null, 2);
}

// --- XLSX (OOXML SpreadsheetML) generator matching server/core/stream_query.go StreamQueryXLSX ---

export function columnIndexToName (index: number): string {
  let name = "";
  let n = index + 1;
  while (n > 0) {
    const remainder = (n - 1) % 26;
    name = String.fromCharCode(65 + remainder) + name;
    n = Math.floor((n - 1) / 26);
  }
  return name;
}

// Strip XML 1.0 illegal control characters & unpaired UTF-16 surrogates, and escape XML entities.
function escapeXML (str: string): string {
  const chunks: string[] = [];
  let lastClean = 0;

  for (let i = 0; i < str.length; i++) {
    const code = str.charCodeAt(i);
    let replacement: string | null = null;

    if (
      (code < 0x20 && code !== 0x09 && code !== 0x0a && code !== 0x0d) ||
      code === 0xfffe ||
      code === 0xffff
    ) {
      replacement = "";
    } else if (code >= 0xd800 && code <= 0xdbff) {
      const next = i + 1 < str.length ? str.charCodeAt(i + 1) : 0;
      if (next >= 0xdc00 && next <= 0xdfff) {
        i++; // Valid surrogate pair
        continue;
      }
      replacement = "";
    } else if (code >= 0xdc00 && code <= 0xdfff) {
      replacement = ""; // Lone low surrogate
    } else if (code === 38) {
      replacement = "&amp;";
    } else if (code === 60) {
      replacement = "&lt;";
    } else if (code === 62) {
      replacement = "&gt;";
    } else if (code === 34) {
      replacement = "&quot;";
    } else if (code === 39) {
      replacement = "&apos;";
    }

    if (replacement !== null) {
      if (i > lastClean) {
        chunks.push(str.slice(lastClean, i));
      }
      if (replacement) {
        chunks.push(replacement);
      }
      lastClean = i + 1;
    }
  }

  if (lastClean === 0) {
    return str;
  }
  if (lastClean < str.length) {
    chunks.push(str.slice(lastClean));
  }
  return chunks.join("");
}

function toExcelDateSerial (ms: number): number | null {
  if (!Number.isFinite(ms) || ms < EXCEL_MIN_DATE_MS || ms >= EXCEL_MAX_DATE_MS) {
    return null;
  }
  // Account for Excel's 1900 leap-year bug (serial 60 is the non-existent 1900-02-29).
  const offset = ms < EXCEL_LEAP_BUG_THRESHOLD_MS ? EXCEL_EPOCH_OFFSET - 1 : EXCEL_EPOCH_OFFSET;
  return ms / MS_PER_DAY + offset;
}

// Style indices matching xl/styles.xml cellXfs below (aligned with server StreamQueryXLSX).
const STYLE_HEADER = 1; // Bold, center/center, Text
const STYLE_DATETIME = 2; // NumFmt 22 ("m/d/yy h:mm"), center
const STYLE_NUMBER = 3; // NumFmt 0 (General), right
const STYLE_TEXT = 4; // NumFmt 49 ("@"), left, wrapText
const STYLE_INTERVAL = 5; // NumFmt 46 ("[h]:mm:ss"), center
const STYLE_TIME = 6; // NumFmt 21 ("h:mm:ss"), center

function sliceWithoutSplittingSurrogate (text: string, maxUnits: number): string {
  if (text.length <= maxUnits) {
    return text;
  }
  let end = maxUnits;
  const lastCode = text.charCodeAt(end - 1);
  if (lastCode >= 0xd800 && lastCode <= 0xdbff) {
    end -= 1;
  }
  return text.slice(0, end);
}

function inlineStringCell (ref: string, text: string, styleIndex: number): string {
  // Escape OOXML ST_Xstring `_xHHHH_` sequences so Excel doesn't decode them into control/bidi chars.
  const xstringSafe = text.includes("_x")
    ? text.replace(OOXML_XSTRING_ESCAPE_REGEX, "_x005F_x$1_")
    : text;
  // Excel enforces a 32,767-character maximum per cell and treats longer strings as corrupt.
  const bounded = sliceWithoutSplittingSurrogate(xstringSafe, EXCEL_MAX_CELL_CHARS);
  const escaped = escapeXML(bounded);
  const preserve =
    escaped.length > 0 &&
    (escaped[0] === " " ||
      escaped[escaped.length - 1] === " " ||
      escaped.includes("\n") ||
      escaped.includes("\r") ||
      escaped.includes("\t"));
  const tAttr = preserve ? " xml:space=\"preserve\"" : "";
  return `<c r="${ref}" t="inlineStr" s="${styleIndex}"><is><t${tAttr}>${escaped}</t></is></c>`;
}

function renderXLSXCell (
  ref: string,
  value: TableCellValue,
  column: Column | undefined,
): { xml: string; displayWidth: number } {
  if (value === null || value === undefined) {
    // Matches server StreamQueryXLSX: empty text cell with display width 4.
    return { xml: inlineStringCell(ref, "", STYLE_TEXT), displayWidth: 4 };
  }

  if (typeof value === "boolean") {
    // Matches server StreamQueryXLSX: booleans formatted as text ("true"/"false"), left-aligned.
    const str = String(value);
    return {
      xml: inlineStringCell(ref, str, STYLE_TEXT),
      displayWidth: str.length,
    };
  }

  if (typeof value === "object") {
    const str = formatExportTextValue(value, column);
    return {
      xml: inlineStringCell(ref, str, STYLE_TEXT),
      displayWidth: str.length,
    };
  }

  const colType = column?.type;
  if (typeof value === "number") {
    if (!Number.isFinite(value)) {
      return { xml: inlineStringCell(ref, "", STYLE_TEXT), displayWidth: 4 };
    }
    if (isTimestampColumnType(colType)) {
      const serial = toExcelDateSerial(value);
      if (serial !== null) {
        // Matches server StreamQueryXLSX: NumFmt 22 ("m/d/yy h:mm"), centered, width 20.
        return {
          xml: `<c r="${ref}" s="${STYLE_DATETIME}"><v>${serial}</v></c>`,
          displayWidth: 20,
        };
      }
      const fallback = formatRFC3339(value);
      return {
        xml: inlineStringCell(ref, fallback, STYLE_TEXT),
        displayWidth: 20,
      };
    }
    if (colType === "time") {
      if (value >= 0) {
        return {
          xml: `<c r="${ref}" s="${STYLE_TIME}"><v>${(value / MS_PER_DAY).toFixed(6)}</v></c>`,
          displayWidth: formatTimeOfDay(value).length,
        };
      }
      const fallback = formatTimeOfDay(value);
      return {
        xml: inlineStringCell(ref, fallback, STYLE_TEXT),
        displayWidth: fallback.length,
      };
    }
    if (colType === "duration") {
      // Matches server StreamQueryXLSX: 6 decimal places of days, NumFmt 46 ("[h]:mm:ss"), centered.
      const width = formatDuration(value).length;
      if (value >= 0) {
        return {
          xml: `<c r="${ref}" s="${STYLE_INTERVAL}"><v>${(value / MS_PER_DAY).toFixed(6)}</v></c>`,
          displayWidth: width,
        };
      }
      const fallback = formatDuration(value);
      return {
        xml: inlineStringCell(ref, fallback, STYLE_TEXT),
        displayWidth: width,
      };
    }
    // Numbers & percents: matches server StreamQueryXLSX styles["number"] (General, right-aligned).
    return {
      xml: `<c r="${ref}" s="${STYLE_NUMBER}"><v>${value}</v></c>`,
      displayWidth: String(value).length,
    };
  }

  const str = String(value);
  return {
    xml: inlineStringCell(ref, str, STYLE_TEXT),
    displayWidth: str.length,
  };
}

function buildSheetXML (headers: Column[], data: TableCellValue[][]): { sheetXML: string; filterRange: string | null } {
  const numCols = headers.length;
  if (numCols > EXCEL_MAX_COLS) {
    throw new Error(`XLSX export supports at most ${EXCEL_MAX_COLS} columns (got ${numCols})`);
  }
  if (data.length + (numCols > 0 ? 1 : 0) > EXCEL_MAX_ROWS) {
    throw new Error(`XLSX export supports at most ${EXCEL_MAX_ROWS} rows including headers`);
  }

  const maxWidths = headers.map((h) => h.name.length + 2);
  const colNames = headers.map((_, i) => columnIndexToName(i));

  const rowChunks: string[] = [];

  if (numCols > 0) {
    const headerCells: string[] = [];
    for (let c = 0; c < numCols; c++) {
      headerCells.push(inlineStringCell(`${colNames[c]}1`, headers[c].name, STYLE_HEADER));
    }
    rowChunks.push(`<row r="1">${headerCells.join("")}</row>`);

    for (let r = 0; r < data.length; r++) {
      const row = data[r];
      const rowNum = r + 2;
      const cells: string[] = [];
      for (let c = 0; c < numCols; c++) {
        const { xml, displayWidth } = renderXLSXCell(`${colNames[c]}${rowNum}`, row[c], headers[c]);
        if (xml) {
          cells.push(xml);
        }
        const paddedWidth = displayWidth + 2;
        if (paddedWidth > maxWidths[c]) {
          maxWidths[c] = paddedWidth;
        }
      }
      rowChunks.push(`<row r="${rowNum}">${cells.join("")}</row>`);
    }
  }

  const lastRow = data.length + 1;
  const filterRange = numCols > 0 ? `$A$1:$${colNames[numCols - 1]}$${lastRow}` : null;
  const sheetPrXML = filterRange ? "<sheetPr filterMode=\"true\"/>" : "";
  const dimensionXML = numCols > 0 ? `<dimension ref="A1:${colNames[numCols - 1]}${lastRow}"/>` : "<dimension ref=\"A1\"/>";

  const sheetViews =
    numCols > 0
      ? "<sheetViews><sheetView tabSelected=\"1\" workbookViewId=\"0\"><pane ySplit=\"1\" topLeftCell=\"A2\" activePane=\"bottomLeft\" state=\"frozen\"/></sheetView></sheetViews>"
      : "<sheetViews><sheetView tabSelected=\"1\" workbookViewId=\"0\"/></sheetViews>";

  const colsXML =
    numCols > 0
      ? `<cols>${maxWidths
        .map((w, idx) => {
          const clamped = Math.max(6, Math.min(100, w));
          return `<col min="${idx + 1}" max="${idx + 1}" width="${clamped}" customWidth="1"/>`;
        })
        .join("")}</cols>`
      : "";

  const autoFilterXML = filterRange ? `<autoFilter ref="${filterRange}"/>` : "";

  const sheetXML = [
    "<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>",
    "<worksheet xmlns=\"http://schemas.openxmlformats.org/spreadsheetml/2006/main\">",
    sheetPrXML,
    dimensionXML,
    sheetViews,
    "<sheetFormatPr defaultRowHeight=\"15\"/>",
    colsXML,
    `<sheetData>${rowChunks.join("")}</sheetData>`,
    autoFilterXML,
    "</worksheet>",
  ].join("");

  return { sheetXML, filterRange };
}

const CONTENT_TYPES_XML =
  "<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>" +
  "<Types xmlns=\"http://schemas.openxmlformats.org/package/2006/content-types\">" +
  "<Default Extension=\"rels\" ContentType=\"application/vnd.openxmlformats-package.relationships+xml\"/>" +
  "<Default Extension=\"xml\" ContentType=\"application/xml\"/>" +
  "<Override PartName=\"/xl/workbook.xml\" ContentType=\"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml\"/>" +
  "<Override PartName=\"/xl/worksheets/sheet1.xml\" ContentType=\"application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml\"/>" +
  "<Override PartName=\"/xl/styles.xml\" ContentType=\"application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml\"/>" +
  "</Types>";

const ROOT_RELS_XML =
  "<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>" +
  "<Relationships xmlns=\"http://schemas.openxmlformats.org/package/2006/relationships\">" +
  "<Relationship Id=\"rId1\" Type=\"http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument\" Target=\"xl/workbook.xml\"/>" +
  "</Relationships>";

function buildWorkbookXML (filterRange: string | null): string {
  const definedNames = filterRange
    ? `<definedNames><definedName hidden="1" localSheetId="0" name="_xlnm._FilterDatabase">&apos;Sheet1&apos;!${filterRange}</definedName></definedNames>`
    : "";
  return (
    "<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>" +
    "<workbook xmlns=\"http://schemas.openxmlformats.org/spreadsheetml/2006/main\" xmlns:r=\"http://schemas.openxmlformats.org/officeDocument/2006/relationships\">" +
    "<sheets><sheet name=\"Sheet1\" sheetId=\"1\" r:id=\"rId1\"/></sheets>" +
    definedNames +
    "</workbook>"
  );
}

const WORKBOOK_RELS_XML =
  "<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>" +
  "<Relationships xmlns=\"http://schemas.openxmlformats.org/package/2006/relationships\">" +
  "<Relationship Id=\"rId1\" Type=\"http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet\" Target=\"worksheets/sheet1.xml\"/>" +
  "<Relationship Id=\"rId2\" Type=\"http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles\" Target=\"styles.xml\"/>" +
  "</Relationships>";

const STYLES_XML =
  "<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>" +
  "<styleSheet xmlns=\"http://schemas.openxmlformats.org/spreadsheetml/2006/main\">" +
  "<fonts count=\"2\">" +
  "<font><sz val=\"11\"/><name val=\"Calibri\"/><family val=\"2\"/></font>" +
  "<font><b/><sz val=\"11\"/><name val=\"Calibri\"/><family val=\"2\"/></font>" +
  "</fonts>" +
  "<fills count=\"2\">" +
  "<fill><patternFill patternType=\"none\"/></fill>" +
  "<fill><patternFill patternType=\"gray125\"/></fill>" +
  "</fills>" +
  "<borders count=\"1\"><border><left/><right/><top/><bottom/><diagonal/></border></borders>" +
  "<cellStyleXfs count=\"1\"><xf numFmtId=\"0\" fontId=\"0\" fillId=\"0\" borderId=\"0\"/></cellStyleXfs>" +
  "<cellXfs count=\"7\">" +
  "<xf numFmtId=\"0\" fontId=\"0\" fillId=\"0\" borderId=\"0\" xfId=\"0\"/>" +
  "<xf numFmtId=\"49\" fontId=\"1\" fillId=\"0\" borderId=\"0\" xfId=\"0\" applyNumberFormat=\"1\" applyFont=\"1\" applyAlignment=\"1\"><alignment horizontal=\"center\" vertical=\"center\"/></xf>" +
  "<xf numFmtId=\"22\" fontId=\"0\" fillId=\"0\" borderId=\"0\" xfId=\"0\" applyNumberFormat=\"1\" applyAlignment=\"1\"><alignment horizontal=\"center\"/></xf>" +
  "<xf numFmtId=\"0\" fontId=\"0\" fillId=\"0\" borderId=\"0\" xfId=\"0\" applyAlignment=\"1\"><alignment horizontal=\"right\"/></xf>" +
  "<xf numFmtId=\"49\" fontId=\"0\" fillId=\"0\" borderId=\"0\" xfId=\"0\" applyNumberFormat=\"1\" applyAlignment=\"1\"><alignment horizontal=\"left\" wrapText=\"1\"/></xf>" +
  "<xf numFmtId=\"46\" fontId=\"0\" fillId=\"0\" borderId=\"0\" xfId=\"0\" applyNumberFormat=\"1\" applyAlignment=\"1\"><alignment horizontal=\"center\"/></xf>" +
  "<xf numFmtId=\"21\" fontId=\"0\" fillId=\"0\" borderId=\"0\" xfId=\"0\" applyNumberFormat=\"1\" applyAlignment=\"1\"><alignment horizontal=\"center\"/></xf>" +
  "</cellXfs>" +
  "<cellStyles count=\"1\"><cellStyle name=\"Normal\" xfId=\"0\" builtinId=\"0\"/></cellStyles>" +
  "</styleSheet>";

// --- Minimal ZIP archive builder (RFC 1951 deflate-raw with STORE fallback) ---

const CRC32_TABLE = (() => {
  const table = new Uint32Array(256);
  for (let i = 0; i < 256; i++) {
    let c = i;
    for (let k = 0; k < 8; k++) {
      c = (c & 1) !== 0 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    }
    table[i] = c >>> 0;
  }
  return table;
})();

export function crc32 (data: Uint8Array): number {
  let crc = 0xffffffff;
  for (let i = 0; i < data.length; i++) {
    crc = CRC32_TABLE[(crc ^ data[i]) & 0xff] ^ (crc >>> 8);
  }
  return (crc ^ 0xffffffff) >>> 0;
}

async function readAllChunks (
  reader: ReadableStreamDefaultReader<Uint8Array>,
): Promise<Uint8Array<ArrayBuffer>> {
  const chunks: Uint8Array[] = [];
  let totalLength = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    chunks.push(value);
    totalLength += value.byteLength;
  }
  const result = new Uint8Array(new ArrayBuffer(totalLength));
  let offset = 0;
  for (const chunk of chunks) {
    result.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return result;
}

async function tryDeflateRaw (data: Uint8Array<ArrayBuffer>): Promise<Uint8Array<ArrayBuffer> | null> {
  if (typeof CompressionStream === "undefined") {
    return null;
  }
  try {
    const cs = new CompressionStream("deflate-raw");
    const writer = cs.writable.getWriter();
    const reader = cs.readable.getReader();
    const [, compressed] = await Promise.all([
      writer.write(data).then(() => writer.close()),
      readAllChunks(reader),
    ]);
    return compressed;
  } catch {
    return null;
  }
}

async function createZip (files: { name: string; content: string }[]): Promise<Uint8Array<ArrayBuffer>> {
  const encoder = new TextEncoder();

  const entries = await Promise.all(
    files.map(async ({ name, content }) => {
      const nameBytes = encoder.encode(name) as Uint8Array<ArrayBuffer>;
      const rawBytes = encoder.encode(content) as Uint8Array<ArrayBuffer>;
      const rawLength = rawBytes.byteLength;
      if (rawLength > MAX_ZIP32_SIZE) {
        throw new Error("XLSX entry exceeds 32-bit ZIP size limit");
      }
      const checksum = crc32(rawBytes);
      const deflated = await tryDeflateRaw(rawBytes);
      const useDeflate = deflated !== null && deflated.byteLength < rawLength;
      return {
        nameBytes,
        rawLength,
        storedBytes: useDeflate ? deflated : rawBytes,
        method: useDeflate ? 8 : 0,
        checksum,
      };
    }),
  );

  let localTotal = 0;
  let centralTotal = 0;
  for (const e of entries) {
    localTotal += 30 + e.nameBytes.byteLength + e.storedBytes.byteLength;
    centralTotal += 46 + e.nameBytes.byteLength;
  }
  if (localTotal > MAX_ZIP32_SIZE || centralTotal > MAX_ZIP32_SIZE) {
    throw new Error("XLSX archive exceeds 32-bit ZIP size limit");
  }

  const out = new Uint8Array(new ArrayBuffer(localTotal + centralTotal + 22));
  const view = new DataView(out.buffer);
  const offsets: number[] = [];

  let pos = 0;
  for (const e of entries) {
    offsets.push(pos);
    // Local file header
    view.setUint32(pos, 0x04034b50, true);
    view.setUint16(pos + 4, 20, true); // version needed
    view.setUint16(pos + 6, 0x0800, true); // UTF-8 filename flag
    view.setUint16(pos + 8, e.method, true);
    view.setUint16(pos + 10, 0, true); // mod time
    view.setUint16(pos + 12, 0x0021, true); // mod date (1980-01-01)
    view.setUint32(pos + 14, e.checksum, true);
    view.setUint32(pos + 18, e.storedBytes.byteLength, true);
    view.setUint32(pos + 22, e.rawLength, true);
    view.setUint16(pos + 26, e.nameBytes.byteLength, true);
    view.setUint16(pos + 28, 0, true); // extra length
    pos += 30;
    out.set(e.nameBytes, pos);
    pos += e.nameBytes.byteLength;
    out.set(e.storedBytes, pos);
    pos += e.storedBytes.byteLength;
  }

  const centralStart = pos;
  for (let i = 0; i < entries.length; i++) {
    const e = entries[i];
    // Central directory header
    view.setUint32(pos, 0x02014b50, true);
    view.setUint16(pos + 4, 20, true); // version made by
    view.setUint16(pos + 6, 20, true); // version needed
    view.setUint16(pos + 8, 0x0800, true); // UTF-8 filename flag
    view.setUint16(pos + 10, e.method, true);
    view.setUint16(pos + 12, 0, true); // mod time
    view.setUint16(pos + 14, 0x0021, true); // mod date
    view.setUint32(pos + 16, e.checksum, true);
    view.setUint32(pos + 20, e.storedBytes.byteLength, true);
    view.setUint32(pos + 24, e.rawLength, true);
    view.setUint16(pos + 28, e.nameBytes.byteLength, true);
    view.setUint16(pos + 30, 0, true); // extra length
    view.setUint16(pos + 32, 0, true); // comment length
    view.setUint16(pos + 34, 0, true); // disk number start
    view.setUint16(pos + 36, 0, true); // internal file attributes
    view.setUint32(pos + 38, 0, true); // external file attributes
    view.setUint32(pos + 42, offsets[i], true);
    pos += 46;
    out.set(e.nameBytes, pos);
    pos += e.nameBytes.byteLength;
  }

  // End of central directory record
  view.setUint32(pos, 0x06054b50, true);
  view.setUint16(pos + 4, 0, true); // disk number
  view.setUint16(pos + 6, 0, true); // start disk
  view.setUint16(pos + 8, entries.length, true);
  view.setUint16(pos + 10, entries.length, true);
  view.setUint32(pos + 12, centralTotal, true);
  view.setUint32(pos + 16, centralStart, true);
  view.setUint16(pos + 20, 0, true); // comment length

  return out;
}

export async function generateTableXLSX (
  headers: Column[],
  data: TableCellValue[][],
): Promise<Uint8Array<ArrayBuffer>> {
  const { sheetXML, filterRange } = buildSheetXML(headers, data);
  return createZip([
    { name: "[Content_Types].xml", content: CONTENT_TYPES_XML },
    { name: "_rels/.rels", content: ROOT_RELS_XML },
    { name: "xl/workbook.xml", content: buildWorkbookXML(filterRange) },
    { name: "xl/_rels/workbook.xml.rels", content: WORKBOOK_RELS_XML },
    { name: "xl/styles.xml", content: STYLES_XML },
    { name: "xl/worksheets/sheet1.xml", content: sheetXML },
  ]);
}

function triggerBlobDownload (blob: Blob, filename: string): void {
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  // Defer revocation so browsers like Safari finish reading the blob URL.
  setTimeout(() => {
    URL.revokeObjectURL(url);
  }, 1000);
}

export async function downloadTable (
  headers: Column[],
  data: TableCellValue[][],
  format: TableExportFormat,
  label?: string,
): Promise<void> {
  const baseName = sanitizeFilename(label);
  if (format === "csv") {
    const csv = generateTableCSV(headers, data);
    triggerBlobDownload(
      new Blob([csv], { type: "text/csv;charset=utf-8" }),
      `${baseName}.csv`,
    );
    return;
  }
  if (format === "json") {
    const json = generateTableJSON(headers, data);
    triggerBlobDownload(
      new Blob([json], { type: "application/json;charset=utf-8" }),
      `${baseName}.json`,
    );
    return;
  }
  const xlsxBytes = await generateTableXLSX(headers, data);
  triggerBlobDownload(
    new Blob([xlsxBytes], {
      type: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
    }),
    `${baseName}.xlsx`,
  );
}
