// SPDX-License-Identifier: MPL-2.0

package core

import (
	"errors"
	"shaper/server/util"
	"strings"
)

// ErrDynamicDownloadPDFID is returned when a DOWNLOAD_PDF query specifies a
// custom target dashboard ID column (::ID) that is not a static string literal.
// Disallowing dynamic target IDs prevents viewer-controlled inputs/variables
// from turning a shared dashboard's PDF download link into an arbitrary
// cross-dashboard export.
var ErrDynamicDownloadPDFID = errors.New("custom dashboard ID for DOWNLOAD_PDF must be a static string literal")

// extractStaticDownloadPDFID verifies that sqlString is a single simple SELECT
// statement (optionally preceded by WITH CTEs) without set operations
// (UNION/INTERSECT/EXCEPT), and that the projection item at idColIndex is
// strictly a static single-quoted string literal cast to ID
// (e.g. 'abc'::ID, CAST('abc' AS ID), TRY_CAST('abc' AS ID), with optional
// parentheses and optional column alias).
//
// It returns the unescaped static dashboard ID literal or ErrDynamicDownloadPDFID.
func extractStaticDownloadPDFID(sqlString string, idColIndex int, expectedColCount int) (string, error) {
	cleaned := strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(util.StripSQLComments(sqlString)))
	for strings.HasSuffix(cleaned, ";") {
		cleaned = strings.TrimSpace(strings.TrimSuffix(cleaned, ";"))
	}
	if cleaned == "" {
		return "", ErrDynamicDownloadPDFID
	}

	// Unwrap optional WITH CTE prefix and matching outer parentheses in linear time.
	// Anything trailing a closing ')' (such as UNION / INTERSECT / EXCEPT) is rejected.
	for iter := 0; iter < 64; iter++ {
		cleaned = strings.TrimSpace(cleaned)
		if strings.HasPrefix(cleaned, "(") {
			unwrapped, ok := unwrapLeadingParens(cleaned, true)
			if !ok || unwrapped == "" {
				return "", ErrDynamicDownloadPDFID
			}
			cleaned = unwrapped
			continue
		}
		if matchesPrefix(cleaned, []string{"WITH"}) {
			remaining, _, err := splitWithStatement(cleaned)
			if err != nil {
				return "", ErrDynamicDownloadPDFID
			}
			cleaned = strings.TrimSpace(remaining)
			continue
		}
		break
	}
	if strings.HasPrefix(cleaned, "(") || matchesPrefix(cleaned, []string{"WITH"}) {
		return "", ErrDynamicDownloadPDFID
	}

	if !matchesPrefix(cleaned, []string{"SELECT"}) {
		return "", ErrDynamicDownloadPDFID
	}

	pos := skipSpaces(cleaned, len("SELECT"))
	if kw, next := readSQLWordAt(cleaned, pos); strings.EqualFold(kw, "ALL") && next < len(cleaned) && isSpace(cleaned[next]) {
		pos = skipSpaces(cleaned, next)
	} else if strings.EqualFold(kw, "DISTINCT") && next < len(cleaned) && (isSpace(cleaned[next]) || cleaned[next] == '(' || cleaned[next] == '\'' || cleaned[next] == '"') {
		pos = skipSpaces(cleaned, next)
		if kw2, next2 := readSQLWordAt(cleaned, pos); strings.EqualFold(kw2, "ON") {
			pos2 := skipSpaces(cleaned, next2)
			if pos2 < len(cleaned) && cleaned[pos2] == '(' {
				endParen, err := findClosingParen(cleaned, pos2)
				if err != nil {
					return "", ErrDynamicDownloadPDFID
				}
				pos = skipSpaces(cleaned, endParen+1)
			}
		}
	}

	items, remainder, err := splitSelectProjections(cleaned, pos)
	if err != nil {
		return "", err
	}
	if hasTopLevelSetOperator(remainder) {
		return "", ErrDynamicDownloadPDFID
	}
	if expectedColCount > 0 && len(items) != expectedColCount {
		return "", ErrDynamicDownloadPDFID
	}
	if idColIndex < 0 || idColIndex >= len(items) {
		return "", ErrDynamicDownloadPDFID
	}
	for i := range items {
		if i == idColIndex {
			continue
		}
		if hasMultiColumnExpansion(items[i]) {
			return "", ErrDynamicDownloadPDFID
		}
	}

	id, ok := parseStaticIDProjection(items[idColIndex])
	if !ok {
		return "", ErrDynamicDownloadPDFID
	}
	return id, nil
}

