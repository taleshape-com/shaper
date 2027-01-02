// SPDX-License-Identifier: MPL-2.0

import { fetchWithRetry } from "./fetchWithRetry";
import type { Result } from "./types";
import { getSearchParamString, type VarsParamSchema } from "./utils";

export async function fetchDashboard(
  id: string,
  vars: VarsParamSchema,
  baseUrl: string,
  getJwt: (force?: boolean) => Promise<string>,
  signal?: AbortSignal,
): Promise<Result> {
  const jwt = await getJwt();
  const searchParams = getSearchParamString(vars);
  const isTemporary = id.startsWith("shaper-tmp.");
  let res = await fetchWithRetry(
    `${baseUrl}api/dashboards/${id}?${searchParams}`,
    {
      headers: {
        "Content-Type": "application/json",
        Authorization: jwt,
      },
      signal,
    },
    isTemporary ? { maxRetries: 0 } : undefined,
  );
  if (res.status === 401) {
    const refreshedJwt = await getJwt(true);
    res = await fetchWithRetry(
      `${baseUrl}api/dashboards/${id}?${searchParams}`,
      {
        headers: {
          "Content-Type": "application/json",
          Authorization: refreshedJwt,
        },
        signal,
      },
      isTemporary ? { maxRetries: 0 } : undefined,
    );
  }
  const json = await res.json();
  if (res.status !== 200) {
    throw new Error(
      (
        json?.error ??
        json?.Error?.Msg ??
        json?.Error ??
        json?.message ??
        json
      ).toString(),
    );
  }
  return json;
}

export async function fetchDownloadWithJwtRetry(
  url: string,
  getJwt: (force?: boolean) => Promise<string>,
): Promise<Response> {
  const jwt = await getJwt();
  const response = await fetch(url, {
    headers: {
      Authorization: jwt,
    },
  });
  if (response.status === 401) {
    const refreshedJwt = await getJwt(true);
    return fetch(url, {
      headers: {
        Authorization: refreshedJwt,
      },
    });
  }
  return response;
}
