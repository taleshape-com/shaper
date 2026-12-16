// SPDX-License-Identifier: MPL-2.0

import type { ECharts } from "echarts/core";
import * as echarts from "echarts/core";

// Helper function to get computed CSS value
export const getComputedCssValue = (
  cssVar: string,
  target?: Element | string | null,
): string => {
  if (typeof document === "undefined") return `var(${cssVar})`;

  let el: Element | null = null;
  if (typeof target === "string") {
    try {
      const safeId = typeof CSS !== "undefined" && CSS.escape ? CSS.escape(target) : target;
      el = document.querySelector(`[data-chart-id="${safeId}"]`);
    } catch {
      el = null;
    }
    if (!el) {
      try {
        el = document.querySelector(target);
      } catch {
        // target is not a valid CSS selector (e.g. chartId like "3-1")
        el = null;
      }
    }
    if (!el) {
      try {
        el = document.getElementById(target);
      } catch {
        el = null;
      }
    }
  } else if (target) {
    el = target;
  }

  // Find the closest dashboard container, or fallback to the first .shaper-scope (preferring non-html dashboard div), or documentElement
  const scopedEl =
    el?.closest?.(".shaper-scope") ??
    el ??
    document.querySelector(".shaper-scope:not(html)") ??
    document.querySelector(".shaper-scope") ??
    document.documentElement;

  const getStyle =
    typeof window !== "undefined" && window.getComputedStyle
      ? window.getComputedStyle
      : typeof getComputedStyle === "function"
        ? getComputedStyle
        : null;

  if (!scopedEl || !getStyle) return `var(${cssVar})`;

  const computedValue = getStyle(scopedEl).getPropertyValue(cssVar).trim();
  if (computedValue) return computedValue;

  // Fallback to documentElement if scoped element did not define it and did not inherit
  if (scopedEl !== document.documentElement) {
    const rootValue = getStyle(document.documentElement).getPropertyValue(cssVar).trim();
    if (rootValue) return rootValue;
  }

  return `var(${cssVar})`;
};

export const getChartFont = (target?: Element | string | null): string => {
  if (typeof window === "undefined") return "sans-serif";
  const font = getComputedCssValue("--shaper-font", target);
  return font && !font.startsWith("var(--") ? font : "sans-serif";
};

export const getDisplayFont = (target?: Element | string | null): string => {
  if (typeof window === "undefined") return "sans-serif";
  const font = getComputedCssValue("--shaper-display-font", target);
  return font && !font.startsWith("var(--") ? font : "sans-serif";
};

// Function to get theme-appropriate colors
export const getThemeColors = (isDark: boolean, target?: Element | string | null) => {
  if (isDark) {
    return {
      primaryColor: getComputedCssValue("--shaper-dark-mode-primary-color-alternate", target),
      backgroundColor: getComputedCssValue("--shaper-dark-mode-background-color", target),
      backgroundColorSecondary: getComputedCssValue("--shaper-dark-mode-background-color-secondary", target),
      backgroundColorInverted: getComputedCssValue("--shaper-dark-mode-background-color-invert", target),
      backgroundColorAlternate: getComputedCssValue("--shaper-dark-mode-background-color-alternate", target),
      borderColor: getComputedCssValue("--shaper-dark-mode-border-color", target),
      textColor: getComputedCssValue("--shaper-dark-mode-text-color", target),
      textColorSecondary: getComputedCssValue("--shaper-dark-mode-text-color-secondary", target),
      textColorInverted: getComputedCssValue("--shaper-dark-mode-text-color-invert", target),
      referenceLineColor: getComputedCssValue("--shaper-reference-line-color", target),
    };
  } else {
    return {
      primaryColor: getComputedCssValue("--shaper-primary-color-alternate", target),
      backgroundColor: getComputedCssValue("--shaper-background-color", target),
      backgroundColorSecondary: getComputedCssValue("--shaper-background-color-secondary", target),
      backgroundColorInverted: getComputedCssValue("--shaper-background-color-invert", target),
      backgroundColorAlternate: getComputedCssValue("--shaper-background-color-alternate", target),
      borderColor: getComputedCssValue("--shaper-border-color", target),
      textColor: getComputedCssValue("--shaper-text-color", target),
      textColorSecondary: getComputedCssValue("--shaper-text-color-secondary", target),
      textColorInverted: getComputedCssValue("--shaper-text-color-invert", target),
      referenceLineColor: getComputedCssValue("--shaper-reference-line-color", target),
    };
  }
};

