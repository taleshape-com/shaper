// SPDX-License-Identifier: MPL-2.0

package handler

import (
	"net/http"
	"shaper/server/core"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v5"
)

func GetSchema(app *core.App) echo.HandlerFunc {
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
		ignore := c.QueryParams()["ignore"]
		res, err := app.GetSchema(c.Request().Context(), ignore)
		if err != nil {
			return c.JSONPretty(http.StatusInternalServerError, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}
		return c.JSONPretty(http.StatusOK, res, "  ")
	}
}
