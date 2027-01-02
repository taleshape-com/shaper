// SPDX-License-Identifier: MPL-2.0

const MAX_CSS_NESTING_DEPTH = 16;

type CssTokKind =
  | "whitespace"
  | "ident"
  | "function"
  | "at-keyword"
  | "hash"
  | "number"
  | "percentage"
  | "dimension"
  | "string"
  | "bad-string"
  | "url"
  | "bad-url"
  | "lbrace"
  | "rbrace"
  | "lparen"
  | "rparen"
  | "lbracket"
  | "rbracket"
  | "semicolon"
  | "colon"
  | "comma"
  | "cdo"
  | "cdc"
  | "other";

interface CssToken {
  kind: CssTokKind;
  raw: string;
  decoded?: string;
}

type CssRule =
  | { kind: "qualified"; prelude: CssToken[]; block: CssToken[] }
  | {
      kind: "conditional-at";
      atName: string;
      prelude: CssToken[];
      children: CssRule[];
    };

// Only allow genuinely scopable conditional group at-rules inside dashboard CSS.
// Document-global at-rules (@import, @charset, @namespace, @page, @property,
// @scope, @font-face, @layer, @keyframes, etc.) are dropped.
const CONDITIONAL_GROUP_AT_RULES = new Set([
  "media",
  "supports",
  "container",
  "starting-style",
]);

const SELECTOR_FUNC_PSEUDOS = new Set([
  "has",
  "is",
  "where",
  "not",
  "matches",
  "-webkit-any",
  "-moz-any",
]);

const VALID_SCOPE_CLASS = /^[a-zA-Z_-][a-zA-Z0-9_-]*$/;

function asciiLower(s: string): string {
  let out = "";
  for (let i = 0; i < s.length; i++) {
    const code = s.charCodeAt(i);
    if (code >= 65 && code <= 90) {
      out += String.fromCharCode(code + 32);
    } else {
      out += s[i];
    }
  }
  return out;
}

function preprocessCSS(input: string): string {
  // CSS Syntax Level 3 §3.3: normalize CRLF/CR/FF to LF and strip NUL bytes.
  let out = "";
  for (let i = 0; i < input.length; i++) {
    const ch = input[i];
    if (ch === "\0") continue;
    if (ch === "\r") {
      if (i + 1 < input.length && input[i + 1] === "\n") i++;
      out += "\n";
    } else if (ch === "\f") {
      out += "\n";
    } else {
      out += ch;
    }
  }
  return out;
}

function isWhitespace(c: string): boolean {
  return c === " " || c === "\t" || c === "\n";
}

function isDigit(c: string): boolean {
  const code = c.charCodeAt(0);
  return code >= 48 && code <= 57;
}

function isHexDigit(c: string): boolean {
  const code = c.charCodeAt(0);
  return (
    (code >= 48 && code <= 57) ||
    (code >= 65 && code <= 70) ||
    (code >= 97 && code <= 102)
  );
}

function isNameStart(s: string, i: number): boolean {
  if (i >= s.length) return false;
  const code = s.charCodeAt(i);
  return (
    (code >= 65 && code <= 90) ||
    (code >= 97 && code <= 122) ||
    code === 95 ||
    code >= 0x80
  );
}

function isNameChar(s: string, i: number): boolean {
  if (i >= s.length) return false;
  const code = s.charCodeAt(i);
  return isNameStart(s, i) || (code >= 48 && code <= 57) || code === 45;
}

function isValidEscape(s: string, i: number): boolean {
  return i + 1 < s.length && s[i] === "\\" && s[i + 1] !== "\n";
}

function startsIdent(s: string, i: number): boolean {
  if (i >= s.length) return false;
  if (s[i] === "-") {
    if (i + 1 >= s.length) return false;
    return isNameStart(s, i + 1) || s[i + 1] === "-" || isValidEscape(s, i + 1);
  }
  return isNameStart(s, i) || isValidEscape(s, i);
}

