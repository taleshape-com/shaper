// SPDX-License-Identifier: MPL-2.0

package core

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxCSSNestingDepth = 16

type cssTokKind int

const (
	cssTokWhitespace cssTokKind = iota
	cssTokIdent
	cssTokFunction // raw ends with '('
	cssTokAtKeyword
	cssTokHash
	cssTokNumber
	cssTokPercentage
	cssTokDimension
	cssTokString
	cssTokBadString
	cssTokURL
	cssTokBadURL
	cssTokLBrace
	cssTokRBrace
	cssTokLParen
	cssTokRParen
	cssTokLBracket
	cssTokRBracket
	cssTokSemicolon
	cssTokColon
	cssTokComma
	cssTokCDO // <!--
	cssTokCDC // -->
	cssTokOther
)

type cssToken struct {
	kind    cssTokKind
	raw     string
	decoded string // decoded identifier for AtKeyword / Ident / Function
}

// sanitizeCSS parses and structurally validates dashboard author CSS,
// dropping disallowed at-rules (such as @import, @charset, @namespace, @page,
// @property, @scope, @font-face, @layer, @keyframes) and any malformed or
// unbalanced rules so author CSS cannot escape its scoping wrapper or break
// out of an inline <style> tag.
func sanitizeCSS(css string) string {
	if strings.TrimSpace(css) == "" {
		return ""
	}
	tokens := tokenizeCSS(css)
	rules := parseCSSRuleList(tokens, 0, len(tokens), 0)
	if len(rules) == 0 {
		return ""
	}
	var parts []string
	for _, r := range rules {
		if s := serializeCSSRule(r); s != "" {
			parts = append(parts, s)
		}
	}
	out := strings.Join(parts, "\n")
	return escapeStyleBreakout(out)
}

// escapeStyleBreakout escapes HTML comment/style-end sequences WITHOUT deleting
// characters (deleting post-lexing can corrupt CSS escapes like `"\-->"` into
// unclosed quotes or re-synthesize `</style>`). closeStyleTagRegex runs last.
func escapeStyleBreakout(s string) string {
	s = strings.ReplaceAll(s, "<!--", `<\!--`)
	s = strings.ReplaceAll(s, "-->", `--\>`)
	s = strings.ReplaceAll(s, "--!>", `--!\>`)
	s = closeStyleTagRegex.ReplaceAllString(s, `<\/style`)
	return s
}

func asciiLower(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			sb.WriteByte(c + ('a' - 'A'))
		} else {
			sb.WriteByte(c)
		}
	}
	return sb.String()
}

func preprocessCSS(input string) string {
	// CSS Syntax Level 3 §3.3: normalize CRLF/CR/FF to LF and strip NUL bytes.
	var sb strings.Builder
	sb.Grow(len(input))
	for i := 0; i < len(input); i++ {
		c := input[i]
		if c == 0 {
			continue
		}
		if c == '\r' {
			if i+1 < len(input) && input[i+1] == '\n' {
				i++
			}
			sb.WriteByte('\n')
			continue
		}
		if c == '\f' {
			sb.WriteByte('\n')
			continue
		}
		sb.WriteByte(c)
	}
	return sb.String()
}

func isCSSWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n'
}

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isCSSNameStart(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	c := s[i]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c >= 0x80
}

func isCSSNameChar(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	c := s[i]
	return isCSSNameStart(s, i) || isDigit(c) || c == '-'
}

func isCSSValidEscape(s string, i int) bool {
	if i+1 >= len(s) || s[i] != '\\' {
		return false
	}
	return s[i+1] != '\n'
}

func startsCSSIdent(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	c := s[i]
	if c == '-' {
		if i+1 >= len(s) {
			return false
		}
		return isCSSNameStart(s, i+1) || s[i+1] == '-' || isCSSValidEscape(s, i+1)
	}
	if isCSSNameStart(s, i) {
		return true
	}
	return isCSSValidEscape(s, i)
}

// startsCSSNumber implements CSS Syntax Level 3 §4.3.10.
func startsCSSNumber(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	c := s[i]
	if c == '+' || c == '-' {
		if i+1 >= len(s) {
			return false
		}
		if isDigit(s[i+1]) {
			return true
		}
		return s[i+1] == '.' && i+2 < len(s) && isDigit(s[i+2])
	}
	if c == '.' {
		return i+1 < len(s) && isDigit(s[i+1])
	}
	return isDigit(c)
}

