// SPDX-License-Identifier: MPL-2.0

import type { AnyRouter } from "@tanstack/react-router";
import { RouterProvider } from "@tanstack/react-router";
import { RouterLoadingIndicator } from "./components/RouterLoadingIndicator";
import { useQueryApi } from "./hooks/useQueryApi";
import { useAuth } from "./lib/auth";

export function App({ router }: { router: AnyRouter }) {
  const auth = useAuth();
  const queryApi = useQueryApi();
  return (
    <>
      <RouterLoadingIndicator router={router} />
      <RouterProvider router={router} context={{ auth, queryApi }} />
    </>
  );
}
