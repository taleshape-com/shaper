// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nrednav/cuid2"
)

type ingestClientError struct {
	msg string
}

func (e *ingestClientError) Error() string      { return e.msg }
func (e *ingestClientError) IsClientSafe() bool { return true }

// IsClientSafeError reports whether err carries a validation message safe to return to HTTP callers.
func IsClientSafeError(err error) bool {
	var cs interface{ IsClientSafe() bool }
	return errors.As(err, &cs) && cs.IsClientSafe()
}

// ClientSafeErrorMessage extracts the safe client-facing message from err, or returns fallback.
func ClientSafeErrorMessage(err error, fallback string) string {
	var cs interface {
		error
		IsClientSafe() bool
	}
	if errors.As(err, &cs) && cs.IsClientSafe() {
		return cs.Error()
	}
	return fallback
}

const (
	ID_COLUMN = "_id"
	// MaxDirectIngestRecords mirrors ingest.MaxDirectIngestRecords so oversized direct batches are
	// rejected before allocating/marshaling payloads or generating IDs.
	MaxDirectIngestRecords = 3000
	directIngestTimeout    = 30 * time.Second
)

func withDirectIngestTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, directIngestTimeout)
}

// DirectIngestRecord represents a single JSON payload for direct (non-NATS) ingestion.
type DirectIngestRecord struct {
	ID        string
	Timestamp time.Time
	Data      []byte
}

var partRegex = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,127}$`)

func validateTableName(tableName string) bool {
	parts := strings.Split(tableName, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return false
	}
	for _, part := range parts {
		if !partRegex.MatchString(part) {
			return false
		}
	}
	return true
}

func extractOrGenerateID(payload any) string {
	if m, ok := payload.(map[string]any); ok {
		if idCol, exists := m[ID_COLUMN]; exists {
			if idColStr, ok := idCol.(string); ok && idColStr != "" {
				return idColStr
			}
		}
	}
	return cuid2.Generate()
}

func PublishEvent(ctx context.Context, app *App, tableName string, payload any) (string, error) {
	if app.NoIngest {
		return "", &ingestClientError{msg: "data ingestion is disabled"}
	}
	if !validateTableName(tableName) {
		return "", &ingestClientError{msg: "invalid table name. Each part must be alphanumeric with underscores (max 128 characters) and separated by dots (up to 3 parts)"}
	}

	// Verify it can be marshaled to JSON
	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		return "", &ingestClientError{msg: "invalid JSON structure"}
	}

	id := extractOrGenerateID(payload)

	if app.IsDirectDB() {
		if app.DirectIngest == nil {
			return "", fmt.Errorf("direct ingest is not configured")
		}
		ingestCtx, cancel := withDirectIngestTimeout(ctx)
		defer cancel()
		if err := app.DirectIngest(ingestCtx, tableName, []DirectIngestRecord{{
			ID:        id,
			Timestamp: time.Now().UTC(),
			Data:      jsonBytes,
		}}); err != nil {
			return "", fmt.Errorf("failed to ingest event (id: %s): %w", id, err)
		}
		return id, nil
	}

	msg := nats.NewMsg(app.IngestSubjectPrefix + tableName)
	msg.Data = jsonBytes
	msg.Header.Set("Nats-Msg-Id", id)

	_, err = app.JetStream.PublishMsg(ctx, msg)
	if err != nil {
		return "", fmt.Errorf("failed to publish event (id: %s): %w", id, err)
	}

	return id, nil
}

func PublishEvents(ctx context.Context, app *App, tableName string, payloads []map[string]any) ([]string, error) {
	if app.NoIngest {
		return nil, &ingestClientError{msg: "data ingestion is disabled"}
	}
	if !validateTableName(tableName) {
		return nil, &ingestClientError{msg: "invalid table name. Each part must be alphanumeric with underscores (max 128 characters) and separated by dots (up to 3 parts)"}
	}

	if app.IsDirectDB() {
		if app.DirectIngest == nil {
			return nil, fmt.Errorf("direct ingest is not configured")
		}
		if len(payloads) > MaxDirectIngestRecords {
			return nil, &ingestClientError{msg: fmt.Sprintf("too many records in batch: maximum is %d", MaxDirectIngestRecords)}
		}
		ids := make([]string, 0, len(payloads))
		now := time.Now().UTC()
		records := make([]DirectIngestRecord, 0, len(payloads))
		for _, payload := range payloads {
			jsonBytes, err := json.Marshal(payload)
			if err != nil {
				return nil, &ingestClientError{msg: "invalid JSON structure"}
			}
			id := extractOrGenerateID(payload)
			ids = append(ids, id)
			records = append(records, DirectIngestRecord{
				ID:        id,
				Timestamp: now,
				Data:      jsonBytes,
			})
		}
		ingestCtx, cancel := withDirectIngestTimeout(ctx)
		defer cancel()
		if err := app.DirectIngest(ingestCtx, tableName, records); err != nil {
			return nil, fmt.Errorf("failed to ingest events: %w", err)
		}
		return ids, nil
	}

	ids := make([]string, 0, len(payloads))

	for _, payload := range payloads {
		// Verify it can be marshaled to JSON
		jsonBytes, err := json.Marshal(payload)
		if err != nil {
			return ids, fmt.Errorf("invalid JSON structure: %w", err)
		}

		id := extractOrGenerateID(payload)
		msg := nats.NewMsg(app.IngestSubjectPrefix + tableName)
		msg.Data = jsonBytes
		msg.Header.Set("Nats-Msg-Id", id)

		_, err = app.JetStream.PublishMsg(ctx, msg)
		if err != nil {
			return ids, fmt.Errorf("failed to publish event (id: %s): %w", id, err)
		}

		ids = append(ids, id)
	}

	return ids, nil
}
