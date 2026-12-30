// SPDX-License-Identifier: MPL-2.0

import { useEffect, useState } from "react";
import {
  RiAlertLine,
  RiCloseLine,
  RiExternalLinkLine,
} from "@remixicon/react";
import { Callout } from "./tremor/Callout";
import { useQueryApi } from "../hooks/useQueryApi";
import { cx } from "../lib/utils";

const DISMISSED_KEY = "shaper-nats-deprecation-dismissed";
const MIGRATION_DOCS_URL =
  "https://taleshape.com/shaper/docs/deploy-to-production/#migrating-from-nats";

export function NatsDeprecationBanner ({
  natsDeprecated,
  dismissible = false,
  className,
}: {
  natsDeprecated?: boolean;
  dismissible?: boolean;
  className?: string;
}) {
  const queryApi = useQueryApi();
  const [fetchedDeprecated, setFetchedDeprecated] = useState(false);
  const [dismissed, setDismissed] = useState(() => {
    if (!dismissible) return false;
    try {
      return localStorage.getItem(DISMISSED_KEY) === "true";
    } catch {
      return false;
    }
  });

  useEffect(() => {
    if (natsDeprecated !== undefined || dismissed) {
      return;
    }
    let cancelled = false;
    const fetchStatus = async () => {
      try {
        const data = (await queryApi("version")) as {
          natsDeprecated?: boolean;
        };
        if (!cancelled) {
          setFetchedDeprecated(Boolean(data?.natsDeprecated));
        }
      } catch {
        // Ignore errors; banner stays hidden.
      }
    };
    fetchStatus();
    return () => {
      cancelled = true;
    };
  }, [natsDeprecated, dismissed, queryApi]);

  const isDeprecated =
    natsDeprecated !== undefined ? natsDeprecated : fetchedDeprecated;

  if (!isDeprecated || dismissed) {
    return null;
  }

  const handleDismiss = () => {
    setDismissed(true);
    try {
      localStorage.setItem(DISMISSED_KEY, "true");
    } catch {
      // ignore storage errors
    }
  };

  return (
    <Callout
      variant="warning"
      title="NATS backend is deprecated"
      icon={RiAlertLine}
      className={cx("relative shrink-0 print:hidden", className)}
    >
      {dismissible && (
        <button
          type="button"
          onClick={handleDismiss}
          aria-label="Dismiss NATS deprecation warning"
          className="absolute top-3 right-3 p-1 rounded-sm hover:bg-yellow-200/60 dark:hover:bg-yellow-900/50 transition-colors"
        >
          <RiCloseLine className="size-4" aria-hidden="true" />
        </button>
      )}
      <p>
        This Shaper instance is running with the legacy NATS backend, which will
        be removed in Shaper 1.0. Existing data migrates automatically on
        startup:
      </p>
      <ul className="list-disc pl-5 mt-1.5 space-y-1">
        <li>
          <strong>Single-node:</strong> start Shaper with{" "}
          <code className="px-1 py-0.5 rounded-sm bg-yellow-200/50 dark:bg-yellow-900/40 text-xs">
            --no-nats
          </code>{" "}
          (or{" "}
          <code className="px-1 py-0.5 rounded-sm bg-yellow-200/50 dark:bg-yellow-900/40 text-xs">
            SHAPER_NO_NATS=true
          </code>
          ) to switch to direct SQLite.
        </li>
        <li>
          <strong>Multi-node:</strong> start Shaper with{" "}
          <code className="px-1 py-0.5 rounded-sm bg-yellow-200/50 dark:bg-yellow-900/40 text-xs">
            --postgres &lt;url&gt;
          </code>{" "}
          (or{" "}
          <code className="px-1 py-0.5 rounded-sm bg-yellow-200/50 dark:bg-yellow-900/40 text-xs">
            SHAPER_POSTGRES=&lt;url&gt;
          </code>
          ) to switch to PostgreSQL.
        </li>
      </ul>
      <p className="mt-2">
        <a
          href={MIGRATION_DOCS_URL}
          target="shaper-docs"
          rel="noopener noreferrer"
          className="inline-flex items-center gap-1 font-medium underline hover:opacity-80"
        >
          Read the migration guide
          <RiExternalLinkLine className="size-3.5" aria-hidden="true" />
        </a>
      </p>
    </Callout>
  );
}
