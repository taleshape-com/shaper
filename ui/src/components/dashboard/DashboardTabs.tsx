// SPDX-License-Identifier: MPL-2.0

import type React from "react";
import { useRef } from "react";
import { toCssId } from "../../lib/render";
import type { TabOption } from "../../lib/types";
import { cx, getRenderMode, type VarsParamSchema } from "../../lib/utils";
import DashboardTooltip from "./DashboardTooltip";

type DashboardTabsProps = {
  idPrefix: string;
  variable: string;
  activeTab?: string;
  isTopLevel?: boolean;
  tabs: TabOption[];
  vars?: VarsParamSchema;
  onChange: (newVars: VarsParamSchema) => void;
  children: React.ReactNode;
};

function DashboardTabs({
  idPrefix,
  variable,
  activeTab,
  isTopLevel = false,
  tabs,
  vars,
  onChange,
  children,
}: DashboardTabsProps) {
  const tabRefs = useRef<(HTMLButtonElement | null)[]>([]);

  if (tabs.length === 0) {
    return null;
  }

  const isPdf = getRenderMode() === "pdf";
  const activeOption =
    activeTab !== undefined
      ? tabs.find((t) => t.value === activeTab)
      : undefined;
  const resolvedActive = activeOption?.value;

  const handleSelect = (nextValue: string) => {
    if (nextValue === resolvedActive) {
      return;
    }
    onChange({ ...vars, [variable]: nextValue });
  };

  const handleKeyDown = (
    e: React.KeyboardEvent<HTMLButtonElement>,
    index: number,
  ) => {
    let nextIndex: number | null = null;
    if (e.key === "ArrowRight") {
      nextIndex = (index + 1) % tabs.length;
    } else if (e.key === "ArrowLeft") {
      nextIndex = (index - 1 + tabs.length) % tabs.length;
    } else if (e.key === "Home") {
      nextIndex = 0;
    } else if (e.key === "End") {
      nextIndex = tabs.length - 1;
    }
    if (nextIndex !== null) {
      e.preventDefault();
      tabRefs.current[nextIndex]?.focus();
    }
  };

  return (
    <div
      id={toCssId(`${idPrefix}${variable}`)}
      className={cx(
        "shaper-tabs w-full",
        isTopLevel ? "shaper-tabs-top" : "shaper-tabs-inline mt-3",
      )}
    >
      {/* Print / PDF heading showing only the active tab */}
      {activeOption && (
        <div
          className={cx(
            "shaper-tab-print-title items-center gap-2 mx-4",
            isPdf ? "flex" : "hidden print:flex",
            isTopLevel ? "mt-3 mb-2" : "mt-2 mb-2",
          )}
        >
          {isTopLevel ? (
            <h2 className="text-xl font-semibold text-left">
              {activeOption.label}
            </h2>
          ) : (
            <h3 className="text-base font-semibold text-left">
              {activeOption.label}
            </h3>
          )}
          {activeOption.hint ? (
            <span className="shaper-tab-hint text-xs px-1.5 py-0.5 rounded-full bg-cbga/80 dark:bg-dbga/80 text-ctext2 dark:text-dtext2">
              {activeOption.hint}
            </span>
          ) : null}
        </div>
      )}

      {!isPdf && (
        <div
          className={cx(
            "mx-4 overflow-x-auto overflow-y-hidden print:hidden",
            isTopLevel ? "mt-1 mb-4" : "mb-3",
          )}
        >
          <div
            role="tablist"
            className={cx(
              "shaper-tabs-list min-w-max",
              isTopLevel
                ? "relative flex items-center gap-1 after:content-[''] after:absolute after:inset-x-0 after:bottom-0 after:h-px after:bg-cb dark:after:bg-db"
                : "inline-flex items-center gap-1 rounded-md p-1 bg-cbgs dark:bg-dbgs border border-cb dark:border-db",
            )}
          >
            {tabs.map((tab, index) => {
              const isActive = tab.value === resolvedActive;
              const tabId = toCssId(`${idPrefix}${variable}-${tab.value}`);
              return (
                <div
                  key={`${index}-${tab.value}`}
                  className={cx(
                    "inline-flex items-center transition-all",
                    "has-[>.shaper-tab:focus-visible]:outline has-[>.shaper-tab:focus-visible]:outline-2 has-[>.shaper-tab:focus-visible]:outline-offset-[-2px] has-[>.shaper-tab:focus-visible]:outline-cprimary dark:has-[>.shaper-tab:focus-visible]:outline-dprimary",
                    isTopLevel
                      ? cx(
                          "relative z-10 rounded-t-sm border-b-2",
                          isActive
                            ? "border-cprimary dark:border-dprimary"
                            : "border-transparent hover:border-cb dark:hover:border-db",
                        )
                      : cx(
                          "rounded-sm",
                          isActive && "bg-cbg dark:bg-dbg shadow-xs",
                        ),
                    tab.class,
                  )}
                >
                  <button
                    ref={(el) => {
                      tabRefs.current[index] = el;
                    }}
                    type="button"
                    role="tab"
                    id={tabId}
                    aria-selected={isActive}
                    data-state={isActive ? "active" : "inactive"}
                    onClick={() => handleSelect(tab.value)}
                    onKeyDown={(e) => handleKeyDown(e, index)}
                    className={cx(
                      "shaper-tab inline-flex items-center gap-1.5 whitespace-nowrap text-sm transition-colors outline-hidden focus-visible:outline-hidden select-none cursor-pointer",
                      isActive && "shaper-tab-active",
                      isTopLevel
                        ? cx(
                            "py-2.5",
                            tab.tooltip ? "pl-3.5 pr-1.5" : "px-3.5",
                            isActive
                              ? "text-cprimary dark:text-dprimary font-semibold"
                              : "text-ctext2 dark:text-dtext2 hover:text-ctext dark:hover:text-dtext font-medium",
                          )
                        : cx(
                            "py-1 rounded-sm font-medium",
                            tab.tooltip ? "pl-3 pr-1.5" : "px-3",
                            isActive
                              ? "text-ctext dark:text-dtext"
                              : "text-ctext2 dark:text-dtext2 hover:text-ctext dark:hover:text-dtext",
                          ),
                    )}
                  >
                    <span>{tab.label}</span>
                    {tab.hint ? (
                      <span
                        className={cx(
                          "shaper-tab-hint text-xs px-1.5 py-0.5 rounded-full leading-none",
                          isTopLevel && isActive
                            ? "bg-cprimary/10 text-cprimary dark:bg-dprimary/20 dark:text-dprimary"
                            : "bg-cbga/80 dark:bg-dbga/80 text-ctext2 dark:text-dtext2",
                        )}
                      >
                        {tab.hint}
                      </span>
                    ) : null}
                  </button>
                  {tab.tooltip ? (
                    <DashboardTooltip
                      content={tab.tooltip}
                      size="sm"
                      className={isTopLevel ? "mr-2" : "mr-1.5"}
                    />
                  ) : null}
                </div>
              );
            })}
          </div>
        </div>
      )}

      <div
        role="tabpanel"
        aria-labelledby={
          resolvedActive !== undefined
            ? toCssId(`${idPrefix}${variable}-${resolvedActive}`)
            : undefined
        }
        className="shaper-tab-panel outline-hidden"
      >
        {children}
      </div>
    </div>
  );
}

export default DashboardTabs;
