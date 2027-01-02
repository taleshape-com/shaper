// SPDX-License-Identifier: MPL-2.0

import { useState } from "react";
import { useThrottledCallback } from "use-debounce";
import { formatValue, toCssId } from "../../lib/render";
import type { Column } from "../../lib/types";
import { cx } from "../../lib/utils";
import { Input } from "../tremor/Input";
import { Label } from "../tremor/Label";

type InputProps = {
  label?: string;
  headers: Column[];
  data: (string | number | boolean)[][];
  onChange: (newVars: Record<string, string | string[]>) => void;
  vars?: Record<string, string | string[]>;
  defaultValue?: string;
  idPrefix: string;
  className?: string;
};

function DashboardInput({
  label,
  data,
  headers,
  onChange,
  vars,
  defaultValue,
  idPrefix,
  className,
}: InputProps) {
  const valueIndex = headers.findIndex((header) => header.tag === "hint");
  const varName = headers[valueIndex].name;
  const varField = (vars ?? {})[varName];
  const externalValue =
    (Array.isArray(varField) ? varField[0] : varField) ?? defaultValue;

  // Local state for immediate UI updates
  const [localValue, setLocalValue] = useState(externalValue || "");
  const [prevExternalValue, setPrevExternalValue] = useState(externalValue);

  // Sync local state when external value changes during rendering phase to avoid useEffect cascading renders
  if (externalValue !== prevExternalValue) {
    setLocalValue(externalValue || "");
    setPrevExternalValue(externalValue);
  }

  // Get placeholder from data if available
  const placeholder =
    data.length > 0
      ? formatValue(data[0][valueIndex], headers[valueIndex].type).toString()
      : "";

  // Throttled onChange handler - calls at most every 300ms while user is typing
  const throttledOnChange = useThrottledCallback((value: string) => {
    onChange({ ...vars, [varName]: value });
  }, 500);

  return (
    <div
      className={cx("shaper-input flex items-center print:hidden", className)}
    >
      {label && (
        <Label htmlFor={label} className="ml-3 pr-1 shrink-0">
          {label}:
        </Label>
      )}
      <div className={cx({ ["ml-2"]: !label })}>
        <Input
          id={toCssId(`${idPrefix}${varName}`)}
          value={localValue}
          placeholder={placeholder}
          onChange={(e) => {
            const newValue = e.target.value;
            // Update local state immediately for responsive UI
            setLocalValue(newValue);
            // Throttle the actual API call
            throttledOnChange(newValue.trim());
          }}
          className="mx-auto my-0 min-w-[120px]"
          inputClassName="py-1.5"
        />
      </div>
    </div>
  );
}

export default DashboardInput;
