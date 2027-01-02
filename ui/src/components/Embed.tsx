// SPDX-License-Identifier: MPL-2.0

import { RiEyeLine, RiEyeOffLine } from "@remixicon/react";
import { useCallback, useEffect, useRef, useState } from "react";
import { translate } from "../lib/translate";
import { cx, focusRing, parseJwt, type VarsParamSchema } from "../lib/utils";
import { Dashboard } from "./dashboard";
import { DarkModeProvider } from "./providers/DarkModeProvider";
import { Button } from "./tremor/Button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "./tremor/Dialog";

export type EmbedProps = {
  baseUrl?: string;
  dashboardId: string;
  getJwt?: () => Promise<string>;
  vars?: VarsParamSchema;
  onVarsChanged?: (newVars: VarsParamSchema) => void;
  onTitleChanged?: (title: string) => void;
};

const getPublicJwt = async (
  baseUrl: string,
  dashboardId: string,
  password?: string,
): Promise<string | null> => {
  return fetch(`${baseUrl}api/auth/public`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
    },
    body: JSON.stringify({
      dashboardId,
      ...(password && { password }),
    }),
  }).then(async (response) => {
    if (response.status !== 200) {
      return null;
    }
    const res = await response.json();
    return res.jwt;
  });
};

const getVisibility = async (
  baseUrl: string,
  dashboardId: string,
): Promise<string> => {
  return fetch(`${baseUrl}api/public/${dashboardId}/status`, {
    method: "GET",
    headers: {
      "Content-Type": "application/json",
    },
  }).then(async (response) => {
    if (response.status !== 200) {
      return "private";
    }
    const res = await response.json();
    return res.visibility ?? "private";
  });
};

