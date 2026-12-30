// SPDX-License-Identifier: MPL-2.0

package ingest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"shaper/server/util"
	"strings"
	"sync"
	"time"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nrednav/cuid2"
)

const (
	// MaxDirectIngestRecords caps the number of records accepted in a single direct ingest batch.
	MaxDirectIngestRecords = 3000
	// MaxDirectIngestColumns caps the number of distinct columns accepted in a single direct ingest batch.
	MaxDirectIngestColumns = 500
	// MaxDirectIngestColumnNameLen caps the length of a JSON column name.
	MaxDirectIngestColumnNameLen = 128
)

// clientSafeError wraps validation errors whose message is safe to return to HTTP callers.
type clientSafeError struct {
	msg string
}

func (e *clientSafeError) Error() string      { return e.msg }
func (e *clientSafeError) IsClientSafe() bool { return true }

func newClientError(format string, args ...any) error {
	return &clientSafeError{msg: fmt.Sprintf(format, args...)}
}

// DirectRecord represents a single JSON event to ingest directly without NATS.
type DirectRecord struct {
	ID        string
	Timestamp time.Time
	Data      []byte
}

// DirectWriter writes HTTP ingest records directly into DuckDB or an attached remote database.
type DirectWriter struct {
	dbConnector             *duckdb.Connector
	duckDbx                 *sqlx.DB
	logger                  *slog.Logger
	rejectLocalDuckDB       bool
	protectedPostgresSchema string
	tableMusGuard           sync.Mutex
	tableMus                map[string]*sync.RWMutex
}

func NewDirectWriter(dbConnector *duckdb.Connector, duckDbx *sqlx.DB, logger *slog.Logger, rejectLocalDuckDB bool) *DirectWriter {
	return &DirectWriter{
		dbConnector:       dbConnector,
		duckDbx:           duckDbx,
		logger:            logger,
		rejectLocalDuckDB: rejectLocalDuckDB,
		tableMus:          make(map[string]*sync.RWMutex),
	}
}

func (w *DirectWriter) tableLock(tableKey string) *sync.RWMutex {
	key := strings.ToLower(tableKey)
	w.tableMusGuard.Lock()
	defer w.tableMusGuard.Unlock()
	if w.tableMus == nil {
		w.tableMus = make(map[string]*sync.RWMutex)
	}
	mu, ok := w.tableMus[key]
	if !ok {
		mu = &sync.RWMutex{}
		w.tableMus[key] = mu
	}
	return mu
}

// SetProtectedPostgresSchema configures Shaper's own PostgreSQL state schema so direct HTTP ingest
// cannot write tables or rows into Shaper's state tables even if the same Postgres database is
// attached to DuckDB. An empty schema defaults to "shaper".
func (w *DirectWriter) SetProtectedPostgresSchema(schema string) {
	s := strings.TrimSpace(schema)
	if s == "" {
		s = "shaper"
	}
	w.protectedPostgresSchema = s
}

type targetCatalogInfo struct {
	catalog          string
	dbType           string
	isLocalDuckDB    bool
	supportsAppender bool
}

