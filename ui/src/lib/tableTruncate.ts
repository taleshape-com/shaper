// SPDX-License-Identifier: MPL-2.0

import type { Column } from "./types";
import { FAST_CHECK_REGEX, splitTextAndUrls, type TextPart } from "./linkUtils";

export const MIN_TRUNCATE_CHARS = 20;
export const DEFAULT_TABLE_WIDTH = 800;
const CELL_HORIZONTAL_PADDING = 32; // p-4 (16px * 2)
const CHAR_WIDTH_NORMAL = 8; // text-sm (14px)
const CHAR_WIDTH_SMALL = 7; // text-xs (12px)
const ELLIPSIS = "...";

export function isTruncatableColumn (header?: Column): boolean {
  if (!header) return false;
  if (header.tag === "trend") return false;
  return (
    header.type === "string" ||
    header.type === "object" ||
    header.type === "struct" ||
    header.type === "map" ||
    header.type === "array"
  );
}

// Compute the visible character length (total) and longest single line length,
// accounting for markdown links like [label](url) whose displayed text is `label`.
export function measureVisibleText (text: string): { totalLength: number; maxLineLength: number } {
  if (!text) {
    return { totalLength: 0, maxLineLength: 0 };
  }
  if (!FAST_CHECK_REGEX.test(text)) {
    return { totalLength: text.length, maxLineLength: text.length };
  }
  const parts = splitTextAndUrls(text);
  let totalLength = 0;
  let currentLineLength = 0;
  let maxLineLength = 0;
  for (const part of parts) {
    if (part.type === "linebreak") {
      totalLength += 1;
      if (currentLineLength > maxLineLength) {
        maxLineLength = currentLineLength;
      }
      currentLineLength = 0;
    } else {
      const len = part.content.length;
      totalLength += len;
      currentLineLength += len;
    }
  }
  if (currentLineLength > maxLineLength) {
    maxLineLength = currentLineLength;
  }
  return { totalLength, maxLineLength };
}

function sliceCodePoints (str: string, maxLen: number): string {
  if (maxLen <= 0) return "";
  const chars = Array.from(str);
  if (chars.length <= maxLen) return str;
  return chars.slice(0, maxLen).join("");
}

export interface TruncatedTextResult {
  truncated: boolean;
  // Set when plain text (no links / linebreaks)
  plainText?: string;
  // Set when text contains links or linebreaks
  parts?: TextPart[];
}

function appendEllipsisToParts (resultParts: TextPart[]): TextPart[] {
  // Strip trailing linebreaks before attaching ellipsis so "..." doesn't sit on an empty line.
  while (resultParts.length > 0 && resultParts[resultParts.length - 1].type === "linebreak") {
    resultParts.pop();
  }
  if (resultParts.length === 0) {
    return [{ type: "text", content: ELLIPSIS }];
  }
  const last = resultParts[resultParts.length - 1];
  if (last.type === "text") {
    const trimmed = last.content.trimEnd();
    if (trimmed.length === 0 && resultParts.length > 1) {
      resultParts.pop();
      return appendEllipsisToParts(resultParts);
    }
    resultParts[resultParts.length - 1] = {
      ...last,
      content: (trimmed.length > 0 ? trimmed : last.content) + ELLIPSIS,
    };
  } else {
    // Keep complete link text unmodified and append ellipsis as trailing plain text.
    resultParts.push({ type: "text", content: ELLIPSIS });
  }
  return resultParts;
}

