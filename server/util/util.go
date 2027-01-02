// SPDX-License-Identifier: MPL-2.0

package util

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// MaxVariableNameLength is the maximum allowed length for SQL/DuckDB variable names.
	MaxVariableNameLength = 64
	// MaxInputVariableLength is the maximum allowed string length for free-text input variables.
	MaxInputVariableLength = 4096
	// MaxMultiVariableCount is the maximum number of items allowed in a multi-variable array.
	MaxMultiVariableCount = 500
	// MaxMultiVariableItemLength is the maximum string length for each item in a multi-variable array.
	MaxMultiVariableItemLength = 4096
)

var validVariableNameRegex = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// IsValidVariableName checks if a string is a valid SQL/DuckDB variable name
// (alphanumeric and underscore, starting with a letter or underscore, at most MaxVariableNameLength chars).
func IsValidVariableName(name string) bool {
	if len(name) == 0 || len(name) > MaxVariableNameLength {
		return false
	}
	return validVariableNameRegex.MatchString(name)
}


// Human-readable random string
func GenerateRandomString(length int) string {
	const charset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, length)
	max := big.NewInt(int64(len(charset)))
	for i := range b {
		num, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic(fmt.Sprintf("failed to generate random string: %v", err))
		}
		b[i] = charset[num.Int64()]
	}
	return string(b)
}

func EscapeSQLString(str string) string {
	escaped := strings.ReplaceAll(str, "'", "''")
	escaped = strings.ReplaceAll(escaped, "\x00", "") // Remove null bytes
	escaped = strings.ReplaceAll(escaped, "\n", " ")  // Replace newlines
	escaped = strings.ReplaceAll(escaped, "\r", " ")  // Replace carriage returns
	escaped = strings.ReplaceAll(escaped, "\x1a", "") // Remove ctrl+Z
	return escaped
}

func EscapeSQLIdentifier(str string) string {
	escaped := strings.ReplaceAll(str, "\"", "\"\"")
	escaped = strings.ReplaceAll(escaped, "\x00", "") // Remove null bytes
	escaped = strings.ReplaceAll(escaped, "\n", " ")  // Replace newlines
	escaped = strings.ReplaceAll(escaped, "\r", " ")  // Replace carriage returns
	escaped = strings.ReplaceAll(escaped, "\x1a", "") // Remove ctrl+Z
	return escaped
}

// SQLQuoteKind identifies the kind of quoted token found by SQLQuotedSpan.
type SQLQuoteKind int

const (
	SQLQuoteNone SQLQuoteKind = iota
	// SQLQuoteSingle is a '...' string literal, including E'...' escape strings.
	SQLQuoteSingle
	// SQLQuoteDouble is a "..." quoted identifier.
	SQLQuoteDouble
	// SQLQuoteDollar is a $$...$$ or $tag$...$tag$ string literal.
	SQLQuoteDollar
)

func isSQLIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c >= 0x80
}

// IsDuckDBUnicodeSpace reports whether r is one of the exact 18 non-ASCII
// Unicode space characters that DuckDB's Parser::StripUnicodeSpaces rewrites
// to ASCII space (0x20) before lexing (U+00A0, U+2000-U+200B, U+202F, U+205F,
// U+2060, U+3000, U+FEFF). Code points outside this set (such as U+0085,
// U+1680, U+2028, U+2029) are NOT stripped by DuckDB and are treated as
// identifier bytes by DuckDB's lexer, so we must NOT classify them as spaces.
func IsDuckDBUnicodeSpace(r rune) bool {
	if r < 0x80 {
		return false
	}
	switch {
	case r == 0x00A0,
		r >= 0x2000 && r <= 0x200B,
		r == 0x202F,
		r == 0x205F,
		r == 0x2060,
		r == 0x3000,
		r == 0xFEFF:
		return true
	default:
		return false
	}
}

