// SPDX-License-Identifier: MPL-2.0

import type { BarSeriesOption } from "echarts/charts";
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
  getCategoryYAxisLabelLayout,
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
import { translate } from "../../lib/translate";
import { type Column, isDatableType, type MarkLine } from "../../lib/types";
import { cx } from "../../lib/utils";
import { EChart } from "./EChart";
import { useCategoryAxisLength } from "./useCategoryAxisLength";

const chartPadding = 16;

interface BarChartProps extends React.HTMLAttributes<HTMLDivElement> {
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
  layout: "vertical" | "horizontal";
  type: "default" | "stacked";
  markLines?: MarkLine[];
}

const BarChart = (props: BarChartProps) => {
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
    layout,
    type,
    chartId,
    label,
    subtitle,
    markLines,
    ...other
  } = props;

  const chartRef = useRef<ECharts | null>(null);
  const hoveredChartIdRef = useRef<string | null>(null);
  const [chartWidth, setChartWidth] = React.useState(450);
  const [chartHeight, setChartHeight] = React.useState(300);
  const [fontsReadyCount, setFontsReadyCount] = React.useState(0);

  const isTimestampData = isDatableType(indexType);
  const isNumericData = indexType === "number" || indexType === "percent";
  const isContinuousData = isTimestampData || isNumericData;

  const dataCopy = React.useMemo(() => {
    // We treat vertical timestamp data as categories.
    let result = data;
    if (layout === "vertical" && isTimestampData) {
      result = data.map((item) => {
        return {
          ...item,
          // Since we treat index as category, it will be converted to text. Cannot keep date in the original number format.
          [index]: new Date(item[index]).toISOString(),
        };
      });
    }

    if (markLines && markLines.length > 0) {
      if (layout === "vertical") {
        // In vertical layout, Y is the category/index axis
        const existingY = new Set(result.map((item) => String(item[index])));
        const missingYLines: Record<string, any>[] = [];
        for (const m of markLines) {
          if (m.isYAxis) {
            let catVal: string;
            if (isTimestampData) {
              const d = new Date(m.value);
              catVal = isNaN(d.getTime()) ? String(m.value) : d.toISOString();
            } else {
              catVal = String(m.value);
            }
            if (!existingY.has(catVal)) {
              existingY.add(catVal);
              missingYLines.push({ [index]: catVal });
            }
          }
        }
        if (missingYLines.length > 0) {
          result = [...result, ...missingYLines];
        }
      } else if (!isContinuousData) {
        // In horizontal layout, X is the category axis if !isContinuousData
        const existingX = new Set(result.map((item) => String(item[index])));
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
          result = [...result, ...missingXLines];
        }
      }
    }

    return result;
  }, [data, layout, isTimestampData, isContinuousData, index, markLines]);

  const hasMarkLines = Boolean(markLines && markLines.length > 0);
  const isEmpty = dataCopy.length === 0;
  const isCompletelyEmpty = isEmpty && !hasMarkLines;
  const categoryAxis = layout === "vertical" ? "y" : "x";
  const isCategoryAxis =
    (layout === "vertical" || !isContinuousData) && !isCompletelyEmpty;
  const continuousXValues = React.useMemo(
    () =>
      layout === "horizontal" && isContinuousData && !isCompletelyEmpty
        ? getSortedContinuousValues(dataCopy, index)
        : undefined,
    [dataCopy, index, layout, isContinuousData, isCompletelyEmpty],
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
    categoryAxis,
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
      type,
      markLines,
      fontsReadyCount,
    ],
    isCategoryAxis ? undefined : continuousXSpan,
  );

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
        truncateTime: layout === "vertical",
      }),
    [
      hoveredIndex,
      hoveredIndexType,
      indexType,
      hoveredChartId,
      chartId,
      layout,
    ],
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
          if (layout === "horizontal") {
            if (m.isYAxis) {
              const num = extractMarkLineNumber(m.value, false);
              if (num !== undefined) yLineValues.push(num);
            } else if (isContinuousData) {
              const num = extractMarkLineNumber(m.value, isTimestampData);
              if (num !== undefined) xLineValues.push(num);
            }
          } else {
            // layout === "vertical"
            if (!m.isYAxis) {
              const num = extractMarkLineNumber(m.value, false);
              if (num !== undefined) xLineValues.push(num);
            }
          }
        }
      }

      const isStackedPercent = type === "stacked" && valueType === "percent";

      const yAxisBounds =
        layout === "horizontal"
          ? getMarkLineAxisBounds(yLineValues, {
              scale: false,
              isStackedPercent,
            })
          : { min: undefined, max: undefined };

      const xAxisBounds =
        layout === "vertical"
          ? getMarkLineAxisBounds(xLineValues, {
              scale: false,
              isStackedPercent,
            })
          : isContinuousData
            ? getMarkLineAxisBounds(xLineValues, {
                scale: isNumericData,
                isTime: isTimestampData,
              })
            : { min: undefined, max: undefined };

      // Set up chart options
      const series: BarSeriesOption[] = cleanCategories.map(
        (category, catIndex) => {
          const origCategory = categories[catIndex] ?? category;
          return {
            name: category,
            id: category,
            type: "bar" as const,
            barGap: "3%",
            barMaxWidth:
              dataCopy.length === 1
                ? layout === "horizontal"
                  ? "50%"
                  : "25%"
                : undefined,
            stack: type === "stacked" ? "stack" : category,
            cursor: "crosshair",
            data:
              isContinuousData && layout === "horizontal"
                ? dataCopy.map((item) => {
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
            itemStyle: {
              color: categoryColors.get(category),
            },
            emphasis: {
              focus: "series",
            },
            animationDelay: 100,
            animationDelayUpdate: 100,
          };
        },
      );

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

        const xCategories =
          layout === "horizontal" && !isContinuousData
            ? dataCopy.map((item) => item[index])
            : undefined;
        let continuousXMin: number | undefined;
        let continuousXMax: number | undefined;
        if (layout === "horizontal" && isContinuousData) {
          const dataXNumbers = dataCopy
            .map((item) => extractMarkLineNumber(item[index], isTimestampData))
            .filter((n): n is number => n !== undefined);
          const allXValues = [...dataXNumbers, ...xLineValues];
          if (allXValues.length > 0) {
            continuousXMin = Math.min(...allXValues);
            continuousXMax = Math.max(...allXValues);
          }
        } else if (layout === "vertical") {
          const valNumbers: number[] = [];
          dataCopy.forEach((item) => {
            cleanCategories.forEach((cat, idx) => {
              const origCat = categories[idx] ?? cat;
              const val = item[cat] ?? item[origCat];
              if (val != null && !isNaN(Number(val))) {
                valNumbers.push(Number(val));
              }
            });
          });
          const allXValues = [0, ...valNumbers, ...xLineValues];
          continuousXMin = Math.min(...allXValues);
          continuousXMax = Math.max(...allXValues);
        }

        series.push({
          type: "bar" as const,
          stack: type === "stacked" ? "stack" : categories[0],
          markLine: {
            silent: true,
            symbol: "none",
            animation: false,
            data: markLines.map((m) => {
              const isGoalLine =
                layout === "horizontal" ? m.isYAxis : !m.isYAxis;
              let xVal: any;
              let yVal: any;
              if (layout === "horizontal") {
                if (m.isYAxis) {
                  const num = extractMarkLineNumber(m.value, false);
                  yVal = num !== undefined ? num : m.value;
                } else {
                  xVal = !isContinuousData ? String(m.value) : m.value;
                }
              } else {
                // layout === "vertical"
                if (!m.isYAxis) {
                  const num = extractMarkLineNumber(m.value, false);
                  xVal = num !== undefined ? num : m.value;
                } else {
                  if (isDatableType(indexType)) {
                    const d = new Date(m.value);
                    yVal = isNaN(d.getTime())
                      ? String(m.value)
                      : d.toISOString();
                  } else {
                    yVal = String(m.value);
                  }
                }
              }
              const alignment = !m.isYAxis
                ? getMarkLineLabelAlignment(m.value, {
                    isContinuous: layout === "vertical" || isContinuousData,
                    categories: xCategories,
                    min: continuousXMin,
                    max: continuousXMax,
                  })
                : undefined;
              return {
                xAxis: xVal,
                yAxis: yVal,
                symbol: isGoalLine ? "none" : "circle",
                symbolSize: 6.5,
                lineStyle: {
                  color: textColorSecondary,
                  type: "dashed",
                  width: isGoalLine ? 1.2 : 1.0,
                  opacity: isGoalLine ? 0.5 : 0.8,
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
                  opacity: isGoalLine ? 0.5 : 0.8,
                  width: m.isYAxis ? chartWidth / 3 : chartHeight / 2,
                  overflow: "truncate",
                  textBorderColor: backgroundColorSecondary,
                  textBorderWidth: !m.isYAxis && multiEventLines ? 2 : 0,
                },
              };
            }),
          },
        });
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
          ? 36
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
      const xData =
        layout === "horizontal" && !isContinuousData
          ? dataCopy.map((item) => item[index])
          : undefined;
      const rawCustomValues = continuousXValues;
      const xValues =
        layout === "horizontal"
          ? isContinuousData
            ? rawCustomValues
            : xData
          : undefined;
      const xSpace =
        chartWidth - 2 * chartPadding + (cleanYAxisLabel ? 50 : 30);
      const shortenLabel =
        layout === "horizontal"
          ? xValues && xValues.length > 0
            ? (xSpace / xValues.length) * (0.1 + 0.00004 * xSpace)
            : true
          : false;
      const customValues = isCompletelyEmpty ? undefined : rawCustomValues;

      const gridLeft = (cleanYAxisLabel ? 45 : 15) + chartPadding;
      const gridRight = 16 + chartPadding + (cleanYAxisLabel ? 20 : 0);
      const gridTop = 10 + legendTopOffset + labelTopOffset + chartPadding;
      const gridBottom = (cleanXAxisLabel ? 32 : 8) + chartPadding;
      const labelFont = `12px ${chartFont}`;
      // Rough estimate of the width taken by the value axis labels.
      const valueAxisLabelSpace = 30;
      // Category axis labels are laid out at a regular interval instead of relying on hideOverlap,
      // which would hide labels irregularly.
      const xCategoryLabelLayout =
        layout === "horizontal" && xData && !isCompletelyEmpty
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
      const yCategoryLabelLayout =
        layout === "vertical" && !isCompletelyEmpty
          ? getCategoryYAxisLabelLayout(
              dataCopy.length,
              categoryAxisLength ?? chartHeight - gridTop - gridBottom - 20,
            )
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
          hideDelay: 200, // Increase hide delay to prevent flickering
          showDelay: 0, // Show immediately
          borderRadius: 5,
          borderWidth: 0,
          backgroundColor: backgroundColorSecondary,
          textStyle: {
            fontFamily: chartFont,
            color: textColor,
          },
          formatter: (params: any) => {
            const indexDim = layout === "horizontal" ? "x" : "y";
            const axisData = params.find(
              (item: any) => item?.axisDim === indexDim,
            );
            const hoverValue = axisData?.axisValue;
            const title = indexFormatter(
              indexType === "duration" || indexType === "time"
                ? new Date(hoverValue).getTime()
                : hoverValue,
              xSpace / 6.5,
            );

            let tooltipContent = `<div class="text-sm font-medium">${echartsEncode(title)}</div>`;

            if (
              type === "stacked" &&
              (valueType === "number" || valueType === "duration")
            ) {
              const rawTotal = params.reduce((sum: number, item: any) => {
                if (item.axisDim !== indexDim) {
                  return sum; // Skip non-index axis items
                }
                let value: number;
                if (
                  isContinuousData &&
                  layout === "horizontal" &&
                  Array.isArray(item.value) &&
                  item.value.length >= 2
                ) {
                  value = item.value[1] as number;
                } else {
                  value = item.value as number;
                }

                // Only include valid values in the total
                if (value === null || value === undefined || isNaN(value)) {
                  return sum;
                }

                return sum + value;
              }, 0);
              const total = parseFloat(rawTotal.toPrecision(15));
              tooltipContent += `<div class="flex justify-between space-x-2 mt-2">
              <span class="font-medium">${echartsEncode(translate("TOTAL"))}</span>
              <span>${echartsEncode(valueFormatter(total))}</span>
            </div>`;
            }

            const extraData = extraDataByIndexAxis[hoverValue];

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

            // Use a Set to track shown categories
            tooltipContent += '<div class="mt-2">';
            params.forEach((param: any) => {
              if (param.axisDim !== indexDim) {
                return; // Skip non-index axis items
              }
              let value: number;
              if (
                isContinuousData &&
                layout === "horizontal" &&
                Array.isArray(param.value) &&
                param.value.length >= 2
              ) {
                value = param.value[1] as number;
              } else {
                value = param.value as number;
              }

              // Skip categories with missing or null values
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
          itemGap: legendItemGap,
          itemHeight: 10,
          itemWidth: 10,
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
        },
        grid: {
          left: gridLeft,
          right: gridRight,
          top: gridTop,
          bottom: gridBottom,
          outerBoundsMode: "same",
          outerBoundsContain: "axisLabel",
        },
        xAxis: {
          type: isCompletelyEmpty
            ? layout === "vertical"
              ? ("value" as const)
              : ("category" as const)
            : layout === "vertical"
              ? ("value" as const)
              : isTimestampData
                ? ("time" as const)
                : isNumericData
                  ? ("value" as const)
                  : ("category" as const),
          data: isCompletelyEmpty
            ? layout === "vertical"
              ? undefined
              : ["", "", "", "", ""]
            : layout === "vertical"
              ? undefined
              : isContinuousData
                ? undefined
                : isEmpty && (!xData || xData.length === 0)
                  ? [""]
                  : xData,
          min:
            isCompletelyEmpty && layout === "vertical"
              ? 0
              : layout === "vertical"
                ? xAxisBounds.min
                : isContinuousData
                  ? xAxisBounds.min
                  : undefined,
          max:
            isCompletelyEmpty && layout === "vertical"
              ? 4
              : layout === "vertical"
                ? xAxisBounds.max
                : isContinuousData
                  ? xAxisBounds.max
                  : undefined,
          interval: isCompletelyEmpty && layout === "vertical" ? 1 : undefined,
          show: true,
          scale:
            !isCompletelyEmpty && layout === "horizontal" && isNumericData
              ? true
              : undefined,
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
                return layout === "vertical" ? "000" : " ";
              }
              if (layout === "horizontal") {
                return toSingleLine(
                  indexFormatter(
                    indexType === "duration" || indexType === "time"
                      ? new Date(value).getTime()
                      : value,
                    shortenLabel,
                  ),
                );
              }
              return toSingleLine(valueFormatter(value, true));
            },
            color: isCompletelyEmpty ? "transparent" : textColorSecondary,
            fontFamily: chartFont,
            fontSize: 12,
            interval: getCategoryLabelInterval(xCategoryLabelLayout),
            rotate: xCategoryLabelLayout?.rotate ?? 0,
            width: xCategoryLabelLayout?.width,
            overflow: "truncate",
            hideOverlap: !xCategoryLabelLayout && !xContinuousLabelValues,
            padding: [4, 8, 4, 8],
          },
          axisPointer: {
            type: "line",
            show: !isEmpty && (layout === "horizontal" || dataCopy.length > 1),
            triggerEmphasis: layout === "horizontal",
            triggerOn: "mousemove",
            triggerTooltip: layout === "horizontal",
            lineStyle: {
              color: referenceLineColor,
              type: "solid",
              width: 0.65,
            },
            label: {
              show: !isEmpty && data.length > 1,
              formatter: (params: any) => {
                if (layout === "horizontal") {
                  return toSingleLine(
                    indexFormatter(
                      indexType === "number" && params.value > 1
                        ? Math.round(params.value)
                        : indexType === "duration" || indexType === "time"
                          ? new Date(params.value).getTime()
                          : params.value,
                      xSpace / 5.8,
                    ),
                  );
                }
                return toSingleLine(
                  valueFormatter(
                    valueType === "number" && params.value > 1
                      ? Math.round(params.value)
                      : params.value,
                    true,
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
            show:
              layout === "vertical" ? isEmpty || dataCopy.length > 1 : false,
            lineStyle: {
              color: borderColor,
            },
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
          type: isCompletelyEmpty
            ? layout === "horizontal"
              ? ("value" as const)
              : ("category" as const)
            : layout === "horizontal"
              ? ("value" as const)
              : ("category" as const),
          data: isCompletelyEmpty
            ? layout === "vertical"
              ? ["", "", "", "", ""]
              : undefined
            : layout === "vertical"
              ? isEmpty && (!dataCopy || dataCopy.length === 0)
                ? [""]
                : dataCopy.map((item) => item[index])
              : undefined,
          min:
            isCompletelyEmpty && layout === "horizontal"
              ? 0
              : layout === "horizontal"
                ? yAxisBounds.min
                : undefined,
          max:
            isCompletelyEmpty && layout === "horizontal"
              ? 4
              : layout === "horizontal"
                ? yAxisBounds.max
                : undefined,
          interval:
            isCompletelyEmpty && layout === "horizontal" ? 1 : undefined,
          show: true,
          axisLabel: {
            show: true,
            formatter: (value: any) => {
              if (isCompletelyEmpty) {
                return layout === "horizontal" ? "000" : " ";
              }
              if (layout === "horizontal") {
                return toSingleLine(valueFormatter(value, true));
              }
              return toSingleLine(
                indexFormatter(
                  indexType === "duration" || indexType === "time"
                    ? new Date(value).getTime()
                    : value,
                  xSpace / 30,
                ),
              );
            },
            color: isCompletelyEmpty ? "transparent" : textColorSecondary,
            fontFamily: chartFont,
            fontSize: yCategoryLabelLayout?.fontSize ?? 12,
            showMinLabel:
              !yCategoryLabelLayout ||
              isCategoryLabelShown(yCategoryLabelLayout, 0),
            showMaxLabel:
              !yCategoryLabelLayout ||
              isCategoryLabelShown(yCategoryLabelLayout, dataCopy.length - 1),
            interval: getCategoryLabelInterval(yCategoryLabelLayout),
            width:
              layout === "vertical"
                ? Math.max(60, Math.floor(chartWidth * 0.35))
                : undefined,
            overflow: "truncate",
            padding: layout === "vertical" ? [0, 8, 0, 8] : [4, 8, 4, 8], // Add padding around labels
            hideOverlap: !yCategoryLabelLayout,
          },
          axisPointer: {
            type: "line",
            show: !isEmpty && (layout === "vertical" || dataCopy.length > 1),
            triggerEmphasis: layout === "vertical",
            triggerOn: "mousemove",
            lineStyle: {
              color: referenceLineColor,
              type: "solid",
              width: 0.65,
            },
            label: {
              show:
                !isEmpty && (layout === "horizontal" || dataCopy.length > 1),
              formatter: (params: any) => {
                if (layout === "horizontal") {
                  return toSingleLine(
                    valueFormatter(
                      valueType === "number" && params.value > 1
                        ? Math.round(params.value)
                        : params.value,
                    ),
                  );
                }
                return toSingleLine(
                  indexFormatter(
                    indexType === "number" && params.value > 1
                      ? Math.round(params.value)
                      : indexType === "duration" || indexType === "time"
                        ? new Date(params.value).getTime()
                        : params.value,
                    xSpace / 5.8,
                  ),
                );
              },
              fontFamily: chartFont,
              margin: 10,
              color: textColorInverted,
              backgroundColor: backgroundColorInverted,
            },
          },
          axisLine: {
            show: false,
          },
          axisTick: {
            show: false,
          },
          splitLine: {
            show:
              layout === "horizontal" ? isEmpty || dataCopy.length > 1 : false,
            lineStyle: {
              color: borderColor,
            },
          },
        },
        series: isCompletelyEmpty ? [] : series,
        // We use a graphic element to display the y-axis label instead of the axis name
        // since the name can overlap with the axis labels.
        // See https://github.com/apache/echarts/issues/12415#issuecomment-2285226567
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
      layout,
      type,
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
          return measureCategoryAxisLength(
            chart,
            categoryAxis,
            dataCopy.length,
          );
        }
        if (!isCategoryAxis && continuousXSpan) {
          return measureContinuousAxisSpan(
            chart,
            categoryAxis,
            continuousXSpan[0],
            continuousXSpan[1],
          );
        }
        return undefined;
      },
    }),
    [
      buildChartOptions,
      isCategoryAxis,
      dataCopy.length,
      categoryAxis,
      continuousXSpan,
    ],
  );

  useChartExport(chartId, exportConfig);

  useEffect(() => {
    const chart = chartRef.current;
    if (!chart || data.length === 0) {
      return;
    }
    const { referenceLineColor } = getThemeColors(isDarkMode, chartId);
    const hoverAxisValue =
      isHovering == null
        ? null
        : data.length === 1
          ? getSinglePointHoverValue(data[0][index], isHovering, indexType)
          : isHovering;
    const series: BarSeriesOption[] = [
      {
        id: "shaper-hover-reference-line",
        type: "bar" as const,
        stack: type === "stacked" ? "stack" : categories[0],
        markLine: {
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
          data:
            hoverAxisValue != null
              ? [
                  {
                    [layout === "horizontal" ? "xAxis" : "yAxis"]:
                      isTimestampData && layout === "vertical"
                        ? new Date(hoverAxisValue).toISOString()
                        : hoverAxisValue,
                  },
                ]
              : [],
        },
      },
    ];
    chart.setOption({ series }, { lazyUpdate: true });
  }, [
    data,
    index,
    categories,
    indexType,
    isTimestampData,
    isDarkMode,
    layout,
    type,
    isHovering,
    chartId,
  ]);

  // Event handlers for the EChart component
  const chartEvents = React.useMemo(() => {
    return {
      rendered: measureCategoryAxis,
      // Add tooltip event handler
      showTip: (params: any) => {
        let dataIndex = -1;
        let indexValue: any;

        if (layout === "vertical") {
          // Safely access nested properties for vertical layout
          const dataByCoordSys =
            Array.isArray(params?.dataByCoordSys) &&
            params.dataByCoordSys.length > 0
              ? params.dataByCoordSys[0]
              : undefined;
          if (dataByCoordSys?.dataByAxis) {
            const yAxisData = dataByCoordSys.dataByAxis.find(
              (item: any) => item?.axisDim === "y",
            );
            if (yAxisData?.value !== undefined) {
              dataIndex = yAxisData.value;
            }
          }
        } else {
          // For horizontal layout, use standard params
          if (
            params?.dataIndex !== undefined &&
            params?.seriesIndex !== undefined
          ) {
            dataIndex = params.dataIndex;
          } else if (params?.axisValue !== undefined) {
            indexValue = params.axisValue;
          }
        }

        // Only try to get indexValue from data if we have a valid dataIndex
        if (dataIndex >= 0 && dataIndex < data.length) {
          const item = data[dataIndex];
          if (item && index in item) {
            indexValue = item[index];
          }
        }

        if (indexValue !== undefined) {
          setHoverState(indexValue, chartId, indexType);
        }
      },
      // Also handle tooltip hide to clear hover state
      hideTip: () => {
        // Always clear hover state when tooltip is hidden
        if (hoveredChartIdRef.current === chartId) {
          setHoverState(null, null, null);
        }
      },
    };
  }, [
    data,
    index,
    chartId,
    setHoverState,
    indexType,
    layout,
    measureCategoryAxis,
  ]);

  // Handle chart instance reference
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

BarChart.displayName = "BarChart";

export { BarChart, type BarChartProps };
