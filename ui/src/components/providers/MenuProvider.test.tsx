// SPDX-License-Identifier: MPL-2.0
// @vitest-environment happy-dom

import React from "react";
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { render, cleanup, screen } from "@testing-library/react";
import { MenuProvider } from "./MenuProvider";
import type { ISystemConfig } from "../../lib/system";

const baseConfig: ISystemConfig = {
  loginRequired: false,
  tasksEnabled: true,
  editEnabled: true,
  customSqlEnabled: true,
  apiKeysEnabled: true,
  ingestEnabled: true,
  publicSharingEnabled: true,
  passwordProtectedSharingEnabled: true,
  typeTagSyntaxEnabled: true,
};

let mockConfig: ISystemConfig = { ...baseConfig };

vi.mock("../../lib/system", () => ({
  getSystemConfig: () => mockConfig,
}));

vi.mock("../../lib/auth", () => ({
  useAuth: () => ({ userName: undefined }),
  logout: vi.fn(),
}));

vi.mock("../SearchBar", () => ({
  SearchBar: () => <div data-testid="search-bar" />,
}));

vi.mock("../tremor/Tooltip", () => ({
  Tooltip: ({ children }: { children: React.ReactNode }) => <>{children}</>,
}));

vi.mock("@tanstack/react-router", () => ({
  Link: ({
    to,
    children,
    ...rest
  }: {
    to: string;
    children: React.ReactNode;
    [key: string]: unknown;
  }) => (
    <a href={to} {...rest}>
      {children}
    </a>
  ),
  useNavigate: () => vi.fn(),
  useLocation: () => ({ pathname: "/dashboards/abc" }),
}));

describe("MenuProvider", () => {
  const storage = new Map<string, string>();

  beforeEach(() => {
    storage.clear();
    storage.set("shaper-menu-open", "true");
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
    vi.unstubAllGlobals();
    mockConfig = { ...baseConfig };
  });

  it("shows Test SQL link under --no-edit on non-dashboard pages", () => {
    mockConfig = { ...baseConfig, editEnabled: false, customSqlEnabled: true };

    render(
      <MenuProvider isHome>
        <div>content</div>
      </MenuProvider>,
    );

    const link = screen.getByRole("link", { name: /Test SQL/i });
    expect(link.getAttribute("href")).toBe("/new");
  });

  it("hides /new Test SQL link under --no-edit when viewing a dashboard", () => {
    mockConfig = { ...baseConfig, editEnabled: false, customSqlEnabled: true };

    render(
      <MenuProvider isDashboard>
        <div>content</div>
      </MenuProvider>,
    );

    expect(screen.queryByRole("link", { name: /Test SQL/i })).toBeNull();
  });

  it("keeps /new link when editEnabled is true on dashboard view", () => {
    mockConfig = { ...baseConfig, editEnabled: true, customSqlEnabled: true };

    render(
      <MenuProvider isDashboard>
        <div>content</div>
      </MenuProvider>,
    );

    const link = screen.getByRole("link", { name: /New/i });
    expect(link.getAttribute("href")).toBe("/new");
  });

  it("hides /new link when both editEnabled and customSqlEnabled are false", () => {
    mockConfig = { ...baseConfig, editEnabled: false, customSqlEnabled: false };

    render(
      <MenuProvider isHome>
        <div>content</div>
      </MenuProvider>,
    );

    expect(screen.queryByRole("link", { name: /New|Test SQL/i })).toBeNull();
  });
});