// resolveTargetCatalogInfo returns metadata about the target catalog including whether it is a
// local DuckDB/SQLite/local-DuckLake catalog and whether DuckDB's native Appender API is supported.
func (w *DirectWriter) resolveTargetCatalogInfo(ctx context.Context, catalog string) (targetCatalogInfo, error) {
	effectiveCatalog := catalog
	if effectiveCatalog == "" {
		if err := w.duckDbx.GetContext(ctx, &effectiveCatalog, `SELECT current_database()`); err != nil {
			return targetCatalogInfo{isLocalDuckDB: true, supportsAppender: true}, fmt.Errorf("failed to resolve current database: %w", err)
		}
	}

	var row struct {
		Type string  `db:"type"`
		Path *string `db:"path"`
	}
	err := w.duckDbx.GetContext(ctx, &row,
		`SELECT type, path FROM duckdb_databases() WHERE lower(database_name) = lower($1) LIMIT 1`,
		effectiveCatalog,
	)
	if err != nil {
		if ctx.Err() != nil {
			return targetCatalogInfo{catalog: effectiveCatalog, isLocalDuckDB: true}, ctx.Err()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return targetCatalogInfo{catalog: effectiveCatalog, isLocalDuckDB: true}, fmt.Errorf("failed to inspect target catalog %q: %w", effectiveCatalog, err)
		}
		// Unresolved catalog name defaults to local DuckDB (fail closed for rejectLocalDuckDB).
		return targetCatalogInfo{catalog: effectiveCatalog, dbType: "duckdb", isLocalDuckDB: true, supportsAppender: true}, nil
	}

	dbType := strings.ToLower(row.Type)
	dbPath := ""
	if row.Path != nil {
		dbPath = *row.Path
	}

	switch dbType {
	case "motherduck":
		return targetCatalogInfo{catalog: effectiveCatalog, dbType: dbType, isLocalDuckDB: false, supportsAppender: true}, nil
	case "sqlite", "sqlite3":
		return targetCatalogInfo{catalog: effectiveCatalog, dbType: dbType, isLocalDuckDB: true, supportsAppender: false}, nil
	case "ducklake":
		isLocal := !util.IsRemoteDuckDBDSN(dbPath) && !util.IsRemoteDuckDBDSN("ducklake:"+dbPath)
		return targetCatalogInfo{catalog: effectiveCatalog, dbType: dbType, isLocalDuckDB: isLocal, supportsAppender: false}, nil
	case "duckdb":
		if util.IsRemoteDuckDBDSN(dbPath) {
			return targetCatalogInfo{catalog: effectiveCatalog, dbType: dbType, isLocalDuckDB: false, supportsAppender: true}, nil
		}
		return targetCatalogInfo{catalog: effectiveCatalog, dbType: dbType, isLocalDuckDB: true, supportsAppender: true}, nil
	default:
		// Attached non-DuckDB remote database (Postgres, MySQL, Iceberg, etc.)
		return targetCatalogInfo{catalog: effectiveCatalog, dbType: dbType, isLocalDuckDB: false, supportsAppender: false}, nil
	}
}

func (w *DirectWriter) resolveDefaultSchema(ctx context.Context, info targetCatalogInfo, explicitCatalog bool) (string, error) {
	if !explicitCatalog {
		var cur string
		if err := w.duckDbx.GetContext(ctx, &cur, `SELECT current_schema()`); err == nil && cur != "" {
			return cur, nil
		}
	}
	preferredName := "main"
	if info.dbType == "postgres" {
		preferredName = "public"
	}
	var preferred string
	err := w.duckDbx.GetContext(ctx, &preferred, `
		SELECT schema_name FROM duckdb_schemas()
		WHERE lower(database_name) = lower($1)
		  AND lower(schema_name) = $2
		LIMIT 1`, info.catalog, preferredName)
	if err == nil && preferred != "" {
		return preferred, nil
	}
	excludeSchema := ""
	if info.dbType == "postgres" {
		excludeSchema = w.protectedPostgresSchema
	}
	var anySchema string
	err = w.duckDbx.GetContext(ctx, &anySchema, `
		SELECT schema_name FROM duckdb_schemas()
		WHERE lower(database_name) = lower($1)
		  AND NOT internal
		  AND lower(schema_name) NOT IN ('information_schema', 'pg_catalog', 'pg_toast')
		  AND ($2 = '' OR lower(schema_name) != lower($2))
		ORDER BY schema_name ASC
		LIMIT 1`, info.catalog, excludeSchema)
	if err == nil && anySchema != "" {
		return anySchema, nil
	}
	return preferredName, nil
}

