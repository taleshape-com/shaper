// SPDX-License-Identifier: MPL-2.0

package core

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func assertBalancedCSSBraces(t *testing.T, css string) {
	t.Helper()
	depth := 0
	for _, tok := range tokenizeCSS(css) {
		switch tok.kind {
		case cssTokLBrace:
			depth++
		case cssTokRBrace:
			depth--
			assert.GreaterOrEqual(t, depth, 0, "unbalanced '}' in output: %s", css)
		case cssTokBadString, cssTokBadURL:
			t.Fatalf("emitted CSS contains bad token (%v) in: %s", tok.kind, css)
		}
	}
	assert.Equal(t, 0, depth, "unclosed '{' in output: %s", css)
}

func TestSanitizeCSS(t *testing.T) {
	t.Run("preserves valid rules, custom properties, functions, and conditional at-rules", func(t *testing.T) {
		css := `:root { --shaper-date-format: "DD.MM.YYYY"; --shaper-watermark-url: url('data:image/png;base64,iVBORw0KGgo='); }
@media print {
  :root { --shaper-date-format: "YYYY-MM-DD"; }
}
.card { padding: calc(8px + 8px); color: rgb(10, 20, 30); border-radius: 8px; &:hover { opacity: 0.9; } }
[data-attr="x"] { grid-template-areas: "a b"; }`
		out := sanitizeCSS(css)
		assert.Contains(t, out, `:root { --shaper-date-format: "DD.MM.YYYY"; --shaper-watermark-url: url('data:image/png;base64,iVBORw0KGgo='); }`)
		assert.Contains(t, out, `@media print {`)
		assert.Contains(t, out, `.card { padding: calc(8px + 8px);`)
		assert.Contains(t, out, `[data-attr="x"]`)
		assertBalancedCSSBraces(t, out)
	})

	t.Run("drops @import in all forms including CSS escapes and comments", func(t *testing.T) {
		cases := []string{
			`@import url("https://evil.example/a.css"); .card { color: red; }`,
			`@import "https://evil.example/a.css"; .card { color: red; }`,
			`@IMPORT url('https://evil.example/a.css') screen; .card { color: red; }`,
			`@\69 mport url("https://evil.example/a.css"); .card { color: red; }`,
			`@\i mport "https://evil.example/a.css"; .card { color: red; }`,
			`/* comment */ @import url(https://evil.example/a.css); .card { color: red; }`,
			`@import url("https://evil.example/a.css")`,
		}
		for _, tc := range cases {
			out := sanitizeCSS(tc)
			assert.NotContains(t, strings.ToLower(out), "import")
			assert.NotContains(t, out, "evil.example")
		}
		assert.Equal(t, ".card { color: red; }", sanitizeCSS(`@import "https://evil.example/a.css"; .card { color: red; }`))
	})

	t.Run("drops disallowed global at-rules including @font-face, @keyframes, and @layer", func(t *testing.T) {
		css := `
@charset "UTF-8";
@namespace svg url(http://www.w3.org/2000/svg);
@page { margin: 0; }
@property --x { syntax: "*"; inherits: false; }
@scope (body) { p { color: red; } }
@font-face { font-family: "Inter"; src: url("https://evil.example/blank.woff2"); }
@keyframes spin { from { opacity: 0; } to { opacity: 1; } }
@layer base { body { color: red; } }
.ok { color: blue; }
`
		out := sanitizeCSS(css)
		assert.Equal(t, ".ok { color: blue; }", out)
	})

	t.Run("blocks hash and dimension token differential breakouts (10url(/*), #url(/*))", func(t *testing.T) {
		payloads := []string{
			`.a { --x: 10url(/*); --y: "*/ ) } } } body { background: red !important; } @media all { .b { --z: "; }`,
			`.a { --x: #url(/*); --y: "*/ ) } } } body { background: red !important; } @media all { .b { --z: "; }`,
			`.a { --x: #0url(/*); --y: "*/ ) } } } body { background: red !important; } @media all { .b { --z: "; }`,
			`.a { --x: .5url(/*); --y: "*/ ) } } } body { background: red !important; } @media all { .b { --z: "; }`,
			`.a { --x: -1url(/*); --y: "*/ ) } } } body { background: red !important; } @media all { .b { --z: "; }`,
			`.a { --x: +1url(/*); --y: "*/ ) } } } body { background: red !important; } @media all { .b { --z: "; }`,
			`.a { --x: 1e2url(/*); --y: "*/ ) } } } body { background: red !important; } @media all { .b { --z: "; }`,
		}
		for _, p := range payloads {
			out := sanitizeCSS(p)
			assertBalancedCSSBraces(t, out)
			// The browser-identical hash/dimension lexer must strip the /* ... */ comment
			// and drop the stray closing braces + unclosed trailing @media block.
			assert.NotContains(t, out, "/*")
			assert.NotContains(t, out, "@media all")
		}
	})

	t.Run("prevents escape-corruption and </style> re-synthesis via HTML comment markers", func(t *testing.T) {
		breakoutPayloads := []string{
			`.a { content: "\-->"; --x: " } } } body { background: red !important; } @media all { .c { --y: "; }`,
			`.a { content: "\--<-->!-->"; --x: " } } } body { background: red !important; } @media all { .c { --y: "; }`,
			`.a { background: url(a\-->); --x: " ) } } } body { background: red !important; } @media all { .c { --y: "; }`,
		}
		for _, p := range breakoutPayloads {
			// Verify both single pass and repeated pass (Go -> TS) stay strictly balanced and valid
			pass1 := sanitizeCSS(p)
			assertBalancedCSSBraces(t, pass1)
			pass2 := sanitizeCSS(pass1)
			assertBalancedCSSBraces(t, pass2)
		}

		resynthPayloads := []string{
			`.a { content: "</st<-->!--yle><script>alert(1)</script>"; }`,
			`.a { --x: </st---->>yle><script>alert(1)</script>; }`,
		}
		for _, p := range resynthPayloads {
			pass1 := sanitizeCSS(p)
			assert.NotContains(t, strings.ToLower(pass1), "</style")
			pass2 := sanitizeCSS(pass1)
			assert.NotContains(t, strings.ToLower(pass2), "</style")
		}
	})

	t.Run("neutralizes unbalanced closing braces that would escape scope wrapper", func(t *testing.T) {
		cases := []struct {
			name string
			in   string
		}{
			{"leading closing braces", `} } body { background: red !important; } {`},
			{"trailing closing braces", `.card { color: red; } } } html { display: none; }`},
			{"unclosed opening brace", `.card { color: red;`},
			{"bad-string newline brace breakout", ".a { content: \"unclosed\n} } body { color: red; }\"; }"},
			{"nested unclosed block", `@media print { .a { color: red; }`},
			{"stray closing paren in selector", `.a) { color: red; } .b { color: blue; }`},
			{"nested @import inside rule block", `.a { @import url("https://evil.example/x.css"); color: red; }`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				out := sanitizeCSS(tc.in)
				assertBalancedCSSBraces(t, out)
				assert.NotContains(t, out, "evil.example")
			})
		}
	})

	t.Run("handles braces inside valid strings and comments without misparsing", func(t *testing.T) {
		out := sanitizeCSS(`/* } } */ .card { content: "} }"; color: green; }`)
		assert.Equal(t, `.card { content: "} }"; color: green; }`, out)
	})

	t.Run("escapes </style inside strings and drops top-level CDO/CDC tokens", func(t *testing.T) {
		out := sanitizeCSS(`.a { content: "</style><script>alert(1)</script>"; }`)
		assert.Equal(t, `.a { content: "<\/style><script>alert(1)</script>"; }`, out)

		out2 := sanitizeCSS(`<!-- .a { color: red; } -->`)
		assert.Equal(t, `.a { color: red; }`, out2)

		out3 := sanitizeCSS(`.a { content: "--!>"; }`)
		assert.Equal(t, `.a { content: "--!\>"; }`, out3)
	})

	t.Run("drops excessively deep nesting without panicking", func(t *testing.T) {
		deep := strings.Repeat("@media all { ", 30) + ".a { color: red; }" + strings.Repeat(" }", 30)
		out := sanitizeCSS(deep)
		assert.Empty(t, out)
	})
}
