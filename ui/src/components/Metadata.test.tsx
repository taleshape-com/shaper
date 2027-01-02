// SPDX-License-Identifier: MPL-2.0
// @vitest-environment happy-dom

import { cleanup, render } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

describe("React 19 native document metadata hoisting", () => {
  afterEach(() => {
    cleanup();
    document.head.innerHTML = "";
    document.title = "";
  });

  it("hoists <title> and <meta name='description'> to document.head without console errors", () => {
    const errorSpy = vi.spyOn(console, "error").mockImplementation(() => {});

    const { rerender } = render(
      <div>
        <title>{`${"Edit Dashboard"} - ${"Sales"}`}</title>
        <meta name="description" content="Sales dashboard" />
        <main>Content</main>
      </div>,
    );

    expect(document.title).toBe("Edit Dashboard - Sales");
    const meta = document.head.querySelector("meta[name='description']");
    expect(meta?.getAttribute("content")).toBe("Sales dashboard");

    rerender(
      <div>
        <title>Browse</title>
        <meta
          name="description"
          content="Show a list of all dashboards and tasks"
        />
        <main>Content</main>
      </div>,
    );

    expect(document.title).toBe("Browse");
    const updatedMeta = document.head.querySelector("meta[name='description']");
    expect(updatedMeta?.getAttribute("content")).toBe(
      "Show a list of all dashboards and tasks",
    );
    expect(errorSpy).not.toHaveBeenCalled();

    errorSpy.mockRestore();
  });
});
