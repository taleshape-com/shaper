// SPDX-License-Identifier: MPL-2.0

import { z } from "zod";
import * as React from "react";
import { goToLoginPage, parseJwt } from "./utils";
import {
  loadSystemConfig,
  getSystemConfig,
  reloadSystemConfig,
} from "./system";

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
}

const zVariables = z.record(
  z.string().min(1),
  z.union([z.string(), z.array(z.string())]),
);
export type Variables = z.infer<typeof zVariables>;

export const localStorageTokenKey = "shaper-session-token";
export const localStorageJwtKey = "shaper-jwt";
export const localStorageVariablesKey = "shaper-variables";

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
export function extractAndClearTokenFromUrl (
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

  const isDirectJwt =
    rawHash.startsWith("ey") && rawHash.split(".").length === 3;
  const hashParams = new URLSearchParams(rawHash);

  const tokenFromHash = isDirectJwt ? rawHash : hashParams.get("token");
  const tokenFromSearch = urlParams.get("token");

  // Prefer hash token (secure) over search query param (legacy)
  const token = tokenFromHash || tokenFromSearch || null;

  let newHash = hash;
  if (tokenFromHash) {
    if (isDirectJwt) {
      newHash = "";
    } else {
      hashParams.delete("token");
      const remainingHash = hashParams.toString();
      newHash = remainingHash
        ? (startsWithQuestion ? "#?" + remainingHash : "#" + remainingHash)
        : "";
    }
  }

  if (tokenFromSearch) {
    urlParams.delete("token");
  }

  const newSearch = urlParams.toString();
  const cleanSearch = newSearch ? "?" + newSearch : "";
  const cleanUrl = pathname + cleanSearch + newHash;

  return { token, cleanUrl };
}

export const AuthContext = React.createContext<IAuthContext | null>(null);

export function useAuth () {
  const context = React.useContext(AuthContext);
  if (!context) {
    throw new Error("useAuth must be used within an AuthProvider");
  }
  return context;
}

export async function logout () {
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

export const parseJwtSafe = (jwt: string | null | undefined): Record<string, unknown> | null => {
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

const parseVariablesFromClaims = (claims: Record<string, unknown> | null): Variables | null => {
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

const areClaimsVariablesLocked = (claims: Record<string, unknown> | null): boolean => {
  if (!claims) {
    return false;
  }
  let config;
  try {
    config = getSystemConfig();
  } catch {
    return false;
  }
  const hasUserId = typeof claims.userId === "string" && claims.userId.length > 0;
  if (!hasUserId) {
    return false;
  }
  const hasSessionId = Object.prototype.hasOwnProperty.call(claims, "sessionId");
  const isExternalUser = Boolean(config.ssoLoginUrl) || (Boolean(config.jwtSecretStatic) && !hasSessionId);
  if (!isExternalUser) {
    return false;
  }
  if (claims[ssoVariablesEditableClaim] === true) {
    return false;
  }
  return (
    claims.variables !== null &&
    typeof claims.variables === "object" &&
    !Array.isArray(claims.variables)
  );
};

export const getJwtVariables = (jwt: string | null): Variables | null => {
  return parseVariablesFromClaims(parseJwtSafe(jwt));
};

export const areVariablesLocked = (jwt?: string | null): boolean => {
  if (typeof window === "undefined") {
    return false;
  }
  const token = jwt !== undefined ? jwt : localStorage.getItem(localStorageJwtKey);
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

const sessionTokenPrefix = "shapersession.";
const ssoVariablesLockedError = "Variables set by SSO cannot be modified";

const isCompactJwt = (token: string) =>
  token.startsWith("ey") && token.split(".").length === 3;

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
    (Boolean(getSystemConfig().ssoLoginUrl) && bodyToken.startsWith(sessionTokenPrefix));
  return headerUsed ? parseJwtSafe(headerJwt) : null;
};

export const refreshJwt = async (token: string, vars?: Variables) => {
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
  };
  const jwt = localStorage.getItem(localStorageJwtKey);
  const claims = parseJwtSafe(jwt);
  let headerJwt: string | null = null;
  if (getSystemConfig().loginRequired && jwt && claims) {
    if (typeof claims.exp === "number" && Date.now() / 1000 < claims.exp) {
      headers["Authorization"] = jwt.startsWith("Bearer ") ? jwt : `Bearer ${jwt}`;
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
  // refreshJwt omits variables when the exchanged JWT is locked; otherwise these are
  // either the user's editable variables or, when no JWT is sent, the locked JWT's own.
  const vars = getStoredVariables();
  if (!getSystemConfig().loginRequired) {
    return (await refreshJwt("", vars)) ?? "";
  }
  const token = localStorage.getItem(localStorageTokenKey);
  const newJwt = await refreshJwt(token || "", vars);
  if (newJwt == null) {
    localStorage.removeItem(localStorageJwtKey);
    throw goToLoginPage();
  }
  return newJwt;
};

export const testLogin = async () => {
  await reloadSystemConfig();
  if (!getSystemConfig().loginRequired) {
    return true;
  }
  const jwt = localStorage.getItem(localStorageJwtKey);
  const token = localStorage.getItem(localStorageTokenKey);
  if (!jwt && !token) {
    return false;
  }
  const locked = areClaimsVariablesLocked(claimsForExchange(token || "", jwt));
  const headers: Record<string, string> = { "Content-Type": "application/json" };
  if (jwt) {
    headers["Authorization"] = jwt.startsWith("Bearer ") ? jwt : `Bearer ${jwt}`;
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
    const vars = locked ? undefined : getStoredVariables();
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
    if (response.status === 400 || response.status === 401 || response.status === 403) {
      localStorage.removeItem(localStorageJwtKey);
      localStorage.removeItem(localStorageTokenKey);
    }
    return false;
  } catch {
    return false;
  }
};
