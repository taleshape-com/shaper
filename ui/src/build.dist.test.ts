// SPDX-License-Identifier: MPL-2.0

import fs from "node:fs";
import path from "node:path";
import zlib from "node:zlib";
import postcss, { type Node, type Root, type Rule } from "postcss";
import { beforeAll, describe, expect, it } from "vitest";

const DIST_DIR = path.resolve(import.meta.dirname, "../../dist");
const DIST_ASSETS_DIR = path.join(DIST_DIR, "assets");
const EMBED_BUNDLE_PATH = path.join(DIST_DIR, "embed/shaper.js");

function readDistUtf8(filePath: string): string {
  if (fs.existsSync(filePath)) {
    return fs.readFileSync(filePath, "utf8");
  }
  const gzPath = `${filePath}.gz`;
  if (fs.existsSync(gzPath)) {
    return zlib.gunzipSync(fs.readFileSync(gzPath)).toString("utf8");
  }
  throw new Error(`Could not find ${filePath} or ${gzPath}`);
}

function findMainCssPath(): string {
  const files = fs.readdirSync(DIST_ASSETS_DIR);
  const cssFile = files.find(
    (f) =>
      f.startsWith("index-") && (f.endsWith(".css") || f.endsWith(".css.gz")),
  );
  if (!cssFile) {
    throw new Error(
      `Could not find main index-*.css(.gz) in ${DIST_ASSETS_DIR}`,
    );
  }
  const plainName = cssFile.endsWith(".gz") ? cssFile.slice(0, -3) : cssFile;
  return path.join(DIST_ASSETS_DIR, plainName);
}

function extractEmbedCss(bundleJs: string): string {
  // vite-plugin-css-injected-by-js injects document.createTextNode(`...`) or ("...")
  const templateMatch = bundleJs.match(
    /document\.createTextNode\(`([\s\S]*?)`\)/,
  );
  if (templateMatch) {
    return templateMatch[1].replace(/\\`/g, "`").replace(/\\\\/g, "\\");
  }
  const doubleQuoteMatch = bundleJs.match(
    /document\.createTextNode\("((?:[^"\\]|\\.)*)"\)/,
  );
  if (doubleQuoteMatch) {
    return JSON.parse(`"${doubleQuoteMatch[1]}"`);
  }
  const singleQuoteMatch = bundleJs.match(
    /document\.createTextNode\('((?:[^'\\]|\\.)*)'\)/,
  );
  if (singleQuoteMatch) {
    return singleQuoteMatch[1].replace(/\\'/g, "'").replace(/\\\\/g, "\\");
  }
  throw new Error("Could not extract injected CSS from dist/embed/shaper.js");
}

