// SPDX-License-Identifier: MPL-2.0

import * as echarts from "echarts";
import * as echartsCore from "echarts/core";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("echarts/core", async (importOriginal) => {
  const actual = await importOriginal<typeof import("echarts/core")>();
  return {
    ...actual,
    init: vi.fn(actual.init),
  };
});

import {
  areChartFontsReady,
  areCompatibleHoverIndexTypes,
  CHART_EXPORT_SIZES,
  type ChartExportConfig,
  constructCategoryColors,
  downloadChartAsImage,
  extractMarkLineNumber,
  formatFontFamilyForLoad,
  getCategoryXAxisLabelLayout,
  getCategoryXAxisNameGap,
  getCategoryYAxisLabelLayout,
  getChartFont,
  getChartFontDescriptors,
  getComputedCssValue,
  getContinuousAxisLabelValues,
  getDisplayFont,
  getMarkLineAxisBounds,
  getMarkLineLabelAlignment,
  getNiceAxisRange,
  getNiceNumber,
  getSinglePointHoverValue,
  getSortedContinuousValues,
  getSyncedHoverIndex,
  getThemeColors,
  measureCategoryAxisLength,
  resetChartFontLoadCache,
  toSingleLine,
  truncateTimeToType,
  waitForChartFonts,
} from "./chartUtils";

describe("toSingleLine", () => {
  it("should return single-line string unchanged", () => {
    expect(toSingleLine("hello world")).toBe("hello world");
    expect(toSingleLine("")).toBe("");
  });

  it("should replace newline with space", () => {
    expect(toSingleLine("hello\nworld")).toBe("hello world");
    expect(toSingleLine("axis\nlabel\nhere")).toBe("axis label here");
  });

  it("should replace windows CRLF with space", () => {
    expect(toSingleLine("hello\r\nworld")).toBe("hello world");
    expect(toSingleLine("foo\r\nbar\r\nbaz")).toBe("foo bar baz");
  });

  it("should replace classic Mac CR with space", () => {
    expect(toSingleLine("hello\rworld")).toBe("hello world");
  });

  it("should handle consecutive newlines", () => {
    expect(toSingleLine("hello\n\nworld")).toBe("hello  world");
    expect(toSingleLine("hello\r\n\r\nworld")).toBe("hello  world");
  });

  it("should handle leading and trailing newlines", () => {
    expect(toSingleLine("\nhello\n")).toBe(" hello ");
    expect(toSingleLine("\r\nworld\r\n")).toBe(" world ");
  });

  it("should preserve non-string values", () => {
    expect(toSingleLine(null)).toBeNull();
    expect(toSingleLine(undefined)).toBeUndefined();
    expect(toSingleLine(123)).toBe(123);
    expect(toSingleLine(0)).toBe(0);
  });
});

describe("constructCategoryColors", () => {
  it("should assign colors and populate both cleaned and original category keys", () => {
    const categories = ["North\nAmerica", "South\r\nAmerica", "Europe"];
    const colorsByCategory = {
      "North America": "#ff0000",
      "South\r\nAmerica": "#00ff00",
    };

    const categoryColors = constructCategoryColors(
      categories,
      colorsByCategory,
      false,
    );

    expect(categoryColors.get("North America")).toBe("#ff0000");
    expect(categoryColors.get("North\nAmerica")).toBe("#ff0000");

    expect(categoryColors.get("South America")).toBe("#00ff00");
    expect(categoryColors.get("South\r\nAmerica")).toBe("#00ff00");

    expect(categoryColors.has("Europe")).toBe(true);
  });
});

describe("getComputedCssValue and theme utilities", () => {
  it("should return fallback var when document is undefined", () => {
    expect(getComputedCssValue("--shaper-primary-color")).toBe(
      "var(--shaper-primary-color)",
    );
    expect(getChartFont()).toBe("sans-serif");
  });

  describe("with mock DOM", () => {
    let originalDoc: any;
    let originalWin: any;
    let originalGetComputedStyle: any;

    beforeEach(() => {
      originalDoc = (global as any).document;
      originalWin = (global as any).window;
      originalGetComputedStyle = (global as any).getComputedStyle;
    });

    afterEach(() => {
      (global as any).document = originalDoc;
      (global as any).window = originalWin;
      (global as any).getComputedStyle = originalGetComputedStyle;
    });

    it("should resolve scoped css values from target element or chart id", () => {
      const scopedStyle = {
        getPropertyValue: (prop: string) => {
          if (prop === "--shaper-font") return "CustomFont, sans-serif";
          if (prop === "--shaper-primary-color-alternate") return "#ff00ff";
          return "";
        },
      };

      const rootStyle = {
        getPropertyValue: (prop: string) => {
          if (prop === "--shaper-font") return "RootFont";
          if (prop === "--shaper-background-color") return "#ffffff";
          return "";
        },
      };

      const mockScopeEl = {
        closest: () => mockScopeEl,
      };

      const mockChartEl = {
        closest: (sel: string) =>
          sel === ".shaper-scope" ? mockScopeEl : null,
      };

      const mockDoc = {
        documentElement: {},
        querySelector: (sel: string) => {
          if (sel === '[data-chart-id="test-chart"]') return mockChartEl;
          if (sel === ".shaper-scope") return mockScopeEl;
          return null;
        },
      };

      (global as any).document = mockDoc;
      (global as any).window = {};
      (global as any).getComputedStyle = (el: any) => {
        if (el === mockScopeEl) return scopedStyle;
        return rootStyle;
      };

      // 1. Target chartId resolves closest .shaper-scope
      expect(getComputedCssValue("--shaper-font", "test-chart")).toBe(
        "CustomFont, sans-serif",
      );
      expect(getChartFont("test-chart")).toBe("CustomFont, sans-serif");
      expect(getDisplayFont("test-chart")).toBe("sans-serif"); // fallback when empty
      expect(getThemeColors(false, "test-chart").primaryColor).toBe("#ff00ff");

      // 2. Falls back to documentElement when variable is not defined on scoped element
      expect(
        getComputedCssValue("--shaper-background-color", "test-chart"),
      ).toBe("#ffffff");

      // 3. Falls back to var() when not defined anywhere
      expect(getComputedCssValue("--undefined-var", "test-chart")).toBe(
        "var(--undefined-var)",
      );

      // 4. Works with direct element passed
      expect(getComputedCssValue("--shaper-font", mockChartEl as any)).toBe(
        "CustomFont, sans-serif",
      );
    });

    it("should handle numeric chart IDs like '3-1' safely even when querySelector throws", () => {
      const scopedStyle = {
        getPropertyValue: (prop: string) => {
          if (prop === "--shaper-font") return "ScopedChartFont";
          return "";
        },
      };

      const mockScopeEl = {
        closest: () => mockScopeEl,
      };

      const mockChartEl = {
        closest: (sel: string) =>
          sel === ".shaper-scope" ? mockScopeEl : null,
      };

      const mockDoc = {
        documentElement: {},
        querySelector: (sel: string) => {
          if (sel === '[data-chart-id="3-1"]') return mockChartEl;
          if (sel === ".shaper-scope") return mockScopeEl;
          if (sel === "3-1") {
            throw new Error(
              "Failed to execute 'querySelector' on 'Document': '3-1' is not a valid selector.",
            );
          }
          return null;
        },
        getElementById: () => null,
      };

      (global as any).document = mockDoc;
      (global as any).window = {};
      (global as any).getComputedStyle = (el: any) => {
        if (el === mockScopeEl) return scopedStyle;
        return { getPropertyValue: () => "" };
      };

      // 1. Mounted chart id '3-1' resolves properly
      expect(getComputedCssValue("--shaper-font", "3-1")).toBe(
        "ScopedChartFont",
      );

      // 2. Unmounted chart id '3-2' where querySelector throws on fallback '3-2' does not crash
      mockDoc.querySelector = (sel: string) => {
        if (sel === ".shaper-scope") return mockScopeEl;
        if (sel === "3-2") {
          throw new Error(
            "Failed to execute 'querySelector' on 'Document': '3-2' is not a valid selector.",
          );
        }
        return null;
      };

      expect(() => getComputedCssValue("--shaper-font", "3-2")).not.toThrow();
      expect(getComputedCssValue("--shaper-font", "3-2")).toBe(
        "ScopedChartFont",
      );
    });
  });
});

describe("getNiceNumber and getNiceAxisRange", () => {
  it("computes nice numbers correctly", () => {
    expect(getNiceNumber(42, true)).toBe(50);
    expect(getNiceNumber(12, true)).toBe(10);
    expect(getNiceNumber(0, true)).toBe(1);
    expect(getNiceNumber(-10, true)).toBe(1);
  });

  it("computes nice axis range correctly", () => {
    expect(getNiceAxisRange(0, 42)).toEqual({ niceMin: 0, niceMax: 50 });
    expect(getNiceAxisRange(20, 150)).toEqual({ niceMin: 0, niceMax: 150 });
    expect(getNiceAxisRange(-15, 30)).toEqual({ niceMin: -20, niceMax: 30 });
    expect(getNiceAxisRange(0, 0)).toEqual({ niceMin: 0, niceMax: 1 });
    expect(getNiceAxisRange(50, 50)).toEqual({ niceMin: 0, niceMax: 60 });
    expect(getNiceAxisRange(-50, -50)).toEqual({ niceMin: -60, niceMax: 0 });
    expect(getNiceAxisRange(0.02, 0.08)).toEqual({
      niceMin: 0.02,
      niceMax: 0.08,
    });
  });
});

