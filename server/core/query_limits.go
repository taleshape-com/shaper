// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"crypto/rand"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"shaper/server/util"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
)

const (
	// Render path defaults
	DefaultQueryTimeout      = 5 * time.Minute
	DefaultQueryMaxBytes     = 25 * 1024 * 1024 // 25 MiB per query
	DefaultDashboardMaxBytes = 50 * 1024 * 1024 // 50 MiB cumulative per dashboard render

	// Download path defaults (CSV, JSON, /api/sql)
	DefaultDownloadTimeout  = 15 * time.Minute
	DefaultDownloadMaxRows  = 10_000_000
	DefaultDownloadMaxBytes = 1024 * 1024 * 1024 // 1 GiB

	// XLSX files are streamed via excelize.StreamWriter; account for per-cell XML/workbook overhead
	DefaultXLSXMaxRows    = 1_000_000
	DefaultXLSXMaxBytes   = 250 * 1024 * 1024 // 250 MiB of estimated workbook/cell bytes
	xlsxCellOverheadBytes = 128               // per-cell XML/style/struct overhead in XLSX workbooks

	varCleanupTimeout = 5 * time.Second

	shaperBudgetUDFName         = "_shaper_check_budget"
	shaperBudgetExceededMessage = "SHAPER_RESULT_BUDGET_EXCEEDED"
)

var (
	ErrQueryTimeout        = errors.New("query execution timed out")
	ErrQueryResultTooLarge = errors.New("query result exceeded maximum size limit")
	ErrDownloadTooLarge    = errors.New("download exceeded maximum size limit")
	ErrDownloadTooManyRows = errors.New("download exceeded maximum row limit")
)

func (app *App) queryTimeout() time.Duration {
	if app != nil && app.QueryTimeout > 0 {
		return app.QueryTimeout
	}
	return DefaultQueryTimeout
}

func (app *App) downloadTimeout() time.Duration {
	if app != nil && app.DownloadTimeout > 0 {
		return app.DownloadTimeout
	}
	return DefaultDownloadTimeout
}

func (app *App) queryMaxRows() int {
	if app != nil && app.QueryMaxRows > 0 {
		return app.QueryMaxRows
	}
	return QUERY_MAX_ROWS
}

func (app *App) queryMaxBytes() int64 {
	if app != nil && app.QueryMaxBytes > 0 {
		return app.QueryMaxBytes
	}
	return DefaultQueryMaxBytes
}

func (app *App) dashboardMaxBytes() int64 {
	if app != nil && app.DashboardMaxBytes > 0 {
		return app.DashboardMaxBytes
	}
	limit := int64(DefaultDashboardMaxBytes)
	if perQuery := app.queryMaxBytes(); perQuery > limit {
		return perQuery
	}
	return limit
}

func (app *App) downloadMaxRows() int {
	if app != nil && app.DownloadMaxRows > 0 {
		return app.DownloadMaxRows
	}
	return DefaultDownloadMaxRows
}

func (app *App) downloadMaxBytes() int64 {
	if app != nil && app.DownloadMaxBytes > 0 {
		return app.DownloadMaxBytes
	}
	return DefaultDownloadMaxBytes
}

func (app *App) xlsxMaxRows() int {
	limit := app.downloadMaxRows()
	if limit > DefaultXLSXMaxRows {
		return DefaultXLSXMaxRows
	}
	return limit
}

func (app *App) xlsxMaxBytes() int64 {
	limit := app.downloadMaxBytes()
	if limit > DefaultXLSXMaxBytes {
		return DefaultXLSXMaxBytes
	}
	return limit
}

// withQueryTimeout returns a child context bounded by timeout unless ctx already
// has a tighter deadline.
func withQueryTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return ctx, func() {}
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= timeout {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

// wrapQueryTimeoutErr normalizes DuckDB interrupt/deadline errors caused by a
// statement timeout into ErrQueryTimeout so callers can detect it reliably.
func wrapQueryTimeoutErr(queryCtx context.Context, parentCtx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrQueryTimeout) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		(errors.Is(queryCtx.Err(), context.DeadlineExceeded) && parentCtx.Err() == nil) {
		return fmt.Errorf("%w: %w", ErrQueryTimeout, err)
	}
	return err
}