export function truncateVisibleText (text: string, maxChars: number): TruncatedTextResult {
  if (!text || maxChars <= 0) {
    return { truncated: false, plainText: text };
  }

  if (!FAST_CHECK_REGEX.test(text)) {
    const chars = Array.from(text);
    if (chars.length <= maxChars) {
      return { truncated: false, plainText: text };
    }
    if (maxChars <= ELLIPSIS.length) {
      return { truncated: true, plainText: ELLIPSIS.slice(0, maxChars) };
    }
    const sliced = chars.slice(0, maxChars - ELLIPSIS.length).join("");
    const trimmed = sliced.trimEnd();
    return {
      truncated: true,
      plainText: (trimmed.length > 0 ? trimmed : sliced) + ELLIPSIS,
    };
  }

  const parts = splitTextAndUrls(text);
  let totalCodePoints = 0;
  for (const part of parts) {
    totalCodePoints += part.type === "linebreak" ? 1 : Array.from(part.content).length;
  }
  if (totalCodePoints <= maxChars) {
    return { truncated: false, parts };
  }
  if (maxChars <= ELLIPSIS.length) {
    return { truncated: true, parts: [{ type: "text", content: ELLIPSIS.slice(0, maxChars) }] };
  }

  const resultParts: TextPart[] = [];
  let remaining = maxChars - ELLIPSIS.length;

  for (const part of parts) {
    if (remaining <= 0) {
      break;
    }
    if (part.type === "linebreak") {
      resultParts.push(part);
      remaining -= 1;
      continue;
    }
    const partLen = Array.from(part.content).length;
    if (partLen <= remaining) {
      resultParts.push(part);
      remaining -= partLen;
    } else {
      const sliced = sliceCodePoints(part.content, remaining);
      const trimmed = sliced.trimEnd();
      if (trimmed.length === 0 && part.type === "text" && resultParts.length > 0) {
        return { truncated: true, parts: appendEllipsisToParts(resultParts) };
      }
      resultParts.push({
        ...part,
        content: (trimmed.length > 0 ? trimmed : sliced) + ELLIPSIS,
      });
      return { truncated: true, parts: resultParts };
    }
  }

  return { truncated: true, parts: appendEllipsisToParts(resultParts) };
}

// Compute per-column character truncation limits based on table width, column count,
// and natural column widths using water-filling allocation.
// Returns `null` for non-truncatable columns (numbers, dates, booleans, trends)
// and for columns whose natural width already fits within their fair share.
export function calculateColumnMaxChars (
  headers: Column[],
  columnNaturalLengths: number[],
  containerWidth: number,
  isSmall: boolean,
): (number | null)[] {
  const numCols = headers.length;
  const result: (number | null)[] = new Array(numCols).fill(null);
  if (numCols === 0) {
    return result;
  }

  const charWidth = isSmall ? CHAR_WIDTH_SMALL : CHAR_WIDTH_NORMAL;
  const effectiveWidth = containerWidth > 0 ? containerWidth : DEFAULT_TABLE_WIDTH;

  let remainingWidth = effectiveWidth;
  const truncatableIndices: number[] = [];

  for (let i = 0; i < numCols; i++) {
    const naturalLen = Math.max(headers[i].name.length, columnNaturalLengths[i] ?? 0);
    if (!isTruncatableColumn(headers[i])) {
      remainingWidth -= Math.max(1, naturalLen) * charWidth + CELL_HORIZONTAL_PADDING;
    } else {
      truncatableIndices.push(i);
    }
  }

  if (truncatableIndices.length === 0) {
    return result;
  }

  // Sort truncatable columns by natural length ascending so naturally short text columns
  // claim only what they need and leave the rest of the space for long columns.
  truncatableIndices.sort((a, b) => {
    const lenA = Math.max(headers[a].name.length, columnNaturalLengths[a] ?? 0);
    const lenB = Math.max(headers[b].name.length, columnNaturalLengths[b] ?? 0);
    return lenA - lenB;
  });

  let remainingCols = truncatableIndices.length;
  let sharedMaxChars = MIN_TRUNCATE_CHARS;
  let allocatedCount = 0;

  for (let k = 0; k < truncatableIndices.length; k++) {
    const idx = truncatableIndices[k];
    const naturalLen = Math.max(headers[idx].name.length, columnNaturalLengths[idx] ?? 0);
    const fairSharePx = remainingWidth / remainingCols;
    const neededPx = Math.max(1, naturalLen) * charWidth + CELL_HORIZONTAL_PADDING;

    if (neededPx <= fairSharePx) {
      // Fits naturally without truncation; leave result[idx] as null so multi-line cells
      // in this column aren't unnecessarily truncated either.
      remainingWidth -= neededPx;
      remainingCols -= 1;
      allocatedCount += 1;
    } else {
      const availTextPx = Math.max(0, fairSharePx - CELL_HORIZONTAL_PADDING);
      sharedMaxChars = Math.max(MIN_TRUNCATE_CHARS, Math.floor(availTextPx / charWidth));
      break;
    }
  }

  for (let k = allocatedCount; k < truncatableIndices.length; k++) {
    const idx = truncatableIndices[k];
    result[idx] = Math.max(sharedMaxChars, headers[idx].name.length);
  }

  return result;
}
