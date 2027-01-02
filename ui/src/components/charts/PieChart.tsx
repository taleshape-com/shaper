// SPDX-License-Identifier: MPL-2.0

import type { PieSeriesOption } from "echarts/charts";
import type { ECharts } from "echarts/core";
import React, { useCallback, useRef } from "react";
import { useChartExport } from "../../contexts/ChartExportContext";
import { DarkModeContext } from "../../contexts/DarkModeContext";
import { useDateFormats } from "../../contexts/DateFormatContext";
import {
  CHART_EXPORT_SIZES,
  constructCategoryColors,
  getChartFont,
  getDisplayFont,
  getThemeColors,
  toSingleLine,
} from "../../lib/chartUtils";
import { echartsEncode, formatValue } from "../../lib/render";
import { safeColor } from "../../lib/safeColor";
import { translate } from "../../lib/translate";
import type { Column } from "../../lib/types";
import { cx } from "../../lib/utils";
import { EChart } from "./EChart";

const chartPadding = 16;

interface PieChartProps extends React.HTMLAttributes<HTMLDivElement> {
  chartId: string;
  label?: string;
  subtitle?: string;
  data: { name: string; value: number; color?: string }[];
  extraDataByName: Record<string, Record<string, any>>;
  valueType: Column["type"];
  valueColumnName?: string;
  valueFormatter: (value: number) => string;
  isDonut?: boolean;
}