func skipSpaces(s string, pos int) int {
	for pos < len(s) && isSpace(s[pos]) {
		pos++
	}
	return pos
}

func isSQLWordStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c >= 0x80
}

func isSQLWordPart(c byte) bool {
	return isSQLWordStart(c) || (c >= '0' && c <= '9') || c == '$'
}

func readSQLWordAt(s string, pos int) (string, int) {
	if pos >= len(s) || !isSQLWordStart(s[pos]) {
		return "", pos
	}
	end := pos + 1
	for end < len(s) && isSQLWordPart(s[end]) {
		end++
	}
	return s[pos:end], end
}

func skipSQLNumber(s string, pos int) int {
	i := pos
	for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || s[i] == '_') {
		i++
	}
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || s[i] == '_') {
			i++
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		j := i + 1
		if j < len(s) && (s[j] == '+' || s[j] == '-') {
			j++
		}
		if j < len(s) && s[j] >= '0' && s[j] <= '9' {
			i = j + 1
			for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || s[i] == '_') {
				i++
			}
		}
	}
	return i
}

func isSelectListTerminator(upperWord string) bool {
	switch upperWord {
	case "FROM", "WHERE", "GROUP", "HAVING", "WINDOW", "QUALIFY",
		"ORDER", "LIMIT", "OFFSET", "FETCH", "UNION", "INTERSECT",
		"EXCEPT":
		return true
	default:
		return false
	}
}

func splitSelectProjections(sql string, start int) ([]string, string, error) {
	depth := 0
	itemStart := start
	prevWordWasAS := false
	prevWasDot := false
	// Tracks `IS [NOT] DISTINCT` (0 = none, 1 = after IS / IS NOT, 2 = after DISTINCT)
	// so `FROM` in `expr IS [NOT] DISTINCT FROM expr` does not terminate the SELECT list.
	distinctSeq := 0
	var items []string

	for i := start; i < len(sql); i++ {
		if kind, end, closed := util.SQLQuotedSpan(sql, i); kind != util.SQLQuoteNone {
			if !closed {
				return nil, "", ErrDynamicDownloadPDFID
			}
			prevWordWasAS = false
			prevWasDot = false
			distinctSeq = 0
			i = end - 1
			continue
		}
		if end := util.SQLBlockCommentEnd(sql, i); end != i {
			i = end - 1
			continue
		}
		if end := util.SQLLineCommentEnd(sql, i); end != i {
			i = end - 1
			continue
		}
		c := sql[i]
		if c == '(' || c == '[' || c == '{' {
			depth++
			prevWordWasAS = false
			prevWasDot = false
			distinctSeq = 0
			continue
		}
		if c == ')' || c == ']' || c == '}' {
			depth--
			if depth < 0 {
				return nil, "", ErrDynamicDownloadPDFID
			}
			prevWordWasAS = false
			prevWasDot = false
			distinctSeq = 0
			continue
		}
		if depth != 0 {
			continue
		}
		if c == ',' {
			items = append(items, strings.TrimSpace(sql[itemStart:i]))
			itemStart = i + 1
			prevWordWasAS = false
			prevWasDot = false
			distinctSeq = 0
			continue
		}
		if c >= '0' && c <= '9' {
			end := skipSQLNumber(sql, i)
			prevWordWasAS = false
			prevWasDot = false
			distinctSeq = 0
			i = end - 1
			continue
		}
		if isSQLWordStart(c) {
			word, end := readSQLWordAt(sql, i)
			upperWord := strings.ToUpper(word)
			isDistinctFrom := upperWord == "FROM" && distinctSeq == 2
			if !prevWordWasAS && !prevWasDot && !isDistinctFrom && isSelectListTerminator(upperWord) {
				last := strings.TrimSpace(sql[itemStart:i])
				if last != "" {
					items = append(items, last)
				}
				return items, sql[i:], nil
			}
			switch {
			case upperWord == "IS":
				distinctSeq = 1
			case distinctSeq == 1 && upperWord == "NOT":
				distinctSeq = 1
			case distinctSeq == 1 && upperWord == "DISTINCT":
				distinctSeq = 2
			default:
				distinctSeq = 0
			}
			prevWordWasAS = (upperWord == "AS")
			prevWasDot = false
			i = end - 1
			continue
		}
		if !isSpace(c) {
			prevWordWasAS = false
			prevWasDot = (c == '.')
			distinctSeq = 0
		}
	}

	if depth != 0 {
		return nil, "", ErrDynamicDownloadPDFID
	}
	last := strings.TrimSpace(sql[itemStart:])
	if last != "" {
		items = append(items, last)
	}
	return items, "", nil
}

