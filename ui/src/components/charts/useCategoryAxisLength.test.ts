// SPDX-License-Identifier: MPL-2.0

import { describe, it, expect } from "vitest";
import { reduceMeasuredAxisLength } from "./useCategoryAxisLength";

describe("reduceMeasuredAxisLength", () => {
  it("stores the initial measurement", () => {
    expect(reduceMeasuredAxisLength(undefined, "x:400", "x:400:4", 305)).toEqual({
      containerKey: "x:400",
      measureKey: "x:400:4",
      axisLength: 305,
    });
  });

  it("ignores expansion on the same layout pass to prevent outerBounds oscillation", () => {
    const first = reduceMeasuredAxisLength(undefined, "x:400", "x:400:4", 305);
    // After switching to rotate: 45, right overhang disappears and ECharts reports 312px.
    // Must stay at 305 instead of bouncing back to rotate: 0.
    const second = reduceMeasuredAxisLength(first, "x:400", "x:400:4", 312);
    expect(second).toBe(first);
  });

  it("accepts further shrinkage on the same layout pass", () => {
    const first = reduceMeasuredAxisLength(undefined, "x:400", "x:400:15", 290);
    // After rotating, a long first label overhangs left and shrinks the axis further to 240px.
    const second = reduceMeasuredAxisLength(first, "x:400", "x:400:15", 240);
    expect(second).toEqual({
      containerKey: "x:400",
      measureKey: "x:400:15",
      axisLength: 240,
    });
    // Sub-threshold jitter is ignored.
    const third = reduceMeasuredAxisLength(second, "x:400", "x:400:15", 239);
    expect(third).toBe(second);
  });

  it("allows expansion again when category count, container size, or axis changes", () => {
    const first = reduceMeasuredAxisLength(undefined, "x:400", "x:400:10", 300);

    // Same container, different category count -> can expand if value-axis labels got narrower.
    const newCount = reduceMeasuredAxisLength(first, "x:400", "x:400:20", 330);
    expect(newCount).toEqual({
      containerKey: "x:400",
      measureKey: "x:400:20",
      axisLength: 330,
    });

    // Same container, different category count, unchanged length -> keeps length but adopts new measureKey.
    const sameLength = reduceMeasuredAxisLength(newCount, "x:400", "x:400:5", 331);
    expect(sameLength).toEqual({
      containerKey: "x:400",
      measureKey: "x:400:5",
      axisLength: 330,
    });
    // ...so the shrink-only guard applies to the new layout pass and a larger length is rejected.
    expect(reduceMeasuredAxisLength(sameLength, "x:400", "x:400:5", 360)).toBe(sameLength);

    // Resized container -> stores new length.
    const resized = reduceMeasuredAxisLength(sameLength, "x:800", "x:800:5", 710);
    expect(resized).toEqual({
      containerKey: "x:800",
      measureKey: "x:800:5",
      axisLength: 710,
    });

    // Switched axis orientation -> stores new length.
    const switchedAxis = reduceMeasuredAxisLength(resized, "y:300", "y:300:5", 220);
    expect(switchedAxis).toEqual({
      containerKey: "y:300",
      measureKey: "y:300:5",
      axisLength: 220,
    });
  });
});
