// SPDX-License-Identifier: MPL-2.0

import { useState } from "react";
import { RiAlertLine, RiCloseLine } from "@remixicon/react";
import { Callout } from "./tremor/Callout";
import { formatDeprecatedSyntaxSummary } from "../lib/legacySyntax";
import type { DeprecatedSyntaxSummary } from "../lib/types";

export const LEGACY_SYNTAX_DISMISS_STORAGE_KEY =
  "shaper-dismiss-legacy-syntax-warning";

const DASHBOARD_DOCS_URL =
  "https://taleshape.com/shaper/docs/dashboard-sql-reference/";
const TASK_DOCS_URL =
  "https://taleshape.com/shaper/docs/tasks-and-scheduling/";

function isBannerDismissed (): boolean {
  try {
    return localStorage.getItem(LEGACY_SYNTAX_DISMISS_STORAGE_KEY) === "true";
  } catch {
    return false;
  }
}

function dismissBanner (): void {
  try {
    localStorage.setItem(LEGACY_SYNTAX_DISMISS_STORAGE_KEY, "true");
  } catch {
    // Ignore localStorage errors
  }
}

export function EditorLegacySyntaxBanner ({
  type,
}: {
  type: "dashboard" | "task";
}) {
  const docsUrl = type === "task" ? TASK_DOCS_URL : DASHBOARD_DOCS_URL;
  const syntaxLabel =
    type === "task" ? "::SCHEDULE / ::TYPE" : "::TYPE / BOXPLOT()";
  const targetLabel =
    type === "task" ? "#schedule" : "#tag";

  return (
    <div
      role="status"
      className="flex items-center gap-2 px-3 py-1.5 text-xs bg-yellow-50 dark:bg-yellow-950/70 text-yellow-900 dark:text-yellow-500 border-b border-yellow-200 dark:border-yellow-900/50 shrink-0"
    >
      <RiAlertLine className="size-4 shrink-0" aria-hidden="true" />
      <p className="flex-grow">
        This {type} uses deprecated{" "}
        <code className="font-mono font-semibold">{syntaxLabel}</code> syntax.
        Migrate to{" "}
        <code className="font-mono font-semibold">{targetLabel}</code>{" "}
        column-name syntax before v1.0.{" "}
        <a
          href={docsUrl}
          target="_blank"
          rel="noopener noreferrer"
          className="underline font-medium hover:opacity-80"
        >
          View docs
        </a>
      </p>
    </div>
  );
}

export function AppsLegacySyntaxBanner ({
  summary,
}: {
  summary: DeprecatedSyntaxSummary;
}) {
  const [dismissed, setDismissed] = useState<boolean>(() => isBannerDismissed());

  const subject = formatDeprecatedSyntaxSummary(summary);
  if (dismissed || !subject) {
    return null;
  }

  const totalItems =
    summary.dashboards + summary.tasks + (summary.initSql ? 1 : 0);
  const verb = totalItems === 1 ? "uses" : "use";

  const handleDismiss = () => {
    dismissBanner();
    setDismissed(true);
  };

  return (
    <div className="md:mx-3 mb-2 shrink-0">
      <Callout
        variant="warning"
        title="Deprecated SQL syntax detected"
        icon={RiAlertLine}
        className="relative pr-10 py-3"
      >
        <button
          type="button"
          onClick={handleDismiss}
          aria-label="Dismiss deprecation warning"
          className="absolute top-2.5 right-2.5 p-1 rounded hover:bg-yellow-200/60 dark:hover:bg-yellow-900/50 transition-colors"
        >
          <RiCloseLine className="size-4" aria-hidden="true" />
        </button>
        <p>
          {subject.charAt(0).toUpperCase() + subject.slice(1)} still {verb}{" "}
          deprecated{" "}
          <code className="font-mono font-semibold">::TYPE</code>,{" "}
          <code className="font-mono font-semibold">::SCHEDULE</code>, or{" "}
          <code className="font-mono font-semibold">BOXPLOT()</code> syntax.
          Migrate to <code className="font-mono font-semibold">#tag</code>{" "}
          column-name syntax before v1.0, then verify with{" "}
          <code className="font-mono font-semibold">--no-type-tag-syntax</code>.{" "}
          <a
            href={DASHBOARD_DOCS_URL}
            target="_blank"
            rel="noopener noreferrer"
            className="underline font-medium hover:opacity-80"
          >
            Read migration docs
          </a>
        </p>
      </Callout>
    </div>
  );
}
