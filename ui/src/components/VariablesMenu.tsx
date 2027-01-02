// SPDX-License-Identifier: MPL-2.0

import {
  RiAddLine,
  RiAlertLine,
  RiCloseLine,
  RiDeleteBinLine,
  RiEditLine,
  RiEqualizerLine,
  RiLockLine,
} from "@remixicon/react";
import { useState } from "react";
import { useAuth, type Variables } from "../lib/auth";
import { getSystemConfig } from "../lib/system";
import { cx } from "../lib/utils";
import {
  computeMissingVariables,
  findDuplicateVariableKey,
} from "../lib/variablesUtils";
import { Button } from "./tremor/Button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from "./tremor/Dialog";
import { Input } from "./tremor/Input";
import { Tooltip } from "./tremor/Tooltip";

interface ArrayValueItem {
  id: string;
  value: string;
}

interface VariableItem {
  id: string;
  key: string;
  type: "string" | "array";
  stringValue: string;
  arrayValues: ArrayValueItem[];
}

interface VariablesMenuProps {
  onVariablesChange?: () => void;
  unsetVariables?: string[];
}

function generateId(): string {
  return Math.random().toString(36).substring(2, 9);
}

function makeArrayItem(value = ""): ArrayValueItem {
  return { id: generateId(), value };
}

function variablesToItems(vars: Variables): VariableItem[] {
  return Object.entries(vars).map(([key, value]) => {
    if (Array.isArray(value)) {
      return {
        id: generateId(),
        key,
        type: "array",
        stringValue: "",
        arrayValues: value.map((v) => makeArrayItem(v)),
      };
    }
    return {
      id: generateId(),
      key,
      type: "string",
      stringValue: String(value),
      arrayValues: [makeArrayItem("")],
    };
  });
}

function itemsToVariables(items: VariableItem[]): Variables {
  const result: Variables = Object.create(null);
  for (const item of items) {
    const trimmedKey = item.key.trim();
    if (!trimmedKey) continue;
    if (item.type === "string") {
      result[trimmedKey] = item.stringValue;
    } else {
      result[trimmedKey] = item.arrayValues.map((entry) => entry.value);
    }
  }
  return result;
}

function renderReadOnlyValue(val: string) {
  return (
    <div className="px-2.5 py-1.5 rounded-sm bg-cbg dark:bg-dbg border border-cb dark:border-db font-mono text-xs text-ctext dark:text-dtext break-all select-text">
      {val === "" ? (
        <span className="italic text-ctext2 dark:text-dtext2 font-sans">
          Empty string
        </span>
      ) : (
        val
      )}
    </div>
  );
}

