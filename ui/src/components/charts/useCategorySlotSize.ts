// SPDX-License-Identifier: MPL-2.0

import { useCallback, useState, type RefObject } from "react";
import type { ECharts } from "echarts/core";
import { measureCategorySlotSize } from "../../lib/chartUtils";

// Ignore tiny changes so that re-laying out labels cannot cause a render loop.
const minSlotSizeChange = 1;

// Measures the actual pixel distance between categories on a category axis after the chart rendered.
// Use the returned callback as handler for the ECharts "finished" event.
// Before the first measurement the slot size is undefined and callers should fall back to an estimate.
export const useCategorySlotSize = (
  chartRef: RefObject<ECharts | null>,
  axis: "x" | "y",
): [number | undefined, () => void] => {
  const [slotSize, setSlotSize] = useState<number | undefined>(undefined);

  const measure = useCallback(() => {
    const chart = chartRef.current;
    if (!chart) {
      return;
    }
    const measured = measureCategorySlotSize(chart, axis);
    if (measured === undefined) {
      return;
    }
    setSlotSize((prev) => prev !== undefined && Math.abs(prev - measured) < minSlotSizeChange ? prev : measured);
  }, [chartRef, axis]);

  return [slotSize, measure];
};
