// SPDX-License-Identifier: MPL-2.0

import { useDateFormats } from "../../contexts/DateFormatContext";
import { toSingleLine } from "../../lib/chartUtils";
import { formatCellValue, formatValue } from "../../lib/render";
import {
  type Column,
  type ContentSection,
  isDatableType,
  type MarkLine,
} from "../../lib/types";
import { getNameIfSet } from "../../lib/utils";
import { Boxplot } from "../charts/Boxplot";

type BoxplotProps = {
  chartId: string;
  label?: string;
  subtitle?: string;
  headers: Column[];
  data: ContentSection["queries"][number]["rows"];
  markLines?: MarkLine[];
};

const DashboardBoxplot = ({
  chartId,
  label,
  subtitle,
  headers,
  data,
  markLines,
}: BoxplotProps) => {
  const dateFormats = useDateFormats();
  const valueAxisIndex = headers.findIndex((c) => c.tag === "value");
  if (valueAxisIndex === -1) {
    throw new Error("No  header with tag 'value'");
  }
  const valueAxisHeader = headers[valueAxisIndex];
  const valueAxisName = valueAxisHeader.name;
  const indexAxisIndex = headers.findIndex((c) => c.tag === "index");
  const indexAxisHeader =
    indexAxisIndex !== -1 ? headers[indexAxisIndex] : undefined;
  const colorIndex = headers.findIndex((c) => c.tag === "color");
  // TODO: With ECharts there should be a nicer way to show extra columns in the tooltip without aggregating them before.
  const extraDataByIndexAxis: Record<
    string,
    Record<string, [any, Column["type"]]>
  > = {};
  const boxplotData: [number, number, number, number, number][] = [];
  const outliers: [
    number,
    number,
    Record<string, string> | null | undefined,
  ][] = [];
  const xData: string[] = [];
  const colorByIndex = new Map<number, string>();
  data.forEach((row, rowI) => {
    const rawIndexValue = indexAxisIndex !== -1 ? row[indexAxisIndex] : null;
    let key: string | null = null;
    if (rawIndexValue !== null && rawIndexValue !== undefined) {
      key =
        indexAxisHeader && isDatableType(indexAxisHeader.type)
          ? new Date(rawIndexValue as number).toUTCString()
          : toSingleLine(rawIndexValue.toString());
    }
    if (key === null) {
      if (
        !indexAxisHeader ||
        isDatableType(indexAxisHeader.type) ||
        indexAxisHeader.type === "number"
      ) {
        return;
      }
      key = "";
    }
    xData.push(key);
    row.forEach((cell, i) => {
      if (i === valueAxisIndex) {
        if (typeof cell === "object" && cell !== null) {
          if (
            cell.min !== null &&
            cell.min !== undefined &&
            cell.max !== null &&
            cell.max !== undefined
          ) {
            boxplotData.push([cell.min, cell.q1, cell.q2, cell.q3, cell.max]);
            cell.outliers?.forEach((outlier: any) => {
              outliers.push([rowI, outlier.value, outlier.info]);
            });
          } else {
            boxplotData.push([
              null as any,
              null as any,
              null as any,
              null as any,
              null as any,
            ]);
          }
        } else {
          boxplotData.push([
            null as any,
            null as any,
            null as any,
            null as any,
            null as any,
          ]);
        }
        return;
      }
      if (i === colorIndex) {
        const color = (cell ?? "").toString();
        colorByIndex.set(rowI, color);
        return;
      }
      const c = formatCellValue(cell);
      if (i === indexAxisIndex) {
        return;
      }
      const extraData = extraDataByIndexAxis[key];
      const header = headers[i];
      if (extraData != null) {
        extraData[header.name] = [c, header.type];
      } else {
        extraDataByIndexAxis[key] = { [header.name]: [c, header.type] };
      }
    });
  });
  const indexType = indexAxisHeader?.type ?? "string";

  return (
    <Boxplot
      chartId={chartId}
      label={label}
      subtitle={subtitle}
      data={boxplotData}
      outliers={outliers}
      xData={xData}
      extraDataByIndexAxis={extraDataByIndexAxis}
      indexType={indexType}
      colorByIndex={colorByIndex}
      valueFormatter={(n: number, shortFormat?: boolean | number) => {
        return formatValue(
          n,
          "number",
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
      xAxisLabel={
        indexAxisHeader ? toSingleLine(getNameIfSet(indexAxisHeader.name)) : ""
      }
      yAxisLabel={toSingleLine(getNameIfSet(valueAxisName))}
      markLines={markLines}
    />
  );
};

export default DashboardBoxplot;