describe("extractMarkLineNumber", () => {
  it("extracts numeric values", () => {
    expect(extractMarkLineNumber(50)).toBe(50);
    expect(extractMarkLineNumber("50")).toBe(50);
    expect(extractMarkLineNumber(0)).toBe(0);
    expect(extractMarkLineNumber(-15.5)).toBe(-15.5);
    expect(extractMarkLineNumber(NaN)).toBeUndefined();
    expect(extractMarkLineNumber(Infinity)).toBeUndefined();
    expect(extractMarkLineNumber("abc")).toBeUndefined();
  });

  it("extracts time values when isTime is true", () => {
    const ts = 1704153600000;
    expect(extractMarkLineNumber(ts, true)).toBe(ts);
    expect(extractMarkLineNumber("2024-01-02T00:00:00.000Z", true)).toBe(ts);
  });
});

describe("getMarkLineAxisBounds", () => {
  it("returns undefined callbacks if no valid values", () => {
    const bounds = getMarkLineAxisBounds([]);
    expect(bounds.min).toBeUndefined();
    expect(bounds.max).toBeUndefined();
  });

  it("returns undefined when markLine is inside data range", () => {
    const bounds = getMarkLineAxisBounds([25], { scale: false });
    expect(bounds.min!({ min: 20, max: 30 })).toBeUndefined();
    expect(bounds.max!({ min: 20, max: 30 })).toBeUndefined();
  });

  it("expands max when markLine is above data max", () => {
    const bounds = getMarkLineAxisBounds([42], { scale: false });
    expect(bounds.min!({ min: 20, max: 30 })).toBeUndefined();
    expect(bounds.max!({ min: 20, max: 30 })).toBe(50);
  });

  it("expands min when markLine is below 0 or data min", () => {
    const bounds = getMarkLineAxisBounds([-15], { scale: false });
    expect(bounds.min!({ min: 20, max: 30 })).toBe(-20);
    expect(bounds.max!({ min: 20, max: 30 })).toBeUndefined();
  });

  it("handles empty data properly", () => {
    const bounds = getMarkLineAxisBounds([50], { scale: false });
    expect(bounds.min!({ min: NaN, max: NaN })).toBe(0);
    expect(bounds.max!({ min: NaN, max: NaN })).toBe(50);

    const negBounds = getMarkLineAxisBounds([-15], { scale: false });
    expect(negBounds.min!({ min: NaN, max: NaN })).toBe(-15);
    expect(negBounds.max!({ min: NaN, max: NaN })).toBe(0);
  });

  it("handles time axis bounds with empty and non-empty data", () => {
    const t = 1704153600000;
    const timeBounds = getMarkLineAxisBounds([t], {
      isTime: true,
      scale: true,
    });
    expect(timeBounds.min!({ min: NaN, max: NaN })).toBe(t - 86400000);
    expect(timeBounds.max!({ min: NaN, max: NaN })).toBe(t + 86400000);

    const tEarly = t - 2000000;
    const tLate = t + 2000000;
    const earlyBounds = getMarkLineAxisBounds([tEarly], {
      isTime: true,
      scale: true,
    });
    expect(earlyBounds.min!({ min: t, max: t + 1000 })).toBe(tEarly);
    expect(earlyBounds.max!({ min: t, max: t + 1000 })).toBeUndefined();

    const lateBounds = getMarkLineAxisBounds([tLate], {
      isTime: true,
      scale: true,
    });
    expect(lateBounds.min!({ min: t, max: t + 1000 })).toBeUndefined();
    expect(lateBounds.max!({ min: t, max: t + 1000 })).toBe(tLate);
  });

  it("handles multiple markLines with both min and max outside range", () => {
    const bounds = getMarkLineAxisBounds([-50, 150], { scale: false });
    expect(bounds.min!({ min: 10, max: 20 })).toBe(-50);
    expect(bounds.max!({ min: 10, max: 20 })).toBe(150);
  });

  it("handles decimal markLine values", () => {
    const bounds = getMarkLineAxisBounds([0.08], { scale: false });
    expect(bounds.min!({ min: 0.01, max: 0.04 })).toBeUndefined();
    expect(bounds.max!({ min: 0.01, max: 0.04 })).toBe(0.08);
  });

  it("clamps stacked percent axis max to 1 when float sum is slightly above 1", () => {
    const bounds = getMarkLineAxisBounds([], {
      scale: false,
      isStackedPercent: true,
    });
    expect(bounds.min).toBeUndefined();
    expect(
      bounds.max!({ min: 0, max: 0.33000001311302185 + 0.6700000166893005 }),
    ).toBe(1);
    expect(bounds.max!({ min: 0, max: 0.8 })).toBeUndefined();
    expect(bounds.max!({ min: 0, max: 1.25 })).toBeUndefined();

    // With markLine below 1, still clamps to 1
    const boundsWithLowerMark = getMarkLineAxisBounds([0.8], {
      scale: false,
      isStackedPercent: true,
    });
    expect(
      boundsWithLowerMark.max!({
        min: 0,
        max: 0.33000001311302185 + 0.6700000166893005,
      }),
    ).toBe(1);

    // With markLine above 1, markLine still expands the axis
    const boundsWithMark = getMarkLineAxisBounds([1.2], {
      scale: false,
      isStackedPercent: true,
    });
    expect(
      boundsWithMark.max!({
        min: 0,
        max: 0.33000001311302185 + 0.6700000166893005,
      }),
    ).toBe(1.5);
  });
});

describe("ECharts markLine visibility with getMarkLineAxisBounds", () => {
  it("renders yLine outside data range in SVG", () => {
    const yBounds = getMarkLineAxisBounds([50], { scale: false });
    const chart = echarts.init(null, null, {
      renderer: "svg",
      ssr: true,
      width: 500,
      height: 300,
    });
    chart.setOption({
      xAxis: { type: "category", data: ["A", "B"] },
      yAxis: {
        type: "value",
        min: yBounds.min,
        max: yBounds.max,
      },
      series: [
        { type: "line", data: [10, 20] },
        {
          type: "line",
          markLine: {
            data: [{ yAxis: 50, label: { formatter: "Goal50" } }],
          },
        },
      ],
    });
    const svg = chart.renderToSVGString();
    expect(svg).toContain("Goal50");
  });

  it("renders negative yLine in SVG", () => {
    const yBounds = getMarkLineAxisBounds([-25], { scale: false });
    const chart = echarts.init(null, null, {
      renderer: "svg",
      ssr: true,
      width: 500,
      height: 300,
    });
    chart.setOption({
      xAxis: { type: "category", data: ["A", "B"] },
      yAxis: {
        type: "value",
        min: yBounds.min,
        max: yBounds.max,
      },
      series: [
        { type: "line", data: [10, 20] },
        {
          type: "line",
          markLine: {
            data: [{ yAxis: -25, label: { formatter: "Loss25" } }],
          },
        },
      ],
    });
    const svg = chart.renderToSVGString();
    expect(svg).toContain("Loss25");
  });

  it("renders xLine on continuous value xAxis outside data range", () => {
    const xBounds = getMarkLineAxisBounds([60], { scale: true });
    const chart = echarts.init(null, null, {
      renderer: "svg",
      ssr: true,
      width: 500,
      height: 300,
    });
    chart.setOption({
      xAxis: {
        type: "value",
        min: xBounds.min,
        max: xBounds.max,
      },
      yAxis: { type: "value" },
      series: [
        {
          type: "line",
          data: [
            [10, 10],
            [20, 20],
          ],
        },
        {
          type: "line",
          markLine: {
            data: [{ xAxis: 60, label: { formatter: "Milestone60" } }],
          },
        },
      ],
    });
    const svg = chart.renderToSVGString();
    expect(svg).toContain("Milestone60");
  });

  it("renders markLine on empty chart without data", () => {
    const yBounds = getMarkLineAxisBounds([30], { scale: false });
    const chart = echarts.init(null, null, {
      renderer: "svg",
      ssr: true,
      width: 500,
      height: 300,
    });
    chart.setOption({
      xAxis: { type: "category", data: [""] },
      yAxis: {
        type: "value",
        min: yBounds.min,
        max: yBounds.max,
      },
      series: [
        {
          type: "line",
          data: [],
          markLine: {
            data: [{ yAxis: 30, label: { formatter: "Target30" } }],
          },
        },
      ],
    });
    const svg = chart.renderToSVGString();
    expect(svg).toContain("Target30");
  });

  it("renders Scatterplot yLine outside data range in SVG", () => {
    const yBounds = getMarkLineAxisBounds([85], { scale: false });
    const chart = echarts.init(null, null, {
      renderer: "svg",
      ssr: true,
      width: 500,
      height: 300,
    });
    chart.setOption({
      xAxis: { type: "category", data: ["A", "B"] },
      yAxis: {
        type: "value",
        min: yBounds.min,
        max: yBounds.max,
      },
      series: [
        { type: "scatter", data: [15, 25] },
        {
          type: "scatter",
          markLine: {
            data: [{ yAxis: 85, label: { formatter: "ScatterY85" } }],
          },
        },
      ],
    });
    const svg = chart.renderToSVGString();
    expect(svg).toContain("ScatterY85");
  });

  it("renders Scatterplot xLine outside continuous data range in SVG", () => {
    const xBounds = getMarkLineAxisBounds([100], { scale: true });
    const chart = echarts.init(null, null, {
      renderer: "svg",
      ssr: true,
      width: 500,
      height: 300,
    });
    chart.setOption({
      xAxis: {
        type: "value",
        min: xBounds.min,
        max: xBounds.max,
      },
      yAxis: { type: "value" },
      series: [
        {
          type: "scatter",
          data: [
            [10, 20],
            [20, 30],
          ],
        },
        {
          type: "scatter",
          markLine: {
            data: [{ xAxis: 100, label: { formatter: "ScatterX100" } }],
          },
        },
      ],
    });
    const svg = chart.renderToSVGString();
    expect(svg).toContain("ScatterX100");
  });

  it("renders Boxplot yLine outside data range in SVG", () => {
    const yBounds = getMarkLineAxisBounds([90], { scale: false });
    const chart = echarts.init(null, null, {
      renderer: "svg",
      ssr: true,
      width: 500,
      height: 300,
    });
    chart.setOption({
      xAxis: { type: "category", data: ["Group A"] },
      yAxis: {
        type: "value",
        min: yBounds.min,
        max: yBounds.max,
      },
      series: [
        {
          type: "boxplot",
          data: [[10, 20, 30, 40, 50]],
        },
        {
          type: "line",
          markLine: {
            data: [{ yAxis: 90, label: { formatter: "BoxGoal90" } }],
          },
        },
      ],
    });
    const svg = chart.renderToSVGString();
    expect(svg).toContain("BoxGoal90");
  });

  it("renders Boxplot xLine on missing category in SVG", () => {
    const chart = echarts.init(null, null, {
      renderer: "svg",
      ssr: true,
      width: 500,
      height: 300,
    });
    chart.setOption({
      xAxis: { type: "category", data: ["Group A", "Group B"] },
      yAxis: { type: "value" },
      series: [
        {
          type: "boxplot",
          data: [[10, 20, 30, 40, 50]], // only Group A has data
        },
        {
          type: "line",
          markLine: {
            data: [{ xAxis: "Group B", label: { formatter: "EventB" } }],
          },
        },
      ],
    });
    const svg = chart.renderToSVGString();
    expect(svg).toContain("EventB");
  });

  it("renders empty Boxplot with yLine in SVG", () => {
    const yBounds = getMarkLineAxisBounds([50], { scale: false });
    const chart = echarts.init(null, null, {
      renderer: "svg",
      ssr: true,
      width: 500,
      height: 300,
    });
    chart.setOption({
      xAxis: { type: "category", data: [""] },
      yAxis: {
        type: "value",
        min: yBounds.min,
        max: yBounds.max,
      },
      series: [
        {
          type: "line",
          markLine: {
            data: [{ yAxis: 50, label: { formatter: "BoxEmpty50" } }],
          },
        },
      ],
    });
    const svg = chart.renderToSVGString();
    expect(svg).toContain("BoxEmpty50");
  });
});

