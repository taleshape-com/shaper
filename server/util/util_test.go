// SPDX-License-Identifier: MPL-2.0

package util

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGenerateRandomString(t *testing.T) {
	s1 := GenerateRandomString(32)
	s2 := GenerateRandomString(32)

	assert.Equal(t, 32, len(s1))
	assert.Equal(t, 32, len(s2))
	assert.NotEqual(t, s1, s2)

	assert.Equal(t, "", GenerateRandomString(0))
}

func TestIsValidVariableName(t *testing.T) {
	valid := []string{
		"a",
		"_a",
		"varName",
		"var_name_123",
		"_123",
		"_shaper_render_mode",
		"VARIABLE",
		"a1b2c3",
		strings.Repeat("a", 64),
	}
	for _, name := range valid {
		assert.True(t, IsValidVariableName(name), "expected %q to be valid", name)
	}

	invalid := []string{
		"",
		"123var",
		"var-name",
		"var name",
		"var$name",
		"var;DROP TABLE;",
		"var'name",
		"var\"name",
		"var\nname",
		"var\x00name",
		strings.Repeat("a", 65),
	}
	for _, name := range invalid {
		assert.False(t, IsValidVariableName(name), "expected %q to be invalid", name)
	}
}

func TestStripSQLComments(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"No comments", "SELECT 1", "SELECT 1"},
		{"Line comment", "SELECT 1 -- comment\nSELECT 2", "SELECT 1 \nSELECT 2"},
		{"Block comment", "SELECT /* comment */ 1", "SELECT   1"},
		{"Nested block comment", "SELECT /* outer /* inner */ still outer */ 1", "SELECT   1"},
		{"Block comment with single quote", "SELECT /* ' */ 1", "SELECT   1"},
		{"Block comment with double quote", "SELECT /* \" */ 1", "SELECT   1"},
		{"Block comment preserves token separation", "SELECT/**/1", "SELECT 1"},
		{"Block comment inside single-quoted string", "SELECT '/* not a comment */' FROM t", "SELECT '/* not a comment */' FROM t"},
		{"Block comment inside double-quoted identifier", "SELECT \"/* not a comment */\" FROM t", "SELECT \"/* not a comment */\" FROM t"},
		{"Multiple block comments", "SELECT /* a */ 1, /* b */ 2", "SELECT   1,   2"},
		{"Unterminated block comment", "SELECT /* unterminated", "SELECT  "},
		{"Block comment with semicolon", "SELECT /* ; */ 1", "SELECT   1"},
		{"Block and line comments mixed", "SELECT /* block */ 1 -- line\nFROM t", "SELECT   1 \nFROM t"},
		{"Dollar-quoted string with comments", "SELECT $$-- not a comment /* also not */$$ FROM t", "SELECT $$-- not a comment /* also not */$$ FROM t"},
		{"Tagged dollar-quoted string with quote", "SELECT $tag$' -- keep $tag$ -- strip", "SELECT $tag$' -- keep $tag$ "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, StripSQLComments(tt.input))
		})
	}
}

