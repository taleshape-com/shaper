// SPDX-License-Identifier: MPL-2.0

import type { ECharts } from "echarts/core";
import { type RefObject, useCallback, useState } from "react";
import {
  measureCategoryAxisLength,
  measureContinuousAxisSpan,
} from "../../lib/chartUtils";

// Ignore tiny changes so sub-pixel rounding cannot cause extra renders.
const minAxisLengthChange = 2;

export interface MeasuredAxisLength {
  // Invalidates the cached axis length when the axis orientation or container size changes.
  // Includes both dimensions: the cross dimension affects legend/title wrapping and thereby the axis length.
  containerKey: string;
  // Identifies the layout pass (category count and layout inputs) so oscillation prevention resets when they change.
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
  if (
    prev !== undefined &&
    prev.containerKey === containerKey &&
    Math.abs(prev.axisLength - measured) < minAxisLengthChange
  ) {
    // Adopt the new measureKey so the shrink-only guard above applies to the rest of this layout pass.
    return { ...prev, measureKey };
  }
  return { containerKey, measureKey, axisLength: measured };
};

// Measures the actual rendered length in pixels of a category axis after ECharts lays out the grid.
// For continuous axes pass continuousSpan ([first, last] data value); the hook then measures the pixel
// distance between those two values instead.
// Use the returned callback as handler for the ECharts "rendered" event so layout refinement happens
// on the first rendered frame rather than waiting for animations to finish.
// Before the first measurement (or after an axis/size change), returns undefined so callers fall back to an estimate.
// layoutDeps are the inputs that influence the grid's outer bounds (data, labels, legend, title, formatters).
// When any of them changes identity, a larger axis length is accepted again. They must be referentially
// stable across re-renders caused by this hook, otherwise oscillation prevention never kicks in.
export const useCategoryAxisLength = (
  chartRef: RefObject<ECharts | null>,
  axis: "x" | "y",
  enabled: boolean,
  categoryCount: number,
  containerWidth: number,
  containerHeight: number,
  layoutDeps: readonly unknown[],
  continuousSpan?: readonly [number, number],
): [number | undefined, () => void] => {
  const spanFirst = continuousSpan?.[0];
  const spanLast = continuousSpan?.[1];
  const [state, setState] = useState<MeasuredAxisLength | undefined>(undefined);
  const [prevLayoutDeps, setPrevLayoutDeps] = useState(layoutDeps);
  const [layoutGeneration, setLayoutGeneration] = useState(0);
  let generation = layoutGeneration;
  if (!shallowEqual(prevLayoutDeps, layoutDeps)) {
    // Adjust state during render (https://react.dev/learn/you-might-not-need-an-effect).
    generation = layoutGeneration + 1;
    setPrevLayoutDeps(layoutDeps);
    setLayoutGeneration(generation);
  }

  const mode =
    spanFirst !== undefined && spanLast !== undefined
      ? "continuous"
      : "category";
  const containerKey = `${axis}:${mode}:${containerWidth}x${containerHeight}`;
  const measureKey = `${containerKey}:${categoryCount}:${spanFirst}-${spanLast}:${generation}`;

  const measure = useCallback(() => {
    if (!enabled || categoryCount < 2) {
      return;
    }
    const chart = chartRef.current;
    if (!chart) {
      return;
    }
    // Wait until ECharts' canvas size matches React's container size (avoids measuring mid-resize).
    if (
      chart.getWidth() !== containerWidth ||
      chart.getHeight() !== containerHeight
    ) {
      return;
    }
    const measured =
      spanFirst !== undefined && spanLast !== undefined
        ? measureContinuousAxisSpan(chart, axis, spanFirst, spanLast)
        : measureCategoryAxisLength(chart, axis, categoryCount);
    if (measured === undefined) {
      return;
    }
    setState((prev) =>
      reduceMeasuredAxisLength(prev, containerKey, measureKey, measured),
    );
  }, [
    chartRef,
    axis,
    enabled,
    categoryCount,
    containerWidth,
    containerHeight,
    containerKey,
    measureKey,
    spanFirst,
    spanLast,
  ]);

  const axisLength =
    enabled && categoryCount >= 2 && state?.containerKey === containerKey
      ? state.axisLength
      : undefined;

  return [axisLength, measure];
};

const shallowEqual = (a: readonly unknown[], b: readonly unknown[]) =>
  a.length === b.length && a.every((value, i) => Object.is(value, b[i]));
