// SPDX-License-Identifier: MPL-2.0
// @vitest-environment happy-dom

import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { DateFormatContext } from "../../contexts/DateFormatContext";
import { DatePicker, DateRangePicker } from "./DatePicker";

function getDayButtons(dayNumber: number): HTMLButtonElement[] {
  return Array.from(document.querySelectorAll("button")).filter(
    (btn) => btn.textContent?.trim() === String(dayNumber),
  );
}

function getMonthCaptions(): HTMLElement[] {
  return Array.from(document.querySelectorAll("[aria-live='polite']"));
}

function renderWithFormats(ui: React.ReactElement) {
  return render(
    <div className="shaper-scope">
      <DateFormatContext.Provider value={{ dateFormat: "YYYY-MM-DD" }}>
        {ui}
      </DateFormatContext.Provider>
    </div>,
  );
}

describe("DatePicker and Calendar", () => {
  beforeEach(() => {
    // Radix Popover relies on ResizeObserver which may not exist in all DOM environments
    if (typeof globalThis.ResizeObserver === "undefined") {
      globalThis.ResizeObserver = class {
        observe() {}
        unobserve() {}
        disconnect() {}
      };
    }
  });

  afterEach(() => {
    cleanup();
  });

  it("renders placeholder and displays formatted date when value is provided", () => {
    const { rerender } = renderWithFormats(
      <DatePicker placeholder="Pick a date" />,
    );
    expect(screen.getByRole("button").textContent).toContain("Pick a date");

    rerender(
      <div className="shaper-scope">
        <DateFormatContext.Provider value={{ dateFormat: "YYYY-MM-DD" }}>
          <DatePicker value={new Date(2025, 4, 15)} placeholder="Pick a date" />
        </DateFormatContext.Provider>
      </div>,
    );
    expect(screen.getByRole("button").textContent).toContain("2025-05-15");
  });

  it("opens calendar popover, selects a day, calls onChange, and closes", () => {
    const onChange = vi.fn();
    renderWithFormats(
      <DatePicker value={new Date(2025, 4, 10)} onChange={onChange} />,
    );

    // Open popover
    fireEvent.click(screen.getByRole("button", { name: /2025-05-10/i }));
    expect(screen.getByLabelText("Go to next month")).toBeTruthy();

    // Select May 20
    const [dayButton] = getDayButtons(20);
    expect(dayButton).toBeTruthy();
    fireEvent.click(dayButton);

    expect(onChange).toHaveBeenCalledTimes(1);
    const selected: Date = onChange.mock.calls[0][0];
    expect(selected.getFullYear()).toBe(2025);
    expect(selected.getMonth()).toBe(4);
    expect(selected.getDate()).toBe(20);

    // Popover should close after selection
    expect(screen.queryByLabelText("Go to next month")).toBeNull();
  });

  it("navigates months and years when enableYearNavigation is set", () => {
    renderWithFormats(
      <DatePicker value={new Date(2025, 4, 15)} enableYearNavigation />,
    );

    fireEvent.click(screen.getByRole("button", { name: /2025-05-15/i }));

    // Month caption starts in May 2025
    const getCaption = () => getMonthCaptions()[0]?.textContent ?? "";
    expect(getCaption()).toMatch(/2025/);

    // Next month keeps focus on the navigation button (MonthCaption is not remounted)
    const initialCaption = getCaption();
    const nextMonthButton = screen.getByLabelText("Go to next month");
    nextMonthButton.focus();
    fireEvent.click(nextMonthButton);
    expect(getCaption()).not.toBe(initialCaption);
    expect(document.activeElement).toBe(nextMonthButton);

    // Previous month returns to original caption
    fireEvent.click(screen.getByLabelText("Go to previous month"));
    expect(getCaption()).toBe(initialCaption);

    // Next year
    fireEvent.click(screen.getByLabelText("Go to next year"));
    expect(getCaption()).toMatch(/2026/);

    // Previous year
    fireEvent.click(screen.getByLabelText("Go to previous year"));
    expect(getCaption()).toMatch(/2025/);
  });

  it("respects disabledDays and prevents selecting disabled dates", () => {
    const onChange = vi.fn();
    renderWithFormats(
      <DatePicker
        value={new Date(2025, 4, 10)}
        disabledDays={[new Date(2025, 4, 18)]}
        onChange={onChange}
      />,
    );

    fireEvent.click(screen.getByRole("button", { name: /2025-05-10/i }));
    const [disabledDay] = getDayButtons(18);
    expect(disabledDay).toBeTruthy();
    expect(disabledDay.disabled).toBe(true);

    fireEvent.click(disabledDay);
    expect(onChange).not.toHaveBeenCalled();
  });

  it("disables days before fromDate and after toDate within boundary months", () => {
    renderWithFormats(
      <DatePicker
        value={new Date(2025, 4, 15)}
        fromDate={new Date(2025, 4, 10)}
        toDate={new Date(2025, 4, 20)}
      />,
    );

    fireEvent.click(screen.getByRole("button", { name: /2025-05-15/i }));
    expect(getDayButtons(9)[0].disabled).toBe(true);
    expect(getDayButtons(10)[0].disabled).toBe(false);
    expect(getDayButtons(20)[0].disabled).toBe(false);
    expect(getDayButtons(21)[0].disabled).toBe(true);
  });

  it("renders a today indicator bar inside today's day button", () => {
    const today = new Date();
    renderWithFormats(<DatePicker value={today} />);

    fireEvent.click(screen.getByRole("button"));
    const todayButtons = getDayButtons(today.getDate());
    const hasIndicator = todayButtons.some(
      (btn) => btn.querySelector("span") !== null,
    );
    expect(hasIndicator).toBe(true);
  });
});

