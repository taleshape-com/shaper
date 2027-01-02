// SPDX-License-Identifier: MPL-2.0

import { RiLoader3Fill } from "@remixicon/react";
import type { AnyRouter } from "@tanstack/react-router";
import { useRouterLoading } from "../hooks/useRouterLoading";
import { translate } from "../lib/translate";

export function RouterLoadingIndicator({ router }: { router?: AnyRouter }) {
  const showLoading = useRouterLoading(router);

  return (
    <>
      {showLoading && (
        <div
          aria-hidden="true"
          className="shaper-router-loading-bar fixed top-0 left-0 right-0 z-[120] pointer-events-none print:hidden"
        >
          <div className="h-1 w-full overflow-hidden bg-cbga dark:bg-dbga">
            <div className="h-full w-1/3 rounded-full bg-cprimary dark:bg-dprimary animate-loadingBar" />
          </div>
        </div>
      )}
      <div
        role="status"
        aria-live="polite"
        className="shaper-router-loading-indicator fixed bottom-6 left-0 right-0 z-[120] pointer-events-none flex justify-center print:hidden"
      >
        {showLoading && (
          <div className="flex items-center gap-2.5 px-4 py-2 rounded-full bg-cbgi dark:bg-dbgi text-ctexti dark:text-dtexti shadow-lg text-sm font-medium whitespace-nowrap">
            <RiLoader3Fill
              className="size-5 fill-ctexti dark:fill-dtexti animate-spin shrink-0"
              aria-hidden="true"
            />
            <span>{translate("Loading...")}</span>
          </div>
        )}
      </div>
    </>
  );
}
