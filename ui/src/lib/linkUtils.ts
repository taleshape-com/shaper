// SPDX-License-Identifier: MPL-2.0

// Safe URL check: only allow https://, http://, mailto:, relative paths (/..., ./..., ../...), hashes (#...), and query params (?...)
export const isSafeUrl = (url: string): boolean => {
  if (!url) return false;

  const trimmed = url.trim();
  if (!trimmed) return false;

  // Disallow control characters and whitespace
  for (let i = 0; i < trimmed.length; i++) {
    const code = trimmed.charCodeAt(i);
    if (code <= 32 || code === 127) {
      return false;
    }
  }

  // Reject protocol-relative URLs (e.g. //evil.com)
  if (trimmed.startsWith("//")) return false;

  // Safe relative paths, hashes, and query params
  if (
    trimmed.startsWith("/") ||
    trimmed.startsWith("./") ||
    trimmed.startsWith("../") ||
    trimmed.startsWith("#") ||
    trimmed.startsWith("?")
  ) {
    return true;
  }

  // Validate protocols using WHATWG URL parser
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol === "mailto:") {
      return true;
    }
    return (
      (parsed.protocol === "https:" || parsed.protocol === "http:") &&
      Boolean(parsed.hostname) &&
      !parsed.username &&
      !parsed.password
    );
  } catch {
    return false;
  }
};

// Check if a URL is relative or query-only (e.g. /..., ./..., ../..., ?...)
// Note: In-page fragment/hash links (#...) are excluded because Chromium converts them
// into native internal PDF destinations (/Dest) that jump to sections within the PDF.
export const isRelativeOrQueryUrl = (url: string): boolean => {
  if (!url) return false;
  const trimmed = url.trim();
  return (
    trimmed.startsWith("/") ||
    trimmed.startsWith("./") ||
    trimmed.startsWith("../") ||
    trimmed.startsWith("?")
  );
};

// Parses extended markdown attributes e.g. {target="_blank" rel="noopener"}
// Strictly limited to `target` and `rel` attributes; ignores all other attributes.
export const parseLinkAttributes = (
  attrsString?: string,
): { target?: string; rel?: string } => {
  if (!attrsString) {
    return {};
  }

  const ATTR_REGEX = /\b(target|rel)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>`]+))/gi;
  let target: string | undefined;
  let rel: string | undefined;
  let match: RegExpExecArray | null;

  while ((match = ATTR_REGEX.exec(attrsString)) !== null) {
    const key = match[1].toLowerCase();
    const rawVal = match[2] ?? match[3] ?? match[4] ?? "";
    if (key === "target") {
      if (/^(_blank|_self|_parent|_top|[a-zA-Z0-9_-]+)$/.test(rawVal)) {
        target = rawVal;
      }
    } else if (key === "rel") {
      if (/^[a-zA-Z0-9_ -]+$/.test(rawVal)) {
        rel = rawVal.trim();
      }
    }
  }

  const relTokens = rel
    ? rel
      .split(/\s+/)
      .filter((t) => t.length > 0 && t.toLowerCase() !== "opener")
    : [];

  const lowerTarget = target?.toLowerCase();
  const opensNewContext =
    lowerTarget !== undefined &&
    lowerTarget !== "_self" &&
    lowerTarget !== "_parent" &&
    lowerTarget !== "_top";

  if (opensNewContext) {
    const lowerSet = new Set(relTokens.map((t) => t.toLowerCase()));
    if (!lowerSet.has("noopener")) {
      relTokens.push("noopener");
    }
    if (!lowerSet.has("noreferrer")) {
      relTokens.push("noreferrer");
    }
  }

  const finalRel = relTokens.length > 0 ? relTokens.join(" ") : undefined;

  return { target, rel: finalRel };
};

// Strips common trailing punctuation and unbalanced closing brackets from bare URLs
export const trimBareUrl = (rawUrl: string): { url: string; trailing: string } => {
  let url = rawUrl;
  let trailing = "";
  const trailingPunctuation = /[.,:;!?'"”’>]$/;

  let openParens = 0;
  let closeParens = 0;
  let openBrackets = 0;
  let closeBrackets = 0;
  for (let i = 0; i < url.length; i++) {
    const ch = url[i];
    if (ch === "(") openParens++;
    else if (ch === ")") closeParens++;
    else if (ch === "[") openBrackets++;
    else if (ch === "]") closeBrackets++;
  }

  while (url.length > 0) {
    if (trailingPunctuation.test(url)) {
      trailing = url.slice(-1) + trailing;
      url = url.slice(0, -1);
      continue;
    }
    // Check if ending with ')' and parens in url are unbalanced
    if (url.endsWith(")") && closeParens > openParens) {
      closeParens--;
      trailing = ")" + trailing;
      url = url.slice(0, -1);
      continue;
    }
    // Check if ending with ']' and brackets in url are unbalanced
    if (url.endsWith("]") && closeBrackets > openBrackets) {
      closeBrackets--;
      trailing = "]" + trailing;
      url = url.slice(0, -1);
      continue;
    }
    break;
  }

  return { url, trailing };
};

// Tokenizer pattern: newlines, markdown links [text](url){attrs}, or bare URLs
// Handles balanced single-level parens inside markdown URLs like (https://en.wikipedia.org/wiki/Go_(programming_language))
const TOKEN_REGEX = /(\n)|\[([^\]]*)\]\(((?:[^\s()]|\([^\s()]+\))+)\)(?:\{([^{}]+)\})?|(https?:\/\/[^\s<]+)/g;

// Strictly O(N) linear pre-check to avoid quadratic backtracking on malformed `[...](...` inputs.
export const FAST_CHECK_REGEX = /https?:\/\/|\]\([^\s)]|\n/;

export interface TextPart {
  type: "text" | "url" | "linebreak";
  content: string;
  href?: string;
  target?: string;
  rel?: string;
}

export const splitTextAndUrls = (text: string): TextPart[] => {
  const parts: TextPart[] = [];
  let lastIndex = 0;
  let match: RegExpExecArray | null;

  const appendText = (content: string) => {
    if (!content) return;
    const last = parts[parts.length - 1];
    if (last && last.type === "text") {
      last.content += content;
    } else {
      parts.push({ type: "text", content });
    }
  };

  TOKEN_REGEX.lastIndex = 0;

  while ((match = TOKEN_REGEX.exec(text)) !== null) {
    if (match.index > lastIndex) {
      appendText(text.slice(lastIndex, match.index));
    }

    if (match[1]) {
      // Line break
      parts.push({ type: "linebreak", content: "\n" });
    } else if (match[2] !== undefined && match[3] !== undefined) {
      // Markdown link: [text](url){attrs}
      const linkText = match[2];
      const linkUrl = match[3];
      const attrsStr = match[4];

      if (isSafeUrl(linkUrl)) {
        const { target, rel } = parseLinkAttributes(attrsStr);
        parts.push({
          type: "url",
          href: linkUrl,
          content: linkText || linkUrl,
          target,
          rel,
        });
      } else {
        appendText(match[0]);
      }
    } else if (match[5]) {
      // Bare URL: displayed as is without stripping http/https
      const { url, trailing } = trimBareUrl(match[5]);
      if (isSafeUrl(url)) {
        parts.push({
          type: "url",
          href: url,
          content: url,
          target: "_blank",
          rel: "noopener noreferrer",
        });
        if (trailing) {
          appendText(trailing);
        }
      } else {
        appendText(match[0]);
      }
    }

    lastIndex = match.index + match[0].length;
  }

  if (lastIndex < text.length) {
    appendText(text.slice(lastIndex));
  }

  return parts;
};
