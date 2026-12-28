// SPDX-License-Identifier: MPL-2.0

import { useEffect, useState } from "react";
import { useRouterState } from "@tanstack/react-router";
import type { AnyRouter } from "@tanstack/react-router";

export const ROUTER_LOADING_DELAY_MS = 150;

export interface RouterNavigationState {
  status: string;
  location?: { href: string };
  resolvedLocation?: { href: string };
}

export function isRouterNavigating (state: RouterNavigationState): boolean {
  if (state.status !== "pending") {
    return false;
  }
  return state.location?.href !== state.resolvedLocation?.href;
}

export function useDelayedLoading (
  isLoading: boolean,
  delayMs: number = ROUTER_LOADING_DELAY_MS,
): boolean {
  const [visible, setVisible] = useState(false);

  if (!isLoading && visible) {
    setVisible(false);
  }

  useEffect(() => {
    if (!isLoading) {
      return;
    }
    const timer = setTimeout(() => {
      setVisible(true);
    }, delayMs);
    return () => clearTimeout(timer);
  }, [isLoading, delayMs]);

  return isLoading && visible;
}

export function useRouterLoading (
  router?: AnyRouter,
  delayMs: number = ROUTER_LOADING_DELAY_MS,
): boolean {
  const isNavigating = useRouterState({
    router,
    select: isRouterNavigating,
  });
  return useDelayedLoading(isNavigating, delayMs);
}
