// SPDX-License-Identifier: MPL-2.0

import { describe, expect, it } from "vitest";
import { reduceMeasuredAxisLength } from "./useCategoryAxisLength";

describe("reduceMeasuredAxisLength", () => {
  it("stores the initial measurement", () => {
    expect(
      reduceMeasuredAxisLength(undefined, "x:400x300", "x:400x300:4", 305),
    ).toEqual({
      containerKey: "x:400x300",
      measureKey: "x:400x300:4",
      axisLength: 305,
    });
  });

  it("ignores expansion on the same layout pass to prevent outerBounds oscillation", () => {
    const first = reduceMeasuredAxisLength(
      undefined,
      "x:400x300",
      "x:400x300:4",
      305,
    );
    // After switching to rotate: 45, right overhang disappears and ECharts reports 312px.
    // Must stay at 305 instead of bouncing back to rotate: 0.
    const second = reduceMeasuredAxisLength(
      first,
      "x:400x300",
      "x:400x300:4",
      312,
    );
    expect(second).toBe(first);
  });

  it("accepts further shrinkage on the same layout pass", () => {
    const first = reduceMeasuredAxisLength(
      undefined,
      "x:400x300",
      "x:400x300:15",
      290,
    );
    // After rotating, a long first label overhangs left and shrinks the axis further to 240px.
    const second = reduceMeasuredAxisLength(
      first,
      "x:400x300",
      "x:400x300:15",
      240,
    );
    expect(second).toEqual({
      containerKey: "x:400x300",
      measureKey: "x:400x300:15",
      axisLength: 240,
    });
    // Sub-threshold jitter is ignored.
    const third = reduceMeasuredAxisLength(
      second,
      "x:400x300",
      "x:400x300:15",
      239,
    );
    expect(third).toBe(second);
  });

  it("allows expansion again when category count, container size, or axis changes", () => {
    const first = reduceMeasuredAxisLength(
      undefined,
      "x:400x300",
      "x:400x300:10",
      300,
    );

    // Same container, different category count -> can expand if value-axis labels got narrower.
    const newCount = reduceMeasuredAxisLength(
      first,
      "x:400x300",
      "x:400x300:20",
      330,
    );
    expect(newCount).toEqual({
      containerKey: "x:400x300",
      measureKey: "x:400x300:20",
      axisLength: 330,
    });

    // Same container, different category count, unchanged length -> keeps length but adopts new measureKey.
    const sameLength = reduceMeasuredAxisLength(
      newCount,
      "x:400x300",
      "x:400x300:5",
      331,
    );
    expect(sameLength).toEqual({
      containerKey: "x:400x300",
      measureKey: "x:400x300:5",
      axisLength: 330,
    });
    // ...so the shrink-only guard applies to the new layout pass and a larger length is rejected.
    expect(
      reduceMeasuredAxisLength(sameLength, "x:400x300", "x:400x300:5", 360),
    ).toBe(sameLength);

    // Resized container -> stores new length.
    const resized = reduceMeasuredAxisLength(
      sameLength,
      "x:800x300",
      "x:800x300:5",
      710,
    );
    expect(resized).toEqual({
      containerKey: "x:800x300",
      measureKey: "x:800x300:5",
      axisLength: 710,
    });

    // Switched axis orientation -> stores new length.
    const switchedAxis = reduceMeasuredAxisLength(
      resized,
      "y:450x300",
      "y:450x300:5",
      220,
    );
    expect(switchedAxis).toEqual({
      containerKey: "y:450x300",
      measureKey: "y:450x300:5",
      axisLength: 220,
    });
  });
});
