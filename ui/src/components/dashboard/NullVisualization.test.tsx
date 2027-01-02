// SPDX-License-Identifier: MPL-2.0
// @vitest-environment happy-dom

import { describe, it, expect, afterEach, vi } from "vitest";
import { render, cleanup, fireEvent } from "@testing-library/react";
import DashboardTable, { PivotedTable } from "./DashboardTable";
import DashboardValue from "./DashboardValue";
import DashboardGauge from "./DashboardGauge";
import DashboardBarChart from "./DashboardBarChart";
import DashboardLineChart from "./DashboardLineChart";
import DashboardScatterplot from "./DashboardScatterplot";
import DashboardBoxplot from "./DashboardBoxplot";
import DashboardPieChart from "./DashboardPieChart";
import DashboardDropdown from "./DashboardDropdown";
import DashboardDropdownMulti from "./DashboardDropdownMulti";
import type { Column } from "../../lib/types";
import { NULL_DISPLAY, NULL_TOOLTIP_HTML } from "../../lib/render";

let capturedOption: any = null;
vi.mock("../charts/EChart", () => ({
  EChart: ({ option }: { option: any }) => {
    capturedOption = option;
    return <div data-testid="mock-echart" />;
  },
}));

describe("NULL visualization in dashboard components", () => {
  afterEach(() => {
    cleanup();
    capturedOption = null;
  });

  describe("DashboardTable", () => {
    it("renders .shaper-null em-dash for NULL cells while keeping empty strings blank and 0 as 0", () => {
      const headers: Column[] = [
        { name: "Name", type: "string", nullable: true, tag: "" },
        { name: "Amount", type: "number", nullable: true, tag: "" },
        { name: "Trend", type: "number", nullable: true, tag: "trend" },
      ];
      const data = [
        [null, 0, null],
        ["", null, 1],
        ["Alice", 42, 1.5],
      ];

      const { container } = render(<DashboardTable headers={headers} data={data} />);
      const rows = container.querySelectorAll("tbody tr");
      expect(rows).toHaveLength(3);

      // Row 0: Name=null -> .shaper-null, Amount=0 -> "0", Trend=null -> .shaper-null
      const row0Cells = rows[0].querySelectorAll("td");
      const nameNull = row0Cells[0].querySelector(".shaper-null");
      expect(nameNull).not.toBeNull();
      expect(nameNull?.textContent).toBe(NULL_DISPLAY);
      expect(nameNull?.getAttribute("role")).toBe("img");
      expect(nameNull?.getAttribute("aria-label")).toBe("null");

      expect(row0Cells[1].querySelector(".shaper-null")).toBeNull();
      expect(row0Cells[1].textContent).toBe("0");

      const trendNull = row0Cells[2].querySelector(".shaper-null");
      expect(trendNull).not.toBeNull();
      expect(trendNull?.textContent).toBe(NULL_DISPLAY);

      // Row 1: Name="" -> blank (no .shaper-null), Amount=null -> .shaper-null, Trend=1 (0%) -> "-"
      const row1Cells = rows[1].querySelectorAll("td");
      expect(row1Cells[0].querySelector(".shaper-null")).toBeNull();
      expect(row1Cells[0].textContent).toBe("");

      const amountNull = row1Cells[1].querySelector(".shaper-null");
      expect(amountNull).not.toBeNull();
      expect(amountNull?.textContent).toBe(NULL_DISPLAY);

      expect(row1Cells[2].querySelector(".shaper-null")).toBeNull();
      expect(row1Cells[2].textContent).toBe("-");
    });
  });

  describe("PivotedTable", () => {
    it("renders .shaper-null for null object properties", () => {
      const { container } = render(
        <PivotedTable
          entries={[
            ["id", 7],
            ["notes", null],
            ["empty", ""],
          ]}
        />,
      );
      const rows = container.querySelectorAll("tbody tr");
      expect(rows).toHaveLength(3);
      expect(rows[0].querySelector("td")?.textContent).toBe("7");
      const notesNull = rows[1].querySelector("td .shaper-null");
      expect(notesNull).not.toBeNull();
      expect(notesNull?.textContent).toBe(NULL_DISPLAY);
      expect(rows[2].querySelector("td .shaper-null")).toBeNull();
      expect(rows[2].querySelector("td")?.textContent).toBe("");
    });
  });

  describe("DashboardValue", () => {
    it("renders .shaper-null when query returns zero rows", () => {
      const headers: Column[] = [
        { name: "Revenue", type: "number", nullable: true, tag: "value" },
      ];
      const { container } = render(<DashboardValue headers={headers} data={[]} />);
      const nullEl = container.querySelector(".shaper-null");
      expect(nullEl).not.toBeNull();
      expect(nullEl?.textContent).toBe(NULL_DISPLAY);
    });

    it("renders .shaper-null for NULL primary value while preserving label and compare value", () => {
      const headers: Column[] = [
        { name: "Revenue", type: "number", nullable: true, tag: "value" },
        { name: "Previous", type: "number", nullable: true, tag: "compare" },
      ];
      const { container } = render(<DashboardValue headers={headers} data={[[null, 100]]} />);
      const nullEl = container.querySelector(".shaper-null");
      expect(nullEl).not.toBeNull();
      expect(nullEl?.textContent).toBe(NULL_DISPLAY);
      expect(container.textContent).toContain("Revenue");
      expect(container.textContent).toContain("Previous:");
      expect(container.textContent).toContain("100");
    });

    it("renders .shaper-null for NULL compare value", () => {
      const headers: Column[] = [
        { name: "Revenue", type: "number", nullable: true, tag: "value" },
        { name: "Previous", type: "number", nullable: true, tag: "compare" },
      ];
      const { container } = render(<DashboardValue headers={headers} data={[[100, null]]} />);
      expect(container.textContent).toContain("100");
      expect(container.textContent).toContain("Previous:");
      const nullEl = container.querySelector(".shaper-null");
      expect(nullEl).not.toBeNull();
      expect(nullEl?.textContent).toBe(NULL_DISPLAY);
    });

    it("does not render .shaper-null for empty string values", () => {
      const headers: Column[] = [
        { name: "Note", type: "string", nullable: true, tag: "small" },
      ];
      const { container } = render(<DashboardValue headers={headers} data={[[""]]} />);
      expect(container.querySelector(".shaper-null")).toBeNull();
    });
  });

  describe("DashboardGauge", () => {
    const headers: Column[] = [
      { name: "Score", type: "number", nullable: true, tag: "value" },
    ];
    const twoCategories = [
      { from: 0, to: 50, label: "Low" },
      { from: 50, to: 100, label: "High" },
    ];
    const oneCategory = [{ from: 0, to: 100, label: "Score" }];

    it("hides pointer/progress and displays em-dash when value is NULL, empty, whitespace, NaN, or Infinity", () => {
      for (const testData of [[[null]], [], [[""]], [["   "]], [[NaN]], [[Infinity]]]) {
        capturedOption = null;
        const { unmount } = render(
          <DashboardGauge
            chartId="gauge-null"
            headers={headers}
            data={testData}
            gaugeCategories={twoCategories}
          />,
        );
        const series = capturedOption.series[0];
        expect(series.pointer.show).toBe(false);
        expect(series.progress.show).toBe(false);
        expect(series.detail.formatter(0)).toBe(NULL_DISPLAY);
        unmount();
      }
    });

    it("hides progress for single-category gauge on NULL and shows it for 0", () => {
      const { unmount } = render(
        <DashboardGauge
          chartId="gauge-single-null"
          headers={headers}
          data={[[null]]}
          gaugeCategories={oneCategory}
        />,
      );
      expect(capturedOption.series[0].progress.show).toBe(false);
      expect(capturedOption.series[0].detail.formatter(0)).toBe(NULL_DISPLAY);
      unmount();

      render(
        <DashboardGauge
          chartId="gauge-single-zero"
          headers={headers}
          data={[[0]]}
          gaugeCategories={oneCategory}
        />,
      );
      expect(capturedOption.series[0].progress.show).toBe(true);
      expect(capturedOption.series[0].detail.formatter(0)).toBe("0");
    });

    it("shows pointer and formatted value when value is 0", () => {
      render(
        <DashboardGauge
          chartId="gauge-zero"
          headers={headers}
          data={[[0]]}
          gaugeCategories={twoCategories}
        />,
      );
      const series = capturedOption.series[0];
      expect(series.pointer.show).toBe(true);
      expect(series.detail.formatter(0)).toBe("0");
    });
  });

  describe("Charts", () => {
    it("DashboardBarChart renders em-dash for NULL index/category, skips NULL values in stacked tooltip without crashing, and formats NULL extraData", () => {
      const headers: Column[] = [
        { name: "Region", type: "string", nullable: true, tag: "index" },
        { name: "Group", type: "string", nullable: true, tag: "category" },
        { name: "Sales", type: "number", nullable: true, tag: "value" },
        { name: "Note", type: "string", nullable: true, tag: "" },
        { name: "Active", type: "boolean", nullable: true, tag: "" },
      ];
      render(
        <DashboardBarChart
          chartId="bar-null"
          headers={headers}
          data={[
            [null, null, 10, null, false],
            [null, "B", null, "ok", true],
          ]}
          minTimeValue={0}
          maxTimeValue={0}
          stacked
        />,
      );

      expect(capturedOption.xAxis.data).toEqual([NULL_DISPLAY]);
      expect(capturedOption.series.map((s: any) => s.name)).toEqual([NULL_DISPLAY, "B"]);

      // Invoke tooltip formatter with a stacked bar where series B has "" (from formatCellValue(null))
      const html = capturedOption.tooltip.formatter([
        { axisDim: "x", axisValue: NULL_DISPLAY, seriesName: NULL_DISPLAY, value: 10, color: "#4c68bf" },
        { axisDim: "x", axisValue: NULL_DISPLAY, seriesName: "B", value: "", color: "#7ca7d4" },
      ]);
      expect(html).toContain("10");
      expect(html).toContain(NULL_TOOLTIP_HTML);
      expect(html).toContain("NO");
      expect(html).not.toContain(">B<");
    });

    it("DashboardBarChart skips NULL percent indices and does not quote NULL struct indices", () => {
      const percentHeaders: Column[] = [
        { name: "Rate", type: "percent", nullable: true, tag: "index" },
        { name: "Count", type: "number", nullable: true, tag: "value" },
      ];
      const { unmount } = render(
        <DashboardBarChart
          chartId="bar-pct-null"
          headers={percentHeaders}
          data={[
            [null, 5],
            [0.5, 10],
          ]}
          minTimeValue={0}
          maxTimeValue={0}
        />,
      );
      expect(capturedOption.series[0].data).toEqual([[0.5, 10]]);
      unmount();

      const structHeaders: Column[] = [
        { name: "Meta", type: "struct", nullable: true, tag: "index" },
        { name: "Count", type: "number", nullable: true, tag: "value" },
      ];
      render(
        <DashboardBarChart
          chartId="bar-struct-null"
          headers={structHeaders}
          data={[[null, 5]]}
          minTimeValue={0}
          maxTimeValue={0}
        />,
      );
      expect(capturedOption.xAxis.axisLabel.formatter(NULL_DISPLAY)).toBe(NULL_DISPLAY);
    });

    it("DashboardLineChart handles NULL category, skips NULL values in tooltip, and formats NULL extraData", () => {
      const headers: Column[] = [
        { name: "Step", type: "string", nullable: true, tag: "index" },
        { name: "Series", type: "string", nullable: true, tag: "category" },
        { name: "Value", type: "number", nullable: true, tag: "value" },
        { name: "Info", type: "string", nullable: true, tag: "" },
      ];
      render(
        <DashboardLineChart
          chartId="line-null"
          headers={headers}
          data={[
            [null, null, 20, null],
            [null, "S2", null, "present"],
          ]}
          minTimeValue={0}
          maxTimeValue={0}
        />,
      );
      expect(capturedOption.xAxis.data).toEqual([NULL_DISPLAY]);
      expect(capturedOption.legend.data).toEqual([NULL_DISPLAY, "S2"]);
      const html = capturedOption.tooltip.formatter([
        { axisDim: "x", axisValue: NULL_DISPLAY, seriesName: NULL_DISPLAY, value: 20, color: "#4c68bf" },
        { axisDim: "x", axisValue: NULL_DISPLAY, seriesName: "S2", value: "", color: "#7ca7d4" },
      ]);
      expect(html).toContain(NULL_TOOLTIP_HTML);
      expect(html).not.toContain(">S2<");
    });

    it("DashboardScatterplot handles NULL category and skips NULL values in tooltip", () => {
      const headers: Column[] = [
        { name: "Bucket", type: "string", nullable: true, tag: "index" },
        { name: "Group", type: "string", nullable: true, tag: "category" },
        { name: "Value", type: "number", nullable: true, tag: "value" },
        { name: "Detail", type: "string", nullable: true, tag: "" },
      ];
      render(
        <DashboardScatterplot
          chartId="scatter-null"
          headers={headers}
          data={[
            [null, null, 15, null],
            [null, "G2", null, "x"],
          ]}
          minTimeValue={0}
          maxTimeValue={0}
        />,
      );
      expect(capturedOption.legend.data).toEqual([NULL_DISPLAY, "G2"]);
      const html = capturedOption.tooltip.formatter([
        { axisDim: "x", axisValue: NULL_DISPLAY, seriesName: NULL_DISPLAY, value: 15, color: "#4c68bf" },
        { axisDim: "x", axisValue: NULL_DISPLAY, seriesName: "G2", value: "", color: "#7ca7d4" },
      ]);
      expect(html).toContain(NULL_TOOLTIP_HTML);
      expect(html).not.toContain(">G2<");
    });

    it("DashboardBoxplot maps NULL index to em-dash and formats NULL extraData in tooltip", () => {
      const headers: Column[] = [
        { name: "Group", type: "string", nullable: true, tag: "index" },
        { name: "Dist", type: "object", nullable: true, tag: "value" },
        { name: "Note", type: "string", nullable: true, tag: "" },
      ];
      render(
        <DashboardBoxplot
          chartId="box-null"
          headers={headers}
          data={[
            [null, { min: 1, q1: 2, q2: 3, q3: 4, max: 5, outliers: [] }, null],
          ]}
        />,
      );
      expect(capturedOption.xAxis.data).toEqual([NULL_DISPLAY]);
      const html = capturedOption.tooltip.formatter({
        seriesId: "boxplot",
        axisDim: "x",
        name: NULL_DISPLAY,
        value: [0, 1, 2, 3, 4, 5],
      });
      expect(html).toContain(NULL_TOOLTIP_HTML);
    });

    it("DashboardPieChart maps NULL category to em-dash, skips NULL values, and formats NULL extraData", () => {
      const headers: Column[] = [
        { name: "Category", type: "string", nullable: true, tag: "category" },
        { name: "Amount", type: "number", nullable: true, tag: "value" },
        { name: "Note", type: "string", nullable: true, tag: "" },
      ];
      render(
        <DashboardPieChart
          chartId="pie-null"
          headers={headers}
          data={[
            [null, 50, null],
            ["Known", 50, "ok"],
            ["MissingVal", null, "ignored"],
          ]}
        />,
      );
      const sliceNames = capturedOption.series[0].data.map((d: any) => d.name);
      expect(sliceNames).toEqual([NULL_DISPLAY, "Known"]);

      const html = capturedOption.tooltip.formatter({
        name: NULL_DISPLAY,
        value: 50,
        percent: 50,
        color: "#4c68bf",
      });
      expect(html).toContain(NULL_TOOLTIP_HTML);
    });
  });

  describe("Dropdown filters", () => {
    it("DashboardDropdown renders .shaper-null for NULL option and handles coexisting NULL and empty string without errors", () => {
      const errorSpy = vi.spyOn(console, "error").mockImplementation(() => {});
      const headers: Column[] = [
        { name: "status", type: "string", nullable: true, tag: "value" },
      ];
      const onChange = vi.fn();
      const { container } = render(
        <DashboardDropdown
          headers={headers}
          data={[[null], [""], ["open"]]}
          onChange={onChange}
          idPrefix="dd-"
        />,
      );
      const nullEl = container.querySelector(".shaper-null");
      expect(nullEl).not.toBeNull();
      expect(nullEl?.textContent).toBe(NULL_DISPLAY);
      expect(errorSpy).not.toHaveBeenCalled();
      errorSpy.mockRestore();
    });

    it("DashboardDropdownMulti renders .shaper-null for NULL option and deduplicates allValues when NULL and empty string coexist", () => {
      const errorSpy = vi.spyOn(console, "error").mockImplementation(() => {});
      const headers: Column[] = [
        { name: "status", type: "string", nullable: true, tag: "value" },
      ];
      const onChange = vi.fn();
      const { getByRole } = render(
        <DashboardDropdownMulti
          headers={headers}
          data={[[null], [""], ["open"]]}
          onChange={onChange}
          idPrefix="ddm-"
        />,
      );
      const trigger = getByRole("button");
      // allValues deduplicates null ("") and "" -> ["", "open"] (length 2)
      expect(trigger.textContent).toContain("(2)");
      fireEvent.pointerDown(trigger);
      expect(errorSpy).not.toHaveBeenCalled();
      errorSpy.mockRestore();
    });
  });
});
