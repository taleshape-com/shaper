// SPDX-License-Identifier: MPL-2.0

import { isEqual } from "lodash";
import { useCallback, useState } from "react";
import {
  localStorageTokenKey,
  localStorageVariablesKey,
  localStorageJwtKey,
  AuthContext,
  Variables,
  areVariablesLocked,
  getJwtVariables,
  getStoredVariables,
  getVariables,
  parseJwtSafe,
  refreshJwt,
  getJwt,
} from "../../lib/auth";
import { getSystemConfig } from "../../lib/system";

const getSessionToken = async (email: string, password: string) => {
  const response = await fetch(`${window.shaper.defaultBaseUrl}api/login`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
    },
    body: JSON.stringify({ email, password }),
  });
  if (response.status !== 200) return null;
  const data = await response.json();
  return data.token;
};

// A locked JWT's variables belong to its identity and must not carry over to a new login.
const getLoginVariables = () => (areVariablesLocked() ? {} : getStoredVariables());

export function AuthProvider ({ children }: { children: React.ReactNode }) {
  const [variables, setVariables] = useState<Variables>(() => getStoredVariables());
  const [variablesLocked, setVariablesLocked] = useState<boolean>(() =>
    areVariablesLocked(),
  );
  const [hash, setHash] = useState<string>(() => JSON.stringify(getStoredVariables()));
  const [userName, setUserName] = useState<string>(() => {
    if (typeof window !== "undefined") {
      const decoded = parseJwtSafe(localStorage.getItem(localStorageJwtKey));
      return typeof decoded?.userName === "string" ? decoded.userName : "";
    }
    return "";
  });
  const [userId, setUserId] = useState<string>(() => {
    if (typeof window !== "undefined") {
      const decoded = parseJwtSafe(localStorage.getItem(localStorageJwtKey));
      return typeof decoded?.userId === "string" ? decoded.userId : "";
    }
    return "";
  });

  const updateUserInfoFromJwt = useCallback((jwt: string | null) => {
    const locked = areVariablesLocked(jwt);
    setVariablesLocked(locked);
    const decoded = parseJwtSafe(jwt);
    if (!decoded) {
      setUserName("");
      setUserId("");
      return;
    }
    setUserName(typeof decoded.userName === "string" ? decoded.userName : "");
    setUserId(typeof decoded.userId === "string" ? decoded.userId : "");
    if (locked) {
      localStorage.removeItem(localStorageVariablesKey);
      const jwtVars = getJwtVariables(jwt) ?? {};
      setVariables(jwtVars);
      setHash(JSON.stringify(jwtVars));
    }
  }, []);

  const updateJwtWithVars = useCallback(async (token: string, vars: Variables) => {
    const jwt = await refreshJwt(token, vars);
    if (!jwt) {
      return false;
    }
    if (token !== "") {
      localStorage.setItem(localStorageTokenKey, token);
    }
    if (!areVariablesLocked(jwt)) {
      const applied = getJwtVariables(jwt) ?? {};
      localStorage.setItem(localStorageVariablesKey, JSON.stringify(applied));
      setHash(JSON.stringify(applied));
      setVariables(applied);
    }
    updateUserInfoFromJwt(jwt);
    return true;
  }, [updateUserInfoFromJwt]);

  const refreshUserName = useCallback(async () => {
    try {
      const jwt = await getJwt(true);
      updateUserInfoFromJwt(jwt);
    } catch (error) {
      console.error("Failed to refresh username:", error);
    }
  }, [updateUserInfoFromJwt]);

  const login = useCallback(
    async (email: string, password: string, vars?: Variables) => {
      const sessionToken = await getSessionToken(email, password);
      if (!sessionToken) return false;
      const v = vars ?? getLoginVariables();
      return updateJwtWithVars(sessionToken, v);
    },
    [updateJwtWithVars],
  );

  const loginWithToken = useCallback(
    async (token: string, vars?: Variables) => {
      const v = vars ?? getLoginVariables();
      return updateJwtWithVars(token, v);
    },
    [updateJwtWithVars],
  );

  const updateVariables = useCallback(async (text: string) => {
    if (areVariablesLocked()) {
      setVariablesLocked(true);
      return false;
    }
    try {
      const vars = getVariables(text);
      const hasRawStored = localStorage.getItem(localStorageVariablesKey) != null;
      if (isEqual(vars, getStoredVariables())) {
        if (hasRawStored) {
          localStorage.setItem(localStorageVariablesKey, JSON.stringify(vars));
        }
        return true;
      }
      const token = getSystemConfig().loginRequired
        ? localStorage.getItem(localStorageTokenKey)
        : "";
      return await updateJwtWithVars(token ?? "", vars);
    } catch (error) {
      console.error(error);
      return false;
    }
  }, [updateJwtWithVars]);

  return (
    <AuthContext.Provider
      value={{
        login,
        loginWithToken,
        hash,
        variables,
        variablesLocked,
        updateVariables,
        userName,
        userId,
        refreshUserName,
      }}
    >
      {children}
    </AuthContext.Provider>
  );
}