// cleanupContext returns a short-lived non-cancelled context derived from parentCtx
// for cleaning up DuckDB session variables even after a statement timed out.
func cleanupContext(parentCtx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parentCtx), varCleanupTimeout)
}

// limitedWriter enforces a strict byte cap on streamed output. No bytes are
// written to the underlying writer once writing p would exceed max.
type limitedWriter struct {
	w       io.Writer
	max     int64
	written int64
}

func (lw *limitedWriter) Write(p []byte) (int, error) {
	if lw.max > 0 && int64(len(p)) > lw.max-lw.written {
		return 0, fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, lw.max)
	}
	n, err := lw.w.Write(p)
	lw.written += int64(n)
	return n, err
}

// estimateRowBytesBounded estimates the byte footprint of a scanned result row
// using an iterative worklist (no depth cutoff bypass), stopping early as soon
// as the estimate exceeds budget (when budget > 0). Returns (bytes, exceeded).
func estimateRowBytesBounded(row []any, budget int64) (int64, bool) {
	total := int64(16) // base per-row overhead
	if budget > 0 && total > budget {
		return total, true
	}
	stack := make([]any, 0, len(row))
	for _, v := range row {
		stack = append(stack, v)
	}
	return estimateStackBytes(stack, total, budget)
}

func estimateValueBytesBounded(v any, budget int64) (int64, bool) {
	return estimateStackBytes([]any{v}, 0, budget)
}

func estimateStackBytes(stack []any, total int64, budget int64) (int64, bool) {
	for len(stack) > 0 {
		last := len(stack) - 1
		v := stack[last]
		stack = stack[:last]

		if v == nil {
			total += 8
		} else {
			switch val := v.(type) {
			case string:
				total += int64(len(val)) + 16
			case []byte:
				total += int64(len(val)) + 16
			case bool,
				int, int8, int16, int32, int64,
				uint, uint8, uint16, uint32, uint64,
				float32, float64,
				duckdb.Decimal,
				duckdb.UUID:
				total += 16
			case time.Time, duckdb.Interval:
				total += 32
			case *big.Int:
				if val == nil {
					total += 8
				} else {
					total += int64(len(val.Bits())*8) + 16
				}
			case duckdb.Union:
				total += 16
				stack = append(stack, val.Value)
			case []any:
				total += 16
				stack = append(stack, val...)
			case map[string]any:
				total += 16
				for k, item := range val {
					total += int64(len(k)) + 16
					stack = append(stack, item)
				}
			case duckdb.Map:
				total += 16
				for k, item := range val {
					total += 16
					stack = append(stack, k, item)
				}
			case duckdb.OrderedMap:
				keys := val.Keys()
				vals := val.Values()
				total += 16 + int64(len(keys))*16
				stack = append(stack, keys...)
				stack = append(stack, vals...)
			case *duckdb.OrderedMap:
				if val == nil {
					total += 8
				} else {
					keys := val.Keys()
					vals := val.Values()
					total += 16 + int64(len(keys))*16
					stack = append(stack, keys...)
					stack = append(stack, vals...)
				}
			default:
				total += int64(len(fmt.Sprint(val))) + 16
			}
		}

		if budget > 0 && total > budget {
			return total, true
		}
	}
	return total, false
}

// estimateXLSXRowBytesBounded estimates the workbook footprint of a row written
// to an XLSX sheet, charging per-cell overhead and XML entity expansion in
// addition to cell value bytes so millions of small, NULL, or XML-escaped cells
// cannot undercount real memory/disk usage.
func estimateXLSXRowBytesBounded(row []any, budget int64) (int64, bool) {
	overhead := int64(len(row)) * xlsxCellOverheadBytes
	if budget > 0 && overhead > budget {
		return overhead, true
	}
	remaining := int64(0)
	if budget > 0 {
		remaining = budget - overhead
	}
	valBytes, exceeded := estimateRowBytesBounded(row, remaining)
	total := overhead + valBytes
	if exceeded || (budget > 0 && total > budget) {
		return total, true
	}
	// Account for XML entity expansion (&, <, >, ", ' expand by up to 5 bytes each).
	for _, cell := range row {
		switch v := cell.(type) {
		case string:
			for i := 0; i < len(v); i++ {
				switch v[i] {
				case '&', '<', '>', '"', '\'':
					total += 5
					if budget > 0 && total > budget {
						return total, true
					}
				}
			}
		case []byte:
			for i := 0; i < len(v); i++ {
				switch v[i] {
				case '&', '<', '>', '"', '\'':
					total += 5
					if budget > 0 && total > budget {
						return total, true
					}
				}
			}
		}
	}
	return total, false
}

