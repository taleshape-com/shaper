// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

const DefaultAuditLogRetention = 30 * 24 * time.Hour

func isSensitiveAuditKey(key string) bool {
	norm := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(key))
	if norm == "code" {
		return true
	}
	for _, sub := range []string{"password", "secret", "token", "hash", "salt"} {
		if strings.Contains(norm, sub) {
			return true
		}
	}
	return false
}

func stripSensitiveFields(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		cleaned := make(map[string]any, len(typed))
		for k, val := range typed {
			if isSensitiveAuditKey(k) {
				continue
			}
			cleaned[k] = stripSensitiveFields(val)
		}
		return cleaned
	case []any:
		cleaned := make([]any, len(typed))
		for i, item := range typed {
			cleaned[i] = stripSensitiveFields(item)
		}
		return cleaned
	default:
		return v
	}
}

// sanitizeAuditPayload strips secret fields (password hashes, session/API key hashes & salts,
// invite codes/hashes, tokens, secrets) from a JSON state payload before storing it in audit_log.
// For task creation/content updates, raw SQL content (which may contain CREATE SECRET / ATTACH
// credentials) is replaced with its byte length and SHA-256 digest.
func sanitizeAuditPayload(action string, raw []byte) (sanitized string, actor string) {
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "{}", ""
	}
	for _, k := range []string{"createdBy", "updatedBy", "deletedBy", "movedBy", "renamedBy"} {
		if v, ok := parsed[k].(string); ok && v != "" {
			actor = v
			break
		}
	}
	cleaned, _ := stripSensitiveFields(parsed).(map[string]any)
	if cleaned == nil {
		cleaned = map[string]any{}
	}
	if action == "create_task" || action == "update_task_content" ||
		strings.HasSuffix(action, ".create_task") || strings.HasSuffix(action, ".update_task_content") {
		if content, ok := cleaned["content"].(string); ok {
			sum := sha256.Sum256([]byte(content))
			delete(cleaned, "content")
			cleaned["contentLength"] = len(content)
			cleaned["contentSha256"] = hex.EncodeToString(sum[:])
		}
	}
	out, err := json.Marshal(cleaned)
	if err != nil {
		return "{}", actor
	}
	return string(out), actor
}

func insertAuditLogTx(ctx context.Context, tx *sqlx.Tx, action string, actor string, rawPayload []byte, ts time.Time) error {
	sanitized, payloadActor := sanitizeAuditPayload(action, rawPayload)
	if actor == "" {
		actor = payloadActor
	}
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	var actorPtr *string
	if actor != "" {
		actorPtr = &actor
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO audit_log (action, actor, payload, created_at) VALUES ($1, $2, $3, $4)`,
		action, actorPtr, sanitized, ts.UTC(),
	)
	return err
}

// CleanupExpiredAuditLog deletes audit_log entries older than the configured retention duration.
func CleanupExpiredAuditLog(ctx context.Context, db *sqlx.DB, retention time.Duration) (int64, error) {
	if db == nil || retention <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().Add(-retention)
	res, err := db.ExecContext(ctx, `DELETE FROM audit_log WHERE created_at < $1`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
