// SPDX-License-Identifier: MPL-2.0

package util

import (
	"net/url"
	"regexp"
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

var (
	dsnWrapperPrefixes = []string{
		"ducklake:",
		"postgresql:",
		"postgres:",
		"mysql:",
		"motherduck:",
		"md:",
	}
	urlUserPassRegex = regexp.MustCompile(`(://[^/\s@:]+):([^/\s@]+)@`)
	urlQuerySecRegex = regexp.MustCompile(`(?i)([?&][^=&\s]*(?:token|pass|secret|key|cred)[^=&\s]*=)([^&\s]*)`)
)

func isSensitiveDSNKey(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	if lk == "password" || lk == "pass" || strings.HasSuffix(lk, "_password") || strings.HasSuffix(lk, ":password") || strings.HasSuffix(lk, ":pass") {
		return true
	}
	return strings.Contains(lk, "token") || strings.Contains(lk, "pass") ||
		strings.Contains(lk, "secret") || strings.Contains(lk, "key") ||
		strings.Contains(lk, "cred")
}

// redactLibpqDSN tokenizes libpq-style `key=value` / `key='quoted value'` strings while
// preserving quotes and redacting any sensitive values (including quoted passwords with spaces).
func redactLibpqDSN(s string) (string, bool) {
	var sb strings.Builder
	sb.Grow(len(s))
	redacted := false
	i := 0
	for i < len(s) {
		// Copy whitespace verbatim.
		if s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' {
			sb.WriteByte(s[i])
			i++
			continue
		}
		// Read key up to '=' or whitespace.
		keyStart := i
		for i < len(s) && s[i] != '=' && s[i] != ' ' && s[i] != '\t' && s[i] != '\n' && s[i] != '\r' {
			i++
		}
		key := s[keyStart:i]
		if i >= len(s) || s[i] != '=' {
			sb.WriteString(key)
			continue
		}
		i++ // skip '='
		// Read value (either single-quoted with \' / \\ escapes, or unquoted up to whitespace).
		valStart := i
		if i < len(s) && s[i] == '\'' {
			i++
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) {
					i += 2
					continue
				}
				if s[i] == '\'' {
					i++
					break
				}
				i++
			}
		} else {
			for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\n' && s[i] != '\r' {
				i++
			}
		}
		val := s[valStart:i]
		sb.WriteString(key)
		sb.WriteByte('=')
		if isSensitiveDSNKey(key) {
			sb.WriteString("REDACTED")
			redacted = true
		} else {
			sb.WriteString(val)
		}
	}
	return sb.String(), redacted
}

// RedactDSN strips credentials (userinfo passwords, sensitive query parameters, and libpq
// key=value secrets — including nested ducklake: prefixes and quoted passwords with spaces)
// from a DSN or URI so it is safe to log.
func RedactDSN(dsn string) string {
	s := strings.TrimSpace(dsn)
	if s == "" || s == ":memory:" {
		return s
	}

	// Strip nested wrapper prefixes (e.g. "ducklake:postgres://..." or "ducklake:postgres:password=...")
	// while keeping full scheme:// URIs intact for url.Parse.
	lower := strings.ToLower(s)
	for _, p := range dsnWrapperPrefixes {
		if strings.HasPrefix(lower, p) && !strings.HasPrefix(lower, p+"//") {
			inner := s[len(p):]
			return s[:len(p)] + RedactDSN(inner)
		}
	}

	if u, err := url.Parse(s); err == nil && (u.Scheme != "" || u.User != nil || u.RawQuery != "") && u.Opaque == "" {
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
				if isSensitiveDSNKey(k) {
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

	// Handle opaque URLs with query parameters (e.g. "md:my_db?motherduck_token=secret")
	// and unparseable URLs containing ://user:pass@ or sensitive query params.
	out := urlUserPassRegex.ReplaceAllString(s, "$1:REDACTED@")
	out = urlQuerySecRegex.ReplaceAllString(out, "${1}REDACTED")
	if out != s {
		return out
	}

	// Handle key=value libpq-style DSNs (e.g. "host=localhost password='my secret' dbname=shaper").
	if strings.Contains(s, "=") {
		if redactedStr, ok := redactLibpqDSN(s); ok {
			return redactedStr
		}
	}
	return s
}

// RedactDSNInError replaces any raw occurrence of rawDSN inside an error message with RedactDSN(rawDSN)
// and also scrubs any embedded ://user:pass@ or sensitive query tokens.
func RedactDSNInError(err error, rawDSN string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if rawDSN != "" {
		redacted := RedactDSN(rawDSN)
		if redacted != rawDSN {
			msg = strings.ReplaceAll(msg, rawDSN, redacted)
		}
	}
	msg = urlUserPassRegex.ReplaceAllString(msg, "$1:REDACTED@")
	msg = urlQuerySecRegex.ReplaceAllString(msg, "${1}REDACTED")
	return msg
}
