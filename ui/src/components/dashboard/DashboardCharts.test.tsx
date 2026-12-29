// SPDX-License-Identifier: MPL-2.0
// @vitest-environment happy-dom

import { describe, it, expect, vi, afterEach } from "vitest";
import { render, cleanup } from "@testing-library/react";

const capturedBarProps: any[] = [];
const capturedLineProps: any[] = [];
const capturedScatterProps: any[] = [];

vi.mock("../charts/BarChart", () => ({
  BarChart: (props: any) => {
    capturedBarProps.push(props);
    return null;
  },
}));

vi.mock("../charts/LineChart", () => ({
  LineChart: (props: any) => {
    capturedLineProps.push(props);
    return null;
  },
}));

vi.mock("../charts/Scatterplot", () => ({
  Scatterplot: (props: any) => {
    capturedScatterProps.push(props);
    return null;
  },
}));

import DashboardBarChart from "./DashboardBarChart";
import DashboardLineChart from "./DashboardLineChart";
import DashboardScatterplot from "./DashboardScatterplot";

describe("Dashboard charts with unnamed #tag columns", () => {
  afterEach(() => {
    cleanup();
    capturedBarProps.length = 0;
    capturedLineProps.length = 0;
    capturedScatterProps.length = 0;
  });

  it("preserves both index and value when #xaxis and #barchart have empty names", () => {
    render(
      <DashboardBarChart
        chartId="bar-1"
        minTimeValue={0}
        maxTimeValue={0}
        headers={[
          { name: "", type: "string", nullable: false, tag: "index" },
          { name: "", type: "number", nullable: false, tag: "value" },
        ]}
        data={[
          ["Mon", 10],
          ["Tue", 20],
        ]}
      />,
    );
    expect(capturedBarProps).toHaveLength(1);
    const props = capturedBarProps[0];
    expect(props.xAxisLabel).toBe("");
    expect(props.yAxisLabel).toBe("");
    expect(props.index).not.toBe(props.categories[0]);
    expect(props.data).toEqual([
      { [props.index]: "Mon", [props.categories[0]]: 10 },
      { [props.index]: "Tue", [props.categories[0]]: 20 },
    ]);
  });

  it("preserves both index and value when #xaxis and #linechart have empty names", () => {
    render(
      <DashboardLineChart
        chartId="line-1"
        minTimeValue={0}
        maxTimeValue={0}
        headers={[
          { name: "", type: "number", nullable: false, tag: "index" },
          { name: "", type: "number", nullable: false, tag: "value" },
        ]}
        data={[
          [1, 100],
          [2, 200],
        ]}
      />,
    );
    expect(capturedLineProps).toHaveLength(1);
    const props = capturedLineProps[0];
    expect(props.xAxisLabel).toBe("");
    expect(props.yAxisLabel).toBe("");
    expect(props.index).not.toBe(props.categories[0]);
    expect(props.data).toEqual([
      { [props.index]: 1, [props.categories[0]]: 100 },
      { [props.index]: 2, [props.categories[0]]: 200 },
    ]);
  });

  it("preserves both index and value when #xaxis and #scatterplot have empty names", () => {
    render(
      <DashboardScatterplot
        chartId="scatter-1"
        minTimeValue={0}
        maxTimeValue={0}
        headers={[
          { name: "", type: "number", nullable: false, tag: "index" },
          { name: "", type: "number", nullable: false, tag: "value" },
        ]}
        data={[
          [5, 50],
          [6, 60],
        ]}
      />,
    );
    expect(capturedScatterProps).toHaveLength(1);
    const props = capturedScatterProps[0];
    expect(props.xAxisLabel).toBe("");
    expect(props.yAxisLabel).toBe("");
    expect(props.index).not.toBe(props.categories[0]);
    expect(props.data).toEqual([
      { [props.index]: 5, [props.categories[0]]: 50 },
      { [props.index]: 6, [props.categories[0]]: 60 },
    ]);
  });
});
