// SPDX-License-Identifier: MPL-2.0

import type {
  BoxplotSeriesOption,
  LineSeriesOption,
  ScatterSeriesOption,
} from "echarts/charts";
import type { ECharts } from "echarts/core";
import React, { useCallback, useEffect, useRef } from "react";
import { useChartExport } from "../../contexts/ChartExportContext";
import { ChartHoverContext } from "../../contexts/ChartHoverContext";
import { DarkModeContext } from "../../contexts/DarkModeContext";
import { useDateFormats } from "../../contexts/DateFormatContext";
import {
  CHART_EXPORT_SIZES,
  extractMarkLineNumber,
  getCategoryLabelInterval,
  getCategoryXAxisLabelLayout,
  getCategoryXAxisNameGap,
  getChartFont,
  getDisplayFont,
  getMarkLineAxisBounds,
  getMarkLineLabelAlignment,
  getSyncedHoverIndex,
  getThemeColors,
  isCategoryLabelShown,
  measureCategoryAxisLength,
  measureTextWidth,
  toSingleLine,
} from "../../lib/chartUtils";
import { echartsEncode, formatValue } from "../../lib/render";
import { safeColor } from "../../lib/safeColor";
import { translate } from "../../lib/translate";
import { type Column, isDatableType, type MarkLine } from "../../lib/types";
import { cx } from "../../lib/utils";
import { EChart } from "./EChart";
import { useCategoryAxisLength } from "./useCategoryAxisLength";

interface BoxplotProps extends React.HTMLAttributes<HTMLDivElement> {
  chartId: string;
  label?: string;
  subtitle?: string;
  data: [number, number, number, number, number][];
  outliers: [number, number, Record<string, string> | null | undefined][];
  xData: string[];
  extraDataByIndexAxis: Record<string, Record<string, any>>;
  indexType: Column["type"];
  colorByIndex: Map<number, string>;
  valueFormatter: (value: number, shortFormat?: boolean | number) => string;
  indexFormatter: (
    value: number | string,
    shortFormat?: boolean | number,
  ) => string;
  xAxisLabel?: string;
  yAxisLabel?: string;
  markLines?: MarkLine[];
}

const chartPadding = 16;

const valueKeys = [
  "min" as const,
  "Q1" as const,
  "median" as const,
  "Q3" as const,
  "max" as const,
];

