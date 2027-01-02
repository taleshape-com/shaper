// SPDX-License-Identifier: MPL-2.0

import { describe, expect, it } from "vitest";
import {
  calculateColumnMaxChars,
  isTruncatableColumn,
  MIN_TRUNCATE_CHARS,
  measureVisibleText,
  truncateVisibleText,
} from "./tableTruncate";
import type { Column } from "./types";

function col(
  name: string,
  type: Column["type"],
  tag: Column["tag"] = "",
): Column {
  return { name, type, nullable: true, tag };
}

describe("tableTruncate", () => {
  describe("isTruncatableColumn", () => {
    it("truncates string and JSON-like columns only", () => {
      expect(isTruncatableColumn(col("a", "string"))).toBe(true);
      expect(isTruncatableColumn(col("a", "object"))).toBe(true);
      expect(isTruncatableColumn(col("a", "struct"))).toBe(true);
      expect(isTruncatableColumn(col("a", "map"))).toBe(true);
      expect(isTruncatableColumn(col("a", "array"))).toBe(true);

      expect(isTruncatableColumn(col("a", "number"))).toBe(false);
      expect(isTruncatableColumn(col("a", "percent"))).toBe(false);
      expect(isTruncatableColumn(col("a", "boolean"))).toBe(false);
      expect(isTruncatableColumn(col("a", "date"))).toBe(false);
      expect(isTruncatableColumn(col("a", "timestamp"))).toBe(false);
      expect(isTruncatableColumn(col("a", "time"))).toBe(false);
      expect(isTruncatableColumn(col("a", "duration"))).toBe(false);
      expect(isTruncatableColumn(col("a", "string", "trend"))).toBe(false);
      expect(isTruncatableColumn(undefined)).toBe(false);
    });
  });

  describe("measureVisibleText", () => {
    it("measures plain text, markdown links, and multi-line text accurately", () => {
      expect(measureVisibleText("hello")).toEqual({
        totalLength: 5,
        maxLineLength: 5,
      });
      expect(
        measureVisibleText(
          "[Open](https://example.com/a/very/long/path?foo=bar)",
        ),
      ).toEqual({
        totalLength: 4,
        maxLineLength: 4,
      });
      expect(measureVisibleText("short\na much longer line\nend")).toEqual({
        totalLength: 28,
        maxLineLength: 18,
      });
    });
  });

  describe("truncateVisibleText", () => {
    it("leaves strings at or below maxChars untouched", () => {
      const res = truncateVisibleText("exact length string!", 20);
      expect(res.truncated).toBe(false);
      expect(res.plainText).toBe("exact length string!");
    });

    it("truncates long plain text with '...' and trims trailing whitespace before ellipsis", () => {
      const res = truncateVisibleText("Hello wonderful world of tables", 20);
      expect(res.truncated).toBe(true);
      expect(res.plainText).toBe("Hello wonderful w...");
      expect(res.plainText!.length).toBeLessThanOrEqual(20);

      // Trailing space right at cut boundary is trimmed
      const resSpace = truncateVisibleText("Hello world from Shaper", 15);
      expect(resSpace.truncated).toBe(true);
      expect(resSpace.plainText).toBe("Hello world...");
    });

    it("respects very small maxChars <= 3", () => {
      expect(truncateVisibleText("abcdef", 3)).toEqual({
        truncated: true,
        plainText: "...",
      });
      expect(truncateVisibleText("abcdef", 2)).toEqual({
        truncated: true,
        plainText: "..",
      });
    });

    it("does not split emoji surrogate pairs", () => {
      const text = "🎉".repeat(12);
      const res = truncateVisibleText(text, 10);
      expect(res.truncated).toBe(true);
      expect(res.plainText).toBe("🎉".repeat(7) + "...");
    });

    it("does not truncate markdown links whose visible label fits", () => {
      const text =
        "[Open](https://example.com/very/long/url/that/exceeds/twenty/chars)";
      const res = truncateVisibleText(text, 20);
      expect(res.truncated).toBe(false);
      expect(res.parts).toHaveLength(1);
      expect(res.parts![0].href).toBe(
        "https://example.com/very/long/url/that/exceeds/twenty/chars",
      );
    });

    it("truncates long bare URLs while preserving full href", () => {
      const url =
        "https://example.com/very/long/resource/identifier/1234567890";
      const res = truncateVisibleText(url, 25);
      expect(res.truncated).toBe(true);
      expect(res.parts).toHaveLength(1);
      expect(res.parts![0].type).toBe("url");
      expect(res.parts![0].href).toBe(url);
      expect(res.parts![0].content).toBe("https://example.com/ve...");
    });

    it("keeps ellipsis outside a complete link and trims whitespace-only trailing text parts", () => {
      const text = "[Go](https://a.com)   long trailing text";
      const res = truncateVisibleText(text, 8);
      expect(res.truncated).toBe(true);
      expect(res.parts).toEqual([
        {
          type: "url",
          href: "https://a.com",
          content: "Go",
          target: undefined,
          rel: undefined,
        },
        { type: "text", content: "..." },
      ]);
    });

    it("avoids putting ellipsis on a new line when cutting at a newline boundary", () => {
      const text = "Line one here\nLine two here is long";
      const res = truncateVisibleText(text, 17);
      expect(res.truncated).toBe(true);
      expect(res.parts![res.parts!.length - 1].type).not.toBe("linebreak");
      expect(res.parts![res.parts!.length - 1].content.endsWith("...")).toBe(
        true,
      );
    });

    it("handles adversarial malformed markdown input without quadratic ReDoS and deep whitespace without stack overflow", () => {
      const adversarial = "[a](b".repeat(10_000);
      const start = performance.now();
      const m = measureVisibleText(adversarial);
      const t = truncateVisibleText(adversarial, 30);
      const elapsed = performance.now() - start;

      expect(m.totalLength).toBe(50_000);
      expect(t.truncated).toBe(true);
      expect(elapsed).toBeLessThan(250);

      // Alternating spaces & newlines should trim iteratively without stack overflow
      const deepSpaces = " \n".repeat(4_000) + "tail";
      const deepRes = truncateVisibleText(deepSpaces, 8_000);
      expect(deepRes.truncated).toBe(true);
    });
  });

  describe("calculateColumnMaxChars", () => {
    it("scales truncation limit with available table width and column count", () => {
      const twoCols = [col("A", "string"), col("B", "string")];
      const fiveCols = [
        col("A", "string"),
        col("B", "string"),
        col("C", "string"),
        col("D", "string"),
        col("E", "string"),
      ];

      const twoColsWide = calculateColumnMaxChars(
        twoCols,
        [200, 200],
        1000,
        true,
      );
      const twoColsNarrow = calculateColumnMaxChars(
        twoCols,
        [200, 200],
        500,
        true,
      );
      const fiveColsWide = calculateColumnMaxChars(
        fiveCols,
        [200, 200, 200, 200, 200],
        1000,
        true,
      );

      expect(twoColsWide[0]!).toBeGreaterThan(twoColsNarrow[0]!);
      expect(twoColsWide[0]!).toBeGreaterThan(fiveColsWide[0]!);
    });

    it("leaves naturally fitting columns untruncated (null) and gives leftover space to long columns", () => {
      const headers = [
        col("ID", "number"),
        col("Address", "string"),
        col("Date", "date"),
        col("Description", "string"),
      ];
      // Address has maxLineLength 15 (even if multi-line total is 40), fits easily -> null (no truncation)
      const lengths = [4, 15, 12, 300];
      const limits = calculateColumnMaxChars(headers, lengths, 1000, true);

      expect(limits[0]).toBeNull();
      expect(limits[1]).toBeNull();
      expect(limits[2]).toBeNull();
      expect(limits[3]!).toBeGreaterThan(70);
    });

    it("enforces a readable minimum floor when many columns require horizontal scrolling", () => {
      const headers = Array.from({ length: 12 }, (_, i) =>
        col(`Col${i}`, "string"),
      );
      const lengths = new Array(12).fill(200);
      const limits = calculateColumnMaxChars(headers, lengths, 600, true);

      for (const limit of limits) {
        expect(limit).toBe(MIN_TRUNCATE_CHARS);
      }
    });

    it("never truncates narrower than the column header name", () => {
      const longHeader = "Customer Support Ticket Description";
      const headers = Array.from({ length: 10 }, (_, i) =>
        col(i === 0 ? longHeader : `Col${i}`, "string"),
      );
      const lengths = new Array(10).fill(200);
      const limits = calculateColumnMaxChars(headers, lengths, 500, true);

      expect(limits[0]).toBe(longHeader.length);
      expect(limits[1]).toBe(MIN_TRUNCATE_CHARS);
    });
  });
});
