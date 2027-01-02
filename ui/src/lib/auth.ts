// SPDX-License-Identifier: MPL-2.0

import * as React from "react";
import { z } from "zod";
import {
  getSystemConfig,
  type ISystemConfig,
  loadSystemConfig,
  reloadSystemConfig,
} from "./system";
import { goToLoginPage, parseJwt } from "./utils";

export interface IAuthContext {
  login: (
    email: string,
    password: string,
    variables?: Variables,
  ) => Promise<boolean>;
  loginWithToken: (token: string, variables?: Variables) => Promise<boolean>;
  hash: string;
  variables: Variables;
  variablesLocked: boolean;
  updateVariables: (text: string) => Promise<boolean>;
  userName: string;
  userId: string;
  refreshUserName: () => Promise<void>;
  syncFromStorage: () => void;
}

const zVariables = z.record(
  z.string().min(1),
  z.union([z.string(), z.array(z.string())]),
);
export type Variables = z.infer<typeof zVariables>;

export const localStorageTokenKey = "shaper-session-token";
export const localStorageJwtKey = "shaper-jwt";
export const localStorageVariablesKey = "shaper-variables";

export const sessionTokenPrefix = "shapersession.";
const ssoVariablesLockedError = "Variables set by SSO cannot be modified";

export const isCompactJwt = (token: string) =>
  token.startsWith("ey") && token.split(".").length === 3;

const httpSchemeRegex = /^https?:\/\//i;
const validHeaderValueRegex = /^[\x21-\x7e ]+$/;
const strictCompactJwtRegex =
  /^ey[A-Za-z0-9_-]*\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$/;

/**
 * Resolves a redirect target to an allowed same-origin URL within Shaper's configured base path,
 * preventing cross-origin open redirects, subpath escapes (e.g. `/shaper/../other-app`), and
 * token smuggling via `?token=` / `#token=` / `#ey...` in the redirect URL.
 */
export function getFinalSSORedirectUrl(
  redirectTarget?: string,
  origin = typeof window !== "undefined" ? window.location.origin : "",
  baseUrl = typeof window !== "undefined"
    ? window.shaper.defaultBaseUrl || "/"
    : "/",
): string {
  let basePath = baseUrl;
  if (httpSchemeRegex.test(baseUrl)) {
    try {
      basePath = new URL(baseUrl).pathname;
    } catch {
      basePath = "/";
    }
  }

  if (!basePath.startsWith("/")) {
    basePath = "/" + basePath;
  }

  const cleanBase = basePath.replace(/\/+$/, "");
  const fallbackUrl = new URL(`${cleanBase}/`, origin).toString();

  const isAllowedUrl = (url: URL) =>
    (url.protocol === "http:" || url.protocol === "https:") &&
    url.origin === origin &&
    url.username === "" &&
    url.password === "" &&
    (cleanBase === "" ||
      url.pathname === cleanBase ||
      url.pathname.startsWith(cleanBase + "/"));

  const finalizeAllowedUrl = (url: URL) => {
    if (!isAllowedUrl(url)) {
      return fallbackUrl;
    }
    const { cleanUrl } = extractAndClearTokenFromUrl(
      url.search,
      url.hash,
      url.pathname,
    );
    try {
      const sanitized = new URL(cleanUrl, origin);
      return isAllowedUrl(sanitized) ? sanitized.toString() : fallbackUrl;
    } catch {
      return fallbackUrl;
    }
  };

  if (redirectTarget && httpSchemeRegex.test(redirectTarget)) {
    try {
      return finalizeAllowedUrl(new URL(redirectTarget));
    } catch {
      // Fall back to default app URL on invalid redirect URL
    }
    return fallbackUrl;
  }

  const pathAndQuery = redirectTarget || "/";

  if (cleanBase !== "") {
    if (
      pathAndQuery === cleanBase ||
      pathAndQuery.startsWith(cleanBase + "/") ||
      pathAndQuery.startsWith(cleanBase + "?") ||
      pathAndQuery.startsWith(cleanBase + "#")
    ) {
      try {
        return finalizeAllowedUrl(new URL(pathAndQuery, origin));
      } catch {
        return fallbackUrl;
      }
    }
  }

  const cleanTarget = pathAndQuery.startsWith("/")
    ? pathAndQuery
    : "/" + pathAndQuery;
  const fullPath = `${cleanBase}${cleanTarget}`;
  try {
    return finalizeAllowedUrl(new URL(fullPath, origin));
  } catch {
    return fallbackUrl;
  }
}

