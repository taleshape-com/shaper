// SPDX-License-Identifier: MPL-2.0

import { describe, it, expect } from "vitest";
import { inflateRawSync } from "node:zlib";
import { Column } from "./types";
import {
  columnIndexToName,
  crc32,
  formatDuration,
  formatTimeOfDay,
  generateTableCSV,
  generateTableJSON,
  generateTableXLSX,
  sanitizeFilename,
} from "./tableExport";

function col (name: string, type: Column["type"]): Column {
  return { name, type, nullable: true, tag: "" };
}

function unzipEntries (zipBytes: Uint8Array): Record<string, string> {
  const view = new DataView(zipBytes.buffer, zipBytes.byteOffset, zipBytes.byteLength);
  const decoder = new TextDecoder();

  // Locate End of Central Directory record
  let eocdPos = -1;
  for (let i = zipBytes.byteLength - 22; i >= 0; i--) {
    if (view.getUint32(i, true) === 0x06054b50) {
      eocdPos = i;
      break;
    }
  }
  expect(eocdPos).toBeGreaterThanOrEqual(0);

  const totalEntries = view.getUint16(eocdPos + 10, true);
  const centralOffset = view.getUint32(eocdPos + 16, true);

  const files: Record<string, string> = {};
  let cdPos = centralOffset;
  for (let i = 0; i < totalEntries; i++) {
    expect(view.getUint32(cdPos, true)).toBe(0x02014b50);
    const method = view.getUint16(cdPos + 10, true);
    const expectedCrc = view.getUint32(cdPos + 16, true);
    const compSize = view.getUint32(cdPos + 20, true);
    const uncompSize = view.getUint32(cdPos + 24, true);
    const nameLen = view.getUint16(cdPos + 28, true);
    const extraLen = view.getUint16(cdPos + 30, true);
    const commentLen = view.getUint16(cdPos + 32, true);
    const localOffset = view.getUint32(cdPos + 42, true);

    const name = decoder.decode(zipBytes.subarray(cdPos + 46, cdPos + 46 + nameLen));
    cdPos += 46 + nameLen + extraLen + commentLen;

    expect(view.getUint32(localOffset, true)).toBe(0x04034b50);
    expect(view.getUint32(localOffset + 14, true)).toBe(expectedCrc);
    const localNameLen = view.getUint16(localOffset + 26, true);
    const localExtraLen = view.getUint16(localOffset + 28, true);
    const dataStart = localOffset + 30 + localNameLen + localExtraLen;
    const stored = zipBytes.subarray(dataStart, dataStart + compSize);

    let raw: Uint8Array;
    if (method === 0) {
      raw = stored;
    } else if (method === 8) {
      raw = new Uint8Array(inflateRawSync(stored));
    } else {
      throw new Error(`Unsupported ZIP method: ${method}`);
    }
    expect(raw.byteLength).toBe(uncompSize);
    expect(crc32(raw)).toBe(expectedCrc);
    files[name] = decoder.decode(raw);
  }
  return files;
}

