// SPDX-License-Identifier: MPL-2.0

import { useEffect, useState } from "react";
import { useThrottledCallback } from "use-debounce";
import * as SelectPrimitives from "@radix-ui/react-select";
import { RiExpandUpDownLine } from "@remixicon/react";
import { Column } from "../../lib/types";
import { Button } from "../tremor/Button";
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuTrigger,
} from "../tremor/DropdownMenu";
import { formatValue, isNullValue, toCssId } from "../../lib/render";
import NullValue from "../NullValue";
import { useDateFormats } from "../../contexts/DateFormatContext";
import { translate } from "../../lib/translate";
import { cx } from "../../lib/utils";

const THROTTLE_MS = 3000;

function arraysEqual (a: string[], b: string[]): boolean {
  return a.length === b.length && a.every((v, i) => v === b[i]);
}

type DropdownProps = {
  label?: string;
  headers: Column[];
  data: (string | number | boolean | null | undefined)[][];
  onChange: (newVars: Record<string, string | string[]>) => void;
  vars?: Record<string, string | string[]>;
  defaultValue?: string[];
  idPrefix: string;
  className?: string;
};

function DashboardDropdownMulti ({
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
  const hintIndex = headers.findIndex((header) => header.tag === "hint");
  const varName = headers[valueIndex].name;
  const selectedVal = (vars ?? {})[varName];
  const isDefaultState = selectedVal === undefined || selectedVal === null;
  const allValues = Array.from(new Set(data.map((row) =>
    formatValue(
      row[valueIndex],
      headers[valueIndex].type,
    ).toString(),
  )));
  const externalValArr = !isDefaultState
    ? Array.isArray(selectedVal)
      ? selectedVal
      : [selectedVal]
    : defaultValue !== undefined
      ? defaultValue
      : allValues;

  // Local state for immediate UI updates while throttling dashboard reloads
  const [selectedValArr, setSelectedValArr] = useState<string[]>(externalValArr);
  const [prevExternalValArr, setPrevExternalValArr] = useState<string[]>(externalValArr);
  const [prevVarName, setPrevVarName] = useState<string>(varName);
  const [lastEmittedValArr, setLastEmittedValArr] = useState<string[] | null>(null);
  const [externalSyncCount, setExternalSyncCount] = useState(0);

  if (varName !== prevVarName) {
    setPrevVarName(varName);
    setPrevExternalValArr(externalValArr);
    setSelectedValArr(externalValArr);
    setLastEmittedValArr(null);
    setExternalSyncCount((c) => c + 1);
  } else if (!arraysEqual(externalValArr, prevExternalValArr)) {
    setPrevExternalValArr(externalValArr);
    if (lastEmittedValArr && arraysEqual(externalValArr, lastEmittedValArr)) {
      // Echo of our own throttled update; keep local selection intact in case more clicks occurred
      setLastEmittedValArr(null);
    } else {
      setSelectedValArr(externalValArr);
      setLastEmittedValArr(null);
      setExternalSyncCount((c) => c + 1);
    }
  }

  // Throttle onChange calls to at most once every 3 seconds when toggling options rapidly
  const throttledOnChange = useThrottledCallback((newValArr: string[]) => {
    if (!isDefaultState && arraysEqual(newValArr, externalValArr)) {
      return;
    }
    setLastEmittedValArr(newValArr);
    onChange({ ...vars, [varName]: newValArr });
  }, THROTTLE_MS);

  useEffect(() => {
    if (externalSyncCount > 0) {
      throttledOnChange.cancel();
    }
  }, [externalSyncCount, throttledOnChange]);

  useEffect(() => () => {
    throttledOnChange.cancel();
  }, [throttledOnChange]);

  const handleSelectionChange = (newValArr: string[]) => {
    setSelectedValArr(newValArr);
    throttledOnChange(newValArr);
  };

  const allSelected = allValues.length > 0 && selectedValArr.length === allValues.length;
  const noneSelected = selectedValArr.length === 0;

  const dateFormats = useDateFormats();
  const [isOpen, setIsOpen] = useState(false);

  return (
    <div className={cx("shaper-dropdownmulti ml-2 select-none print:hidden", className)}>
      <DropdownMenu open={isOpen} onOpenChange={setIsOpen}>
        <DropdownMenuTrigger asChild>
          <Button
            variant="secondary"
            className="flex w-full items-center justify-between my-1 data-[state=open]:bg-cbga data-[state=open]:dark:bg-dbga"
            id={toCssId(`${idPrefix}${varName}`)}
          >
            {label ?? varName} (
            {selectedValArr.length})
            <SelectPrimitives.Icon asChild>
              <RiExpandUpDownLine className="ml-2 size-4 shrink-0 text-ctext2 dark:text-dtext2" />
            </SelectPrimitives.Icon>
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent>
          {data.map((row, rowIndex) => {
            const value = formatValue(
              row[valueIndex],
              headers[valueIndex].type,
            );
            const displayValue = row[labelIndex !== -1 ? labelIndex : valueIndex];
            const isChecked = selectedValArr.includes(value.toString());

            return (
              <DropdownMenuCheckboxItem
                key={`${value}-${rowIndex}`}
                checked={isChecked}
                onSelect={(e) => e.preventDefault()}
                onCheckedChange={(checked) => {
                  const valSet = new Set(selectedValArr);
                  if (checked) {
                    valSet.add(value.toString());
                  } else {
                    valSet.delete(value.toString());
                  }
                  handleSelectionChange(Array.from(valSet));
                }}
                hint={
                  hintIndex !== -1
                    ? formatValue(
                      row[hintIndex],
                      headers[hintIndex].type,
                      true,
                      undefined,
                      dateFormats,
                    ).toString()
                    : undefined
                }
              >
                {isNullValue(displayValue) ? <NullValue /> : displayValue}
              </DropdownMenuCheckboxItem>
            );
          })}
          <div className="border-t border-cb dark:border-db mt-1 pt-1">
            <Button
              variant="ghost"
              className="w-full justify-center text-xs"
              onClick={() => {
                if (allSelected && !noneSelected) {
                  // Unselect all - set to empty array
                  handleSelectionChange([]);
                } else {
                  // Select all - set to all values
                  handleSelectionChange(allValues);
                }
              }}
            >
              {allSelected && !noneSelected ? translate("Unselect all") : translate("Select all")}
            </Button>
          </div>
        </DropdownMenuContent>
      </DropdownMenu>
    </div>
  );
}

export default DashboardDropdownMulti;
