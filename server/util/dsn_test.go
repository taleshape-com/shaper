// SPDX-License-Identifier: MPL-2.0

package util

import "testing"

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
		mustNotSee string
	}{
		{"postgres://alice:supersecret@db.example.com:5432/shaper", "supersecret"},
		{"md:my_db?motherduck_token=tok_12345&other=ok", "tok_12345"},
		{"host=localhost user=alice password=mysecretpass dbname=shaper", "mysecretpass"},
	}
	for _, tc := range cases {
		got := RedactDSN(tc.in)
		if got == tc.in {
			t.Errorf("RedactDSN(%q) did not redact", tc.in)
		}
		if len(tc.mustNotSee) > 0 && containsString(got, tc.mustNotSee) {
			t.Errorf("RedactDSN(%q) = %q still contains %q", tc.in, got, tc.mustNotSee)
		}
	}
	if got := RedactDSN(":memory:"); got != ":memory:" {
		t.Errorf("RedactDSN(:memory:) = %q", got)
	}
}

func containsString(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
