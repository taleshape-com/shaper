// SPDX-License-Identifier: MPL-2.0

package util

import (
	"net/url"
	"strings"
)

// IsRemoteDuckDBDSN reports whether dsn points to a remote DuckDB service (such as MotherDuck,
// remote HTTP/HTTPS, object storage, or a remote-backed DuckLake catalog) rather than a local
// file or :memory:. Explicitly excludes local file:// URIs and local DuckLake files.
func IsRemoteDuckDBDSN(dsn string) bool {
	s := strings.TrimSpace(dsn)
	if s == "" || s == ":memory:" {
		return false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "file:") {
		return false
	}
	// DuckLake DSNs may wrap either a local file (e.g. ducklake:local.db or ducklake:sqlite:local.db)
	// or a remote catalog database (e.g. ducklake:postgres:... or ducklake:mysql:...).
	if strings.HasPrefix(lower, "ducklake:") {
		inner := strings.TrimSpace(lower[len("ducklake:"):])
		for _, remotePrefix := range []string{
			"postgres:", "postgresql:", "postgres://", "postgresql://",
			"mysql:", "mysql://", "https://", "http://", "s3://", "gs://", "az://", "abfss://",
		} {
			if strings.HasPrefix(inner, remotePrefix) {
				return true
			}
		}
		return false
	}
	for _, prefix := range []string{
		"md:", "motherduck:",
		"https://", "http://",
		"s3://", "gs://", "az://", "abfss://",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// RedactDSN strips credentials (userinfo passwords and sensitive query parameters such as
// motherduck_token, password, token, secret, key) from a DSN or URI so it is safe to log.
func RedactDSN(dsn string) string {
	s := strings.TrimSpace(dsn)
	if s == "" || s == ":memory:" {
		return s
	}
	if u, err := url.Parse(s); err == nil && (u.Scheme != "" || u.User != nil || u.RawQuery != "") {
		changed := false
		if u.User != nil {
			if _, hasPass := u.User.Password(); hasPass {
				u.User = url.UserPassword(u.User.Username(), "REDACTED")
				changed = true
			}
		}
		if u.RawQuery != "" {
			q := u.Query()
			for k := range q {
				lk := strings.ToLower(k)
				if strings.Contains(lk, "token") || strings.Contains(lk, "pass") ||
					strings.Contains(lk, "secret") || strings.Contains(lk, "key") ||
					strings.Contains(lk, "cred") {
					q.Set(k, "REDACTED")
					changed = true
				}
			}
			if changed {
				u.RawQuery = q.Encode()
			}
		}
		if changed {
			return u.String()
		}
	}
	// Handle key=value libpq-style DSNs (e.g. "host=localhost password=secret dbname=shaper").
	if strings.Contains(s, "=") {
		fields := strings.Fields(s)
		redacted := false
		for i, f := range fields {
			if eq := strings.IndexByte(f, '='); eq > 0 {
				k := strings.ToLower(f[:eq])
				if k == "password" || k == "pass" || strings.Contains(k, "token") || strings.Contains(k, "secret") {
					fields[i] = f[:eq+1] + "REDACTED"
					redacted = true
				}
			}
		}
		if redacted {
			return strings.Join(fields, " ")
		}
	}
	return s
}