// consumeCSSNumber implements CSS Syntax Level 3 §4.3.12.
func consumeCSSNumber(s string, i int) int {
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	if i+1 < len(s) && s[i] == '.' && isDigit(s[i+1]) {
		i += 2
		for i < len(s) && isDigit(s[i]) {
			i++
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		j := i + 1
		if j < len(s) && (s[j] == '+' || s[j] == '-') {
			j++
		}
		if j < len(s) && isDigit(s[j]) {
			i = j + 1
			for i < len(s) && isDigit(s[i]) {
				i++
			}
		}
	}
	return i
}

// consumeCSSEscape assumes isCSSValidEscape(s, i) is true (s[i] == '\\' and s[i+1] != '\n').
func consumeCSSEscape(s string, i int) (rune, int) {
	j := i + 1
	if j < len(s) && isHexDigit(s[j]) {
		start := j
		for j < len(s) && j-start < 6 && isHexDigit(s[j]) {
			j++
		}
		code, err := strconv.ParseUint(s[start:j], 16, 32)
		if j < len(s) && isCSSWhitespace(s[j]) {
			j++
		}
		if err != nil || code == 0 || code > 0x10FFFF || (code >= 0xD800 && code <= 0xDFFF) {
			return utf8.RuneError, j
		}
		return rune(code), j
	}
	r, size := utf8.DecodeRuneInString(s[j:])
	return r, j + size
}

func consumeCSSIdent(s string, i int) (raw string, decoded string, next int) {
	start := i
	var dec strings.Builder
	for i < len(s) {
		if isCSSNameChar(s, i) {
			r, size := utf8.DecodeRuneInString(s[i:])
			dec.WriteRune(r)
			i += size
		} else if isCSSValidEscape(s, i) {
			r, n := consumeCSSEscape(s, i)
			dec.WriteRune(r)
			i = n
		} else {
			break
		}
	}
	return s[start:i], dec.String(), i
}

func consumeCSSString(s string, i int) (cssToken, int) {
	quote := s[i]
	start := i
	i++
	for i < len(s) {
		c := s[i]
		if c == quote {
			i++
			return cssToken{kind: cssTokString, raw: s[start:i]}, i
		}
		if c == '\n' {
			// Per CSS Syntax Level 3 §4.3.5, unescaped newline ends a string as bad-string-token
			// WITHOUT consuming the newline.
			return cssToken{kind: cssTokBadString, raw: s[start:i]}, i
		}
		if c == '\\' {
			if i+1 >= len(s) {
				i++
				return cssToken{kind: cssTokBadString, raw: s[start:i]}, i
			}
			if s[i+1] == '\n' {
				i += 2 // Escaped newline is valid line continuation in CSS strings
				continue
			}
			_, next := consumeCSSEscape(s, i)
			i = next
			continue
		}
		i++
	}
	// Unclosed string at EOF is treated strictly as bad-string so it cannot swallow outer tokens.
	return cssToken{kind: cssTokBadString, raw: s[start:i]}, i
}

func consumeCSSUnquotedURL(s string, start int, afterOpenParen int) (cssToken, int) {
	i := afterOpenParen
	for i < len(s) && isCSSWhitespace(s[i]) {
		i++
	}
	if i >= len(s) {
		return cssToken{kind: cssTokBadURL, raw: s[start:i]}, i
	}
	bad := false
	for i < len(s) {
		c := s[i]
		if c == ')' {
			i++
			if bad {
				return cssToken{kind: cssTokBadURL, raw: s[start:i]}, i
			}
			return cssToken{kind: cssTokURL, raw: s[start:i]}, i
		}
		if isCSSWhitespace(c) {
			for i < len(s) && isCSSWhitespace(s[i]) {
				i++
			}
			if i < len(s) && s[i] == ')' {
				i++
				if bad {
					return cssToken{kind: cssTokBadURL, raw: s[start:i]}, i
				}
				return cssToken{kind: cssTokURL, raw: s[start:i]}, i
			}
			bad = true
			continue
		}
		if c == '"' || c == '\'' || c == '(' || c <= 0x08 || c == 0x0B || (c >= 0x0E && c <= 0x1F) || c == 0x7F {
			bad = true
			i++
			continue
		}
		if c == '\\' {
			if isCSSValidEscape(s, i) {
				_, next := consumeCSSEscape(s, i)
				i = next
				continue
			}
			bad = true
			i++
			continue
		}
		i++
	}
	return cssToken{kind: cssTokBadURL, raw: s[start:i]}, i
}

func tokenizeCSS(input string) []cssToken {
	s := preprocessCSS(input)
	var tokens []cssToken
	for i := 0; i < len(s); {
		c := s[i]

		// Strip comments completely (replace with single space so adjacent idents don't merge).
		if c == '/' && i+1 < len(s) && s[i+1] == '*' {
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				i = len(s)
			} else {
				i = i + 2 + end + 2
			}
			if len(tokens) == 0 || tokens[len(tokens)-1].kind != cssTokWhitespace {
				tokens = append(tokens, cssToken{kind: cssTokWhitespace, raw: " "})
			}
			continue
		}

		if isCSSWhitespace(c) {
			start := i
			for i < len(s) && isCSSWhitespace(s[i]) {
				i++
			}
			tokens = append(tokens, cssToken{kind: cssTokWhitespace, raw: s[start:i]})
			continue
		}

		if c == '"' || c == '\'' {
			tok, next := consumeCSSString(s, i)
			tokens = append(tokens, tok)
			i = next
			continue
		}

		// CSS Syntax Level 3 §4.3.1: <hash-token> consumes `#` + name-code-point / escape sequence.
		// Must be tokenized so `#url(/*)` is parsed identically to browsers (hash + '(' + comment).
		if c == '#' && (isCSSNameChar(s, i+1) || isCSSValidEscape(s, i+1)) {
			rawIdent, decIdent, next := consumeCSSIdent(s, i+1)
			tokens = append(tokens, cssToken{
				kind:    cssTokHash,
				raw:     "#" + rawIdent,
				decoded: decIdent,
			})
			i = next
			continue
		}

		if c == '<' && strings.HasPrefix(s[i:], "<!--") {
			tokens = append(tokens, cssToken{kind: cssTokCDO, raw: "<!--"})
			i += 4
			continue
		}
		if c == '-' && strings.HasPrefix(s[i:], "-->") {
			tokens = append(tokens, cssToken{kind: cssTokCDC, raw: "-->"})
			i += 3
			continue
		}

		// CSS Syntax Level 3 §4.3.3: <number-token> / <percentage-token> / <dimension-token>.
		// Must be tokenized so `10url(/*)` is parsed identically to browsers (dimension + '(' + comment).
		if startsCSSNumber(s, i) {
			start := i
			numEnd := consumeCSSNumber(s, i)
			if startsCSSIdent(s, numEnd) {
				_, _, unitEnd := consumeCSSIdent(s, numEnd)
				tokens = append(tokens, cssToken{
					kind: cssTokDimension,
					raw:  s[start:unitEnd],
				})
				i = unitEnd
				continue
			}
			if numEnd < len(s) && s[numEnd] == '%' {
				tokens = append(tokens, cssToken{
					kind: cssTokPercentage,
					raw:  s[start : numEnd+1],
				})
				i = numEnd + 1
				continue
			}
			tokens = append(tokens, cssToken{
				kind: cssTokNumber,
				raw:  s[start:numEnd],
			})
			i = numEnd
			continue
		}

		if c == '@' && startsCSSIdent(s, i+1) {
			rawIdent, decIdent, next := consumeCSSIdent(s, i+1)
			tokens = append(tokens, cssToken{
				kind:    cssTokAtKeyword,
				raw:     "@" + rawIdent,
				decoded: asciiLower(decIdent),
			})
			i = next
			continue
		}

		if startsCSSIdent(s, i) {
			start := i
			rawIdent, decIdent, next := consumeCSSIdent(s, i)
			if next < len(s) && s[next] == '(' {
				lowerIdent := asciiLower(decIdent)
				if lowerIdent == "url" {
					// Peek past whitespace: if next char is quote, it's a url("...") function token;
					// otherwise consume as an unquoted CSS url(...) token.
					j := next + 1
					for j < len(s) && isCSSWhitespace(s[j]) {
						j++
					}
					if j < len(s) && (s[j] == '"' || s[j] == '\'') {
						tokens = append(tokens, cssToken{
							kind:    cssTokFunction,
							raw:     rawIdent + "(",
							decoded: "url",
						})
						i = next + 1
						continue
					}
					tok, endURL := consumeCSSUnquotedURL(s, start, next+1)
					tokens = append(tokens, tok)
					i = endURL
					continue
				}
				tokens = append(tokens, cssToken{
					kind:    cssTokFunction,
					raw:     rawIdent + "(",
					decoded: lowerIdent,
				})
				i = next + 1
				continue
			}
			tokens = append(tokens, cssToken{
				kind:    cssTokIdent,
				raw:     rawIdent,
				decoded: decIdent,
			})
			i = next
			continue
		}

		switch c {
		case '{':
			tokens = append(tokens, cssToken{kind: cssTokLBrace, raw: "{"})
		case '}':
			tokens = append(tokens, cssToken{kind: cssTokRBrace, raw: "}"})
		case '(':
			tokens = append(tokens, cssToken{kind: cssTokLParen, raw: "("})
		case ')':
			tokens = append(tokens, cssToken{kind: cssTokRParen, raw: ")"})
		case '[':
			tokens = append(tokens, cssToken{kind: cssTokLBracket, raw: "["})
		case ']':
			tokens = append(tokens, cssToken{kind: cssTokRBracket, raw: "]"})
		case ';':
			tokens = append(tokens, cssToken{kind: cssTokSemicolon, raw: ";"})
		case ':':
			tokens = append(tokens, cssToken{kind: cssTokColon, raw: ":"})
		case ',':
			tokens = append(tokens, cssToken{kind: cssTokComma, raw: ","})
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			tokens = append(tokens, cssToken{kind: cssTokOther, raw: string(r)})
			i += size
			continue
		}
		i++
	}
	return tokens
}

