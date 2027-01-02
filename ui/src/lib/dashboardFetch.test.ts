// SPDX-License-Identifier: MPL-2.0

import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import { fetchDashboard, fetchDownloadWithJwtRetry } from "./dashboardFetch";

describe("dashboardFetch", () => {
  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it("fetchDashboard retries once with getJwt(true) when initial token receives 401", async () => {
    const seenAuth: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (_url: string, init?: RequestInit) => {
        const headers = init?.headers as Record<string, string>;
        seenAuth.push(headers.Authorization);
        if (headers.Authorization === "stale-jwt") {
          return new Response(JSON.stringify({ error: "Unauthorized" }), {
            status: 401,
          });
        }
        return new Response(
          JSON.stringify({
            name: "Sales",
            sections: [],
            minTimeValue: 0,
            maxTimeValue: 0,
            reloadAt: 0,
          }),
          { status: 200 },
        );
      }),
    );

    const getJwt = vi.fn(async (force?: boolean) =>
      force ? "fresh-jwt" : "stale-jwt",
    );
    const result = await fetchDashboard("dash-1", {}, "/", getJwt);

    expect(result.name).toBe("Sales");
    expect(getJwt).toHaveBeenCalledTimes(2);
    expect(getJwt).toHaveBeenNthCalledWith(1);
    expect(getJwt).toHaveBeenNthCalledWith(2, true);
    expect(seenAuth).toEqual(["stale-jwt", "fresh-jwt"]);
  });

  it("fetchDashboard throws server error without looping if forced refresh also returns 401", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(
        async () =>
          new Response(JSON.stringify({ error: "Unauthorized" }), {
            status: 401,
          }),
      ),
    );

    const getJwt = vi.fn(async (force?: boolean) =>
      force ? "still-revoked" : "stale-jwt",
    );
    await expect(fetchDashboard("dash-1", {}, "/", getJwt)).rejects.toThrow(
      "Unauthorized",
    );
    expect(getJwt).toHaveBeenCalledTimes(2);
  });

  it("fetchDownloadWithJwtRetry retries download once with getJwt(true) on 401", async () => {
    const seenAuth: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (_url: string, init?: RequestInit) => {
        const headers = init?.headers as Record<string, string>;
        seenAuth.push(headers.Authorization);
        if (headers.Authorization === "old-share-jwt") {
          return new Response(JSON.stringify({ error: "Unauthorized" }), {
            status: 401,
          });
        }
        return new Response("col1\nval1\n", {
          status: 200,
          headers: { "Content-Type": "text/csv" },
        });
      }),
    );

    const getJwt = vi.fn(async (force?: boolean) =>
      force ? "new-share-jwt" : "old-share-jwt",
    );
    const res = await fetchDownloadWithJwtRetry(
      "/api/dashboards/d1/download/export.csv",
      getJwt,
    );

    expect(res.status).toBe(200);
    expect(await res.text()).toBe("col1\nval1\n");
    expect(getJwt).toHaveBeenCalledTimes(2);
    expect(getJwt).toHaveBeenNthCalledWith(1);
    expect(getJwt).toHaveBeenNthCalledWith(2, true);
    expect(seenAuth).toEqual(["old-share-jwt", "new-share-jwt"]);
  });

  it("EmbedComponent passes a memoized onError callback to Dashboard so re-renders do not abort fetches", () => {
    const embedSrc = readFileSync(
      resolve(__dirname, "../components/Embed.tsx"),
      "utf8",
    );
    expect(embedSrc).toContain("const handleError = useCallback(");
    expect(embedSrc).toContain("onError={handleError}");
    expect(embedSrc).not.toMatch(/onError=\{\(\)\s*=>/);
  });
});
