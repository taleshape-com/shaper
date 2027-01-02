// SPDX-License-Identifier: MPL-2.0

import { useDateFormats } from "../../contexts/DateFormatContext";
import { toSingleLine } from "../../lib/chartUtils";
import { formatCellValue, formatValue } from "../../lib/render";
import { type Column, isTimeType, type MarkLine } from "../../lib/types";
import { getNameIfSet } from "../../lib/utils";
import { Scatterplot } from "../charts/Scatterplot";

type ScatterProps = {
  chartId: string;
  label?: string;
  subtitle?: string;
  headers: Column[];
  data: (string | number | boolean)[][];
  minTimeValue: number;
  maxTimeValue: number;
  markLines?: MarkLine[];
};

const DashboardScatterplot = ({
  chartId,
  label,
  subtitle,
  headers,
  data,
  markLines,
}: ScatterProps) => {
  const dateFormats = useDateFormats();
  const valueAxisIndex = headers.findIndex((c) => c.tag === "value");
  if (valueAxisIndex === -1) {
    throw new Error("No header with tag 'value'");
  }
  const colorIndex = headers.findIndex((c) => c.tag === "color");
  const valueAxisHeader = headers[valueAxisIndex];
  const valueAxisName = valueAxisHeader.name;
  const categoryIndex = headers.findIndex((c) => c.tag === "category");

  const categories = new Set<string>();
  const colorsByCategory = {} as Record<string, string>;
  const nonCategoryColors = new Set<string>();
  const defaultCategory = toSingleLine(valueAxisName);
  if (categoryIndex === -1) {
    categories.add(defaultCategory);
  }
  const indexAxisIndex = headers.findIndex((c) => c.tag === "index");
  const indexAxisHeader = headers[indexAxisIndex];
  const extraDataByIndexAxis: Record<
    string,
    Record<string, Record<string, [any, Column["type"]]>>
  > = {};
  const dataByIndexAxis = new Map<
    string | number,
    Record<string, string | number>
  >();
  data.forEach((row) => {
    let key =
      typeof row[indexAxisIndex] === "boolean"
        ? row[indexAxisIndex]
          ? "1"
          : "0"
        : row[indexAxisIndex];
    if (key === null) {
      if (
        isTimeType(indexAxisHeader.type) ||
        indexAxisHeader.type === "time" ||
        indexAxisHeader.type === "duration" ||
        indexAxisHeader.type === "number"
      ) {
        return;
      }
      key = "";
    }
    if (!dataByIndexAxis.get(key)) {
      dataByIndexAxis.set(key, {
        [indexAxisHeader.name]: isTimeType(indexAxisHeader.type)
          ? new Date(key).getTime()
          : key,
      });
    }
    const v = dataByIndexAxis.get(key);
    if (v == null) {
      return;
    }
    row.forEach((cell, i) => {
      if (i === indexAxisIndex) {
        return;
      }
      if (i === categoryIndex) {
        return;
      }
      if (i === colorIndex) {
        const color = (cell ?? "").toString();
        if (color.length > 0) {
          if (categoryIndex === -1) {
            v._color = color;
            nonCategoryColors.add(color);
          } else {
            const category = toSingleLine(
              (row[categoryIndex] ?? "").toString(),
            );
            colorsByCategory[category] = color;
          }
        }
        return;
      }
      const c = formatCellValue(cell);
      if (i === valueAxisIndex) {
        if (categoryIndex === -1) {
          v[defaultCategory] = c;
          return;
        }
        const category = toSingleLine((row[categoryIndex] ?? "").toString());
        categories.add(category);
        v[category] = c;
        return;
      }
      const category =
        categoryIndex === -1
          ? ""
          : toSingleLine((row[categoryIndex] ?? "").toString());
      if (!extraDataByIndexAxis[key]) {
        extraDataByIndexAxis[key] = {};
      }
      if (!extraDataByIndexAxis[key][category]) {
        extraDataByIndexAxis[key][category] = {};
      }
      const header = headers[i];
      extraDataByIndexAxis[key][category][header.name] = [c, header.type];
    });
  });
  if (categoryIndex === -1 && nonCategoryColors.size === 1) {
    colorsByCategory[defaultCategory] = nonCategoryColors.values().next()
      .value!;
  }
  const indexType = indexAxisHeader.type;

  return (
    <Scatterplot
      chartId={chartId}
      label={label}
      subtitle={subtitle}
      data={Array.from(dataByIndexAxis.values())}
      extraDataByIndexAxis={extraDataByIndexAxis}
      index={indexAxisHeader.name}
      indexType={indexType}
      valueType={valueAxisHeader.type}
      categories={Array.from(categories)}
      colorsByCategory={colorsByCategory}
      valueFormatter={(n: number, shortFormat?: boolean | number) => {
        return formatValue(
          n,
          valueAxisHeader.type,
          true,
          shortFormat,
          dateFormats,
        ).toString();
      }}
      indexFormatter={(n: number | string, shortFormat?: boolean | number) => {
        return toSingleLine(
          formatValue(n, indexType, true, shortFormat, dateFormats).toString(),
        );
      }}
      xAxisLabel={toSingleLine(getNameIfSet(indexAxisHeader.name))}
      yAxisLabel={toSingleLine(getNameIfSet(valueAxisName))}
      showLegend={categoryIndex !== -1}
      markLines={markLines}
    />
  );
};

export default DashboardScatterplot;