type cssRuleKind int

const (
	cssRuleQualified cssRuleKind = iota
	cssRuleConditionalAt
)

type cssRule struct {
	kind    cssRuleKind
	atName  string
	prelude []cssToken
	block   []cssToken
	child   []cssRule
}

// Only allow genuinely scopable conditional group at-rules inside dashboard CSS.
// Document-global at-rules (@import, @charset, @namespace, @page, @property,
// @scope, @font-face, @layer, @keyframes, etc.) are dropped.
var conditionalGroupAtRules = map[string]bool{
	"media":          true,
	"supports":       true,
	"container":      true,
	"starting-style": true,
}

func trimWhitespaceTokens(toks []cssToken) []cssToken {
	start := 0
	for start < len(toks) && toks[start].kind == cssTokWhitespace {
		start++
	}
	end := len(toks)
	for end > start && toks[end-1].kind == cssTokWhitespace {
		end--
	}
	return toks[start:end]
}

func findMatchingRBrace(tokens []cssToken, openIdx, end int) int {
	depth := 0
	for i := openIdx; i < end; i++ {
		if tokens[i].kind == cssTokLBrace {
			depth++
		} else if tokens[i].kind == cssTokRBrace {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// validateTokenSlice verifies that a slice of tokens has strictly balanced
// (), [], and {} delimiters, no bad-string / bad-url tokens, no CDO/CDC,
// bounded nesting depth, and no disallowed nested at-rules (e.g. @import).
func validateTokenSlice(tokens []cssToken, allowBraces bool, depth int) bool {
	if depth > maxCSSNestingDepth {
		return false
	}
	var stack []cssTokKind
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch tok.kind {
		case cssTokBadString, cssTokBadURL, cssTokCDO, cssTokCDC:
			return false
		case cssTokAtKeyword:
			if !conditionalGroupAtRules[tok.decoded] {
				return false
			}
		case cssTokLParen, cssTokFunction:
			if len(stack)+depth >= maxCSSNestingDepth {
				return false
			}
			stack = append(stack, cssTokRParen)
		case cssTokLBracket:
			if len(stack)+depth >= maxCSSNestingDepth {
				return false
			}
			stack = append(stack, cssTokRBracket)
		case cssTokLBrace:
			if !allowBraces || len(stack)+depth >= maxCSSNestingDepth {
				return false
			}
			stack = append(stack, cssTokRBrace)
		case cssTokRParen, cssTokRBracket, cssTokRBrace:
			if len(stack) == 0 || stack[len(stack)-1] != tok.kind {
				return false
			}
			stack = stack[:len(stack)-1]
		}
	}
	return len(stack) == 0
}

func parseCSSRuleList(tokens []cssToken, start, end, depth int) []cssRule {
	if depth > maxCSSNestingDepth {
		return nil
	}
	var rules []cssRule
	i := start
	for i < end {
		tok := tokens[i]
		switch tok.kind {
		case cssTokWhitespace, cssTokSemicolon, cssTokCDO, cssTokCDC,
			cssTokRBrace, cssTokRParen, cssTokRBracket:
			// Drop stray delimiters/closing braces so they can never escape a wrapper.
			i++
			continue
		case cssTokAtKeyword:
			rule, next, ok := parseCSSAtRule(tokens, i, end, depth)
			i = next
			if ok {
				rules = append(rules, rule)
			}
		default:
			rule, next, ok := parseCSSQualifiedRule(tokens, i, end, depth)
			i = next
			if ok {
				rules = append(rules, rule)
			}
		}
	}
	return rules
}

func parseCSSAtRule(tokens []cssToken, start, end, depth int) (cssRule, int, bool) {
	atName := tokens[start].decoded
	i := start + 1
	preludeStart := i
	parenDepth := 0
	bracketDepth := 0

	for i < end {
		tok := tokens[i]
		switch tok.kind {
		case cssTokLParen, cssTokFunction:
			parenDepth++
		case cssTokRParen:
			if parenDepth > 0 {
				parenDepth--
			}
		case cssTokLBracket:
			bracketDepth++
		case cssTokRBracket:
			if bracketDepth > 0 {
				bracketDepth--
			}
		case cssTokSemicolon:
			if parenDepth == 0 && bracketDepth == 0 {
				// Statement at-rule (@import, @charset, @namespace, etc.): always drop.
				return cssRule{}, i + 1, false
			}
		case cssTokLBrace:
			if parenDepth == 0 && bracketDepth == 0 {
				closeIdx := findMatchingRBrace(tokens, i, end)
				if closeIdx < 0 {
					return cssRule{}, end, false
				}
				prelude := trimWhitespaceTokens(tokens[preludeStart:i])
				next := closeIdx + 1

				if !validateTokenSlice(prelude, false, depth) {
					return cssRule{}, next, false
				}

				if conditionalGroupAtRules[atName] {
					if atName != "starting-style" && len(prelude) == 0 {
						return cssRule{}, next, false
					}
					children := parseCSSRuleList(tokens, i+1, closeIdx, depth+1)
					if len(children) == 0 {
						return cssRule{}, next, false
					}
					return cssRule{
						kind:    cssRuleConditionalAt,
						atName:  atName,
						prelude: prelude,
						child:   children,
					}, next, true
				}

				// Disallowed block at-rule (@page, @property, @scope, @font-face, @keyframes, @layer, etc.): drop.
				return cssRule{}, next, false
			}
		case cssTokRBrace:
			if parenDepth == 0 && bracketDepth == 0 {
				return cssRule{}, i + 1, false
			}
		}
		i++
	}

	return cssRule{}, end, false
}

func parseCSSQualifiedRule(tokens []cssToken, start, end, depth int) (cssRule, int, bool) {
	i := start
	parenDepth := 0
	bracketDepth := 0

	for i < end {
		tok := tokens[i]
		switch tok.kind {
		case cssTokLParen, cssTokFunction:
			parenDepth++
		case cssTokRParen:
			if parenDepth > 0 {
				parenDepth--
			} else {
				return cssRule{}, i + 1, false
			}
		case cssTokLBracket:
			bracketDepth++
		case cssTokRBracket:
			if bracketDepth > 0 {
				bracketDepth--
			} else {
				return cssRule{}, i + 1, false
			}
		case cssTokSemicolon:
			if parenDepth == 0 && bracketDepth == 0 {
				return cssRule{}, i + 1, false
			}
		case cssTokRBrace:
			if parenDepth == 0 && bracketDepth == 0 {
				return cssRule{}, i + 1, false
			}
		case cssTokLBrace:
			if parenDepth == 0 && bracketDepth == 0 {
				closeIdx := findMatchingRBrace(tokens, i, end)
				if closeIdx < 0 {
					return cssRule{}, end, false
				}
				prelude := trimWhitespaceTokens(tokens[start:i])
				blockTokens := tokens[i+1 : closeIdx]
				next := closeIdx + 1

				if len(prelude) == 0 || !validateTokenSlice(prelude, false, depth) {
					return cssRule{}, next, false
				}
				if !validateTokenSlice(blockTokens, true, depth+1) {
					return cssRule{}, next, false
				}
				return cssRule{
					kind:    cssRuleQualified,
					prelude: prelude,
					block:   blockTokens,
				}, next, true
			}
		}
		i++
	}

	return cssRule{}, end, false
}

func serializeTokens(tokens []cssToken) string {
	var sb strings.Builder
	for _, t := range tokens {
		sb.WriteString(t.raw)
	}
	return sb.String()
}

func serializeCSSRule(r cssRule) string {
	switch r.kind {
	case cssRuleQualified:
		return serializeTokens(r.prelude) + " {" + serializeTokens(r.block) + "}"
	case cssRuleConditionalAt:
		var inner []string
		for _, child := range r.child {
			if s := serializeCSSRule(child); s != "" {
				inner = append(inner, "  "+strings.ReplaceAll(s, "\n", "\n  "))
			}
		}
		if len(inner) == 0 {
			return ""
		}
		head := "@" + r.atName
		if len(r.prelude) > 0 {
			head += " " + serializeTokens(r.prelude)
		}
		return head + " {\n" + strings.Join(inner, "\n") + "\n}"
	default:
		return ""
	}
}
