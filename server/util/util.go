// SPDX-License-Identifier: MPL-2.0

package util

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"regexp"
	"strings"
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

// MatchDollarQuoteTag checks whether sql[pos:] starts with a PostgreSQL/DuckDB
// dollar-quoted string delimiter ($tag$, including $$). Positional parameter
// references like $1 are not matched because a non-empty tag cannot start with
// a digit.
func MatchDollarQuoteTag(sql string, pos int) (string, bool) {
	if pos >= len(sql) || sql[pos] != '$' {
		return "", false
	}
	if pos+1 < len(sql) && sql[pos+1] == '$' {
		return "$$", true
	}
	if pos+1 >= len(sql) {
		return "", false
	}
	first := sql[pos+1]
	if !((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z') || first == '_' || first >= 0x80) {
		return "", false
	}
	for i := pos + 2; i < len(sql); i++ {
		c := sql[i]
		if c == '$' {
			return sql[pos : i+1], true
		}
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c >= 0x80) {
			return "", false
		}
	}
	return "", false
}

func StripSQLComments(sql string) string {
	var result strings.Builder
	var inSingleQuote bool
	var inDoubleQuote bool

	for i := 0; i < len(sql); i++ {
		c := sql[i]

		// Handle dollar-quoted strings ($tag$...$tag$) when not inside quotes
		if c == '$' && !inSingleQuote && !inDoubleQuote {
			if tag, ok := MatchDollarQuoteTag(sql, i); ok {
				result.WriteString(tag)
				i += len(tag)
				for i < len(sql) {
					if strings.HasPrefix(sql[i:], tag) {
						result.WriteString(tag)
						i += len(tag) - 1
						break
					}
					result.WriteByte(sql[i])
					i++
				}
				continue
			}
		}

		// Handle single quotes
		if c == '\'' && !inDoubleQuote {
			if i+1 < len(sql) && sql[i+1] == '\'' {
				// Escaped single quote
				result.WriteByte(c)
				result.WriteByte(sql[i+1])
				i++
				continue
			}
			inSingleQuote = !inSingleQuote
			result.WriteByte(c)
			continue
		}

		// Handle double quotes
		if c == '"' && !inSingleQuote {
			if i+1 < len(sql) && sql[i+1] == '"' {
				// Escaped double quote
				result.WriteByte(c)
				result.WriteByte(sql[i+1])
				i++
				continue
			}
			inDoubleQuote = !inDoubleQuote
			result.WriteByte(c)
			continue
		}

		// Check for block comment start (/*) only when not inside quotes
		if c == '/' && !inSingleQuote && !inDoubleQuote {
			if i+1 < len(sql) && sql[i+1] == '*' {
				depth := 1
				i += 2
				for i < len(sql) && depth > 0 {
					if sql[i] == '/' && i+1 < len(sql) && sql[i+1] == '*' {
						depth++
						i += 2
					} else if sql[i] == '*' && i+1 < len(sql) && sql[i+1] == '/' {
						depth--
						i += 2
					} else {
						i++
					}
				}
				result.WriteByte(' ')
				i--
				continue
			}
		}

		// Check for line comment start (--) only when not inside quotes
		if c == '-' && !inSingleQuote && !inDoubleQuote {
			if i+1 < len(sql) && sql[i+1] == '-' {
				// Found comment start, skip to end of line
				for i < len(sql) && sql[i] != '\n' {
					i++
				}
				// Write the newline if we found one
				if i < len(sql) {
					result.WriteByte(sql[i])
				}
				continue
			}
		}

		result.WriteByte(c)
	}

	return result.String()
}

// Split by ; and handle ; inside single and double quotes
func SplitSQLQueries(sql string) ([]string, error) {
	var queries []string
	var currentQuery strings.Builder
	var inSingleQuote bool
	var inDoubleQuote bool
	var lineNum int = 1
	var quoteStartLine int

	for i := 0; i < len(sql); i++ {
		c := sql[i]
		currentQuery.WriteByte(c)

		// Track line numbers
		if c == '\n' {
			lineNum++
		}

		// Handle dollar-quoted strings ($tag$...$tag$)
		if c == '$' && !inSingleQuote && !inDoubleQuote {
			if tag, ok := MatchDollarQuoteTag(sql, i); ok {
				tagStartLine := lineNum
				// c ('$') was already written to currentQuery; write the rest of the opening tag
				currentQuery.WriteString(tag[1:])
				i += len(tag)
				closed := false
				for i < len(sql) {
					if strings.HasPrefix(sql[i:], tag) {
						currentQuery.WriteString(tag)
						i += len(tag) - 1
						closed = true
						break
					}
					if sql[i] == '\n' {
						lineNum++
					}
					currentQuery.WriteByte(sql[i])
					i++
				}
				if !closed {
					return nil, fmt.Errorf("unclosed dollar-quoted string starting in line %d", tagStartLine)
				}
				continue
			}
		}

		// Handle block comments
		if c == '/' && !inSingleQuote && !inDoubleQuote && i+1 < len(sql) && sql[i+1] == '*' {
			depth := 1
			i++
			currentQuery.WriteByte(sql[i])
			for depth > 0 {
				i++
				if i >= len(sql) {
					break
				}
				currentQuery.WriteByte(sql[i])
				if sql[i] == '\n' {
					lineNum++
				}
				if sql[i] == '/' && i+1 < len(sql) && sql[i+1] == '*' {
					i++
					currentQuery.WriteByte(sql[i])
					depth++
				} else if sql[i] == '*' && i+1 < len(sql) && sql[i+1] == '/' {
					i++
					currentQuery.WriteByte(sql[i])
					depth--
				}
			}
			continue
		}

		// Handle single quotes
		if c == '\'' && !inDoubleQuote {
			if i+1 < len(sql) && sql[i+1] == '\'' {
				currentQuery.WriteByte(sql[i+1])
				i++
				continue
			}
			if !inSingleQuote {
				quoteStartLine = lineNum
			}
			inSingleQuote = !inSingleQuote
			continue
		}

		// Handle double quotes
		if c == '"' && !inSingleQuote {
			if i+1 < len(sql) && sql[i+1] == '"' {
				currentQuery.WriteByte(sql[i+1])
				i++
				continue
			}
			if !inDoubleQuote {
				quoteStartLine = lineNum
			}
			inDoubleQuote = !inDoubleQuote
			continue
		}

		// Handle semicolon
		if c == ';' && !inSingleQuote && !inDoubleQuote {
			query := strings.TrimSpace(currentQuery.String())
			if len(query) > 0 {
				queries = append(queries, query[:len(query)-1]) // Remove the semicolon
			}
			currentQuery.Reset()
		}
	}

	if inSingleQuote {
		return nil, fmt.Errorf("unclosed single quote starting in line %d", quoteStartLine+1)
	}
	if inDoubleQuote {
		return nil, fmt.Errorf("unclosed double quote starting in line %d", quoteStartLine+1)
	}

	lastQuery := strings.TrimSpace(currentQuery.String())
	if lastQuery != "" {
		queries = append(queries, lastQuery)
	}

	return queries, nil
}