// CSS Syntax Level 3 §4.3.10
function startsNumber(s: string, i: number): boolean {
  if (i >= s.length) return false;
  const c = s[i];
  if (c === "+" || c === "-") {
    if (i + 1 >= s.length) return false;
    if (isDigit(s[i + 1])) return true;
    return s[i + 1] === "." && i + 2 < s.length && isDigit(s[i + 2]);
  }
  if (c === ".") {
    return i + 1 < s.length && isDigit(s[i + 1]);
  }
  return isDigit(c);
}

// CSS Syntax Level 3 §4.3.12
function consumeNumber(s: string, i: number): number {
  if (i < s.length && (s[i] === "+" || s[i] === "-")) i++;
  while (i < s.length && isDigit(s[i])) i++;
  if (i + 1 < s.length && s[i] === "." && isDigit(s[i + 1])) {
    i += 2;
    while (i < s.length && isDigit(s[i])) i++;
  }
  if (i < s.length && (s[i] === "e" || s[i] === "E")) {
    let j = i + 1;
    if (j < s.length && (s[j] === "+" || s[j] === "-")) j++;
    if (j < s.length && isDigit(s[j])) {
      i = j + 1;
      while (i < s.length && isDigit(s[i])) i++;
    }
  }
  return i;
}

function consumeEscape(s: string, i: number): [string, number] {
  let j = i + 1;
  if (j < s.length && isHexDigit(s[j])) {
    const start = j;
    while (j < s.length && j - start < 6 && isHexDigit(s[j])) {
      j++;
    }
    const code = parseInt(s.slice(start, j), 16);
    if (j < s.length && isWhitespace(s[j])) {
      j++;
    }
    if (
      !Number.isFinite(code) ||
      code === 0 ||
      code > 0x10ffff ||
      (code >= 0xd800 && code <= 0xdfff)
    ) {
      return ["\ufffd", j];
    }
    return [String.fromCodePoint(code), j];
  }
  const cp = s.codePointAt(j);
  if (cp === undefined) return ["\ufffd", j];
  const ch = String.fromCodePoint(cp);
  return [ch, j + ch.length];
}

function consumeIdent(s: string, i: number): [string, string, number] {
  const start = i;
  let decoded = "";
  while (i < s.length) {
    if (isNameChar(s, i)) {
      const cp = s.codePointAt(i)!;
      const ch = String.fromCodePoint(cp);
      decoded += ch;
      i += ch.length;
    } else if (isValidEscape(s, i)) {
      const [ch, next] = consumeEscape(s, i);
      decoded += ch;
      i = next;
    } else {
      break;
    }
  }
  return [s.slice(start, i), decoded, i];
}

function consumeString(s: string, i: number): [CssToken, number] {
  const quote = s[i];
  const start = i;
  i++;
  while (i < s.length) {
    const c = s[i];
    if (c === quote) {
      i++;
      return [{ kind: "string", raw: s.slice(start, i) }, i];
    }
    if (c === "\n") {
      // Unescaped newline terminates a CSS string as bad-string-token (do not consume '\n').
      return [{ kind: "bad-string", raw: s.slice(start, i) }, i];
    }
    if (c === "\\") {
      if (i + 1 >= s.length) {
        i++;
        return [{ kind: "bad-string", raw: s.slice(start, i) }, i];
      }
      if (s[i + 1] === "\n") {
        i += 2;
        continue;
      }
      const [, next] = consumeEscape(s, i);
      i = next;
      continue;
    }
    i++;
  }
  return [{ kind: "bad-string", raw: s.slice(start, i) }, i];
}