describe("tableExport", () => {
  describe("columnIndexToName", () => {
    it("maps 0-based indices to Excel column letters", () => {
      expect(columnIndexToName(0)).toBe("A");
      expect(columnIndexToName(25)).toBe("Z");
      expect(columnIndexToName(26)).toBe("AA");
      expect(columnIndexToName(51)).toBe("AZ");
      expect(columnIndexToName(701)).toBe("ZZ");
      expect(columnIndexToName(702)).toBe("AAA");
    });
  });

  describe("formatTimeOfDay & formatDuration", () => {
    it("formats time of day with optional milliseconds and guards non-finite values", () => {
      expect(formatTimeOfDay(0)).toBe("00:00:00");
      expect(formatTimeOfDay(9 * 3_600_000 + 5 * 60_000 + 3_000)).toBe("09:05:03");
      expect(formatTimeOfDay(14 * 3_600_000 + 30 * 60_000 + 45_250)).toBe("14:30:45.250");
      expect(formatTimeOfDay(Number.NaN)).toBe("");
      expect(formatTimeOfDay(Number.POSITIVE_INFINITY)).toBe("");
    });

    it("formats durations matching server intervalToString (%.3fs) and guards non-finite values", () => {
      expect(formatDuration(0)).toBe("0.000s");
      expect(formatDuration(90_000)).toBe("1m 30.000s");
      expect(formatDuration(86_400_000 + 7_200_000 + 1_500)).toBe("1d 2h 1.500s");
      expect(formatDuration(-3_660_000)).toBe("-1h -1m");
      expect(formatDuration(Number.NaN)).toBe("");
      expect(formatDuration(Number.POSITIVE_INFINITY)).toBe("");
    });
  });

  describe("generateTableCSV", () => {
    it("escapes commas, quotes, and newlines and matches server CSV serialization", () => {
      const headers: Column[] = [
        col("Name", "string"),
        col("Amount", "number"),
        col("Active", "boolean"),
        col("Date", "date"),
        col("Timestamp", "timestamp"),
        col("Time", "time"),
        col("Duration", "duration"),
        col("Meta", "object"),
        col("Tags", "array"),
      ];
      const data = [
        [
          "Alice, \"The Boss\"\nLine 2",
          1234.5,
          true,
          Date.UTC(2025, 0, 15),
          Date.UTC(2025, 0, 15, 14, 30, 0),
          14 * 3_600_000 + 5 * 60_000 + 9_000,
          90_000,
          { role: "admin" },
          ["a", "b"],
        ],
        [null, undefined, false, null, null, null, 0, null, [1, 2]],
      ];

      const csv = generateTableCSV(headers, data);
      expect(csv).toBe([
        "Name,Amount,Active,Date,Timestamp,Time,Duration,Meta,Tags",
        "\"Alice, \"\"The Boss\"\"\nLine 2\",1234.5,true,2025-01-15T00:00:00Z,2025-01-15T14:30:00Z,14:05:09,1m 30.000s,\"{\"\"role\"\":\"\"admin\"\"}\",\"a, b\"",
        ",,false,,,,0.000s,,\"1, 2\"",
      ].join("\n") + "\n");
    });

    it("formats year, month, hour, and BCE date columns as RFC3339", () => {
      const headers: Column[] = [
        col("Year", "year"),
        col("Month", "month"),
        col("Hour", "hour"),
        col("BCE", "date"),
      ];
      const bce = new Date(0);
      bce.setUTCFullYear(-5, 0, 1);
      const data = [[Date.UTC(2025, 0, 1), Date.UTC(2025, 5, 1), Date.UTC(2025, 5, 15, 8, 0, 0), bce.getTime()]];
      expect(generateTableCSV(headers, data)).toBe(
        "Year,Month,Hour,BCE\n2025-01-01T00:00:00Z,2025-06-01T00:00:00Z,2025-06-15T08:00:00Z,'-0005-01-01T00:00:00Z\n",
      );
    });

    it("neutralizes CSV formula injection in headers and string cells while preserving negative numbers", () => {
      const headers: Column[] = [
        col("=HEADER()", "string"),
        col("Amount", "number"),
        col("Note", "string"),
      ];
      const data = [
        ["=HYPERLINK(\"http://evil.example\")", -42.5, "+1+1"],
        ["-cmd|' /C calc'!A0", -0.25, "@SUM(A1:A2)"],
        ["\t=1+1", 100, "  =2+2"],
        ["\r=3+3", 0, "normal text"],
      ];
      const csv = generateTableCSV(headers, data);
      expect(csv).toBe([
        "'=HEADER(),Amount,Note",
        "\"'=HYPERLINK(\"\"http://evil.example\"\")\",-42.5,'+1+1",
        "'-cmd|' /C calc'!A0,-0.25,'@SUM(A1:A2)",
        "'\t=1+1,100,'  =2+2",
        "\"'\r=3+3\",0,normal text",
      ].join("\n") + "\n");
    });
  });

  describe("sanitizeFilename", () => {
    it("sanitizes bidi overrides, path traversal, control chars, dots, and Windows reserved names", () => {
      expect(sanitizeFilename(undefined)).toBe("table");
      expect(sanitizeFilename("   ")).toBe("table");
      expect(sanitizeFilename("Sales Q4 2025")).toBe("Sales Q4 2025");
      expect(sanitizeFilename("report\u202Egpj")).toBe("reportgpj");
      expect(sanitizeFilename("../../etc/passwd")).toBe("_.._etc_passwd");
      expect(sanitizeFilename("...hidden...\x00\x1f")).toBe("hidden");
      expect(sanitizeFilename("CON")).toBe("_CON");
      expect(sanitizeFilename("nul.txt")).toBe("_nul.txt");
      expect(sanitizeFilename("a".repeat(200)).length).toBe(120);
    });
  });

  describe("generateTableJSON", () => {
    it("exports an array of typed row objects matching server JSON serialization", () => {
      const headers: Column[] = [
        col("name", "string"),
        col("count", "number"),
        col("ratio", "percent"),
        col("ok", "boolean"),
        col("day", "date"),
        col("dur", "duration"),
        col("tags", "array"),
      ];
      const data = [
        ["Widget", 42, 0.25, true, Date.UTC(2025, 2, 10), 90_000, ["a", "b"]],
        [null, Number.NaN, null, false, null, null, null],
      ];

      const parsed = JSON.parse(generateTableJSON(headers, data));
      expect(parsed).toEqual([
        {
          name: "Widget",
          count: 42,
          ratio: 0.25,
          ok: true,
          day: "2025-03-10T00:00:00Z",
          dur: "1m 30.000s",
          tags: ["a", "b"],
        },
        {
          name: null,
          count: null,
          ratio: null,
          ok: false,
          day: null,
          dur: null,
          tags: null,
        },
      ]);
    });

    it("disambiguates duplicate column names, unnamed #percent/#trend headers, and handles __proto__ safely", () => {
      const headers: Column[] = [
        col("id", "number"),
        col("id", "number"),
        col("__proto__", "string"),
        { name: "", type: "percent", nullable: false, tag: "" },
        { name: "", type: "number", nullable: false, tag: "trend" },
        col("", "string"),
      ];
      const json = generateTableJSON(headers, [[1, 2, "safe", 0.5, 1.2, "x"]]);
      expect(json).toContain("\"__proto__\": \"safe\"");
      const parsed = JSON.parse(json);
      expect(parsed[0].id).toBe(1);
      expect(parsed[0].id_2).toBe(2);
      expect(parsed[0].percent).toBe(0.5);
      expect(parsed[0].trend).toBe(1.2);
      expect(parsed[0].column_6).toBe("x");

      const csv = generateTableCSV(headers, [[1, 2, "safe", 0.5, 1.2, "x"]]);
      expect(csv.split("\n")[0]).toBe("id,id_2,__proto__,percent,trend,column_6");
    });

    it("returns an empty array for empty data", () => {
      expect(generateTableJSON([col("a", "string")], [])).toBe("[]");
    });
  });

  describe("generateTableXLSX", () => {
    it("produces a valid OOXML ZIP archive matching server StreamQueryXLSX styles, widths, freeze pane, and autofilter", async () => {
      const headers: Column[] = [
        col("Label", "string"),
        col("Amount", "number"),
        col("Share", "percent"),
        col("Flag", "boolean"),
        col("Date", "date"),
        col("Timestamp", "timestamp"),
        col("Month", "month"),
        col("Year", "year"),
        col("Time", "time"),
        col("Duration", "duration"),
        col("Meta", "object"),
        col("Tags", "array"),
      ];
      const data = [
        [
          "\x00 A & <B> \"C\" 'D'\x00 ",
          123.45,
          0.5,
          true,
          Date.UTC(2025, 0, 15),
          Date.UTC(2025, 0, 15, 12, 0, 0),
          Date.UTC(2025, 0, 1),
          Date.UTC(2025, 0, 1),
          6 * 3_600_000,
          12 * 3_600_000,
          { k: "v" },
          ["x", "y"],
        ],
        [
          "x".repeat(40_000), // exceeds Excel 32,767-char cell limit
          Number.NaN,
          null,
          false,
          Date.UTC(1899, 11, 31), // pre-1900 fallback to RFC3339 string
          Date.UTC(1900, 0, 15), // pre-1900-02-29 leap bug adjustment
          Date.UTC(10000, 0, 1), // post-9999 fallback to RFC3339 string
          null,
          null,
          -3_600_000, // negative duration fallback to string
          null,
          null,
        ],
      ];

      const bytes = await generateTableXLSX(headers, data);
      const files = unzipEntries(bytes);

      expect(Object.keys(files).sort()).toEqual([
        "[Content_Types].xml",
        "_rels/.rels",
        "xl/_rels/workbook.xml.rels",
        "xl/styles.xml",
        "xl/workbook.xml",
        "xl/worksheets/sheet1.xml",
      ]);

      const sheet = files["xl/worksheets/sheet1.xml"];
      const workbook = files["xl/workbook.xml"];
      const styles = files["xl/styles.xml"];

      // Styles match server StreamQueryXLSX (bold centered header, NumFmt 22 datetime, right-aligned number, left-aligned wrap text, NumFmt 46 interval)
      expect(styles).toContain("numFmtId=\"22\"");
      expect(styles).toContain("numFmtId=\"46\"");
      expect(styles).toContain("numFmtId=\"49\"");

      // Header row, freeze pane, autofilter, and workbook _FilterDatabase definedName
      expect(sheet).toContain("<sheetPr filterMode=\"true\"/>");
      expect(sheet).toContain("<pane ySplit=\"1\" topLeftCell=\"A2\" activePane=\"bottomLeft\" state=\"frozen\"/>");
      expect(sheet).toContain("<autoFilter ref=\"$A$1:$L$3\"/>");
      expect(workbook).toContain("name=\"_xlnm._FilterDatabase\">&apos;Sheet1&apos;!$A$1:$L$3</definedName>");
      expect(sheet).toContain("<c r=\"A1\" t=\"inlineStr\" s=\"1\"><is><t>Label</t></is></c>");

      // Row 2 typed cells matching server StreamQueryXLSX styles:
      // s=2 datetime (NumFmt 22), s=3 number, s=4 text, s=5 interval (NumFmt 46), s=6 time (NumFmt 21)
      expect(sheet).toContain("<c r=\"A2\" t=\"inlineStr\" s=\"4\"><is><t xml:space=\"preserve\"> A &amp; &lt;B&gt; &quot;C&quot; &apos;D&apos; </t></is></c>");
      expect(sheet).toContain("<c r=\"B2\" s=\"3\"><v>123.45</v></c>");
      expect(sheet).toContain("<c r=\"C2\" s=\"3\"><v>0.5</v></c>");
      expect(sheet).toContain("<c r=\"D2\" t=\"inlineStr\" s=\"4\"><is><t>true</t></is></c>");
      // 2025-01-15 in Excel serial: Date.UTC(2025, 0, 15) / 86400000 + 25569 = 45672
      expect(sheet).toContain("<c r=\"E2\" s=\"2\"><v>45672</v></c>");
      expect(sheet).toContain("<c r=\"F2\" s=\"2\"><v>45672.5</v></c>");
      expect(sheet).toContain("<c r=\"G2\" s=\"2\"><v>45658</v></c>");
      expect(sheet).toContain("<c r=\"H2\" s=\"2\"><v>45658</v></c>");
      expect(sheet).toContain("<c r=\"I2\" s=\"6\"><v>0.250000</v></c>");
      expect(sheet).toContain("<c r=\"J2\" s=\"5\"><v>0.500000</v></c>");
      expect(sheet).toContain("<c r=\"K2\" t=\"inlineStr\" s=\"4\"><is><t>{&quot;k&quot;:&quot;v&quot;}</t></is></c>");
      expect(sheet).toContain("<c r=\"L2\" t=\"inlineStr\" s=\"4\"><is><t>x, y</t></is></c>");

      // Row 3 edge cases
      expect(sheet).toContain(`<c r="A3" t="inlineStr" s="4"><is><t>${"x".repeat(32_767)}</t></is></c>`);
      expect(sheet).not.toContain("NaN");
      expect(sheet).toContain("<c r=\"D3\" t=\"inlineStr\" s=\"4\"><is><t>false</t></is></c>");
      expect(sheet).toContain("<c r=\"E3\" t=\"inlineStr\" s=\"4\"><is><t>1899-12-31T00:00:00Z</t></is></c>");
      // 1900-01-15 -> serial 15 (with 1900 leap bug adjustment)
      expect(sheet).toContain("<c r=\"F3\" s=\"2\"><v>15</v></c>");
      expect(sheet).toContain("<c r=\"G3\" t=\"inlineStr\" s=\"4\"><is><t>10000-01-01T00:00:00Z</t></is></c>");
      expect(sheet).toContain("<c r=\"J3\" t=\"inlineStr\" s=\"4\"><is><t>-1h</t></is></c>");
    });

    it("escapes OOXML _xHHHH_ sequences, strips lone surrogates, and uses explicit Text format", async () => {
      const emojiBoundary = "a".repeat(32_766) + "🎉"; // high surrogate at 32,766, low at 32,767
      const bytes = await generateTableXLSX(
        [col("Payload", "string")],
        [
          ["_x0000_ and _x202E_"],
          ["ok\uD800lone"],
          [emojiBoundary],
        ],
      );
      const files = unzipEntries(bytes);
      const sheet = files["xl/worksheets/sheet1.xml"];
      const styles = files["xl/styles.xml"];

      expect(styles).toContain("numFmtId=\"49\"");
      expect(sheet).toContain("<t>_x005F_x0000_ and _x005F_x202E_</t>");
      expect(sheet).toContain("<t>oklone</t>");
      // Surrogate pair at boundary is dropped cleanly instead of emitting a lone high surrogate
      expect(sheet).toContain(`<c r="A4" t="inlineStr" s="4"><is><t>${"a".repeat(32_766)}</t></is></c>`);
    });

    it("handles empty tables and empty headers cleanly", async () => {
      const emptyRowsBytes = await generateTableXLSX([col("Only", "string")], []);
      const emptyRowsFiles = unzipEntries(emptyRowsBytes);
      expect(emptyRowsFiles["xl/worksheets/sheet1.xml"]).toContain("<autoFilter ref=\"$A$1:$A$1\"/>");

      const noHeadersBytes = await generateTableXLSX([], []);
      const noHeadersFiles = unzipEntries(noHeadersBytes);
      expect(noHeadersFiles["xl/worksheets/sheet1.xml"]).toContain("<sheetData></sheetData>");
      expect(noHeadersFiles["xl/worksheets/sheet1.xml"]).not.toContain("<autoFilter");
    });
  });
});