// WriteBatch ingests a batch of records for a single table directly into DuckDB or an attached remote DB.
func (w *DirectWriter) WriteBatch(ctx context.Context, tableName string, records []DirectRecord) error {
	if len(records) == 0 {
		return nil
	}
	if len(records) > MaxDirectIngestRecords {
		return newClientError("too many records in batch: maximum is %d", MaxDirectIngestRecords)
	}
	if w.duckDbx == nil {
		return fmt.Errorf("DuckDB is not initialized")
	}

	catalog, schema, table, err := resolveTableParts(ctx, w.duckDbx, tableName)
	if err != nil {
		return err
	}

	catInfo, err := w.resolveTargetCatalogInfo(ctx, catalog)
	if err != nil {
		return err
	}
	if w.rejectLocalDuckDB && catInfo.isLocalDuckDB {
		return newClientError("ingesting into local DuckDB is not supported in Postgres mode; target a remote database")
	}

	effectiveSchema := schema
	if effectiveSchema == "" {
		effectiveSchema, err = w.resolveDefaultSchema(ctx, catInfo, catalog != "")
		if err != nil {
			return err
		}
	}
	if w.protectedPostgresSchema != "" && catInfo.dbType == "postgres" && strings.EqualFold(effectiveSchema, w.protectedPostgresSchema) {
		return newClientError("ingesting into Shaper's Postgres state schema %q is not allowed", w.protectedPostgresSchema)
	}

	// Always qualify the target consistently with effectiveSchema so DDL, metadata inspection,
	// Appender, and multi-row INSERT target the exact same catalog and schema, and so a same-named
	// local schema can never hijack a 2-part remote catalog.table reference.
	qualifiedTableName := table
	if catalog != "" && effectiveSchema != "" {
		qualifiedTableName = catalog + "." + effectiveSchema + "." + table
	} else if effectiveSchema != "" {
		qualifiedTableName = effectiveSchema + "." + table
	}

	columnTypes, columnOrder, err := detectSchemaFromDirectRecords(records)
	if err != nil {
		return err
	}

	// Ensure table/columns exist, then hold per-table RLock across appender writes so concurrent
	// ALTER TABLE DDL cannot race with DuckDB's Appender column layout.
	columns, releaseReadLock, err := w.acquireSchemaForWrite(ctx, qualifiedTableName, columnTypes, columnOrder)
	if err != nil {
		// On attached Postgres catalogs, clear DuckDB's cached Postgres metadata before retrying in
		// case another node concurrently created the table or added a column.
		if catInfo.dbType == "postgres" {
			_, _ = w.duckDbx.ExecContext(ctx, `CALL pg_clear_cache()`)
		}
		columns, releaseReadLock, err = w.acquireSchemaForWrite(ctx, qualifiedTableName, columnTypes, columnOrder)
		if err != nil {
			return err
		}
	}
	defer releaseReadLock()

	if catInfo.supportsAppender && w.dbConnector != nil {
		return w.insertWithAppender(ctx, catalog, effectiveSchema, table, columns, records)
	}
	return w.insertWithSQL(ctx, qualifiedTableName, columns, records)
}

func schemaCoversColumns(existing []ColInfo, needed []string) bool {
	if len(existing) == 0 {
		return false
	}
	have := make(map[string]bool, len(existing))
	for _, c := range existing {
		have[c.ColumnName] = true
	}
	for _, col := range needed {
		if !have[col] {
			return false
		}
	}
	return true
}

// acquireSchemaForWrite ensures the target table and all required columns exist, returning the
// current column metadata along with an active per-table RLock release function.
func (w *DirectWriter) acquireSchemaForWrite(ctx context.Context, tableName string, columnTypes map[string]string, columnOrder []string) ([]ColInfo, func(), error) {
	mu := w.tableLock(tableName)

	// Fast path under RLock when table already exists with all needed columns.
	mu.RLock()
	columns, err := getTableColumns(ctx, w.duckDbx, tableName)
	if err == nil && schemaCoversColumns(columns, columnOrder) {
		return columns, mu.RUnlock, nil
	}
	mu.RUnlock()

	// Slow path under exclusive Lock to create table or add missing columns.
	mu.Lock()
	if err := w.ensureTableSchemaLocked(ctx, tableName, columnTypes, columnOrder); err != nil {
		mu.Unlock()
		return nil, nil, err
	}
	mu.Unlock()

	mu.RLock()
	columns, err = getTableColumns(ctx, w.duckDbx, tableName)
	if err != nil {
		mu.RUnlock()
		return nil, nil, fmt.Errorf("failed to get table columns: %w", err)
	}
	if !schemaCoversColumns(columns, columnOrder) {
		mu.RUnlock()
		return nil, nil, fmt.Errorf("table %s is missing expected columns after schema update", tableName)
	}
	return columns, mu.RUnlock, nil
}

