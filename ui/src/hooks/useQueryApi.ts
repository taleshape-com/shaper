// SPDX-License-Identifier: MPL-2.0

import { useCallback } from "react";
import { getJwt, localStorageJwtKey } from "../lib/auth";
import { fetchWithRetry } from "../lib/fetchWithRetry";
import { goToLoginPage } from "../lib/utils";

export type QueryApiFunc = (
  url: string,
  options?: {
    method?: "GET" | "POST" | "DELETE";
    body?: any;
    signal?: AbortSignal;
  },
) => Promise<any>;

// Use to call API with JWT authentication and redirect to login page on 401
export const useQueryApi = (): QueryApiFunc => {
  return useCallback<QueryApiFunc>(async (url, options = {}) => {
    const jwt = await getJwt();
    const response = await fetchWithRetry(
      `${window.shaper.defaultBaseUrl}api/${url}`,
      {
        headers: {
          "Content-Type": "application/json",
          Authorization: jwt,
        },
        method: options.method ?? "GET",
        body: options.body ? JSON.stringify(options.body) : undefined,
        signal: options.signal,
      },
    );
    if (response.status === 401) {
      localStorage.removeItem(localStorageJwtKey);
      throw goToLoginPage();
    }
    if (response.status !== 200 && response.status !== 201) {
      return response.json().then((data: { error: string }) => {
        throw new Error(data.error);
      });
    }
    return response.json();
  }, []);
};
