// SPDX-License-Identifier: MPL-2.0

import { createFileRoute, redirect } from "@tanstack/react-router";
import { useState } from "react";
import { z } from "zod";
import { MenuTrigger } from "../components/MenuTrigger";
import { MenuProvider } from "../components/providers/MenuProvider";
import { Button } from "../components/tremor/Button";
import { Card } from "../components/tremor/Card";
import {
  localStorageJwtKey,
  localStorageTokenKey,
  testLogin,
} from "../lib/auth";
import { getSystemConfig } from "../lib/system";

export const Route = createFileRoute("/dev-login")({
  validateSearch: z.object({
    port: z.coerce.number().int().positive().optional(),
    state: z.string().min(1).optional(),
    status: z.enum(["success"]).optional(),
  }),
  loaderDeps: ({ search: { port, state } }) => ({ port, state }),
  loader: async ({ context, deps: { port, state } }) => {
    if (!(await testLogin())) {
      const params = new URLSearchParams();
      if (port != null) params.set("port", String(port));
      if (state) params.set("state", state);
      const qs = params.toString();
      const redirectTarget = qs ? `/dev-login?${qs}` : "/dev-login";
      throw redirect({
        to: "/login",
        search: {
          redirect: redirectTarget,
        },
      });
    }
    context.auth.syncFromStorage();
  },
  component: DevLoginPage,
});

type Status = "idle" | "sending" | "success" | "error";

