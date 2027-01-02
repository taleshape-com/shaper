// SPDX-License-Identifier: MPL-2.0

import { describe, expect, it } from "vitest";
import { isRouterNavigating } from "./useRouterLoading";

describe("isRouterNavigating", () => {
  it("returns false when router is idle", () => {
    expect(
      isRouterNavigating({
        status: "idle",
        location: { href: "/dashboards/abc" },
        resolvedLocation: { href: "/dashboards/abc" },
      }),
    ).toBe(false);
  });

  it("returns false when idle even if locations differ", () => {
    expect(
      isRouterNavigating({
        status: "idle",
        location: { href: "/dashboards/abc" },
        resolvedLocation: { href: "/" },
      }),
    ).toBe(false);
  });

  it("returns true on initial route load before resolvedLocation exists", () => {
    expect(
      isRouterNavigating({
        status: "pending",
        location: { href: "/dashboards/abc/edit" },
        resolvedLocation: undefined,
      }),
    ).toBe(true);
  });

  it("returns true when navigating to open a dashboard", () => {
    expect(
      isRouterNavigating({
        status: "pending",
        location: { href: "/dashboards/abc" },
        resolvedLocation: { href: "/" },
      }),
    ).toBe(true);
  });

  it("returns true when navigating from view to edit dashboard", () => {
    expect(
      isRouterNavigating({
        status: "pending",
        location: { href: "/dashboards/abc/edit" },
        resolvedLocation: { href: "/dashboards/abc" },
      }),
    ).toBe(true);
  });

  it("returns true when navigating to a folder via search params", () => {
    expect(
      isRouterNavigating({
        status: "pending",
        location: { href: "/?path=%2Fanalytics%2F" },
        resolvedLocation: { href: "/" },
      }),
    ).toBe(true);
  });

  it("returns false on same-location invalidation", () => {
    expect(
      isRouterNavigating({
        status: "pending",
        location: { href: "/dashboards/abc/edit" },
        resolvedLocation: { href: "/dashboards/abc/edit" },
      }),
    ).toBe(false);
  });

  it("returns false when both locations are undefined", () => {
    expect(
      isRouterNavigating({
        status: "pending",
        location: undefined,
        resolvedLocation: undefined,
      }),
    ).toBe(false);
  });
});