// NormalizeSQLUnicodeSpaces replaces all Unicode space characters that DuckDB's
// parser treats as whitespace with ASCII space (0x20). Callers should use this
// before running Go-side SQL validators/scanners so they agree with DuckDB's
// lexer on whitespace and string-literal boundaries.
func NormalizeSQLUnicodeSpaces(sql string) string {
	hasNonASCII := false
	for i := 0; i < len(sql); i++ {
		if sql[i] >= 0x80 {
			hasNonASCII = true
			break
		}
	}
	if !hasNonASCII {
		return sql
	}
	var sb strings.Builder
	sb.Grow(len(sql))
	for _, r := range sql {
		if IsDuckDBUnicodeSpace(r) {
			sb.WriteByte(' ')
		} else {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// isPrecededBySQLIdentChar reports whether the character immediately before
// sql[pos] is an SQL identifier character (or '$'), accounting for multi-byte
// UTF-8 Unicode spaces that DuckDB rewrites to ASCII space before lexing.
func isPrecededBySQLIdentChar(sql string, pos int) bool {
	if pos <= 0 {
		return false
	}
	prev := sql[pos-1]
	if prev < 0x80 {
		return isSQLIdentChar(prev) || prev == '$'
	}
	r, _ := utf8.DecodeLastRuneInString(sql[:pos])
	if IsDuckDBUnicodeSpace(r) {
		return false
	}
	return true
}

// isEscapeStringQuote reports whether the single quote at sql[i] opens a
// DuckDB E'...' escape string, in which a backslash escapes the next byte.
func isEscapeStringQuote(sql string, i int) bool {
	if i < 1 || (sql[i-1] != 'E' && sql[i-1] != 'e') {
		return false
	}
	return !isPrecededBySQLIdentChar(sql, i-1)
}

// dollarQuoteTag returns the dollar-quote delimiter ($$ or $tag$) starting at
// sql[i], or "" if none starts there. Tags follow DuckDB's lexer: they may not
// start with a digit (so $1 stays a positional parameter) and are case-sensitive.
// A '$' directly after an identifier character is part of the identifier
// (e.g. x$$ is an identifier), not the start of a dollar-quoted string.
func dollarQuoteTag(sql string, i int) string {
	if sql[i] != '$' {
		return ""
	}
	if isPrecededBySQLIdentChar(sql, i) {
		return ""
	}
	j := i + 1
	if j < len(sql) && sql[j] >= '0' && sql[j] <= '9' {
		return ""
	}
	for j < len(sql) && isSQLIdentChar(sql[j]) {
		if sql[j] >= 0x80 {
			r, size := utf8.DecodeRuneInString(sql[j:])
			if IsDuckDBUnicodeSpace(r) {
				break
			}
			j += size
			continue
		}
		j++
	}
	if j < len(sql) && sql[j] == '$' {
		return sql[i : j+1]
	}
	return ""
}

// SQLQuotedSpan reports whether a quoted token starts at sql[i]: a string
// literal ('...', E'...', $tag$...$tag$) or a quoted identifier ("...").
// It returns the kind, the index just past the token and whether the token is
// properly closed. Unclosed tokens extend to the end of the input.
//
// All hand-written SQL scanners must use this so that they agree with DuckDB
// on where literals end. Otherwise a semicolon, comment marker or function
// call inside a literal could be treated as code, or the other way around.
func SQLQuotedSpan(sql string, i int) (kind SQLQuoteKind, end int, closed bool) {
	if i < 0 || i >= len(sql) {
		return SQLQuoteNone, i, false
	}
	switch sql[i] {
	case '\'':
		escape := isEscapeStringQuote(sql, i)
		for j := i + 1; j < len(sql); j++ {
			if escape && sql[j] == '\\' {
				j++
				continue
			}
			if sql[j] == '\'' {
				if j+1 < len(sql) && sql[j+1] == '\'' {
					j++
					continue
				}
				return SQLQuoteSingle, j + 1, true
			}
		}
		return SQLQuoteSingle, len(sql), false
	case '"':
		for j := i + 1; j < len(sql); j++ {
			if sql[j] == '"' {
				if j+1 < len(sql) && sql[j+1] == '"' {
					j++
					continue
				}
				return SQLQuoteDouble, j + 1, true
			}
		}
		return SQLQuoteDouble, len(sql), false
	case '$':
		tag := dollarQuoteTag(sql, i)
		if tag == "" {
			return SQLQuoteNone, i, false
		}
		if rel := strings.Index(sql[i+len(tag):], tag); rel >= 0 {
			return SQLQuoteDollar, i + len(tag) + rel + len(tag), true
		}
		return SQLQuoteDollar, len(sql), false
	}
	return SQLQuoteNone, i, false
}

// SQLBlockCommentEnd returns the index just past the (possibly nested) block
// comment starting at sql[i], or i if no block comment starts there.
func SQLBlockCommentEnd(sql string, i int) int {
	if i < 0 || i+1 >= len(sql) || sql[i] != '/' || sql[i+1] != '*' {
		return i
	}
	depth := 1
	j := i + 2
	for j < len(sql) && depth > 0 {
		if sql[j] == '/' && j+1 < len(sql) && sql[j+1] == '*' {
			depth++
			j += 2
		} else if sql[j] == '*' && j+1 < len(sql) && sql[j+1] == '/' {
			depth--
			j += 2
		} else {
			j++
		}
	}
	return j
}

// SQLLineCommentEnd returns the index just past the body of a -- line comment
// starting at sql[i] (stopping before the terminating \n or \r, or at len(sql)),
// or i if no line comment starts there.
func SQLLineCommentEnd(sql string, i int) int {
	if i < 0 || i+1 >= len(sql) || sql[i] != '-' || sql[i+1] != '-' {
		return i
	}
	j := i + 2
	for j < len(sql) && sql[j] != '\n' && sql[j] != '\r' {
		j++
	}
	return j
}

func StripSQLComments(sql string) string {
	var result strings.Builder
	result.Grow(len(sql))

	for i := 0; i < len(sql); i++ {
		c := sql[i]

		if kind, end, _ := SQLQuotedSpan(sql, i); kind != SQLQuoteNone {
			result.WriteString(sql[i:end])
			i = end - 1
			continue
		}

		if end := SQLBlockCommentEnd(sql, i); end != i {
			result.WriteByte(' ')
			i = end - 1
			continue
		}

		// Line comment: skip to end of line (\n or \r), keeping the line break
		if end := SQLLineCommentEnd(sql, i); end != i {
			i = end - 1
			continue
		}

		result.WriteByte(c)
	}

	return result.String()
}

// Split by ; while ignoring ; inside string literals, quoted identifiers and
// block comments. Expects line comments to be stripped already.
func SplitSQLQueries(sql string) ([]string, error) {
	var queries []string
	var currentQuery strings.Builder
	var lineNum int = 1

	for i := 0; i < len(sql); i++ {
		c := sql[i]

		if kind, end, closed := SQLQuotedSpan(sql, i); kind != SQLQuoteNone {
			if !closed {
				switch kind {
				case SQLQuoteDouble:
					return nil, fmt.Errorf("unclosed double quote starting in line %d", lineNum)
				case SQLQuoteDollar:
					return nil, fmt.Errorf("unclosed dollar-quoted string starting in line %d", lineNum)
				default:
					return nil, fmt.Errorf("unclosed single quote starting in line %d", lineNum)
				}
			}
			currentQuery.WriteString(sql[i:end])
			lineNum += strings.Count(sql[i:end], "\n")
			i = end - 1
			continue
		}

		if end := SQLBlockCommentEnd(sql, i); end != i {
			currentQuery.WriteString(sql[i:end])
			lineNum += strings.Count(sql[i:end], "\n")
			i = end - 1
			continue
		}

		if c == '\n' {
			lineNum++
		}

		currentQuery.WriteByte(c)

		if c == ';' {
			query := strings.TrimSpace(currentQuery.String())
			if len(query) > 0 {
				queries = append(queries, query[:len(query)-1]) // Remove the semicolon
			}
			currentQuery.Reset()
		}
	}

	lastQuery := strings.TrimSpace(currentQuery.String())
	if lastQuery != "" {
		queries = append(queries, lastQuery)
	}

	return queries, nil
}