describe("getMarkLineLabelAlignment", () => {
  it("returns default center when options are not provided", () => {
    expect(getMarkLineLabelAlignment("test")).toEqual({ align: "center" });
    expect(getMarkLineLabelAlignment(50)).toEqual({ align: "center" });
  });

  describe("categorical axis", () => {
    const categories = ["Jan", "Feb", "Mar", "Apr", "May"];

    it("aligns right with inward padding for the last category", () => {
      expect(getMarkLineLabelAlignment("May", { categories })).toEqual({
        align: "right",
        padding: [0, 4, 0, 0],
      });
    });

    it("aligns left with inward padding for the first category", () => {
      expect(getMarkLineLabelAlignment("Jan", { categories })).toEqual({
        align: "left",
        padding: [0, 0, 0, 4],
      });
    });

    it("aligns center for middle categories", () => {
      expect(getMarkLineLabelAlignment("Feb", { categories })).toEqual({
        align: "center",
      });
      expect(getMarkLineLabelAlignment("Mar", { categories })).toEqual({
        align: "center",
      });
      expect(getMarkLineLabelAlignment("Apr", { categories })).toEqual({
        align: "center",
      });
    });

    it("matches dates even if represented in different format/string", () => {
      const dateCategories = [
        "2024-01-01T00:00:00.000Z",
        "2024-02-01T00:00:00.000Z",
        "2024-03-01T00:00:00.000Z",
      ];
      expect(
        getMarkLineLabelAlignment("2024-03-01T00:00:00Z", {
          categories: dateCategories,
        }),
      ).toEqual({
        align: "right",
        padding: [0, 4, 0, 0],
      });
      expect(
        getMarkLineLabelAlignment(
          new Date("2024-01-01T00:00:00.000Z").getTime(),
          { categories: dateCategories },
        ),
      ).toEqual({
        align: "left",
        padding: [0, 0, 0, 4],
      });
    });

    it("falls back to center when categories array has 1 or 0 items", () => {
      expect(
        getMarkLineLabelAlignment("Single", { categories: ["Single"] }),
      ).toEqual({
        align: "center",
      });
      expect(getMarkLineLabelAlignment("None", { categories: [] })).toEqual({
        align: "center",
      });
    });
  });

  describe("continuous axis", () => {
    it("aligns right when value is near or at max (>= 90% of range)", () => {
      expect(
        getMarkLineLabelAlignment(95, { isContinuous: true, min: 0, max: 100 }),
      ).toEqual({
        align: "right",
        padding: [0, 4, 0, 0],
      });
      expect(
        getMarkLineLabelAlignment(90, { isContinuous: true, min: 0, max: 100 }),
      ).toEqual({
        align: "right",
        padding: [0, 4, 0, 0],
      });
      expect(
        getMarkLineLabelAlignment(100, {
          isContinuous: true,
          min: 0,
          max: 100,
        }),
      ).toEqual({
        align: "right",
        padding: [0, 4, 0, 0],
      });
    });

    it("aligns left when value is near or at min (<= 10% of range)", () => {
      expect(
        getMarkLineLabelAlignment(5, { isContinuous: true, min: 0, max: 100 }),
      ).toEqual({
        align: "left",
        padding: [0, 0, 0, 4],
      });
      expect(
        getMarkLineLabelAlignment(10, { isContinuous: true, min: 0, max: 100 }),
      ).toEqual({
        align: "left",
        padding: [0, 0, 0, 4],
      });
      expect(
        getMarkLineLabelAlignment(0, { isContinuous: true, min: 0, max: 100 }),
      ).toEqual({
        align: "left",
        padding: [0, 0, 0, 4],
      });
    });

    it("aligns center when value is in the middle 80% range", () => {
      expect(
        getMarkLineLabelAlignment(50, { isContinuous: true, min: 0, max: 100 }),
      ).toEqual({
        align: "center",
      });
      expect(
        getMarkLineLabelAlignment(15, { isContinuous: true, min: 0, max: 100 }),
      ).toEqual({
        align: "center",
      });
      expect(
        getMarkLineLabelAlignment(85, { isContinuous: true, min: 0, max: 100 }),
      ).toEqual({
        align: "center",
      });
    });

    it("renders ECharts SVG with right-aligned markLine label tucked inward", () => {
      const alignment = getMarkLineLabelAlignment("D", {
        categories: ["A", "B", "C", "D"],
      });
      const chart = echarts.init(null, null, {
        renderer: "svg",
        ssr: true,
        width: 500,
        height: 300,
      });
      chart.setOption({
        grid: { left: 50, right: 20, top: 40, bottom: 30 },
        xAxis: { type: "category", data: ["A", "B", "C", "D"] },
        yAxis: { type: "value" },
        series: [
          {
            type: "line",
            data: [10, 20, 30, 40],
            markLine: {
              data: [
                {
                  xAxis: "D",
                  label: {
                    formatter: "RightEdgeLabel",
                    position: "end",
                    align: alignment.align,
                    padding: alignment.padding,
                  },
                },
              ],
            },
          },
        ],
      });
      const svg = chart.renderToSVGString();
      expect(svg).toContain("RightEdgeLabel");
      expect(svg).toContain('text-anchor="end"');
    });

    it("renders horizontal bar chart with vertical markLine label horizontally at the top", () => {
      const chart = echarts.init(null, null, {
        renderer: "svg",
        ssr: true,
        width: 500,
        height: 300,
      });
      chart.setOption({
        grid: { left: 80, right: 20, top: 40, bottom: 40 },
        xAxis: { type: "value", min: 0, max: 100 },
        yAxis: {
          type: "category",
          data: ["Ingestion", "Transformation", "Indexing"],
        },
        series: [
          {
            type: "bar",
            data: [22, 48, 31],
            markLine: {
              data: [
                {
                  xAxis: 80,
                  label: {
                    formatter: "Max SLA (80s)",
                    position: "end",
                    distance: 3.8,
                    align: "center",
                  },
                },
              ],
            },
          },
        ],
      });
      const svg = chart.renderToSVGString();
      expect(svg).toContain("Max SLA (80s)");
      // Verify it is placed horizontally using translate() without 90-degree matrix rotation
      const match = svg.match(/<text[^>]*>Max SLA \(80s\)<\/text>/);
      expect(match).toBeTruthy();
      expect(match![0]).toContain("translate");
      expect(match![0]).not.toContain("matrix(0,-1,1,0");
    });

    it("does not scale stacked percent bar chart axis to 120% when float values sum slightly above 1", () => {
      const xBounds = getMarkLineAxisBounds([], {
        scale: false,
        isStackedPercent: true,
      });
      const chart = echarts.init(null, null, {
        renderer: "svg",
        ssr: true,
        width: 500,
        height: 300,
      });
      chart.setOption({
        xAxis: {
          type: "value",
          min: xBounds.min,
          max: xBounds.max,
          axisLabel: {
            formatter: (v: number) => `${Math.round(v * 10000) / 100}%`,
          },
        },
        yAxis: { type: "category", data: ["point"] },
        series: [
          { type: "bar", stack: "stack", data: [0.33000001311302185] },
          { type: "bar", stack: "stack", data: [0.6700000166893005] },
        ],
      });
      const svg = chart.renderToSVGString();
      expect(svg).toContain(">100%</text>");
      expect(svg).not.toContain(">120%</text>");
    });
  });
});