describe("DateRangePicker", () => {
  beforeEach(() => {
    if (typeof globalThis.ResizeObserver === "undefined") {
      globalThis.ResizeObserver = class {
        observe() {}
        unobserve() {}
        disconnect() {}
      };
    }
  });

  afterEach(() => {
    cleanup();
  });

  it("renders 2 months with single outer navigation controls and applies selected range", () => {
    const onChange = vi.fn();
    renderWithFormats(
      <DateRangePicker
        value={{ from: new Date(2025, 4, 5), to: new Date(2025, 4, 12) }}
        enableYearNavigation
        translations={{ cancel: "Discard", apply: "Confirm" }}
        onChange={onChange}
      />,
    );

    fireEvent.click(
      screen.getByRole("button", { name: /2025-05-05 - 2025-05-12/i }),
    );

    // 2 months rendered, but only 1 set of outer prev/next buttons
    expect(getMonthCaptions()).toHaveLength(2);
    expect(screen.getAllByLabelText("Go to previous month")).toHaveLength(1);
    expect(screen.getAllByLabelText("Go to next month")).toHaveLength(1);
    expect(screen.getAllByLabelText("Go to previous year")).toHaveLength(1);
    expect(screen.getAllByLabelText("Go to next year")).toHaveLength(1);

    // Clicking Cancel closes without calling onChange
    fireEvent.click(screen.getByRole("button", { name: "Discard" }));
    expect(onChange).not.toHaveBeenCalled();

    // Reopen and click Confirm -> calls onChange with current range
    fireEvent.click(
      screen.getByRole("button", { name: /2025-05-05 - 2025-05-12/i }),
    );
    fireEvent.click(screen.getByRole("button", { name: "Confirm" }));
    expect(onChange).toHaveBeenCalledTimes(1);
    expect(onChange.mock.calls[0][0].from.getDate()).toBe(5);
    expect(onChange.mock.calls[0][0].to.getDate()).toBe(12);
  });

  it("keeps distinct start and end times when a click yields a single-day range", () => {
    const onChange = vi.fn();
    renderWithFormats(
      <DateRangePicker
        value={{
          from: new Date(2025, 4, 5, 8, 0),
          to: new Date(2025, 4, 12, 17, 0),
        }}
        showTimePicker
        onChange={onChange}
      />,
    );

    fireEvent.click(screen.getByRole("button", { name: /2025-05-05/i }));
    // Clicking the range end yields { from: day, to: day } with a shared Date instance
    fireEvent.click(getDayButtons(12)[0]);
    fireEvent.click(screen.getByRole("button", { name: "Apply" }));

    expect(onChange).toHaveBeenCalledTimes(1);
    const { from, to } = onChange.mock.calls[0][0];
    expect(from).not.toBe(to);
    expect([from.getDate(), from.getHours()]).toEqual([12, 8]);
    expect([to.getDate(), to.getHours()]).toEqual([12, 17]);
  });

  it("applies a preset immediately and closes the popover", () => {
    const onChange = vi.fn();
    const presetFrom = new Date(2025, 4, 1);
    const presetTo = new Date(2025, 4, 7);

    renderWithFormats(
      <DateRangePicker
        placeholder="Select range"
        presets={[
          {
            label: "First week of May",
            dateRange: { from: presetFrom, to: presetTo },
          },
        ]}
        onChange={onChange}
      />,
    );

    fireEvent.click(screen.getByRole("button", { name: /Select range/i }));
    fireEvent.click(
      screen.getByRole("button", { name: "Select First week of May" }),
    );

    expect(onChange).toHaveBeenCalledTimes(1);
    expect(onChange).toHaveBeenCalledWith({ from: presetFrom, to: presetTo });
    expect(
      screen.queryByRole("button", { name: "Select First week of May" }),
    ).toBeNull();
  });
});
