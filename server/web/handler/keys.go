// SPDX-License-Identifier: MPL-2.0

package handler

import (
	"log/slog"
	"net/http"
	"shaper/server/core"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v5"
)

func ListAPIKeys(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		claims := c.Get("user").(*jwt.Token).Claims.(jwt.MapClaims)
		// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
		if _, hasId := claims["dashboardId"]; hasId {
			return c.JSONPretty(http.StatusUnauthorized, struct {
				Error string `json:"error"`
			}{Error: "Unauthorized"}, "  ")
		}
		result, err := core.ListAPIKeys(app, c.Request().Context())
		if err != nil {
			c.Logger().Error("error listing api keys:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}
		return c.JSONPretty(http.StatusOK, result, "  ")
	}
}

func CreateAPIKey(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		claims := c.Get("user").(*jwt.Token).Claims.(jwt.MapClaims)
		// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
		if _, hasId := claims["dashboardId"]; hasId {
			return c.JSONPretty(http.StatusUnauthorized,
				struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
		}

		var request struct {
			Name        string   `json:"name"`
			Permissions []string `json:"permissions"`
		}
		if err := c.Bind(&request); err != nil {
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: "Invalid request"}, "  ")
		}

		// Validate name
		if request.Name == "" {
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: "API key name is required"}, "  ")
		}

		id, key, err := core.CreateAPIKey(app, c.Request().Context(), request.Name, request.Permissions)
		if err != nil {
			c.Logger().Error("error creating api key:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
		}

		return c.JSONPretty(http.StatusCreated, struct {
			ID  string `json:"id"`
			Key string `json:"key"`
		}{
			ID:  id,
			Key: key,
		}, "  ")
	}
}

func UpdateAPIKeyPermissions(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		claims := c.Get("user").(*jwt.Token).Claims.(jwt.MapClaims)
		// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
		if _, hasId := claims["dashboardId"]; hasId {
			return c.JSONPretty(http.StatusUnauthorized,
				struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
		}

		var request struct {
			Permissions []string `json:"permissions"`
		}
		if err := c.Bind(&request); err != nil {
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: "Invalid request"}, "  ")
		}

		err := core.UpdateAPIKeyPermissions(app, c.Request().Context(), c.Param("id"), request.Permissions)
		if err != nil {
			c.Logger().Error("error updating api key permissions:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
		}

		return c.JSONPretty(http.StatusOK, struct {
			Updated bool `json:"updated"`
		}{Updated: true}, "  ")
	}
}

func DeleteAPIKey(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		claims := c.Get("user").(*jwt.Token).Claims.(jwt.MapClaims)
		// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
		if _, hasId := claims["dashboardId"]; hasId {
			return c.JSONPretty(http.StatusUnauthorized,
				struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
		}

		err := core.DeleteAPIKey(app, c.Request().Context(), c.Param("id"))
		if err != nil {
			c.Logger().Error("error deleting api key:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
		}

		return c.JSONPretty(http.StatusOK, struct {
			Deleted bool `json:"deleted"`
		}{Deleted: true}, "  ")
	}
}
