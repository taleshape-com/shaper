// SPDX-License-Identifier: MPL-2.0
// @vitest-environment happy-dom

import { describe, it, expect, beforeEach, afterEach } from "vitest";
import { render, screen, cleanup } from "@testing-library/react";
import { RemoveScroll } from "react-remove-scroll/UI";
import { Dialog, DialogContent, DialogDescription, DialogTitle } from "./Dialog";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "./Select";

// Mirrors the scroll-lock suppression in ui/src/main.tsx and ui/src/embed.tsx
(RemoveScroll.defaultProps ?? {}).enabled = false;

describe("Radix overlays inside .shaper-scope without body scroll locking", () => {
  let scopeEl: HTMLDivElement;

  beforeEach(() => {
    if (typeof globalThis.ResizeObserver === "undefined") {
      globalThis.ResizeObserver = class {
        observe () {}
        unobserve () {}
        disconnect () {}
      };
    }
    scopeEl = document.createElement("div");
    scopeEl.className = "shaper-scope";
    document.body.appendChild(scopeEl);

    document.body.removeAttribute("data-scroll-locked");
    document.body.style.overflow = "";
    document.body.style.marginRight = "";
    document.body.style.paddingRight = "";
  });

  afterEach(() => {
    cleanup();
    scopeEl.remove();
  });

  it("portals Dialog inside embedded .shaper-scope and does not lock document.body scroll", () => {
    render(
      <Dialog open>
        <DialogContent>
          <DialogTitle>Test Modal</DialogTitle>
          <DialogDescription>Embedded dialog body</DialogDescription>
        </DialogContent>
      </Dialog>,
      { container: scopeEl },
    );

    const dialogTitle = screen.getByText("Test Modal");
    expect(scopeEl.contains(dialogTitle)).toBe(true);

    expect(document.body.getAttribute("data-scroll-locked")).toBeNull();
    expect(document.body.style.overflow).not.toBe("hidden");
    expect(document.body.style.marginRight).toBe("");
    expect(document.body.style.paddingRight).toBe("");
  });

  it("portals Select inside embedded .shaper-scope and does not lock document.body scroll", () => {
    render(
      <Select open value="a">
        <SelectTrigger aria-label="Choose option">
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          <SelectItem value="a">Option A</SelectItem>
          <SelectItem value="b">Option B</SelectItem>
        </SelectContent>
      </Select>,
      { container: scopeEl },
    );

    const optionB = screen.getByText("Option B");
    expect(scopeEl.contains(optionB)).toBe(true);

    expect(document.body.getAttribute("data-scroll-locked")).toBeNull();
    expect(document.body.style.overflow).not.toBe("hidden");
    expect(document.body.style.marginRight).toBe("");
    expect(document.body.style.paddingRight).toBe("");
  });
});