const Boxplot = (props: BoxplotProps) => {
  const {
    data,
    outliers,
    xData,
    extraDataByIndexAxis,
    colorByIndex,
    indexType,
    valueFormatter,
    indexFormatter,
    className,
    xAxisLabel,
    yAxisLabel,
    chartId,
    label,
    subtitle,
    markLines,
    ...other
  } = props;

  const chartRef = useRef<ECharts | null>(null);
  const [chartWidth, setChartWidth] = React.useState(450);
  const [chartHeight, setChartHeight] = React.useState(300);
  const [fontsReadyCount, setFontsReadyCount] = React.useState(0);

  const cleanXData = React.useMemo(() => {
    let result = xData.map(toSingleLine);
    if (markLines && markLines.length > 0) {
      const existingX = new Set(result);
      const missingX: string[] = [];
      for (const m of markLines) {
        if (!m.isYAxis) {
          const v = isDatableType(indexType)
            ? toSingleLine(new Date(m.value).toUTCString())
            : toSingleLine(String(m.value));
          if (!existingX.has(v)) {
            existingX.add(v);
            missingX.push(v);
          }
        }
      }
      if (missingX.length > 0) {
        result = [...result, ...missingX];
      }
    }
    return result;
  }, [xData, markLines, indexType]);

  const hasValidData = data.some(
    (d) =>
      Array.isArray(d) &&
      d.length >= 5 &&
      d.some((v) => typeof v === "number" && !isNaN(v)),
  );
  const isEmpty = !hasValidData;
  const hasMarkLines = Boolean(markLines && markLines.length > 0);
  const isCompletelyEmpty = isEmpty && !hasMarkLines;
  const isCategoryAxis = cleanXData.length > 0 && !isCompletelyEmpty;
  const [categoryAxisLength, measureCategoryAxis] = useCategoryAxisLength(
    chartRef,
    "x",
    isCategoryAxis,
    isCategoryAxis ? cleanXData.length : 0,
    chartWidth,
    chartHeight,
    [
      data,
      cleanXData,
      valueFormatter,
      indexFormatter,
      xAxisLabel,
      yAxisLabel,
      label,
      subtitle,
      markLines,
      fontsReadyCount,
    ],
  );
  const hoveredChartIdRef = useRef<string | null>(null);

  const { hoveredIndex, hoveredChartId, hoveredIndexType, setHoverState } =
    React.useContext(ChartHoverContext);

  const { isDarkMode } = React.useContext(DarkModeContext);
  const dateFormats = useDateFormats();
  const isHovering = React.useMemo(() => {
    const synced = getSyncedHoverIndex({
      hoveredIndex,
      hoveredIndexType,
      hoveredChartId,
      chartId,
      indexType,
      truncateTime: true,
    });
    if (synced == null) {
      return null;
    }
    return isDatableType(indexType)
      ? new Date(synced).toUTCString()
      : synced.toString();
  }, [hoveredIndex, hoveredIndexType, indexType, hoveredChartId, chartId]);

  // Update hoveredChartId ref whenever it changes
  useEffect(() => {
    hoveredChartIdRef.current = hoveredChartId;
  }, [hoveredChartId]);

  // Build ECharts options for a given container size (used both for live rendering and fixed-size PNG export)
  const buildChartOptions = React.useCallback(
    (chartWidth: number, chartHeight: number, categoryAxisLength?: number) => {
      void fontsReadyCount;
      // Get computed colors for theme
      const {
        primaryColor,
        borderColor,
        backgroundColor,
        textColor,
        textColorSecondary,
        referenceLineColor,
      } = getThemeColors(isDarkMode, chartId);
      const chartFont = getChartFont(chartId);
      const displayFont = getDisplayFont(chartId);
      const cleanXAxisLabel = toSingleLine(xAxisLabel);
      const cleanYAxisLabel = toSingleLine(yAxisLabel);

      const yLineValues: number[] = [];
      if (markLines && markLines.length > 0) {
        for (const m of markLines) {
          if (m.isYAxis) {
            const num = extractMarkLineNumber(m.value, false);
            if (num !== undefined) yLineValues.push(num);
          }
        }
      }

      const yAxisBounds = getMarkLineAxisBounds(yLineValues, { scale: false });

      // Set up chart options
      const series: (
        | BoxplotSeriesOption
        | ScatterSeriesOption
        | LineSeriesOption
      )[] = [
        {
          name: "boxplot",
          id: "boxplot",
          type: "boxplot",
          data,
          colorBy: "data",
          // This helps hides marklines
          zlevel: 1,
          emphasis: {
            itemStyle: {
              shadowBlur: 0,
              color: backgroundColor,
              borderWidth: 2.2,
            },
          },
          itemStyle: {
            color: backgroundColor,
            borderWidth: 1.9,
            // This hides marklines
            shadowOffsetX: 1,
            shadowColor: backgroundColor,
          },
        },
        {
          name: "outliers",
          id: "outliers",
          type: "scatter",
          data: outliers,
          zlevel: 1,
          symbolSize: 8,
          colorBy: "data",
          itemStyle: {
            opacity: 0.7,
          },
          emphasis: {
            scale: 1.4,
            itemStyle: {
              opacity: 1,
              borderWidth: 1,
              borderColor: backgroundColor,
            },
          },
          cursor: "crosshair",
        } as ScatterSeriesOption,
      ];

      if (markLines) {
        let foundEventLine = false;
        let multiEventLines = false;
        for (const m of markLines) {
          if (!m.isYAxis) {
            if (foundEventLine) {
              multiEventLines = true;
              break;
            }
            foundEventLine = true;
          }
        }
        series.push({
          type: "line",
          markLine: {
            silent: true,
            animation: false,
            symbol: "none",
            data: markLines.map((m) => {
              const num = extractMarkLineNumber(m.value, false);
              const v = m.isYAxis
                ? num !== undefined
                  ? num
                  : m.value
                : isDatableType(indexType)
                  ? toSingleLine(new Date(m.value).toUTCString())
                  : toSingleLine(m.value.toString());
              const alignment = !m.isYAxis
                ? getMarkLineLabelAlignment(v, {
                    isContinuous: false,
                    categories: cleanXData,
                  })
                : undefined;
              return {
                xAxis: m.isYAxis ? undefined : (v as number | string),
                yAxis: m.isYAxis
                  ? num !== undefined
                    ? num
                    : (v as number)
                  : undefined,
                symbol: m.isYAxis ? "none" : "circle",
                symbolSize: 6.5,
                lineStyle: {
                  color: textColorSecondary,
                  type: "dashed",
                  width: m.isYAxis ? 1.2 : 1,
                  opacity: m.isYAxis ? 0.5 : 0.8,
                  shadowColor: backgroundColor,
                },
                label: {
                  formatter: m.label,
                  position: m.isYAxis
                    ? "insideStartTop"
                    : multiEventLines
                      ? "insideEnd"
                      : "end",
                  distance: m.isYAxis ? 1.5 : multiEventLines ? 5 : 3.8,
                  align: !m.isYAxis ? alignment?.align : undefined,
                  padding: !m.isYAxis ? alignment?.padding : undefined,
                  color: textColorSecondary,
                  fontFamily: chartFont,
                  fontWeight: 500,
                  fontSize: 11,
                  opacity: m.isYAxis ? 0.5 : 0.8,
                  width: m.isYAxis ? chartWidth / 3 : chartHeight / 2,
                  overflow: "truncate",
                  textBorderColor: backgroundColor,
                  textBorderWidth: !m.isYAxis && multiEventLines ? 2 : 0,
                },
              };
            }),
          },
        });
      }

      let labelTopOffset = label
        ? 40 + 15 * (Math.ceil(label.length / (0.125 * chartWidth)) - 1)
        : 10;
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
      const spaceForXaxisLabel = 10 + (cleanXAxisLabel ? 25 : 0);
      const xSpace =
        chartWidth - 2 * chartPadding + (cleanYAxisLabel ? 50 : 30);
      const shortenLabel =
        cleanXData.length > 0
          ? (xSpace / cleanXData.length) * (0.1 + 0.00004 * xSpace)
          : true;

      const gridLeft = (cleanYAxisLabel ? 45 : 15) + chartPadding;
      const gridRight = 16 + chartPadding + (cleanYAxisLabel ? 20 : 0);
      const labelFont = `12px ${chartFont}`;
      // Rough estimate of the width taken by the value axis labels.
      const valueAxisLabelSpace = 30;
      // Category axis labels are laid out at a regular interval instead of relying on hideOverlap,
      // which would hide labels irregularly.
      const xCategoryLabelLayout =
        cleanXData.length > 0 && !isCompletelyEmpty
          ? getCategoryXAxisLabelLayout({
              labelWidths: cleanXData.map((x) =>
                measureTextWidth(
                  toSingleLine(
                    indexFormatter(
                      decodeIndexValue(x, indexType),
                      shortenLabel,
                    ),
                  ),
                  labelFont,
                ),
              ),
              axisLength:
                categoryAxisLength ??
                chartWidth - gridLeft - gridRight - valueAxisLabelSpace,
            })
          : undefined;

      return {
        color: cleanXData.map((_, i) => colorByIndex.get(i) || primaryColor),
        title: {
          text: label,
          textStyle: {
            fontSize: 14,
            lineHeight: 14,
            fontFamily: displayFont,
            fontWeight: 600,
            color: textColor,
            width: chartWidth - 10 - 2 * chartPadding,
            overflow: "break",
          },
          subtext: subtitle,
          subtextStyle: {
            fontSize: 12,
            lineHeight: 14,
            fontFamily: chartFont,
            color: textColorSecondary,
            width: chartWidth - 10 - 2 * chartPadding,
            overflow: "break",
          },
          itemGap: 4,
          left: chartPadding,
          top: chartPadding,
        },
        tooltip: {
          show: !isEmpty,
          trigger: "item",
          enterable: false,
          confine: true,
          hideDelay: 200, // Increase hide delay to prevent flickering
          showDelay: 0, // Show immediately
          borderRadius: 5,
          backgroundColor: undefined,
          borderColor,
          className: "bg-cbg dark:bg-dbg",
          textStyle: {
            fontFamily: chartFont,
            color: textColor,
          },
          formatter: (params: any) => {
            const param = Array.isArray(params)
              ? params.find(
                  (item: any) =>
                    item?.seriesId === "boxplot" && item?.axisDim === "x",
                )
              : params;
            if (!param) {
              return;
            }
            let tooltipContent = "";

            if (param.seriesId === "outliers") {
              const values = param.value as number[];
              if (
                values === null ||
                values === undefined ||
                !Array.isArray(values)
              ) {
                return;
              }
              const formattedValue = valueFormatter(values[1], true);
              const color = colorByIndex.get(values[0]) || primaryColor;
              tooltipContent += `<div class="flex items-center space-x-2">
                <span class="inline-block size-3 rounded-full" style="background-color: ${safeColor(color)}"></span>
                <span class="text-sm font-medium">${echartsEncode(formattedValue)}</span>
              </div>`;
              const extraData = Object.entries(values[2]);
              if (extraData.length) {
                tooltipContent += '<div class="mt-2">';
                extraData.forEach(([key, value]) => {
                  tooltipContent += `<div class="flex justify-between space-x-2">
                  <span class="font-medium">${echartsEncode(key)}</span>
                  <span>${echartsEncode(formatValue(value, "string", true))}</span>
                </div>`;
                });
                tooltipContent += "</div>";
              }
              return tooltipContent;
            }

            const indexValue = param.name;
            const formattedIndex = indexFormatter(
              decodeIndexValue(indexValue, indexType),
              xSpace / 7,
            );
            tooltipContent += `<div class="text-sm font-medium">${echartsEncode(formattedIndex)}</div>`;

            const extraData = extraDataByIndexAxis[indexValue];
            if (extraData) {
              tooltipContent += '<div class="mt-2">';
              Object.entries(extraData).forEach(([key, valueData]) => {
                if (Array.isArray(valueData) && valueData.length >= 2) {
                  const [value, columnType] = valueData;
                  tooltipContent += `<div class="flex justify-between space-x-2">
                  <span class="font-medium">${echartsEncode(key)}</span>
                  <span>${echartsEncode(formatValue(value, columnType, true, undefined, dateFormats))}</span>
                </div>`;
                }
              });
              tooltipContent += "</div>";
            }

            tooltipContent += '<div class="mt-2">';
            const values = param.value as number[];

            if (
              values === null ||
              values === undefined ||
              !Array.isArray(values)
            ) {
              return;
            }

            // Skip first since it's the x-index
            for (let i = 1; i < values.length; i++) {
              const formattedValue = valueFormatter(values[i], true);
              const key = translate(valueKeys[i - 1]);
              tooltipContent += `<div class="flex items-center justify-between space-x-2">
                  <span class="font-medium">${echartsEncode(key)}</span>
                  <span>${echartsEncode(formattedValue)}</span>
            </div>`;
            }
            tooltipContent += "</div>";
            return tooltipContent;
          },
        },
        legend: {
          show: false,
        },
        grid: {
          left: gridLeft,
          right: gridRight,
          top: 10 + labelTopOffset + chartPadding,
          bottom: (cleanXAxisLabel ? 32 : 8) + chartPadding,
          outerBoundsMode: "same",
          outerBoundsContain: "axisLabel",
        },
        xAxis: {
          type: "category",
          data: isCompletelyEmpty
            ? ["", "", "", "", ""]
            : cleanXData.length === 0
              ? [""]
              : cleanXData,
          show: true,
          axisLabel: {
            show: true,
            showMinLabel: xCategoryLabelLayout
              ? isCategoryLabelShown(xCategoryLabelLayout, 0)
              : true,
            showMaxLabel: xCategoryLabelLayout
              ? isCategoryLabelShown(
                  xCategoryLabelLayout,
                  (cleanXData?.length ?? 1) - 1,
                )
              : true,
            formatter: (value: string) => {
              if (isCompletelyEmpty) {
                return " ";
              }
              return toSingleLine(
                indexFormatter(
                  decodeIndexValue(value, indexType),
                  shortenLabel,
                ),
              );
            },
            color: isCompletelyEmpty ? "transparent" : textColorSecondary,
            fontFamily: chartFont,
            fontSize: 12,
            interval: getCategoryLabelInterval(xCategoryLabelLayout),
            rotate: xCategoryLabelLayout?.rotate ?? 0,
            width: xCategoryLabelLayout?.width,
            overflow: "truncate",
            padding: [4, 8, 4, 8],
            hideOverlap: !xCategoryLabelLayout,
          },
          axisPointer: {
            type: "shadow",
            show: !isEmpty,
            triggerOn: "mousemove",
            triggerEmphasis: false,
            shadowStyle: {
              color: referenceLineColor,
              opacity: 0.1,
            },
            label: {
              show: !isEmpty && data.length > 1,
              formatter: (params: any) => {
                return toSingleLine(
                  indexFormatter(
                    decodeIndexValue(params.value, indexType),
                    xSpace / 5.8,
                  ),
                );
              },
              fontFamily: chartFont,
              margin: 5,
            },
          },
          axisLine: {
            show: false,
          },
          axisTick: {
            show: false,
          },
          splitLine: {
            show: false,
          },
          name: cleanXAxisLabel,
          nameLocation: "middle",
          nameGap: getCategoryXAxisNameGap(xCategoryLabelLayout),
          nameTextStyle: {
            color: textColor,
            fontFamily: chartFont,
            fontWeight: 500,
            fontSize: 12,
          },
          jitter:
            !isEmpty && cleanXData.length > 0
              ? (chartWidth / cleanXData.length) * 0.8
              : undefined,
        },
        yAxis: {
          type: "value" as const,
          min: isCompletelyEmpty ? 0 : yAxisBounds.min,
          max: isCompletelyEmpty ? 4 : yAxisBounds.max,
          interval: isCompletelyEmpty ? 1 : undefined,
          show: true,
          axisLabel: {
            show: true,
            formatter: (value: any) => {
              if (isCompletelyEmpty) {
                return "000";
              }
              return toSingleLine(valueFormatter(value, true));
            },
            color: isCompletelyEmpty ? "transparent" : textColorSecondary,
            fontFamily: chartFont,
            padding: [4, 8, 4, 8],
            hideOverlap: true,
          },
          axisPointer: {
            type: "none",
            show: !isEmpty && data.length > 1,
            triggerOn: "mousemove",
            triggerEmphasis: false,
            label: {
              show: !isEmpty && data.length > 1,
              formatter: (params: any) => {
                return toSingleLine(
                  valueFormatter(
                    params.value > 1 ? Math.round(params.value) : params.value,
                    true,
                  ),
                );
              },
              fontFamily: chartFont,
              margin: 10,
            },
          },
          axisLine: {
            show: false,
          },
          axisTick: {
            show: false,
          },
          splitLine: {
            show: true,
            lineStyle: {
              color: borderColor,
            },
          },
        },
        // We use a graphic element to display the y-axis label instead of the axis name
        // since the name can overlap with the axis labels.
        // See https://github.com/apache/echarts/issues/12415#issuecomment-2285226567
        graphic: {
          type: "text",
          rotation: Math.PI / 2,
          y: (chartHeight + labelTopOffset - spaceForXaxisLabel) / 2,
          x: 5 + chartPadding,
          cursor: "default",
          style: {
            text: cleanYAxisLabel,
            font: `500 12px ${chartFont}`,
            fill: textColor,
            width: chartHeight,
            textAlign: "center",
          },
        },
        series: isCompletelyEmpty ? [] : series,
      };
    },
    [
      data,
      outliers,
      colorByIndex,
      indexType,
      valueFormatter,
      indexFormatter,
      xAxisLabel,
      yAxisLabel,
      extraDataByIndexAxis,
      isDarkMode,
      label,
      subtitle,
      markLines,
      chartId,
      dateFormats,
      cleanXData,
      isEmpty,
      isCompletelyEmpty,
      fontsReadyCount,
    ],
  );

  const chartOptions = React.useMemo(
    () => buildChartOptions(chartWidth, chartHeight, categoryAxisLength),
    [buildChartOptions, chartWidth, chartHeight, categoryAxisLength],
  );

  const exportConfig = React.useMemo(
    () => ({
      ...CHART_EXPORT_SIZES.standard,
      buildOption: buildChartOptions,
      measureAxis: (chart: ECharts) => {
        if (isCategoryAxis && cleanXData.length >= 2) {
          return measureCategoryAxisLength(chart, "x", cleanXData.length);
        }
        return undefined;
      },
    }),
    [buildChartOptions, isCategoryAxis, cleanXData.length],
  );

  useChartExport(chartId, exportConfig);

  useEffect(() => {
    const chart = chartRef.current;
    const hasValidData = data.some(
      (d) =>
        Array.isArray(d) &&
        d.length >= 5 &&
        d.some((v) => typeof v === "number" && !isNaN(v)),
    );
    if (!chart || !hasValidData) {
      return;
    }
    const { referenceLineColor } = getThemeColors(isDarkMode, chartId);
    const series: LineSeriesOption[] = [
      {
        id: "shaper-hover-reference-line",
        type: "line" as const,
        markLine: {
          silent: true,
          symbol: "none",
          animation: false,
          label: {
            show: false,
          },
          lineStyle: {
            color: referenceLineColor,
            type: "dashed",
            width: 0.8,
          },
          data: isHovering != null ? [{ xAxis: isHovering }] : [],
        },
      },
    ];
    chart.setOption({ series }, { lazyUpdate: true });
  }, [data, isDarkMode, isHovering, chartId]);

  // Event handlers for the EChart component
  const chartEvents = React.useMemo(() => {
    return {
      rendered: measureCategoryAxis,
      // Add tooltip event handler
      showTip: (params: any) => {
        let indexValue: any;
        // seriesIndex 0=box 1=outlier
        if (params.seriesIndex === 0) {
          indexValue = decodeIndexValue(xData[params.dataIndex], indexType);
        } else if (params.seriesIndex === 1) {
          const i = (outliers[params.dataIndex] ?? [])[0];
          if (i !== undefined) {
            indexValue = decodeIndexValue(xData[i], indexType);
          }
        }
        if (indexValue !== undefined) {
          setHoverState(indexValue, chartId, indexType);
        }
      },
      // Also handle tooltip hide to clear hover state
      hideTip: () => {
        if (hoveredChartIdRef.current === chartId) {
          setHoverState(null, null, null);
        }
      },
    };
  }, [indexType, xData, chartId, outliers, setHoverState, measureCategoryAxis]);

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
        events={chartEvents}
        onChartReady={handleChartReady}
        onResize={handleChartResize}
        onFontsReady={handleFontsReady}
        data-chart-id={chartId}
      />
    </div>
  );
};

function decodeIndexValue(
  v: string | number,
  indexType: Column["type"],
): string | number {
  if (isDatableType(indexType)) {
    return new Date(v).getTime();
  }
  if (indexType === "number") {
    if (typeof v === "number") {
      return v;
    }
    return parseFloat(v);
  }
  return v;
}

Boxplot.displayName = "Boxplot";

export { Boxplot, type BoxplotProps };