function consumeUnquotedURL(
  s: string,
  start: number,
  afterOpenParen: number,
): [CssToken, number] {
  let i = afterOpenParen;
  while (i < s.length && isWhitespace(s[i])) i++;
  if (i >= s.length) {
    return [{ kind: "bad-url", raw: s.slice(start, i) }, i];
  }
  let bad = false;
  while (i < s.length) {
    const c = s[i];
    const code = c.charCodeAt(0);
    if (c === ")") {
      i++;
      return [{ kind: bad ? "bad-url" : "url", raw: s.slice(start, i) }, i];
    }
    if (isWhitespace(c)) {
      while (i < s.length && isWhitespace(s[i])) i++;
      if (i < s.length && s[i] === ")") {
        i++;
        return [{ kind: bad ? "bad-url" : "url", raw: s.slice(start, i) }, i];
      }
      bad = true;
      continue;
    }
    if (
      c === '"' ||
      c === "'" ||
      c === "(" ||
      code <= 0x08 ||
      code === 0x0b ||
      (code >= 0x0e && code <= 0x1f) ||
      code === 0x7f
    ) {
      bad = true;
      i++;
      continue;
    }
    if (c === "\\") {
      if (isValidEscape(s, i)) {
        const [, next] = consumeEscape(s, i);
        i = next;
        continue;
      }
      bad = true;
      i++;
      continue;
    }
    i++;
  }
  return [{ kind: "bad-url", raw: s.slice(start, i) }, i];
}

function tokenizeCSS(input: string): CssToken[] {
  const s = preprocessCSS(input);
  const tokens: CssToken[] = [];
  let i = 0;
  while (i < s.length) {
    const c = s[i];

    // Strip CSS comments completely (insert single space to avoid merging adjacent idents).
    if (c === "/" && i + 1 < s.length && s[i + 1] === "*") {
      const end = s.indexOf("*/", i + 2);
      i = end < 0 ? s.length : end + 2;
      if (
        tokens.length === 0 ||
        tokens[tokens.length - 1].kind !== "whitespace"
      ) {
        tokens.push({ kind: "whitespace", raw: " " });
      }
      continue;
    }

    if (isWhitespace(c)) {
      const start = i;
      while (i < s.length && isWhitespace(s[i])) i++;
      tokens.push({ kind: "whitespace", raw: s.slice(start, i) });
      continue;
    }

    if (c === '"' || c === "'") {
      const [tok, next] = consumeString(s, i);
      tokens.push(tok);
      i = next;
      continue;
    }

    // CSS Syntax Level 3 §4.3.1: <hash-token>
    if (c === "#" && (isNameChar(s, i + 1) || isValidEscape(s, i + 1))) {
      const [rawIdent, decIdent, next] = consumeIdent(s, i + 1);
      tokens.push({
        kind: "hash",
        raw: "#" + rawIdent,
        decoded: decIdent,
      });
      i = next;
      continue;
    }

    if (c === "<" && s.startsWith("<!--", i)) {
      tokens.push({ kind: "cdo", raw: "<!--" });
      i += 4;
      continue;
    }
    if (c === "-" && s.startsWith("-->", i)) {
      tokens.push({ kind: "cdc", raw: "-->" });
      i += 3;
      continue;
    }

    // CSS Syntax Level 3 §4.3.3: <number-token> / <percentage-token> / <dimension-token>
    if (startsNumber(s, i)) {
      const start = i;
      const numEnd = consumeNumber(s, i);
      if (startsIdent(s, numEnd)) {
        const [, , unitEnd] = consumeIdent(s, numEnd);
        tokens.push({ kind: "dimension", raw: s.slice(start, unitEnd) });
        i = unitEnd;
        continue;
      }
      if (numEnd < s.length && s[numEnd] === "%") {
        tokens.push({ kind: "percentage", raw: s.slice(start, numEnd + 1) });
        i = numEnd + 1;
        continue;
      }
      tokens.push({ kind: "number", raw: s.slice(start, numEnd) });
      i = numEnd;
      continue;
    }

    if (c === "@" && startsIdent(s, i + 1)) {
      const [rawIdent, decIdent, next] = consumeIdent(s, i + 1);
      tokens.push({
        kind: "at-keyword",
        raw: "@" + rawIdent,
        decoded: asciiLower(decIdent),
      });
      i = next;
      continue;
    }

    if (startsIdent(s, i)) {
      const start = i;
      const [rawIdent, decIdent, next] = consumeIdent(s, i);
      if (next < s.length && s[next] === "(") {
        const lowerIdent = asciiLower(decIdent);
        if (lowerIdent === "url") {
          let j = next + 1;
          while (j < s.length && isWhitespace(s[j])) j++;
          if (j < s.length && (s[j] === '"' || s[j] === "'")) {
            tokens.push({
              kind: "function",
              raw: rawIdent + "(",
              decoded: "url",
            });
            i = next + 1;
            continue;
          }
          const [tok, endURL] = consumeUnquotedURL(s, start, next + 1);
          tokens.push(tok);
          i = endURL;
          continue;
        }
        tokens.push({
          kind: "function",
          raw: rawIdent + "(",
          decoded: lowerIdent,
        });
        i = next + 1;
        continue;
      }
      tokens.push({ kind: "ident", raw: rawIdent, decoded: decIdent });
      i = next;
      continue;
    }

    switch (c) {
      case "{":
        tokens.push({ kind: "lbrace", raw: "{" });
        i++;
        break;
      case "}":
        tokens.push({ kind: "rbrace", raw: "}" });
        i++;
        break;
      case "(":
        tokens.push({ kind: "lparen", raw: "(" });
        i++;
        break;
      case ")":
        tokens.push({ kind: "rparen", raw: ")" });
        i++;
        break;
      case "[":
        tokens.push({ kind: "lbracket", raw: "[" });
        i++;
        break;
      case "]":
        tokens.push({ kind: "rbracket", raw: "]" });
        i++;
        break;
      case ";":
        tokens.push({ kind: "semicolon", raw: ";" });
        i++;
        break;
      case ":":
        tokens.push({ kind: "colon", raw: ":" });
        i++;
        break;
      case ",":
        tokens.push({ kind: "comma", raw: "," });
        i++;
        break;
      default: {
        const cp = s.codePointAt(i)!;
        const ch = String.fromCodePoint(cp);
        tokens.push({ kind: "other", raw: ch });
        i += ch.length;
        break;
      }
    }
  }
  return tokens;
}

