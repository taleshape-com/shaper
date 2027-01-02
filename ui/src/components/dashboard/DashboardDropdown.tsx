// SPDX-License-Identifier: MPL-2.0

import { formatValue, toCssId } from "../../lib/render";
import type { Column } from "../../lib/types";
import { cx } from "../../lib/utils";
import { Label } from "../tremor/Label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "../tremor/Select";

const EMPTY = "<<EMPTY>>";

type DropdownProps = {
  label?: string;
  headers: Column[];
  data: (string | number | boolean)[][];
  onChange: (newVars: Record<string, string | string[]>) => void;
  vars?: Record<string, string | string[]>;
  defaultValue?: string;
  idPrefix: string;
  className?: string;
};

function DashboardDropdown({
  label,
  data,
  headers,
  onChange,
  vars,
  defaultValue,
  idPrefix,
  className,
}: DropdownProps) {
  const valueIndex = headers.findIndex((header) => header.tag === "value");
  const labelIndex = headers.findIndex((header) => header.tag === "label");
  const varName = headers[valueIndex].name;
  const varField = (vars ?? {})[varName];
  const selectedValue =
    (Array.isArray(varField) ? varField[0] : varField) ?? defaultValue;

  return (
    <div
      className={cx(
        "shaper-dropdown flex items-center print:hidden",
        className,
      )}
    >
      {label && (
        <Label htmlFor={label} className="ml-3 pr-1 shrink-0">
          {label}:
        </Label>
      )}
      <div className={cx("select-none", { ["ml-2"]: !label })}>
        <Select
          onValueChange={(value) => {
            if (value === EMPTY) {
              value = "";
            }
            onChange({ ...vars, [varName]: value });
          }}
          value={
            selectedValue !== undefined &&
            data.some(
              (row) =>
                formatValue(
                  row[valueIndex],
                  headers[valueIndex].type,
                ).toString() === selectedValue,
            )
              ? selectedValue || EMPTY
              : formatValue(
                  data[0][valueIndex],
                  headers[valueIndex].type,
                ).toString() || EMPTY
          }
        >
          <SelectTrigger
            id={toCssId(`${idPrefix}${varName}`)}
            className="mx-auto my-1 data-[state=open]:bg-cbga data-[state=open]:dark:bg-dbga"
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {data.map((row) => (
              <SelectItem
                key={formatValue(row[valueIndex], headers[valueIndex].type)}
                value={
                  formatValue(
                    row[valueIndex],
                    headers[valueIndex].type,
                  ).toString() || EMPTY
                }
              >
                {row[labelIndex !== -1 ? labelIndex : valueIndex]}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>
    </div>
  );
}

export default DashboardDropdown;