// Function to download chart as image
export const downloadChartAsImage = async (
  chartInstance: ECharts,
  isDarkMode: boolean,
  chartId: string,
  label?: string,
): Promise<void> => {
  // Get the current chart's dimensions and options
  const chartDom = chartInstance.getDom();
  const { width, height } = chartDom.getBoundingClientRect();
  const chartOptions = chartInstance.getOption() as any;
  chartOptions.animation = false;

  // Check for watermark URL in CSS variables
  const watermarkUrlRaw = getComputedCssValue("--shaper-watermark-url", chartDom);
  let watermarkUrl = "";
  if (
    watermarkUrlRaw &&
    watermarkUrlRaw !== "none" &&
    watermarkUrlRaw !== "var(--shaper-watermark-url)"
  ) {
    const match = watermarkUrlRaw.match(/url\(['"]?(.*?)['"]?\)/);
    watermarkUrl = match ? match[1] : watermarkUrlRaw;
  }

  const watermarkGap = 10;
  const watermarkHeight = 17;
  const watermarkPadding = 5;
  const newHeight = height + watermarkGap * 2 + watermarkHeight + watermarkPadding;

  if (watermarkUrl) {
    // Adjust grid to keep it at the same position from top
    if (chartOptions.grid) {
      const grids = Array.isArray(chartOptions.grid)
        ? chartOptions.grid
        : [chartOptions.grid];
      const spaceBottom = watermarkGap + watermarkHeight + watermarkPadding;
      grids.forEach((grid: any) => {
        if (grid.bottom !== undefined) {
          if (typeof grid.bottom === "number") {
            grid.bottom += spaceBottom;
          } else if (
            typeof grid.bottom === "string" &&
            grid.bottom.endsWith("px")
          ) {
            grid.bottom = `${parseFloat(grid.bottom) + spaceBottom}px`;
          }
        } else {
          grid.bottom = spaceBottom;
        }
        if (grid.top !== undefined) {
          if (typeof grid.top === "number") {
            grid.top += watermarkGap;
          } else if (
            typeof grid.top === "string" &&
            grid.top.endsWith("px")
          ) {
            grid.top = `${parseFloat(grid.top) + watermarkGap}px`;
          }
        } else {
          grid.top = watermarkGap;
        }
      });
    }
    if (chartOptions.legend) {
      const legends = Array.isArray(chartOptions.legend)
        ? chartOptions.legend
        : [chartOptions.legend];
      legends.forEach((legend: any) => {
        if (legend.top !== undefined) {
          if (typeof legend.top === "number") {
            legend.top += watermarkGap;
          } else if (
            typeof legend.top === "string" &&
            legend.top.endsWith("px")
          ) {
            legend.top = `${parseFloat(legend.top) + watermarkGap}px`;
          }
        } else {
          legend.top = watermarkGap;
        }
      });
    }

    // Pre-load image to ensure it's rendered in getDataURL and to get its dimensions
    let imgWidth = 0;
    await new Promise((resolve) => {
      const img = new Image();
      img.onload = () => {
        const aspectRatio = img.naturalWidth / img.naturalHeight;
        imgWidth = watermarkHeight * aspectRatio;
        resolve(null);
      };
      img.onerror = () => resolve(null);
      img.src = watermarkUrl;
      setTimeout(() => resolve(null), 2000); // Timeout after 2 seconds
    });

    // Add watermark graphic
    const watermarkGraphic = {
      type: "image",
      right: watermarkPadding,
      bottom: watermarkPadding,
      style: {
        image: watermarkUrl,
        height: watermarkHeight,
        width: imgWidth || undefined,
      },
      z: 1000,
    };

    if (!chartOptions.graphic) {
      chartOptions.graphic = [watermarkGraphic];
    } else if (Array.isArray(chartOptions.graphic)) {
      if (chartOptions.graphic.length === 1 && Array.isArray(chartOptions.graphic[0].elements)) {
        chartOptions.graphic[0].elements.push(watermarkGraphic);
      } else {
        chartOptions.graphic = [...chartOptions.graphic, watermarkGraphic];
      }
    } else {
      chartOptions.graphic = [chartOptions.graphic, watermarkGraphic];
    }
  }

  // Create a temporary container for the canvas chart
  const tempContainer = document.createElement("div");
  tempContainer.style.position = "absolute";
  tempContainer.style.top = "-9999px";
  tempContainer.style.left = "-9999px";
  tempContainer.style.width = `${width}px`;
  tempContainer.style.height = `${newHeight}px`;
  document.body.appendChild(tempContainer);

  // Create a temporary chart with canvas renderer
  const tempChart = echarts.init(tempContainer, null, {
    renderer: "canvas",
    width: width,
    height: newHeight,
  });

  // Apply the same options to the temporary chart
  tempChart.setOption(chartOptions);

  try {
    const url = tempChart.getDataURL({
      type: "png",
      pixelRatio: 2,
      backgroundColor: getThemeColors(isDarkMode, chartDom).backgroundColorSecondary,
    });

    const link = document.createElement("a");

    // Generate a simple filename
    const timestamp = new Date().toISOString().slice(0, 10); // YYYY-MM-DD
    const filename = label
      ? `${label.replace(/[^a-z0-9]/gi, "_").toLowerCase()}-${timestamp}.png`
      : `chart-${chartId}-${timestamp}.png`;

    link.download = filename;
    link.href = url;
    document.body.appendChild(link);
    link.click();
    document.body.removeChild(link);
  } finally {
    // Clean up: dispose the temporary chart and remove the container
    tempChart.dispose();
    document.body.removeChild(tempContainer);
  }
};

// ECharts color utilities
const echartsColors = {
  primary: {
    light: "var(--shaper-primary-color-alternate)",
    dark: "var(--shaper-dark-mode-primary-color-alternate)",
  },
  color2: {
    light: "var(--shaper-color-two)",
    dark: "var(--shaper-color-two)",
  },
  color3: {
    light: "var(--shaper-color-three)",
    dark: "var(--shaper-color-three)",
  },
  color4: {
    light: "var(--shaper-color-four)",
    dark: "var(--shaper-color-four)",
  },
  color5: {
    light: "var(--shaper-color-five)",
    dark: "var(--shaper-color-five)",
  },
  color6: {
    light: "var(--shaper-color-six)",
    dark: "var(--shaper-color-six)",
  },
  color7: {
    light: "var(--shaper-color-seven)",
    dark: "var(--shaper-color-seven)",
  },
} as const;

const echartsColorKeys = Object.keys(echartsColors) as Array<
  keyof typeof echartsColors
>;

export type EChartsColorKey = keyof typeof echartsColors;

export const AvailableEChartsColors: EChartsColorKey[] = Object.keys(
  echartsColors,
) as Array<EChartsColorKey>;

export const toSingleLine = <T extends string | number | null | undefined>(text: T): T => {
  if (typeof text !== "string") return text;
  return text.replace(/\r?\n|\r/g, " ") as T;
};

export const constructCategoryColors = (
  categories: string[],
  colorsByCategory: Record<string, string>,
  isDark: boolean,
  target?: Element | string | null,
): Map<string, string> => {
  const categoryColors = new Map<string, string>();
  let customColorCount = 0;
  categories.forEach((category, index) => {
    const cleanCategory = toSingleLine(category);
    let color = colorsByCategory[category] ?? colorsByCategory[cleanCategory];
    if (!color) {
      const echartsKey =
        echartsColors[
          echartsColorKeys[(index - customColorCount) % echartsColorKeys.length]
        ];
      const cssVar = echartsKey[isDark ? "dark" : "light"];
      color = getComputedCssValue(cssVar.replace("var(", "").replace(")", ""), target);
    } else {
      customColorCount += 1;
    }
    categoryColors.set(cleanCategory, color);
    categoryColors.set(category, color);
  });
  return categoryColors;
};

export const getEChartsColor = (
  colorKey: EChartsColorKey,
  isDark: boolean = false,
  target?: Element | string | null,
): string => {
  const color = echartsColors[colorKey];
  if (!color) {
    const fallbackVar = isDark
      ? "--shaper-dark-mode-primary-color-alternate"
      : "--shaper-primary-color-alternate";
    return getComputedCssValue(fallbackVar, target);
  }

  const cssVar = isDark ? color.dark : color.light;
  // Extract the CSS variable name from the var() function
  const varName = cssVar.replace("var(", "").replace(")", "");

  return getComputedCssValue(varName, target);
};

export const getNiceNumber = (range: number, round: boolean): number => {
  if (range <= 0 || !isFinite(range)) return 1;
  const exponent = Math.floor(Math.log10(range));
  const fraction = range / Math.pow(10, exponent);
  let niceFraction: number;
  if (round) {
    if (fraction < 1.5) niceFraction = 1;
    else if (fraction < 3) niceFraction = 2;
    else if (fraction < 7) niceFraction = 5;
    else niceFraction = 10;
  } else {
    if (fraction <= 1) niceFraction = 1;
    else if (fraction <= 2) niceFraction = 2;
    else if (fraction <= 5) niceFraction = 5;
    else niceFraction = 10;
  }
  return niceFraction * Math.pow(10, exponent);
};

export const getNiceAxisRange = (
  min: number,
  max: number,
  maxTicks = 5,
): { niceMin: number; niceMax: number } => {
  const actualMin = Math.min(min, max);
  const actualMax = Math.max(min, max);
  if (actualMin === actualMax) {
    if (actualMin === 0) return { niceMin: 0, niceMax: 1 };
    const mag = Math.pow(10, Math.floor(Math.log10(Math.abs(actualMin))));
    return {
      niceMin: actualMin > 0 ? 0 : actualMin - mag,
      niceMax: actualMin > 0 ? actualMin + mag : 0,
    };
  }
  const range = getNiceNumber(actualMax - actualMin, false);
  const tickSpacing = getNiceNumber(range / (maxTicks - 1), true);
  const rawMin = Math.floor(actualMin / tickSpacing) * tickSpacing;
  const rawMax = Math.ceil(actualMax / tickSpacing) * tickSpacing;

  const decimals = Math.max(0, -Math.floor(Math.log10(tickSpacing)) + 1);
  const niceMin = Number(rawMin.toFixed(Math.min(10, decimals)));
  const niceMax = Number(rawMax.toFixed(Math.min(10, decimals)));
  return { niceMin, niceMax };
};

export const extractMarkLineNumber = (
  value: string | number,
  isTime = false,
): number | undefined => {
  if (typeof value === "number") {
    return isNaN(value) || !isFinite(value) ? undefined : value;
  }
  if (typeof value === "string") {
    if (isTime) {
      const parsed = new Date(value).getTime();
      if (!isNaN(parsed)) return parsed;
    }
    const num = Number(value);
    if (!isNaN(num) && isFinite(num)) return num;
  }
  return undefined;
};

export interface MarkLineAxisOptions {
  scale?: boolean;
  isTime?: boolean;
  isStackedPercent?: boolean;
}

export function getMarkLineAxisBounds (
  markLineValues: number[],
  options?: MarkLineAxisOptions,
): {
  min: ((value: { min: number; max: number }) => number | undefined) | undefined;
  max: ((value: { min: number; max: number }) => number | undefined) | undefined;
} {
  const isStackedPercent = options?.isStackedPercent ?? false;
  const validValues = markLineValues.filter(
    (v) => typeof v === "number" && !isNaN(v) && isFinite(v),
  );
  if (validValues.length === 0) {
    if (!isStackedPercent) {
      return { min: undefined, max: undefined };
    }
    return {
      min: undefined,
      max: (v: { min: number; max: number }): number | undefined => {
        if (!isNaN(v.max) && isFinite(v.max) && v.max > 1 && v.max <= 1 + 1e-5) {
          return 1;
        }
        return undefined;
      },
    };
  }

  const markMin = Math.min(...validValues);
  const markMax = Math.max(...validValues);
  const scale = options?.scale ?? false;
  const isTime = options?.isTime ?? false;

  const minCallback = (v: { min: number; max: number }): number | undefined => {
    const hasDataMin = !isNaN(v.min) && isFinite(v.min);
    const hasDataMax = !isNaN(v.max) && isFinite(v.max);

    if (!hasDataMin) {
      if (isTime) {
        return markMin === markMax ? markMin - 86400000 : markMin;
      }
      const curMin = markMin;
      const curMax = markMax;
      const baseMin = scale ? curMin : Math.min(0, curMin);
      const baseMax = scale ? curMax : Math.max(0, curMax);
      return getNiceAxisRange(baseMin, baseMax).niceMin;
    }

    const baseMin = scale ? v.min : Math.min(0, v.min);
    if (markMin < baseMin) {
      if (isTime) {
        return markMin;
      }
      const overallMin = markMin;
      const overallMax = Math.max(hasDataMax ? v.max : baseMin, markMax);
      return getNiceAxisRange(overallMin, overallMax).niceMin;
    }

    return undefined;
  };

  const maxCallback = (v: { min: number; max: number }): number | undefined => {
    const hasDataMin = !isNaN(v.min) && isFinite(v.min);
    const hasDataMax = !isNaN(v.max) && isFinite(v.max);

    if (!hasDataMax) {
      if (isTime) {
        return markMin === markMax ? markMax + 86400000 : markMax;
      }
      const curMin = markMin;
      const curMax = markMax;
      const baseMin = scale ? curMin : Math.min(0, curMin);
      const baseMax = scale ? curMax : Math.max(0, curMax);
      return getNiceAxisRange(baseMin, baseMax).niceMax;
    }

    const baseMax = scale ? v.max : Math.max(0, v.max);
    if (markMax > baseMax) {
      if (isTime) {
        return markMax;
      }
      const overallMin = Math.min(hasDataMin ? v.min : baseMax, markMin);
      const overallMax = markMax;
      return getNiceAxisRange(overallMin, overallMax).niceMax;
    }

    if (isStackedPercent && v.max > 1 && v.max <= 1 + 1e-5) {
      return 1;
    }

    return undefined;
  };

  return {
    min: minCallback,
    max: maxCallback,
  };
}

export interface MarkLineLabelAlignmentOptions {
  isContinuous?: boolean;
  categories?: unknown[];
  min?: number;
  max?: number;
}

export function getMarkLineLabelAlignment (
  markLineValue: unknown,
  options?: MarkLineLabelAlignmentOptions,
): {
  align?: "left" | "right" | "center";
  padding?: [number, number, number, number];
} {
  if (!options) {
    return { align: "center" };
  }

  const { isContinuous, categories, min, max } = options;

  if (isContinuous) {
    if (min !== undefined && max !== undefined && max > min) {
      const numVal =
        typeof markLineValue === "number" || typeof markLineValue === "string"
          ? extractMarkLineNumber(markLineValue, false)
          : undefined;
      if (numVal !== undefined) {
        const span = max - min;
        if (numVal >= min + 0.9 * span) {
          return { align: "right", padding: [0, 4, 0, 0] };
        }
        if (numVal <= min + 0.1 * span) {
          return { align: "left", padding: [0, 0, 0, 4] };
        }
      }
    }
    return { align: "center" };
  }

  // Categorical axis
  if (categories && categories.length > 1) {
    const lastCat = categories[categories.length - 1];
    const firstCat = categories[0];

    const isMatch = (val: unknown, target: unknown): boolean => {
      if (val === target) return true;
      if (val == null || target == null) return false;
      const strVal = String(val).trim();
      const strTarget = String(target).trim();
      if (strVal === strTarget) return true;

      const tVal = typeof val === "number" ? val : Date.parse(strVal);
      const tTarget = typeof target === "number" ? target : Date.parse(strTarget);
      if (!isNaN(tVal) && !isNaN(tTarget) && tVal === tTarget) {
        return true;
      }
      return false;
    };

    if (isMatch(markLineValue, lastCat)) {
      return { align: "right", padding: [0, 4, 0, 0] };
    }
    if (isMatch(markLineValue, firstCat)) {
      return { align: "left", padding: [0, 0, 0, 4] };
    }
  }

  return { align: "center" };
}

let measureContext: CanvasRenderingContext2D | null | undefined;

// Measures the rendered width of a text in pixels.
// Falls back to a rough per-character estimate when no canvas is available.
export const measureTextWidth = (text: string, font: string): number => {
  if (measureContext === undefined) {
    try {
      measureContext = typeof document !== "undefined"
        ? document.createElement("canvas").getContext("2d")
        : null;
    } catch {
      measureContext = null;
    }
  }
  if (!measureContext) {
    return text.length * 7;
  }
  measureContext.font = font;
  return measureContext.measureText(text).width;
};

export interface CategoryAxisLabelLayout {
  // ECharts axisLabel.interval: show every (interval + 1)th label.
  interval: number;
  // Max label width in pixels. Longer labels are truncated with an ellipsis.
  width?: number;
  rotate: number;
  // Approximate vertical space the labels take up below the axis, in pixels.
  labelHeight: number;
}

const categoryLabelGap = 4;
const categoryLabelLineHeight = 14;
const categoryLabelPadding = 4;
// Minimal horizontal distance between two labels rotated by 45 degrees so their
// perpendicular distance (step / sqrt(2)) is at least one line height.
const rotatedLabelStep = Math.ceil(categoryLabelLineHeight * Math.SQRT2);
const maxRotatedLabelWidth = 120;

// Computes a label layout for a horizontal category axis so labels never overlap.
// Instead of relying on ECharts hideOverlap (which hides labels irregularly),
// labels are shown horizontally if they fit, and otherwise rotated by 45 degrees.
// If there is not enough space for all rotated labels, every n-th label is shown at a regular interval.
export function getCategoryXAxisLabelLayout ({
  labelWidths,
  axisLength,
}: {
  labelWidths: number[];
  axisLength: number;
}): CategoryAxisLabelLayout {
  const horizontalLabelHeight = categoryLabelLineHeight + 2 * categoryLabelPadding;
  const count = labelWidths.length;
  if (count === 0 || axisLength <= 0) {
    return { interval: 0, rotate: 0, labelHeight: horizontalLabelHeight };
  }
  const slot = axisLength / count;
  let maxWidth = 0;
  for (let i = 0; i < count; i++) {
    if (labelWidths[i] > maxWidth) {
      maxWidth = labelWidths[i];
    }
  }
  if (maxWidth + categoryLabelGap <= slot) {
    return { interval: 0, rotate: 0, labelHeight: horizontalLabelHeight };
  }
  const interval = Math.max(0, Math.ceil(rotatedLabelStep / slot) - 1);
  // Size labelHeight (and thus axis nameGap) from visible labels only so hidden wide
  // labels do not push the axis name past the bottom of the chart container.
  const step = interval + 1;
  let visibleMaxWidth = 0;
  for (let i = 0; i < count; i += step) {
    if (labelWidths[i] > visibleMaxWidth) {
      visibleMaxWidth = labelWidths[i];
    }
  }
  const rotatedWidth = Math.min(visibleMaxWidth, maxRotatedLabelWidth);
  return {
    interval,
    width: maxRotatedLabelWidth,
    rotate: 45,
    labelHeight: Math.ceil(Math.SQRT1_2 * (rotatedWidth + categoryLabelLineHeight)) + 2 * categoryLabelPadding,
  };
}

// Default ECharts distance between axis line and axis labels.
const axisLabelMargin = 8;
const defaultAxisNameGap = 36;

// Returns the nameGap for an x axis so the axis name does not overlap rotated labels.
export const getCategoryXAxisNameGap = (layout: CategoryAxisLabelLayout | undefined): number => {
  if (!layout || layout.rotate === 0) {
    return defaultAxisNameGap;
  }
  return Math.max(defaultAxisNameGap, axisLabelMargin + layout.labelHeight + categoryLabelLineHeight);
};

export interface CategoryYAxisLabelLayout {
  // ECharts axisLabel.interval: show every (interval + 1)th label.
  interval: number;
  fontSize: number;
}

const categoryYAxisLabelLevels = [
  { fontSize: 12, lineHeight: 14 },
  { fontSize: 11, lineHeight: 13 },
];

// Computes the label layout for a vertical category axis so labels never overlap.
// Reserves lineHeight (fontSize + 2px leading) per label; if they do not fit, a smaller font
// is tried before falling back to showing every n-th label.
export function getCategoryYAxisLabelLayout (count: number, axisLength: number): CategoryYAxisLabelLayout {
  const defaultLevel = categoryYAxisLabelLevels[0];
  if (count === 0 || axisLength <= 0) {
    return { interval: 0, fontSize: defaultLevel.fontSize };
  }
  for (const level of categoryYAxisLabelLevels) {
    if (level.lineHeight * count <= axisLength) {
      return { interval: 0, fontSize: level.fontSize };
    }
  }
  const smallest = categoryYAxisLabelLevels[categoryYAxisLabelLevels.length - 1];
  return {
    interval: Math.max(0, Math.ceil((smallest.lineHeight * count) / axisLength) - 1),
    fontSize: smallest.fontSize,
  };
}

// Measures the rendered length in pixels of a category axis with at least two categories.
export const measureCategoryAxisLength = (
  chart: ECharts,
  axis: "x" | "y",
  count: number,
): number | undefined => {
  if (count < 2) {
    return undefined;
  }
  try {
    if (typeof chart.isDisposed === "function" && chart.isDisposed()) {
      return undefined;
    }
    const finder = axis === "x" ? { xAxisIndex: 0 } : { yAxisIndex: 0 };
    const first = chart.convertToPixel(finder, 0);
    const last = chart.convertToPixel(finder, count - 1);
    if (typeof first !== "number" || typeof last !== "number" || isNaN(first) || isNaN(last)) {
      return undefined;
    }
    const slot = Math.abs(last - first) / (count - 1);
    const length = slot * count;
    return length > 0 ? length : undefined;
  } catch {
    return undefined;
  }
};
