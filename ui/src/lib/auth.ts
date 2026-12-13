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

export const getJwtVariables = (jwt: string | null): Variables | null => {
  if (!jwt) {
    return null;
  }
  try {
    const claims = parseJwt(jwt);
    if (
      claims &&
      claims.variables &&
      typeof claims.variables === "object" &&
      !Array.isArray(claims.variables)
    ) {
      return zVariables.parse(claims.variables);
    }
  } catch {
    // Ignore invalid JWT format or variables claim
  }
  return null;
};

export const areVariablesLocked = (jwt?: string | null): boolean => {
  if (typeof window === "undefined") {
    return false;
  }
  try {
    if (!getSystemConfig().ssoLoginUrl) {
      return false;
    }
  } catch {
    return false;
  }
  const token = jwt !== undefined ? jwt : localStorage.getItem(localStorageJwtKey);
  if (!token) {
    return false;
  }
  try {
    const claims = parseJwt(token);
    if (
      claims &&
      claims.variablesEditable !== true &&
      claims.variables &&
      typeof claims.variables === "object" &&
      !Array.isArray(claims.variables) &&
      Object.keys(claims.variables).length > 0
    ) {
      return true;
    }
  } catch {
    // Ignore invalid JWT format
  }
  return false;
};

export const getVariablesString = () => {
  if (typeof window === "undefined") {
    return "{}";
  }
  const jwt = localStorage.getItem(localStorageJwtKey);
  if (areVariablesLocked(jwt)) {
    const jwtVars = getJwtVariables(jwt);
    return JSON.stringify(jwtVars ?? {});
  }
  const stored = localStorage.getItem(localStorageVariablesKey);
  if (stored != null) {
    return stored;
  }
  const jwtVars = getJwtVariables(jwt);
  if (jwtVars) {
    return JSON.stringify(jwtVars);
  }
  return "{}";
};
export const getVariables = (s: string): Variables => {
  return zVariables.parse(JSON.parse(s));
};

export const refreshJwt = async (token: string, vars?: Variables) => {
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
  };
  const locked = areVariablesLocked();
  if (getSystemConfig().loginRequired) {
    const jwt = localStorage.getItem(localStorageJwtKey);
    if (jwt) {
      try {
        const claims = parseJwt(jwt);
        if (claims && claims.exp && Date.now() / 1000 < claims.exp) {
          headers["Authorization"] = jwt.startsWith("Bearer ") ? jwt : `Bearer ${jwt}`;
        }
      } catch {
        // Ignore invalid JWT format
      }
    }
  }
  return fetch(`${window.shaper.defaultBaseUrl}api/auth/token`, {
    method: "POST",
    headers,
    body: JSON.stringify({
      token: token === "" ? undefined : token,
      variables: locked ? undefined : (vars ?? {}),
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
  if (jwt != null && !force) {
    const claims = parseJwt(jwt);
    // Add 30s buffer to prevent race conditions where token expires
    // between client check and server validation
    if (claims && claims.exp && Date.now() / 1000 < claims.exp - 30) {
      return jwt;
    }
  }
  if (!getSystemConfig().loginRequired) {
    const vars = getVariables(getVariablesString());
    return (await refreshJwt("", vars)) ?? "";
  }
  const token = localStorage.getItem(localStorageTokenKey);
  const vars = getVariables(getVariablesString());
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
  const locked = areVariablesLocked(jwt);
  let vars: Variables | undefined;
  if (!locked) {
    try {
      vars = getVariables(getVariablesString());
    } catch {
      vars = {};
    }
  }
  const headers: Record<string, string> = { "Content-Type": "application/json" };
  if (jwt) {
    headers["Authorization"] = jwt.startsWith("Bearer ") ? jwt : `Bearer ${jwt}`;
  }
  try {
    const response = await fetch(`${window.shaper.defaultBaseUrl}api/auth/token`, {
      method: "POST",
      headers,
      body: JSON.stringify({
        token: token || undefined,
        variables: vars,
      }),
    });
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
