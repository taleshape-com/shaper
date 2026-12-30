// SPDX-License-Identifier: MPL-2.0

package handler

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"shaper/server/core"
	"shaper/server/util"
	"strings"

	"github.com/labstack/echo/v5"
)

// writeTracker wraps an io.Writer to record whether any response bytes have been written,
// providing a reliable committed check even if an intermediate middleware buffers writes
// or does not implement Unwrap().
type writeTracker struct {
	w       io.Writer
	written bool
}

func (t *writeTracker) Write(p []byte) (int, error) {
	if len(p) > 0 {
		t.written = true
	}
	return t.w.Write(p)
}

func ExecuteSQL(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		if app.NoCustomSQL {
			return c.JSONPretty(http.StatusForbidden,
				struct {
					Error string `json:"error"`
				}{Error: "Custom SQL is disabled"}, "  ")
		}

		var request struct {
			SQL string `json:"sql"`
		}
		if err := c.Bind(&request); err != nil {
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: "Invalid request body"}, "  ")
		}

		sql := strings.TrimSpace(request.SQL)
		if sql == "" {
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: "SQL is required"}, "  ")
		}

		// Strip comments and split queries to ensure only one query
		cleanSQL := util.StripSQLComments(sql)
		queries, err := util.SplitSQLQueries(cleanSQL)
		if err != nil {
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
		}

		if len(queries) != 1 {
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: "Only one SQL query is allowed"}, "  ")
		}

		if err := core.ValidateDashboardStatement(app, queries[0]); err != nil {
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
		}

		// Set headers for CSV file download
		c.Response().Header().Set(echo.HeaderContentType, "text/csv")
		c.Response().Header().Set("X-Content-Type-Options", "nosniff")
		c.Response().Header().Set("Transfer-Encoding", "chunked")

		tracker := &writeTracker{w: c.Response()}

		err = core.StreamSQLToCSV(app, c.Request().Context(), queries[0]+";", tracker)
		if err != nil {
			resp, unwrapErr := echo.UnwrapResponse(c.Response())
			committed := tracker.written || (unwrapErr == nil && resp.Committed)
			if !committed {
				c.Response().Header().Del("Transfer-Encoding")
				statusCode := http.StatusBadRequest
				if errors.Is(err, core.ErrQueryTimeout) {
					statusCode = http.StatusRequestTimeout
				} else if errors.Is(err, core.ErrDownloadTooLarge) || errors.Is(err, core.ErrDownloadTooManyRows) {
					statusCode = http.StatusRequestEntityTooLarge
				}
				return c.JSONPretty(statusCode,
					struct {
						Error string `json:"error"`
					}{Error: err.Error()}, "  ")
			}
			// If already committed, we can't do much but log
			c.Logger().Error("Error streaming SQL result:", slog.Any("error", err))
			return err
		}

		return nil
	}
}
