// SPDX-License-Identifier: MPL-2.0

package web

import (
	"context"
	"errors"
	"net/http"
	"shaper/server/core"
	"shaper/server/metrics"
	"shaper/server/web/webutil"
	"strings"
	"time"

	echojwt "github.com/labstack/echo-jwt/v5"
	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
)

func httpMetricsMiddleware() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			start := time.Now()
			err := next(c)
			elapsed := time.Since(start)

			_, status := echo.ResolveResponseStatus(c.Response(), err)

			route := strings.ToValidUTF8(c.Path(), "\uFFFD")
			if route == "" {
				switch status {
				case http.StatusNotFound:
					route = "not_found"
				case http.StatusMethodNotAllowed:
					route = "method_not_allowed"
				default:
					route = "unknown"
				}
			}

			var errReason string
			if status >= 400 || err != nil || webutil.ErrorReason(c) != "" {
				errReason = classifyHTTPErrorReason(c, status, err)
			}

			metrics.RecordHTTPRequest(
				c.Request().Context(),
				c.Request().Method,
				route,
				status,
				elapsed,
				errReason,
			)

			return err
		}
	}
}

func classifyHTTPErrorReason(c *echo.Context, status int, err error) string {
	if reason := webutil.ErrorReason(c); reason != "" {
		return reason
	}

	if err != nil {
		var panicErr *middleware.PanicStackError
		if errors.As(err, &panicErr) {
			return metrics.ReasonPanic
		}
		if errors.Is(err, core.ErrQueryTimeout) {
			return metrics.ReasonQueryTimeout
		}
		if errors.Is(err, core.ErrQueryResultTooLarge) ||
			errors.Is(err, core.ErrDownloadTooLarge) ||
			errors.Is(err, core.ErrDownloadTooManyRows) {
			return metrics.ReasonResultTooLarge
		}
		if errors.Is(err, core.ErrDashboardNotFound) {
			return metrics.ReasonNotFound
		}
		if errors.Is(err, core.ErrInvalidCredentials) {
			return metrics.ReasonInvalidCredentials
		}
		if errors.Is(err, context.Canceled) {
			return metrics.ReasonClientCanceled
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return metrics.ReasonTimeout
		}

		if errors.Is(err, echojwt.ErrJWTMissing) {
			return metrics.ReasonMissingToken
		}
		var extractErr *echojwt.TokenExtractionError
		if errors.As(err, &extractErr) {
			return metrics.ReasonMissingToken
		}
		if errors.Is(err, echojwt.ErrJWTInvalid) {
			return metrics.ReasonInvalidToken
		}
		var tokenErr *echojwt.TokenError
		if errors.As(err, &tokenErr) {
			return metrics.ReasonInvalidToken
		}
		var parseErr *echojwt.TokenParsingError
		if errors.As(err, &parseErr) {
			return metrics.ReasonInvalidToken
		}
		var keyExtractErr *middleware.ValueExtractorError
		if errors.As(err, &keyExtractErr) {
			return metrics.ReasonMissingAPIKey
		}

		if status == http.StatusRequestEntityTooLarge {
			return metrics.ReasonBodyTooLarge
		}
		if status < 400 {
			// Mid-stream error after a 2xx response was already committed.
			return metrics.ReasonStreamError
		}
	}

	return metrics.DefaultReasonForHTTPStatus(status)
}

func metricsHandler() echo.HandlerFunc {
	return func(c *echo.Context) error {
		metrics.Handler().ServeHTTP(c.Response(), c.Request())
		return nil
	}
}