function trimWhitespaceTokens(toks: CssToken[]): CssToken[] {
  let start = 0;
  while (start < toks.length && toks[start].kind === "whitespace") start++;
  let end = toks.length;
  while (end > start && toks[end - 1].kind === "whitespace") end--;
  return toks.slice(start, end);
}

function findMatchingRBrace(
  tokens: CssToken[],
  openIdx: number,
  end: number,
): number {
  let depth = 0;
  for (let i = openIdx; i < end; i++) {
    if (tokens[i].kind === "lbrace") {
      depth++;
    } else if (tokens[i].kind === "rbrace") {
      depth--;
      if (depth === 0) return i;
    }
  }
  return -1;
}

function validateTokenSlice(
  tokens: CssToken[],
  allowBraces: boolean,
  depth: number,
): boolean {
  if (depth > MAX_CSS_NESTING_DEPTH) return false;
  const stack: CssTokKind[] = [];
  for (let i = 0; i < tokens.length; i++) {
    const tok = tokens[i];
    switch (tok.kind) {
      case "bad-string":
      case "bad-url":
      case "cdo":
      case "cdc":
        return false;
      case "at-keyword": {
        const name = tok.decoded ?? "";
        if (!CONDITIONAL_GROUP_AT_RULES.has(name)) {
          return false;
        }
        break;
      }
      case "lparen":
      case "function":
        if (stack.length + depth >= MAX_CSS_NESTING_DEPTH) return false;
        stack.push("rparen");
        break;
      case "lbracket":
        if (stack.length + depth >= MAX_CSS_NESTING_DEPTH) return false;
        stack.push("rbracket");
        break;
      case "lbrace":
        if (!allowBraces || stack.length + depth >= MAX_CSS_NESTING_DEPTH)
          return false;
        stack.push("rbrace");
        break;
      case "rparen":
      case "rbracket":
      case "rbrace":
        if (stack.length === 0 || stack[stack.length - 1] !== tok.kind)
          return false;
        stack.pop();
        break;
    }
  }
  return stack.length === 0;
}

