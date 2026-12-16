// SPDX-License-Identifier: MPL-2.0

import { useCallback, useState, type RefObject } from "react";
import type { ECharts } from "echarts/core";
import { measureCategoryAxisLength } from "../../lib/chartUtils";

// Ignore tiny changes so sub-pixel rounding cannot cause extra renders.
const minAxisLengthChange = 2;

export interface MeasuredAxisLength {
  // Invalidates the cached axis length when the axis orientation or container dimension changes.
  containerKey: string;
  // Identifies the layout pass (including category count) so oscillation prevention resets on data changes.
  measureKey: string;
  axisLength: number;
}

export const reduceMeasuredAxisLength = (
  prev: MeasuredAxisLength | undefined,
  containerKey: string,
  measureKey: string,
  measured: number,
): MeasuredAxisLength => {
  if (prev !== undefined && prev.measureKey === measureKey) {
    // On subsequent renders of the same layout pass, only accept a strictly smaller axis length.
    // If rotating labels or increasing the interval freed up outerBounds space, accepting the larger
    // length could revert to the previous layout that did not fit and oscillate indefinitely.
    if (measured >= prev.axisLength - minAxisLengthChange) {
      return prev;
    }
    return { containerKey, measureKey, axisLength: measured };
  }
  if (prev !== undefined && prev.containerKey === containerKey && Math.abs(prev.axisLength - measured) < minAxisLengthChange) {
    return prev;
  }
  return { containerKey, measureKey, axisLength: measured };
};

// Measures the actual rendered length in pixels of a category axis after ECharts lays out the grid.
// Use the returned callback as handler for the ECharts "rendered" event so layout refinement happens
// on the first rendered frame rather than waiting for animations to finish.
// Before the first measurement (or after an axis/dimension change), returns undefined so callers fall back to an estimate.
export const useCategoryAxisLength = (
  chartRef: RefObject<ECharts | null>,
  axis: "x" | "y",
  enabled: boolean,
  categoryCount: number,
  containerSize: number,
): [number | undefined, () => void] => {
  const [state, setState] = useState<MeasuredAxisLength | undefined>(undefined);

  const containerKey = `${axis}:${containerSize}`;
  const measureKey = `${containerKey}:${categoryCount}`;

  const measure = useCallback(() => {
    if (!enabled || categoryCount < 2) {
      return;
    }
    const chart = chartRef.current;
    if (!chart) {
      return;
    }
    // Wait until ECharts' canvas size matches React's containerSize (avoids measuring mid-resize).
    const chartSize = axis === "x" ? chart.getWidth() : chart.getHeight();
    if (chartSize !== containerSize) {
      return;
    }
    const measured = measureCategoryAxisLength(chart, axis, categoryCount);
    if (measured === undefined) {
      return;
    }
    setState((prev) => reduceMeasuredAxisLength(prev, containerKey, measureKey, measured));
  }, [chartRef, axis, enabled, categoryCount, containerSize, containerKey, measureKey]);

  const axisLength = enabled && categoryCount >= 2 && state?.containerKey === containerKey
    ? state.axisLength
    : undefined;

  return [axisLength, measure];
};
