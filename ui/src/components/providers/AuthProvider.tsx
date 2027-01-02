// SPDX-License-Identifier: MPL-2.0

import { isEqual } from "lodash";
import { useCallback, useEffect, useState } from "react";
import {
  AuthContext,
  areVariablesLocked,
  getJwt,
  getJwtVariables,
  getStoredVariables,
  getVariables,
  isCompactJwt,
  localStorageJwtKey,
  localStorageTokenKey,
  localStorageVariablesKey,
  parseJwtSafe,
  refreshJwt,
  sessionTokenPrefix,
  type Variables,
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
const getLoginVariables = () =>
  areVariablesLocked() ? {} : getStoredVariables();

const readInitialAuthState = () => {
  if (typeof window === "undefined") {
    return {
      variables: {} as Variables,
      variablesLocked: false,
      hash: "{}",
      userName: "",
      userId: "",
    };
  }
  const jwt = localStorage.getItem(localStorageJwtKey);
  const decoded = parseJwtSafe(jwt);
  const variables = getStoredVariables();
  return {
    variables,
    variablesLocked: areVariablesLocked(jwt),
    hash: JSON.stringify(variables),
    userName: typeof decoded?.userName === "string" ? decoded.userName : "",
    userId: typeof decoded?.userId === "string" ? decoded.userId : "",
  };
};

export function AuthProvider({ children }: { children: React.ReactNode }) {
  const [initial] = useState(readInitialAuthState);
  const [variables, setVariables] = useState<Variables>(initial.variables);
  const [variablesLocked, setVariablesLocked] = useState<boolean>(
    initial.variablesLocked,
  );
  const [hash, setHash] = useState<string>(initial.hash);
  const [userName, setUserName] = useState<string>(initial.userName);
  const [userId, setUserId] = useState<string>(initial.userId);

  const syncAuthStateFromJwt = useCallback(
    (jwt: string | null, persistUnlockedVars = false) => {
      const locked = areVariablesLocked(jwt);
      setVariablesLocked(locked);
      const decoded = parseJwtSafe(jwt);
      if (!decoded) {
        setUserName("");
        setUserId("");
        const fallbackVars = getStoredVariables();
        setVariables(fallbackVars);
        setHash(JSON.stringify(fallbackVars));
        return;
      }
      setUserName(typeof decoded.userName === "string" ? decoded.userName : "");
      setUserId(typeof decoded.userId === "string" ? decoded.userId : "");
      const jwtVars = getJwtVariables(jwt) ?? {};
      if (locked) {
        localStorage.removeItem(localStorageVariablesKey);
      } else if (persistUnlockedVars) {
        localStorage.setItem(localStorageVariablesKey, JSON.stringify(jwtVars));
      }
      setVariables(jwtVars);
      setHash(JSON.stringify(jwtVars));
    },
    [],
  );

  const syncFromStorage = useCallback(() => {
    if (typeof window === "undefined") {
      return;
    }
    syncAuthStateFromJwt(localStorage.getItem(localStorageJwtKey));
  }, [syncAuthStateFromJwt]);

  useEffect(() => {
    if (typeof window === "undefined") {
      return;
    }
    const handleStorage = (event: StorageEvent) => {
      if (
        event.key === null ||
        event.key === localStorageJwtKey ||
        event.key === localStorageVariablesKey
      ) {
        syncFromStorage();
      }
    };
    window.addEventListener("storage", handleStorage);
    return () => {
      window.removeEventListener("storage", handleStorage);
    };
  }, [syncFromStorage]);

  const updateJwtWithVars = useCallback(
    async (token: string, vars: Variables) => {
      const jwt = await refreshJwt(token, vars);
      if (!jwt) {
        return false;
      }
      if (token !== "") {
        if (
          token.startsWith(sessionTokenPrefix) &&
          !getSystemConfig().ssoLoginUrl
        ) {
          localStorage.setItem(localStorageTokenKey, token);
        } else if (isCompactJwt(token)) {
          localStorage.removeItem(localStorageTokenKey);
        }
      }
      syncAuthStateFromJwt(jwt, true);
      return true;
    },
    [syncAuthStateFromJwt],
  );

  const refreshUserName = useCallback(async () => {
    try {
      const jwt = await getJwt(true);
      syncAuthStateFromJwt(jwt);
    } catch (error) {
      console.error("Failed to refresh username:", error);
    }
  }, [syncAuthStateFromJwt]);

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

  const updateVariables = useCallback(
    async (text: string) => {
      const currentJwt = localStorage.getItem(localStorageJwtKey);
      if (areVariablesLocked(currentJwt)) {
        syncAuthStateFromJwt(currentJwt);
        return false;
      }
      try {
        const vars = getVariables(text);
        const currentJwtVars = getJwtVariables(currentJwt) ?? {};
        if (
          isEqual(vars, currentJwtVars) &&
          isEqual(vars, getStoredVariables())
        ) {
          if (localStorage.getItem(localStorageVariablesKey) != null) {
            localStorage.setItem(
              localStorageVariablesKey,
              JSON.stringify(vars),
            );
          }
          syncAuthStateFromJwt(currentJwt);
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
    },
    [syncAuthStateFromJwt, updateJwtWithVars],
  );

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
        syncFromStorage,
      }}
    >
      {children}
    </AuthContext.Provider>
  );
}
