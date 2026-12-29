// SPDX-License-Identifier: MPL-2.0
// @vitest-environment happy-dom

import { describe, it, expect, afterEach } from "vitest";
import { render, screen, cleanup } from "@testing-library/react";
import { Button } from "./Button";
import { Input } from "./Input";
import { Callout } from "./Callout";

describe("tailwind-variants components merge caller className overrides", () => {
  afterEach(() => {
    cleanup();
  });

  it("Button applies variant classes and lets caller className override conflicting utilities", () => {
    render(
      <Button variant="primary" className="bg-cbga px-6">
        Save
      </Button>,
    );

    const btn = screen.getByRole("button", { name: "Save" });
    expect(btn.className).toContain("bg-cbga");
    expect(btn.className).not.toContain("bg-cprimary ");
    expect(btn.className).toContain("px-6");
    expect(btn.className).not.toContain("px-2");
  });

  it("Input applies error styles when hasError is true and merges inputClassName", () => {
    render(
      <Input
        aria-label="Email"
        hasError
        inputClassName="px-5"
      />,
    );

    const input = screen.getByLabelText("Email");
    expect(input.className).toContain("border-red-500");
    expect(input.className).not.toContain("border-cb");
    expect(input.className).toContain("px-5");
    expect(input.className).not.toContain("px-2.5");
  });

  it("Callout applies variant styles and merges custom padding", () => {
    const { container } = render(
      <Callout title="Notice" variant="error" className="p-2">
        Something failed
      </Callout>,
    );

    const callout = container.firstElementChild as HTMLElement;
    expect(callout.className).toContain("bg-red-50");
    expect(callout.className).toContain("p-2");
    expect(callout.className).not.toContain("p-4");
  });
});