func (w *DirectWriter) ensureTableSchemaLocked(ctx context.Context, tableName string, columnTypes map[string]string, columnOrder []string) error {
	columns, err := getTableColumns(ctx, w.duckDbx, tableName)
	if err != nil {
		if w.logger != nil {
			w.logger.Info("Creating table", slog.String("table", tableName), slog.Any("order", columnOrder), slog.Any("types", columnTypes))
		}
		if err := createTable(ctx, w.duckDbx, tableName, columnTypes, columnOrder); err != nil {
			return fmt.Errorf("failed to create table %s: %w", tableName, err)
		}
		// Re-read columns rather than returning early: if another node concurrently created the table
		// with a subset of columns, CREATE TABLE IF NOT EXISTS was a no-op and we still need ALTER TABLE.
		columns, err = getTableColumns(ctx, w.duckDbx, tableName)
		if err != nil {
			return fmt.Errorf("failed to inspect created table %s: %w", tableName, err)
		}
	}

	existingColumns := make(map[string]bool, len(columns))
	for _, col := range columns {
		existingColumns[col.ColumnName] = true
	}
	for _, column := range columnOrder {
		dataType, exists := columnTypes[column]
		if !exists || existingColumns[column] {
			continue
		}
		escapedTableName := escapeTableName(tableName)
		escapedColumnName := fmt.Sprintf("\"%s\"", util.EscapeSQLIdentifier(column))
		if w.logger != nil {
			w.logger.Info("Adding new column", slog.String("table", tableName), slog.String("column", column), slog.String("type", dataType))
		}
		alterSQL := fmt.Sprintf("ALTER TABLE %s ADD COLUMN IF NOT EXISTS %s %s", escapedTableName, escapedColumnName, dataType)
		if _, err := w.duckDbx.ExecContext(ctx, alterSQL); err != nil {
			return fmt.Errorf("failed to add new column %s: %w", column, err)
		}
	}
	return nil
}

// colTypeTracker tracks observed JSON value kinds in O(1) memory per column (avoiding O(N*M) slice allocation).
type colTypeTracker struct {
	hasAny      bool
	hasBool     bool
	hasNum      bool
	hasStr      bool
	hasPlainStr bool
	hasTS       bool
	hasDate     bool
	hasComplex  bool
}

func (t *colTypeTracker) observe(sample any) {
	if sample == nil {
		return
	}
	t.hasAny = true
	val := reflect.ValueOf(sample)
	switch val.Kind() {
	case reflect.Bool:
		t.hasBool = true
	case reflect.Float64,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		t.hasNum = true
	case reflect.String:
		t.hasStr = true
		strVal := sample.(string)
		if isTimestamp(strVal) {
			t.hasTS = true
		} else if isDate(strVal) {
			t.hasDate = true
		} else {
			t.hasPlainStr = true
		}
	case reflect.Map, reflect.Slice:
		t.hasComplex = true
	}
}

func (t *colTypeTracker) sqlType() string {
	if !t.hasAny {
		return SQL_TYPE_JSON
	}
	if t.hasBool && !t.hasStr && !t.hasNum && !t.hasComplex {
		return SQL_TYPE_BOOLEAN
	}
	if t.hasNum && !t.hasStr && !t.hasBool && !t.hasComplex {
		return SQL_TYPE_DOUBLE
	}
	if t.hasStr && !t.hasNum && !t.hasBool && !t.hasComplex {
		if t.hasTS && !t.hasDate && !t.hasPlainStr {
			return SQL_TYPE_TIMESTAMP
		}
		if t.hasDate && !t.hasTS && !t.hasPlainStr {
			return SQL_TYPE_DATE
		}
		return SQL_TYPE_VARCHAR
	}
	return SQL_TYPE_JSON
}

func validateColumnName(name string) error {
	if name == "" {
		return newClientError("column name cannot be empty")
	}
	if len(name) > MaxDirectIngestColumnNameLen {
		return newClientError("column name exceeds maximum length of %d characters", MaxDirectIngestColumnNameLen)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x20 || c == 0x7f {
			return newClientError("column name contains invalid control characters")
		}
	}
	return nil
}