function splitSelectors(selectorList: string): string[] {
  const selectors: string[] = [];
  let current = "";
  let depth = 0;
  for (const ch of selectorList) {
    if (ch === "(" || ch === "[") depth++;
    else if (ch === ")" || ch === "]") depth = Math.max(0, depth - 1);
    if (ch === "," && depth === 0) {
      selectors.push(current.trim());
      current = "";
    } else {
      current += ch;
    }
  }
  if (current.trim()) selectors.push(current.trim());
  return selectors;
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

function hasOnlyCustomPropertyDecls(rule: Rule): boolean {
  let hasAny = false;
  let allCustom = true;
  rule.walkDecls((decl) => {
    hasAny = true;
    if (!decl.prop.startsWith("--")) {
      allCustom = false;
    }
  });
  return hasAny && allCustom;
}

describe("built CSS contracts (main + embed)", () => {
  let mainCss = "";
  let embedCss = "";
  let mainRoot: Root;
  let embedRoot: Root;

  beforeAll(() => {
    mainCss = readDistUtf8(findMainCssPath());
    const embedBundle = readDistUtf8(EMBED_BUNDLE_PATH);
    embedCss = extractEmbedCss(embedBundle);
    mainRoot = postcss.parse(mainCss);
    embedRoot = postcss.parse(embedCss);
  });

  it("injects substantial compiled CSS into dist/embed/shaper.js", () => {
    expect(embedCss.length).toBeGreaterThan(10_000);
  });

  it("replaces react-remove-scroll with the no-op shim in dist/embed/shaper.js", () => {
    const embedBundle = readDistUtf8(EMBED_BUNDLE_PATH);
    expect(embedBundle).not.toContain("data-scroll-locked");
  });

  it("unwraps theme/base/utilities layers in canonical source order so unlayered host CSS cannot beat utilities", () => {
    const remainingWrappedLayers: string[] = [];
    embedRoot.walkAtRules("layer", (atRule) => {
      const names = atRule.params
        .split(",")
        .map((s) => s.trim())
        .filter(Boolean);
      for (const name of names) {
        if (["theme", "base", "components", "utilities"].includes(name)) {
          remainingWrappedLayers.push(name);
        }
      }
    });
    expect(remainingWrappedLayers).toEqual([]);

    // Verify source order: scoped preflight resets appear before scoped utilities,
    // and `.shaper-scope .\@container { container-type: size }` wins over any inline-size rule
    // (either appearing after it or having Lightning CSS prune the overridden inline-size rule).
    const preflightIdx = embedCss.indexOf("box-sizing:border-box");
    const utilityIdx = embedCss.indexOf(".shaper-scope .bg-cprimary");
    const inlineSizeIdx = embedCss.indexOf(
      ".shaper-scope .\\@container{container-type:inline-size}",
    );
    const sizeIdx = embedCss.indexOf(
      ".shaper-scope .\\@container{container-type:size}",
    );

    expect(preflightIdx).toBeGreaterThanOrEqual(0);
    expect(utilityIdx).toBeGreaterThan(preflightIdx);
    expect(sizeIdx).toBeGreaterThan(utilityIdx);
    expect(sizeIdx).toBeGreaterThan(inlineSizeIdx);
  });

  it("scopes all visual rules and preflight resets inside .shaper-scope in embed CSS", () => {
    const unscopedVisualSelectors: string[] = [];

    embedRoot.walkRules((rule) => {
      if (isInsideKeyframes(rule)) return;

      // Allow pure custom-property declarations on :root / :host or Tailwind's --tw-* initializer
      if (hasOnlyCustomPropertyDecls(rule)) return;

      for (const selector of splitSelectors(rule.selector)) {
        if (!selector.includes(".shaper-scope")) {
          unscopedVisualSelectors.push(selector);
        }
      }
    });

    expect(unscopedVisualSelectors).toEqual([]);
  });

  it("defines only --shaper-* defaults on :root and scopes Tailwind theme tokens to .shaper-scope", () => {
    const rootProps = new Set<string>();
    embedRoot.walkRules((rule) => {
      if (
        splitSelectors(rule.selector).some(
          (s) => s === ":root" || s === ":host",
        )
      ) {
        rule.walkDecls((decl) => {
          rootProps.add(decl.prop);
        });
      }
    });

    const nonShaperRootProps = Array.from(rootProps).filter(
      (p) => !p.startsWith("--shaper-"),
    );
    expect(nonShaperRootProps).toEqual([]);

    const requiredVars = [
      "--shaper-font",
      "--shaper-display-font",
      "--shaper-mono-font",
      "--shaper-primary-color",
      "--shaper-background-color",
      "--shaper-text-color",
      "--shaper-border-color",
      "--shaper-error-color",
      "--shaper-dark-mode-primary-color",
      "--shaper-dark-mode-background-color",
      "--shaper-dark-mode-text-color",
    ];
    for (const v of requiredVars) {
      expect(rootProps.has(v), `expected :root to define ${v}`).toBe(true);
    }
  });

  it("binds color and font utilities directly to var(--shaper-*) for scoped dashboard theming", () => {
    // Utility rules must reference var(--shaper-...) directly (e.g. via @theme inline in Tailwind v4),
    // not an eagerly-resolved :root alias, so per-dashboard scoped CSS overrides continue working.
    const expectedBindings: Array<{
      classPattern: RegExp;
      prop: string;
      cssVar: string;
    }> = [
      {
        classPattern: /\.bg-cprimary(?![a-z0-9_-])/,
        prop: "background-color",
        cssVar: "var(--shaper-primary-color)",
      },
      {
        classPattern: /\.text-ctext(?![a-z0-9_-])/,
        prop: "color",
        cssVar: "var(--shaper-text-color)",
      },
      {
        classPattern: /\.bg-cbg(?![a-z0-9_-])/,
        prop: "background-color",
        cssVar: "var(--shaper-background-color)",
      },
      {
        classPattern: /\.border-cb(?![a-z0-9_-])/,
        prop: "border-color",
        cssVar: "var(--shaper-border-color)",
      },
      {
        classPattern: /\.dark\\:bg-dbg(?![a-z0-9_-])/,
        prop: "background-color",
        cssVar: "var(--shaper-dark-mode-background-color)",
      },
      {
        classPattern: /\.dark\\:text-dtext(?![a-z0-9_-])/,
        prop: "color",
        cssVar: "var(--shaper-dark-mode-text-color)",
      },
      {
        classPattern: /\.font-mono(?![a-z0-9_-])/,
        prop: "font-family",
        cssVar: "var(--shaper-mono-font)",
      },
    ];

    for (const { classPattern, prop, cssVar } of expectedBindings) {
      let matched = false;
      embedRoot.walkRules((rule) => {
        if (!classPattern.test(rule.selector)) return;
        rule.walkDecls(prop, (decl) => {
          if (decl.value.includes(cssVar)) {
            matched = true;
          }
        });
      });
      expect(
        matched,
        `expected ${classPattern} to set ${prop} using ${cssVar}`,
      ).toBe(true);
    }

    // Main CSS uses font-display and font-sans as well
    let hasFontDisplay = false;
    mainRoot.walkRules((rule) => {
      if (!/\.font-display(?![a-z0-9_-])/.test(rule.selector)) return;
      rule.walkDecls("font-family", (decl) => {
        if (decl.value.includes("var(--shaper-display-font)")) {
          hasFontDisplay = true;
        }
      });
    });
    expect(hasFontDisplay).toBe(true);
  });

  it("uses Shaper custom container query breakpoints instead of smaller defaults", () => {
    const containerParams: string[] = [];
    embedRoot.walkAtRules("container", (atRule) => {
      containerParams.push(atRule.params);
    });
    const joined = containerParams.join("\n");

    for (const px of ["640px", "768px", "1024px", "1280px", "1948px"]) {
      expect(joined, `expected @container breakpoint ${px}`).toContain(px);
    }
    // Guard against accidentally falling back to Tailwind v4 built-in container defaults (24rem=384px, 28rem=448px, 32rem=512px)
    for (const wrong of [
      "24rem",
      "384px",
      "28rem",
      "448px",
      "32rem",
      "512px",
    ]) {
      expect(
        joined,
        `unexpected default @container size ${wrong}`,
      ).not.toContain(wrong);
    }

    // Ensure Tailwind v4's --container-md / max-w-md scale (28rem) was NOT clobbered by container query breakpoints (768px)
    let containerMdValue = "";
    embedRoot.walkDecls("--container-md", (decl) => {
      containerMdValue = decl.value.trim();
    });
    expect(containerMdValue).toBe("28rem");
  });

  it("preserves .@container size, auto-height inline-size, and print unset rules", () => {
    let hasSize = false;
    let hasAutoHeightInlineSize = false;
    let hasPrintUnset = false;

    embedRoot.walkRules((rule) => {
      if (!rule.selector.includes("\\@container")) return;
      const inPrint =
        rule.parent?.type === "atrule" &&
        rule.parent.name === "media" &&
        rule.parent.params.includes("print");
      rule.walkDecls("container-type", (decl) => {
        if (inPrint && decl.value === "unset") {
          hasPrintUnset = true;
        } else if (
          rule.selector.includes("shaper-auto-height") &&
          decl.value === "inline-size"
        ) {
          hasAutoHeightInlineSize = true;
        } else if (
          !rule.selector.includes("shaper-auto-height") &&
          decl.value === "size"
        ) {
          hasSize = true;
        }
      });
    });

    expect(hasSize).toBe(true);
    expect(hasAutoHeightInlineSize).toBe(true);
    expect(hasPrintUnset).toBe(true);
  });

  it("includes custom 4xl breakpoint, dark mode media query, and custom keyframes", () => {
    const mediaParams: string[] = [];
    embedRoot.walkAtRules("media", (atRule) => {
      mediaParams.push(atRule.params);
    });
    const mediaJoined = mediaParams.join("\n");
    expect(mediaJoined).toContain("1948px");
    expect(mediaJoined).toContain("prefers-color-scheme");

    const keyframeNames = new Set<string>();
    embedRoot.walkAtRules(/keyframes$/, (atRule) => {
      keyframeNames.add(atRule.params.trim());
    });
    for (const name of [
      "hide",
      "slideDownAndFade",
      "slideLeftAndFade",
      "slideUpAndFade",
      "slideRightAndFade",
      "dialogOverlayShow",
      "dialogContentShow",
      "loadingBar",
    ]) {
      expect(keyframeNames.has(name), `expected @keyframes ${name}`).toBe(true);
    }
  });

  it("scans server/web/view.html and server/web/pdfview.html utility classes", () => {
    // Classes used in server/web/view.html (xl:px-[4%], 2xl:px-[6%], 4xl:px-[10%], h-dvh)
    // and server/web/pdfview.html (h-screen). Note: leading digits like 4xl are CSS-escaped (\34 xl).
    let has4xlPx10 = false;
    embedRoot.walkRules((rule) => {
      if (rule.selector.includes("px-\\[10\\%\\]")) {
        rule.walkDecls(/^(?:padding-inline|padding-left)$/, (decl) => {
          if (decl.value === "10%") has4xlPx10 = true;
        });
      }
    });
    expect(has4xlPx10).toBe(true);
    expect(embedCss).toContain("xl\\:px-\\[4\\%\\]");
    expect(embedCss).toContain("px-\\[6\\%\\]");
    expect(embedCss).toContain("h-dvh");
    expect(embedCss).toContain("h-screen");
  });
});
