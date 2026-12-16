// SPDX-License-Identifier: MPL-2.0

import { describe, it, expect } from "vitest";
import { computeMissingVariables } from "./variablesUtils";

describe("computeMissingVariables", () => {
  it("matches auth variables case-insensitively", () => {
    expect(
      computeMissingVariables(["tenantid", "region"], { TenantId: "acme" }),
    ).toEqual(["region"]);
  });

  it("does not treat Object.prototype properties as set variables", () => {
    expect(
      computeMissingVariables(["toString", "constructor", "tenant"], {}),
    ).toEqual(["toString", "constructor", "tenant"]);
  });

  it("excludes draft keys only when excludeDrafts is true (preserving unset indicator on cancel)", () => {
    expect(
      computeMissingVariables(["tenant", "region"], {}, ["Tenant"], false),
    ).toEqual(["tenant", "region"]);

    expect(
      computeMissingVariables(["tenant", "region"], {}, ["  Tenant  "], true),
    ).toEqual(["region"]);
  });
});
