// SPDX-License-Identifier: MPL-2.0

import type { ECharts } from "echarts/core";
import * as echarts from "echarts/core";
import { type Column, isTimeType } from "./types";

const resolveScopedElement = (
  target?: Element | string | null,
): Element | null => {
  if (typeof document === "undefined") return null;

  let el: Element | null = null;
  if (typeof target === "string") {
    try {
      const safeId =
        typeof CSS !== "undefined" && CSS.escape ? CSS.escape(target) : target;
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
  return (
    el?.closest?.(".shaper-scope") ??
    el ??
    document.querySelector(".shaper-scope:not(html)") ??
    document.querySelector(".shaper-scope") ??
    document.documentElement
  );
};

// Helper function to get computed CSS value
export const getComputedCssValue = (
  cssVar: string,
  target?: Element | string | null,
): string => {
  if (typeof document === "undefined") return `var(${cssVar})`;

  const scopedEl = resolveScopedElement(target);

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
    const rootValue = getStyle(document.documentElement)
      .getPropertyValue(cssVar)
      .trim();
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

const CHART_FONT_WEIGHTS = [400, 500] as const;
const DISPLAY_FONT_WEIGHTS = [600] as const;
const FONT_LOAD_SAMPLE_TEXT = " 0a";
const DEFAULT_FONT_LOAD_TIMEOUT_MS = 2000;

const GENERIC_FONT_FAMILIES = new Set([
  "serif",
  "sans-serif",
  "monospace",
  "cursive",
  "fantasy",
  "system-ui",
  "ui-serif",
  "ui-sans-serif",
  "ui-monospace",
  "ui-rounded",
  "emoji",
  "math",
  "fangsong",
]);

const settledFontDescriptors = new Set<string>();
const inFlightFontLoads = new Map<string, Promise<void>>();
let settledStyleLinks = new WeakSet<HTMLLinkElement>();
let settledStyleContents = new WeakMap<Element, string>();

// Reset internal font-loading caches (for tests).
export const resetChartFontLoadCache = (): void => {
  settledFontDescriptors.clear();
  inFlightFontLoads.clear();
  settledStyleLinks = new WeakSet<HTMLLinkElement>();
  settledStyleContents = new WeakMap<Element, string>();
};

// Split a CSS font-family list on commas outside quotes.
const splitFontFamilyList = (fontFamily: string): string[] => {
  const result: string[] = [];
  let current = "";
  let quote: "'" | '"' | null = null;
  let escaped = false;

  for (let i = 0; i < fontFamily.length; i++) {
    const ch = fontFamily[i];
    if (escaped) {
      current += ch;
      escaped = false;
      continue;
    }
    if (ch === "\\") {
      current += ch;
      escaped = true;
      continue;
    }
    if (quote) {
      current += ch;
      if (ch === quote) {
        quote = null;
      }
      continue;
    }
    if (ch === "'" || ch === '"') {
      quote = ch;
      current += ch;
      continue;
    }
    if (ch === ",") {
      const trimmed = current.trim();
      if (trimmed) result.push(trimmed);
      current = "";
      continue;
    }
    current += ch;
  }
  const trimmed = current.trim();
  if (trimmed) result.push(trimmed);
  return result;
};

// Format a CSS font-family list for use in a CSS font shorthand passed to document.fonts.load.
// Returns null if the list only contains CSS generic families (no webfont to load).
export const formatFontFamilyForLoad = (fontFamily: string): string | null => {
  const families = splitFontFamilyList(fontFamily);
  if (families.length === 0) return null;

  let hasNonGeneric = false;
  const formatted = families.map((token) => {
    const lower = token.toLowerCase();
    if (GENERIC_FONT_FAMILIES.has(lower)) {
      return lower;
    }
    hasNonGeneric = true;
    if (
      (token.startsWith('"') && token.endsWith('"') && token.length >= 2) ||
      (token.startsWith("'") && token.endsWith("'") && token.length >= 2)
    ) {
      return token;
    }
    const escaped = token.replace(/\\/g, "\\\\").replace(/"/g, '\\"');
    return `"${escaped}"`;
  });

  return hasNonGeneric ? formatted.join(", ") : null;
};

export const getChartFontDescriptors = (
  target?: Element | string | null,
): string[] => {
  const descriptors: string[] = [];
  const seen = new Set<string>();

  const add = (
    fontFamily: string,
    size: number,
    weights: readonly number[],
  ) => {
    const formatted = formatFontFamilyForLoad(fontFamily);
    if (!formatted) return;
    for (const weight of weights) {
      const desc = `${weight} ${size}px ${formatted}`;
      if (!seen.has(desc)) {
        seen.add(desc);
        descriptors.push(desc);
      }
    }
  };

  add(getChartFont(target), 12, CHART_FONT_WEIGHTS);
  add(getDisplayFont(target), 15, DISPLAY_FONT_WEIGHTS);

  return descriptors;
};

const getPendingCustomCssLink = (): HTMLLinkElement | null => {
  if (
    typeof document === "undefined" ||
    typeof document.getElementById !== "function"
  )
    return null;
  const el = document.getElementById("shaper-custom-css");
  if (!el || el.tagName?.toUpperCase() !== "LINK") return null;
  const link = el as HTMLLinkElement;
  if (settledStyleLinks.has(link) || link.sheet) {
    settledStyleLinks.add(link);
    return null;
  }
  return link;
};

const hasPendingScopedImport = (target?: Element | string | null): boolean => {
  const scopedEl = resolveScopedElement(target);
  if (!scopedEl || typeof scopedEl.querySelectorAll !== "function")
    return false;
  try {
    const styles = scopedEl.querySelectorAll("style");
    for (let i = 0; i < styles.length; i++) {
      const styleEl = styles[i] as HTMLStyleElement;
      const content = styleEl.textContent ?? "";
      if (settledStyleContents.get(styleEl) === content) {
        continue;
      }
      const sheet = styleEl.sheet;
      if (!sheet) continue;
      const rules = sheet.cssRules;
      for (let j = 0; j < rules.length; j++) {
        const rule = rules[j] as CSSImportRule;
        // CSSRule.IMPORT_RULE === 3
        if (rule.type === 3 && !rule.styleSheet) {
          return true;
        }
      }
    }
  } catch {
    // Ignore stylesheet access errors
  }
  return false;
};

const markScopedStylesSettled = (target?: Element | string | null): void => {
  const scopedEl = resolveScopedElement(target);
  if (!scopedEl || typeof scopedEl.querySelectorAll !== "function") return;
  try {
    const styles = scopedEl.querySelectorAll("style");
    for (let i = 0; i < styles.length; i++) {
      const styleEl = styles[i];
      settledStyleContents.set(styleEl, styleEl.textContent ?? "");
    }
  } catch {
    // Ignore stylesheet access errors
  }
};

const withTimeout = <T>(
  promise: Promise<T>,
  timeoutMs: number,
): Promise<T | undefined> => {
  if (timeoutMs <= 0) {
    return promise.catch(() => undefined);
  }
  return new Promise<T | undefined>((resolve) => {
    let finished = false;
    const timer = setTimeout(() => {
      if (!finished) {
        finished = true;
        resolve(undefined);
      }
    }, timeoutMs);
    promise.then(
      (value) => {
        if (!finished) {
          finished = true;
          clearTimeout(timer);
          resolve(value);
        }
      },
      () => {
        if (!finished) {
          finished = true;
          clearTimeout(timer);
          resolve(undefined);
        }
      },
    );
  });
};

const waitForLink = (
  link: HTMLLinkElement,
  timeoutMs: number,
): Promise<void> => {
  if (settledStyleLinks.has(link) || link.sheet) {
    settledStyleLinks.add(link);
    return Promise.resolve();
  }
  return new Promise<void>((resolve) => {
    let done = false;
    const finish = () => {
      if (done) return;
      done = true;
      settledStyleLinks.add(link);
      if (timer !== undefined) {
        clearTimeout(timer);
      }
      link.removeEventListener?.("load", finish);
      link.removeEventListener?.("error", finish);
      resolve();
    };
    const timer = timeoutMs > 0 ? setTimeout(finish, timeoutMs) : undefined;
    link.addEventListener?.("load", finish, { once: true });
    link.addEventListener?.("error", finish, { once: true });
    if (link.sheet) {
      finish();
    }
  });
};

const loadSingleDescriptor = (
  fonts: FontFaceSet,
  desc: string,
  timeoutMs: number,
): Promise<void> => {
  if (settledFontDescriptors.has(desc)) {
    return Promise.resolve();
  }
  const existing = inFlightFontLoads.get(desc);
  if (existing) {
    return existing;
  }
  const loadPromise = (async () => {
    try {
      await withTimeout(fonts.load(desc, FONT_LOAD_SAMPLE_TEXT), timeoutMs);
    } catch {
      // Ignore invalid font descriptors or failed network loads
    } finally {
      settledFontDescriptors.add(desc);
      inFlightFontLoads.delete(desc);
    }
  })();
  inFlightFontLoads.set(desc, loadPromise);
  return loadPromise;
};

// Returns true synchronously when the chart fonts for target have already been loaded
// (or when the CSS Font Loading API is unavailable, e.g. SSR/tests).
export const areChartFontsReady = (
  target?: Element | string | null,
): boolean => {
  if (typeof document === "undefined") return true;
  const fonts = document.fonts;
  if (!fonts || typeof fonts.load !== "function") return true;
  if (getPendingCustomCssLink()) return false;
  if (hasPendingScopedImport(target)) return false;

  const descriptors = getChartFontDescriptors(target);
  if (descriptors.length === 0) return true;

  return descriptors.every((desc) => settledFontDescriptors.has(desc));
};

// Waits for pending stylesheets (such as global custom.css) and loads
// all font weights used by ECharts for the resolved --shaper-font and --shaper-display-font
// CSS variables. Bounded by timeoutMs so broken/slow font URLs never block rendering.
export const waitForChartFonts = async (
  target?: Element | string | null,
  timeoutMs: number = DEFAULT_FONT_LOAD_TIMEOUT_MS,
): Promise<void> => {
  if (typeof document === "undefined") return;
  const fonts = document.fonts;
  if (!fonts || typeof fonts.load !== "function") return;

  const deadline = Date.now() + timeoutMs;
  const remaining = () =>
    timeoutMs > 0 ? Math.max(1, deadline - Date.now()) : 0;

  const pendingLink = getPendingCustomCssLink();
  if (pendingLink) {
    await waitForLink(pendingLink, remaining());
  }

  if (fonts.ready) {
    await withTimeout(fonts.ready, remaining());
  }
  markScopedStylesSettled(target);

  const descriptors = getChartFontDescriptors(target);
  if (descriptors.length === 0) return;

  await Promise.all(
    descriptors.map((desc) => loadSingleDescriptor(fonts, desc, remaining())),
  );
};

// Function to get theme-appropriate colors
export const getThemeColors = (
  isDark: boolean,
  target?: Element | string | null,
) => {
  if (isDark) {
    return {
      primaryColor: getComputedCssValue(
        "--shaper-dark-mode-primary-color-alternate",
        target,
      ),
      backgroundColor: getComputedCssValue(
        "--shaper-dark-mode-background-color",
        target,
      ),
      backgroundColorSecondary: getComputedCssValue(
        "--shaper-dark-mode-background-color-secondary",
        target,
      ),
      backgroundColorInverted: getComputedCssValue(
        "--shaper-dark-mode-background-color-invert",
        target,
      ),
      backgroundColorAlternate: getComputedCssValue(
        "--shaper-dark-mode-background-color-alternate",
        target,
      ),
      borderColor: getComputedCssValue(
        "--shaper-dark-mode-border-color",
        target,
      ),
      textColor: getComputedCssValue("--shaper-dark-mode-text-color", target),
      textColorSecondary: getComputedCssValue(
        "--shaper-dark-mode-text-color-secondary",
        target,
      ),
      textColorInverted: getComputedCssValue(
        "--shaper-dark-mode-text-color-invert",
        target,
      ),
      referenceLineColor: getComputedCssValue(
        "--shaper-reference-line-color",
        target,
      ),
    };
  } else {
    return {
      primaryColor: getComputedCssValue(
        "--shaper-primary-color-alternate",
        target,
      ),
      backgroundColor: getComputedCssValue("--shaper-background-color", target),
      backgroundColorSecondary: getComputedCssValue(
        "--shaper-background-color-secondary",
        target,
      ),
      backgroundColorInverted: getComputedCssValue(
        "--shaper-background-color-invert",
        target,
      ),
      backgroundColorAlternate: getComputedCssValue(
        "--shaper-background-color-alternate",
        target,
      ),
      borderColor: getComputedCssValue("--shaper-border-color", target),
      textColor: getComputedCssValue("--shaper-text-color", target),
      textColorSecondary: getComputedCssValue(
        "--shaper-text-color-secondary",
        target,
      ),
      textColorInverted: getComputedCssValue(
        "--shaper-text-color-invert",
        target,
      ),
      referenceLineColor: getComputedCssValue(
        "--shaper-reference-line-color",
        target,
      ),
    };
  }
};

export const CHART_EXPORT_SIZES = {
  standard: { width: 640, height: 400 },
  compact: { width: 560, height: 400 },
} as const;

export interface ChartExportConfig {
  width: number;
  height: number;
  buildOption: (
    width: number,
    height: number,
    measuredAxisLength?: number,
  ) => echarts.EChartsCoreOption;
  measureAxis?: (chart: ECharts) => number | undefined;
}

const EXPORT_MIN_AXIS_LENGTH_CHANGE = 2;
const EXPORT_MAX_LAYOUT_PASSES = 3;

const applyWatermarkToOption = (
  chartOptions: any,
  watermarkGraphic: Record<string, any>,
  watermarkGap: number,
  watermarkHeight: number,
  watermarkPadding: number,
): void => {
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
        } else if (typeof grid.top === "string" && grid.top.endsWith("px")) {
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

  const graphicCopy = {
    ...watermarkGraphic,
    style: { ...watermarkGraphic.style },
  };

  if (!chartOptions.graphic) {
    chartOptions.graphic = [graphicCopy];
  } else if (Array.isArray(chartOptions.graphic)) {
    if (
      chartOptions.graphic.length === 1 &&
      Array.isArray(chartOptions.graphic[0].elements)
    ) {
      chartOptions.graphic[0].elements.push(graphicCopy);
    } else {
      chartOptions.graphic = [...chartOptions.graphic, graphicCopy];
    }
  } else {
    chartOptions.graphic = [chartOptions.graphic, graphicCopy];
  }
};

// Function to download chart as image
export const downloadChartAsImage = async (
  chartInstance: ECharts,
  isDarkMode: boolean,
  chartId: string,
  label?: string,
  exportConfig?: ChartExportConfig,
): Promise<void> => {
  const chartDom = chartInstance.getDom();
  if (!areChartFontsReady(chartDom)) {
    await waitForChartFonts(chartDom);
  }

  const { width, height } = exportConfig
    ? { width: exportConfig.width, height: exportConfig.height }
    : chartDom.getBoundingClientRect();

  // Check for watermark URL in CSS variables
  const watermarkUrlRaw = getComputedCssValue(
    "--shaper-watermark-url",
    chartDom,
  );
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
  const newHeight = watermarkUrl
    ? height + watermarkGap * 2 + watermarkHeight + watermarkPadding
    : height;

  let watermarkGraphic: Record<string, any> | undefined;
  if (watermarkUrl) {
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

    watermarkGraphic = {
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
  }

  const prepareOption = (rawOption: any) => {
    const option = { ...rawOption, animation: false };
    if (watermarkGraphic) {
      applyWatermarkToOption(
        option,
        watermarkGraphic,
        watermarkGap,
        watermarkHeight,
        watermarkPadding,
      );
    }
    return option;
  };

  // Create a temporary container for the canvas chart
  const tempContainer = document.createElement("div");
  tempContainer.style.position = "absolute";
  tempContainer.style.top = "-9999px";
  tempContainer.style.left = "-9999px";
  tempContainer.style.width = `${width}px`;
  tempContainer.style.height = `${newHeight}px`;
  document.body.appendChild(tempContainer);

  let tempChart: ECharts | undefined;
  try {
    // Create a temporary chart with canvas renderer
    tempChart = echarts.init(tempContainer, null, {
      renderer: "canvas",
      width: width,
      height: newHeight,
      devicePixelRatio: 2,
    });

    if (exportConfig) {
      let measuredAxisLength: number | undefined;
      for (let pass = 0; pass < EXPORT_MAX_LAYOUT_PASSES; pass++) {
        const option = prepareOption(
          exportConfig.buildOption(width, height, measuredAxisLength),
        );
        tempChart.setOption(option, { notMerge: true });
        if (!exportConfig.measureAxis) {
          break;
        }
        const nextMeasured = exportConfig.measureAxis(tempChart);
        if (nextMeasured === undefined) {
          break;
        }
        if (
          measuredAxisLength !== undefined &&
          nextMeasured >= measuredAxisLength - EXPORT_MIN_AXIS_LENGTH_CHANGE
        ) {
          break;
        }
        measuredAxisLength = nextMeasured;
      }
    } else {
      const chartOptions = prepareOption(chartInstance.getOption() as any);
      tempChart.setOption(chartOptions, { notMerge: true });
    }

    const url = tempChart.getDataURL({
      type: "png",
      pixelRatio: 2,
      backgroundColor: getThemeColors(isDarkMode, chartDom)
        .backgroundColorSecondary,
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
    tempChart?.dispose();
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

export const toSingleLine = <T extends string | number | null | undefined>(
  text: T,
): T => {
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
      color = getComputedCssValue(
        cssVar.replace("var(", "").replace(")", ""),
        target,
      );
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
  const fraction = range / 10 ** exponent;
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
  return niceFraction * 10 ** exponent;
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
    const mag = 10 ** Math.floor(Math.log10(Math.abs(actualMin)));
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

export function getMarkLineAxisBounds(
  markLineValues: number[],
  options?: MarkLineAxisOptions,
): {
  min:
    | ((value: { min: number; max: number }) => number | undefined)
    | undefined;
  max:
    | ((value: { min: number; max: number }) => number | undefined)
    | undefined;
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
        if (
          !isNaN(v.max) &&
          isFinite(v.max) &&
          v.max > 1 &&
          v.max <= 1 + 1e-5
        ) {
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

export function getMarkLineLabelAlignment(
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
      const tTarget =
        typeof target === "number" ? target : Date.parse(strTarget);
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
      measureContext =
        typeof document !== "undefined"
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
  // Show every (interval + 1)th label, starting at index offset. Use getCategoryLabelInterval for ECharts.
  interval: number;
  offset: number;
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
export function getCategoryXAxisLabelLayout({
  labelWidths,
  axisLength,
}: {
  labelWidths: number[];
  axisLength: number;
}): CategoryAxisLabelLayout {
  const horizontalLabelHeight =
    categoryLabelLineHeight + 2 * categoryLabelPadding;
  const count = labelWidths.length;
  if (count === 0 || axisLength <= 0) {
    return {
      interval: 0,
      offset: 0,
      rotate: 0,
      labelHeight: horizontalLabelHeight,
    };
  }
  const slot = axisLength / count;
  let maxWidth = 0;
  for (let i = 0; i < count; i++) {
    if (labelWidths[i] > maxWidth) {
      maxWidth = labelWidths[i];
    }
  }
  if (maxWidth + categoryLabelGap <= slot) {
    return {
      interval: 0,
      offset: 0,
      rotate: 0,
      labelHeight: horizontalLabelHeight,
    };
  }
  // Short labels (e.g. day numbers) often fit as many labels horizontally as rotated, and are easier to read.
  const horizontalInterval =
    Math.ceil((maxWidth + categoryLabelGap) / slot) - 1;
  const rotatedInterval = Math.max(0, Math.ceil(rotatedLabelStep / slot) - 1);
  if (horizontalInterval <= rotatedInterval) {
    const interval =
      getEndAlignedLabelStep(count - 1, horizontalInterval + 1) - 1;
    return {
      interval,
      offset: getBalancedLabelOffset(count - 1, interval + 1),
      rotate: 0,
      labelHeight: horizontalLabelHeight,
    };
  }
  const interval = getEndAlignedLabelStep(count - 1, rotatedInterval + 1) - 1;
  // Size labelHeight (and thus axis nameGap) from visible labels only so hidden wide
  // labels do not push the axis name past the bottom of the chart container.
  const step = interval + 1;
  const offset = getBalancedLabelOffset(count - 1, step);
  let visibleMaxWidth = 0;
  for (let i = offset; i < count; i += step) {
    if (labelWidths[i] > visibleMaxWidth) {
      visibleMaxWidth = labelWidths[i];
    }
  }
  const rotatedWidth = Math.min(visibleMaxWidth, maxRotatedLabelWidth);
  return {
    interval,
    offset,
    width: maxRotatedLabelWidth,
    rotate: 45,
    labelHeight:
      Math.ceil(Math.SQRT1_2 * (rotatedWidth + categoryLabelLineHeight)) +
      2 * categoryLabelPadding,
  };
}

// Default ECharts distance between axis line and axis labels.
const axisLabelMargin = 8;
const defaultAxisNameGap = 36;

// Returns the nameGap for an x axis so the axis name does not overlap rotated labels.
export const getCategoryXAxisNameGap = (
  layout: CategoryAxisLabelLayout | undefined,
): number => {
  if (!layout || layout.rotate === 0) {
    return defaultAxisNameGap;
  }
  return Math.max(
    defaultAxisNameGap,
    axisLabelMargin + layout.labelHeight + categoryLabelLineHeight,
  );
};

export interface CategoryYAxisLabelLayout {
  // Show every (interval + 1)th label, starting at index offset. Use getCategoryLabelInterval for ECharts.
  interval: number;
  offset: number;
  fontSize: number;
}

// lineHeight equals fontSize: ECharts label boxes are fontSize tall, so neighbors touch but never overlap.
// Extra leading made dense axes (e.g. 14 categories in ~155px) fall back to every 2nd label.
const categoryYAxisLabelLevels = [
  { fontSize: 12, lineHeight: 12 },
  { fontSize: 11, lineHeight: 11 },
];

// Computes the label layout for a vertical category axis so labels never overlap.
// Reserves lineHeight per label; if they do not fit, a smaller font
// is tried before falling back to showing every n-th label.
export function getCategoryYAxisLabelLayout(
  count: number,
  axisLength: number,
): CategoryYAxisLabelLayout {
  const defaultLevel = categoryYAxisLabelLevels[0];
  if (count === 0 || axisLength <= 0) {
    return { interval: 0, offset: 0, fontSize: defaultLevel.fontSize };
  }
  for (const level of categoryYAxisLabelLevels) {
    if (level.lineHeight * count <= axisLength) {
      return { interval: 0, offset: 0, fontSize: level.fontSize };
    }
  }
  const smallest =
    categoryYAxisLabelLevels[categoryYAxisLabelLevels.length - 1];
  const interval =
    getEndAlignedLabelStep(
      count - 1,
      Math.ceil((smallest.lineHeight * count) / axisLength),
    ) - 1;
  return {
    interval,
    offset: getBalancedLabelOffset(count - 1, interval + 1),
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
    if (
      typeof first !== "number" ||
      typeof last !== "number" ||
      isNaN(first) ||
      isNaN(last)
    ) {
      return undefined;
    }
    const slot = Math.abs(last - first) / (count - 1);
    const length = slot * count;
    return length > 0 ? length : undefined;
  } catch {
    return undefined;
  }
};

// Measures the rendered pixel distance between two values on a continuous (time or value) axis.
export const measureContinuousAxisSpan = (
  chart: ECharts,
  axis: "x" | "y",
  first: number,
  last: number,
): number | undefined => {
  if (!(last > first)) {
    return undefined;
  }
  try {
    if (typeof chart.isDisposed === "function" && chart.isDisposed()) {
      return undefined;
    }
    const finder = axis === "x" ? { xAxisIndex: 0 } : { yAxisIndex: 0 };
    const a = chart.convertToPixel(finder, first);
    const b = chart.convertToPixel(finder, last);
    if (
      typeof a !== "number" ||
      typeof b !== "number" ||
      isNaN(a) ||
      isNaN(b)
    ) {
      return undefined;
    }
    const span = Math.abs(b - a);
    return span > 0 ? span : undefined;
  } catch {
    return undefined;
  }
};

// Horizontal space between two neighboring labels on a continuous axis, in pixels.
const continuousLabelGap = 8;
const minuteMs = 60_000;
const hourMs = 60 * minuteMs;
const dayMs = 24 * hourMs;
// Steps (in data points) that produce easy to read sequences for common time resolutions,
// e.g. every 3rd hour, every 4th week or every quarter.
const timeLabelSteps: { delta: number; tolerance: number; steps: number[] }[] =
  [
    {
      delta: 1000,
      tolerance: 0.01,
      steps: [1, 2, 5, 10, 15, 30, 60, 120, 300, 600],
    },
    {
      delta: minuteMs,
      tolerance: 0.01,
      steps: [1, 2, 5, 10, 15, 30, 60, 120, 240, 360, 720],
    },
    {
      delta: hourMs,
      tolerance: 0.01,
      steps: [1, 2, 3, 4, 6, 12, 24, 48, 72, 168],
    },
    {
      delta: dayMs,
      tolerance: 0.05,
      steps: [1, 2, 7, 14, 28, 56, 91, 122, 182, 364],
    },
    { delta: 7 * dayMs, tolerance: 0.05, steps: [1, 2, 4, 13, 26, 52, 104] },
    {
      delta: 30.44 * dayMs,
      tolerance: 0.1,
      steps: [1, 2, 3, 6, 12, 24, 36, 60],
    },
    { delta: 91.3 * dayMs, tolerance: 0.05, steps: [1, 2, 4, 8] },
    {
      delta: 365.25 * dayMs,
      tolerance: 0.01,
      steps: [1, 2, 5, 10, 20, 25, 50, 100],
    },
  ];

// Returns the smallest 1-2-5 step (1, 2, 5, 10, 20, 50, ...) that is at least minStep.
const getOneTwoFiveStep = (minStep: number): number => {
  if (!Number.isFinite(minStep) || minStep <= 1) {
    return 1;
  }
  let magnitude = 1;
  for (;;) {
    for (const factor of [1, 2, 5]) {
      if (factor * magnitude >= minStep) {
        return factor * magnitude;
      }
    }
    magnitude *= 10;
  }
};

const getNiceLabelStep = (
  minStep: number,
  typicalDelta: number,
  isTime: boolean,
): number => {
  if (isTime) {
    for (const unit of timeLabelSteps) {
      if (Math.abs(typicalDelta - unit.delta) <= unit.tolerance * unit.delta) {
        const step = unit.steps.find((s) => s >= minStep);
        if (step !== undefined) {
          return step;
        }
        break;
      }
    }
  }
  return getOneTwoFiveStep(minStep);
};

// Returns a step >= minStep (at most 1.5x larger) that labels both the first and the last index,
// e.g. every 5th of 31 days (1, 6, ..., 31) instead of every 4th (2, 6, ..., 30). Falls back to minStep.
export function getEndAlignedLabelStep(
  lastIndex: number,
  minStep: number,
): number {
  if (lastIndex <= 0) {
    return minStep;
  }
  const maxStep = Math.min(Math.floor(minStep * 1.5), lastIndex);
  for (let step = minStep; step <= maxStep; step++) {
    if (step > 1 && lastIndex % step === 0) {
      return step;
    }
  }
  return minStep;
}

// Offset of the first labeled step so the space left over at the start and end of the axis is balanced.
// Avoids labeling the first data point while the last few are left without a label.
export function getBalancedLabelOffset(
  lastIndex: number,
  step: number,
): number {
  return step <= 1 ? 0 : Math.floor((lastIndex % step) / 2);
}

// Returns the value in an ascending list closest to target (ties go to the larger value, like Math.round).
const findNearestValue = (values: number[], target: number): number => {
  let lo = 0;
  let hi = values.length;
  while (lo < hi) {
    const mid = (lo + hi) >>> 1;
    if (values[mid] < target) {
      lo = mid + 1;
    } else {
      hi = mid;
    }
  }
  if (hi === 0) {
    return values[0];
  }
  if (hi === values.length) {
    return values[values.length - 1];
  }
  return target - values[hi - 1] < values[hi] - target
    ? values[hi - 1]
    : values[hi];
};

// Finds the value in a strictly ascending grid-position list closest to target within maxShift.
// Ties break toward the larger grid position (+shift before -shift).
const findNearestGridValue = (
  gridPositions: number[],
  gridValues: number[],
  target: number,
  maxShift: number,
): number | undefined => {
  let lo = 0;
  let hi = gridPositions.length;
  while (lo < hi) {
    const mid = (lo + hi) >>> 1;
    if (gridPositions[mid] < target) {
      lo = mid + 1;
    } else {
      hi = mid;
    }
  }
  const rightDist =
    hi < gridPositions.length ? gridPositions[hi] - target : Infinity;
  const leftDist = hi > 0 ? target - gridPositions[hi - 1] : Infinity;
  if (rightDist <= maxShift && rightDist <= leftDist) {
    return gridValues[hi];
  }
  if (leftDist <= maxShift) {
    return gridValues[hi - 1];
  }
  return undefined;
};

// Picks the data points to label on a continuous x axis (time or number) so labels never overlap
// and appear at a regular step instead of the irregular gaps left by ECharts hideOverlap.
// - values must be sorted ascending (numbers or timestamps in ms).
// - labelWidths are the rendered label widths for each value.
// - spanPx is the pixel distance between the first and last value on the axis.
// - Steps are "nice": 1-2-5 for numbers, and for time data multiples that match the resolution
//   (e.g. 1/2/3/4/6/12 hours, 1/2/4/13/26 weeks, 1/2/3/6/12 months).
// - With alignToValue (numbers, durations, time of day) labels sit on round values such as
//   5, 10, 15 or 06:00, 12:00, 18:00. Otherwise the leftover space is split evenly between both ends.
// When the data has gaps (e.g. no weekends), labels are placed on a regular grid based on the typical
// distance between points. A grid position without data is labeled with its exact value when alignToValue
// is set (e.g. 18:00 without a bar), otherwise with the closest data point nearby (e.g. Friday for a Saturday).
// Returns the values to label.
export function getContinuousAxisLabelValues({
  values,
  labelWidths,
  spanPx,
  isTime = false,
  alignToValue = false,
  labelEnds = false,
}: {
  values: number[];
  labelWidths: number[];
  spanPx: number;
  // Values are in ms; enables time-aware steps (hours, weeks, months, ...).
  isTime?: boolean;
  // Values have a meaningful zero (numbers, durations, time of day) and labels should land on multiples of the step.
  alignToValue?: boolean;
  // With alignToValue, also label the first and last value (e.g. 04:00, 06:00, 12:00, 18:00, 21:00).
  // Round labels too close to either end are dropped.
  labelEnds?: boolean;
}): number[] {
  const count = values.length;
  if (count <= 1 || spanPx <= 0) {
    return values;
  }
  const first = values[0];
  const range = values[count - 1] - first;
  if (!(range > 0)) {
    return [first];
  }
  const pxPerUnit = spanPx / range;
  const deltas: number[] = [];
  for (let i = 1; i < count; i++) {
    deltas.push(values[i] - values[i - 1]);
  }
  deltas.sort((a, b) => a - b);
  const typicalDelta = deltas[Math.floor(deltas.length / 2)];
  if (!(typicalDelta > 0)) {
    return [first];
  }
  let maxWidth = 0;
  for (const w of labelWidths) {
    if (w > maxWidth) {
      maxWidth = w;
    }
  }
  const minDistancePx = maxWidth + continuousLabelGap;
  const rawMinStep = Math.ceil(minDistancePx / (typicalDelta * pxPerUnit));
  if (!Number.isFinite(rawMinStep)) {
    return [first];
  }
  // Data without gaps (e.g. months with 28-31 days) is stepped by index; data with gaps by grid position.
  const hasGaps = deltas[deltas.length - 1] > 1.5 * typicalDelta;
  const lastGrid = hasGaps ? Math.round(range / typicalDelta) : count - 1;
  const step = getNiceLabelStep(rawMinStep, typicalDelta, isTime);
  const gridPositions: number[] = [];
  const gridValues: number[] = [];
  if (hasGaps) {
    for (let i = 0; i < count; i++) {
      const gridIndex = Math.round((values[i] - first) / typicalDelta);
      if (
        gridPositions.length === 0 ||
        gridPositions[gridPositions.length - 1] !== gridIndex
      ) {
        gridPositions.push(gridIndex);
        gridValues.push(values[i]);
      }
    }
  }
  if (!alignToValue) {
    // Dates have no round values to align to: label the first and last point and spread as many labels
    // in between as fit. Each label goes to the data point closest to an evenly spaced position on the
    // axis, so uneven data (quarters followed by months, missing weekends) still gets evenly spread labels.
    const maxSegments = Math.min(count - 1, Math.floor(spanPx / minDistancePx));
    for (let segments = maxSegments; segments >= 1; segments--) {
      const picked: number[] = [];
      let lastPx = -Infinity;
      let fits = true;
      for (let i = 0; i <= segments; i++) {
        const value = findNearestValue(values, first + (i * range) / segments);
        if (picked.length > 0 && value === picked[picked.length - 1]) {
          continue;
        }
        const px = (value - first) * pxPerUnit;
        if (px - lastPx < minDistancePx) {
          fits = false;
          break;
        }
        picked.push(value);
        lastPx = px;
      }
      if (fits) {
        return picked;
      }
    }
    return [values[Math.floor(count / 2)]];
  }
  // Round values (numbers, durations, time of day): labels on multiples of the step.
  const firstUnits = first / typicalDelta;
  const alignedOffset =
    Math.abs(firstUnits - Math.round(firstUnits)) < 1e-6
      ? ((-Math.round(firstUnits) % step) + step) % step
      : undefined;
  const offset =
    alignedOffset !== undefined && alignedOffset <= lastGrid
      ? alignedOffset
      : getBalancedLabelOffset(lastGrid, step);
  const result: number[] = [];
  let lastPx = -Infinity;
  for (let target = offset; target <= lastGrid; target += step) {
    // A grid position without data is labeled with its exact value (e.g. 18:00 without a bar).
    const value = hasGaps
      ? (findNearestGridValue(gridPositions, gridValues, target, 0) ??
        first + target * typicalDelta)
      : values[target];
    const px = (value - first) * pxPerUnit;
    // Guard against irregular data where grid positions end up closer than a label width.
    if (px - lastPx < minDistancePx) {
      continue;
    }
    result.push(value);
    lastPx = px;
  }
  if (labelEnds) {
    const last = values[count - 1];
    if (spanPx < minDistancePx) {
      return [first];
    }
    const inner = result.filter(
      (value) =>
        (value - first) * pxPerUnit >= minDistancePx &&
        (last - value) * pxPerUnit >= minDistancePx,
    );
    return [first, ...inner, last];
  }
  if (result.length === 0) {
    return [values[Math.floor(count / 2)]];
  }
  return result;
}

// Converts a continuous axis value (number, timestamp string or Date) to a number.
export const toContinuousNumber = (value: unknown): number =>
  typeof value === "number"
    ? value
    : new Date(value as string | number | Date).getTime();

// Returns the unique valid non-null values of a continuous index column sorted ascending.
export const getSortedContinuousValues = (
  rows: Record<string, any>[],
  index: string,
): any[] =>
  Array.from(
    new Set(
      rows
        .map((item) => item[index])
        .filter((val) => val != null && !Number.isNaN(toContinuousNumber(val))),
    ),
  ).sort((a, b) => toContinuousNumber(a) - toContinuousNumber(b));

// Converts a category label layout to an ECharts axisLabel.interval (number or callback for an offset).
export const getCategoryLabelInterval = (
  layout: { interval: number; offset: number } | undefined,
): number | ((index: number) => boolean) | undefined => {
  if (!layout) {
    return undefined;
  }
  const { interval, offset } = layout;
  if (interval === 0 || offset === 0) {
    return interval;
  }
  const step = interval + 1;
  return (index: number) => index >= offset && (index - offset) % step === 0;
};

// Whether a category label layout shows the label at index. Use for ECharts showMinLabel/showMaxLabel,
// which otherwise force (or hide) the first and last label regardless of the interval.
export const isCategoryLabelShown = (
  layout: { interval: number; offset: number },
  index: number,
): boolean =>
  index >= layout.offset &&
  (index - layout.offset) % (layout.interval + 1) === 0;

export const areCompatibleHoverIndexTypes = (
  hoveredIndexType: Column["type"] | null,
  indexType: Column["type"],
): boolean => {
  if (hoveredIndexType == null) {
    return false;
  }
  if (hoveredIndexType === indexType) {
    return true;
  }
  return isTimeType(hoveredIndexType) && isTimeType(indexType);
};

export const truncateTimeToType = (
  value: number,
  targetType: Column["type"],
): number => {
  const d = new Date(value);
  if (Number.isNaN(d.getTime())) {
    return value;
  }
  const result = new Date(0);
  switch (targetType) {
    case "year":
      result.setUTCFullYear(d.getUTCFullYear(), 0, 1);
      return result.getTime();
    case "month":
      result.setUTCFullYear(d.getUTCFullYear(), d.getUTCMonth(), 1);
      return result.getTime();
    case "date":
      result.setUTCFullYear(
        d.getUTCFullYear(),
        d.getUTCMonth(),
        d.getUTCDate(),
      );
      return result.getTime();
    case "hour":
      result.setUTCFullYear(
        d.getUTCFullYear(),
        d.getUTCMonth(),
        d.getUTCDate(),
      );
      result.setUTCHours(d.getUTCHours(), 0, 0, 0);
      return result.getTime();
    default:
      return value;
  }
};

export interface HoverSyncOptions {
  hoveredIndex: string | number | null;
  hoveredIndexType: Column["type"] | null;
  hoveredChartId: string | null;
  chartId: string;
  indexType: Column["type"];
  // When true (category axis), compatible time values are truncated to indexType granularity
  // so they match discrete category buckets (e.g. an hourly hover matches the date bucket).
  truncateTime?: boolean;
}

export const getSyncedHoverIndex = ({
  hoveredIndex,
  hoveredIndexType,
  hoveredChartId,
  chartId,
  indexType,
  truncateTime = false,
}: HoverSyncOptions): string | number | null => {
  if (
    hoveredIndex == null ||
    hoveredChartId == null ||
    hoveredChartId === chartId ||
    !areCompatibleHoverIndexTypes(hoveredIndexType, indexType)
  ) {
    return null;
  }
  if (isTimeType(indexType)) {
    const ms = toContinuousNumber(hoveredIndex);
    if (Number.isNaN(new Date(ms).getTime())) {
      return null;
    }
    return truncateTime ? truncateTimeToType(ms, indexType) : ms;
  }
  return hoveredIndex;
};

// Returns the axis value to render for a hover reference line on a chart with only 1 data point.
// When data has only 1 point, ECharts cannot interpolate a continuous axis, so we only show the hover line
// if the hovered value matches that single point (or falls within its time bucket for compatible time types).
export const getSinglePointHoverValue = (
  singlePointValue: string | number,
  hoveredValue: string | number,
  indexType: Column["type"],
): string | number | null => {
  if (singlePointValue === hoveredValue) {
    return singlePointValue;
  }
  if (isTimeType(indexType)) {
    const pointMs = toContinuousNumber(singlePointValue);
    const hoverMs = toContinuousNumber(hoveredValue);
    if (
      !Number.isNaN(new Date(pointMs).getTime()) &&
      !Number.isNaN(new Date(hoverMs).getTime()) &&
      truncateTimeToType(hoverMs, indexType) ===
        truncateTimeToType(pointMs, indexType)
    ) {
      return singlePointValue;
    }
  }
  return null;
};