function DevLoginPage() {
  const { port, state, status: initialStatus } = Route.useSearch();
  const { editEnabled, tasksEnabled, customSqlEnabled } = getSystemConfig();
  const [allowDeploy, setAllowDeploy] = useState<boolean>(false);
  const [status, setStatus] = useState<Status>(
    initialStatus === "success" ? "success" : "idle",
  );
  const [message, setMessage] = useState(
    initialStatus === "success"
      ? "Authentication confirmed. You can close this window."
      : "",
  );

  const sendToken = async () => {
    if (!port || !state) {
      setStatus("error");
      setMessage("Missing CLI login parameters. Restart the CLI to try again.");
      return;
    }

    const currentJwt = window.localStorage.getItem(localStorageJwtKey);
    const sessionToken = window.localStorage.getItem(localStorageTokenKey);

    setStatus("sending");
    setMessage("Generating secure CLI token...");
    try {
      const headers: Record<string, string> = {
        "Content-Type": "application/json",
      };
      if (currentJwt) {
        headers["Authorization"] = currentJwt.startsWith("Bearer ")
          ? currentJwt
          : `Bearer ${currentJwt}`;
      }

      const permissions = [
        "schema:read",
        "deploy:validate",
        ...(customSqlEnabled ? ["dashboard:preview"] : []),
        ...(editEnabled && allowDeploy ? ["deploy"] : []),
      ];

      const tokenResp = await fetch(
        `${window.shaper.defaultBaseUrl}api/auth/token`,
        {
          method: "POST",
          headers,
          body: JSON.stringify({
            token: sessionToken || undefined,
            longLived: true,
            permissions,
          }),
        },
      );

      if (!tokenResp.ok) {
        const text = await tokenResp.text();
        throw new Error(
          `Failed to generate CLI token: ${text || tokenResp.statusText}`,
        );
      }

      const { jwt: cliJwt } = await tokenResp.json();
      if (!cliJwt) {
        throw new Error(
          "Failed to generate CLI token: response was missing the jwt field.",
        );
      }

      let response: Response | null = null;
      try {
        response = await fetch(`http://localhost:${port}/token`, {
          method: "POST",
          headers: {
            "Content-Type": "application/json",
          },
          body: JSON.stringify({ token: cliJwt, state }),
        });
      } catch {
        // Fall back to top-level redirect when strict CSP connect-src policies block fetch() to localhost
        window.location.href = `http://localhost:${port}/token?token=${encodeURIComponent(cliJwt)}&state=${encodeURIComponent(state)}`;
        return;
      }

      if (!response.ok) {
        const text = await response.text();
        throw new Error(text || response.statusText);
      }

      setStatus("success");
      setMessage("Authentication confirmed. You can close this window.");
    } catch (err) {
      setStatus("error");
      setMessage(
        err instanceof Error
          ? err.message
          : "Failed to send authentication token.",
      );
    }
  };

  return (
    <MenuProvider>
      <title>Shaper Dev Login</title>
      <meta
        name="description"
        content="Authorize the shaper dev CLI to access your session."
      />
      <div className="px-4 pb-4 min-h-dvh flex flex-col">
        <div className="flex">
          <MenuTrigger className="pr-1.5 py-3 -ml-1.5" />
          <h1 className="text-2xl font-semibold font-display grow pb-2 pt-2.5">
            Login
          </h1>
        </div>

        <div className="bg-cbgs dark:bg-dbgs rounded-md shadow-sm grow flex items-center justify-center">
          <Card className="max-w-lg w-full m-6 p-6 space-y-4">
            <div className="space-y-6">
              <p className="text-xl font-semibold">
                {customSqlEnabled
                  ? "Authorize Shaper Dev Mode"
                  : "Authorize Shaper CLI"}
              </p>
              <p className="text-ctext2 dark:text-dtext2">
                Confirm to grant the Shaper CLI a scoped token for your account.
              </p>
              {status !== "success" && (
                <div className="rounded-md border border-cb dark:border-db p-4 text-sm space-y-3">
                  <p className="font-semibold">Token permissions</p>
                  <ul className="list-disc list-inside text-ctext2 dark:text-dtext2 space-y-1">
                    <li>
                      Read database schema (
                      <span className="font-mono text-xs">schema:read</span>)
                    </li>
                    {customSqlEnabled ? (
                      <>
                        <li>
                          Validate &amp; pull dashboards; validation runs your
                          SQL with errors redacted (
                          <span className="font-mono text-xs">
                            deploy:validate
                          </span>
                          )
                        </li>
                        <li>
                          Create temporary previews (
                          <span className="font-mono text-xs">
                            dashboard:preview
                          </span>
                          )
                        </li>
                      </>
                    ) : (
                      <li>
                        Pull dashboards (
                        <span className="font-mono text-xs">
                          deploy:validate
                        </span>
                        )
                      </li>
                    )}
                  </ul>
                  {editEnabled && (
                    <label className="flex items-center gap-2 pt-2 border-t border-cb dark:border-db cursor-pointer">
                      <input
                        type="checkbox"
                        checked={allowDeploy}
                        onChange={(e) => setAllowDeploy(e.target.checked)}
                        disabled={status === "sending"}
                        className="rounded-sm border-cb dark:border-db text-blue-600 focus:ring-blue-500"
                      />
                      <span className="grow">Allow deploying changes</span>
                      <span className="font-mono text-xs text-ctext2 dark:text-dtext2">
                        deploy
                      </span>
                    </label>
                  )}
                  <p className="text-xs text-ctext2 dark:text-dtext2">
                    {editEnabled && allowDeploy
                      ? tasksEnabled
                        ? "With deploy enabled, this token can create, update, and delete dashboards and scheduled tasks (which can execute SQL queries). It cannot directly read query results or manage users and API keys."
                        : "With deploy enabled, this token can create, update, and delete dashboards. It cannot directly read query results or manage users and API keys."
                      : "This token cannot directly read query results or manage users and API keys."}
                  </p>
                </div>
              )}
              {status !== "success" &&
                (port && state ? (
                  <div className="rounded-md border border-cborder dark:border-dborder bg-cbg-secondary dark:bg-dbg-secondary p-4 text-sm">
                    <p className="font-semibold">
                      CLI port:{" "}
                      <span className="font-mono text-base">{port}</span>
                    </p>
                    <p className="text-ctext2 dark:text-dtext2">
                      Make sure the number here matches the port shown in your
                      terminal before you send the token.
                    </p>
                  </div>
                ) : (
                  <div className="rounded-md border border-cborder dark:border-dborder bg-cbg-secondary dark:bg-dbg-secondary p-4 text-sm text-cerr dark:text-derr">
                    Unable to detect CLI login parameters. Restart the CLI to
                    try again.
                  </div>
                ))}
              {status !== "success" && (
                <Button
                  onClick={sendToken}
                  disabled={status === "sending" || !port || !state}
                  className="w-full font-semibold p-2"
                >
                  {status === "sending" ? "Confirming..." : "Confirm"}
                </Button>
              )}
              {message && (
                <p
                  className={
                    status === "error"
                      ? "text-sm text-cerr dark:text-derr"
                      : "text-sm text-green-600 dark:text-green-400 pb-5"
                  }
                >
                  {message}
                </p>
              )}
            </div>
          </Card>
        </div>
      </div>
    </MenuProvider>
  );
}
