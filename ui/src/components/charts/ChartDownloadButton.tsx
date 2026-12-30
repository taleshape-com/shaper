// SPDX-License-Identifier: MPL-2.0

import React from "react";
import * as echarts from "echarts/core";
import type { ECharts } from "echarts/core";
import { RiDownload2Line } from "@remixicon/react";
import { downloadChartAsImage } from "../../lib/chartUtils";
import { cx } from "../../lib/utils";
import { translate } from "../../lib/translate";
import { DarkModeContext } from "../../contexts/DarkModeContext";
import { ChartExportContext } from "../../contexts/ChartExportContext";

interface ChartDownloadButtonProps {
  chartId: string;
  label?: string;
  className?: string;
  id?: string;
}

export const ChartDownloadButton: React.FC<ChartDownloadButtonProps> = ({
  chartId,
  label,
  className,
  id,
}) => {
  const { isDarkMode } = React.useContext(DarkModeContext);
  const { getChartExport } = React.useContext(ChartExportContext);
  const handleDownload = React.useCallback(async () => {
    let chart: ECharts | null = null;
    const chartElement = document.querySelector(`[data-chart-id="${chartId}"]`) as HTMLElement;
    if (chartElement) {
      const instances = echarts.getInstanceByDom(chartElement);
      if (instances) {
        chart = instances;
      }
    }
    if (chart) {
      const exportConfig = getChartExport(chartId);
      await downloadChartAsImage(chart, isDarkMode, chartId, label, exportConfig);
      return;
    }
    console.warn(`Could not find chart element with id: ${chartId}`);
  }, [chartId, label, isDarkMode, getChartExport]);

  return (
    <div className="absolute inset-0 pointer-events-none print:hidden">
      <button
        className={cx(
          "shaper-chart-download-button",
          "absolute top-2 right-2 z-50",
          "p-1.5 rounded-md",
          "bg-cbg dark:bg-dbg",
          "border border-cb dark:border-db",
          "text-ctext dark:text-dtext",
          "hover:bg-cbgs dark:hover:bg-dbgs",
          "transition-all duration-100",
          "opacity-0 group-hover:opacity-100",
          "focus:outline-hidden focus:ring-2 focus:ring-cprimary dark:focus:ring-dprimary",
          "pointer-events-auto",
          className,
        )}
        onClick={(e) => {
          e.preventDefault();
          e.stopPropagation();
          handleDownload();
        }}
        title={translate("Save as image")}
        id={id}
      >
        <RiDownload2Line className="size-4" />
      </button>
    </div>
  );
};
