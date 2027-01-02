// SPDX-License-Identifier: MPL-2.0

import { describe, expect, it } from "vitest";
import { cx, focusInput, focusRing, hasErrorInput } from "./utils";

describe("cx (tailwind-merge + clsx)", () => {
  it("merges conflicting custom Shaper text color classes", () => {
    expect(
      cx("text-ctext dark:text-dtext", "text-ctext2 dark:text-dtext2"),
    ).toBe("text-ctext2 dark:text-dtext2");
  });

  it("merges conflicting custom Shaper background and border color classes", () => {
    expect(cx("bg-cbg dark:bg-dbg", "bg-cbga dark:bg-dbga")).toBe(
      "bg-cbga dark:bg-dbga",
    );
    expect(
      cx("border-cb dark:border-db", "border-red-500 dark:border-red-700"),
    ).toBe("border-red-500 dark:border-red-700");
    expect(cx("ring-cprimary", "ring-red-200")).toBe("ring-red-200");
  });

  it("keeps distinct custom color and typography utilities intact", () => {
    const merged = cx(
      "text-sm text-ctext bg-cbg border border-cb font-display",
    );
    expect(merged.split(" ")).toEqual(
      expect.arrayContaining([
        "text-sm",
        "text-ctext",
        "bg-cbg",
        "border",
        "border-cb",
        "font-display",
      ]),
    );
  });

  it("resolves conflicting spacing, sizing, and shadow classes", () => {
    expect(cx("px-2 py-1.5", "p-4")).toBe("p-4");
    expect(cx("size-8", "size-10")).toBe("size-10");
    expect(cx("shadow-sm", "shadow-none")).toBe("shadow-none");
  });

  it("handles container query variants alongside base utilities", () => {
    const merged = cx("grid-cols-1 @sm:grid-cols-2 @4xl:grid-cols-5");
    expect(merged).toContain("grid-cols-1");
    expect(merged).toContain("@sm:grid-cols-2");
    expect(merged).toContain("@4xl:grid-cols-5");

    expect(cx("size-8 @sm:size-[30px]", "@sm:size-10")).toBe(
      "size-8 @sm:size-10",
    );
  });

  it("supports conditional object/array inputs and shared focus helpers", () => {
    expect(
      cx({ "text-ctext": true, "bg-cbg": false }, [
        focusRing,
        undefined,
        null,
        "outline-offset-2",
      ]),
    ).toContain("outline-offset-2");
    expect(cx(focusInput, hasErrorInput)).toContain("border-red-500");
  });
});