const PieChart = (props: PieChartProps) => {
  const {
    data,
    extraDataByName,
    valueFormatter,
    className,
    chartId,
    label,
    subtitle,
    isDonut = false,
    valueColumnName,
    valueType,
    ...other
  } = props;

  const chartRef = useRef<ECharts | null>(null);
  const [chartWidth, setChartWidth] = React.useState(450);
  const [chartHeight, setChartHeight] = React.useState(300);
  const [fontsReadyCount, setFontsReadyCount] = React.useState(0);
  const { isDarkMode } = React.useContext(DarkModeContext);
  const dateFormats = useDateFormats();
  const isPercent = valueType === "percent";
  const otherLabel = translate("Other");
  const breakdownLabel = translate("Breakdown");

  const buildChartOptions = React.useCallback(
    (chartWidth: number, chartHeight: number) => {
      void fontsReadyCount;
      const theme = getThemeColors(isDarkMode, chartId);
      const chartFont = getChartFont(chartId);
      const displayFont = getDisplayFont(chartId);

      const cleanData = data.map((d) => ({
        ...d,
        name: toSingleLine(d.name),
      }));
      const cleanValueColumnName = toSingleLine(valueColumnName);
      const cleanOtherLabel = toSingleLine(otherLabel);

      const categories = cleanData.map((d) => d.name);
      const colorsByCategory: Record<string, string> = {};
      cleanData.forEach((d) => {
        if (d.color) colorsByCategory[d.name] = d.color;
      });
      const categoryColors = constructCategoryColors(
        categories,
        colorsByCategory,
        isDarkMode,
      );

      let labelTopOffset = label
        ? 40 + 15 * (Math.ceil(label.length / (0.125 * chartWidth)) - 1)
        : 25;
      if (subtitle) {
        const subtitleLines = Math.max(
          1,
          Math.ceil(subtitle.length / (0.15 * chartWidth)),
        );
        if (label) {
          labelTopOffset += 4 + subtitleLines * 16;
        } else {
          labelTopOffset = 25 + subtitleLines * 16;
        }
      }

      // Calculate center position to account for title
      const availableHeight = chartHeight - labelTopOffset - chartPadding * 2;
      const centerY = labelTopOffset + chartPadding + availableHeight * 0.5;
      const radius = Math.min(Math.min(chartWidth, availableHeight), 800) * 0.4;
      const rawTotalValue = cleanData.reduce((acc, d) => acc + d.value, 0);
      const totalValue =
        isPercent && Math.abs(rawTotalValue - 1) <= 1e-5
          ? 1
          : parseFloat(rawTotalValue.toPrecision(15));

      const series: PieSeriesOption = {
        type: "pie",
        radius: isDonut ? [radius * 0.66, radius] : radius,
        center: ["50%", centerY],
        data: cleanData.map((d) => ({
          name: d.name,
          value: d.value,
          itemStyle: {
            color: categoryColors.get(d.name),
          },
        })),
        label: {
          show: chartWidth > 350 && cleanData.length <= 10,
          fontFamily: chartFont,
          color: theme.textColorSecondary,
          fontSize: 12,
          fontWeight: 400,
          formatter: (params: any) => toSingleLine(params.name),
        },
        itemStyle: {
          borderRadius: 2,
          borderColor: theme.backgroundColorSecondary,
          borderWidth: isDonut ? 2 : 1.5,
        },
        animationDelay: 100,
        animationDelayUpdate: 100,
        minAngle: 1,
        endAngle: isPercent && totalValue < 1 ? totalValue * -360 + 90 : "auto",
        cursor: "crosshair",
      };

      const titles: any[] = [
        {
          text: label,
          textStyle: {
            fontSize: 15,
            lineHeight: 15,
            fontFamily: displayFont,
            fontWeight: 600,
            color: theme.textColor,
            width: chartWidth - 10 - 2 * chartPadding,
            overflow: "break",
          },
          subtext: subtitle,
          subtextStyle: {
            fontSize: 12,
            lineHeight: 14,
            fontFamily: chartFont,
            color: theme.textColorSecondary,
            width: chartWidth - 10 - 2 * chartPadding,
            overflow: "break",
          },
          itemGap: 4,
          left: chartPadding,
          top: chartPadding,
        },
      ];

      if (isDonut) {
        const formattedTotal = valueFormatter(totalValue);
        if (formattedTotal.length < 10 && !(isPercent && totalValue === 1)) {
          titles.push({
            text: `{val|${formattedTotal}}${cleanData.length > 1 ? `\n{label|${translate("TOTAL")}}` : ""}`,
            left: "center",
            top: centerY * 0.96,
            textStyle: {
              rich: {
                val: {
                  fontSize: 20,
                  fontWeight: 600,
                  fontFamily: displayFont,
                  color: theme.textColor,
                  lineHeight: 24,
                },
                label: {
                  fontSize: 12,
                  fontWeight: 400,
                  fontFamily: chartFont,
                  color: theme.textColorSecondary,
                  lineHeight: 12,
                },
              },
            },
            textVerticalAlign: "middle",
          });
        }
      }

      return {
        title: titles,
        tooltip: {
          trigger: "item",
          confine: true,
          backgroundColor: undefined,
          borderColor: theme.borderColor,
          className: "bg-cbg dark:bg-dbg",
          textStyle: {
            fontFamily: chartFont,
            color: theme.textColor,
          },
          formatter: (params: any) => {
            const percentage = params.percent.toFixed(1);
            const cleanParamName = toSingleLine(params.name);
            let tooltipContent = `<div class="text-sm">
            <div class="flex items-center space-x-2">
              <span class="inline-block size-2 rounded-xs" style="background-color: ${safeColor(params.color)}"></span>
              <span class="font-medium">${echartsEncode(cleanParamName)}</span>
            </div>`;

            // Show value with its column name if available
            const formattedValue = echartsEncode(valueFormatter(params.value));
            if (cleanValueColumnName) {
              const v =
                cleanData.length < 2 ? "" : echartsEncode(cleanValueColumnName);
              tooltipContent += `<div class="mt-1 flex justify-between space-x-2">
              <span class="font-medium">${v}</span>
              <span>${formattedValue} ${isPercent ? "" : `(${percentage}%)`}</span>
            </div>`;
            } else {
              tooltipContent += `<div class="mt-1">${formattedValue} (${percentage}%)</div>`;
            }

            // Handle "Other" category specially - show individual values
            if (
              cleanParamName === cleanOtherLabel ||
              params.name === otherLabel
            ) {
              const otherData =
                extraDataByName[cleanParamName] ?? extraDataByName[params.name];
              if (otherData) {
                tooltipContent += '<div class="mt-2">';
                tooltipContent += `<div class="font-medium mb-1">${echartsEncode(breakdownLabel)}:</div>`;
                Object.entries(otherData).forEach(([key, valueData]) => {
                  if (Array.isArray(valueData) && valueData.length >= 2) {
                    const [value, columnType] = valueData;
                    tooltipContent += `<div class="flex justify-between space-x-2">
                    <span>${echartsEncode(key)}</span>
                    <span>${echartsEncode(formatValue(value, columnType, true, undefined, dateFormats))}</span>
                  </div>`;
                  } else {
                    tooltipContent += `<div class="flex justify-between space-x-2">
                    <span>${echartsEncode(key)}</span>
                    <span>${echartsEncode(valueData)}</span>
                  </div>`;
                  }
                });
                tooltipContent += "</div>";
              }
            } else {
              // Add extra data for non-"Other" categories
              const extraData =
                extraDataByName[cleanParamName] ??
                extraDataByName[params.name] ??
                extraDataByName[
                  data.find((d) => toSingleLine(d.name) === cleanParamName)
                    ?.name ?? ""
                ];
              if (extraData) {
                tooltipContent += '<div class="mt-2">';
                Object.entries(extraData).forEach(([key, valueData]) => {
                  if (Array.isArray(valueData) && valueData.length >= 2) {
                    const [value, columnType] = valueData;
                    tooltipContent += `<div class="flex justify-between space-x-2">
                    <span class="font-medium">${echartsEncode(key)}</span>
                    <span>${echartsEncode(formatValue(value, columnType, true, undefined, dateFormats))}</span>
                  </div>`;
                  } else {
                    tooltipContent += `<div class="flex justify-between space-x-2">
                    <span class="font-medium">${echartsEncode(key)}</span>
                    <span>${echartsEncode(valueData)}</span>
                  </div>`;
                  }
                });
                tooltipContent += "</div>";
              }
            }

            tooltipContent += "</div>";
            return tooltipContent;
          },
        },
        series: [series],
      };
    },
    [
      data,
      isDarkMode,
      label,
      subtitle,
      valueFormatter,
      isDonut,
      extraDataByName,
      valueColumnName,
      otherLabel,
      breakdownLabel,
      isPercent,
      chartId,
      dateFormats,
      fontsReadyCount,
    ],
  );

  const chartOptions = React.useMemo(
    () => buildChartOptions(chartWidth, chartHeight),
    [buildChartOptions, chartWidth, chartHeight],
  );

  const exportConfig = React.useMemo(
    () => ({
      ...CHART_EXPORT_SIZES.compact,
      buildOption: buildChartOptions,
    }),
    [buildChartOptions],
  );

  useChartExport(chartId, exportConfig);

  const handleChartReady = useCallback((chart: ECharts) => {
    chartRef.current = chart;
    setChartWidth(chart.getWidth());
    setChartHeight(chart.getHeight());
  }, []);

  const handleChartResize = useCallback((chart: ECharts) => {
    setChartWidth(chart.getWidth());
    setChartHeight(chart.getHeight());
  }, []);

  const handleFontsReady = useCallback(() => {
    setFontsReadyCount((c) => c + 1);
  }, []);

  return (
    <div
      className={cx(
        "h-full w-full relative select-none overflow-hidden",
        className,
      )}
      {...other}
    >
      <EChart
        className="relative h-full w-full"
        option={chartOptions}
        onChartReady={handleChartReady}
        onResize={handleChartResize}
        onFontsReady={handleFontsReady}
        data-chart-id={chartId}
      />
    </div>
  );
};

PieChart.displayName = "PieChart";

export { PieChart, type PieChartProps };
