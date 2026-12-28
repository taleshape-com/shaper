// SPDX-License-Identifier: MPL-2.0

import { RouterProvider } from "@tanstack/react-router";
import type { AnyRouter } from "@tanstack/react-router";
import { useAuth } from "./lib/auth";
import { useQueryApi } from "./hooks/useQueryApi";
import { RouterLoadingIndicator } from "./components/RouterLoadingIndicator";

export function App ({ router }: { router: AnyRouter }) {
  const auth = useAuth();
  const queryApi = useQueryApi();
  return (
    <>
      <RouterLoadingIndicator router={router} />
      <RouterProvider router={router} context={{ auth, queryApi }} />
    </>
  );
}
