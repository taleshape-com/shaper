// SPDX-License-Identifier: MPL-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  applyUrlToken,
  areVariablesLocked,
  extractAndClearTokenFromUrl,
  getFinalSSORedirectUrl,
  getJwt,
  getJwtVariables,
  getSafeRedirectPath,
  getStoredVariables,
  getVariablesString,
  localStorageJwtKey,
  localStorageTokenKey,
  localStorageVariablesKey,
  refreshJwt,
  testLogin,
} from "./auth";
import { localStorageSystemConfigKey } from "./system";

describe("auth", () => {
  const storage = new Map<string, string>();
  const systemConfig = {
    loginRequired: true,
    tasksEnabled: true,
    editEnabled: true,
    customSqlEnabled: true,
    apiKeysEnabled: true,
    ingestEnabled: true,
    publicSharingEnabled: true,
    passwordProtectedSharingEnabled: true,
  };

  beforeEach(() => {
    storage.clear();
    vi.stubGlobal("window", {
      shaper: { defaultBaseUrl: "/" },
      location: { reload: vi.fn(), search: "", hash: "", pathname: "/" },
      atob: globalThis.atob.bind(globalThis),
    });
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
    storage.set(localStorageSystemConfigKey, JSON.stringify(systemConfig));
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it("testLogin includes stored preview variables when refreshing via session token", async () => {
    const fetchCalls: Array<{ url: string; init?: RequestInit }> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        fetchCalls.push({ url, init });
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(systemConfig), { status: 200 });
        }
        return new Response(
          JSON.stringify({
            jwt: "eyJhbGciOiJIUzI1NiJ9.eyJ1c2VySWQiOiJ1MSJ9.sig",
          }),
          {
            status: 200,
          },
        );
      }),
    );

    // Initialize in-memory systemConfig first
    const { loadSystemConfig } = await import("./system");
    await loadSystemConfig();
    fetchCalls.length = 0;

    storage.set(localStorageTokenKey, "shapersession.sess1.secret");
    storage.set(
      localStorageVariablesKey,
      JSON.stringify({ tenant: "acme", region: ["eu", "us"] }),
    );

    const ok = await testLogin();
    expect(ok).toBe(true);

    const tokenCall = fetchCalls.find((c) => c.url.endsWith("api/auth/token"));
    expect(tokenCall).toBeDefined();
    const parsedBody = JSON.parse(tokenCall!.init!.body as string);
    expect(parsedBody).toEqual({
      token: "shapersession.sess1.secret",
      variables: { tenant: "acme", region: ["eu", "us"] },
    });
    expect(storage.get(localStorageJwtKey)).toBe(
      "eyJhbGciOiJIUzI1NiJ9.eyJ1c2VySWQiOiJ1MSJ9.sig",
    );
  });

  it("testLogin falls back to empty variables when shaper-variables contains invalid JSON", async () => {
    const fetchCalls: Array<{ url: string; init?: RequestInit }> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        fetchCalls.push({ url, init });
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(systemConfig), { status: 200 });
        }
        return new Response(JSON.stringify({ jwt: "new-jwt" }), {
          status: 200,
        });
      }),
    );

    const { loadSystemConfig } = await import("./system");
    await loadSystemConfig();
    fetchCalls.length = 0;

    storage.set(localStorageTokenKey, "shapersession.sess1.secret");
    storage.set(localStorageVariablesKey, "{corrupt-json");

    const ok = await testLogin();
    expect(ok).toBe(true);

    const tokenCall = fetchCalls.find((c) => c.url.endsWith("api/auth/token"));
    const parsedBody = JSON.parse(tokenCall!.init!.body as string);
    expect(parsedBody).toEqual({
      token: "shapersession.sess1.secret",
      variables: {},
    });
  });

  it("testLogin clears shaper-jwt and shaper-session-token when server returns 401", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(systemConfig), { status: 200 });
        }
        return new Response(JSON.stringify({ error: "Unauthorized" }), {
          status: 401,
        });
      }),
    );

    const { loadSystemConfig } = await import("./system");
    await loadSystemConfig();

    storage.set(localStorageJwtKey, "revoked-jwt");
    storage.set(localStorageTokenKey, "shapersession.revoked.secret");

    const ok = await testLogin();
    expect(ok).toBe(false);
    expect(storage.has(localStorageJwtKey)).toBe(false);
    expect(storage.has(localStorageTokenKey)).toBe(false);
  });

  it("testLogin preserves shaper-jwt and shaper-session-token on transient 502/503/429 responses", async () => {
    for (const status of [502, 503, 429]) {
      vi.stubGlobal(
        "fetch",
        vi.fn(async (url: string) => {
          if (url.endsWith("api/system/config")) {
            return new Response(JSON.stringify(systemConfig), { status: 200 });
          }
          return new Response("Bad Gateway", { status });
        }),
      );

      const { loadSystemConfig } = await import("./system");
      await loadSystemConfig();

      storage.set(localStorageJwtKey, "valid-jwt");
      storage.set(localStorageTokenKey, "shapersession.valid.secret");

      const ok = await testLogin();
      expect(ok).toBe(false);
      expect(storage.get(localStorageJwtKey)).toBe("valid-jwt");
      expect(storage.get(localStorageTokenKey)).toBe(
        "shapersession.valid.secret",
      );
    }
  });

  it("extractAndClearTokenFromUrl extracts hash token, strips it from URL, and collapses leading slashes", () => {
    const res = extractAndClearTokenFromUrl(
      "?foo=1",
      "#token=eyJ.abc.def&bar=2",
      "/dashboards",
    );
    expect(res.token).toBe("eyJ.abc.def");
    expect(res.cleanUrl).toBe("/dashboards?foo=1#bar=2");

    const slashRes = extractAndClearTokenFromUrl(
      "",
      "#token=eyJ.abc.def",
      "//dashboards",
    );
    expect(slashRes.token).toBe("eyJ.abc.def");
    expect(slashRes.cleanUrl).toBe("/dashboards");

    const dupSearch = extractAndClearTokenFromUrl(
      "?token=&token=eyJ.a.b&foo=1",
      "",
      "/dashboards",
    );
    expect(dupSearch.token).toBe("eyJ.a.b");
    expect(dupSearch.cleanUrl).toBe("/dashboards?foo=1");

    const emptyHash = extractAndClearTokenFromUrl(
      "",
      "#token=&bar=2",
      "/dashboards",
    );
    expect(emptyHash.token).toBeNull();
    expect(emptyHash.cleanUrl).toBe("/dashboards#bar=2");

    const standaloneEmptyHash = extractAndClearTokenFromUrl(
      "",
      "#token=",
      "/dashboards",
    );
    expect(standaloneEmptyHash.token).toBeNull();
    expect(standaloneEmptyHash.cleanUrl).toBe("/dashboards");

    const standaloneEmptySearch = extractAndClearTokenFromUrl(
      "?token=",
      "",
      "/dashboards",
    );
    expect(standaloneEmptySearch.token).toBeNull();
    expect(standaloneEmptySearch.cleanUrl).toBe("/dashboards");
  });

  it("getFinalSSORedirectUrl and getSafeRedirectPath strip smuggled token parameters and hashes", () => {
    const origin = "https://app.example.com";
    const compactJwt = "eyJhbGciOiJIUzI1NiJ9.eyJ1c2VySWQiOiJhdHRhY2tlciJ9.sig";

    expect(
      getFinalSSORedirectUrl(
        `/dashboards/1?foo=1#token=${compactJwt}&tab=2`,
        origin,
        "/",
      ),
    ).toBe("https://app.example.com/dashboards/1?foo=1#tab=2");
    expect(
      getFinalSSORedirectUrl(
        `/dashboards/1?token=${compactJwt}&foo=1#top`,
        origin,
        "/",
      ),
    ).toBe("https://app.example.com/dashboards/1?foo=1#top");
    expect(
      getFinalSSORedirectUrl(`/dashboards/1#${compactJwt}`, origin, "/"),
    ).toBe("https://app.example.com/dashboards/1");
    expect(
      getFinalSSORedirectUrl(
        `/dashboards/1#?token=${compactJwt}&view=1`,
        origin,
        "/shaper/",
      ),
    ).toBe("https://app.example.com/shaper/dashboards/1#?view=1");
    expect(
      getFinalSSORedirectUrl(
        `https://app.example.com/shaper/dashboards/1?token=&token=${compactJwt}#token=${compactJwt}`,
        origin,
        "/shaper/",
      ),
    ).toBe("https://app.example.com/shaper/dashboards/1");

    expect(
      getSafeRedirectPath(
        "https://app.example.com/dashboards/1?x=1#top",
        origin,
        "/",
      ),
    ).toBe("/dashboards/1?x=1#top");
    expect(
      getSafeRedirectPath("https://evil.example.com/steal", origin, "/"),
    ).toBe("/");
    expect(getSafeRedirectPath("/shaper/../other", origin, "/shaper/")).toBe(
      "/shaper/",
    );
    expect(
      getSafeRedirectPath(
        `/dashboards/1#token=${compactJwt}`,
        origin,
        "/shaper/",
      ),
    ).toBe("/shaper/dashboards/1");
  });

  it("getFinalSSORedirectUrl enforces same-origin and basepath boundaries", () => {
    const origin = "https://app.example.com";

    // Root base path
    expect(getFinalSSORedirectUrl("/dashboards/1?x=1#top", origin, "/")).toBe(
      "https://app.example.com/dashboards/1?x=1#top",
    );
    expect(
      getFinalSSORedirectUrl(
        "HTTPS://app.example.com/dashboards/1",
        origin,
        "/",
      ),
    ).toBe("https://app.example.com/dashboards/1");
    expect(
      getFinalSSORedirectUrl("https://evil.example.com/steal", origin, "/"),
    ).toBe("https://app.example.com/");
    expect(
      getFinalSSORedirectUrl("//evil.example.com/steal", origin, "/"),
    ).toBe("https://app.example.com/");
    expect(
      getFinalSSORedirectUrl("/\\evil.example.com/steal", origin, "/"),
    ).toBe("https://app.example.com/");
    expect(
      getFinalSSORedirectUrl(
        "https://user:pass@app.example.com/dash",
        origin,
        "/",
      ),
    ).toBe("https://app.example.com/");
    expect(getFinalSSORedirectUrl("javascript:alert(1)", origin, "/")).toBe(
      "https://app.example.com/javascript:alert(1)",
    );

    // Subpath deployment (/shaper/)
    expect(getFinalSSORedirectUrl("/dashboards/1", origin, "/shaper/")).toBe(
      "https://app.example.com/shaper/dashboards/1",
    );
    expect(
      getFinalSSORedirectUrl("/shaper/dashboards/1?a=1", origin, "/shaper/"),
    ).toBe("https://app.example.com/shaper/dashboards/1?a=1");
    expect(
      getFinalSSORedirectUrl(
        "https://app.example.com/shaper/dashboards/1",
        origin,
        "/shaper/",
      ),
    ).toBe("https://app.example.com/shaper/dashboards/1");
    // Subpath escapes fall back to /shaper/
    expect(
      getFinalSSORedirectUrl(
        "https://app.example.com/other-app",
        origin,
        "/shaper/",
      ),
    ).toBe("https://app.example.com/shaper/");
    expect(
      getFinalSSORedirectUrl("/shaper/../other-app", origin, "/shaper/"),
    ).toBe("https://app.example.com/shaper/");
    expect(getFinalSSORedirectUrl("/../other-app", origin, "/shaper/")).toBe(
      "https://app.example.com/shaper/",
    );
    expect(
      getFinalSSORedirectUrl(
        "https://app.example.com/shaper-other",
        origin,
        "/shaper/",
      ),
    ).toBe("https://app.example.com/shaper/");
    expect(getFinalSSORedirectUrl("/shaper-other", origin, "/shaper/")).toBe(
      "https://app.example.com/shaper/shaper-other",
    );
  });

  it("reloadSystemConfig clears stale shaper-session-token and shaper-jwt when switching to no-auth or SSO mode", async () => {
    const reloadMock = vi.fn();
    vi.stubGlobal("window", {
      shaper: { defaultBaseUrl: "/" },
      location: { reload: reloadMock, search: "", hash: "", pathname: "/" },
    });

    for (const nextConfig of [
      { ...systemConfig, loginRequired: false },
      {
        ...systemConfig,
        loginRequired: true,
        ssoLoginUrl: "https://sso.example.com/login",
      },
    ]) {
      reloadMock.mockClear();
      storage.set(localStorageSystemConfigKey, JSON.stringify(systemConfig));
      storage.set(localStorageJwtKey, "stale-jwt");
      storage.set(localStorageTokenKey, "shapersession.stale.secret");

      vi.stubGlobal(
        "fetch",
        vi.fn(
          async () => new Response(JSON.stringify(nextConfig), { status: 200 }),
        ),
      );

      const { loadSystemConfig, reloadSystemConfig } = await import("./system");
      await loadSystemConfig();
      await reloadSystemConfig();

      expect(storage.has(localStorageTokenKey)).toBe(false);
      expect(storage.has(localStorageJwtKey)).toBe(false);
      expect(reloadMock).toHaveBeenCalled();
    }
  });

  it("fetchSystemConfig clears leftover shaper-session-token when loginRequired is already false", async () => {
    const noAuthConfig = { ...systemConfig, loginRequired: false };
    storage.set(localStorageSystemConfigKey, JSON.stringify(noAuthConfig));
    storage.set(localStorageTokenKey, "shapersession.stale.secret");

    vi.stubGlobal(
      "fetch",
      vi.fn(
        async () => new Response(JSON.stringify(noAuthConfig), { status: 200 }),
      ),
    );

    const { fetchSystemConfig } = await import("./system");
    await fetchSystemConfig();

    expect(storage.has(localStorageTokenKey)).toBe(false);
  });

  const makeJwt = (payload: Record<string, unknown>) => {
    const header = btoa(JSON.stringify({ alg: "HS256", typ: "JWT" }))
      .replace(/\+/g, "-")
      .replace(/\//g, "_")
      .replace(/=+$/, "");
    const body = btoa(JSON.stringify(payload))
      .replace(/\+/g, "-")
      .replace(/\//g, "_")
      .replace(/=+$/, "");
    return `${header}.${body}.sig`;
  };

  it("areVariablesLocked locks SSO and stateless external user JWT variables unless shaperVariablesEditable is true", async () => {
    const ssoConfig = {
      ...systemConfig,
      ssoLoginUrl: "https://sso.example.com/login",
    };
    vi.stubGlobal(
      "fetch",
      vi.fn(
        async () => new Response(JSON.stringify(ssoConfig), { status: 200 }),
      ),
    );
    const { fetchSystemConfig } = await import("./system");
    await fetchSystemConfig();

    const exp = Math.floor(Date.now() / 1000) + 3600;
    const lockedJwt = makeJwt({
      userId: "u1",
      variables: { tenant: "acme", regions: ["eu", "us"] },
      exp,
    });
    const nonStringVarJwt = makeJwt({
      userId: "u1",
      variables: { tenant: "acme", orgId: 42 },
      exp,
    });
    const emptyVarsJwt = makeJwt({
      userId: "u1",
      variables: {},
      exp,
    });
    const nullVarsJwt = makeJwt({
      userId: "u1",
      variables: null,
      exp,
    });
    const arrayVarsJwt = makeJwt({
      userId: "u1",
      variables: ["bad"],
      exp,
    });
    const editableJwt = makeJwt({
      userId: "admin",
      variables: { city: "Berlin" },
      shaperVariablesEditable: true,
      exp,
    });
    const falseEditableJwt = makeJwt({
      userId: "u1",
      variables: { tenant: "acme" },
      shaperVariablesEditable: false,
      exp,
    });
    const stringEditableJwt = makeJwt({
      userId: "u1",
      variables: { tenant: "acme" },
      shaperVariablesEditable: "true",
      exp,
    });
    const noVarsJwt = makeJwt({
      userId: "admin",
      exp,
    });
    const apiKeyJwt = makeJwt({
      apiKeyId: "k1",
      variables: { tenant: "acme" },
      exp,
    });
    const nonStringUserIdJwt = makeJwt({
      userId: 123,
      variables: { tenant: "acme" },
      exp,
    });

    expect(areVariablesLocked(lockedJwt)).toBe(true);
    expect(areVariablesLocked(nonStringVarJwt)).toBe(true);
    expect(areVariablesLocked(emptyVarsJwt)).toBe(true);
    expect(areVariablesLocked(nullVarsJwt)).toBe(true);
    expect(areVariablesLocked(arrayVarsJwt)).toBe(true);
    expect(areVariablesLocked(falseEditableJwt)).toBe(true);
    expect(areVariablesLocked(stringEditableJwt)).toBe(true);
    expect(areVariablesLocked(editableJwt)).toBe(false);
    expect(areVariablesLocked(noVarsJwt)).toBe(false);
    expect(areVariablesLocked(apiKeyJwt)).toBe(false);
    expect(areVariablesLocked(nonStringUserIdJwt)).toBe(false);
    expect(areVariablesLocked("not-a-jwt")).toBe(false);

    // Default no-arg lookup reads localStorage
    storage.set(localStorageJwtKey, lockedJwt);
    expect(areVariablesLocked()).toBe(true);

    // Stateless --jwt-secret mode without ssoLoginUrl locks external user JWT (no sessionId) but not built-in session JWT
    const staticSecretConfig = { ...systemConfig, jwtSecretStatic: true };
    vi.stubGlobal(
      "fetch",
      vi.fn(
        async () =>
          new Response(JSON.stringify(staticSecretConfig), { status: 200 }),
      ),
    );
    await fetchSystemConfig();
    const builtInSessionJwt = makeJwt({
      userId: "u1",
      sessionId: "sess-1",
      variables: { tenant: "acme" },
      exp,
    });
    expect(areVariablesLocked(lockedJwt)).toBe(true);
    expect(areVariablesLocked(builtInSessionJwt)).toBe(false);

    // Non-SSO, non-static-secret mode never locks variables
    vi.stubGlobal(
      "fetch",
      vi.fn(
        async () => new Response(JSON.stringify(systemConfig), { status: 200 }),
      ),
    );
    await fetchSystemConfig();
    expect(areVariablesLocked(lockedJwt)).toBe(false);
  });

  it("getJwtVariables and getStoredVariables safely handle invalid JWTs and corrupt localStorage", () => {
    const validJwt = makeJwt({ userId: "u1", variables: { tenant: "acme" } });
    const badVarsJwt = makeJwt({ userId: "u1", variables: { tenantId: 42 } });
    const arrVarsJwt = makeJwt({ userId: "u1", variables: ["bad"] });

    expect(getJwtVariables(validJwt)).toEqual({ tenant: "acme" });
    expect(getJwtVariables(badVarsJwt)).toBeNull();
    expect(getJwtVariables(arrVarsJwt)).toBeNull();
    expect(getJwtVariables("malformed")).toBeNull();
    expect(getJwtVariables(null)).toBeNull();

    storage.set(localStorageVariablesKey, "{corrupt");
    expect(getStoredVariables()).toEqual({});
  });

  it("getVariablesString, getJwt, testLogin, and refreshJwt respect locked SSO variables and ignore stale/corrupt localStorage", async () => {
    const ssoConfig = {
      ...systemConfig,
      ssoLoginUrl: "https://sso.example.com/login",
    };
    const lockedJwt = makeJwt({
      userId: "u1",
      variables: { tenant: "acme" },
      exp: Math.floor(Date.now() / 1000) + 3600,
    });

    const fetchCalls: Array<{ url: string; init?: RequestInit }> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        fetchCalls.push({ url, init });
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(ssoConfig), { status: 200 });
        }
        return new Response(JSON.stringify({ jwt: lockedJwt }), {
          status: 200,
        });
      }),
    );

    const { fetchSystemConfig } = await import("./system");
    await fetchSystemConfig();
    fetchCalls.length = 0;

    storage.set(localStorageJwtKey, lockedJwt);
    storage.set(
      localStorageVariablesKey,
      JSON.stringify({ tenant: "tampered" }),
    );

    expect(JSON.parse(getVariablesString())).toEqual({ tenant: "acme" });

    const ok = await testLogin();
    expect(ok).toBe(true);
    const testLoginCall = fetchCalls.find((c) =>
      c.url.endsWith("api/auth/token"),
    );
    expect(testLoginCall).toBeDefined();
    expect(JSON.parse(testLoginCall!.init!.body as string)).toEqual({});

    fetchCalls.length = 0;
    const forced = await getJwt(true);
    expect(forced).toBe(lockedJwt);
    const getJwtCall = fetchCalls.find((c) => c.url.endsWith("api/auth/token"));
    expect(getJwtCall).toBeDefined();
    expect(JSON.parse(getJwtCall!.init!.body as string)).toEqual({});

    fetchCalls.length = 0;
    const refreshed = await refreshJwt("", { tenant: "tampered" });
    expect(refreshed).toBe(lockedJwt);
    const refreshCall = fetchCalls.find((c) =>
      c.url.endsWith("api/auth/token"),
    );
    expect(refreshCall).toBeDefined();
    expect(JSON.parse(refreshCall!.init!.body as string)).toEqual({});

    // Malformed shaper-jwt and corrupt shaper-variables with a valid session token recover cleanly
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(systemConfig), { status: 200 });
        }
        return new Response(JSON.stringify({ jwt: lockedJwt }), {
          status: 200,
        });
      }),
    );
    await fetchSystemConfig();
    storage.set(localStorageJwtKey, "not-a-valid-jwt");
    storage.set(localStorageTokenKey, "shapersession.valid.secret");
    storage.set(localStorageVariablesKey, "{corrupt-json");
    const recovered = await getJwt();
    expect(recovered).toBe(lockedJwt);
  });

  it("getJwt redirects immediately without posting variables when locked SSO JWT is expired and no session token exists", async () => {
    const ssoConfig = {
      ...systemConfig,
      ssoLoginUrl: "https://sso.example.com/login",
    };
    const expiredLockedJwt = makeJwt({
      userId: "u1",
      variables: { tenant: "acme" },
      exp: Math.floor(Date.now() / 1000) - 60,
    });
    const tokenCalls: unknown[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(ssoConfig), { status: 200 });
        }
        tokenCalls.push(init?.body);
        return new Response(JSON.stringify({ error: "Unauthorized" }), {
          status: 401,
        });
      }),
    );
    vi.stubGlobal("location", {
      pathname: "/dashboards/1",
      search: "",
      hash: "",
    });
    const { fetchSystemConfig } = await import("./system");
    await fetchSystemConfig();
    storage.set(localStorageJwtKey, expiredLockedJwt);

    await expect(getJwt()).rejects.toBeDefined();
    expect(tokenCalls).toEqual([]);
    expect(storage.has(localStorageJwtKey)).toBe(false);
  });

  it("getJwt and testLogin do not leak a locked external JWT's variables onto a built-in session token exchange", async () => {
    const staticSecretConfig = { ...systemConfig, jwtSecretStatic: true };
    const exp = Math.floor(Date.now() / 1000) + 3600;
    const lockedExternalJwt = makeJwt({
      userId: "ext-1",
      variables: { tenant: "acme" },
      exp,
    });
    const builtInJwt = makeJwt({ userId: "u1", sessionId: "s1", exp });
    const bodies: unknown[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(staticSecretConfig), {
            status: 200,
          });
        }
        bodies.push(JSON.parse(init!.body as string));
        return new Response(JSON.stringify({ jwt: builtInJwt }), {
          status: 200,
        });
      }),
    );
    const { fetchSystemConfig } = await import("./system");
    await fetchSystemConfig();

    // Case 1: no shaper-variables stored -> must send {}, NOT { tenant: "acme" }
    storage.set(localStorageJwtKey, lockedExternalJwt);
    storage.set(localStorageTokenKey, "shapersession.valid.secret");
    expect(await testLogin()).toBe(true);

    // Case 2: editable shaper-variables stored -> sends editable vars, NOT locked JWT vars
    storage.set(localStorageJwtKey, lockedExternalJwt);
    storage.set(localStorageVariablesKey, JSON.stringify({ city: "Berlin" }));
    await getJwt(true);

    expect(bodies).toEqual([
      { token: "shapersession.valid.secret", variables: {} },
      { token: "shapersession.valid.secret", variables: { city: "Berlin" } },
    ]);
  });

  it("SSO mode with leftover shapersession.* in localStorage still treats Authorization SSO JWT as locked", async () => {
    const ssoConfig = {
      ...systemConfig,
      ssoLoginUrl: "https://sso.example.com/login",
    };
    const exp = Math.floor(Date.now() / 1000) + 3600;
    const lockedJwt = makeJwt({
      userId: "u1",
      variables: { tenant: "acme" },
      exp,
    });
    const bodies: unknown[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(ssoConfig), { status: 200 });
        }
        bodies.push(JSON.parse(init!.body as string));
        return new Response(JSON.stringify({ jwt: lockedJwt }), {
          status: 200,
        });
      }),
    );
    const { fetchSystemConfig } = await import("./system");
    await fetchSystemConfig();

    storage.set(localStorageJwtKey, lockedJwt);
    storage.set(localStorageTokenKey, "shapersession.stale.secret");
    storage.set(
      localStorageVariablesKey,
      JSON.stringify({ tenant: "tampered" }),
    );

    await refreshJwt("shapersession.stale.secret", { tenant: "tampered" });
    expect(bodies).toEqual([{ token: "shapersession.stale.secret" }]);
  });

  it("testLogin clears credentials when SSO-lock retry fails or 403 returns non-JSON", async () => {
    const ssoConfig = {
      ...systemConfig,
      ssoLoginUrl: "https://sso.example.com/login",
    };
    const exp = Math.floor(Date.now() / 1000) + 3600;
    const clientUnlockedJwt = makeJwt({ userId: "u1", exp });

    // Retry fails with 401
    let callCount = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(ssoConfig), { status: 200 });
        }
        callCount += 1;
        if (callCount === 1) {
          return new Response(
            JSON.stringify({
              error: "Variables set by SSO cannot be modified",
            }),
            { status: 403 },
          );
        }
        return new Response(JSON.stringify({ error: "Unauthorized" }), {
          status: 401,
        });
      }),
    );
    const { fetchSystemConfig } = await import("./system");
    await fetchSystemConfig();
    storage.set(localStorageJwtKey, clientUnlockedJwt);
    storage.set(localStorageVariablesKey, JSON.stringify({ tenant: "other" }));

    expect(await testLogin()).toBe(false);
    expect(callCount).toBe(2);
    expect(storage.has(localStorageJwtKey)).toBe(false);

    // Non-JSON 403 clears credentials without throwing
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(ssoConfig), { status: 200 });
        }
        return new Response("Forbidden", { status: 403 });
      }),
    );
    storage.set(localStorageJwtKey, clientUnlockedJwt);
    expect(await testLogin()).toBe(false);
    expect(storage.has(localStorageJwtKey)).toBe(false);
  });

  it("testLogin clears credentials on a permission 403 even when variables were sent", async () => {
    const editableJwt = makeJwt({
      userId: "u1",
      exp: Math.floor(Date.now() / 1000) + 3600,
    });
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(systemConfig), { status: 200 });
        }
        return new Response(
          JSON.stringify({
            error: "Missing required permission: generate_jwt",
          }),
          { status: 403 },
        );
      }),
    );

    const { loadSystemConfig } = await import("./system");
    await loadSystemConfig();

    storage.set(localStorageJwtKey, editableJwt);
    storage.set(localStorageTokenKey, "shapersession.valid.secret");
    storage.set(localStorageVariablesKey, JSON.stringify({ city: "Berlin" }));

    const ok = await testLogin();
    expect(ok).toBe(false);
    expect(storage.has(localStorageJwtKey)).toBe(false);
    expect(storage.has(localStorageTokenKey)).toBe(false);
  });

  it("testLogin retries without variables when the server reports SSO-locked variables", async () => {
    const ssoConfig = {
      ...systemConfig,
      ssoLoginUrl: "https://sso.example.com/login",
    };
    const exp = Math.floor(Date.now() / 1000) + 3600;
    // The client sees this JWT as unlocked, but the server treats its variables as locked.
    const clientUnlockedJwt = makeJwt({ userId: "u1", exp });
    const lockedJwt = makeJwt({
      userId: "u1",
      variables: { tenant: "acme" },
      exp,
    });
    const bodies: unknown[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(ssoConfig), { status: 200 });
        }
        const body = JSON.parse(init!.body as string);
        bodies.push(body);
        if (body.variables !== undefined) {
          return new Response(
            JSON.stringify({
              error: "Variables set by SSO cannot be modified",
            }),
            { status: 403 },
          );
        }
        return new Response(JSON.stringify({ jwt: lockedJwt }), {
          status: 200,
        });
      }),
    );

    const { fetchSystemConfig } = await import("./system");
    await fetchSystemConfig();
    storage.set(localStorageJwtKey, clientUnlockedJwt);
    storage.set(localStorageVariablesKey, JSON.stringify({ tenant: "other" }));

    const ok = await testLogin();
    expect(ok).toBe(true);
    expect(bodies).toEqual([{ variables: { tenant: "other" } }, {}]);
    expect(storage.get(localStorageJwtKey)).toBe(lockedJwt);
    expect(storage.has(localStorageVariablesKey)).toBe(false);
  });

  it("refreshJwt judges the variables lock on the credential the server exchanges", async () => {
    const staticSecretConfig = { ...systemConfig, jwtSecretStatic: true };
    const exp = Math.floor(Date.now() / 1000) + 3600;
    const staleLockedJwt = makeJwt({
      userId: "ext-1",
      variables: { tenant: "acme" },
      exp,
    });
    const bodies: unknown[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(staticSecretConfig), {
            status: 200,
          });
        }
        bodies.push(JSON.parse(init!.body as string));
        return new Response(JSON.stringify({ jwt: "new" }), { status: 200 });
      }),
    );
    const { fetchSystemConfig } = await import("./system");
    await fetchSystemConfig();
    storage.set(localStorageJwtKey, staleLockedJwt);

    // A session token in the body is exchanged instead of the stored JWT, so variables are sent.
    await refreshJwt("shapersession.valid.secret", { city: "Berlin" });
    // A JWT in the body is exchanged itself; its lock applies.
    await refreshJwt(staleLockedJwt, { tenant: "other" });
    expect(bodies).toEqual([
      { token: "shapersession.valid.secret", variables: { city: "Berlin" } },
      { token: staleLockedJwt },
    ]);
  });

  it("getJwt keeps a locked JWT's variables when login is not required and no JWT is sent", async () => {
    const noLoginConfig = {
      ...systemConfig,
      loginRequired: false,
      jwtSecretStatic: true,
    };
    const expiredLockedJwt = makeJwt({
      userId: "ext-1",
      variables: { tenant: "acme" },
      exp: Math.floor(Date.now() / 1000) - 60,
    });
    const bodies: unknown[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(noLoginConfig), { status: 200 });
        }
        bodies.push(JSON.parse(init!.body as string));
        return new Response(JSON.stringify({ jwt: "new" }), { status: 200 });
      }),
    );
    const { fetchSystemConfig } = await import("./system");
    await fetchSystemConfig();
    storage.set(localStorageJwtKey, expiredLockedJwt);

    await getJwt();
    expect(bodies).toEqual([{ variables: { tenant: "acme" } }]);
  });

  it("testLogin clears corrupt shaper-jwt values with invalid header characters", async () => {
    const tokenCalls: Array<{ headers?: HeadersInit; body?: BodyInit | null }> =
      [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(systemConfig), { status: 200 });
        }
        tokenCalls.push({ headers: init?.headers, body: init?.body });
        return new Response(JSON.stringify({ jwt: "fresh-jwt" }), {
          status: 200,
        });
      }),
    );

    const { loadSystemConfig } = await import("./system");
    await loadSystemConfig();

    // Without a session token, clears corrupt JWT and returns false without calling /api/auth/token
    storage.set(localStorageJwtKey, "corrupt\nheader");
    expect(await testLogin()).toBe(false);
    expect(storage.has(localStorageJwtKey)).toBe(false);
    expect(tokenCalls).toEqual([]);

    // With a valid session token, strips corrupt JWT and exchanges the session token cleanly
    storage.set(localStorageJwtKey, "bad\u00e9jwt");
    storage.set(localStorageTokenKey, "shapersession.valid.secret");
    expect(await testLogin()).toBe(true);
    expect(tokenCalls).toHaveLength(1);
    expect(
      (tokenCalls[0].headers as Record<string, string>).Authorization,
    ).toBeUndefined();
    expect(storage.get(localStorageJwtKey)).toBe("fresh-jwt");
  });

  describe("applyUrlToken (login CSRF protection)", () => {
    const futureExp = () => Math.floor(Date.now() / 1000) + 3600;
    const pastExp = () => Math.floor(Date.now() / 1000) - 60;

    it("rejects URL tokens in built-in auth mode (no ssoLoginUrl and no jwtSecretStatic) without touching storage or network", async () => {
      const fetchMock = vi.fn(async (url: string) => {
        if (url.endsWith("api/system/config")) {
          return new Response(JSON.stringify(systemConfig), { status: 200 });
        }
        throw new Error("unexpected token exchange in built-in auth mode");
      });
      vi.stubGlobal("fetch", fetchMock);

      const { fetchSystemConfig } = await import("./system");
      await fetchSystemConfig();

      const attackerJwt = makeJwt({ userId: "attacker", exp: futureExp() });
      storage.set(localStorageJwtKey, "victim-jwt");
      storage.set(localStorageTokenKey, "shapersession.victim.secret");
      storage.set(
        localStorageVariablesKey,
        JSON.stringify({ tenant: "victim" }),
      );

      expect(await applyUrlToken(attackerJwt)).toBe(false);
      expect(storage.get(localStorageJwtKey)).toBe("victim-jwt");
      expect(storage.get(localStorageTokenKey)).toBe(
        "shapersession.victim.secret",
      );
      expect(storage.get(localStorageVariablesKey)).toBe(
        JSON.stringify({ tenant: "victim" }),
      );
      expect(fetchMock).toHaveBeenCalledTimes(1); // only system config
    });

    it("rejects malformed, expired, scoped, non-user, and built-in-session URL tokens before network calls", async () => {
      const ssoConfig = {
        ...systemConfig,
        ssoLoginUrl: "https://sso.example.com/login",
      };
      const tokenCalls: unknown[] = [];
      vi.stubGlobal(
        "fetch",
        vi.fn(async (url: string) => {
          if (url.endsWith("api/system/config")) {
            return new Response(JSON.stringify(ssoConfig), { status: 200 });
          }
          tokenCalls.push(url);
          return new Response(JSON.stringify({ jwt: "should-not-happen" }), {
            status: 200,
          });
        }),
      );

      const { fetchSystemConfig } = await import("./system");
      await fetchSystemConfig();

      const badTokens = [
        "",
        "not-a-jwt",
        "shapersession.sess1.secret",
        "eyJ.bad\nheader.sig",
        makeJwt({ userId: "u1", exp: futureExp() }).replace(/\.[^.]+$/, "."), // empty signature
        `${makeJwt({ userId: "u1", exp: futureExp() })} trailing-space`,
        makeJwt({ userId: "u1", exp: pastExp() }),
        makeJwt({ userId: "u1" }), // missing exp
        makeJwt({ exp: futureExp() }), // missing userId
        makeJwt({ userId: "u1", dashboardId: "dash-1", exp: futureExp() }),
        makeJwt({ userId: "u1", longLived: true, exp: futureExp() }),
        makeJwt({
          userId: "u1",
          permissions: ["schema:read"],
          exp: futureExp(),
        }),
        makeJwt({ userId: "u1", apiToken: true, exp: futureExp() }),
        makeJwt({ userId: "u1", apiKeyId: "key-1", exp: futureExp() }),
        makeJwt({ userId: "u1", public: "public", exp: futureExp() }),
        makeJwt({
          userId: "u1",
          sessionId: "s1",
          pwdRev: "rev1",
          exp: futureExp(),
        }),
      ];

      for (const bad of badTokens) {
        expect(await applyUrlToken(bad)).toBe(false);
        expect(storage.has(localStorageJwtKey)).toBe(false);
      }
      expect(tokenCalls).toEqual([]);

      // Reject URL tokens when loginRequired is false even if jwtSecretStatic is true
      const noAuthConfig = {
        ...systemConfig,
        loginRequired: false,
        jwtSecretStatic: true,
      };
      vi.stubGlobal(
        "fetch",
        vi.fn(async (url: string) => {
          if (url.endsWith("api/system/config")) {
            return new Response(JSON.stringify(noAuthConfig), { status: 200 });
          }
          tokenCalls.push(url);
          return new Response(JSON.stringify({ jwt: "should-not-happen" }), {
            status: 200,
          });
        }),
      );
      await fetchSystemConfig();
      expect(
        await applyUrlToken(makeJwt({ userId: "u1", exp: futureExp() })),
      ).toBe(false);
      expect(tokenCalls).toEqual([]);

      // Also reject sessionId JWTs when jwtSecretStatic is set without ssoLoginUrl
      const staticConfig = { ...systemConfig, jwtSecretStatic: true };
      vi.stubGlobal(
        "fetch",
        vi.fn(async (url: string) => {
          if (url.endsWith("api/system/config")) {
            return new Response(JSON.stringify(staticConfig), { status: 200 });
          }
          tokenCalls.push(url);
          return new Response(JSON.stringify({ jwt: "should-not-happen" }), {
            status: 200,
          });
        }),
      );
      await fetchSystemConfig();
      expect(
        await applyUrlToken(
          makeJwt({ userId: "u1", sessionId: "s1", exp: futureExp() }),
        ),
      ).toBe(false);
      expect(tokenCalls).toEqual([]);
    });

    it("protects an active existing session without re-fetching system config", async () => {
      const ssoConfig = {
        ...systemConfig,
        ssoLoginUrl: "https://sso.example.com/login",
      };
      const victimJwt = makeJwt({ userId: "victim", exp: futureExp() });
      const attackerJwt = makeJwt({ userId: "attacker", exp: futureExp() });
      let configFetches = 0;

      vi.stubGlobal(
        "fetch",
        vi.fn(async (url: string, init?: RequestInit) => {
          if (url.endsWith("api/system/config")) {
            configFetches++;
            return new Response(JSON.stringify(ssoConfig), { status: 200 });
          }
          const auth = (init?.headers as Record<string, string>)?.Authorization;
          if (auth === `Bearer ${victimJwt}`) {
            return new Response(JSON.stringify({ jwt: victimJwt }), {
              status: 200,
            });
          }
          return new Response(JSON.stringify({ jwt: attackerJwt }), {
            status: 200,
          });
        }),
      );

      const { fetchSystemConfig } = await import("./system");
      await fetchSystemConfig();
      storage.set(localStorageJwtKey, victimJwt);

      expect(await applyUrlToken(attackerJwt)).toBe(false);
      expect(storage.get(localStorageJwtKey)).toBe(victimJwt);
      expect(configFetches).toBe(1); // applyUrlToken must not re-fetch /api/system/config
    });

    it("protects an active built-in session token in jwtSecretStatic mode", async () => {
      const staticConfig = { ...systemConfig, jwtSecretStatic: true };
      const expiredBuiltInJwt = makeJwt({
        userId: "u-builtin",
        sessionId: "s1",
        pwdRev: "r1",
        exp: pastExp(),
      });
      const refreshedBuiltInJwt = makeJwt({
        userId: "u-builtin",
        sessionId: "s1",
        pwdRev: "r1",
        exp: futureExp(),
      });
      const attackerExternalJwt = makeJwt({
        userId: "attacker-ext",
        exp: futureExp(),
      });

      vi.stubGlobal(
        "fetch",
        vi.fn(async (url: string, init?: RequestInit) => {
          if (url.endsWith("api/system/config")) {
            return new Response(JSON.stringify(staticConfig), { status: 200 });
          }
          const parsedBody = JSON.parse((init?.body as string) || "{}");
          if (parsedBody.token === "shapersession.victim.secret") {
            return new Response(JSON.stringify({ jwt: refreshedBuiltInJwt }), {
              status: 200,
            });
          }
          return new Response(JSON.stringify({ jwt: attackerExternalJwt }), {
            status: 200,
          });
        }),
      );

      const { fetchSystemConfig } = await import("./system");
      await fetchSystemConfig();
      storage.set(localStorageJwtKey, expiredBuiltInJwt);
      storage.set(localStorageTokenKey, "shapersession.victim.secret");

      expect(await applyUrlToken(attackerExternalJwt)).toBe(false);
      expect(storage.get(localStorageJwtKey)).toBe(refreshedBuiltInJwt);
      expect(storage.get(localStorageTokenKey)).toBe(
        "shapersession.victim.secret",
      );
    });

    it("does not overwrite an existing session when testLogin encounters a transient 500 or network error", async () => {
      const ssoConfig = {
        ...systemConfig,
        ssoLoginUrl: "https://sso.example.com/login",
      };
      const victimJwt = makeJwt({ userId: "victim", exp: futureExp() });
      const attackerJwt = makeJwt({ userId: "attacker", exp: futureExp() });

      // 1. HTTP 500 on existing session check
      vi.stubGlobal(
        "fetch",
        vi.fn(async (url: string, init?: RequestInit) => {
          if (url.endsWith("api/system/config")) {
            return new Response(JSON.stringify(ssoConfig), { status: 200 });
          }
          const auth = (init?.headers as Record<string, string>)?.Authorization;
          if (auth === `Bearer ${victimJwt}`) {
            return new Response("server error", { status: 500 });
          }
          return new Response(JSON.stringify({ jwt: attackerJwt }), {
            status: 200,
          });
        }),
      );

      const { fetchSystemConfig } = await import("./system");
      await fetchSystemConfig();
      storage.set(localStorageJwtKey, victimJwt);

      expect(await applyUrlToken(attackerJwt)).toBe(false);
      expect(storage.get(localStorageJwtKey)).toBe(victimJwt);

      // 2. Rejected fetch promise (network error) on existing session check
      vi.stubGlobal(
        "fetch",
        vi.fn(async (url: string) => {
          if (url.endsWith("api/system/config")) {
            return new Response(JSON.stringify(ssoConfig), { status: 200 });
          }
          throw new TypeError("network down");
        }),
      );
      expect(await applyUrlToken(attackerJwt)).toBe(false);
      expect(storage.get(localStorageJwtKey)).toBe(victimJwt);
    });

    it("rejects server-invalid, malformed-response, or network-failing candidate URL tokens without writing to localStorage", async () => {
      const ssoConfig = {
        ...systemConfig,
        ssoLoginUrl: "https://sso.example.com/login",
      };
      const forgedJwt = makeJwt({ userId: "attacker", exp: futureExp() });

      // 1. Server returns 401
      vi.stubGlobal(
        "fetch",
        vi.fn(async (url: string) => {
          if (url.endsWith("api/system/config")) {
            return new Response(JSON.stringify(ssoConfig), { status: 200 });
          }
          return new Response(JSON.stringify({ error: "Invalid token" }), {
            status: 401,
          });
        }),
      );

      const { fetchSystemConfig } = await import("./system");
      await fetchSystemConfig();

      expect(await applyUrlToken(forgedJwt)).toBe(false);
      expect(storage.has(localStorageJwtKey)).toBe(false);

      // 2. Server returns 200 with non-JWT body
      vi.stubGlobal(
        "fetch",
        vi.fn(
          async () =>
            new Response(JSON.stringify({ jwt: "not-a-jwt" }), { status: 200 }),
        ),
      );
      expect(await applyUrlToken(forgedJwt)).toBe(false);
      expect(storage.has(localStorageJwtKey)).toBe(false);

      // 3. Server returns 200 with non-JSON body
      vi.stubGlobal(
        "fetch",
        vi.fn(async () => new Response("<html>error</html>", { status: 200 })),
      );
      expect(await applyUrlToken(forgedJwt)).toBe(false);
      expect(storage.has(localStorageJwtKey)).toBe(false);

      // 4. Network error during candidate exchange
      vi.stubGlobal(
        "fetch",
        vi.fn(async () => {
          throw new TypeError("offline");
        }),
      );
      expect(await applyUrlToken(forgedJwt)).toBe(false);
      expect(storage.has(localStorageJwtKey)).toBe(false);
    });

    it("accepts server-validated external URL tokens in SSO mode (clean and IdP sessionId) and jwtSecretStatic mode", async () => {
      const ssoConfig = {
        ...systemConfig,
        ssoLoginUrl: "https://sso.example.com/login",
      };
      const staleJwt = makeJwt({ userId: "old-user", exp: futureExp() });
      const freshSsoJwt = makeJwt({
        userId: "sso-user",
        sessionId: "idp-sess-1",
        variables: { tenant: "acme" },
        exp: futureExp(),
      });
      const verifiedJwt = makeJwt({
        userId: "sso-user",
        sessionId: "idp-sess-1",
        variables: { tenant: "acme" },
        exp: futureExp() + 60,
      });

      vi.stubGlobal(
        "fetch",
        vi.fn(async (url: string, init?: RequestInit) => {
          if (url.endsWith("api/system/config")) {
            return new Response(JSON.stringify(ssoConfig), { status: 200 });
          }
          const auth = (init?.headers as Record<string, string>)?.Authorization;
          if (auth === `Bearer ${staleJwt}`) {
            return new Response(JSON.stringify({ error: "Unauthorized" }), {
              status: 401,
            });
          }
          if (auth === `Bearer ${freshSsoJwt}`) {
            return new Response(JSON.stringify({ jwt: verifiedJwt }), {
              status: 200,
            });
          }
          return new Response(JSON.stringify({ error: "Unauthorized" }), {
            status: 401,
          });
        }),
      );

      const { fetchSystemConfig } = await import("./system");
      await fetchSystemConfig();

      // 1. Clean logged-out state with IdP sessionId (no pwdRev)
      expect(await applyUrlToken(freshSsoJwt)).toBe(true);
      expect(storage.get(localStorageJwtKey)).toBe(verifiedJwt);

      // 2. Prior session revoked -> accepts fresh SSO token and clears stale variables
      storage.set(localStorageJwtKey, staleJwt);
      storage.set(localStorageVariablesKey, JSON.stringify({ stale: "1" }));
      expect(await applyUrlToken(freshSsoJwt)).toBe(true);
      expect(storage.get(localStorageJwtKey)).toBe(verifiedJwt);
      expect(storage.has(localStorageTokenKey)).toBe(false);
      expect(storage.has(localStorageVariablesKey)).toBe(false);

      // 3. jwtSecretStatic-only mode accepts stateless external user JWT (no sessionId)
      storage.clear();
      const staticConfig = { ...systemConfig, jwtSecretStatic: true };
      const extJwt = makeJwt({ userId: "ext-user", exp: futureExp() });
      const verifiedExtJwt = makeJwt({
        userId: "ext-user",
        exp: futureExp() + 60,
      });
      vi.stubGlobal(
        "fetch",
        vi.fn(async (url: string, init?: RequestInit) => {
          if (url.endsWith("api/system/config")) {
            return new Response(JSON.stringify(staticConfig), { status: 200 });
          }
          if (
            (init?.headers as Record<string, string>)?.Authorization ===
            `Bearer ${extJwt}`
          ) {
            return new Response(JSON.stringify({ jwt: verifiedExtJwt }), {
              status: 200,
            });
          }
          return new Response(JSON.stringify({ error: "Unauthorized" }), {
            status: 401,
          });
        }),
      );
      await fetchSystemConfig();
      expect(await applyUrlToken(extJwt)).toBe(true);
      expect(storage.get(localStorageJwtKey)).toBe(verifiedExtJwt);
    });
  });
});