function isRootTypeIdent(tok: CssToken, prevSig: CssToken | null): boolean {
  if (tok.kind !== "ident") return false;
  const name = asciiLower(tok.decoded ?? "");
  if (name !== "body" && name !== "html") return false;
  const isPrefixed =
    prevSig !== null &&
    ((prevSig.kind === "other" &&
      (prevSig.raw === "." || prevSig.raw === "#")) ||
      prevSig.kind === "colon");
  return !isPrefixed;
}

function isRootPseudoAt(
  tokens: CssToken[],
  i: number,
  prevSig: CssToken | null,
): boolean {
  if (tokens[i].kind !== "colon" || prevSig?.kind === "colon") return false;
  if (i + 1 >= tokens.length || tokens[i + 1].kind !== "ident") return false;
  const nextName = asciiLower(tokens[i + 1].decoded ?? "");
  return nextName === "root" || nextName === "scope";
}

// Checks top-level author selector preludes for constructs that could escape
// `.scopeClass { ... }` in the CSS nesting fallback:
// 1. Author-supplied `&` (e.g. `*:has(&)` or `& + *`)
// 2. Root selectors (`body`/`html`/`:root`/`:scope`) inside functional pseudo-classes
//    such as `:has(:root)`, `:not(html)`, `:is(div, :root)`
// 3. Sibling combinators (`+`, `~`) directly following a root selector compound
//    (e.g. `:root + *`, `html.dark ~ nav`)
function analyzeTopLevelPrelude(prelude: CssToken[]): {
  unsafe: boolean;
  targetsRoot: boolean;
} {
  let bracketDepth = 0;
  let selectorFuncDepth = 0;
  const parenStack: boolean[] = []; // true if this '(' belongs to a selector-taking functional pseudo
  let prevSig: CssToken | null = null;
  let currentCompoundHasRoot = false;
  let targetsRoot = false;

  for (let i = 0; i < prelude.length; i++) {
    const tok = prelude[i];

    if (tok.kind === "other" && tok.raw === "&") {
      return { unsafe: true, targetsRoot: false };
    }
    if (tok.kind === "lbracket") {
      bracketDepth++;
      prevSig = tok;
      continue;
    }
    if (tok.kind === "rbracket") {
      if (bracketDepth > 0) bracketDepth--;
      prevSig = tok;
      continue;
    }
    if (tok.kind === "function") {
      const isSelFunc =
        prevSig?.kind === "colon" &&
        SELECTOR_FUNC_PSEUDOS.has(tok.decoded ?? "");
      parenStack.push(isSelFunc);
      if (isSelFunc) selectorFuncDepth++;
      prevSig = tok;
      continue;
    }
    if (tok.kind === "lparen") {
      parenStack.push(false);
      prevSig = tok;
      continue;
    }
    if (tok.kind === "rparen") {
      const wasSel = parenStack.pop() ?? false;
      if (wasSel && selectorFuncDepth > 0) selectorFuncDepth--;
      prevSig = tok;
      continue;
    }
    if (tok.kind === "whitespace") {
      continue;
    }

    if (bracketDepth === 0) {
      if (isRootPseudoAt(prelude, i, prevSig)) {
        if (parenStack.length > 0 && selectorFuncDepth > 0) {
          return { unsafe: true, targetsRoot: false };
        }
        if (parenStack.length === 0) {
          currentCompoundHasRoot = true;
          targetsRoot = true;
        }
        prevSig = prelude[i + 1];
        i++;
        continue;
      }
      if (isRootTypeIdent(tok, prevSig)) {
        if (parenStack.length > 0 && selectorFuncDepth > 0) {
          return { unsafe: true, targetsRoot: false };
        }
        if (parenStack.length === 0) {
          currentCompoundHasRoot = true;
          targetsRoot = true;
        }
        prevSig = tok;
        continue;
      }
      if (parenStack.length === 0) {
        if (tok.kind === "other" && (tok.raw === "+" || tok.raw === "~")) {
          if (
            currentCompoundHasRoot ||
            prevSig === null ||
            prevSig.kind === "comma"
          ) {
            return { unsafe: true, targetsRoot: false };
          }
          currentCompoundHasRoot = false;
        } else if (
          tok.kind === "comma" ||
          (tok.kind === "other" && tok.raw === ">")
        ) {
          currentCompoundHasRoot = false;
        } else if (
          i > 0 &&
          prelude[i - 1].kind === "whitespace" &&
          prevSig !== null &&
          !(
            prevSig.kind === "other" &&
            (prevSig.raw === ">" || prevSig.raw === "+" || prevSig.raw === "~")
          ) &&
          prevSig.kind !== "comma"
        ) {
          // Whitespace descendant combinator starts a new compound selector.
          currentCompoundHasRoot = false;
        }
      }
    }

    prevSig = tok;
  }

  return { unsafe: false, targetsRoot };
}

