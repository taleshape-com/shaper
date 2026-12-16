// SPDX-License-Identifier: MPL-2.0

import * as React from "react";
import {
  createFileRoute,
  useRouter,
  redirect,
} from "@tanstack/react-router";
import { ErrorComponent } from "../components/ErrorComponent";
import { z } from "zod";
import { ErrorComponentProps } from "@tanstack/react-router";
import { Input } from "../components/tremor/Input";
import { Helmet } from "react-helmet";
import { RiCheckLine, RiFileCopyLine } from "@remixicon/react";
import { useAuth, testLogin } from "../lib/auth";
import { getSystemConfig } from "../lib/system";
import { Button } from "../components/tremor/Button";
import { copyToClipboard } from "../lib/utils";

function getFinalSSORedirectUrl (redirectTarget?: string): string {
  const origin = window.location.origin;
  const baseUrl = window.shaper.defaultBaseUrl || "/";

  let basePath = baseUrl;
  if (baseUrl.startsWith("http://") || baseUrl.startsWith("https://")) {
    basePath = new URL(baseUrl).pathname;
  }

  if (!basePath.startsWith("/")) {
    basePath = "/" + basePath;
  }

  const cleanBase = basePath === "/" ? "" : (basePath.endsWith("/") ? basePath.slice(0, -1) : basePath);
  const fallbackUrl = new URL(`${cleanBase}/`, origin).toString();

  if (redirectTarget && (redirectTarget.startsWith("http://") || redirectTarget.startsWith("https://"))) {
    try {
      const parsed = new URL(redirectTarget);
      if (parsed.origin === origin) {
        return parsed.toString();
      }
    } catch {
      // Fall back to default app URL on invalid redirect URL
    }
    return fallbackUrl;
  }

  const pathAndQuery = redirectTarget || "/";

  if (cleanBase !== "") {
    if (
      pathAndQuery === cleanBase ||
      pathAndQuery.startsWith(cleanBase + "/") ||
      pathAndQuery.startsWith(cleanBase + "?") ||
      pathAndQuery.startsWith(cleanBase + "#")
    ) {
      try {
        const resolved = new URL(pathAndQuery, origin);
        return resolved.origin === origin ? resolved.toString() : fallbackUrl;
      } catch {
        return fallbackUrl;
      }
    }
  }

  const cleanTarget = pathAndQuery.startsWith("/") ? pathAndQuery : "/" + pathAndQuery;
  const fullPath = `${cleanBase}${cleanTarget}`;
  try {
    const resolved = new URL(fullPath, origin);
    return resolved.origin === origin ? resolved.toString() : fallbackUrl;
  } catch {
    return fallbackUrl;
  }
}

export const Route = createFileRoute("/login")({
  validateSearch: z.object({
    redirect: z.string().optional(),
    logout: z.boolean().or(z.string()).optional(),
  }),
  loaderDeps: ({ search: { redirect, logout } }) => ({
    redirectUrl: redirect,
    logout: !!logout,
  }),
  loader: async ({
    deps: { redirectUrl, logout },
  }) => {
    if (logout) {
      return;
    }
    if (await testLogin()) {
      throw redirect({
        to: redirectUrl || "/",
      });
    }
    const config = getSystemConfig();
    if (config.ssoLoginUrl) {
      const ssoUrl = new URL(config.ssoLoginUrl, window.location.href);
      const finalRedirect = getFinalSSORedirectUrl(redirectUrl);
      ssoUrl.searchParams.set("redirect", finalRedirect);
      window.location.href = ssoUrl.toString();
    }
  },
  component: LoginComponent,
  errorComponent: LoginErrorComponent as any,
});

function LoginErrorComponent ({ error }: ErrorComponentProps) {
  return <ErrorComponent error={error} />;
}

