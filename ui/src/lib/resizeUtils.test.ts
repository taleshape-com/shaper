// SPDX-License-Identifier: MPL-2.0

import { describe, expect, it } from "vitest";
import {
  clampHeightPercent,
  computeKeyboardResizedHeightPercent,
  computeResizedHeightPercent,
  DEFAULT_EDITOR_HEIGHT_PERCENT,
  MAX_EDITOR_HEIGHT_PERCENT,
  MIN_EDITOR_HEIGHT_PERCENT,
} from "./resizeUtils";

describe("resizeUtils", () => {
  describe("clampHeightPercent", () => {
    it("keeps values within bounds unchanged", () => {
      expect(clampHeightPercent(42)).toBe(42);
      expect(clampHeightPercent(MIN_EDITOR_HEIGHT_PERCENT)).toBe(
        MIN_EDITOR_HEIGHT_PERCENT,
      );
      expect(clampHeightPercent(MAX_EDITOR_HEIGHT_PERCENT)).toBe(
        MAX_EDITOR_HEIGHT_PERCENT,
      );
    });

    it("clamps values below min and above max", () => {
      expect(clampHeightPercent(0)).toBe(MIN_EDITOR_HEIGHT_PERCENT);
      expect(clampHeightPercent(-20)).toBe(MIN_EDITOR_HEIGHT_PERCENT);
      expect(clampHeightPercent(120)).toBe(MAX_EDITOR_HEIGHT_PERCENT);
    });

    it("falls back to default for non-finite values", () => {
      expect(clampHeightPercent(Number.NaN)).toBe(
        DEFAULT_EDITOR_HEIGHT_PERCENT,
      );
      expect(clampHeightPercent(Number.POSITIVE_INFINITY)).toBe(
        DEFAULT_EDITOR_HEIGHT_PERCENT,
      );
      expect(clampHeightPercent(Number.NEGATIVE_INFINITY)).toBe(
        DEFAULT_EDITOR_HEIGHT_PERCENT,
      );
    });

    it("supports custom and inverted bounds safely", () => {
      expect(clampHeightPercent(10, 20, 80)).toBe(20);
      expect(clampHeightPercent(95, 20, 80)).toBe(80);
      expect(clampHeightPercent(10, 80, 20)).toBe(20);
      expect(clampHeightPercent(Number.NaN, 50, 70)).toBe(50);
    });
  });

  describe("computeResizedHeightPercent", () => {
    it("computes new percentage from pixel delta", () => {
      expect(computeResizedHeightPercent(420, 80, 1000)).toBe(50);
      expect(computeResizedHeightPercent(420, -120, 1000)).toBe(30);
    });

    it("clamps dragged height to min and max bounds", () => {
      expect(computeResizedHeightPercent(420, -400, 1000)).toBe(
        MIN_EDITOR_HEIGHT_PERCENT,
      );
      expect(computeResizedHeightPercent(420, 600, 1000)).toBe(
        MAX_EDITOR_HEIGHT_PERCENT,
      );
      expect(computeResizedHeightPercent(420, -400, 1000, 25, 75)).toBe(25);
      expect(computeResizedHeightPercent(420, 600, 1000, 25, 75)).toBe(75);
    });

    it("falls back to default when inputs are invalid or non-finite", () => {
      expect(computeResizedHeightPercent(420, 50, 0)).toBe(
        DEFAULT_EDITOR_HEIGHT_PERCENT,
      );
      expect(computeResizedHeightPercent(420, 50, -100)).toBe(
        DEFAULT_EDITOR_HEIGHT_PERCENT,
      );
      expect(computeResizedHeightPercent(Number.NaN, 50, 1000)).toBe(
        DEFAULT_EDITOR_HEIGHT_PERCENT,
      );
      expect(
        computeResizedHeightPercent(420, Number.POSITIVE_INFINITY, 1000),
      ).toBe(DEFAULT_EDITOR_HEIGHT_PERCENT);
      expect(computeResizedHeightPercent(420, 50, Number.NaN)).toBe(
        DEFAULT_EDITOR_HEIGHT_PERCENT,
      );
    });
  });

  describe("computeKeyboardResizedHeightPercent", () => {
    it("adjusts height with ArrowUp and ArrowDown", () => {
      expect(computeKeyboardResizedHeightPercent(42, "ArrowUp")).toBe(37);
      expect(computeKeyboardResizedHeightPercent(42, "ArrowDown")).toBe(47);
      expect(computeKeyboardResizedHeightPercent(42, "ArrowUp", true)).toBe(32);
      expect(computeKeyboardResizedHeightPercent(42, "ArrowDown", true)).toBe(
        52,
      );
    });

    it("clamps ArrowUp and ArrowDown at bounds", () => {
      expect(computeKeyboardResizedHeightPercent(14, "ArrowUp")).toBe(
        MIN_EDITOR_HEIGHT_PERCENT,
      );
      expect(computeKeyboardResizedHeightPercent(88, "ArrowDown")).toBe(
        MAX_EDITOR_HEIGHT_PERCENT,
      );
    });

    it("supports Home, End, Enter, and 0 shortcuts with custom bounds", () => {
      expect(computeKeyboardResizedHeightPercent(42, "Home")).toBe(
        MIN_EDITOR_HEIGHT_PERCENT,
      );
      expect(computeKeyboardResizedHeightPercent(42, "End")).toBe(
        MAX_EDITOR_HEIGHT_PERCENT,
      );
      expect(computeKeyboardResizedHeightPercent(70, "Enter")).toBe(
        DEFAULT_EDITOR_HEIGHT_PERCENT,
      );
      expect(computeKeyboardResizedHeightPercent(20, "0")).toBe(
        DEFAULT_EDITOR_HEIGHT_PERCENT,
      );
      expect(
        computeKeyboardResizedHeightPercent(50, "Home", false, 40, 20, 80),
      ).toBe(20);
      expect(
        computeKeyboardResizedHeightPercent(50, "End", false, 40, 20, 80),
      ).toBe(80);
      expect(
        computeKeyboardResizedHeightPercent(50, "Enter", false, 40, 20, 80),
      ).toBe(40);
      expect(computeKeyboardResizedHeightPercent(Number.NaN, "ArrowDown")).toBe(
        47,
      );
    });

    it("returns null for unhandled keys", () => {
      expect(computeKeyboardResizedHeightPercent(42, "Tab")).toBeNull();
      expect(computeKeyboardResizedHeightPercent(42, "a")).toBeNull();
    });
  });
});