/**
 * Resolves a redirect target to a safe same-origin path (pathname + search + hash)
 * within Shaper's configured base path, with any smuggled token parameters stripped.
 */
export function getSafeRedirectPath(
  redirectTarget?: string,
  origin = typeof window !== "undefined" ? window.location.origin : "",
  baseUrl = typeof window !== "undefined"
    ? window.shaper.defaultBaseUrl || "/"
    : "/",
): string {
  const safeUrl = new URL(
    getFinalSSORedirectUrl(redirectTarget, origin, baseUrl),
  );
  return safeUrl.pathname + safeUrl.search + safeUrl.hash;
}

/**
 * Extracts authentication token from URL hash fragment (#token=...) or search query (?token=...).
 * Passing tokens via hash fragment is more secure as fragments are never sent to the server,
 * preventing tokens from appearing in server access logs, reverse proxy logs, or Referer headers.
 *
 * Supports:
 * - #token=...
 * - #?token=...
 * - Raw compact JWT in hash (#ey...)
 * - ?token=... (legacy fallback)
 *
 * Returns the extracted token (if any) and the clean URL with token removed from both search and hash.
 */
export function extractAndClearTokenFromUrl(
  search = typeof window !== "undefined" ? window.location.search : "",
  hash = typeof window !== "undefined" ? window.location.hash : "",
  pathname = typeof window !== "undefined" ? window.location.pathname : "",
): { token: string | null; cleanUrl: string } {
  const urlParams = new URLSearchParams(search);

  let rawHash = hash.startsWith("#") ? hash.slice(1) : hash;
  const startsWithQuestion = rawHash.startsWith("?");
  if (startsWithQuestion) {
    rawHash = rawHash.slice(1);
  }

  const isDirectJwt = isCompactJwt(rawHash);
  const hashParams = new URLSearchParams(rawHash);

  const tokenFromHash = isDirectJwt
    ? rawHash
    : (hashParams.getAll("token").find(Boolean) ?? null);
  const tokenFromSearch = urlParams.getAll("token").find(Boolean) ?? null;

  // Prefer hash token (secure) over search query param (legacy)
  const token = tokenFromHash || tokenFromSearch || null;

  let newHash = hash;
  if (isDirectJwt || hashParams.has("token")) {
    if (isDirectJwt) {
      newHash = "";
    } else {
      hashParams.delete("token");
      const remainingHash = hashParams.toString();
      newHash = remainingHash
        ? startsWithQuestion
          ? "#?" + remainingHash
          : "#" + remainingHash
        : "";
    }
  }

  let cleanSearch = search;
  if (urlParams.has("token")) {
    urlParams.delete("token");
    const newSearch = urlParams.toString();
    cleanSearch = newSearch ? "?" + newSearch : "";
  }
  const normalizedPathname = pathname.replace(/^\/+/, "/");
  const cleanUrl = normalizedPathname + cleanSearch + newHash;

  return { token, cleanUrl };
}

/**
 * Validates and applies a URL-supplied SSO/external JWT token.
 *
 * Defends against login CSRF and session clobbering:
 * - Rejects URL tokens unless external JWT auth (ssoLoginUrl or jwtSecretStatic) is enabled.
 * - Validates JWT structure, header safety, userId, expiry, and disallows scoped/built-in session tokens.
 * - Never overwrites an active existing session (verified via testLogin; fails closed on transient errors).
 * - Validates the candidate token with the server (/api/auth/token) before storing anything in localStorage.
 */