// Guards nested selectors inside a qualified rule block against CSS Nesting
// escapes in the `@supports not (@scope)` fallback:
// - Rejects `&` inside `(...)` (blocks `div { body:has(&) {} }`, `:root { *:not(&) {} }`)
// - When the outer rule targets root (`body`/`html`/`:root`), also rejects nested
//   `&` followed by `+`/`~` (blocks `:root { & + * {} }`).
function hasUnsafeNestedNesting(
  block: CssToken[],
  outerTargetsRoot: boolean,
): boolean {
  let parenDepth = 0;
  let bracketDepth = 0;
  let compoundHasAmp = false;
  let atSelectorStart = true;

  for (let i = 0; i < block.length; i++) {
    const tok = block[i];
    if (tok.kind === "lbracket") {
      bracketDepth++;
      atSelectorStart = false;
      continue;
    }
    if (tok.kind === "rbracket") {
      if (bracketDepth > 0) bracketDepth--;
      atSelectorStart = false;
      continue;
    }
    if (tok.kind === "lparen" || tok.kind === "function") {
      parenDepth++;
      atSelectorStart = false;
      continue;
    }
    if (tok.kind === "rparen") {
      if (parenDepth > 0) parenDepth--;
      atSelectorStart = false;
      continue;
    }
    if (tok.kind === "whitespace") {
      continue;
    }
    if (bracketDepth === 0) {
      if (tok.kind === "other" && tok.raw === "&") {
        if (parenDepth > 0) {
          return true;
        }
        compoundHasAmp = true;
        atSelectorStart = false;
        continue;
      }
      if (outerTargetsRoot && parenDepth === 0) {
        if (tok.kind === "other" && (tok.raw === "+" || tok.raw === "~")) {
          if (compoundHasAmp || atSelectorStart) {
            return true;
          }
          compoundHasAmp = false;
          atSelectorStart = false;
        } else if (
          tok.kind === "comma" ||
          tok.kind === "semicolon" ||
          tok.kind === "lbrace" ||
          tok.kind === "rbrace"
        ) {
          compoundHasAmp = false;
          atSelectorStart = true;
        } else if (tok.kind === "other" && tok.raw === ">") {
          compoundHasAmp = false;
          atSelectorStart = false;
        } else {
          atSelectorStart = false;
        }
      }
    }
  }
  return false;
}

function parseCSSRuleList(
  tokens: CssToken[],
  start: number,
  end: number,
  depth: number,
): CssRule[] {
  if (depth > MAX_CSS_NESTING_DEPTH) return [];
  const rules: CssRule[] = [];
  let i = start;
  while (i < end) {
    const tok = tokens[i];
    switch (tok.kind) {
      case "whitespace":
      case "semicolon":
      case "cdo":
      case "cdc":
      case "rbrace":
      case "rparen":
      case "rbracket":
        i++;
        break;
      case "at-keyword": {
        const [rule, next] = parseCSSAtRule(tokens, i, end, depth);
        i = next;
        if (rule) rules.push(rule);
        break;
      }
      default: {
        const [rule, next] = parseCSSQualifiedRule(tokens, i, end, depth);
        i = next;
        if (rule) rules.push(rule);
        break;
      }
    }
  }
  return rules;
}