describe("getCategoryXAxisLabelLayout", () => {
  it("shows all labels horizontally when they fit", () => {
    expect(
      getCategoryXAxisLabelLayout({
        labelWidths: [40, 50, 45],
        axisLength: 300,
      }),
    ).toEqual({ interval: 0, offset: 0, rotate: 0, labelHeight: 22 });
  });

  it("rotates all labels when they do not fit horizontally", () => {
    // 5 labels in 210px => 42px slots, "Stage IIIA" style labels of 62px do not fit.
    const layout = getCategoryXAxisLabelLayout({
      labelWidths: [50, 55, 62, 62, 52],
      axisLength: 210,
    });
    expect(layout.rotate).toBe(45);
    expect(layout.interval).toBe(0);
    expect(layout.labelHeight).toBe(Math.ceil(Math.SQRT1_2 * (62 + 14)) + 8);
  });

  it("shows every n-th rotated label when there is not enough space", () => {
    const layout = getCategoryXAxisLabelLayout({
      labelWidths: Array(41).fill(100),
      axisLength: 410,
    });
    expect(layout.rotate).toBe(45);
    // 10px slots, rotated labels need 20px => every 2nd label (index 40 is labeled too)
    expect(layout.interval).toBe(1);
    expect(layout.offset).toBe(0);
    // With 40 labels every 2nd would miss the last one; every 3rd labels both ends (0, 3, ..., 39)
    const forty = getCategoryXAxisLabelLayout({
      labelWidths: Array(40).fill(100),
      axisLength: 400,
    });
    expect(forty.interval).toBe(2);
    expect(forty.offset).toBe(0);
  });

  it("uses perpendicular line-height clearance for 45-degree rotated labels", () => {
    // 25 labels in 400px => 16px slots (< 20px rotatedLabelStep) => every 2nd label
    const layout = getCategoryXAxisLabelLayout({
      labelWidths: Array(25).fill(50),
      axisLength: 400,
    });
    expect(layout.rotate).toBe(45);
    expect(layout.interval).toBe(1);
  });

  it("sizes rotated labelHeight from visible labels only when interval > 0", () => {
    // 41 labels in 410px => 10px slots => interval 1 (even indices shown, odd indices hidden).
    // Even labels are 30px, odd (hidden) labels are 120px.
    const labelWidths = Array.from({ length: 41 }, (_, i) =>
      i % 2 === 0 ? 30 : 120,
    );
    const layout = getCategoryXAxisLabelLayout({
      labelWidths,
      axisLength: 410,
    });
    expect(layout.rotate).toBe(45);
    expect(layout.interval).toBe(1);
    expect(layout.labelHeight).toBe(Math.ceil(Math.SQRT1_2 * (30 + 14)) + 8);
  });

  it("caps the height of long rotated labels", () => {
    const layout = getCategoryXAxisLabelLayout({
      labelWidths: [400, 400],
      axisLength: 100,
    });
    expect(layout.width).toBe(120);
    expect(layout.labelHeight).toBe(Math.ceil(Math.SQRT1_2 * (120 + 14)) + 8);
  });

  it("handles large label arrays without exceeding call stack", () => {
    const layout = getCategoryXAxisLabelLayout({
      labelWidths: Array(200000).fill(40),
      axisLength: 400,
    });
    expect(layout.rotate).toBe(45);
    expect(layout.interval).toBeGreaterThan(0);
  });

  it("keeps short labels horizontal and balances the leftover space at both ends", () => {
    // 31 day-of-month labels of 14px in 186px => 6px slots; 18px needed horizontally (< 20px rotated) => every 3rd
    const layout = getCategoryXAxisLabelLayout({
      labelWidths: Array(31).fill(14),
      axisLength: 186,
    });
    expect(layout.rotate).toBe(0);
    expect(layout.interval).toBe(2);
    // 30 % 3 = 0 => no leftover, starts at the first label and ends at the last
    expect(layout.offset).toBe(0);
    // Every 4th label would leave the first and last day unlabeled => every 5th labels 1, 6, ..., 31
    const five = getCategoryXAxisLabelLayout({
      labelWidths: Array(31).fill(14),
      axisLength: 140,
    });
    expect(five.interval).toBe(4);
    expect(five.offset).toBe(0);
    // 32 labels: no step up to 1.5x the minimum (4) divides 31 => keep every 4th, balanced: 31 % 4 = 3 => offset 1
    const balanced = getCategoryXAxisLabelLayout({
      labelWidths: Array(32).fill(14),
      axisLength: 144,
    });
    expect(balanced.interval).toBe(3);
    expect(balanced.offset).toBe(1);
  });

  it("handles empty input", () => {
    expect(
      getCategoryXAxisLabelLayout({ labelWidths: [], axisLength: 400 }),
    ).toEqual({ interval: 0, offset: 0, rotate: 0, labelHeight: 22 });
  });
});

describe("getCategoryXAxisNameGap", () => {
  it("uses the default gap for horizontal labels", () => {
    expect(getCategoryXAxisNameGap(undefined)).toBe(36);
    expect(
      getCategoryXAxisNameGap({
        interval: 0,
        offset: 0,
        rotate: 0,
        labelHeight: 22,
      }),
    ).toBe(36);
  });

  it("moves the axis name below rotated labels", () => {
    expect(
      getCategoryXAxisNameGap({
        interval: 0,
        offset: 0,
        rotate: 45,
        width: 120,
        labelHeight: 62,
      }),
    ).toBe(84);
  });
});

describe("getCategoryYAxisLabelLayout", () => {
  it("shows all labels when they fit", () => {
    expect(getCategoryYAxisLabelLayout(10, 200)).toEqual({
      interval: 0,
      offset: 0,
      fontSize: 12,
    });
  });

  it("uses a smaller font before hiding labels", () => {
    // 14 categories in 156px => 11.1px per row (fits 11px font, not 12px)
    expect(getCategoryYAxisLabelLayout(14, 156)).toEqual({
      interval: 0,
      offset: 0,
      fontSize: 11,
    });
  });

  it("shows every n-th label when there is not enough space", () => {
    // 30 categories * 11px = 330px in 160px => ceil(330/160) - 1 = 2
    // 29 % 3 = 2 => offset 1
    expect(getCategoryYAxisLabelLayout(30, 160)).toEqual({
      interval: 2,
      offset: 1,
      fontSize: 11,
    });
  });

  it("handles empty input", () => {
    expect(getCategoryYAxisLabelLayout(0, 160)).toEqual({
      interval: 0,
      offset: 0,
      fontSize: 12,
    });
    expect(getCategoryYAxisLabelLayout(10, 0)).toEqual({
      interval: 0,
      offset: 0,
      fontSize: 12,
    });
  });
});

describe("measureCategoryAxisLength", () => {
  it("measures full axis length across category bands", () => {
    // 4 categories on a 400px axis (boundaryGap: true): centers at 50, 150, 250, 350
    const mockChart = {
      isDisposed: () => false,
      convertToPixel: (_finder: any, idx: number) => 50 + idx * 100,
    } as unknown as echarts.ECharts;
    expect(measureCategoryAxisLength(mockChart, "x", 4)).toBe(400);
  });

  it("handles inverted vertical axis pixel coordinates", () => {
    const mockChart = {
      isDisposed: () => false,
      convertToPixel: (_finder: any, idx: number) => 300 - idx * 50,
    } as unknown as echarts.ECharts;
    expect(measureCategoryAxisLength(mockChart, "y", 5)).toBe(250);
  });

  it("returns undefined for fewer than two categories or disposed charts", () => {
    const mockChart = {
      isDisposed: () => false,
      convertToPixel: () => 100,
    } as unknown as echarts.ECharts;
    expect(measureCategoryAxisLength(mockChart, "x", 0)).toBeUndefined();
    expect(measureCategoryAxisLength(mockChart, "x", 1)).toBeUndefined();

    const disposedChart = {
      isDisposed: () => true,
      convertToPixel: () => 100,
    } as unknown as echarts.ECharts;
    expect(measureCategoryAxisLength(disposedChart, "x", 5)).toBeUndefined();
  });
});