func TestSplitSQLQueriesBlockComments(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected []string
	}{
		{
			"Block comment with quote does not affect splitting",
			"SELECT /* ' */ 1; SELECT 2",
			[]string{"SELECT /* ' */ 1", "SELECT 2"},
		},
		{
			"Block comment with semicolon does not split",
			"SELECT /* ; */ 1",
			[]string{"SELECT /* ; */ 1"},
		},
		{
			"Nested block comment",
			"SELECT /* /* ; */ ; */ 1; SELECT 2",
			[]string{"SELECT /* /* ; */ ; */ 1", "SELECT 2"},
		},
		{
			"Block comment injection attempt",
			"SELECT /* ' */ ; DROP TABLE foo; SELECT /* ' */ 1",
			[]string{"SELECT /* ' */ ", "DROP TABLE foo", "SELECT /* ' */ 1"},
		},
		{
			"Dollar-quoted string with semicolon and single quote",
			"SELECT $$a; 'b'$$; SELECT $tag$c;d$tag$",
			[]string{"SELECT $$a; 'b'$$", "SELECT $tag$c;d$tag$"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SplitSQLQueries(tt.input)
			assert.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}

	_, err := SplitSQLQueries("SELECT $$unterminated")
	assert.Error(t, err)
}

func TestDollarQuoteTag(t *testing.T) {
	assert.Equal(t, "$$", dollarQuoteTag("$$hello$$", 0))
	assert.Equal(t, "$tag_1$", dollarQuoteTag("$tag_1$hello$tag_1$", 0))
	assert.Equal(t, "", dollarQuoteTag("$1", 0))
	assert.Equal(t, "", dollarQuoteTag("$1$", 0))
	assert.Equal(t, "", dollarQuoteTag("$bad-tag$", 0))
	assert.Equal(t, "", dollarQuoteTag("$unclosed", 0))
	// A '$' right after an identifier character is part of the identifier.
	assert.Equal(t, "", dollarQuoteTag("x$$", 1))
	assert.Equal(t, "", dollarQuoteTag("a$b$", 1))
}

func TestEscapeSQLString(t *testing.T) {
	assert.Equal(t, "hello", EscapeSQLString("hello"))
	assert.Equal(t, "O''Reilly", EscapeSQLString("O'Reilly"))
	assert.Equal(t, "test test", EscapeSQLString("test\ntest"))
	assert.Equal(t, "test test", EscapeSQLString("test\rtest"))
	assert.Equal(t, "test", EscapeSQLString("te\x00st"))
	assert.Equal(t, "test", EscapeSQLString("te\x1ast"))
}

func TestEscapeSQLIdentifier(t *testing.T) {
	assert.Equal(t, "my_col", EscapeSQLIdentifier("my_col"))
	assert.Equal(t, "my\"\"col", EscapeSQLIdentifier("my\"col"))
	assert.Equal(t, "my col", EscapeSQLIdentifier("my\ncol"))
	assert.Equal(t, "my col", EscapeSQLIdentifier("my\rcol"))
	assert.Equal(t, "mycol", EscapeSQLIdentifier("my\x00col"))
}


func TestSplitSQLQueriesStringLiterals(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected []string
	}{
		{
			"E-string backslash-escaped quote does not hide semicolons",
			`SELECT E'\'x'; CREATE TABLE t (a INT); SELECT 1, E'\'x'`,
			[]string{`SELECT E'\'x'`, "CREATE TABLE t (a INT)", `SELECT 1, E'\'x'`},
		},
		{
			"Lowercase e-string",
			`SELECT e'\\'; SELECT 2`,
			[]string{`SELECT e'\\'`, "SELECT 2"},
		},
		{
			"Identifier ending in e before a string is not an E-string",
			`SELECT xe'\'; SELECT 2`,
			[]string{`SELECT xe'\'`, "SELECT 2"},
		},
		{
			"Dollar signs inside identifiers do not start dollar quotes",
			"SELECT 1 AS x$$, 'a;b'; SELECT 1 AS a$b$; SELECT $b$;$b$",
			[]string{"SELECT 1 AS x$$, 'a;b'", "SELECT 1 AS a$b$", "SELECT $b$;$b$"},
		},
		{
			"Plain string backslash is not an escape",
			`SELECT 'a\'; SELECT 2`,
			[]string{`SELECT 'a\'`, "SELECT 2"},
		},
		{
			"Dollar-quoted string hides semicolon and quotes",
			"SELECT $q$ ' ; $q$; CREATE TABLE t (a INT); SELECT $r$ ' $r$",
			[]string{"SELECT $q$ ' ; $q$", "CREATE TABLE t (a INT)", "SELECT $r$ ' $r$"},
		},
		{
			"Empty dollar tag",
			"SELECT $$ ; ' $$; SELECT 2",
			[]string{"SELECT $$ ; ' $$", "SELECT 2"},
		},
		{
			"Dollar tags are case-sensitive",
			"SELECT $a$ $A$ ; $a$; SELECT 2",
			[]string{"SELECT $a$ $A$ ; $a$", "SELECT 2"},
		},
		{
			"Positional parameters are not dollar quotes",
			"SELECT $1, $2; SELECT 3",
			[]string{"SELECT $1, $2", "SELECT 3"},
		},
		{
			"Quoted identifier containing a single quote",
			`SELECT 1 AS "it's"; SELECT 2`,
			[]string{`SELECT 1 AS "it's"`, "SELECT 2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SplitSQLQueries(tt.input)
			assert.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}

	_, err := SplitSQLQueries("SELECT 1;\nSELECT $a$ ;")
	assert.ErrorContains(t, err, "unclosed dollar-quoted string starting in line 2")
	_, err = SplitSQLQueries(`SELECT E'\'`)
	assert.ErrorContains(t, err, "unclosed single quote starting in line 1")
}

func TestStripSQLCommentsStringLiterals(t *testing.T) {
	assert.Equal(t, "SELECT $a$ -- x $a$, 1 \n", StripSQLComments("SELECT $a$ -- x $a$, 1 -- c\n"))
	assert.Equal(t, `SELECT E'\' /* x */', 1  `, StripSQLComments(`SELECT E'\' /* x */', 1 /* c */`))
	assert.Equal(t, `SELECT "a--b" `, StripSQLComments(`SELECT "a--b" -- c`))
	assert.Equal(t, "SELECT 1 \rSELECT 2", StripSQLComments("SELECT 1 -- c\rSELECT 2"))
}

func TestSQLLexerHelpersBoundsAndLineComments(t *testing.T) {
	// Out-of-bounds indices must not panic.
	for _, idx := range []int{-1, 0, 5} {
		kind, end, closed := SQLQuotedSpan("", idx)
		assert.Equal(t, SQLQuoteNone, kind)
		assert.Equal(t, idx, end)
		assert.False(t, closed)
		assert.Equal(t, idx, SQLBlockCommentEnd("", idx))
		assert.Equal(t, idx, SQLLineCommentEnd("", idx))
	}

	// SQLLineCommentEnd stops before \n or \r, or at EOF.
	assert.Equal(t, 6, SQLLineCommentEnd("-- abc\nSELECT 1", 0))
	assert.Equal(t, 6, SQLLineCommentEnd("-- abc\rSELECT 1", 0))
	assert.Equal(t, 6, SQLLineCommentEnd("-- abc", 0))
	assert.Equal(t, 0, SQLLineCommentEnd("- not a comment", 0))
}