func hasTopLevelSetOperator(remainder string) bool {
	if strings.TrimSpace(remainder) == "" {
		return false
	}
	depth := 0
	prevWasDot := false
	prevWasDoubleColon := false
	for i := 0; i < len(remainder); i++ {
		if kind, end, closed := util.SQLQuotedSpan(remainder, i); kind != util.SQLQuoteNone {
			if !closed {
				return true
			}
			prevWasDot = false
			prevWasDoubleColon = false
			i = end - 1
			continue
		}
		if end := util.SQLBlockCommentEnd(remainder, i); end != i {
			i = end - 1
			continue
		}
		if end := util.SQLLineCommentEnd(remainder, i); end != i {
			i = end - 1
			continue
		}
		c := remainder[i]
		if c == '(' || c == '[' || c == '{' {
			depth++
			prevWasDot = false
			prevWasDoubleColon = false
			continue
		}
		if c == ')' || c == ']' || c == '}' {
			depth--
			if depth < 0 {
				return true
			}
			prevWasDot = false
			prevWasDoubleColon = false
			continue
		}
		if depth != 0 {
			continue
		}
		if c >= '0' && c <= '9' {
			end := skipSQLNumber(remainder, i)
			prevWasDot = false
			prevWasDoubleColon = false
			i = end - 1
			continue
		}
		if c == ':' && i+1 < len(remainder) && remainder[i+1] == ':' {
			prevWasDot = false
			prevWasDoubleColon = true
			i++
			continue
		}
		if isSQLWordStart(c) {
			word, end := readSQLWordAt(remainder, i)
			if !prevWasDot && !prevWasDoubleColon {
				switch strings.ToUpper(word) {
				case "UNION", "INTERSECT", "EXCEPT":
					return true
				}
			}
			prevWasDot = false
			prevWasDoubleColon = false
			i = end - 1
			continue
		}
		if !isSpace(c) {
			prevWasDot = (c == '.')
			prevWasDoubleColon = false
		}
	}
	return depth != 0
}

// hasMultiColumnExpansion conservatively detects SELECT items that may expand
// to 0 or >1 output columns (star expressions, COLUMNS(...), UNNEST(...)).
func hasMultiColumnExpansion(item string) bool {
	depth := 0
	prevNonSpace := byte(0)
	for i := 0; i < len(item); i++ {
		if kind, end, closed := util.SQLQuotedSpan(item, i); kind != util.SQLQuoteNone {
			if !closed {
				return true
			}
			if kind == util.SQLQuoteDouble {
				inner := strings.ReplaceAll(item[i+1:end-1], `""`, `"`)
				upper := strings.ToUpper(inner)
				if upper == "COLUMNS" || upper == "UNNEST" {
					next := skipSpaces(item, end)
					if next < len(item) && item[next] == '(' {
						return true
					}
				}
			}
			prevNonSpace = '"'
			i = end - 1
			continue
		}
		if end := util.SQLBlockCommentEnd(item, i); end != i {
			i = end - 1
			continue
		}
		if end := util.SQLLineCommentEnd(item, i); end != i {
			i = end - 1
			continue
		}
		c := item[i]
		if c == '(' || c == '[' || c == '{' {
			depth++
			prevNonSpace = c
			continue
		}
		if c == ')' || c == ']' || c == '}' {
			depth--
			if depth < 0 {
				return true
			}
			prevNonSpace = c
			continue
		}
		if depth == 0 && c == '*' {
			// Bare `*` (at start of item) or qualified `tbl.*` (after `.`).
			if prevNonSpace == 0 || prevNonSpace == '.' {
				return true
			}
		}
		if isSQLWordStart(c) {
			word, end := readSQLWordAt(item, i)
			upper := strings.ToUpper(word)
			if upper == "COLUMNS" || upper == "UNNEST" {
				next := skipSpaces(item, end)
				if next < len(item) && item[next] == '(' {
					return true
				}
			}
			prevNonSpace = 'a'
			i = end - 1
			continue
		}
		if !isSpace(c) {
			prevNonSpace = c
		}
	}
	return depth != 0
}