export function VariablesMenu({
  onVariablesChange,
  unsetVariables = [],
}: VariablesMenuProps) {
  const auth = useAuth();
  const isReadOnly = auth.variablesLocked;
  const [isOpen, setIsOpen] = useState(false);
  const [isSaving, setIsSaving] = useState(false);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [items, setItems] = useState<VariableItem[]>(() =>
    variablesToItems(auth.variables),
  );

  const draftKeys = items.map((i) => i.key);
  const triggerMissingVariables = computeMissingVariables(
    unsetVariables,
    auth.variables,
  );
  const dialogMissingVariables = computeMissingVariables(
    unsetVariables,
    auth.variables,
    draftKeys,
    isOpen && !isReadOnly,
  );

  const handleOpenChange = (open: boolean) => {
    if (!open && isSaving) {
      return;
    }
    if (open) {
      setItems(variablesToItems(auth.variables));
      setSaveError(null);
    }
    setIsOpen(open);
  };

  const handleKeyChange = (id: string, newKey: string) => {
    setSaveError(null);
    setItems((prev) =>
      prev.map((item) => (item.id === id ? { ...item, key: newKey } : item)),
    );
  };

  const handleTypeChange = (id: string, newType: "string" | "array") => {
    setSaveError(null);
    setItems((prev) =>
      prev.map((item) => {
        if (item.id !== id) return item;
        if (newType === "array") {
          const initArray = item.stringValue
            ? [makeArrayItem(item.stringValue)]
            : [makeArrayItem("")];
          return { ...item, type: newType, arrayValues: initArray };
        } else {
          const initString =
            item.arrayValues.length > 0 ? item.arrayValues[0].value : "";
          return { ...item, type: newType, stringValue: initString };
        }
      }),
    );
  };

  const handleStringValueChange = (id: string, val: string) => {
    setSaveError(null);
    setItems((prev) =>
      prev.map((item) =>
        item.id === id ? { ...item, stringValue: val } : item,
      ),
    );
  };

  const handleArrayValueChange = (
    id: string,
    arrayItemId: string,
    val: string,
  ) => {
    setSaveError(null);
    setItems((prev) =>
      prev.map((item) => {
        if (item.id !== id) return item;
        return {
          ...item,
          arrayValues: item.arrayValues.map((entry) =>
            entry.id === arrayItemId ? { ...entry, value: val } : entry,
          ),
        };
      }),
    );
  };

  const handleAddArrayItem = (id: string) => {
    setSaveError(null);
    setItems((prev) =>
      prev.map((item) => {
        if (item.id !== id) return item;
        return {
          ...item,
          arrayValues: [...item.arrayValues, makeArrayItem("")],
        };
      }),
    );
  };

  const handleRemoveArrayItem = (id: string, arrayItemId: string) => {
    setSaveError(null);
    setItems((prev) =>
      prev.map((item) => {
        if (item.id !== id) return item;
        return {
          ...item,
          arrayValues: item.arrayValues.filter(
            (entry) => entry.id !== arrayItemId,
          ),
        };
      }),
    );
  };

  const handleAddVariable = () => {
    setSaveError(null);
    const newItem: VariableItem = {
      id: generateId(),
      key: "",
      type: "string",
      stringValue: "",
      arrayValues: [makeArrayItem("")],
    };
    setItems((prev) => [...prev, newItem]);
  };

  const handleQuickAddMissing = () => {
    setSaveError(null);
    setItems((prev) => {
      const existingKeysLower = new Set(
        prev.map((i) => i.key.trim().toLowerCase()).filter(Boolean),
      );
      const newItems: VariableItem[] = dialogMissingVariables
        .filter((v) => !existingKeysLower.has(v.toLowerCase()))
        .map((v) => ({
          id: generateId(),
          key: v,
          type: "string",
          stringValue: "",
          arrayValues: [makeArrayItem("")],
        }));
      return newItems.length > 0 ? [...prev, ...newItems] : prev;
    });
  };

  const handleRemoveVariable = (id: string) => {
    setSaveError(null);
    setItems((prev) => prev.filter((item) => item.id !== id));
  };

  const handleSave = async () => {
    const duplicateKey = findDuplicateVariableKey(items.map((i) => i.key));
    if (duplicateKey) {
      setSaveError(
        `Duplicate variable key "${duplicateKey}" (variable names are case-insensitive).`,
      );
      return;
    }
    setIsSaving(true);
    setSaveError(null);
    const vars = itemsToVariables(items);
    const ok = await auth.updateVariables(JSON.stringify(vars));
    setIsSaving(false);
    if (ok) {
      if (onVariablesChange) {
        onVariablesChange();
      }
      setIsOpen(false);
    } else {
      setSaveError(
        "Failed to update variables. Your session may have expired or variables are locked.",
      );
    }
  };

  const handleCancel = () => {
    setSaveError(null);
    setIsOpen(false);
  };

  const entries = Object.entries(auth.variables);
  const activeCount = entries.length;

  const triggerLabel =
    triggerMissingVariables.length > 0
      ? `${triggerMissingVariables.length} unset variable${triggerMissingVariables.length > 1 ? "s" : ""}`
      : activeCount > 0
        ? `${activeCount} active variable${activeCount > 1 ? "s" : ""}`
        : isReadOnly
          ? "Variables"
          : "Set Variables";

  const tooltipContent = (
    <div className="space-y-1.5 max-w-xs overflow-hidden">
      {entries.length === 0 ? (
        <span className="italic opacity-80 text-xs">No variables set</span>
      ) : (
        <div className="font-mono text-xs space-y-1">
          {entries.map(([k, v]) => (
            <div key={k} className="truncate">
              <span className="font-semibold opacity-90">{k}: </span>
              <span className="opacity-80">
                {Array.isArray(v)
                  ? `[${v.map((item) => JSON.stringify(item)).join(", ")}]`
                  : JSON.stringify(v)}
              </span>
            </div>
          ))}
        </div>
      )}
      {triggerMissingVariables.length > 0 && (
        <div className="text-[11px] text-cerr dark:text-derr font-semibold border-t border-cb dark:border-db pt-1 mt-1">
          Unset SQL variable{triggerMissingVariables.length > 1 ? "s" : ""}:{" "}
          <span className="font-mono">
            {triggerMissingVariables.join(", ")}
          </span>
        </div>
      )}
    </div>
  );

  return (
    <div className="mt-5 px-4 w-full">
      <div className="text-sm font-medium font-display mb-2 block">
        Variables
      </div>

      <Dialog open={isOpen} onOpenChange={handleOpenChange}>
        <Tooltip asChild content={tooltipContent} side="right" sideOffset={8}>
          <DialogTrigger asChild>
            <button
              type="button"
              aria-label={
                isReadOnly
                  ? `View variables (read-only): ${triggerLabel}`
                  : `Edit variables: ${triggerLabel}`
              }
              className={cx(
                "w-full flex items-center justify-between space-x-2 px-3 py-2 bg-cbgs dark:bg-dbgs hover:bg-cbga dark:hover:bg-dbga border rounded-md text-xs font-medium text-ctext dark:text-dtext transition-colors shadow-xs",
                triggerMissingVariables.length > 0
                  ? "border-cprimary dark:border-dprimary"
                  : "border-cb dark:border-db",
              )}
            >
              <span className="flex items-center space-x-2 truncate">
                {triggerMissingVariables.length > 0 ? (
                  <span
                    className="relative flex size-2 shrink-0"
                    aria-hidden="true"
                  >
                    <span className="absolute inline-flex h-full w-full rounded-full bg-cprimary dark:bg-dprimary opacity-75" />
                    <span className="relative inline-flex size-2 rounded-full bg-cprimary dark:bg-dprimary" />
                  </span>
                ) : (
                  <RiEqualizerLine
                    aria-hidden="true"
                    className="size-4 text-ctext2 dark:text-dtext2 shrink-0"
                  />
                )}
                <span className="truncate">{triggerLabel}</span>
              </span>
              {isReadOnly ? (
                <RiLockLine
                  aria-hidden="true"
                  className="size-3.5 text-ctext2 dark:text-dtext2 shrink-0"
                />
              ) : (
                <RiEditLine
                  aria-hidden="true"
                  className="size-3.5 text-ctext2 dark:text-dtext2 shrink-0"
                />
              )}
            </button>
          </DialogTrigger>
        </Tooltip>

        <DialogContent className="max-w-lg">
          <DialogHeader>
            <DialogTitle>Variables</DialogTitle>
            <DialogDescription>
              {isReadOnly
                ? getSystemConfig().ssoLoginUrl
                  ? "Variables are provided by your SSO login and cannot be edited."
                  : "Variables are provided by your login token and cannot be edited."
                : "Set variables to simulate parameters passed when embedding a dashboard in another application."}
            </DialogDescription>
          </DialogHeader>

          {dialogMissingVariables.length > 0 && (
            <div className="p-3 bg-cbgs dark:bg-dbgs border border-cprimary dark:border-dprimary rounded-md text-xs text-ctext dark:text-dtext flex items-center justify-between space-x-2 my-2 shadow-xs">
              <div className="flex items-start space-x-2">
                <RiAlertLine
                  aria-hidden="true"
                  className="size-4 text-cprimary dark:text-dprimary shrink-0 mt-0.5"
                />
                <div>
                  <span className="font-semibold block">
                    Unset Variables Detected
                  </span>
                  <span className="opacity-90">
                    SQL references:{" "}
                    <code className="font-mono bg-cbg dark:bg-dbg px-1 py-0.5 rounded-sm border border-cb dark:border-db">
                      {dialogMissingVariables.join(", ")}
                    </code>
                  </span>
                </div>
              </div>
              {!isReadOnly && (
                <Button
                  type="button"
                  variant="secondary"
                  className="shrink-0 text-xs py-1 px-2.5"
                  onClick={handleQuickAddMissing}
                >
                  Add Missing
                </Button>
              )}
            </div>
          )}

          {saveError && (
            <div
              role="alert"
              className="p-2.5 bg-cbgs dark:bg-dbgs border border-cerr dark:border-derr rounded-md text-xs text-cerr dark:text-derr my-2"
            >
              {saveError}
            </div>
          )}

          <div className="space-y-3 my-2 max-h-[60vh] overflow-y-auto pr-1">
            {isReadOnly ? (
              entries.length === 0 ? (
                <div className="text-xs text-ctext2 dark:text-dtext2 italic py-4 text-center">
                  No variables set.
                </div>
              ) : (
                entries.map(([key, value]) => (
                  <div
                    key={key}
                    className="p-3 bg-cbgs dark:bg-dbgs border border-cb dark:border-db rounded-md space-y-2 text-xs shadow-xs"
                  >
                    <div className="flex items-center justify-between space-x-2">
                      <span className="font-mono font-semibold text-ctext dark:text-dtext break-all select-text">
                        {key}
                      </span>
                      <span className="px-2 py-0.5 rounded-sm border border-cb dark:border-db bg-cbg dark:bg-dbg text-[11px] font-medium text-ctext2 dark:text-dtext2 shrink-0">
                        {Array.isArray(value) ? "Array" : "String"}
                      </span>
                    </div>
                    {Array.isArray(value) ? (
                      value.length === 0 ? (
                        <div className="px-2.5 py-1.5 rounded-sm bg-cbg dark:bg-dbg border border-cb dark:border-db text-xs text-ctext2 dark:text-dtext2 italic">
                          Empty array
                        </div>
                      ) : (
                        <div className="space-y-1.5 pl-1">
                          {value.map((arrVal, idx) => (
                            <div key={`${key}-${idx}`}>
                              {renderReadOnlyValue(arrVal)}
                            </div>
                          ))}
                        </div>
                      )
                    ) : (
                      renderReadOnlyValue(value)
                    )}
                  </div>
                ))
              )
            ) : (
              <>
                {items.length === 0 ? (
                  <div className="text-xs text-ctext2 dark:text-dtext2 italic py-4 text-center">
                    No variables defined.
                  </div>
                ) : (
                  items.map((item) => (
                    <div
                      key={item.id}
                      className="p-3 bg-cbgs dark:bg-dbgs border border-cb dark:border-db rounded-md space-y-2 text-xs shadow-xs"
                    >
                      {/* Header Row: Key + Type Selector + Delete */}
                      <div className="flex items-center space-x-2">
                        <Input
                          placeholder="Variable key"
                          aria-label="Variable key"
                          value={item.key}
                          onChange={(e) =>
                            handleKeyChange(item.id, e.target.value)
                          }
                          className="grow text-xs py-1"
                        />
                        <div className="flex border border-cb dark:border-db rounded-md overflow-hidden shrink-0">
                          <button
                            type="button"
                            aria-pressed={item.type === "string"}
                            className={cx(
                              "px-2.5 py-1 text-xs font-medium transition-colors",
                              item.type === "string"
                                ? "bg-cbg dark:bg-dbg text-ctext dark:text-dtext font-semibold"
                                : "text-ctext2 dark:text-dtext2 hover:text-ctext dark:hover:text-dtext",
                            )}
                            onClick={() => handleTypeChange(item.id, "string")}
                          >
                            String
                          </button>
                          <button
                            type="button"
                            aria-pressed={item.type === "array"}
                            className={cx(
                              "px-2.5 py-1 text-xs font-medium transition-colors border-l border-cb dark:border-db",
                              item.type === "array"
                                ? "bg-cbg dark:bg-dbg text-ctext dark:text-dtext font-semibold"
                                : "text-ctext2 dark:text-dtext2 hover:text-ctext dark:hover:text-dtext",
                            )}
                            onClick={() => handleTypeChange(item.id, "array")}
                          >
                            Array
                          </button>
                        </div>
                        <button
                          type="button"
                          onClick={() => handleRemoveVariable(item.id)}
                          className="text-ctext2 hover:text-cerr dark:text-dtext2 dark:hover:text-derr p-1 rounded-sm shrink-0 transition-colors"
                          title="Delete variable"
                          aria-label="Delete variable"
                        >
                          <RiDeleteBinLine
                            aria-hidden="true"
                            className="size-4"
                          />
                        </button>
                      </div>

                      {/* Value Section */}
                      {item.type === "string" ? (
                        <Input
                          placeholder="Value"
                          aria-label="Variable value"
                          value={item.stringValue}
                          onChange={(e) =>
                            handleStringValueChange(item.id, e.target.value)
                          }
                          className="w-full text-xs py-1"
                        />
                      ) : (
                        <div className="space-y-1.5 pl-1">
                          {item.arrayValues.length === 0 ? (
                            <div className="px-2.5 py-1.5 rounded-sm bg-cbg dark:bg-dbg border border-cb dark:border-db text-xs text-ctext2 dark:text-dtext2 italic">
                              Empty array
                            </div>
                          ) : (
                            item.arrayValues.map((entry, idx) => (
                              <div
                                key={entry.id}
                                className="flex items-center space-x-1.5"
                              >
                                <Input
                                  placeholder={`Value ${idx + 1}`}
                                  aria-label={`Value ${idx + 1}`}
                                  value={entry.value}
                                  onChange={(e) =>
                                    handleArrayValueChange(
                                      item.id,
                                      entry.id,
                                      e.target.value,
                                    )
                                  }
                                  className="grow text-xs py-1"
                                />
                                <button
                                  type="button"
                                  onClick={() =>
                                    handleRemoveArrayItem(item.id, entry.id)
                                  }
                                  className="text-ctext2 hover:text-cerr dark:text-dtext2 dark:hover:text-derr p-1 rounded-sm shrink-0 transition-colors"
                                  title="Remove item"
                                  aria-label="Remove item"
                                >
                                  <RiCloseLine
                                    aria-hidden="true"
                                    className="size-3.5"
                                  />
                                </button>
                              </div>
                            ))
                          )}
                          <button
                            type="button"
                            onClick={() => handleAddArrayItem(item.id)}
                            className="text-xs text-ctext2 dark:text-dtext2 hover:text-ctext dark:hover:text-dtext flex items-center space-x-1 pt-0.5 transition-colors font-medium"
                          >
                            <RiAddLine
                              aria-hidden="true"
                              className="size-3.5"
                            />
                            <span>Add item</span>
                          </button>
                        </div>
                      )}
                    </div>
                  ))
                )}

                <Button
                  type="button"
                  variant="secondary"
                  className="w-full py-1.5 text-xs font-medium flex items-center justify-center space-x-1"
                  onClick={handleAddVariable}
                >
                  <RiAddLine aria-hidden="true" className="size-3.5 inline" />
                  <span>Add Variable</span>
                </Button>
              </>
            )}
          </div>

          <DialogFooter className="mt-4">
            {isReadOnly ? (
              <Button
                type="button"
                variant="secondary"
                className="py-1.5 px-3 text-xs font-medium"
                onClick={handleCancel}
              >
                Close
              </Button>
            ) : (
              <>
                <Button
                  type="button"
                  variant="secondary"
                  className="py-1.5 px-3 text-xs font-medium"
                  onClick={handleCancel}
                  disabled={isSaving}
                >
                  Cancel
                </Button>
                <Button
                  type="button"
                  variant="primary"
                  className="py-1.5 px-3 text-xs font-medium"
                  onClick={handleSave}
                  disabled={isSaving}
                >
                  {isSaving ? "Saving..." : "Save"}
                </Button>
              </>
            )}
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