func detectSchemaFromDirectRecords(records []DirectRecord) (map[string]string, []string, error) {
	if len(records) == 0 {
		return nil, nil, newClientError("cannot ingest empty batch")
	}

	trackers := make(map[string]*colTypeTracker)
	orderedColumns := []string{ID_COLUMN, TIMESTAMP_COLUMN}
	// Map lowercase column name -> canonical name to reject case-insensitive duplicates / collisions with _id/_ts.
	seenLower := map[string]string{
		strings.ToLower(ID_COLUMN):        ID_COLUMN,
		strings.ToLower(TIMESTAMP_COLUMN): TIMESTAMP_COLUMN,
	}

	for _, rec := range records {
		var jsonObj OrderedJSON
		if err := json.Unmarshal(rec.Data, &jsonObj); err != nil {
			return nil, nil, newClientError("invalid JSON payload")
		}

		for _, field := range jsonObj.Order {
			if field == ID_COLUMN || field == TIMESTAMP_COLUMN {
				continue
			}
			if err := validateColumnName(field); err != nil {
				return nil, nil, err
			}
			lowerField := strings.ToLower(field)
			if existing, ok := seenLower[lowerField]; ok {
				if existing != field {
					return nil, nil, newClientError("conflicting column name %q (collides case-insensitively with %q)", field, existing)
				}
			} else {
				if len(orderedColumns) >= MaxDirectIngestColumns {
					return nil, nil, newClientError("too many columns in batch: maximum is %d", MaxDirectIngestColumns)
				}
				seenLower[lowerField] = field
				orderedColumns = append(orderedColumns, field)
			}

			tr, exists := trackers[field]
			if !exists {
				tr = &colTypeTracker{}
				trackers[field] = tr
			}
			tr.observe(jsonObj.Data[field])
		}
	}

	columnTypes := make(map[string]string, len(orderedColumns))
	columnTypes[ID_COLUMN] = SQL_TYPE_VARCHAR
	columnTypes[TIMESTAMP_COLUMN] = SQL_TYPE_TIMESTAMP
	for field, tr := range trackers {
		columnTypes[field] = tr.sqlType()
	}
	return columnTypes, orderedColumns, nil
}

func extractRecordValues(rec DirectRecord, columns []ColInfo, encodeComplexAsJSON bool) ([]driver.Value, error) {
	var jsonData map[string]any
	if err := json.Unmarshal(rec.Data, &jsonData); err != nil {
		return nil, newClientError("invalid JSON payload")
	}

	fallbackTS := rec.Timestamp
	if fallbackTS.IsZero() {
		fallbackTS = time.Now().UTC()
	}

	values := make([]driver.Value, len(columns))
	for j, col := range columns {
		if col.ColumnName == ID_COLUMN {
			// rec.ID is the ID returned to the client (a non-empty string _id from the payload, or a
			// generated one), so prefer it to keep the stored _id consistent with the response.
			if rec.ID != "" {
				values[j] = rec.ID
			} else if id, ok := jsonData[ID_COLUMN].(string); ok && id != "" {
				values[j] = id
			} else {
				values[j] = cuid2.Generate()
			}
			continue
		}

		if col.ColumnName == TIMESTAMP_COLUMN {
			if ts, exists := jsonData[TIMESTAMP_COLUMN]; exists && ts != nil {
				switch v := ts.(type) {
				case string:
					parsed, err := parseTimestamp(v)
					if err != nil {
						return nil, newClientError("invalid _ts timestamp value")
					}
					values[j] = parsed
				case float64:
					values[j] = parseUnixTimestamp(v)
				case time.Time:
					values[j] = v
				default:
					values[j] = fallbackTS
				}
			} else {
				values[j] = fallbackTS
			}
			continue
		}

		value, exists := jsonData[col.ColumnName]
		if !exists || value == nil {
			if col.Null == "YES" {
				values[j] = nil
			} else {
				return nil, newClientError("missing required column %s", col.ColumnName)
			}
			continue
		}

		upperType := strings.ToUpper(col.Type)
		if strings.Contains(upperType, "TIMESTAMP") {
			switch v := value.(type) {
			case string:
				ts, err := parseTimestamp(v)
				if err != nil {
					return nil, newClientError("invalid timestamp value for column %s", col.ColumnName)
				}
				values[j] = ts
			case float64:
				values[j] = parseUnixTimestamp(v)
			default:
				return nil, newClientError("unsupported timestamp format for column %s", col.ColumnName)
			}
		} else if strings.Contains(upperType, "DATE") {
			switch v := value.(type) {
			case string:
				d, err := parseDate(v)
				if err != nil {
					return nil, newClientError("invalid date value for column %s", col.ColumnName)
				}
				values[j] = d
			default:
				return nil, newClientError("unsupported date format for column %s", col.ColumnName)
			}
		} else if encodeComplexAsJSON {
			// When writing via SQL INSERT into a JSON/JSONB column (e.g. attached Postgres),
			// ALL non-nil JSON values (including scalar strings, numbers, bools) must be JSON-encoded
			// so valid JSON text is sent to PostgreSQL's JSON parser.
			if strings.Contains(upperType, "JSON") {
				b, err := json.Marshal(value)
				if err != nil {
					return nil, newClientError("failed to encode JSON value for column %s", col.ColumnName)
				}
				values[j] = string(b)
			} else {
				switch value.(type) {
				case map[string]any, []any:
					b, err := json.Marshal(value)
					if err != nil {
						return nil, newClientError("failed to encode JSON value for column %s", col.ColumnName)
					}
					values[j] = string(b)
				default:
					values[j] = value
				}
			}
		} else {
			values[j] = value
		}
	}
	return values, nil
}

