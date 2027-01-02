// SPDX-License-Identifier: MPL-2.0

import { Column } from "../../lib/types";
import { formatValue, isNullValue, toCssId } from "../../lib/render";
import NullValue from "../NullValue";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "../tremor/Select";
import { Label } from "../tremor/Label";
import { cx } from "../../lib/utils";

const EMPTY = "<<EMPTY>>";
const NULL_OPTION = "<<NULL>>";

type DropdownProps = {
  label?: string;
  headers: Column[];
  data: (string | number | boolean | null | undefined)[][];
  onChange: (newVars: Record<string, string | string[]>) => void;
  vars?: Record<string, string | string[]>;
  defaultValue?: string;
  idPrefix: string;
  className?: string;
};

function DashboardDropdown ({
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
  const selectedValue = (Array.isArray(varField) ? varField[0] : varField) ?? defaultValue;

  const getItemValue = (rawVal: string | number | boolean | null | undefined) => {
    if (isNullValue(rawVal)) {
      return NULL_OPTION;
    }
    return formatValue(rawVal, headers[valueIndex].type).toString() || EMPTY;
  };
  const matchedRow = selectedValue !== undefined
    ? data.find((row) => formatValue(row[valueIndex], headers[valueIndex].type).toString() === selectedValue)
    : undefined;
  const activeValue = matchedRow ? getItemValue(matchedRow[valueIndex]) : (data.length > 0 ? getItemValue(data[0][valueIndex]) : EMPTY);

  return (
    <div className={cx("shaper-dropdown flex items-center print:hidden", className)}>
      {label && (
        <Label htmlFor={label} className="ml-3 pr-1 shrink-0">
          {label}:
        </Label>
      )}
      <div className={cx("select-none", { ["ml-2"]: !label })}>
        <Select
          onValueChange={(value) => {
            if (value === EMPTY || value === NULL_OPTION) {
              value = "";
            }
            onChange({ ...vars, [varName]: value });
          }}
          value={activeValue}
        >
          <SelectTrigger
            id={toCssId(`${idPrefix}${varName}`)}
            className="mx-auto my-1 data-[state=open]:bg-cbga data-[state=open]:dark:bg-dbga"
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {data.map((row, rowIndex) => {
              const displayValue = row[labelIndex !== -1 ? labelIndex : valueIndex];
              const itemValue = getItemValue(row[valueIndex]);
              return (
                <SelectItem
                  key={`${itemValue}-${rowIndex}`}
                  value={itemValue}
                >
                  {isNullValue(displayValue) ? <NullValue /> : displayValue}
                </SelectItem>
              );
            })}
          </SelectContent>
        </Select>
      </div>
    </div>
  );
}

export default DashboardDropdown;