describe("getContinuousAxisLabelValues", () => {
  const hour = 3600_000;
  const day = 24 * hour;
  const range = (n: number, f: (i: number) => number = (i) => i) =>
    Array.from({ length: n }, (_, i) => f(i));

  it("labels every point when there is enough space", () => {
    expect(
      getContinuousAxisLabelValues({
        values: [0, 1, 2, 3],
        labelWidths: Array(4).fill(20),
        spanPx: 300,
      }),
    ).toEqual([0, 1, 2, 3]);
  });

  it("uses hour-friendly steps and aligns to round hours", () => {
    // 24 hours over 230px => 10px per hour; 38px labels + 8px gap need 5 points => step 6
    const values = range(24, (i) => i * hour);
    const labels = getContinuousAxisLabelValues({
      values,
      labelWidths: Array(24).fill(38),
      spanPx: 230,
      isTime: true,
      alignToValue: true,
    });
    expect(labels).toEqual([0, 6, 12, 18].map((h) => h * hour));
  });

  it("aligns time of day labels to round hours even without data at that hour", () => {
    // 04:00 - 21:00 without 18:00 => labels at 06:00, 12:00, 18:00 instead of 04:00, 10:00, 16:00 or 17:00
    const hours = range(18, (i) => i + 4).filter((h) => h !== 18);
    const labels = getContinuousAxisLabelValues({
      values: hours.map((h) => h * hour),
      labelWidths: Array(hours.length).fill(38),
      spanPx: 170,
      isTime: true,
      alignToValue: true,
    });
    expect(labels.map((v) => v / hour)).toEqual([6, 12, 18]);
  });

  it("labels first and last value with round values in between (time of day, durations)", () => {
    // 04:00 - 21:00 on 170px => 10px per hour, 46px labels => step 6: 06:00, 12:00, 18:00
    const hours = range(18, (i) => i + 4);
    const opts = {
      values: hours.map((h) => h * hour),
      labelWidths: Array(18).fill(38),
      spanPx: 170,
      isTime: true,
      alignToValue: true,
    };
    // 06:00 is only 2 hours (20px) from 04:00 and 18:00 only 3 hours from 21:00 => both dropped
    expect(
      getContinuousAxisLabelValues({ ...opts, labelEnds: true }).map(
        (v) => v / hour,
      ),
    ).toEqual([4, 12, 21]);
    // Durations 1 - 293 minutes on 162px with 45px labels => 2h step: 1m, 2h, 4h53m (4h is too close to the end)
    const minute = 60_000;
    const minutes = [...range(60, (i) => i + 1), 120, 180, 240, 293];
    const durations = getContinuousAxisLabelValues({
      values: minutes.map((m) => m * minute),
      labelWidths: Array(minutes.length).fill(45),
      spanPx: 162,
      isTime: true,
      alignToValue: true,
      labelEnds: true,
    });
    expect(durations.map((v) => v / minute)).toEqual([1, 120, 293]);
    // Too narrow for two labels => only the first
    expect(
      getContinuousAxisLabelValues({ ...opts, spanPx: 30, labelEnds: true }),
    ).toEqual([4 * hour]);
  });

  it("uses 1-2-5 steps for numbers", () => {
    const values = range(24);
    expect(
      getContinuousAxisLabelValues({
        values,
        labelWidths: Array(24).fill(38),
        spanPx: 230,
        alignToValue: true,
      }),
    ).toEqual([0, 5, 10, 15, 20]);
    // Without alignment the first and last value are labeled and the rest spread in between
    expect(
      getContinuousAxisLabelValues({
        values,
        labelWidths: Array(24).fill(38),
        spanPx: 230,
      }),
    ).toEqual([0, 6, 12, 17, 23]);
  });

  it("labels the first and last date and spreads labels in between", () => {
    // 30px per point, 50px labels + 8px gap need 58px => 4 segments over 9 steps
    expect(
      getContinuousAxisLabelValues({
        values: range(10),
        labelWidths: Array(10).fill(50),
        spanPx: 270,
      }),
    ).toEqual([0, 2, 5, 7, 9]);
    expect(
      getContinuousAxisLabelValues({
        values: range(11),
        labelWidths: Array(11).fill(50),
        spanPx: 300,
      }),
    ).toEqual([0, 2, 4, 6, 8, 10]);
  });

  it("labels first, middle and last month on a narrow axis", () => {
    // 10 months (Dec - Sep) on 172px with 55px labels => 3 labels
    const values = range(10, (i) => Date.UTC(2024, 11 + i, 1));
    const labels = getContinuousAxisLabelValues({
      values,
      labelWidths: Array(10).fill(55),
      spanPx: 172,
      isTime: true,
    });
    expect(labels).toEqual([0, 5, 9].map((i) => values[i]));
    // On 134px a middle label does not fit => first and last
    const narrow = getContinuousAxisLabelValues({
      values,
      labelWidths: Array(10).fill(55),
      spanPx: 134,
      isTime: true,
    });
    expect(narrow).toEqual([values[0], values[9]]);
  });

  it("labels the closest weekday when a date position falls on a weekend", () => {
    const days = range(140).filter((d) => d % 7 < 5);
    const spanPx = 600;
    const labels = getContinuousAxisLabelValues({
      values: days.map((d) => d * day),
      labelWidths: Array(days.length).fill(60),
      spanPx,
      isTime: true,
    });
    const labeledDays = labels.map((v) => v / day);
    expect(labeledDays[0]).toBe(0);
    expect(labeledDays[labeledDays.length - 1]).toBe(137);
    expect(labeledDays.length).toBeGreaterThanOrEqual(7);
    for (const d of labeledDays) {
      expect(d % 7).toBeLessThan(5);
    }
    for (let i = 1; i < labeledDays.length; i++) {
      expect(
        (labeledDays[i] - labeledDays[i - 1]) * (spanPx / 137),
      ).toBeGreaterThanOrEqual(68);
    }
  });

  it("keeps even on-screen spacing when dates have gaps", () => {
    // Weekly data with weeks 3-5 missing
    const weeks = [0, 1, 2, 6, 7, 8, 9, 10, 11, 12];
    const labels = getContinuousAxisLabelValues({
      values: weeks.map((w) => w * 7 * day),
      labelWidths: Array(weeks.length).fill(60),
      spanPx: 240,
      isTime: true,
    });
    // 240px with 68px labels => 2 segments: first, middle (week 6) and last
    expect(labels.map((v) => v / (7 * day))).toEqual([0, 6, 12]);
  });

  it("prefers a date step that labels both ends over a rounder step", () => {
    // 41 weeks over 169px => 4.1px per week; 71px labels need 17 weeks. The nice step (26) gives 2 labels,
    // every 20th week labels the first, middle and last week.
    const values = range(41, (i) => i * 7 * day);
    const labels = getContinuousAxisLabelValues({
      values,
      labelWidths: Array(41).fill(63),
      spanPx: 169,
      isTime: true,
    });
    expect(labels.map((v) => v / (7 * day))).toEqual([0, 20, 40]);
  });

  it("spreads labels by axis position for uneven data (quarters followed by months)", () => {
    // Quarterly Jan 2023 - Jan 2025, then monthly Feb - May 2025 (13 points over 28 months)
    const months = [0, 3, 6, 9, 12, 15, 18, 21, 24, 25, 26, 27, 28];
    const values = months.map((m) => Date.UTC(2023, m, 1));
    const labels = getContinuousAxisLabelValues({
      values,
      labelWidths: Array(13).fill(55),
      spanPx: 375,
      isTime: true,
    });
    const labeledMonths = labels.map((v) => months[values.indexOf(v)]);
    expect(labeledMonths[0]).toBe(0);
    expect(labeledMonths[labeledMonths.length - 1]).toBe(28);
    // Spreading by index would bunch labels in the dense monthly tail and only fit 3
    expect(labeledMonths.length).toBeGreaterThanOrEqual(5);
  });

  it("spreads month labels by index for data without gaps", () => {
    const values = range(24, (i) => Date.UTC(2024, i, 1));
    const labels = getContinuousAxisLabelValues({
      values,
      labelWidths: Array(24).fill(60),
      spanPx: 460,
      isTime: true,
    });
    // 20px per month, 68px needed => 5 segments over 23 months
    expect(labels).toEqual([0, 5, 9, 14, 18, 23].map((i) => values[i]));
  });

  it("never places labels closer than their width", () => {
    const values = range(13, (i) => i * 10);
    const spanPx = 300;
    const labels = getContinuousAxisLabelValues({
      values,
      labelWidths: Array(values.length).fill(40),
      spanPx,
    });
    for (let i = 1; i < labels.length; i++) {
      expect(
        (labels[i] - labels[i - 1]) * (spanPx / 120),
      ).toBeGreaterThanOrEqual(48);
    }
  });

  it("handles degenerate input", () => {
    expect(
      getContinuousAxisLabelValues({
        values: [],
        labelWidths: [],
        spanPx: 100,
      }),
    ).toEqual([]);
    expect(
      getContinuousAxisLabelValues({
        values: [5],
        labelWidths: [10],
        spanPx: 100,
      }),
    ).toEqual([5]);
    expect(
      getContinuousAxisLabelValues({
        values: [5, 5],
        labelWidths: [10, 10],
        spanPx: 100,
      }),
    ).toEqual([5]);
  });

  it("handles bursty millisecond timestamps over a wide range without slow scanning", () => {
    // 1ms bursts spanning 1 year => huge step and maxShift; binary search keeps it instant.
    const year = 365 * day;
    const values = [0, 1, 2, 3, year];
    const labels = getContinuousAxisLabelValues({
      values,
      labelWidths: Array(values.length).fill(80),
      spanPx: 500,
      isTime: true,
    });
    expect(labels.length).toBeGreaterThan(0);
  });

  it("always returns at least one label on narrow aligned or heavily gapped axes", () => {
    // alignToValue: step 5 on [10, 20, 30] would put aligned offset at 4 > lastGrid (2).
    expect(
      getContinuousAxisLabelValues({
        values: [10, 20, 30],
        labelWidths: [60, 60, 60],
        spanPx: 50,
        alignToValue: true,
      }),
    ).toEqual([20]);

    // Heavily gapped data: a step of 150 (within 1.5x the minimum of 102) labels both ends.
    expect(
      getContinuousAxisLabelValues({
        values: [0, 1, 2, 150],
        labelWidths: [60, 60, 60, 60],
        spanPx: 100,
      }),
    ).toEqual([0, 150]);
    // Without an end-aligned step the balanced offset lands far from every point; still one label.
    expect(
      getContinuousAxisLabelValues({
        values: [0, 1, 2, 151],
        labelWidths: [60, 60, 60, 60],
        spanPx: 100,
      }).length,
    ).toBeGreaterThan(0);
  });

  it("handles non-finite step calculations safely", () => {
    expect(
      getContinuousAxisLabelValues({
        values: [0, 1e-300, 2e-300, 1e20],
        labelWidths: [50, 50, 50, 50],
        spanPx: 200,
        alignToValue: true,
      }),
    ).toEqual([0]);
  });
});