func (w *DirectWriter) insertWithAppender(ctx context.Context, catalog, schema, table string, columns []ColInfo, records []DirectRecord) error {
	// Pre-extract and validate ALL rows before opening the Appender so a mid-batch validation error
	// never flushes partial rows when closing the Appender.
	extracted := make([][]driver.Value, len(records))
	for i, rec := range records {
		values, err := extractRecordValues(rec, columns, false)
		if err != nil {
			return err
		}
		extracted[i] = values
	}

	conn, err := w.dbConnector.Connect(ctx)
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	defer conn.Close()

	// Wrap the Appender in an explicit transaction so mid-batch AppendRow or flush failures roll
	// back completely instead of committing partial chunks.
	beginTx, ok := conn.(driver.ConnBeginTx)
	if !ok {
		return fmt.Errorf("duckdb driver connection does not support BeginTx")
	}
	tx, err := beginTx.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		return fmt.Errorf("failed to begin ingest transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	appender, err := duckdb.NewAppender(conn, catalog, schema, table)
	if err != nil {
		return fmt.Errorf("failed to create appender: %w", err)
	}

	for _, values := range extracted {
		if err := appender.AppendRow(values...); err != nil {
			_ = appender.Clear()
			_ = appender.Close()
			return fmt.Errorf("failed to append row: %w", err)
		}
	}

	if err := appender.Close(); err != nil {
		return fmt.Errorf("failed to close appender: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit ingest transaction: %w", err)
	}
	committed = true
	return nil
}

func (w *DirectWriter) insertWithSQL(ctx context.Context, tableName string, columns []ColInfo, records []DirectRecord) error {
	escapedTable := escapeTableName(tableName)
	colNames := make([]string, len(columns))
	for i, c := range columns {
		colNames[i] = fmt.Sprintf("\"%s\"", util.EscapeSQLIdentifier(c.ColumnName))
	}

	tx, err := w.duckDbx.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin ingest transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Insert in chunks to stay well under SQL parameter limits.
	const maxParamsPerStmt = 1000
	colsPerRow := len(columns)
	if colsPerRow == 0 {
		return fmt.Errorf("table %s has no columns", tableName)
	}
	chunkSize := maxParamsPerStmt / colsPerRow
	if chunkSize < 1 {
		chunkSize = 1
	}

	for start := 0; start < len(records); start += chunkSize {
		end := start + chunkSize
		if end > len(records) {
			end = len(records)
		}
		chunk := records[start:end]

		var sb strings.Builder
		sb.WriteString("INSERT INTO ")
		sb.WriteString(escapedTable)
		sb.WriteString(" (")
		sb.WriteString(strings.Join(colNames, ", "))
		sb.WriteString(") VALUES ")

		args := make([]any, 0, len(chunk)*colsPerRow)
		for rIdx, rec := range chunk {
			if rIdx > 0 {
				sb.WriteString(", ")
			}
			values, err := extractRecordValues(rec, columns, true)
			if err != nil {
				return err
			}
			sb.WriteByte('(')
			for cIdx, v := range values {
				if cIdx > 0 {
					sb.WriteString(", ")
				}
				sb.WriteByte('?')
				args = append(args, v)
			}
			sb.WriteByte(')')
		}

		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return fmt.Errorf("failed to insert rows into %s: %w", tableName, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit ingest transaction: %w", err)
	}
	return nil
}

// DrainPendingNATS drains any unacknowledged messages from an existing NATS ingest consumer
// into DuckDB (or an attached remote DB via DirectWriter) during one-shot migration out of NATS.
func DrainPendingNATS(ctx context.Context, nc *nats.Conn, subjectPrefix, streamName, consumerName string, dbConnector *duckdb.Connector, duckDbx *sqlx.DB, logger *slog.Logger) error {
	return DrainPendingNATSWithOptions(ctx, nc, subjectPrefix, streamName, consumerName, dbConnector, duckDbx, logger, false, "")
}

// DrainPendingNATSWithOptions drains both never-delivered (NumPending) and delivered-but-unacked
// (NumAckPending) messages from an existing NATS ingest consumer during one-shot migration.
func DrainPendingNATSWithOptions(ctx context.Context, nc *nats.Conn, subjectPrefix, streamName, consumerName string, dbConnector *duckdb.Connector, duckDbx *sqlx.DB, logger *slog.Logger, rejectLocalDuckDB bool, protectedPostgresSchema string) error {
	if nc == nil || duckDbx == nil {
		return nil
	}
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	stream, err := js.Stream(ctx, streamName)
	if err != nil {
		if errors.Is(err, jetstream.ErrStreamNotFound) {
			return nil
		}
		return fmt.Errorf("failed to look up NATS ingest stream %q: %w", streamName, err)
	}
	consumer, err := stream.Consumer(ctx, consumerName)
	if err != nil {
		if errors.Is(err, jetstream.ErrConsumerNotFound) {
			return nil
		}
		return fmt.Errorf("failed to look up NATS ingest consumer %q: %w", consumerName, err)
	}
	info, err := consumer.Info(ctx)
	if err != nil {
		return fmt.Errorf("failed to inspect NATS ingest consumer %q: %w", consumerName, err)
	}
	if info.NumPending == 0 && info.NumAckPending == 0 {
		return nil
	}
	if logger != nil {
		logger.Info("Draining pending NATS ingest messages before migration",
			slog.Uint64("pending", info.NumPending),
			slog.Int("ack_pending", info.NumAckPending),
		)
	}

	ackWait := info.Config.AckWait
	if ackWait <= 0 {
		ackWait = 30 * time.Second
	}
	waitDeadline := time.Now().Add(ackWait + 5*time.Second)

	writer := NewDirectWriter(dbConnector, duckDbx, logger, rejectLocalDuckDB)
	if protectedPostgresSchema != "" {
		writer.SetProtectedPostgresSchema(protectedPostgresSchema)
	}

	nakMessages := func(msgs []jetstream.Msg) {
		for _, m := range msgs {
			_ = m.Nak()
		}
	}

	for {
		batch, err := consumer.FetchNoWait(BATCH_SIZE)
		if err != nil {
			return err
		}
		var msgs []jetstream.Msg
		for msg := range batch.Messages() {
			msgs = append(msgs, msg)
		}
		if err := batch.Error(); err != nil && !errors.Is(err, jetstream.ErrNoMessages) {
			nakMessages(msgs)
			return fmt.Errorf("error fetching NATS ingest batch: %w", err)
		}
		if len(msgs) == 0 {
			curInfo, infoErr := consumer.Info(ctx)
			if infoErr != nil {
				return fmt.Errorf("failed to re-inspect NATS ingest consumer %q: %w", consumerName, infoErr)
			}
			if curInfo.NumPending == 0 && curInfo.NumAckPending == 0 {
				return nil
			}
			if time.Now().After(waitDeadline) {
				return fmt.Errorf("timed out waiting for %d unacknowledged NATS ingest messages to redeliver", curInfo.NumAckPending)
			}
			// Wait briefly for in-flight NumAckPending messages to redeliver after AckWait.
			waitBatch, fetchErr := consumer.Fetch(BATCH_SIZE, jetstream.FetchMaxWait(2*time.Second))
			if fetchErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				continue
			}
			for msg := range waitBatch.Messages() {
				msgs = append(msgs, msg)
			}
			if len(msgs) == 0 {
				continue
			}
		}
		// Group messages by table name so DirectWriter handles both local DuckDB and attached remote DBs.
		byTable := make(map[string][]jetstream.Msg)
		var tableOrder []string
		for _, msg := range msgs {
			tbl := strings.TrimPrefix(msg.Subject(), subjectPrefix)
			if tbl == "" {
				_ = msg.Ack()
				continue
			}
			if _, ok := byTable[tbl]; !ok {
				tableOrder = append(tableOrder, tbl)
			}
			byTable[tbl] = append(byTable[tbl], msg)
		}
		for tIdx, tbl := range tableOrder {
			tblMsgs := byTable[tbl]
			records := make([]DirectRecord, 0, len(tblMsgs))
			for _, msg := range tblMsgs {
				id := msg.Headers().Get("Nats-Msg-Id")
				ts := time.Now().UTC()
				if meta, mErr := msg.Metadata(); mErr == nil {
					ts = meta.Timestamp.UTC()
				}
				records = append(records, DirectRecord{
					ID:        id,
					Timestamp: ts,
					Data:      msg.Data(),
				})
			}
			if err := writer.WriteBatch(ctx, tbl, records); err != nil {
				if ctx.Err() != nil {
					for _, remTbl := range tableOrder[tIdx:] {
						nakMessages(byTable[remTbl])
					}
					return ctx.Err()
				}
				// In Postgres mode, never silently drop messages rejected because they target local DuckDB.
				if rejectLocalDuckDB && strings.Contains(err.Error(), "ingesting into local DuckDB is not supported") {
					for _, remTbl := range tableOrder[tIdx:] {
						nakMessages(byTable[remTbl])
					}
					return fmt.Errorf("cannot migrate to Postgres with pending NATS ingest messages targeting local DuckDB table %s: %w", tbl, err)
				}
				// Retry one record at a time so a single malformed message cannot block the migration forever.
				if err := drainRecordsIndividually(ctx, writer, tbl, tblMsgs, records, logger); err != nil {
					for _, remTbl := range tableOrder[tIdx+1:] {
						nakMessages(byTable[remTbl])
					}
					return fmt.Errorf("failed to drain NATS ingest records for table %s: %w", tbl, err)
				}
				continue
			}
			for _, msg := range tblMsgs {
				_ = msg.Ack()
			}
		}
	}
}

// drainRecordsIndividually writes records one by one after a batch write failed. Records that fail are
// logged and dropped (terminated in NATS). If every record fails and none of the failures are
// client-safe validation errors, the failure is treated as systemic (e.g. DB unavailable) and returned.
func drainRecordsIndividually(ctx context.Context, writer *DirectWriter, tbl string, msgs []jetstream.Msg, records []DirectRecord, logger *slog.Logger) error {
	type failure struct {
		idx int
		err error
	}
	var failures []failure
	var lastSystemicErr error
	clientFailures := 0
	for i, rec := range records {
		if err := writer.WriteBatch(ctx, tbl, []DirectRecord{rec}); err != nil {
			if ctx.Err() != nil {
				for j := i; j < len(msgs); j++ {
					_ = msgs[j].Nak()
				}
				return ctx.Err()
			}
			var cse *clientSafeError
			if errors.As(err, &cse) {
				clientFailures++
			} else {
				lastSystemicErr = err
			}
			failures = append(failures, failure{idx: i, err: err})
			continue
		}
		_ = msgs[i].Ack()
	}
	if len(failures) == len(records) && clientFailures == 0 && lastSystemicErr != nil {
		for _, f := range failures {
			_ = msgs[f.idx].Nak()
		}
		return lastSystemicErr
	}
	for _, f := range failures {
		if logger != nil {
			logger.Warn("Dropping NATS ingest message that cannot be written during migration",
				slog.String("table", tbl),
				slog.String("id", records[f.idx].ID),
				slog.Any("error", f.err),
			)
		}
		_ = msgs[f.idx].Term()
	}
	return nil
}
