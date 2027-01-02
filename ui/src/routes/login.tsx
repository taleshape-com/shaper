// SPDX-License-Identifier: MPL-2.0

import { RiCheckLine, RiFileCopyLine } from "@remixicon/react";
import {
  createFileRoute,
  type ErrorComponentProps,
  redirect,
  useRouter,
} from "@tanstack/react-router";
import * as React from "react";
import { z } from "zod";
import { ErrorComponent } from "../components/ErrorComponent";
import { Button } from "../components/tremor/Button";
import { Input } from "../components/tremor/Input";
import {
  getFinalSSORedirectUrl,
  getSafeRedirectPath,
  testLogin,
  useAuth,
} from "../lib/auth";
import { getSystemConfig } from "../lib/system";
import { copyToClipboard } from "../lib/utils";

function buildSSOLoginUrl(
  ssoLoginUrl: string,
  redirectTarget?: string,
): string {
  const ssoUrl = new URL(ssoLoginUrl, window.location.href);
  ssoUrl.searchParams.set("redirect", getFinalSSORedirectUrl(redirectTarget));
  return ssoUrl.toString();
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
  loader: async ({ context, deps: { redirectUrl, logout } }) => {
    if (logout) {
      return;
    }
    if (await testLogin()) {
      context.auth.syncFromStorage();
      throw redirect({
        href: getSafeRedirectPath(redirectUrl),
      });
    }
    const config = getSystemConfig();
    if (config.ssoLoginUrl) {
      window.location.href = buildSSOLoginUrl(config.ssoLoginUrl, redirectUrl);
    }
  },
  component: LoginComponent,
  errorComponent: LoginErrorComponent as any,
});

function LoginErrorComponent({ error }: ErrorComponentProps) {
  return <ErrorComponent error={error} />;
}

function LoginComponent() {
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
    try {
      const ok = await auth.login(email, password);
      if (ok) {
        router.history.push(getSafeRedirectPath(search.redirect));
      } else {
        setError("Invalid email or password");
      }
    } finally {
      setIsLoggingIn(false);
    }
  };

  const config = getSystemConfig();

  if (config.ssoLoginUrl) {
    const handleSSOLogin = () => {
      window.location.href = buildSSOLoginUrl(
        config.ssoLoginUrl!,
        search.redirect,
      );
    };

    return (
      <div className="flex items-center justify-center min-h-screen bg-cbg dark:bg-dbg">
        <div className="px-8 py-10 w-96 rounded-xl border border-cb dark:border-db bg-cbgs dark:bg-dbgs shadow-xl space-y-6 text-center text-ctext dark:text-dtext">
          <title>Login</title>
          <meta name="description" content="Login with SSO to continue" />
          <div className="space-y-2">
            <h1 className="text-2xl font-bold font-display text-ctext dark:text-dtext">
              Logged Out
            </h1>
            <p className="text-sm text-ctext2 dark:text-dtext2">
              You have been successfully logged out of Shaper. Click below to
              sign in again.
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
        <title>Login</title>
        <meta name="description" content="Login to continue" />
        <form
          onSubmit={onSubmit}
          className="space-y-4 w-full"
          name="login"
          autoComplete="on"
        >
          <h1 className="text-2xl font-bold font-display text-center text-ctext dark:text-dtext">
            Welcome
          </h1>
          <div>
            <label htmlFor="email" className="sr-only">
              Email
            </label>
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
            <label htmlFor="password" className="sr-only">
              Password
            </label>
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
              type="button"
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