describe("getSortedContinuousValues", () => {
  it("deduplicates, filters null and invalid dates, and sorts ascending", () => {
    const rows = [
      { x: "2024-03-01T00:00:00Z" },
      { x: null },
      { x: "not-a-date" },
      { x: "2024-01-01T00:00:00Z" },
      { x: "2024-01-01T00:00:00Z" },
    ];
    expect(getSortedContinuousValues(rows, "x")).toEqual([
      "2024-01-01T00:00:00Z",
      "2024-03-01T00:00:00Z",
    ]);
  });
});

describe("chart font loading utilities", () => {
  let originalDoc: any;
  let originalWin: any;
  let originalGetComputedStyle: any;

  beforeEach(() => {
    originalDoc = (global as any).document;
    originalWin = (global as any).window;
    originalGetComputedStyle = (global as any).getComputedStyle;
    resetChartFontLoadCache();
  });

  afterEach(() => {
    (global as any).document = originalDoc;
    (global as any).window = originalWin;
    (global as any).getComputedStyle = originalGetComputedStyle;
    resetChartFontLoadCache();
  });

  it("formats font-family lists for document.fonts.load", () => {
    expect(formatFontFamilyForLoad("DMSans")).toBe('"DMSans"');
    expect(formatFontFamilyForLoad("Plus Jakarta Sans, sans-serif")).toBe(
      '"Plus Jakarta Sans", sans-serif',
    );
    expect(formatFontFamilyForLoad("Exo 2, system-ui, sans-serif")).toBe(
      '"Exo 2", system-ui, sans-serif',
    );
    expect(
      formatFontFamilyForLoad("'Inter', \"Helvetica Neue\", sans-serif"),
    ).toBe("'Inter', \"Helvetica Neue\", sans-serif");
    expect(formatFontFamilyForLoad('"Font, Inc", serif')).toBe(
      '"Font, Inc", serif',
    );
    expect(formatFontFamilyForLoad("sans-serif")).toBeNull();
    expect(
      formatFontFamilyForLoad("ui-sans-serif, system-ui, sans-serif"),
    ).toBeNull();
    expect(formatFontFamilyForLoad("   ")).toBeNull();
  });

  it("builds font load descriptors for custom --shaper-font and --shaper-display-font", () => {
    const scopeEl = { closest: () => scopeEl };
    (global as any).window = {};
    (global as any).document = {
      documentElement: scopeEl,
      querySelector: () => scopeEl,
    };
    (global as any).getComputedStyle = () => ({
      getPropertyValue: (prop: string) => {
        if (prop === "--shaper-font") return "'Inter', sans-serif";
        if (prop === "--shaper-display-font")
          return "Plus Jakarta Sans, sans-serif";
        return "";
      },
    });

    expect(getChartFontDescriptors()).toEqual([
      "400 12px 'Inter', sans-serif",
      "500 12px 'Inter', sans-serif",
      '600 15px "Plus Jakarta Sans", sans-serif',
    ]);
  });

  it("reports fonts ready immediately when document.fonts is unavailable", () => {
    (global as any).window = {};
    (global as any).document = {
      documentElement: {},
      querySelector: () => null,
    };
    expect(areChartFontsReady()).toBe(true);
  });

  it("waits for document.fonts.ready and loads all weights for custom fonts, deduplicating concurrent calls", async () => {
    const loadCalls: Array<[string, string | undefined]> = [];
    const resolvers: Array<() => void> = [];
    const scopeEl = { closest: () => scopeEl, querySelectorAll: () => [] };

    (global as any).window = {};
    (global as any).document = {
      documentElement: scopeEl,
      querySelector: () => scopeEl,
      getElementById: () => null,
      fonts: {
        ready: Promise.resolve(),
        load: (desc: string, text?: string) => {
          loadCalls.push([desc, text]);
          return new Promise<any[]>((resolve) => {
            resolvers.push(() => resolve([]));
          });
        },
      },
    };
    (global as any).getComputedStyle = () => ({
      getPropertyValue: (prop: string) => {
        if (prop === "--shaper-font") return "'BrandSans', sans-serif";
        if (prop === "--shaper-display-font")
          return "'BrandDisplay', sans-serif";
        return "";
      },
    });

    expect(areChartFontsReady()).toBe(false);

    const p1 = waitForChartFonts(undefined, 500);
    const p2 = waitForChartFonts(undefined, 500);
    // Allow fonts.ready microtask to settle
    await Promise.resolve();
    await Promise.resolve();

    expect(loadCalls).toEqual([
      ["400 12px 'BrandSans', sans-serif", " 0a"],
      ["500 12px 'BrandSans', sans-serif", " 0a"],
      ["600 15px 'BrandDisplay', sans-serif", " 0a"],
    ]);

    resolvers.forEach((r) => {
      r();
    });
    await Promise.all([p1, p2]);

    expect(areChartFontsReady()).toBe(true);
  });

  it("waits for pending #shaper-custom-css before reading overridden --shaper-font", async () => {
    let customCssLoaded = false;
    let loadListener: (() => void) | null = null;
    const loadCalls: string[] = [];

    const linkEl = {
      tagName: "LINK",
      get sheet() {
        return customCssLoaded ? {} : null;
      },
      addEventListener: (event: string, fn: () => void) => {
        if (event === "load") loadListener = fn;
      },
      removeEventListener: () => {},
    };

    const scopeEl = { closest: () => scopeEl, querySelectorAll: () => [] };
    (global as any).window = {};
    (global as any).document = {
      documentElement: scopeEl,
      querySelector: () => scopeEl,
      getElementById: (id: string) =>
        id === "shaper-custom-css" ? linkEl : null,
      fonts: {
        ready: Promise.resolve(),
        load: (desc: string) => {
          loadCalls.push(desc);
          return Promise.resolve([]);
        },
      },
    };
    (global as any).getComputedStyle = () => ({
      getPropertyValue: (prop: string) => {
        if (prop === "--shaper-font")
          return customCssLoaded ? "'CustomFromCss', sans-serif" : "DMSans";
        if (prop === "--shaper-display-font")
          return customCssLoaded
            ? "'CustomFromCss', sans-serif"
            : "SourceSansPro";
        return "";
      },
    });

    expect(areChartFontsReady()).toBe(false);

    const waitPromise = waitForChartFonts(undefined, 500);
    await Promise.resolve();
    // Should not have read or loaded fonts before custom.css finished
    expect(loadCalls).toEqual([]);

    customCssLoaded = true;
    loadListener!();
    await waitPromise;

    expect(loadCalls).toEqual([
      "400 12px 'CustomFromCss', sans-serif",
      "500 12px 'CustomFromCss', sans-serif",
      "600 15px 'CustomFromCss', sans-serif",
    ]);
    expect(areChartFontsReady()).toBe(true);
  });

  it("waits for pending @import in scoped dashboard CSS and re-checks when style changes", async () => {
    let importLoaded = false;
    let resolveFontsReady!: () => void;
    const fontsReadyPromise = new Promise<void>((resolve) => {
      resolveFontsReady = resolve;
    });
    const loadCalls: string[] = [];

    const styleEl: any = {
      textContent: "@import url('https://example.com/theme.css');",
      sheet: {
        get cssRules() {
          return [{ type: 3, styleSheet: importLoaded ? {} : null }];
        },
      },
    };
    const scopeEl = {
      closest: () => scopeEl,
      querySelectorAll: (sel: string) => (sel === "style" ? [styleEl] : []),
    };

    (global as any).window = {};
    (global as any).document = {
      documentElement: scopeEl,
      querySelector: () => scopeEl,
      getElementById: () => null,
      fonts: {
        ready: fontsReadyPromise,
        load: (desc: string) => {
          loadCalls.push(desc);
          return Promise.resolve([]);
        },
      },
    };
    (global as any).getComputedStyle = () => ({
      getPropertyValue: (prop: string) => {
        if (prop === "--shaper-font")
          return importLoaded ? "'ImportedFont', sans-serif" : "DMSans";
        return "";
      },
    });

    expect(areChartFontsReady(scopeEl as any)).toBe(false);

    const waitPromise = waitForChartFonts(scopeEl as any, 500);
    await Promise.resolve();
    expect(loadCalls).toEqual([]);

    importLoaded = true;
    resolveFontsReady();
    await waitPromise;

    expect(loadCalls).toEqual([
      "400 12px 'ImportedFont', sans-serif",
      "500 12px 'ImportedFont', sans-serif",
    ]);
    expect(areChartFontsReady(scopeEl as any)).toBe(true);

    // Updating dashboard ::CSS to a new font marks it as not ready until loaded
    styleEl.textContent = "@import url('https://example.com/theme2.css');";
    importLoaded = false;
    expect(areChartFontsReady(scopeEl as any)).toBe(false);
  });

  it("handles font load errors and timeouts without blocking", async () => {
    const scopeEl = { closest: () => scopeEl, querySelectorAll: () => [] };
    (global as any).window = {};
    (global as any).document = {
      documentElement: scopeEl,
      querySelector: () => scopeEl,
      getElementById: () => null,
      fonts: {
        ready: Promise.resolve(),
        load: (desc: string) => {
          if (desc.startsWith("400")) {
            return Promise.reject(new Error("404"));
          }
          // Simulate hanging download for weight 500
          return new Promise(() => {});
        },
      },
    };
    (global as any).getComputedStyle = () => ({
      getPropertyValue: (prop: string) => {
        if (prop === "--shaper-font") return "'BrokenFont', sans-serif";
        return "";
      },
    });

    await waitForChartFonts(undefined, 20);
    expect(areChartFontsReady()).toBe(true);
  });
});