const PasswordDialog = ({
  open,
  onSubmit,
  error,
  container,
}: {
  open: boolean;
  onSubmit: (password: string) => void;
  error?: string;
  container?: HTMLElement | null;
}) => {
  const [password, setPassword] = useState("");
  const [showPassword, setShowPassword] = useState(false);

  const handleSubmit = (e: React.FormEvent) => {
    e.preventDefault();
    onSubmit(password);
  };

  return (
    <Dialog open={open} modal={false}>
      <DialogContent className="max-w-md" container={container}>
        <DialogHeader>
          <DialogTitle>{translate("Password Required")}</DialogTitle>
          <DialogDescription>
            {translate(
              "This dashboard is password protected. Please enter the password to continue.",
            )}
          </DialogDescription>
        </DialogHeader>

        <form onSubmit={handleSubmit} className="space-y-4">
          <div className="relative">
            <input
              type={showPassword ? "text" : "password"}
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              placeholder={translate("Enter password")}
              className={cx(
                "w-full px-3 py-2 border rounded-md pr-12",
                "bg-cbgs dark:bg-dbgs border-cb dark:border-db",
                focusRing,
              )}
              minLength={1}
              required
              autoFocus
            />
            <div className="absolute right-1 top-1">
              <Button
                type="button"
                variant="ghost"
                onClick={() => setShowPassword(!showPassword)}
                className="p-1.5"
              >
                {showPassword ? (
                  <RiEyeOffLine className="size-4" />
                ) : (
                  <RiEyeLine className="size-4" />
                )}
              </Button>
            </div>
          </div>
          {error && (
            <div className="text-sm text-cerr dark:text-derr">{error}</div>
          )}
        </form>

        <DialogFooter>
          <Button
            onClick={handleSubmit}
            variant="primary"
            disabled={!password.trim()}
          >
            {translate("Access Dashboard")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
};

export function EmbedComponent({
  initialProps,
  updateSubscriber,
  container,
}: {
  initialProps: EmbedProps;
  updateSubscriber: (updateFn: (props: Partial<EmbedProps>) => void) => void;
  container?: HTMLElement;
}) {
  const [props, setProps] = useState<EmbedProps>(initialProps);
  const { onVarsChanged, onTitleChanged, getJwt } = props;
  const jwtRef = useRef<string | null>(null);
  const [showPasswordDialog, setShowPasswordDialog] = useState(false);
  const [passwordError, setPasswordError] = useState<string>("");
  const waitingForPasswordPromiseRef = useRef<Promise<string> | null>(null);
  const waitingForJwtCallbackRef = useRef<((jwt: string) => void) | null>(null);

  let baseUrl = props.baseUrl ?? window.shaper.defaultBaseUrl;
  if (
    !baseUrl.startsWith("http://") &&
    !baseUrl.startsWith("https://") &&
    baseUrl[0] !== "/"
  ) {
    baseUrl = "/" + baseUrl;
  }
  if (baseUrl[baseUrl.length - 1] !== "/") {
    baseUrl = baseUrl + "/";
  }

  useEffect(() => {
    updateSubscriber((newProps: Partial<EmbedProps>) => {
      setProps((prevProps) => ({ ...prevProps, ...newProps }));
    });
  }, [updateSubscriber]);

  const waitForPassword = useCallback(() => {
    setShowPasswordDialog(true);
    if (!waitingForPasswordPromiseRef.current) {
      waitingForPasswordPromiseRef.current = new Promise<string>((resolve) => {
        waitingForJwtCallbackRef.current = resolve;
      });
    }
    return waitingForPasswordPromiseRef.current;
  }, []);

  const handleVarsChanged = useCallback(
    (vars: VarsParamSchema) => {
      setProps((prevProps) => ({ ...prevProps, vars }));
      if (onVarsChanged) {
        onVarsChanged(vars);
      }
    },
    [onVarsChanged],
  );

  const handleDataChanged = useCallback(
    ({ name }: { name: string }) => {
      if (onTitleChanged) {
        onTitleChanged(name);
      }
    },
    [onTitleChanged],
  );

  const handleError = useCallback(() => {
    jwtRef.current = null;
  }, []);

  const handlePasswordSubmit = async (password: string) => {
    // Try to get JWT with the password - verification happens server-side
    const jwt = await getPublicJwt(baseUrl, props.dashboardId, password);
    if (jwt) {
      jwtRef.current = jwt;
      setShowPasswordDialog(false);
      setPasswordError("");
      const resolveJwt = waitingForJwtCallbackRef.current;
      waitingForPasswordPromiseRef.current = null;
      waitingForJwtCallbackRef.current = null;
      if (resolveJwt) {
        resolveJwt(jwt);
      }
    } else {
      setPasswordError(translate("Invalid password. Please try again."));
    }
  };

  const handleGetJwt = useCallback(
    async (force = false) => {
      if (jwtRef.current != null && !force) {
        try {
          const claims = parseJwt(jwtRef.current);
          // Check if the JWT is still valid for at least 30 seconds to prevent race conditions
          if (claims && claims.exp && Date.now() / 1000 + 30 < claims.exp) {
            return jwtRef.current;
          }
        } catch {
          // Ignore invalid JWT format
        }
      }
      jwtRef.current = null;

      if (!getJwt) {
        const visibility = await getVisibility(baseUrl, props.dashboardId);
        if (visibility === "private") {
          throw new Error(translate("Dashboard is not public"));
        }
        if (visibility === "password-protected") {
          await waitForPassword();
          const jwt = jwtRef.current;
          if (!jwt) {
            throw new Error(
              translate("Failed to get JWT for password-protected dashboard"),
            );
          }
          return jwt;
        }
        const newJwt = await getPublicJwt(baseUrl, props.dashboardId);
        if (newJwt == null) {
          throw new Error(
            translate("Failed to retrieve JWT for public dashboard"),
          );
        }
        jwtRef.current = newJwt;
        return newJwt;
      }
      const newJwt = await getJwt();
      jwtRef.current = newJwt;
      return newJwt;
    },
    [baseUrl, getJwt, props.dashboardId, waitForPassword],
  );

  const dialogContainer =
    container &&
    typeof document !== "undefined" &&
    !document.documentElement.classList.contains("shaper-scope")
      ? container
      : undefined;

  return (
    <DarkModeProvider>
      <Dashboard
        id={props.dashboardId}
        baseUrl={baseUrl}
        vars={props.vars}
        getJwt={handleGetJwt}
        onVarsChanged={handleVarsChanged}
        onDataChange={handleDataChanged}
        onError={handleError}
      />
      {showPasswordDialog && (
        <PasswordDialog
          open={showPasswordDialog}
          onSubmit={handlePasswordSubmit}
          error={passwordError}
          container={dialogContainer}
        />
      )}
    </DarkModeProvider>
  );
}