export async function applyUrlToken(token: string): Promise<boolean> {
  if (typeof window === "undefined" || !token) {
    return false;
  }
  let config: ISystemConfig;
  try {
    config = getSystemConfig();
  } catch {
    return false;
  }
  if (
    !config.loginRequired ||
    (!config.ssoLoginUrl && !config.jwtSecretStatic)
  ) {
    return false;
  }
  if (!strictCompactJwtRegex.test(token)) {
    return false;
  }
  const claims = parseJwtSafe(token);
  if (
    !claims ||
    typeof claims.userId !== "string" ||
    claims.userId.length === 0 ||
    typeof claims.exp !== "number" ||
    Date.now() / 1000 >= claims.exp ||
    Object.prototype.hasOwnProperty.call(claims, "dashboardId") ||
    Object.prototype.hasOwnProperty.call(claims, "permissions") ||
    Object.prototype.hasOwnProperty.call(claims, "apiToken") ||
    Object.prototype.hasOwnProperty.call(claims, "apiKeyId") ||
    Object.prototype.hasOwnProperty.call(claims, "public") ||
    claims.longLived === true
  ) {
    return false;
  }
  const hasSessionId = Object.prototype.hasOwnProperty.call(
    claims,
    "sessionId",
  );
  const hasPwdRev = Object.prototype.hasOwnProperty.call(claims, "pwdRev");
  if ((!config.ssoLoginUrl && hasSessionId) || (hasSessionId && hasPwdRev)) {
    return false;
  }

  // Protect any active existing session from being silently replaced.
  const existingJwt = localStorage.getItem(localStorageJwtKey);
  const existingSessionToken = localStorage.getItem(localStorageTokenKey);
  if (existingJwt || existingSessionToken) {
    let stillLoggedIn: boolean;
    try {
      stillLoggedIn = await testLogin({ skipConfigReload: true });
    } catch {
      return false;
    }
    if (stillLoggedIn) {
      return false;
    }
    // If testLogin left credentials in place (e.g. transient 5xx or network error),
    // keep the existing session intact rather than clobbering it.
    if (
      localStorage.getItem(localStorageJwtKey) ||
      localStorage.getItem(localStorageTokenKey)
    ) {
      return false;
    }
  }

  // Validate the candidate token server-side before writing it to localStorage.
  try {
    const response = await fetch(
      `${window.shaper.defaultBaseUrl}api/auth/token`,
      {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          Authorization: `Bearer ${token}`,
        },
        body: JSON.stringify({}),
      },
    );
    if (response.status !== 200) {
      return false;
    }
    const res = await response.json().catch(() => null);
    if (
      !res ||
      typeof res.jwt !== "string" ||
      !strictCompactJwtRegex.test(res.jwt)
    ) {
      return false;
    }
    localStorage.setItem(localStorageJwtKey, res.jwt);
    localStorage.removeItem(localStorageTokenKey);
    localStorage.removeItem(localStorageVariablesKey);
    return true;
  } catch {
    return false;
  }
}

export const AuthContext = React.createContext<IAuthContext | null>(null);

export function useAuth() {
  const context = React.useContext(AuthContext);
  if (!context) {
    throw new Error("useAuth must be used within an AuthProvider");
  }
  return context;
}

export async function logout() {
  const jwt = localStorage.getItem(localStorageJwtKey);
  if (jwt) {
    await fetch(`${window.shaper.defaultBaseUrl}api/logout`, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Authorization: jwt,
      },
    });
  }
  localStorage.clear();
  loadSystemConfig();
  return goToLoginPage(true);
}

const ssoVariablesEditableClaim = "shaperVariablesEditable";

export const parseJwtSafe = (
  jwt: string | null | undefined,
): Record<string, unknown> | null => {
  if (!jwt) {
    return null;
  }
  try {
    const claims = parseJwt(jwt);
    if (claims && typeof claims === "object" && !Array.isArray(claims)) {
      return claims as Record<string, unknown>;
    }
  } catch {
    // Ignore invalid JWT format
  }
  return null;
};

