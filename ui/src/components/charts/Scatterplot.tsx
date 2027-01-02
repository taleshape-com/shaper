// SPDX-License-Identifier: MPL-2.0

import type { ScatterSeriesOption } from "echarts/charts";
import type { ECharts } from "echarts/core";
import React, { useCallback, useEffect, useRef } from "react";
import { useChartExport } from "../../contexts/ChartExportContext";
import { ChartHoverContext } from "../../contexts/ChartHoverContext";
import { DarkModeContext } from "../../contexts/DarkModeContext";
import { useDateFormats } from "../../contexts/DateFormatContext";
import {
  CHART_EXPORT_SIZES,
  constructCategoryColors,
  extractMarkLineNumber,
  getCategoryLabelInterval,
  getCategoryXAxisLabelLayout,
  getCategoryXAxisNameGap,
  getChartFont,
  getContinuousAxisLabelValues,
  getDisplayFont,
  getMarkLineAxisBounds,
  getMarkLineLabelAlignment,
  getSinglePointHoverValue,
  getSortedContinuousValues,
  getSyncedHoverIndex,
  getThemeColors,
  isCategoryLabelShown,
  measureCategoryAxisLength,
  measureContinuousAxisSpan,
  measureTextWidth,
  toContinuousNumber,
  toSingleLine,
} from "../../lib/chartUtils";
import { echartsEncode, formatValue } from "../../lib/render";
import { safeColor } from "../../lib/safeColor";
import { type Column, isDatableType, type MarkLine } from "../../lib/types";
import { cx } from "../../lib/utils";
import { EChart } from "./EChart";
import { useCategoryAxisLength } from "./useCategoryAxisLength";

interface ScatterplotProps extends React.HTMLAttributes<HTMLDivElement> {
  chartId: string;
  label?: string;
  subtitle?: string;
  data: Record<string, any>[];
  extraDataByIndexAxis: Record<string, Record<string, any>>;
  index: string;
  indexType: Column["type"];
  valueType: Column["type"];
  categories: string[];
  colorsByCategory: Record<string, string>;
  valueFormatter: (value: number, shortFormat?: boolean | number) => string;
  indexFormatter: (
    value: number | string,
    shortFormat?: boolean | number,
  ) => string;
  showLegend?: boolean;
  xAxisLabel?: string;
  yAxisLabel?: string;
  markLines?: MarkLine[];
}

const chartPadding = 16;

