// SPDX-License-Identifier: MPL-2.0

import type { ECharts } from "echarts/core";
import React, { useCallback, useRef } from "react";
import { useChartExport } from "../../contexts/ChartExportContext";
import { DarkModeContext } from "../../contexts/DarkModeContext";
import { useDateFormats } from "../../contexts/DateFormatContext";
import {
  AvailableEChartsColors,
  CHART_EXPORT_SIZES,
  getChartFont,
  getDisplayFont,
  getEChartsColor,
  getThemeColors,
  toSingleLine,
} from "../../lib/chartUtils";
import { formatValue } from "../../lib/render";
import type { Column, ContentSection, GaugeCategory } from "../../lib/types";
import { EChart } from "../charts/EChart";

type DashboardGaugeProps = {
  chartId: string;
  headers: Column[];
  data: ContentSection["queries"][number]["rows"];
  gaugeCategories: GaugeCategory[];
  label?: string;
  subtitle?: string;
};

const chartPadding = 16;

const DashboardGauge: React.FC<DashboardGaugeProps> = ({
  chartId,
  headers,
  data,
  gaugeCategories,
  label,
  subtitle,
}) => {
  const chartRef = useRef<ECharts | null>(null);
  const { isDarkMode } = React.useContext(DarkModeContext);
  const dateFormats = useDateFormats();
  const [chartSize, setChartSize] = React.useState<{
    width: number;
    height: number;
  }>({ width: 0, height: 0 });
  const [fontsReadyCount, setFontsReadyCount] = React.useState(0);

  const buildChartOptions = React.useCallback(
    (width: number, height: number) => {
      void fontsReadyCount;
      const chartSize = { width, height };
      const theme = getThemeColors(isDarkMode, chartId);
      const chartFont = getChartFont(chartId);
      const displayFont = getDisplayFont(chartId);

      // Find the value column
      const valueIndex = headers.findIndex((h) => h.tag === "value");
      const valueHeader = headers[valueIndex];
      const value = data.length > 0 ? data[0][valueIndex] : 0;

      const gaugeCategoriesWithColor = gaugeCategories.map((cat, i) => {
        let color = cat.color;
        if (!color) {
          color = theme.borderColor;
          if (i > 0) {
            const colorKey =
              AvailableEChartsColors[i + (1 % AvailableEChartsColors.length)];
            color = getEChartsColor(colorKey, isDarkMode);
          }
        }
        return {
          ...cat,
          label: toSingleLine(cat.label),
          color,
        };
      });

      // Calculate all unique boundary values (from and to)
      const boundaryValues = Array.from(
        new Set([
          ...gaugeCategoriesWithColor.map((cat) => cat.from),
          ...gaugeCategoriesWithColor.map((cat) => cat.to),
        ]),
      ).sort((a, b) => a - b);

      // Calculate min/max and boundaries
      const min = boundaryValues[0];
      const max = boundaryValues[boundaryValues.length - 1];

      // Color stops for axisLine
      const colorStops = gaugeCategoriesWithColor.map((cat) => [
        (cat.to - min) / (max - min),
        cat.color!,
      ]) as [number, string][];

      // Helper to check if a value is a boundary (with float tolerance)
      function isBoundary(val: number) {
        return boundaryValues.some((b) => Math.abs(b - val) < 1e-6);
      }

      // axisLabel formatter: only show value at boundaries
      function valueLabelFormatter(v: number) {
        return isBoundary(v)
          ? toSingleLine(
              formatValue(
                v,
                valueHeader.type,
                true,
                undefined,
                dateFormats,
              ).toString(),
            )
          : "";
      }

      // Helper to calculate GCD
      function gcd(a: number, b: number): number {
        return b === 0 ? a : gcd(b, a % b);
      }

      // Calculate GCD of all differences between consecutive boundaries
      const diffs = [];
      for (let i = 1; i < boundaryValues.length; i++) {
        diffs.push(boundaryValues[i] - boundaryValues[i - 1]);
      }
      const boundaryGCD = diffs.reduce((acc, val) => gcd(acc, val));
      const splitNumber = Math.min((max - min) / boundaryGCD, 1000);

      const centerValues = diffs.map((d, i) => {
        return boundaryValues[i] + d / 2;
      });

      const labelTopOffset = label
        ? 20 + 15 * (Math.ceil(label.length / (0.125 * chartSize.width)) - 1)
        : 15;

      const radius =
        Math.min(Math.min(chartSize.width, chartSize.height), 800) * 0.5;
      const centerPx = [chartSize.width / 2, chartSize.height / 2 + radius / 2];

      const baseSeries = {
        type: "gauge" as const,
        min,
        max,
        axisTick: {
          show: false,
        },
        splitLine: {
          show: false,
        },
        title: {
          show: false,
        },
        data: [
          {
            value: typeof value === "number" ? value : Number(value),
            name: label || valueHeader?.name || "",
          },
        ],
        startAngle: 180,
        endAngle: 0,
        center: [centerPx[0], centerPx[1] + labelTopOffset],
        radius,
      };

      // Using custom graphics to draw labels since with axisLabel we cannot control the individual alignment to ensure they don't overlap with the bar
      const graphics =
        chartSize.width > 0 && chartSize.height > 0
          ? centerValues.map((v, i) => {
              const relative = (v - min) / (max - min);
              const angle = Math.PI - relative * Math.PI; // 180° to 0°
              const x = centerPx[0] + (radius + 11) * Math.cos(angle);
              const y =
                centerPx[1] - (radius + 11) * Math.sin(angle) + labelTopOffset;
              return {
                type: "text",
                x,
                y,
                style: {
                  text: gaugeCategoriesWithColor[i].label ?? "",
                  fill: theme.textColorSecondary,
                  font: `400 12px ${chartFont}`,
                  textAlign:
                    relative < 0.4
                      ? "right"
                      : relative > 0.6
                        ? "left"
                        : "center",
                  textVerticalAlign: "middle",
                },
                z: 100,
                cursor: "default",
              };
            })
          : [];

      const barWidth =
        chartSize.width > 340 && chartSize.height > 340 ? 50 : 42;
      const pointerOffset = barWidth - radius;

      return {
        title: {
          text: label,
          textStyle: {
            fontSize: 15,
            lineHeight: 15,
            fontFamily: displayFont,
            fontWeight: 600,
            color: theme.textColor,
            width: chartSize.width - 10 - 2 * chartPadding,
            overflow: "break",
          },
          subtext: subtitle,
          subtextStyle: {
            fontSize: 12,
            lineHeight: 14,
            fontFamily: chartFont,
            color: theme.textColorSecondary,
            width: chartSize.width - 10 - 2 * chartPadding,
            overflow: "break",
          },
          itemGap: 4,
          left: chartPadding,
          top: chartPadding,
        },
        series: [
          {
            ...baseSeries,
            splitNumber,
            // Avoids cursor:pointer on pointer hover. Need to change if we ever want to make the gauge interactive
            silent: true,
            axisLine: {
              lineStyle: {
                width: barWidth,
                color: colorStops,
              },
            },
            axisLabel: {
              distance:
                chartSize.width > 340 && chartSize.height > 340 ? 38 : 28,
              color: theme.textColorSecondary,
              fontSize: 12,
              fontFamily: chartFont,
              formatter: valueLabelFormatter,
            },
            progress: {
              show: gaugeCategories.length < 2,
              width: barWidth,
              itemStyle: {
                color: theme.primaryColor,
              },
            },
            pointer: {
              show: gaugeCategories.length >= 2,
              icon: "triangle",
              length: 14,
              width: 12,
              offsetCenter: [0, pointerOffset],
              itemStyle: {
                color: theme.textColor,
                shadowColor: theme.backgroundColorSecondary,
                shadowBlur: 2,
              },
            },
            detail: {
              valueAnimation: false,
              fontSize:
                chartSize.width > 340 && chartSize.height > 340 ? 30 : 24,
              fontFamily: chartFont,
              offsetCenter: [0, "-18%"],
              color: theme.textColor,
              fontWeight: 500,
              formatter: (v: number) =>
                formatValue(
                  v,
                  valueHeader.type,
                  true,
                  undefined,
                  dateFormats,
                ).toString(),
            },
          },
        ],
        graphic: graphics,
      };
    },
    [
      data,
      isDarkMode,
      gaugeCategories,
      headers,
      label,
      subtitle,
      chartId,
      dateFormats,
      fontsReadyCount,
    ],
  );

  const chartOptions = React.useMemo(
    () => buildChartOptions(chartSize.width, chartSize.height),
    [buildChartOptions, chartSize.width, chartSize.height],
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
    setChartSize({ width: chart.getWidth(), height: chart.getHeight() });
  }, []);

  const handleChartResize = useCallback((chart: ECharts) => {
    setChartSize({ width: chart.getWidth(), height: chart.getHeight() });
  }, []);

  const handleFontsReady = useCallback(() => {
    setFontsReadyCount((c) => c + 1);
  }, []);

  return (
    <div className="w-full h-full min-h-[240px] relative select-none overflow-hidden">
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

export default DashboardGauge;