type idTokenKind int

const (
	idTokString idTokenKind = iota
	idTokWord
	idTokQuotedIdent
	idTokDoubleColon
	idTokLParen
	idTokRParen
	idTokColon
)

type idExprToken struct {
	kind idTokenKind
	val  string
}

func tokenizeStaticIDExpr(s string) ([]idExprToken, bool) {
	var tokens []idExprToken
	for i := 0; i < len(s); {
		c := s[i]
		if isSpace(c) {
			i++
			continue
		}
		if c == '(' {
			tokens = append(tokens, idExprToken{kind: idTokLParen, val: "("})
			i++
			continue
		}
		if c == ')' {
			tokens = append(tokens, idExprToken{kind: idTokRParen, val: ")"})
			i++
			continue
		}
		if c == ':' {
			if i+1 < len(s) && s[i+1] == ':' {
				tokens = append(tokens, idExprToken{kind: idTokDoubleColon, val: "::"})
				i += 2
				continue
			}
			// Single colon: only valid as a DuckDB prefix alias (`"#id": 'abc'`),
			// which parseStaticIDProjection checks positionally.
			tokens = append(tokens, idExprToken{kind: idTokColon, val: ":"})
			i++
			continue
		}
		if c == '\'' {
			// Reject DuckDB E'...' escape strings to avoid escape-sequence ambiguity.
			if i > 0 && (s[i-1] == 'E' || s[i-1] == 'e') {
				return nil, false
			}
			var sb strings.Builder
			j := i + 1
			closed := false
			for j < len(s) {
				if s[j] == '\'' {
					if j+1 < len(s) && s[j+1] == '\'' {
						sb.WriteByte('\'')
						j += 2
						continue
					}
					closed = true
					j++
					break
				}
				sb.WriteByte(s[j])
				j++
			}
			if !closed {
				return nil, false
			}
			tokens = append(tokens, idExprToken{kind: idTokString, val: sb.String()})
			i = j
			continue
		}
		if c == '"' {
			var sb strings.Builder
			j := i + 1
			closed := false
			for j < len(s) {
				if s[j] == '"' {
					if j+1 < len(s) && s[j+1] == '"' {
						sb.WriteByte('"')
						j += 2
						continue
					}
					closed = true
					j++
					break
				}
				sb.WriteByte(s[j])
				j++
			}
			if !closed {
				return nil, false
			}
			tokens = append(tokens, idExprToken{kind: idTokQuotedIdent, val: sb.String()})
			i = j
			continue
		}
		if isSQLWordStart(c) {
			word, end := readSQLWordAt(s, i)
			tokens = append(tokens, idExprToken{kind: idTokWord, val: word})
			i = end
			continue
		}
		return nil, false
	}
	return tokens, true
}