type queryBudgetState struct {
	rem      atomic.Int64
	exceeded atomic.Bool
}

var (
	activeQueryBudgets  sync.Map // int64 -> *queryBudgetState
	registeredBudgetDBs sync.Map // *sqlx.DB -> bool
	budgetUDFRegMu      sync.Mutex
)

type queryBudgetScalarUDF struct{}

func (*queryBudgetScalarUDF) Config() duckdb.ScalarFuncConfig {
	int64Type, _ := duckdb.NewTypeInfo(duckdb.TYPE_BIGINT)
	varcharType, _ := duckdb.NewTypeInfo(duckdb.TYPE_VARCHAR)
	boolType, _ := duckdb.NewTypeInfo(duckdb.TYPE_BOOLEAN)
	return duckdb.ScalarFuncConfig{
		InputTypeInfos:      []duckdb.TypeInfo{int64Type, varcharType},
		ResultTypeInfo:      boolType,
		Volatile:            true,
		SpecialNullHandling: true,
	}
}

func (*queryBudgetScalarUDF) Executor() duckdb.ScalarFuncExecutor {
	return duckdb.ScalarFuncExecutor{
		RowExecutor: func(values []driver.Value) (any, error) {
			if len(values) < 2 || values[0] == nil {
				return true, nil
			}
			id, ok := values[0].(int64)
			if !ok {
				return true, nil
			}
			raw, loaded := activeQueryBudgets.Load(id)
			if !loaded {
				return true, nil
			}
			state := raw.(*queryBudgetState)
			var n int64 = 16
			if values[1] != nil {
				switch v := values[1].(type) {
				case string:
					n += int64(len(v))
				case []byte:
					n += int64(len(v))
				}
			}
			if state.rem.Add(-n) < 0 {
				state.exceeded.Store(true)
				return nil, errors.New(shaperBudgetExceededMessage)
			}
			return true, nil
		},
	}
}

func randomBudgetToken() int64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		// Keep positive non-zero int64
		v := int64(binary.LittleEndian.Uint64(b[:]) & 0x7fffffffffffffff)
		if v != 0 {
			return v
		}
	}
	return time.Now().UnixNano()
}

// ensureBudgetUDFForDB registers _shaper_check_budget once per *sqlx.DB in
// system.main so per-query connections never leak cgo handles, contend on the
// catalog write lock, or fail inside read-only transactions.
func ensureBudgetUDFForDB(ctx context.Context, db *sqlx.DB) bool {
	if db == nil {
		return false
	}
	if _, ok := registeredBudgetDBs.Load(db); ok {
		return true
	}
	budgetUDFRegMu.Lock()
	defer budgetUDFRegMu.Unlock()
	if _, ok := registeredBudgetDBs.Load(db); ok {
		return true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return false
	}
	defer conn.Close()
	err = duckdb.RegisterScalarUDF(conn, shaperBudgetUDFName, &queryBudgetScalarUDF{})
	if err != nil && !strings.Contains(strings.ToLower(err.Error()), "already exists") {
		return false
	}
	registeredBudgetDBs.Store(db, true)
	return true
}

func unregisterBudgetUDFForDB(db *sqlx.DB) {
	if db != nil {
		registeredBudgetDBs.Delete(db)
	}
}

func (app *App) hasBudgetUDF(ctx context.Context) bool {
	if app == nil {
		return false
	}
	if app.DuckDBDSN == ":memory:" {
		// GetDuckDB calls initDuckDB, which registers the budget UDF on each ephemeral DB.
		return true
	}
	return ensureBudgetUDFForDB(ctx, app.DuckDB)
}