describe("downloadChartAsImage", () => {
  const originalDocument = global.document;
  const originalWindow = global.window;
  const originalGetComputedStyle = global.getComputedStyle;
  const originalImage = global.Image;

  beforeEach(() => {
    resetChartFontLoadCache();
  });

  afterEach(() => {
    vi.mocked(echartsCore.init).mockReset();
    global.document = originalDocument;
    global.window = originalWindow;
    global.getComputedStyle = originalGetComputedStyle;
    global.Image = originalImage;
  });

  const setupMockDom = (cssVars: Record<string, string> = {}) => {
    const clickedLinks: { download: string; href: string }[] = [];
    const appendedNodes: any[] = [];
    const removedNodes: any[] = [];

    const mockBody = {
      appendChild: (node: any) => {
        appendedNodes.push(node);
        return node;
      },
      removeChild: (node: any) => {
        removedNodes.push(node);
        return node;
      },
    };

    const chartDom = {
      getBoundingClientRect: () => ({ width: 320, height: 240 }),
      closest: () => null,
    };

    (global as any).window = {};
    (global as any).document = {
      body: mockBody,
      documentElement: {},
      getElementById: () => null,
      createElement: (tag: string) => {
        if (tag === "a") {
          const anchor = {
            download: "",
            href: "",
            click() {
              clickedLinks.push({ download: this.download, href: this.href });
            },
          };
          return anchor;
        }
        return { style: {} };
      },
    };
    (global as any).getComputedStyle = () => ({
      getPropertyValue: (prop: string) => cssVars[prop] ?? "",
    });

    const mockLiveChart = {
      getDom: () => chartDom,
      getOption: () => ({ series: [{ type: "bar", data: [1, 2] }] }),
    } as unknown as echartsCore.ECharts;

    return {
      chartDom,
      mockLiveChart,
      clickedLinks,
      appendedNodes,
      removedNodes,
    };
  };

  it("exports at fixed exportConfig size regardless of live DOM dimensions", async () => {
    const { mockLiveChart, clickedLinks, appendedNodes, removedNodes } =
      setupMockDom({
        "--shaper-background-color-secondary": "#ffffff",
      });

    const initCalls: any[] = [];
    const setOptionCalls: any[] = [];
    const disposeSpy = vi.fn();

    vi.mocked(echartsCore.init).mockImplementation(
      (_el: any, _theme: any, opts: any) => {
        initCalls.push(opts);
        return {
          setOption: (opt: any, settings: any) =>
            setOptionCalls.push({ opt, settings }),
          getDataURL: () => "data:image/png;base64,abc",
          dispose: disposeSpy,
        } as unknown as echartsCore.ECharts;
      },
    );

    const buildOption = vi.fn((width: number, height: number) => ({
      title: { text: "Sales", textStyle: { width: width - 42 } },
      series: [{ type: "pie", radius: Math.min(width, height) * 0.4 }],
    }));

    const exportConfig: ChartExportConfig = {
      ...CHART_EXPORT_SIZES.compact,
      buildOption,
    };

    await downloadChartAsImage(
      mockLiveChart,
      false,
      "0-0",
      "Sales Chart",
      exportConfig,
    );

    expect(initCalls).toEqual([
      {
        renderer: "canvas",
        width: CHART_EXPORT_SIZES.compact.width,
        height: CHART_EXPORT_SIZES.compact.height,
        devicePixelRatio: 2,
      },
    ]);
    expect(buildOption).toHaveBeenCalledTimes(1);
    expect(buildOption).toHaveBeenCalledWith(560, 400, undefined);
    expect(setOptionCalls).toHaveLength(1);
    expect(setOptionCalls[0].opt.animation).toBe(false);
    expect(setOptionCalls[0].settings).toEqual({ notMerge: true });
    expect(clickedLinks).toHaveLength(1);
    expect(clickedLinks[0].download).toMatch(
      /^sales_chart-\d{4}-\d{2}-\d{2}\.png$/,
    );
    expect(clickedLinks[0].href).toBe("data:image/png;base64,abc");
    expect(disposeSpy).toHaveBeenCalledTimes(1);
    expect(appendedNodes.length).toBe(removedNodes.length);
  });

  it("refines layout using measureAxis with shrink-only convergence", async () => {
    const { mockLiveChart } = setupMockDom();
    const measuredLengths = [520, 490, 495];
    let measureIndex = 0;

    vi.mocked(echartsCore.init).mockImplementation(
      () =>
        ({
          setOption: vi.fn(),
          getDataURL: () => "data:image/png;base64,xyz",
          dispose: vi.fn(),
        }) as unknown as echartsCore.ECharts,
    );

    const buildOption = vi.fn(
      (_w: number, _h: number, axisLength?: number) => ({
        grid: { top: 60, bottom: 24 },
        xAxis: {
          axisLabel: { interval: axisLength && axisLength < 500 ? 1 : 0 },
        },
      }),
    );

    const measureAxis = vi.fn(() => measuredLengths[measureIndex++]);

    await downloadChartAsImage(mockLiveChart, false, "0-0", "Revenue", {
      ...CHART_EXPORT_SIZES.standard,
      buildOption,
      measureAxis,
    });

    // Pass 0: undefined -> measures 520
    // Pass 1: 520 -> measures 490 (shrunk by 30 >= 2, continue)
    // Pass 2: 490 -> measures 495 (grew, stop)
    expect(buildOption.mock.calls).toEqual([
      [640, 400, undefined],
      [640, 400, 520],
      [640, 400, 490],
    ]);
    expect(measureAxis).toHaveBeenCalledTimes(3);
  });

  it("expands height and adjusts grid/legend only when watermark URL is configured", async () => {
    const { mockLiveChart } = setupMockDom({
      "--shaper-watermark-url": "url('https://example.com/logo.png')",
    });

    class MockImage {
      naturalWidth = 100;
      naturalHeight = 25;
      onload: (() => void) | null = null;
      onerror: (() => void) | null = null;
      set src(_val: string) {
        queueMicrotask(() => this.onload?.());
      }
    }
    (global as any).Image = MockImage;

    const initCalls: any[] = [];
    const setOptionCalls: any[] = [];
    vi.mocked(echartsCore.init).mockImplementation(
      (_el: any, _theme: any, opts: any) => {
        initCalls.push(opts);
        return {
          setOption: (opt: any) => setOptionCalls.push(opt),
          getDataURL: () => "data:image/png;base64,wm",
          dispose: vi.fn(),
        } as unknown as echartsCore.ECharts;
      },
    );

    await downloadChartAsImage(mockLiveChart, false, "0-0", undefined, {
      ...CHART_EXPORT_SIZES.standard,
      buildOption: () => ({
        grid: { top: 80, bottom: 24 },
        legend: { top: 40 },
        graphic: { type: "text", style: { text: "Y" } },
      }),
    });

    // 400 + watermarkGap*2 (20) + watermarkHeight (17) + watermarkPadding (5) = 442
    expect(initCalls[0].height).toBe(442);
    expect(setOptionCalls[0].grid).toEqual({ top: 90, bottom: 56 });
    expect(setOptionCalls[0].legend).toEqual({ top: 50 });
    expect(setOptionCalls[0].graphic).toHaveLength(2);
    expect(setOptionCalls[0].graphic[1]).toMatchObject({
      type: "image",
      right: 5,
      bottom: 5,
      style: {
        image: "https://example.com/logo.png",
        height: 17,
        width: 68,
      },
    });
  });

  it("falls back to live DOM size and chart options when exportConfig is omitted", async () => {
    const { mockLiveChart } = setupMockDom();
    const initCalls: any[] = [];
    const setOptionCalls: any[] = [];

    vi.mocked(echartsCore.init).mockImplementation(
      (_el: any, _theme: any, opts: any) => {
        initCalls.push(opts);
        return {
          setOption: (opt: any) => setOptionCalls.push(opt),
          getDataURL: () => "data:image/png;base64,fallback",
          dispose: vi.fn(),
        } as unknown as echartsCore.ECharts;
      },
    );

    await downloadChartAsImage(mockLiveChart, false, "0-0");

    expect(initCalls[0]).toMatchObject({ width: 320, height: 240 });
    expect(setOptionCalls[0]).toMatchObject({
      animation: false,
      series: [{ type: "bar", data: [1, 2] }],
    });
  });
});

