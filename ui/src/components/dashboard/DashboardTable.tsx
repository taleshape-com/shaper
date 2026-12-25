// SPDX-License-Identifier: MPL-2.0

import React, { useEffect, useMemo, useRef, useState } from "react";
import * as TooltipPrimitives from "@radix-ui/react-tooltip";
import { RiArrowRightUpLine, RiArrowRightDownLine, RiBarChartFill } from "@remixicon/react";
import { Column } from "../../lib/types";
import { formatValue, isJSONType, type DateFormatOptions } from "../../lib/render";
import {
  calculateColumnMaxChars,
  measureVisibleText,
  truncateVisibleText,
} from "../../lib/tableTruncate";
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
import { cx, getRenderMode } from "../../lib/utils";
import TextWithLinks, { TextParts } from "../TextWithLinks";

type TableProps = {
  headers: Column[];
  data: (string | number | boolean | Record<string, any>)[][];
};

function TruncatedCellTooltip ({
  fullText,
  isMono,
  portalContainer,
  children,
}: {
  fullText: string;
  isMono: boolean;
  portalContainer?: HTMLElement;
  children: React.ReactElement;
}) {
  return (
    <TooltipPrimitives.Root>
      <TooltipPrimitives.Trigger asChild>
        {children}
      </TooltipPrimitives.Trigger>
      <TooltipPrimitives.Portal container={portalContainer}>
        <TooltipPrimitives.Content
          side="top"
          sideOffset={6}
          collisionPadding={8}
          className={cx(
            "shaper-table-cell-tooltip visible z-[110] max-w-md max-h-64 overflow-y-auto select-text rounded-md px-3 py-2 text-xs leading-relaxed shadow-md whitespace-pre-wrap break-words",
            "text-ctexti dark:text-dtexti bg-cbgi dark:bg-dbgi",
            isMono && "font-mono",
            "will-change-[transform,opacity]",
            "data-[side=bottom]:animate-slideDownAndFade data-[side=left]:animate-slideLeftAndFade data-[side=right]:animate-slideRightAndFade data-[side=top]:animate-slideUpAndFade data-[state=closed]:animate-hide",
          )}
        >
          <TextWithLinks text={fullText} />
          <TooltipPrimitives.Arrow
            className="border-none fill-cbgi dark:fill-dbgi -translate-y-px"
            width={12}
            height={8}
            aria-hidden="true"
          />
        </TooltipPrimitives.Content>
      </TooltipPrimitives.Portal>
    </TooltipPrimitives.Root>
  );
}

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
  const tableRootRef = useRef<HTMLDivElement>(null);
  const [containerWidth, setContainerWidth] = useState(0);
  const [portalContainer, setPortalContainer] = useState<HTMLElement | undefined>(undefined);
  const isPdf = getRenderMode() === "pdf";

  useEffect(() => {
    const node = tableRootRef.current;
    if (!node) return;

    let scope = node.closest(".shaper-scope") as HTMLElement | null;
    if (!scope || scope === document.documentElement) {
      scope = document.body;
    }
    setPortalContainer(scope);

    const updateWidth = () => {
      const next = node.clientWidth;
      setContainerWidth((prev) => (prev === next ? prev : next));
    };
    updateWidth();

    if (typeof window.ResizeObserver === "undefined") {
      return;
    }
    const ro = new window.ResizeObserver(updateWidth);
    ro.observe(node);
    return () => ro.disconnect();
  }, []);

  const { isSmall, columnNaturalLengths, formattedRows } = useMemo(() => {
    const naturalLengths = headers.map((h) => h.name.length);
    const formatted: string[][] = new Array(data.length);
    let small = false;

    for (let r = 0; r < data.length; r++) {
      const row = data[r];
      const formattedRow: string[] = new Array(headers.length);
      formatted[r] = formattedRow;
      if (!row) continue;
      for (let i = 0; i < headers.length; i++) {
        const header = headers[i];
        if (!header) {
          formattedRow[i] = "";
          continue;
        }
        const item = row[i];
        if (header.tag === "trend" && typeof item === "number") {
          formattedRow[i] = "";
          if (8 > naturalLengths[i]) {
            naturalLengths[i] = 8;
          }
          continue;
        }
        const formattedValue = formatValue(item, header.type, true, undefined, dateFormats).toString();
        formattedRow[i] = formattedValue;
        const { totalLength, maxLineLength } = measureVisibleText(formattedValue);
        if (totalLength > 30) {
          small = true;
        }
        if (maxLineLength > naturalLengths[i]) {
          naturalLengths[i] = maxLineLength;
        }
      }
    }

    return { isSmall: small, columnNaturalLengths: naturalLengths, formattedRows: formatted };
  }, [data, headers, dateFormats]);

  const columnMaxChars = useMemo(
    () => (isPdf ? headers.map(() => null) : calculateColumnMaxChars(headers, columnNaturalLengths, containerWidth, isSmall)),
    [isPdf, headers, columnNaturalLengths, containerWidth, isSmall],
  );

  return (
    <TooltipPrimitives.Provider delayDuration={200} skipDelayDuration={300}>
      <TableRoot ref={tableRootRef} className="h-full overflow-auto flex flex-col">
        <Table className={cx(isSmall && "text-xs")}>
          <TableHead className="z-10">
            <TableRow>
              {headers.map((header, colIndex) => (
                <TableHeaderCell
                  className={cx("text-ctext dark:text-dtext z-10 sticky top-0", {
                    "text-right": alignRight(header),
                    "text-xs": isSmall,
                  })}
                  key={`${header.name}-${colIndex}`}
                >{header.name}</TableHeaderCell>
              ))}
            </TableRow>
          </TableHead>
          {data.length > 0 && (
            <TableBody>
              {
                data.map((items, rowIndex) => (
                  <TableRow key={rowIndex}>
                    {items.map((item, colIndex) => {
                      const header = headers[colIndex];
                      return (
                        <TableCell
                          key={colIndex}
                          className={cx("text-ctext dark:text-dtext", {
                            "text-right": alignRight(header),
                            "text-xs": isSmall,
                          })}
                        >
                          {renderCellContent(
                            header,
                            item,
                            false,
                            isSmall,
                            dateFormats,
                            columnMaxChars[colIndex],
                            portalContainer,
                            formattedRows[rowIndex]?.[colIndex],
                          )}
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
    </TooltipPrimitives.Provider>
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
  return measureVisibleText(formattedValue).totalLength > 30;
};

const renderCellContent = (
  header: Column,
  item: string | number | boolean | null | undefined | Record<string, any>,
  isPivoted?: boolean,
  isSmall?: boolean,
  dateFormats?: DateFormatOptions,
  maxChars?: number | null,
  portalContainer?: HTMLElement,
  preformattedValue?: string,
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
      : preformattedValue ?? formatValue(item, header.type, true, undefined, dateFormats).toString();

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

  const textClassName = cx({
    "font-display": !isJSONType(header.type),
    "font-mono":
      isJSONType(header.type) ||
      header.type === "number" ||
      header.type === "boolean" ||
      header.type === "percent",
    "text-xs": isSmall,
  });

  if (maxChars !== null && maxChars !== undefined && maxChars > 0) {
    const truncation = truncateVisibleText(formattedValue, maxChars);
    if (truncation.truncated) {
      return (
        <>
          <TruncatedCellTooltip
            fullText={formattedValue}
            isMono={isJSONType(header.type)}
            portalContainer={portalContainer}
          >
            <span className={cx(textClassName, "print:hidden")}>
              {truncation.parts ? (
                <TextParts parts={truncation.parts} />
              ) : (
                truncation.plainText
              )}
            </span>
          </TruncatedCellTooltip>
          <span className={cx(textClassName, "hidden print:inline")}>
            <TextWithLinks text={formattedValue} />
          </span>
        </>
      );
    }
  }

  return (
    <span className={textClassName}>
      <TextWithLinks text={formattedValue} />
    </span>
  );
};

const alignRight = (header: Column) => {
  return header.type === "number" || header.type === "percent" || header.type === "duration" || header.type === "boolean";
};

export default DashboardTable;