const parseVariablesFromClaims = (
  claims: Record<string, unknown> | null,
): Variables | null => {
  if (
    claims &&
    claims.variables &&
    typeof claims.variables === "object" &&
    !Array.isArray(claims.variables)
  ) {
    try {
      return zVariables.parse(claims.variables);
    } catch {
      // Ignore malformed variables claim
    }
  }
  return null;
};

const areClaimsVariablesLocked = (
  claims: Record<string, unknown> | null,
): boolean => {
  if (!claims) {
    return false;
  }
  let config: ReturnType<typeof getSystemConfig>;
  try {
    config = getSystemConfig();
  } catch {
    return false;
  }
  const hasUserId =
    typeof claims.userId === "string" && claims.userId.length > 0;
  if (!hasUserId) {
    return false;
  }
  const hasSessionId = Object.prototype.hasOwnProperty.call(
    claims,
    "sessionId",
  );
  const isExternalUser =
    Boolean(config.ssoLoginUrl) ||
    (Boolean(config.jwtSecretStatic) && !hasSessionId);
  if (!isExternalUser) {
    return false;
  }
  if (claims[ssoVariablesEditableClaim] === true) {
    return false;
  }
  return Object.prototype.hasOwnProperty.call(claims, "variables");
};

export const getJwtVariables = (jwt: string | null): Variables | null => {
  return parseVariablesFromClaims(parseJwtSafe(jwt));
};

export const areVariablesLocked = (jwt?: string | null): boolean => {
  if (typeof window === "undefined") {
    return false;
  }
  const token =
    jwt !== undefined ? jwt : localStorage.getItem(localStorageJwtKey);
  return areClaimsVariablesLocked(parseJwtSafe(token));
};

export const getVariablesString = () => {
  if (typeof window === "undefined") {
    return "{}";
  }
  const jwt = localStorage.getItem(localStorageJwtKey);
  const claims = parseJwtSafe(jwt);
  if (areClaimsVariablesLocked(claims)) {
    const jwtVars = parseVariablesFromClaims(claims);
    return JSON.stringify(jwtVars ?? {});
  }
  const stored = localStorage.getItem(localStorageVariablesKey);
  if (stored != null) {
    return stored;
  }
  const jwtVars = parseVariablesFromClaims(claims);
  if (jwtVars) {
    return JSON.stringify(jwtVars);
  }
  return "{}";
};

export const getVariables = (s: string): Variables => {
  return zVariables.parse(JSON.parse(s));
};

export const getStoredVariables = (): Variables => {
  try {
    return getVariables(getVariablesString());
  } catch {
    return {};
  }
};

// Reads only editable user-stored variables (never falling back to a locked external JWT).
const getEditableStoredVariables = (): Variables => {
  if (typeof window === "undefined") {
    return {};
  }
  const stored = localStorage.getItem(localStorageVariablesKey);
  if (stored == null) {
    return {};
  }
  try {
    return getVariables(stored);
  } catch {
    return {};
  }
};

// Mirrors the server's TokenAuth choice of which credential it exchanges, so the
// variables lock is judged on that credential rather than on a stale stored JWT.
const claimsForExchange = (
  bodyToken: string,
  headerJwt: string | null,
): Record<string, unknown> | null => {
  if (bodyToken !== "" && isCompactJwt(bodyToken)) {
    return parseJwtSafe(bodyToken);
  }
  if (!headerJwt) {
    return null;
  }
  const headerUsed =
    bodyToken === "" ||
    (Boolean(getSystemConfig().ssoLoginUrl) &&
      bodyToken.startsWith(sessionTokenPrefix));
  return headerUsed ? parseJwtSafe(headerJwt) : null;
};

const isExchangingSessionToken = (bodyToken: string) =>
  bodyToken !== "" &&
  !isCompactJwt(bodyToken) &&
  !getSystemConfig().ssoLoginUrl;

