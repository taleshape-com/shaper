// Tremor Calendar [v0.1.0]

"use client";

import * as React from "react";
import {
  RiArrowLeftDoubleLine,
  RiArrowLeftSLine,
  RiArrowRightDoubleLine,
  RiArrowRightSLine,
} from "@remixicon/react";
import { addYears } from "../../lib/dateUtils";
import {
  DayPicker,
  useDayPicker,
  type DayButtonProps,
  type Matcher,
  type MonthCaptionProps,
  type PropsBase,
  type PropsRange,
  type PropsSingle,
} from "react-day-picker";

import { cx, focusRing } from "../../lib/utils";
import { formatValue } from "../../lib/render";

const EnableYearNavigationContext = React.createContext<boolean>(false);

interface NavigationButtonProps
  extends React.HTMLAttributes<HTMLButtonElement> {
  onClick: () => void;
  icon: React.ElementType;
  disabled?: boolean;
}

const NavigationButton = React.forwardRef<
  HTMLButtonElement,
  NavigationButtonProps
>(
  (
    { onClick, icon, disabled, ...props }: NavigationButtonProps,
    forwardedRef,
  ) => {
    const Icon = icon;
    return (
      <button
        ref={forwardedRef}
        type="button"
        disabled={disabled}
        className={cx(
          "flex size-8 shrink-0 select-none items-center justify-center rounded-sm border p-1 outline-hidden transition @sm:size-[30px]",
          // text color
          "text-ctext2 hover:text-ctext",
          "dark:text-dtext2 hover:dark:text-dtext",
          // border color
          "border-cb dark:border-db",
          // background color
          "hover:bg-cbga active:bg-cbgs",
          "hover:dark:bg-dbga active:dark:bg-dbgs",
          // disabled
          "disabled:pointer-events-none",
          "disabled:border-gray-200 disabled:dark:border-gray-800",
          "disabled:text-gray-400 disabled:dark:text-gray-600",
          focusRing,
        )}
        onClick={onClick}
        {...props}
      >
        <Icon className="size-full shrink-0" />
      </button>
    );
  },
);

NavigationButton.displayName = "NavigationButton";

type KeysToOmit = "showWeekNumber" | "captionLayout" | "mode";
type LegacyBoundProps = {
  fromDate?: Date;
  toDate?: Date;
  fromMonth?: Date;
  toMonth?: Date;
  fromYear?: number;
  toYear?: number;
};
type BaseProps = Omit<PropsBase, KeysToOmit> & LegacyBoundProps;
type SingleProps = BaseProps & Omit<PropsSingle, "mode" | "required"> & { required?: boolean };
type RangeProps = BaseProps & Omit<PropsRange, "mode" | "required"> & { required?: boolean };

type CalendarProps =
  | ({
    mode: "single";
  } & SingleProps)
  | ({
    mode?: undefined;
  } & SingleProps)
  | ({
    mode: "range";
  } & RangeProps);

function CustomMonthCaption ({ calendarMonth, displayIndex }: MonthCaptionProps) {
  const enableYearNavigation = React.useContext(EnableYearNavigationContext);
  const {
    goToMonth,
    nextMonth,
    previousMonth,
    months,
    dayPickerProps,
  } = useDayPicker();

  const disableNavigation = dayPickerProps.disableNavigation;
  const currentMonth = months[0]?.date ?? calendarMonth.date;
  const startBound = dayPickerProps.startMonth;
  const endBound = dayPickerProps.endMonth;

  const isFirst = displayIndex === 0;
  const isLast = displayIndex === months.length - 1;

  const hideNextButton = months.length > 1 && !isLast;
  const hidePreviousButton = months.length > 1 && !isFirst;

  const goToPreviousYear = () => {
    const targetMonth = addYears(currentMonth, -1);
    if (
      previousMonth &&
      (!startBound || targetMonth.getTime() >= startBound.getTime())
    ) {
      goToMonth(targetMonth);
    }
  };

  const goToNextYear = () => {
    const targetMonth = addYears(currentMonth, 1);
    if (
      nextMonth &&
      (!endBound || targetMonth.getTime() <= endBound.getTime())
    ) {
      goToMonth(targetMonth);
    }
  };

  const d = Date.UTC(
    calendarMonth.date.getFullYear(),
    calendarMonth.date.getMonth(),
    calendarMonth.date.getDate(),
  );

  return (
    <div className="flex items-center justify-between">
      <div className="flex items-center gap-1">
        {enableYearNavigation && !hidePreviousButton && (
          <NavigationButton
            disabled={
              disableNavigation ||
              !previousMonth ||
              (startBound != null &&
                addYears(currentMonth, -1).getTime() <
                  startBound.getTime())
            }
            aria-label="Go to previous year"
            onClick={goToPreviousYear}
            icon={RiArrowLeftDoubleLine}
          />
        )}
        {!hidePreviousButton && (
          <NavigationButton
            disabled={disableNavigation || !previousMonth}
            aria-label="Go to previous month"
            onClick={() => previousMonth && goToMonth(previousMonth)}
            icon={RiArrowLeftSLine}
          />
        )}
      </div>

      <div
        role="presentation"
        aria-live="polite"
        className="text-sm font-medium capitalize tabular-nums text-gray-900 dark:text-gray-50"
      >
        {formatValue(d, "month")}
      </div>

      <div className="flex items-center gap-1">
        {!hideNextButton && (
          <NavigationButton
            disabled={disableNavigation || !nextMonth}
            aria-label="Go to next month"
            onClick={() => nextMonth && goToMonth(nextMonth)}
            icon={RiArrowRightSLine}
          />
        )}
        {enableYearNavigation && !hideNextButton && (
          <NavigationButton
            disabled={
              disableNavigation ||
              !nextMonth ||
              (endBound != null &&
                addYears(currentMonth, 1).getTime() >
                  endBound.getTime())
            }
            aria-label="Go to next year"
            onClick={goToNextYear}
            icon={RiArrowRightDoubleLine}
          />
        )}
      </div>
    </div>
  );
}