function LoginComponent () {
  const auth = useAuth();
  const router = useRouter();
  const search = Route.useSearch();
  const [email, setEmail] = React.useState("");
  const [password, setPassword] = React.useState("");
  const [err, setError] = React.useState("");
  const [isLoggingIn, setIsLoggingIn] = React.useState(false);

  const [copied, setCopied] = React.useState(false);

  const handleCopy = async () => {
    const success = await copyToClipboard(err);
    if (success) {
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    }
  };

  const onSubmit = async (e: React.FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    setIsLoggingIn(true);
    setError("");
    const ok = await auth.login(email, password);
    if (ok) {
      router.history.push(search.redirect || window.shaper.defaultBaseUrl);
    } else {
      setError("Invalid email or password");
    }
    setIsLoggingIn(false);
  };

  const config = getSystemConfig();

  if (config.ssoLoginUrl) {
    const handleSSOLogin = () => {
      const ssoUrl = new URL(config.ssoLoginUrl!, window.location.href);
      const finalRedirect = getFinalSSORedirectUrl(search.redirect);
      ssoUrl.searchParams.set("redirect", finalRedirect);
      window.location.href = ssoUrl.toString();
    };

    return (
      <div className="flex items-center justify-center min-h-screen bg-cbg dark:bg-dbg">
        <div className="px-8 py-10 w-96 rounded-xl border border-cb dark:border-db bg-cbgs dark:bg-dbgs shadow-xl space-y-6 text-center text-ctext dark:text-dtext">
          <Helmet>
            <title>Login</title>
            <meta name="description" content="Login with SSO to continue" />
          </Helmet>
          <div className="space-y-2">
            <h1 className="text-2xl font-bold font-display text-ctext dark:text-dtext">Logged Out</h1>
            <p className="text-sm text-ctext2 dark:text-dtext2">
              You have been successfully logged out of Shaper. Click below to sign in again.
            </p>
          </div>
          <Button
            onClick={handleSSOLogin}
            variant="primary"
            className="w-full py-2.5 font-semibold"
          >
            Login with SSO
          </Button>
        </div>
      </div>
    );
  }

  return (
    <div className="flex items-center justify-center min-h-screen bg-cbg dark:bg-dbg">
      <div className="px-8 py-10 w-96 rounded-xl border border-cb dark:border-db bg-cbgs dark:bg-dbgs shadow-xl text-ctext dark:text-dtext">
        <Helmet>
          <title>Login</title>
          <meta name="description" content="Login to continue" />
        </Helmet>
        <form
          onSubmit={onSubmit}
          className="space-y-4 w-full"
          name="login"
          autoComplete="on"
        >
          <h1 className="text-2xl font-bold font-display text-center text-ctext dark:text-dtext">Welcome</h1>
          <div>
            <label htmlFor="email" className="sr-only">Email</label>
            <Input
              value={email}
              onChange={(e) => setEmail(e.target.value)}
              placeholder="Email"
              type="email"
              autoFocus
              name="email"
              id="email"
              autoComplete="username"
              required
              disabled={isLoggingIn}
            />
          </div>
          <div>
            <label htmlFor="password" className="sr-only">Password</label>
            <Input
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              placeholder="Password"
              type="password"
              name="password"
              id="password"
              autoComplete="current-password"
              required
              disabled={isLoggingIn}
            />
          </div>
          <Button
            type="submit"
            variant="primary"
            disabled={!email || !password || isLoggingIn}
            className="w-full py-2.5 font-semibold"
          >
            {isLoggingIn ? "Logging in..." : "Login"}
          </Button>
        </form>
        {err && (
          <div className="mt-4 text-cerr dark:text-derr text-sm flex items-center justify-between">
            <span>{err}</span>
            <button
              onClick={handleCopy}
              className="ml-2 text-cerr/80 dark:text-derr/80 hover:text-cerr dark:hover:text-derr transition-colors"
              title="Copy error message"
            >
              {copied ? (
                <RiCheckLine className="size-4" />
              ) : (
                <RiFileCopyLine className="size-4" />
              )}
            </button>
          </div>
        )}
      </div>
    </div>
  );
}
