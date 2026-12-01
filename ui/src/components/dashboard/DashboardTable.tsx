// SPDX-License-Identifier: MPL-2.0

import { useMemo } from "react";
import { RiArrowRightUpLine, RiArrowRightDownLine, RiBarChartFill } from "@remixicon/react";
import { Column } from "../../lib/types";
import { formatValue, isJSONType, type DateFormatOptions } from "../../lib/render";
import { useDateFormats } from "../../contexts/DateFormatContext";
import { translate } from "../../lib/translate";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeaderCell,
  TableRoot,
  TableRow,
} from "../tremor/Table";
import { cx } from "../../lib/utils";
import TextWithLinks from "../TextWithLinks";

type TableProps = {
  headers: Column[];
  data: (string | number | boolean | Record<string, any>)[][];
};

export function PivotedTable ({ entries }: { entries: [string, any][] }) {
  const dateFormats = useDateFormats();
  const isSmall = useMemo(() => {
    return entries.some(([key, item]) => {
      const fieldType: Column["type"] =
        typeof item === "number"
          ? "number"
          : typeof item === "boolean"
            ? "boolean"
            : typeof item === "object" && item !== null
              ? "object"
              : "string";
      return isCellLong(item, {
        name: key,
        type: fieldType,
        nullable: true,
        tag: "",
      }, dateFormats);
    });
  }, [entries, dateFormats]);

  return (
    <TableRoot className="h-full overflow-auto">
      <Table className={cx(isSmall && "text-xs")}>
        <TableBody>
          {entries.map(([key, item]) => {
            const fieldType: Column["type"] =
              typeof item === "number"
                ? "number"
                : typeof item === "boolean"
                  ? "boolean"
                  : typeof item === "object" && item !== null
                    ? "object"
                    : "string";
            const header: Column = {
              name: key,
              type: fieldType,
              nullable: true,
              tag: "",
            };
            return (
              <TableRow key={key}>
                <TableHeaderCell
                  scope="row"
                  className={cx(
                    "text-ctext dark:text-dtext py-2.5 font-medium font-display whitespace-nowrap w-px pr-6 font-semibold",
                    { "text-xs": isSmall },
                  )}
                >
                  {key}
                </TableHeaderCell>
                <TableCell
                  className={cx(
                    "text-ctext dark:text-dtext py-2.5 whitespace-normal",
                    { "text-xs": isSmall },
                  )}
                >
                  {renderCellContent(header, item, true, isSmall, dateFormats)}
                </TableCell>
              </TableRow>
            );
          })}
        </TableBody>
      </Table>
    </TableRoot>
  );
}

function DashboardTable ({ headers, data }: TableProps) {
  const dateFormats = useDateFormats();
  const isSmall = useMemo(() => {
    return data.some((row) =>
      row?.some((item, index) => isCellLong(item, headers[index], dateFormats)),
    );
  }, [data, headers, dateFormats]);

  return (
    <TableRoot className="h-full overflow-auto flex flex-col">
      <Table className={cx(isSmall && "text-xs")}>
        <TableHead className="z-10">
          <TableRow>
            {headers.map((header) => (
              <TableHeaderCell
                className={cx("text-ctext dark:text-dtext z-10 sticky top-0", {
                  "text-right": alignRight(header),
                  "text-xs": isSmall,
                })}
                key={header.name}
              >{header.name}</TableHeaderCell>
            ))}
          </TableRow>
        </TableHead>
        {data.length > 0 && (
          <TableBody>
            {
              data.map((items, index) => (
                <TableRow key={index}>
                  {items.map((item, index) => {
                    const header = headers[index];
                    return (
                      <TableCell
                        key={index}
                        className={cx("text-ctext dark:text-dtext", {
                          "text-right": alignRight(header),
                          "text-xs": isSmall,
                        })}
                      >
                        {renderCellContent(header, item, false, isSmall, dateFormats)}
                      </TableCell>
                    );
                  })}
                </TableRow>
              ))
            }
          </TableBody>
        )}
      </Table>
      {data.length === 0 && (
        <div className="sticky left-0 flex-1 min-h-[140px] flex items-center justify-center p-4 text-ctext2 dark:text-ctext2">
          <div className="text-center">
            <RiBarChartFill
              className="mx-auto size-9"
              aria-hidden={true}
            />
            <p className="mt-2 font-medium">
              {translate("No Data")}
            </p>
          </div>
        </div>
      )}
    </TableRoot>
  );
}

const isCellLong = (
  item: string | number | boolean | null | undefined | Record<string, any>,
  header?: Column,
  dateFormats?: DateFormatOptions,
) => {
  if (!header) return false;
  if (header.tag === "trend" && typeof item === "number") {
    return false;
  }
  const formattedValue = formatValue(item, header.type, true, undefined, dateFormats).toString();
  return formattedValue.length > 30;
};

const renderCellContent = (
  header: Column,
  item: string | number | boolean | null | undefined | Record<string, any>,
  isPivoted?: boolean,
  isSmall?: boolean,
  dateFormats?: DateFormatOptions,
) => {
  let percent = undefined;
  let percentDisplay = undefined;

  if (header.tag === "trend" && typeof item === "number") {
    // Calculate the percentage change: -100 * (1 - item) = 100 * (item - 1)
    const percentValue = -100 * (1 - item);

    // Format based on the specified ranges
    if (percentValue > -0.0001 && percentValue < 0.0001) {
      percent = percentValue; // Keep the actual value to determine direction
      percentDisplay = "0";
    } else if (percentValue > -1 && percentValue < 1) {
      percent = Math.round(percentValue * 10000) / 10000; // Round to 4 decimal places
      percentDisplay = percent.toString();
    } else if (percentValue > -10 && percentValue < 10) {
      percent = Math.round(percentValue * 100) / 100; // Round to 2 decimal places
      percentDisplay = percent.toString();
    } else {
      percent = Math.round(percentValue); // Round without decimal places
      percentDisplay = percent.toString();
    }
  }

  const formattedValue =
    percent !== undefined
      ? ""
      : formatValue(item, header.type, true, undefined, dateFormats).toString();

  if (percent !== undefined) {
    if (percent === 0) return "-";
    return (
      <div
        className={cx(
          "rounded px-1.5 py-1 font-medium flex flex-nowrap items-center justify-center text-ctexti bg-cbgi dark:text-dtexti dark:bg-dbgi opacity-55",
          isSmall ? "text-xs" : "text-sm",
          isPivoted ? "inline-flex w-fit -my-0.5" : "ml-2 -my-1 max-w-28 ml-auto",
        )}
      >
        {percent > 0 ? "+" : ""}
        {percentDisplay}%{
          percent > 0 ? (
            <RiArrowRightUpLine className="ml-1 size-4 shrink-0 text-ctexti dark:text-dtexti" />
          ) : (
            <RiArrowRightDownLine className="ml-1 size-4 shrink-0 text-ctexti dark:text-dtexti" />
          )
        }
      </div>
    );
  }

  return (
    <span
      className={cx({
        "font-display": !isJSONType(header.type),
        "font-mono":
          isJSONType(header.type) ||
          header.type === "number" ||
          header.type === "boolean" ||
          header.type === "percent",
        "text-xs": isSmall,
      })}
    >
      <TextWithLinks text={formattedValue} />
    </span>
  );
};

const alignRight = (header: Column) => {
  return header.type === "number" || header.type === "percent" || header.type === "duration" || header.type === "boolean";
};

export default DashboardTable;
