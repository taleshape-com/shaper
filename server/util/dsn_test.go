// SPDX-License-Identifier: MPL-2.0

package util

import (
	"errors"
	"strings"
	"testing"
)

func TestIsRemoteDuckDBDSN(t *testing.T) {
	cases := []struct {
		dsn  string
		want bool
	}{
		{"", false},
		{":memory:", false},
		{"shaper.duckdb", false},
		{"/data/shaper.duckdb", false},
		{"file:///data/shaper.duckdb", false},
		{"file:local.duckdb?mode=rw", false},
		{"local_md:foo.duckdb", false},
		{"ducklake:local.ducklake", false},
		{"ducklake:sqlite:meta.sqlite", false},
		{"ducklake:postgres:dbname=lake host=db.internal", true},
		{"ducklake:postgresql://user:pass@db.internal/lake", true},
		{"ducklake:mysql://user:pass@db.internal/lake", true},
		{"md:my_db", true},
		{"md:my_db?motherduck_token=secret", true},
		{"motherduck:my_db", true},
		{"s3://bucket/data.duckdb", true},
		{"https://example.com/data.duckdb", true},
		{"gs://bucket/data.duckdb", true},
		{"az://container/data.duckdb", true},
		{"abfss://container@acct.dfs.core.windows.net/data.duckdb", true},
	}
	for _, tc := range cases {
		if got := IsRemoteDuckDBDSN(tc.dsn); got != tc.want {
			t.Errorf("IsRemoteDuckDBDSN(%q) = %v, want %v", tc.dsn, got, tc.want)
		}
	}
}

func TestRedactDSN(t *testing.T) {
	cases := []struct {
		in         string
		mustNotSee []string
	}{
		{"postgres://alice:supersecret@db.example.com:5432/shaper", []string{"supersecret"}},
		{"md:my_db?motherduck_token=tok_12345&other=ok", []string{"tok_12345"}},
		{"host=localhost user=alice password=mysecretpass dbname=shaper", []string{"mysecretpass"}},
		{"ducklake:postgres://alice:lake_secret@db.internal/lake", []string{"lake_secret"}},
		{"ducklake:postgres:password=prefixed_secret host=db.internal", []string{"prefixed_secret"}},
		{"host=db password='my secret pass' dbname=shaper", []string{"my", "secret", "pass'"}},
		{"postgres://alice:bad%zzpass@db.internal/shaper", []string{"bad%zzpass"}},
	}
	for _, tc := range cases {
		got := RedactDSN(tc.in)
		if got == tc.in {
			t.Errorf("RedactDSN(%q) did not redact", tc.in)
		}
		for _, forbidden := range tc.mustNotSee {
			if strings.Contains(got, forbidden) {
				t.Errorf("RedactDSN(%q) = %q still contains %q", tc.in, got, forbidden)
			}
		}
	}
	if got := RedactDSN(":memory:"); got != ":memory:" {
		t.Errorf("RedactDSN(:memory:) = %q", got)
	}
	errMsg := RedactDSNInError(errors.New("open failed for md:db?motherduck_token=top_secret_tok"), "md:db?motherduck_token=top_secret_tok")
	if strings.Contains(errMsg, "top_secret_tok") {
		t.Errorf("RedactDSNInError leaked token: %q", errMsg)
	}
	wrappedErr := RedactDSNInError(
		errors.New("connect failed: dbname=lake host=pg password=inner_secret"),
		"ducklake:postgres:dbname=lake host=pg password=inner_secret",
	)
	if strings.Contains(wrappedErr, "inner_secret") {
		t.Errorf("RedactDSNInError leaked stripped wrapper libpq password: %q", wrappedErr)
	}
	if !IsMemoryDuckDBDSN(":memory:") || !IsMemoryDuckDBDSN(":memory:?threads=4") || IsMemoryDuckDBDSN("shaper.duckdb") {
		t.Errorf("unexpected IsMemoryDuckDBDSN results")
	}
}