export const refreshJwt = async (token: string, vars?: Variables) => {
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
  };
  const jwt = localStorage.getItem(localStorageJwtKey);
  const claims = parseJwtSafe(jwt);
  let headerJwt: string | null = null;
  if (getSystemConfig().loginRequired && jwt && claims) {
    if (typeof claims.exp === "number" && Date.now() / 1000 < claims.exp) {
      headers["Authorization"] = jwt.startsWith("Bearer ")
        ? jwt
        : `Bearer ${jwt}`;
      headerJwt = jwt;
    }
  }
  const locked = areClaimsVariablesLocked(claimsForExchange(token, headerJwt));
  return fetch(`${window.shaper.defaultBaseUrl}api/auth/token`, {
    method: "POST",
    headers,
    body: JSON.stringify({
      token: token === "" ? undefined : token,
      variables: locked ? undefined : vars,
    }),
  }).then(async (response) => {
    if (response.status !== 200) {
      return null;
    }
    const res = await response.json();
    if (!res.jwt) {
      return null;
    }
    localStorage.setItem(localStorageJwtKey, res.jwt);
    return res.jwt;
  });
};

export const getJwt = async (force = false) => {
  const jwt = localStorage.getItem(localStorageJwtKey);
  const claims = parseJwtSafe(jwt);
  if (jwt != null && !force && claims) {
    // Add 30s buffer to prevent race conditions where token expires
    // between client check and server validation
    if (typeof claims.exp === "number" && Date.now() / 1000 < claims.exp - 30) {
      return jwt;
    }
  }
  if (!getSystemConfig().loginRequired) {
    return (await refreshJwt("", getStoredVariables())) ?? "";
  }
  const token = localStorage.getItem(localStorageTokenKey) || "";
  const headerValid = Boolean(
    jwt &&
      claims &&
      typeof claims.exp === "number" &&
      Date.now() / 1000 < claims.exp,
  );
  if (token === "" && !headerValid) {
    localStorage.removeItem(localStorageJwtKey);
    throw goToLoginPage();
  }
  const vars = isExchangingSessionToken(token)
    ? getEditableStoredVariables()
    : getStoredVariables();
  const newJwt = await refreshJwt(token, vars);
  if (newJwt == null) {
    localStorage.removeItem(localStorageJwtKey);
    throw goToLoginPage();
  }
  return newJwt;
};

export const testLogin = async (options?: { skipConfigReload?: boolean }) => {
  if (!options?.skipConfigReload) {
    await reloadSystemConfig();
  }
  if (!getSystemConfig().loginRequired) {
    return true;
  }
  const jwt = localStorage.getItem(localStorageJwtKey);
  const token = localStorage.getItem(localStorageTokenKey) || "";
  if (!jwt && !token) {
    return false;
  }
  let usableJwt = jwt;
  if (usableJwt && !validHeaderValueRegex.test(usableJwt)) {
    localStorage.removeItem(localStorageJwtKey);
    usableJwt = null;
    if (!token) {
      return false;
    }
  }
  const locked = areClaimsVariablesLocked(claimsForExchange(token, usableJwt));
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
  };
  if (usableJwt) {
    headers["Authorization"] = usableJwt.startsWith("Bearer ")
      ? usableJwt
      : `Bearer ${usableJwt}`;
  }
  const exchange = (vars: Variables | undefined) =>
    fetch(`${window.shaper.defaultBaseUrl}api/auth/token`, {
      method: "POST",
      headers,
      body: JSON.stringify({
        token: token || undefined,
        variables: vars,
      }),
    });
  try {
    const vars = locked
      ? undefined
      : isExchangingSessionToken(token)
        ? getEditableStoredVariables()
        : getStoredVariables();
    let response = await exchange(vars);
    if (response.status === 403 && vars !== undefined) {
      const res = await response.json().catch(() => null);
      if (res?.error === ssoVariablesLockedError) {
        localStorage.removeItem(localStorageVariablesKey);
        response = await exchange(undefined);
      }
    }
    if (response.status === 200) {
      const res = await response.json();
      if (res.jwt) {
        localStorage.setItem(localStorageJwtKey, res.jwt);
      }
      return true;
    }
    if (
      response.status === 400 ||
      response.status === 401 ||
      response.status === 403
    ) {
      localStorage.removeItem(localStorageJwtKey);
      localStorage.removeItem(localStorageTokenKey);
    }
    return false;
  } catch {
    return false;
  }
};
