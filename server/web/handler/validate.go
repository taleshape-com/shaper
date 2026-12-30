// SPDX-License-Identifier: MPL-2.0

package handler

import (
	"net/http"
	"shaper/server/core"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v5"
)

type ValidateRequest struct {
	Type string `json:"type"`
	SQL  string `json:"sql"`
	// StaticOnly only binds/plans data-reading queries without executing them.
	// Side-effect statements (e.g. SET VARIABLE, CREATE TEMP TABLE/VIEW, CALL)
	// still execute so later statements can bind against them.
	StaticOnly bool `json:"staticOnly,omitempty"`
	// DryRun is the deprecated name of StaticOnly.
	DryRun bool `json:"dryRun,omitempty"`
}

type ValidateResponse struct {
	Valid    bool     `json:"valid"`
	Duration int64    `json:"duration,omitempty"`
	Error    string   `json:"error,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

func Validate(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		ctxUser := c.Get("user")
		if ctxUser != nil {
			claims := ctxUser.(*jwt.Token).Claims.(jwt.MapClaims)
			// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
			if _, hasId := claims["dashboardId"]; hasId {
				return c.JSONPretty(http.StatusUnauthorized, struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
			}
		}

		if app.NoCustomSQL {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Custom SQL is disabled"}, "  ")
		}

		var req ValidateRequest
		if err := c.Bind(&req); err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "Invalid request body"})
		}

		if req.Type == "task" {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "Task validation is currently not supported"})
		}

		if req.Type != "dashboard" {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "Invalid type. Must be 'dashboard' or 'task'"})
		}

		ctx := c.Request().Context()
		actor := core.ActorFromContext(ctx)
		// Fail closed: redact runtime errors and omit exact timing unless the
		// caller has data-reading permission (unscoped user session, no-auth, or
		// an API key granted data:query / dashboard:read).
		canReadData := actor != nil && actor.CanReadData(ctx, app.Sqlite)
		redact := !canReadData

		start := time.Now()
		usesLegacy, err := core.ValidateDashboardWithResult(app, ctx, req.SQL, core.ValidateOptions{
			RedactDataErrors: redact,
			StaticOnly:       req.StaticOnly || req.DryRun,
		})
		var duration int64
		if !redact {
			duration = time.Since(start).Milliseconds()
		}

		var warnings []string
		if ctx.Err() == nil && !app.NoTypeTagSyntax && (core.ContainsLegacyTypeTagSyntax(req.SQL) || (!redact && usesLegacy)) {
			warnings = append(warnings, "Deprecated SQL type-tag syntax (::TYPE / BOXPLOT) detected. Migrate to #tag column-name syntax before v1.0 (https://taleshape.com/shaper/docs/dashboard-sql-reference/).")
		}

		if err != nil {
			return c.JSON(http.StatusOK, ValidateResponse{
				Valid:    false,
				Error:    err.Error(),
				Duration: duration,
				Warnings: warnings,
			})
		}

		return c.JSON(http.StatusOK, ValidateResponse{
			Valid:    true,
			Duration: duration,
			Warnings: warnings,
		})
	}
}