describe("hover index sync helpers", () => {
  describe("areCompatibleHoverIndexTypes", () => {
    it("matches exact types", () => {
      expect(areCompatibleHoverIndexTypes("string", "string")).toBe(true);
      expect(areCompatibleHoverIndexTypes("number", "number")).toBe(true);
      expect(areCompatibleHoverIndexTypes("percent", "percent")).toBe(true);
      expect(areCompatibleHoverIndexTypes("time", "time")).toBe(true);
      expect(areCompatibleHoverIndexTypes("duration", "duration")).toBe(true);
      expect(areCompatibleHoverIndexTypes("date", "date")).toBe(true);
      expect(areCompatibleHoverIndexTypes("timestamp", "timestamp")).toBe(true);
    });

    it("matches all pairs of compatible calendar time types", () => {
      const timeTypes = ["year", "month", "date", "hour", "timestamp"] as const;
      for (const a of timeTypes) {
        for (const b of timeTypes) {
          expect(areCompatibleHoverIndexTypes(a, b)).toBe(true);
        }
      }
    });

    it("rejects incompatible types and null", () => {
      expect(areCompatibleHoverIndexTypes(null, "date")).toBe(false);
      expect(areCompatibleHoverIndexTypes("time", "date")).toBe(false);
      expect(areCompatibleHoverIndexTypes("time", "hour")).toBe(false);
      expect(areCompatibleHoverIndexTypes("time", "timestamp")).toBe(false);
      expect(areCompatibleHoverIndexTypes("time", "duration")).toBe(false);
      expect(areCompatibleHoverIndexTypes("duration", "date")).toBe(false);
      expect(areCompatibleHoverIndexTypes("duration", "timestamp")).toBe(false);
      expect(areCompatibleHoverIndexTypes("number", "percent")).toBe(false);
      expect(areCompatibleHoverIndexTypes("string", "date")).toBe(false);
      expect(areCompatibleHoverIndexTypes("number", "timestamp")).toBe(false);
    });
  });

  describe("truncateTimeToType", () => {
    const ts = Date.UTC(2026, 2, 15, 14, 35, 42, 123); // 2026-03-15T14:35:42.123Z

    it("truncates to UTC calendar boundaries", () => {
      expect(truncateTimeToType(ts, "year")).toBe(Date.UTC(2026, 0, 1));
      expect(truncateTimeToType(ts, "month")).toBe(Date.UTC(2026, 2, 1));
      expect(truncateTimeToType(ts, "date")).toBe(Date.UTC(2026, 2, 15));
      expect(truncateTimeToType(ts, "hour")).toBe(Date.UTC(2026, 2, 15, 14));
      expect(truncateTimeToType(ts, "timestamp")).toBe(ts);
    });

    it("preserves years below 100 without adding 1900", () => {
      const earlyDate = new Date(0);
      earlyDate.setUTCFullYear(50, 5, 10);
      earlyDate.setUTCHours(12, 30, 0, 0);
      const expected = new Date(0);
      expected.setUTCFullYear(50, 0, 1);
      expect(truncateTimeToType(earlyDate.getTime(), "year")).toBe(
        expected.getTime(),
      );
    });

    it("handles pre-1970 timestamps, leap days, and month boundaries", () => {
      const pre1970 = Date.UTC(1969, 11, 31, 23, 59, 59, 999);
      expect(truncateTimeToType(pre1970, "date")).toBe(Date.UTC(1969, 11, 31));
      expect(truncateTimeToType(pre1970, "month")).toBe(Date.UTC(1969, 11, 1));
      expect(truncateTimeToType(pre1970, "year")).toBe(Date.UTC(1969, 0, 1));

      const leapDay = Date.UTC(2024, 1, 29, 15, 30, 0);
      expect(truncateTimeToType(leapDay, "date")).toBe(Date.UTC(2024, 1, 29));
      expect(truncateTimeToType(leapDay, "month")).toBe(Date.UTC(2024, 1, 1));

      const monthEnd = Date.UTC(2026, 0, 31, 23, 59, 59);
      expect(truncateTimeToType(monthEnd, "month")).toBe(Date.UTC(2026, 0, 1));
    });

    it("returns value unchanged for non-time types or NaN", () => {
      expect(truncateTimeToType(3600000, "time")).toBe(3600000);
      expect(truncateTimeToType(5000, "duration")).toBe(5000);
      expect(Number.isNaN(truncateTimeToType(Number.NaN, "date"))).toBe(true);
    });
  });

  describe("getSyncedHoverIndex", () => {
    const hourTs = Date.UTC(2026, 0, 15, 14, 0, 0);
    const dateTs = Date.UTC(2026, 0, 15, 0, 0, 0);
    const monthTs = Date.UTC(2026, 0, 1, 0, 0, 0);

    it("returns null for self-hover, null inputs, or incompatible types", () => {
      expect(
        getSyncedHoverIndex({
          hoveredIndex: dateTs,
          hoveredIndexType: "date",
          hoveredChartId: "chart-1",
          chartId: "chart-1",
          indexType: "date",
        }),
      ).toBeNull();

      expect(
        getSyncedHoverIndex({
          hoveredIndex: null,
          hoveredIndexType: "date",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "date",
        }),
      ).toBeNull();

      expect(
        getSyncedHoverIndex({
          hoveredIndex: dateTs,
          hoveredIndexType: "date",
          hoveredChartId: null,
          chartId: "chart-2",
          indexType: "date",
        }),
      ).toBeNull();

      expect(
        getSyncedHoverIndex({
          hoveredIndex: 3600000,
          hoveredIndexType: "time",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "date",
        }),
      ).toBeNull();
    });

    it("syncs compatible time types without truncating on continuous axes", () => {
      expect(
        getSyncedHoverIndex({
          hoveredIndex: hourTs,
          hoveredIndexType: "hour",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "date",
        }),
      ).toBe(hourTs);

      expect(
        getSyncedHoverIndex({
          hoveredIndex: dateTs,
          hoveredIndexType: "date",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "timestamp",
        }),
      ).toBe(dateTs);

      expect(
        getSyncedHoverIndex({
          hoveredIndex: "2026-01-15T14:00:00Z",
          hoveredIndexType: "timestamp",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "date",
        }),
      ).toBe(hourTs);
    });

    it("truncates compatible time types to target granularity when truncateTime is true", () => {
      expect(
        getSyncedHoverIndex({
          hoveredIndex: hourTs,
          hoveredIndexType: "hour",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "date",
          truncateTime: true,
        }),
      ).toBe(dateTs);

      expect(
        getSyncedHoverIndex({
          hoveredIndex: dateTs,
          hoveredIndexType: "date",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "month",
          truncateTime: true,
        }),
      ).toBe(monthTs);

      expect(
        getSyncedHoverIndex({
          hoveredIndex: dateTs,
          hoveredIndexType: "date",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "year",
          truncateTime: true,
        }),
      ).toBe(Date.UTC(2026, 0, 1));
    });

    it("preserves exact values for non-time types including 0 and empty string", () => {
      expect(
        getSyncedHoverIndex({
          hoveredIndex: 0,
          hoveredIndexType: "number",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "number",
        }),
      ).toBe(0);

      expect(
        getSyncedHoverIndex({
          hoveredIndex: "",
          hoveredIndexType: "string",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "string",
        }),
      ).toBe("");

      expect(
        getSyncedHoverIndex({
          hoveredIndex: 3600000,
          hoveredIndexType: "time",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "time",
          truncateTime: true,
        }),
      ).toBe(3600000);
    });

    it("preserves epoch 0 for time types and returns null for invalid or out-of-range dates", () => {
      expect(
        getSyncedHoverIndex({
          hoveredIndex: 0,
          hoveredIndexType: "timestamp",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "date",
        }),
      ).toBe(0);

      expect(
        getSyncedHoverIndex({
          hoveredIndex: "not-a-date",
          hoveredIndexType: "timestamp",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "date",
        }),
      ).toBeNull();

      expect(
        getSyncedHoverIndex({
          hoveredIndex: Number.POSITIVE_INFINITY,
          hoveredIndexType: "timestamp",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "date",
        }),
      ).toBeNull();

      expect(
        getSyncedHoverIndex({
          hoveredIndex: 1e20,
          hoveredIndexType: "timestamp",
          hoveredChartId: "chart-1",
          chartId: "chart-2",
          indexType: "date",
          truncateTime: true,
        }),
      ).toBeNull();
    });
  });

  describe("getSinglePointHoverValue", () => {
    const dateTs = Date.UTC(2026, 0, 15, 0, 0, 0);
    const hourTs = Date.UTC(2026, 0, 15, 14, 0, 0);
    const timestampInHourTs = Date.UTC(2026, 0, 15, 14, 42, 10);
    const nextDayTs = Date.UTC(2026, 0, 16, 14, 0, 0);
    const monthTs = Date.UTC(2026, 0, 1, 0, 0, 0);

    it("matches exact values", () => {
      expect(getSinglePointHoverValue(dateTs, dateTs, "timestamp")).toBe(
        dateTs,
      );
      expect(getSinglePointHoverValue("A", "A", "string")).toBe("A");
      expect(getSinglePointHoverValue("A", "B", "string")).toBeNull();
    });

    it("matches finer hovered timestamps falling within the single point's time bucket", () => {
      expect(getSinglePointHoverValue(hourTs, timestampInHourTs, "hour")).toBe(
        hourTs,
      );
      expect(getSinglePointHoverValue(dateTs, hourTs, "date")).toBe(dateTs);
      expect(getSinglePointHoverValue(monthTs, dateTs, "month")).toBe(monthTs);
      expect(getSinglePointHoverValue(monthTs, dateTs, "year")).toBe(monthTs);
      expect(
        getSinglePointHoverValue("2026-01-15T00:00:00Z", hourTs, "date"),
      ).toBe("2026-01-15T00:00:00Z");
    });

    it("does not match timestamps outside the single point's time bucket or invalid dates", () => {
      expect(getSinglePointHoverValue(dateTs, nextDayTs, "date")).toBeNull();
      expect(getSinglePointHoverValue(dateTs, monthTs, "date")).toBeNull();
      expect(getSinglePointHoverValue(dateTs, hourTs, "timestamp")).toBeNull();
      expect(getSinglePointHoverValue(dateTs, "not-a-date", "date")).toBeNull();
      expect(
        getSinglePointHoverValue(dateTs, Number.POSITIVE_INFINITY, "date"),
      ).toBeNull();
    });
  });
});
