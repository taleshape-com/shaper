// SPDX-License-Identifier: MPL-2.0

import {
  RiCodeSSlashLine,
  RiDownload2Line,
  RiFileExcel2Line,
  RiFileTextLine,
} from "@remixicon/react";
import React, { useEffect, useRef, useState } from "react";
import {
  downloadTable,
  type TableCellValue,
  type TableExportFormat,
} from "../../lib/tableExport";
import { translate } from "../../lib/translate";
import type { Column } from "../../lib/types";
import { cx } from "../../lib/utils";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "../tremor/DropdownMenu";

interface TableDownloadButtonProps {
  headers: Column[];
  data: TableCellValue[][];
  label?: string;
  className?: string;
  id?: string;
}

const FORMAT_OPTIONS: {
  format: TableExportFormat;
  labelKey: "Save as CSV" | "Save as XLSX" | "Save as JSON";
  Icon: React.ComponentType<{ className?: string }>;
}[] = [
  { format: "csv", labelKey: "Save as CSV", Icon: RiFileTextLine },
  { format: "xlsx", labelKey: "Save as XLSX", Icon: RiFileExcel2Line },
  { format: "json", labelKey: "Save as JSON", Icon: RiCodeSSlashLine },
];

export const TableDownloadButton: React.FC<TableDownloadButtonProps> = ({
  headers,
  data,
  label,
  className,
  id,
}) => {
  const wrapperRef = useRef<HTMLDivElement>(null);
  const isExportingRef = useRef(false);
  const [portalContainer, setPortalContainer] = useState<
    HTMLElement | null | undefined
  >(undefined);

  useEffect(() => {
    const node = wrapperRef.current;
    if (!node) return;
    let scope = node.closest(".shaper-scope") as HTMLElement | null;
    if (!scope || scope === document.documentElement) {
      scope = document.body;
    }
    setPortalContainer(scope);
  }, []);

  const handleDownload = React.useCallback(
    async (format: TableExportFormat) => {
      if (isExportingRef.current) {
        return;
      }
      isExportingRef.current = true;
      try {
        await downloadTable(headers, data, format, label);
      } catch (err) {
        console.error(`Failed to export table as ${format}:`, err);
      } finally {
        isExportingRef.current = false;
      }
    },
    [headers, data, label],
  );

  return (
    <div
      ref={wrapperRef}
      className="absolute inset-0 pointer-events-none print:hidden"
    >
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <button
            type="button"
            className={cx(
              "shaper-table-download-button",
              "absolute top-2 right-2 z-50",
              "p-1.5 rounded-md",
              "bg-cbg dark:bg-dbg",
              "border border-cb dark:border-db",
              "text-ctext dark:text-dtext",
              "hover:bg-cbgs dark:hover:bg-dbgs",
              "transition-all duration-100",
              "opacity-0 group-hover:opacity-100 data-[state=open]:opacity-100 focus-visible:opacity-100",
              "focus:outline-hidden focus:ring-2 focus:ring-cprimary dark:focus:ring-dprimary",
              "pointer-events-auto",
              className,
            )}
            onClick={(e) => {
              e.preventDefault();
              e.stopPropagation();
            }}
            title={translate("Download")}
            aria-label={translate("Download")}
            id={id}
          >
            <RiDownload2Line className="size-4" />
          </button>
        </DropdownMenuTrigger>
        <DropdownMenuContent
          container={portalContainer}
          align="end"
          sideOffset={4}
          className="visible z-[110] min-w-40"
          onClick={(e) => e.stopPropagation()}
          onEscapeKeyDown={(e) => e.stopPropagation()}
        >
          {FORMAT_OPTIONS.map(({ format, labelKey, Icon }) => (
            <DropdownMenuItem
              key={format}
              className="gap-2 hover:bg-cbgs dark:hover:bg-dbgs focus:bg-cbgs dark:focus:bg-dbgs data-[highlighted]:bg-cbgs dark:data-[highlighted]:bg-dbgs"
              onSelect={() => {
                void handleDownload(format);
              }}
            >
              <Icon className="size-4 shrink-0 text-ctext2 dark:text-dtext2" />
              {translate(labelKey)}
            </DropdownMenuItem>
          ))}
        </DropdownMenuContent>
      </DropdownMenu>
    </div>
  );
};
