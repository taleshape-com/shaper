// SPDX-License-Identifier: MPL-2.0
// @vitest-environment happy-dom

import { describe, it, expect, afterEach } from "vitest";
import { render, screen, cleanup } from "@testing-library/react";
import DashboardButton from "./DashboardButton";

describe("DashboardButton", () => {
  afterEach(() => {
    cleanup();
  });

  it("falls back to translated 'Download' text when column name is empty", () => {
    render(
      <DashboardButton
        idPrefix="test-"
        getJwt={async () => ""}
        headers={[
          { name: "", type: "string", nullable: false, tag: "download" },
        ]}
        data={[["api/dashboards/d1/download/report.csv"]]}
      />,
    );
    expect(screen.getByRole("button").textContent).toContain("Download");
  });

  it("finds download column even when an #id column comes first", () => {
    render(
      <DashboardButton
        idPrefix="test-"
        getJwt={async () => ""}
        headers={[
          { name: "", type: "string", nullable: false, tag: "" },
          { name: "Export PDF", type: "string", nullable: false, tag: "download" },
        ]}
        data={[["target-dash", "api/dashboards/target-dash/download/summary.pdf"]]}
      />,
    );
    expect(screen.getByRole("button").textContent).toContain("Export PDF");
  });

  it("falls back to Download when legacy unaliased CAST name is used", () => {
    render(
      <DashboardButton
        idPrefix="test-"
        getJwt={async () => "token"}
        headers={[
          { name: "CAST('My PDF File' AS DOWNLOAD_PDF)", type: "string", nullable: false, tag: "download" },
        ]}
        data={[["api/dashboards/d1/download/report.pdf"]]}
      />,
    );
    expect(screen.getByRole("button").textContent).toContain("Download");
  });

  it("renders nothing without throwing when data is empty", () => {
    const { container } = render(
      <DashboardButton
        idPrefix="test-"
        getJwt={async () => "token"}
        headers={[
          { name: "Export", type: "string", nullable: false, tag: "download" },
        ]}
        data={[]}
      />,
    );
    expect(container.innerHTML).toBe("");
  });
});