const Scatterplot = (props: ScatterplotProps) => {
  const {
    data,
    extraDataByIndexAxis,
    categories,
    colorsByCategory,
    index,
    indexType,
    valueType,
    valueFormatter,
    indexFormatter,
    showLegend = true,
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

  const isTimestampData = isDatableType(indexType);
  const isNumericData = indexType === "number" || indexType === "percent";
  const isContinuousData = isTimestampData || isNumericData;

  const dataCopy = React.useMemo(() => {
    if (!isContinuousData && markLines && markLines.length > 0) {
      const existingX = new Set(data.map((item) => String(item[index])));
      const missingXLines: Record<string, any>[] = [];
      for (const m of markLines) {
        if (!m.isYAxis) {
          const catVal = String(m.value);
          if (!existingX.has(catVal)) {
            existingX.add(catVal);
            missingXLines.push({ [index]: catVal });
          }
        }
      }
      if (missingXLines.length > 0) {
        return [...data, ...missingXLines];
      }
    }
    return data;
  }, [data, isContinuousData, index, markLines]);

  const isEmpty = data.length === 0;
  const hasMarkLines = Boolean(markLines && markLines.length > 0);
  const isCompletelyEmpty = isEmpty && !hasMarkLines;
  const isCategoryAxis = !isContinuousData && !isCompletelyEmpty;
  const continuousXValues = React.useMemo(
    () =>
      isContinuousData && !isCompletelyEmpty
        ? getSortedContinuousValues(data, index)
        : undefined,
    [data, index, isContinuousData, isCompletelyEmpty],
  );
  const continuousXSpan = React.useMemo(
    () =>
      continuousXValues && continuousXValues.length >= 2
        ? ([
            toContinuousNumber(continuousXValues[0]),
            toContinuousNumber(continuousXValues[continuousXValues.length - 1]),
          ] as const)
        : undefined,
    [continuousXValues],
  );
  // Measures the category axis, or for continuous x axes the pixel span between the first and last value.
  const [categoryAxisLength, measureCategoryAxis] = useCategoryAxisLength(
    chartRef,
    "x",
    isCategoryAxis || continuousXSpan !== undefined,
    isCategoryAxis ? dataCopy.length : (continuousXValues?.length ?? 0),
    chartWidth,
    chartHeight,
    [
      dataCopy,
      categories,
      valueFormatter,
      indexFormatter,
      showLegend,
      xAxisLabel,
      yAxisLabel,
      label,
      subtitle,
      markLines,
      fontsReadyCount,
    ],
    isCategoryAxis ? undefined : continuousXSpan,
  );
  const hoveredChartIdRef = useRef<string | null>(null);

  const { hoveredIndex, hoveredChartId, hoveredIndexType, setHoverState } =
    React.useContext(ChartHoverContext);

  const { isDarkMode } = React.useContext(DarkModeContext);
  const dateFormats = useDateFormats();
  const isHovering = React.useMemo(
    () =>
      getSyncedHoverIndex({
        hoveredIndex,
        hoveredIndexType,
        hoveredChartId,
        chartId,
        indexType,
      }),
    [hoveredIndex, hoveredIndexType, indexType, hoveredChartId, chartId],
  );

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
        borderColor,
        textColor,
        textColorSecondary,
        referenceLineColor,
        backgroundColorSecondary,
        textColorInverted,
        backgroundColorInverted,
      } = getThemeColors(isDarkMode, chartId);
      const chartFont = getChartFont(chartId);
      const displayFont = getDisplayFont(chartId);
      const cleanXAxisLabel = toSingleLine(xAxisLabel);
      const cleanYAxisLabel = toSingleLine(yAxisLabel);
      const cleanCategories = categories.map(toSingleLine);
      const categoryColors = constructCategoryColors(
        cleanCategories,
        colorsByCategory,
        isDarkMode,
        chartId,
      );

      const yLineValues: number[] = [];
      const xLineValues: number[] = [];
      if (markLines) {
        for (const m of markLines) {
          if (m.isYAxis) {
            const num = extractMarkLineNumber(m.value, false);
            if (num !== undefined) yLineValues.push(num);
          } else {
            const num = extractMarkLineNumber(m.value, isTimestampData);
            if (num !== undefined) xLineValues.push(num);
          }
        }
      }

      const yAxisBounds = getMarkLineAxisBounds(yLineValues, { scale: false });
      const xAxisBounds = isContinuousData
        ? getMarkLineAxisBounds(xLineValues, {
            scale: isNumericData,
            isTime: isTimestampData,
          })
        : { min: undefined, max: undefined };

      // Set up chart options
      const series: ScatterSeriesOption[] = [];
      cleanCategories.forEach((category, catIndex) => {
        const origCategory = categories[catIndex] ?? category;
        const col = categoryColors.get(category) || "#333";
        series.push({
          name: category,
          id: category,
          type: "scatter" as const,
          data: isContinuousData
            ? data.map((item) => {
                const sc = safeColor(item._color);
                const val = item[category] ?? item[origCategory];
                return sc && val != null
                  ? { value: [item[index], val], itemStyle: { color: sc } }
                  : [item[index], val];
              })
            : dataCopy.map((item) => {
                const sc = safeColor(item._color);
                const val = item[category] ?? item[origCategory];
                return sc && val != null
                  ? { value: val, itemStyle: { color: sc } }
                  : val;
              }),
          symbol: "circle",
          symbolSize: data.length > 1 ? 10 : 12,
          cursor: "crosshair",
          zlevel: 10,
          emphasis: {
            scale: 1.3,
            focus: "self",
          },
          animationDelay: 100,
          animationDelayUpdate: 100,
          itemStyle: {
            color: col,
            borderWidth: 0,
          },
        });
      });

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

        const xCategories = !isContinuousData
          ? dataCopy.map((item) => item[index])
          : undefined;
        const dataXNumbers = isContinuousData
          ? data
              .map((item) =>
                extractMarkLineNumber(item[index], isTimestampData),
              )
              .filter((n): n is number => n !== undefined)
          : [];
        const allXValues = isContinuousData
          ? [...dataXNumbers, ...xLineValues]
          : [];
        const continuousXMin =
          allXValues.length > 0 ? Math.min(...allXValues) : undefined;
        const continuousXMax =
          allXValues.length > 0 ? Math.max(...allXValues) : undefined;

        series.push({
          type: "scatter" as const,
          markLine: {
            silent: true,
            animation: false,
            symbol: "none",
            data: markLines.map((m) => {
              const num = extractMarkLineNumber(m.value, false);
              const alignment = !m.isYAxis
                ? getMarkLineLabelAlignment(m.value, {
                    isContinuous: isContinuousData,
                    categories: xCategories,
                    min: continuousXMin,
                    max: continuousXMax,
                  })
                : undefined;
              return {
                xAxis: m.isYAxis
                  ? undefined
                  : !isContinuousData
                    ? String(m.value)
                    : m.value,
                yAxis: m.isYAxis
                  ? num !== undefined
                    ? num
                    : m.value
                  : undefined,
                symbol: m.isYAxis ? "none" : "circle",
                symbolSize: 6.5,
                lineStyle: {
                  color: textColorSecondary,
                  type: "dashed",
                  width: m.isYAxis ? 1.2 : 1.0,
                  opacity: m.isYAxis ? 0.5 : 0.8,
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
                  textBorderColor: backgroundColorSecondary,
                  textBorderWidth: !m.isYAxis && multiEventLines ? 2 : 0,
                },
              };
            }),
          },
        } as any);
      }

      const numLegendItems = cleanCategories.filter((c) => c.length > 0).length;
      const avgLegendCharCount =
        numLegendItems > 0
          ? cleanCategories.reduce((acc, c) => acc + c.length, 0) /
            numLegendItems
          : 0;
      const minLegendItemWidth = Math.max(avgLegendCharCount * 8, 50);
      const legendPaddingLeft = 5;
      const legendPaddingRight = 5;
      const legendItemGap = 10;
      const legendWidth = chartWidth - legendPaddingLeft - legendPaddingRight;
      const halfLegendItems = Math.max(1, Math.ceil(numLegendItems / 2));
      const legendItemWidth =
        numLegendItems <= 1
          ? legendWidth
          : (legendWidth - legendItemGap * (halfLegendItems - 1)) /
            halfLegendItems;
      const canFitLegendItems = legendItemWidth >= minLegendItemWidth;
      const legendTopOffset = showLegend
        ? numLegendItems === 0 ||
          legendWidth / numLegendItems >= minLegendItemWidth
          ? 40
          : 58
        : 0;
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
      const xData = !isContinuousData
        ? dataCopy.map((item) => item[index])
        : undefined;
      const rawCustomValues = continuousXValues;
      const xValues = isContinuousData ? rawCustomValues : xData;
      const xSpace =
        chartWidth - 2 * chartPadding + (cleanYAxisLabel ? 50 : 30);
      const shortenLabel =
        xValues && xValues.length > 0
          ? (xSpace / xValues.length) * (0.1 + 0.00004 * xSpace)
          : true;

      const customValues = isCompletelyEmpty ? undefined : rawCustomValues;

      const gridLeft = (cleanYAxisLabel ? 45 : 15) + chartPadding;
      const gridRight = 16 + chartPadding + (cleanYAxisLabel ? 20 : 0);
      const labelFont = `12px ${chartFont}`;
      // Rough estimate of the width taken by the value axis labels.
      const valueAxisLabelSpace = 30;
      // Category axis labels are laid out at a regular interval instead of relying on hideOverlap,
      // which would hide labels irregularly.
      const xCategoryLabelLayout =
        xData && !isCompletelyEmpty
          ? getCategoryXAxisLabelLayout({
              labelWidths: xData.map((x) =>
                measureTextWidth(
                  toSingleLine(
                    indexFormatter(
                      indexType === "duration" || indexType === "time"
                        ? new Date(x).getTime()
                        : x,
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
      // Continuous axis labels are shown for every n-th data point at a regular step instead of relying on hideOverlap.
      const xContinuousLabelValues =
        customValues && customValues.length > 0
          ? getContinuousAxisLabelValues({
              values: customValues.map(toContinuousNumber),
              labelWidths: customValues.map((x) =>
                measureTextWidth(
                  toSingleLine(
                    indexFormatter(
                      indexType === "duration" || indexType === "time"
                        ? new Date(x).getTime()
                        : x,
                      shortenLabel,
                    ),
                  ),
                  labelFont,
                ),
              ),
              spanPx:
                categoryAxisLength ??
                chartWidth - gridLeft - gridRight - valueAxisLabelSpace,
              isTime: isTimestampData,
              alignToValue:
                indexType === "number" ||
                indexType === "percent" ||
                indexType === "time" ||
                indexType === "duration",
              labelEnds: indexType === "time" || indexType === "duration",
            })
          : undefined;

      return {
        title: {
          text: label,
          textStyle: {
            fontSize: 15,
            lineHeight: 15,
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
          trigger: "axis",
          triggerOn: "mousemove",
          enterable: false,
          confine: true,
          hideDelay: 200,
          showDelay: 0,
          borderRadius: 5,
          borderWidth: 0,
          backgroundColor: backgroundColorSecondary,
          textStyle: {
            fontFamily: chartFont,
            color: textColor,
          },
          formatter: (params: any) => {
            let indexValue: any;

            const axisData = params.find((item: any) => item?.axisDim === "x");
            if (isContinuousData) {
              indexValue = axisData.value[0]; // timestamp is the first element
            } else {
              indexValue = axisData.axisValue;
            }
            const extraData = extraDataByIndexAxis[indexValue];

            const getExtraDataForCategory = (categoryName: string) => {
              if (!extraData) return null;
              const firstVal = Object.values(extraData)[0];
              if (
                firstVal &&
                typeof firstVal === "object" &&
                !Array.isArray(firstVal)
              ) {
                return (
                  extraData[categoryName] ??
                  extraData[categories[cleanCategories.indexOf(categoryName)]]
                );
              }
              if (categoryName === "" || cleanCategories.length <= 1) {
                return extraData;
              }
              return null;
            };

            const globalFields = new Set<string>();
            const fieldValuesAcrossCategories: Record<string, string[]> = {};
            const fieldRawData: Record<string, [any, Column["type"]]> = {};

            if (extraData) {
              const firstVal = Object.values(extraData)[0];
              const isNested =
                firstVal &&
                typeof firstVal === "object" &&
                !Array.isArray(firstVal);

              if (isNested) {
                Object.values(extraData).forEach((fieldsObj) => {
                  if (fieldsObj && typeof fieldsObj === "object") {
                    Object.entries(fieldsObj).forEach(
                      ([fieldName, valueData]) => {
                        if (Array.isArray(valueData) && valueData.length >= 2) {
                          const [value, columnType] = valueData;
                          const formatted = formatValue(
                            value,
                            columnType,
                            true,
                            undefined,
                            dateFormats,
                          ).toString();
                          if (!fieldValuesAcrossCategories[fieldName]) {
                            fieldValuesAcrossCategories[fieldName] = [];
                            fieldRawData[fieldName] = valueData as [
                              any,
                              Column["type"],
                            ];
                          }
                          fieldValuesAcrossCategories[fieldName].push(
                            formatted,
                          );
                        }
                      },
                    );
                  }
                });

                const totalCategoriesWithExtra = Object.keys(extraData).filter(
                  (c) => c !== "",
                ).length;
                Object.entries(fieldValuesAcrossCategories).forEach(
                  ([fieldName, list]) => {
                    const allSame = list.every((val) => val === list[0]);
                    const isGlobal =
                      allSame &&
                      (totalCategoriesWithExtra <= 1 ||
                        list.length === totalCategoriesWithExtra);
                    if (isGlobal) {
                      globalFields.add(fieldName);
                    }
                  },
                );
              }
            }

            const formattedIndex = indexFormatter(
              indexType === "duration"
                ? new Date(indexValue).getTime()
                : indexValue,
              xSpace / 6.5,
            );
            let tooltipContent = `<div class="text-sm font-medium">${echartsEncode(formattedIndex)}</div>`;

            let hasGlobalExtra = false;
            let globalExtraContent = "";
            if (extraData) {
              const firstVal = Object.values(extraData)[0];
              const isNested =
                firstVal &&
                typeof firstVal === "object" &&
                !Array.isArray(firstVal);

              if (isNested) {
                globalFields.forEach((fieldName) => {
                  const valueData = fieldRawData[fieldName];
                  if (valueData) {
                    const [value, columnType] = valueData;
                    if (value) {
                      hasGlobalExtra = true;
                      globalExtraContent += `<div class="flex justify-between space-x-2">
                      <span class="font-medium">${echartsEncode(fieldName)}</span>
                      <span>${echartsEncode(formatValue(value, columnType, true, undefined, dateFormats))}</span>
                    </div>`;
                    }
                  }
                });
              } else {
                Object.entries(extraData).forEach(([key, valueData]) => {
                  if (Array.isArray(valueData) && valueData.length >= 2) {
                    const [value, columnType] = valueData;
                    if (value) {
                      hasGlobalExtra = true;
                      globalExtraContent += `<div class="flex justify-between space-x-2">
                      <span class="font-medium">${echartsEncode(key)}</span>
                      <span>${echartsEncode(formatValue(value, columnType, true, undefined, dateFormats))}</span>
                    </div>`;
                    }
                  }
                });
              }
            }

            if (hasGlobalExtra) {
              tooltipContent += `<div class="mt-2">${globalExtraContent}</div>`;
            }

            tooltipContent += '<div class="mt-2">';
            params.forEach((param: any) => {
              if (param.axisDim !== "x") {
                return;
              }

              let value: number;
              if (
                isContinuousData &&
                Array.isArray(param.value) &&
                param.value.length >= 2
              ) {
                value = param.value[1] as number;
              } else {
                value = param.value as number;
              }

              if (value === null || value === undefined || isNaN(value)) {
                return;
              }

              const formattedValue = valueFormatter(value);
              tooltipContent += `<div class="flex items-center justify-between space-x-2">
              <div class="flex items-center space-x-2">
                <span class="inline-block size-2 rounded-xs" style="background-color: ${safeColor(param.color)}"></span>
                ${showLegend || cleanCategories.length > 1 ? `<span>${echartsEncode(param.seriesName)}</span>` : ""}
              </div>
              <span class="font-medium">${echartsEncode(formattedValue)}</span>
            </div>`;

              const catExtraData = getExtraDataForCategory(param.seriesName);
              if (catExtraData) {
                Object.entries(catExtraData).forEach(([key, valueData]) => {
                  if (globalFields.has(key)) {
                    return;
                  }
                  if (Array.isArray(valueData) && valueData.length >= 2) {
                    const [value, columnType] = valueData;
                    if (!value) {
                      return;
                    }
                    tooltipContent += `<div class="flex items-center justify-between space-x-2 pl-4 text-xs text-muted-foreground opacity-80 mt-0.5">
                    <span>${echartsEncode(key)}</span>
                    <span class="font-medium">${echartsEncode(formatValue(value, columnType, true, undefined, dateFormats))}</span>
                  </div>`;
                  }
                });
              }
            });
            tooltipContent += "</div>";

            return tooltipContent;
          },
        },
        legend: {
          show: !isEmpty && showLegend,
          data: cleanCategories,
          selectedMode: false,
          type: canFitLegendItems ? "plain" : "scroll",
          orient: "horizontal",
          left: chartPadding,
          top: 7 + labelTopOffset + chartPadding,
          padding: [
            5,
            canFitLegendItems ? legendPaddingRight : 25,
            5,
            legendPaddingLeft,
          ],
          textStyle: {
            color: textColor,
            fontFamily: chartFont,
            fontWeight: 500,
            width: canFitLegendItems ? legendItemWidth : undefined,
            overflow: "truncate",
          },
          itemStyle: {
            opacity: 1,
            borderWidth: 0,
          },
          itemGap: legendItemGap,
          itemHeight: 8,
          itemWidth: 16,
          pageButtonPosition: "end",
          pageButtonGap: 10,
          pageButtonItemGap: 5,
          pageIconColor: textColorSecondary,
          pageIconInactiveColor: borderColor,
          pageIcons: {
            horizontal: [
              "M10.8284 12.0007L15.7782 16.9504L14.364 18.3646L8 12.0007L14.364 5.63672L15.7782 7.05093L10.8284 12.0007Z",
              "M13.1717 12.0007L8.22192 7.05093L9.63614 5.63672L16.0001 12.0007L9.63614 18.3646L8.22192 16.9504L13.1717 12.0007Z",
            ],
          },
          pageIconSize: 12,
          pageFormatter: () => "",
          pageTextStyle: {
            fontSize: 1,
          },
          width: "auto",
          height: cleanCategories.length > 4 ? 40 : 20,
        },
        grid: {
          left: gridLeft,
          right: gridRight,
          top: 10 + legendTopOffset + labelTopOffset + chartPadding,
          bottom: (cleanXAxisLabel ? 32 : 8) + chartPadding,
          outerBoundsMode: "same",
          outerBoundsContain: "axisLabel",
        },
        xAxis: {
          type: isCompletelyEmpty
            ? ("category" as const)
            : isTimestampData
              ? ("time" as const)
              : isNumericData
                ? ("value" as const)
                : ("category" as const),
          data: isCompletelyEmpty
            ? ["", "", "", "", ""]
            : isContinuousData
              ? undefined
              : isEmpty && (!xData || xData.length === 0)
                ? [""]
                : xData,
          min: isContinuousData ? xAxisBounds.min : undefined,
          max: isContinuousData ? xAxisBounds.max : undefined,
          show: true,
          scale: !isCompletelyEmpty && isNumericData ? true : undefined,
          axisLabel: {
            show: true,
            customValues: xContinuousLabelValues,
            showMinLabel: xCategoryLabelLayout
              ? isCategoryLabelShown(xCategoryLabelLayout, 0)
              : true,
            showMaxLabel: xCategoryLabelLayout
              ? isCategoryLabelShown(
                  xCategoryLabelLayout,
                  (xData?.length ?? 1) - 1,
                )
              : true,
            formatter: (value: any) => {
              if (isCompletelyEmpty) {
                return " ";
              }
              return toSingleLine(
                indexFormatter(
                  indexType === "duration" || indexType === "time"
                    ? new Date(value).getTime()
                    : value,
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
            hideOverlap: !xCategoryLabelLayout && !xContinuousLabelValues,
          },
          axisPointer: {
            type: "line",
            show: !isEmpty,
            triggerOn: "mousemove",
            lineStyle: {
              color: referenceLineColor,
              type: "solid",
              width: 0.65,
            },
            label: {
              show: !isEmpty && data.length > 1,
              formatter: (params: any) => {
                return toSingleLine(
                  indexFormatter(
                    indexType === "number" && params.value > 1
                      ? Math.round(params.value)
                      : indexType === "duration"
                        ? new Date(params.value).getTime()
                        : params.value,
                    xSpace / 5.8,
                  ),
                );
              },
              fontFamily: chartFont,
              margin: 5,
              color: textColorInverted,
              backgroundColor: backgroundColorInverted,
            },
          },
          axisLine: {
            show: false,
          },
          axisTick: {
            show: false,
            customValues: xContinuousLabelValues,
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
            type: !isEmpty && data.length > 1 ? "line" : "none",
            show: !isEmpty && data.length > 1,
            triggerOn: "mousemove",
            triggerEmphasis: false,
            label: {
              show: !isEmpty && data.length > 1,
              formatter: (params: any) => {
                return toSingleLine(
                  valueFormatter(
                    valueType === "number" && params.value > 1
                      ? Math.round(params.value)
                      : params.value,
                  ),
                );
              },
              fontFamily: chartFont,
              margin: 10,
              color: textColorInverted,
              backgroundColor: backgroundColorInverted,
            },
            lineStyle: {
              color: referenceLineColor,
              type: "solid",
              width: 0.65,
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
        graphic: {
          type: "text",
          rotation: Math.PI / 2,
          y:
            (chartHeight +
              labelTopOffset +
              legendTopOffset -
              spaceForXaxisLabel) /
            2,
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
      categories,
      colorsByCategory,
      index,
      indexType,
      valueType,
      valueFormatter,
      indexFormatter,
      showLegend,
      xAxisLabel,
      yAxisLabel,
      extraDataByIndexAxis,
      isDarkMode,
      label,
      subtitle,
      markLines,
      chartId,
      dateFormats,
      dataCopy,
      isTimestampData,
      isNumericData,
      isContinuousData,
      isEmpty,
      isCompletelyEmpty,
      continuousXValues,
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
        if (isCategoryAxis && dataCopy.length >= 2) {
          return measureCategoryAxisLength(chart, "x", dataCopy.length);
        }
        if (!isCategoryAxis && continuousXSpan) {
          return measureContinuousAxisSpan(
            chart,
            "x",
            continuousXSpan[0],
            continuousXSpan[1],
          );
        }
        return undefined;
      },
    }),
    [buildChartOptions, isCategoryAxis, dataCopy.length, continuousXSpan],
  );

  useChartExport(chartId, exportConfig);

  useEffect(() => {
    const chart = chartRef.current;
    if (!chart || data.length === 0) {
      return;
    }
    const { referenceLineColor } = getThemeColors(isDarkMode, chartId);
    const hoverXAxis =
      isHovering == null
        ? null
        : data.length === 1
          ? getSinglePointHoverValue(data[0][index], isHovering, indexType)
          : isHovering;
    const series = [
      {
        id: "shaper-hover-reference-line",
        type: "scatter" as const,
        markLine: {
          animationDuration: 100,
          animationDurationUpdate: 100,
          silent: true,
          symbol: "none",
          animation: false,
          label: {
            show: false,
          },
          lineStyle: {
            color: referenceLineColor,
            type: "solid",
            width: 0.65,
          },
          data: hoverXAxis != null ? [{ xAxis: hoverXAxis }] : [],
        },
      },
    ];
    chart.setOption({ series }, { lazyUpdate: true });
  }, [data, index, indexType, isDarkMode, isHovering, chartId]);

  // Event handlers for the EChart component
  const chartEvents = React.useMemo(() => {
    return {
      rendered: measureCategoryAxis,
      showTip: (params: any) => {
        let indexValue: any;

        if (
          params.dataIndex !== undefined &&
          params.seriesIndex !== undefined
        ) {
          const dataIndex = params.dataIndex;
          if (dataIndex >= 0 && dataIndex < data.length) {
            indexValue = data[dataIndex][index];
          }
        } else if (params.axisValue !== undefined) {
          indexValue = params.axisValue;
        }

        if (indexValue !== undefined) {
          setHoverState(indexValue, chartId, indexType);
        }
      },
      hideTip: () => {
        if (hoveredChartIdRef.current === chartId) {
          setHoverState(null, null, null);
        }
      },
    };
  }, [indexType, data, index, chartId, setHoverState, measureCategoryAxis]);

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

Scatterplot.displayName = "Scatterplot";

export { Scatterplot, type ScatterplotProps };