// isBudgetExceededErr reports whether err was raised by the in-engine DuckDB
// streaming byte budget guard.
func isBudgetExceededErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), shaperBudgetExceededMessage)
}

// prepareBoundedSelectQuery wraps a single SELECT-class statement so DuckDB
// itself enforces the row limit (LIMIT maxRows+1) and, when inEngineMaxBytes > 0
// and useBudgetUDF is true, aborts execution mid-stream via a scalar UDF in
// system.main as soon as cumulative row bytes exceed the in-engine budget.
//
// Non-SELECT statements (CREATE TEMP, SET, PIVOT, EXPLAIN, SHOW, DESCRIBE,
// SUMMARIZE, CALL, etc.) are returned unchanged with no-op callbacks.
func prepareBoundedSelectQuery(useBudgetUDF bool, sqlString string, maxRows int, inEngineMaxBytes int64) (wrappedSQL string, isExceeded func() bool, cleanup func()) {
	noop := func() {}
	neverExceeded := func() bool { return false }
	trimmed := strings.TrimSpace(sqlString)
	for strings.HasSuffix(trimmed, ";") {
		trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, ";"))
	}
	if trimmed == "" || (maxRows <= 0 && inEngineMaxBytes <= 0) {
		return sqlString, neverExceeded, noop
	}
	// DuckDB's serializer parses SHOW/DESCRIBE/DESC/SUMMARIZE as SELECT_NODE,
	// which cannot safely be wrapped inside a derived table subquery.
	normUpper := strings.ToUpper(strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(trimmed)))
	if matchesPrefix(normUpper, []string{"SHOW"}) ||
		matchesPrefix(normUpper, []string{"DESCRIBE"}) ||
		matchesPrefix(normUpper, []string{"DESC"}) ||
		matchesPrefix(normUpper, []string{"SUMMARIZE"}) {
		return sqlString, neverExceeded, noop
	}
	isSelect, _, dupAliases, err := inspectSelectAST(trimmed)
	if err != nil || !isSelect {
		return sqlString, neverExceeded, noop
	}

	outerSelect := "*"
	if len(dupAliases) > 0 {
		parts := make([]string, len(dupAliases))
		for i, alias := range dupAliases {
			if alias != "" {
				parts[i] = fmt.Sprintf(`#%d AS "%s"`, i+1, util.EscapeSQLIdentifier(alias))
			} else {
				parts[i] = fmt.Sprintf("#%d", i+1)
			}
		}
		outerSelect = strings.Join(parts, ", ")
	}

	token := randomBudgetToken()
	inner := fmt.Sprintf("SELECT * FROM (%s\n) AS _shaper_q_%d", trimmed, token)
	if maxRows > 0 {
		inner = fmt.Sprintf("%s LIMIT %d", inner, maxRows+1)
	}
	if inEngineMaxBytes > 0 && useBudgetUDF {
		state := &queryBudgetState{}
		state.rem.Store(inEngineMaxBytes)
		activeQueryBudgets.Store(token, state)
		wrapped := fmt.Sprintf(
			"SELECT %s FROM (%s) AS _shaper_lim_%d WHERE system.main.%s(%d, CAST(_shaper_lim_%d AS VARCHAR))",
			outerSelect, inner, token, shaperBudgetUDFName, token, token,
		)
		return wrapped, state.exceeded.Load, func() { activeQueryBudgets.Delete(token) }
	}
	if outerSelect != "*" {
		return fmt.Sprintf("SELECT %s FROM (%s) AS _shaper_lim_%d", outerSelect, inner, token), neverExceeded, noop
	}
	return inner, neverExceeded, noop
}

func inEngineRenderBudget(effectiveMaxBytes int64) int64 {
	if effectiveMaxBytes <= 0 {
		return 0
	}
	slack := effectiveMaxBytes / 8
	if slack > 1024*1024 {
		slack = 1024 * 1024
	}
	return effectiveMaxBytes + slack
}

func inEngineDownloadBudget(maxBytes int64) int64 {
	if maxBytes <= 0 {
		return 0
	}
	slack := maxBytes * 2
	if slack > 128*1024*1024 {
		slack = 128 * 1024 * 1024
	}
	return maxBytes + slack
}
