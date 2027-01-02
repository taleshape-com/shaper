// SPDX-License-Identifier: MPL-2.0

import type { AtRule, ChildNode, Node, Plugin, Rule } from "postcss";

const SCOPE_CLASS = ".shaper-scope";
const SCOPE_CLASS_REGEX = /\.shaper-scope(?![a-zA-Z0-9_-])/;
const UNWRAP_LAYER_ORDER = [
  "theme",
  "base",
  "components",
  "utilities",
] as const;
type UnwrapLayer = (typeof UNWRAP_LAYER_ORDER)[number];

function isUnwrapLayer(name: string): name is UnwrapLayer {
  return (UNWRAP_LAYER_ORDER as readonly string[]).includes(name);
}

function getEnclosingLayer(node: Node): string | undefined {
  let parent: Node | undefined = node.parent;
  while (parent) {
    if (
      parent.type === "atrule" &&
      "name" in parent &&
      parent.name === "layer" &&
      "params" in parent
    ) {
      return String(parent.params).trim();
    }
    parent = parent.parent;
  }
  return undefined;
}

function hasRuleAncestor(rule: Rule): boolean {
  let parent: Node | undefined = rule.parent;
  while (parent) {
    if (parent.type === "rule") {
      return true;
    }
    parent = parent.parent;
  }
  return false;
}

function isInsideKeyframes(rule: Rule): boolean {
  let parent: Node | undefined = rule.parent;
  while (parent) {
    if (
      parent.type === "atrule" &&
      "name" in parent &&
      typeof parent.name === "string" &&
      parent.name.endsWith("keyframes")
    ) {
      return true;
    }
    parent = parent.parent;
  }
  return false;
}

/**
 * PostCSS plugin that scopes Tailwind v4 output to `.shaper-scope` so embedded
 * dashboards (`dist/embed/shaper.js`) neither collide with nor get overridden by
 * styles or theme tokens in a host application (whether the host uses Tailwind
 * v3, Tailwind v4, Bootstrap, or plain unlayered CSS).
 *
 * - In `@layer theme`: rewrites `:root` / `:host` selectors to `.shaper-scope` so
 *   Tailwind's internal theme tokens (`--spacing`, `--color-*`, etc.) stay isolated.
 *   Shaper's own unlayered `:root { --shaper-* }` defaults remain on `:root`.
 * - In `@layer utilities`: prefixes top-level utility selectors with `.shaper-scope`
 *   (equivalent to Tailwind v3's `important: '.shaper-scope'`).
 * - Unwraps `@layer theme`, `@layer base`, `@layer components`, and `@layer utilities`
 *   in canonical `theme -> base -> components -> utilities` source order so unlayered
 *   host-page CSS (e.g. Tailwind v3 preflight or global element resets) cannot beat
 *   Shaper's scoped utilities via CSS cascade layer precedence.
 */
export function postcssShaperScope(): Plugin {
  return {
    postcssPlugin: "postcss-shaper-scope",
    Rule(rule) {
      if (isInsideKeyframes(rule)) return;

      // Only transform top-level rules; nested rules (e.g. `&:hover`, `& > *`)
      // inherit the scoped parent selector automatically.
      if (hasRuleAncestor(rule)) return;

      const layer = getEnclosingLayer(rule);
      if (layer === "theme") {
        const nextSelectors = rule.selectors.map((sel) => {
          const trimmed = sel.trim();
          if (trimmed === ":root" || trimmed === ":host") {
            return SCOPE_CLASS;
          }
          return sel;
        });
        // Deduplicate (e.g. `:root, :host` -> `.shaper-scope`)
        rule.selectors = Array.from(new Set(nextSelectors));
        return;
      }

      if (layer === "utilities") {
        rule.selectors = rule.selectors.map((sel) => {
          if (SCOPE_CLASS_REGEX.test(sel)) {
            return sel;
          }
          return `${SCOPE_CLASS} ${sel}`;
        });
      }
    },
    OnceExit(root) {
      const buckets: Record<UnwrapLayer, ChildNode[]> = {
        theme: [],
        base: [],
        components: [],
        utilities: [],
      };

      const toRemove: AtRule[] = [];
      let anchor: AtRule | undefined;

      root.each((node) => {
        if (node.type !== "atrule" || node.name !== "layer") return;
        const params = node.params.trim();

        // Bare layer order statement like `@layer theme, base, components, utilities;`
        if (!node.nodes) {
          const names = params
            .split(",")
            .map((s) => s.trim())
            .filter(Boolean);
          if (names.length > 0 && names.every(isUnwrapLayer)) {
            if (!anchor) anchor = node;
            toRemove.push(node);
          }
          return;
        }

        if (isUnwrapLayer(params)) {
          if (!anchor) anchor = node;
          node.each((child) => {
            buckets[params].push(child.clone());
          });
          toRemove.push(node);
        }
      });

      if (!anchor) return;

      for (const layerName of UNWRAP_LAYER_ORDER) {
        for (const child of buckets[layerName]) {
          root.insertBefore(anchor, child);
        }
      }

      for (const layerRule of toRemove) {
        layerRule.remove();
      }
    },
  };
}
