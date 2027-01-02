// SPDX-License-Identifier: MPL-2.0

// @vitest-environment happy-dom
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { render, fireEvent, cleanup } from "@testing-library/react";
import {
  AppsLegacySyntaxBanner,
  EditorLegacySyntaxBanner,
} from "./LegacySyntaxBanner";
import {
  LEGACY_SYNTAX_DISMISS_STORAGE_KEY,
  clearLegacySyntaxBannerDismissal,
} from "../lib/legacySyntax";

describe("LegacySyntaxBanner", () => {
  const storage = new Map<string, string>();

  beforeEach(() => {
    storage.clear();
    vi.stubGlobal("localStorage", {
      getItem: (key: string) => storage.get(key) ?? null,
      setItem: (key: string, val: string) => {
        storage.set(key, val);
      },
      removeItem: (key: string) => {
        storage.delete(key);
      },
      clear: () => {
        storage.clear();
      },
    });
  });

  afterEach(() => {
    cleanup();
    storage.clear();
    vi.unstubAllGlobals();
  });

  it("renders dashboard and task editor banners with appropriate docs links", () => {
    const { container, rerender } = render(
      <EditorLegacySyntaxBanner type="dashboard" />,
    );
    expect(container.textContent).toContain("This dashboard uses deprecated");
    expect(container.querySelector("a")?.getAttribute("href")).toBe(
      "https://taleshape.com/shaper/docs/dashboard-sql-reference/",
    );

    rerender(<EditorLegacySyntaxBanner type="task" />);
    expect(container.textContent).toContain("This task uses deprecated");
    expect(container.querySelector("a")?.getAttribute("href")).toBe(
      "https://taleshape.com/shaper/docs/tasks-and-scheduling/",
    );
  });

  it("uses singular/plural verb and respects smart dismissal in AppsLegacySyntaxBanner", () => {
    const { container, getByLabelText, rerender } = render(
      <AppsLegacySyntaxBanner
        summary={{ dashboards: 1, tasks: 0, initSql: false }}
      />,
    );
    expect(container.textContent).toContain("1 dashboard still uses deprecated");
    // Alert icon inside Callout + close icon on dismiss button
    expect(container.querySelectorAll("svg")).toHaveLength(2);

    fireEvent.click(getByLabelText("Dismiss deprecation warning"));
    expect(container.textContent).toBe("");
    expect(localStorage.getItem(LEGACY_SYNTAX_DISMISS_STORAGE_KEY)).toBeTruthy();

    // Still dismissed if counts stay the same or decrease (and ratchets stored count down)
    rerender(
      <AppsLegacySyntaxBanner
        summary={{ dashboards: 1, tasks: 0, initSql: false }}
      />,
    );
    expect(container.textContent).toBe("");

    // Dismiss at 5, migrate down to 1 (ratchets to 1), then adding a new legacy item (1 -> 2) re-surfaces!
    rerender(
      <AppsLegacySyntaxBanner
        summary={{ dashboards: 5, tasks: 0, initSql: false }}
      />,
    );
    fireEvent.click(getByLabelText("Dismiss deprecation warning"));
    rerender(
      <AppsLegacySyntaxBanner
        summary={{ dashboards: 1, tasks: 0, initSql: false }}
      />,
    );
    expect(container.textContent).toBe("");
    rerender(
      <AppsLegacySyntaxBanner
        summary={{ dashboards: 2, tasks: 0, initSql: false }}
      />,
    );
    expect(container.textContent).toContain("2 dashboards still use deprecated");

    // Re-surfaces after clearing dismissal (e.g. once all items were migrated)
    fireEvent.click(getByLabelText("Dismiss deprecation warning"));
    expect(container.textContent).toBe("");
    clearLegacySyntaxBannerDismissal();
    rerender(
      <AppsLegacySyntaxBanner
        summary={{ dashboards: 0, tasks: 0, initSql: true }}
      />,
    );
    expect(container.textContent).toContain(
      "Server init-sql (--init-sql / --init-sql-file) still uses deprecated",
    );
  });
});
