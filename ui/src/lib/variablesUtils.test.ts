// SPDX-License-Identifier: MPL-2.0

import { describe, expect, it } from "vitest";
import {
  computeMissingVariables,
  findDuplicateVariableKey,
} from "./variablesUtils";

describe("computeMissingVariables", () => {
  it("matches auth variables case-insensitively in both directions", () => {
    expect(
      computeMissingVariables(["tenantid", "Region"], { TenantId: "acme" }),
    ).toEqual(["Region"]);
    expect(
      computeMissingVariables(["TenantId", "region"], { tenantid: "acme" }),
    ).toEqual(["region"]);
  });

  it("does not treat Object.prototype properties as set variables", () => {
    expect(
      computeMissingVariables(["toString", "constructor", "tenant"], {}),
    ).toEqual(["toString", "constructor", "tenant"]);
  });

  it("excludes draft keys only when excludeDrafts is true and ignores blank drafts", () => {
    expect(
      computeMissingVariables(
        ["tenant", "region"],
        {},
        ["Tenant", "", "   "],
        false,
      ),
    ).toEqual(["tenant", "region"]);

    expect(
      computeMissingVariables(
        ["tenant", "region"],
        {},
        ["  Tenant  ", "", "   "],
        true,
      ),
    ).toEqual(["region"]);
  });
});

describe("findDuplicateVariableKey", () => {
  it("returns null for unique keys and ignores blank entries", () => {
    expect(
      findDuplicateVariableKey(["tenant", "region", "", "   "]),
    ).toBeNull();
  });

  it("detects exact and case-insensitive duplicates", () => {
    expect(findDuplicateVariableKey(["tenant", "region", "tenant"])).toBe(
      "tenant",
    );
    expect(findDuplicateVariableKey(["tenant", " Tenant "])).toBe("Tenant");
  });
});