function parseCSSAtRule(
  tokens: CssToken[],
  start: number,
  end: number,
  depth: number,
): [CssRule | null, number] {
  const atName = tokens[start].decoded ?? "";
  let i = start + 1;
  const preludeStart = i;
  let parenDepth = 0;
  let bracketDepth = 0;

  while (i < end) {
    const tok = tokens[i];
    switch (tok.kind) {
      case "lparen":
      case "function":
        parenDepth++;
        break;
      case "rparen":
        if (parenDepth > 0) parenDepth--;
        break;
      case "lbracket":
        bracketDepth++;
        break;
      case "rbracket":
        if (bracketDepth > 0) bracketDepth--;
        break;
      case "semicolon":
        if (parenDepth === 0 && bracketDepth === 0) {
          // Drop all statement at-rules (@import, @charset, @namespace, etc.).
          return [null, i + 1];
        }
        break;
      case "lbrace":
        if (parenDepth === 0 && bracketDepth === 0) {
          const closeIdx = findMatchingRBrace(tokens, i, end);
          if (closeIdx < 0) {
            return [null, end];
          }
          const prelude = trimWhitespaceTokens(tokens.slice(preludeStart, i));
          const next = closeIdx + 1;

          if (!validateTokenSlice(prelude, false, depth)) {
            return [null, next];
          }

          if (CONDITIONAL_GROUP_AT_RULES.has(atName)) {
            if (atName !== "starting-style" && prelude.length === 0) {
              return [null, next];
            }
            const children = parseCSSRuleList(
              tokens,
              i + 1,
              closeIdx,
              depth + 1,
            );
            if (children.length === 0) {
              return [null, next];
            }
            return [
              { kind: "conditional-at", atName, prelude, children },
              next,
            ];
          }

          return [null, next];
        }
        break;
      case "rbrace":
        if (parenDepth === 0 && bracketDepth === 0) {
          return [null, i + 1];
        }
        break;
    }
    i++;
  }
  return [null, end];
}

function parseCSSQualifiedRule(
  tokens: CssToken[],
  start: number,
  end: number,
  depth: number,
): [CssRule | null, number] {
  let i = start;
  let parenDepth = 0;
  let bracketDepth = 0;

  while (i < end) {
    const tok = tokens[i];
    switch (tok.kind) {
      case "lparen":
      case "function":
        parenDepth++;
        break;
      case "rparen":
        if (parenDepth > 0) parenDepth--;
        else return [null, i + 1];
        break;
      case "lbracket":
        bracketDepth++;
        break;
      case "rbracket":
        if (bracketDepth > 0) bracketDepth--;
        else return [null, i + 1];
        break;
      case "semicolon":
        if (parenDepth === 0 && bracketDepth === 0) {
          return [null, i + 1];
        }
        break;
      case "rbrace":
        if (parenDepth === 0 && bracketDepth === 0) {
          return [null, i + 1];
        }
        break;
      case "lbrace":
        if (parenDepth === 0 && bracketDepth === 0) {
          const closeIdx = findMatchingRBrace(tokens, i, end);
          if (closeIdx < 0) {
            return [null, end];
          }
          const prelude = trimWhitespaceTokens(tokens.slice(start, i));
          const block = tokens.slice(i + 1, closeIdx);
          const next = closeIdx + 1;

          if (
            prelude.length === 0 ||
            !validateTokenSlice(prelude, false, depth)
          ) {
            return [null, next];
          }
          const analysis = analyzeTopLevelPrelude(prelude);
          if (analysis.unsafe) {
            return [null, next];
          }
          if (!validateTokenSlice(block, true, depth + 1)) {
            return [null, next];
          }
          if (hasUnsafeNestedNesting(block, analysis.targetsRoot)) {
            return [null, next];
          }
          return [{ kind: "qualified", prelude, block }, next];
        }
        break;
    }
    i++;
  }
  return [null, end];
}

function serializeTokens(tokens: CssToken[]): string {
  let out = "";
  for (let i = 0; i < tokens.length; i++) {
    out += tokens[i].raw;
  }
  return out;
}

