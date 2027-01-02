// SPDX-License-Identifier: MPL-2.0

package handler

import (
	"log/slog"
	"net/http"
	"shaper/server/core"
	"shaper/server/metrics"
	"shaper/server/web/webutil"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v5"
)

func RunTask(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		claims := c.Get("user").(*jwt.Token).Claims.(jwt.MapClaims)
		// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
		if _, hasId := claims["dashboardId"]; hasId {
			return c.JSONPretty(http.StatusUnauthorized, struct {
				Error string `json:"error"`
			}{Error: "Unauthorized"}, "  ")
		}
		if app.NoCustomSQL {
			webutil.SetErrorReason(c, metrics.ReasonFeatureDisabled)
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Custom SQL is disabled"}, "  ")
		}
		if app.NoEdit {
			webutil.SetErrorReason(c, metrics.ReasonFeatureDisabled)
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Editing is disabled"}, "  ")
		}

		var request struct {
			Content string `json:"content"`
		}
		if err := c.Bind(&request); err != nil {
			webutil.SetErrorReason(c, metrics.ReasonInvalidRequest)
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "Invalid request body"})
		}

		ctx := c.Request().Context()

		result, err := core.ManualTaskRun(app, ctx, request.Content)
		if err != nil {
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}

		return c.JSONPretty(http.StatusOK, result, "  ")
	}
}

func GetTask(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		claims := c.Get("user").(*jwt.Token).Claims.(jwt.MapClaims)
		idParam := c.Param("id")
		// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
		if _, hasId := claims["dashboardId"]; hasId {
			return c.JSONPretty(http.StatusUnauthorized, struct {
				Error string `json:"error"`
			}{Error: "Unauthorized"}, "  ")
		}
		result, err := core.GetTask(app, c.Request().Context(), idParam)
		if err != nil {
			c.Logger().Error("error getting task:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}
		return c.JSONPretty(http.StatusOK, result, "  ")
	}
}

func CreateTask(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		claims := c.Get("user").(*jwt.Token).Claims.(jwt.MapClaims)
		// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
		if _, hasId := claims["dashboardId"]; hasId {
			return c.JSONPretty(http.StatusUnauthorized,
				struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
		}
		if app.NoEdit || app.NoCustomSQL {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Editing is disabled"}, "  ")
		}

		var request struct {
			Name    string `json:"name"`
			Content string `json:"content"`
			Path    string `json:"path"`
		}
		if err := c.Bind(&request); err != nil {
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: "Invalid request"}, "  ")
		}

		// Validate task name
		if request.Name == "" {
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: "Task name is required"}, "  ")
		}

		_, err := core.ResolveFolderPath(app, c.Request().Context(), request.Path)
		if err != nil {
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
		}

		id, err := core.CreateTask(app, c.Request().Context(), request.Name, request.Content, request.Path, "")
		if err != nil {
			c.Logger().Error("error creating task:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
		}

		return c.JSONPretty(http.StatusCreated, struct {
			ID string `json:"id"`
		}{
			ID: id,
		}, "  ")
	}
}

func SaveTaskContent(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		claims := c.Get("user").(*jwt.Token).Claims.(jwt.MapClaims)
		// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
		if _, hasId := claims["dashboardId"]; hasId {
			return c.JSONPretty(http.StatusUnauthorized, struct {
				Error string `json:"error"`
			}{Error: "Unauthorized"}, "  ")
		}
		if app.NoEdit || app.NoCustomSQL {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Editing is disabled"}, "  ")
		}
		var request struct {
			Content string `json:"content"`
		}
		if err := c.Bind(&request); err != nil {
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: "Invalid request"}, "  ")
		}
		err := core.SaveTaskContent(app, c.Request().Context(), c.Param("id"), request.Content)
		if err != nil {
			c.Logger().Error("error saving task query:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}
		return c.JSON(http.StatusOK, map[string]bool{"ok": true})
	}
}

func SaveTaskName(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		claims := c.Get("user").(*jwt.Token).Claims.(jwt.MapClaims)
		// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
		if _, hasId := claims["dashboardId"]; hasId {
			return c.JSONPretty(http.StatusUnauthorized, struct {
				Error string `json:"error"`
			}{Error: "Unauthorized"}, "  ")
		}
		if app.NoEdit || app.NoCustomSQL {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Editing is disabled"}, "  ")
		}
		var request struct {
			Name string `json:"name"`
		}
		if err := c.Bind(&request); err != nil {
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: "Invalid request"}, "  ")
		}
		if request.Name == "" {
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: "Task name is required"}, "  ")
		}
		err := core.SaveTaskName(app, c.Request().Context(), c.Param("id"), request.Name)
		if err != nil {
			c.Logger().Error("error saving task name:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}
		return c.JSON(http.StatusOK, map[string]bool{"ok": true})
	}
}

func DeleteTask(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		claims := c.Get("user").(*jwt.Token).Claims.(jwt.MapClaims)
		// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
		if _, hasId := claims["dashboardId"]; hasId {
			return c.JSONPretty(http.StatusUnauthorized,
				struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
		}
		if app.NoEdit || app.NoCustomSQL {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Editing is disabled"}, "  ")
		}
		err := core.DeleteTask(app, c.Request().Context(), c.Param("id"))
		if err != nil {
			c.Logger().Error("error deleting task:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
		}
		return c.JSON(http.StatusOK, map[string]bool{"ok": true})
	}
}