function CustomDayButton ({
  day: _day,
  modifiers,
  className,
  children,
  ...buttonProps
}: DayButtonProps) {
  void _day;
  const buttonRef = React.useRef<HTMLButtonElement>(null);

  React.useEffect(() => {
    if (modifiers.focused) {
      buttonRef.current?.focus();
    }
  }, [modifiers.focused]);

  const {
    selected,
    today,
    disabled,
    outside,
    range_middle,
    range_start,
    range_end,
  } = modifiers;

  return (
    <button
      ref={buttonRef}
      {...buttonProps}
      type="button"
      className={cx(
        "relative size-9 rounded-sm text-sm focus:z-10",
        "text-ctext dark:text-dtext",
        "hover:bg-cprimary hover:dark:bg-dprimary",
        "hover:text-ctexti hover:dark:text-dtexti",
        focusRing,
        today && "font-semibold",
        outside && "text-gray-400 dark:text-gray-600",
        selected &&
          cx(
            "rounded-sm",
            "bg-cprimary text-ctexti",
            "hover:bg-cprimarya dark:hover:bg-dprimarya",
            "dark:bg-dprimary dark:text-dtexti",
          ),
        disabled &&
          "text-gray-300! dark:text-gray-700! line-through disabled:hover:bg-transparent",
        range_middle &&
          cx(
            "rounded-none!",
            "bg-cbga text-ctext!",
            "hover:bg-cprimary dark:hover:bg-dprimary!",
            "dark:bg-dbga! dark:text-dtext!",
            "hover:text-ctexti! dark:hover:text-dtexti!",
          ),
        range_start && "rounded-r-none rounded-l-sm!",
        range_end && "rounded-l-none rounded-r-sm!",
        className,
      )}
    >
      {children}
      {today && (
        <span
          className={cx(
            "absolute inset-x-1/2 bottom-1.5 h-0.5 w-4 -translate-x-1/2 rounded-[2px]",
            {
              "bg-cprimary dark:bg-dprimary": !selected,
              "bg-ctexti! dark:bg-dtexti!": selected,
              "bg-ctext! dark:bg-dtext!": selected && range_middle,
              "bg-gray-400 text-gray-400 dark:bg-gray-400 dark:text-gray-600":
                disabled,
            },
          )}
        />
      )}
    </button>
  );
}

const CALENDAR_COMPONENTS = {
  MonthCaption: CustomMonthCaption,
  DayButton: CustomDayButton,
};

const Calendar = ({
  mode = "single",
  weekStartsOn = 1,
  numberOfMonths = 1,
  enableYearNavigation = false,
  disableNavigation,
  locale,
  className,
  classNames,
  startMonth,
  endMonth,
  fromDate,
  toDate,
  fromMonth,
  toMonth,
  fromYear,
  toYear,
  disabled,
  ...props
}: CalendarProps & { enableYearNavigation?: boolean }) => {
  const resolvedStartMonth =
    startMonth ??
    fromMonth ??
    fromDate ??
    (fromYear != null ? new Date(fromYear, 0, 1) : undefined);
  const resolvedEndMonth =
    endMonth ??
    toMonth ??
    toDate ??
    (toYear != null ? new Date(toYear, 11, 31) : undefined);

  // react-day-picker v10 removed `fromDate`/`toDate`; `startMonth`/`endMonth`
  // only bound navigation, so disable days outside the range explicitly.
  const mergedDisabled = React.useMemo(() => {
    const matchers: Matcher[] = [];
    if (disabled !== undefined) {
      if (Array.isArray(disabled)) matchers.push(...disabled);
      else matchers.push(disabled);
    }
    if (fromDate) matchers.push({ before: fromDate });
    if (toDate) matchers.push({ after: toDate });
    return matchers.length ? matchers : undefined;
  }, [disabled, fromDate, toDate]);

  const mergedClassNames = React.useMemo(
    () => ({
      months: "flex space-y-0",
      month: "space-y-4 p-3",
      month_grid: "w-full border-collapse space-y-1",
      weekday:
        "w-9 font-medium text-sm @sm:text-xs text-center text-ctext2 dark:text-dtext2 pb-2",
      week: "w-full mt-0.5",
      day: cx(
        "relative p-0 text-center focus-within:relative",
        "text-ctext dark:text-dtext",
      ),
      hidden: "invisible",
      ...classNames,
    }),
    [classNames],
  );
  return (
    <EnableYearNavigationContext.Provider value={enableYearNavigation}>
      <DayPicker
        mode={mode}
        weekStartsOn={weekStartsOn}
        numberOfMonths={numberOfMonths}
        locale={locale}
        disableNavigation={disableNavigation}
        startMonth={resolvedStartMonth}
        endMonth={resolvedEndMonth}
        disabled={mergedDisabled}
        showOutsideDays={numberOfMonths === 1}
        hideNavigation
        className={cx(className)}
        classNames={mergedClassNames}
        components={CALENDAR_COMPONENTS}
        tremor-id="tremor-raw"
        {...(props as any)}
      />
    </EnableYearNavigationContext.Provider>
  );
};

Calendar.displayName = "Calendar";

export { Calendar, type Matcher };