func matchingTokenRParen(tokens []idExprToken, start int) int {
	if start < 0 || start >= len(tokens) || tokens[start].kind != idTokLParen {
		return -1
	}
	depth := 0
	for i := start; i < len(tokens); i++ {
		if tokens[i].kind == idTokLParen {
			depth++
		} else if tokens[i].kind == idTokRParen {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func unwrapTokenParens(tokens []idExprToken) []idExprToken {
	for len(tokens) >= 2 && tokens[0].kind == idTokLParen && matchingTokenRParen(tokens, 0) == len(tokens)-1 {
		tokens = tokens[1 : len(tokens)-1]
	}
	return tokens
}

func isIdentToken(tok idExprToken) bool {
	return tok.kind == idTokWord || tok.kind == idTokQuotedIdent
}

func isIDTypeToken(tok idExprToken) bool {
	return isIdentToken(tok) && strings.EqualFold(tok.val, "ID")
}

func parseStaticIDProjection(expr string) (string, bool) {
	tokens, ok := tokenizeStaticIDExpr(expr)
	if !ok || len(tokens) == 0 {
		return "", false
	}

	var alias string
	hasAlias := false

	// Strip optional DuckDB prefix alias (`<ident>: <expr>`).
	if len(tokens) >= 3 && isIdentToken(tokens[0]) && tokens[1].kind == idTokColon {
		alias = tokens[0].val
		hasAlias = true
		tokens = tokens[2:]
	}
	// A single colon anywhere else is not part of a static ID expression.
	for _, tok := range tokens {
		if tok.kind == idTokColon {
			return "", false
		}
	}

	// Strip optional trailing column alias (`... AS <ident|'alias'>` or `... <ident>`).
	// Prefix and trailing aliases cannot be combined.
	if !hasAlias {
		if len(tokens) >= 2 && (isIdentToken(tokens[len(tokens)-1]) || tokens[len(tokens)-1].kind == idTokString) &&
			tokens[len(tokens)-2].kind == idTokWord && strings.EqualFold(tokens[len(tokens)-2].val, "AS") {
			alias = tokens[len(tokens)-1].val
			hasAlias = true
			tokens = tokens[:len(tokens)-2]
		} else if len(tokens) >= 2 && isIdentToken(tokens[len(tokens)-1]) {
			if tokens[len(tokens)-2].kind == idTokRParen || tokens[len(tokens)-2].kind == idTokString {
				alias = tokens[len(tokens)-1].val
				hasAlias = true
				tokens = tokens[:len(tokens)-1]
			} else if len(tokens) >= 3 && isIDTypeToken(tokens[len(tokens)-2]) && tokens[len(tokens)-3].kind == idTokDoubleColon {
				alias = tokens[len(tokens)-1].val
				hasAlias = true
				tokens = tokens[:len(tokens)-1]
			}
		}
	}

	if hasAlias {
		canon, _, _, _, isTag, err := parseColumnTagName(alias)
		if err == nil && isTag && canon == "ID" {
			// Column-name tag syntax: `'abc' AS "#id"` (optionally parenthesized).
			inner := unwrapTokenParens(tokens)
			if len(inner) == 1 && inner[0].kind == idTokString {
				return inner[0].val, true
			}
			return "", false
		}
	}

	return parseStaticIDCast(tokens)
}

func parseStaticIDCast(tokens []idExprToken) (string, bool) {
	tokens = unwrapTokenParens(tokens)
	if len(tokens) == 0 {
		return "", false
	}

	// Form 1: <string-literal>::ID
	if len(tokens) >= 3 &&
		tokens[len(tokens)-2].kind == idTokDoubleColon &&
		isIDTypeToken(tokens[len(tokens)-1]) {
		inner := unwrapTokenParens(tokens[:len(tokens)-2])
		if len(inner) == 1 && inner[0].kind == idTokString {
			return inner[0].val, true
		}
		return "", false
	}

	// Form 2: CAST(<string-literal> AS ID) or TRY_CAST(<string-literal> AS ID)
	if len(tokens) >= 6 &&
		tokens[0].kind == idTokWord &&
		(strings.EqualFold(tokens[0].val, "CAST") || strings.EqualFold(tokens[0].val, "TRY_CAST")) &&
		tokens[1].kind == idTokLParen &&
		matchingTokenRParen(tokens, 1) == len(tokens)-1 {
		body := tokens[2 : len(tokens)-1]
		if len(body) >= 3 &&
			body[len(body)-2].kind == idTokWord &&
			strings.EqualFold(body[len(body)-2].val, "AS") &&
			isIDTypeToken(body[len(body)-1]) {
			inner := unwrapTokenParens(body[:len(body)-2])
			if len(inner) == 1 && inner[0].kind == idTokString {
				return inner[0].val, true
			}
		}
		return "", false
	}

	return "", false
}