// Rewrites standalone `body`, `html`, `:root`, and `:scope` selector tokens
// at parenDepth === 0 and bracketDepth === 0 inside a qualified rule's prelude
// without touching strings, attribute values, class/ID names, functional
// arguments (like `::part(body)` or `:lang(body)`), or declaration values.
function serializeRewrittenSelector(
  prelude: CssToken[],
  rootReplacement: string,
): string {
  let out = "";
  let bracketDepth = 0;
  let parenDepth = 0;
  let prevSig: CssToken | null = null;

  for (let i = 0; i < prelude.length; i++) {
    const tok = prelude[i];
    if (tok.kind === "lbracket") {
      bracketDepth++;
      out += tok.raw;
      prevSig = tok;
      continue;
    }
    if (tok.kind === "rbracket") {
      if (bracketDepth > 0) bracketDepth--;
      out += tok.raw;
      prevSig = tok;
      continue;
    }
    if (tok.kind === "lparen" || tok.kind === "function") {
      parenDepth++;
      out += tok.raw;
      prevSig = tok;
      continue;
    }
    if (tok.kind === "rparen") {
      if (parenDepth > 0) parenDepth--;
      out += tok.raw;
      prevSig = tok;
      continue;
    }
    if (tok.kind === "whitespace") {
      out += tok.raw;
      continue;
    }

    if (bracketDepth === 0 && parenDepth === 0) {
      if (isRootPseudoAt(prelude, i, prevSig)) {
        out += rootReplacement;
        prevSig = prelude[i + 1];
        i++;
        continue;
      }
      if (isRootTypeIdent(tok, prevSig)) {
        out += rootReplacement;
        prevSig = tok;
        continue;
      }
    }

    out += tok.raw;
    prevSig = tok;
  }

  return out;
}

function serializeRules(rules: CssRule[], rootReplacement: string): string {
  const parts: string[] = [];
  for (const r of rules) {
    if (r.kind === "qualified") {
      const sel = serializeRewrittenSelector(r.prelude, rootReplacement);
      parts.push(`${sel} {${serializeTokens(r.block)}}`);
    } else if (r.kind === "conditional-at") {
      const inner = serializeRules(r.children, rootReplacement);
      if (inner) {
        const indented = inner
          .split("\n")
          .map((line) => `  ${line}`)
          .join("\n");
        const pre =
          r.prelude.length > 0 ? ` ${serializeTokens(r.prelude)}` : "";
        parts.push(`@${r.atName}${pre} {\n${indented}\n}`);
      }
    }
  }
  return parts.join("\n");
}

// Escape HTML comment and style-close sequences WITHOUT deleting characters
// (deleting post-lexing can corrupt CSS escapes like `"\-->"` or re-synthesize `</style>`).
function escapeStyleBreakout(css: string): string {
  return css
    .replace(/<!--/g, "<\\!--")
    .replace(/--(!?)>/g, "--$1\\>")
    .replace(/<\s*\/\s*style/gi, "<\\/style");
}

/**
 * Parses and structurally validates author dashboard CSS, drops disallowed
 * at-rules (including `@import` rather than hoisting it), rewrites root
 * selectors (`body`, `html`, `:root`) at the AST level, and emits strictly
 * balanced rules wrapped inside `@scope (.scopeClass)` with a CSS nesting
 * fallback.
 */
export function scopeDashboardCSS(rawCSS: string, scopeClass: string): string {
  if (!rawCSS || !VALID_SCOPE_CLASS.test(scopeClass)) return "";

  const tokens = tokenizeCSS(rawCSS);
  const rules = parseCSSRuleList(tokens, 0, tokens.length, 0);
  if (rules.length === 0) return "";

  const scopedBody = escapeStyleBreakout(serializeRules(rules, ":scope"));
  const nestingBody = escapeStyleBreakout(serializeRules(rules, "&"));
  if (!scopedBody || !nestingBody) return "";

  return `@supports (@scope (div) {}) {
  @scope (.${scopeClass}) {
${scopedBody}
  }
}
@supports not (@scope (div) {}) {
  .${scopeClass} {
${nestingBody}
  }
}`;
}
