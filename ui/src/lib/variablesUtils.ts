// SPDX-License-Identifier: MPL-2.0

import type { Variables } from "./auth";

/**
 * Computes which SQL-referenced unset variables are still missing, matching
 * variable names case-insensitively (matching DuckDB/Shaper's lowercased
 * variable resolution) and ignoring Object.prototype properties.
 *
 * When `excludeDrafts` is true (e.g. inside an open editable dialog), keys
 * currently present in `draftKeys` are also excluded.
 */
export function computeMissingVariables (
  unsetVariables: string[],
  authVariables: Variables,
  draftKeys: string[] = [],
  excludeDrafts = false,
): string[] {
  const authKeysLower = new Set(
    Object.keys(authVariables).map((k) => k.toLowerCase()),
  );
  const draftKeysLower = excludeDrafts
    ? new Set(draftKeys.map((k) => k.trim().toLowerCase()).filter(Boolean))
    : null;

  return unsetVariables.filter((v) => {
    const lower = v.toLowerCase();
    if (authKeysLower.has(lower)) {
      return false;
    }
    if (draftKeysLower && draftKeysLower.has(lower)) {
      return false;
    }
    return true;
  });
}

/**
 * Returns the first duplicate variable key (matched case-insensitively, ignoring
 * blank keys) or null when all non-empty keys are unique.
 */
export function findDuplicateVariableKey (keys: string[]): string | null {
  const seen = new Set<string>();
  for (const raw of keys) {
    const trimmed = raw.trim();
    if (!trimmed) continue;
    const lower = trimmed.toLowerCase();
    if (seen.has(lower)) {
      return trimmed;
    }
    seen.add(lower);
  }
  return null;
}
