// SPDX-License-Identifier: MPL-2.0

package handler

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"shaper/server/core"
	"shaper/server/pdf"
	"shaper/server/web/webutil"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	echojwt "github.com/labstack/echo-jwt/v5"
	"github.com/labstack/echo/v5"
)

type DownloadIntent struct {
	Type        string     `json:"type"`
	DashboardID string     `json:"dashboardId"`
	QueryID     int        `json:"queryId"`
	QueryParams url.Values `json:"queryParams"`
	JWTToken    string     `json:"jwtToken"`
}

func parseDownloadFileType(filename string) (string, bool) {
	parts := strings.Split(filename, ".")
	if len(parts) <= 1 {
		return "", false
	}
	return normalizeDownloadFileType(parts[len(parts)-1])
}

func normalizeDownloadFileType(fileType string) (string, bool) {
	switch strings.ToLower(fileType) {
	case "pdf":
		return "pdf", true
	case "csv":
		return "csv", true
	case "xlsx":
		return "xlsx", true
	case "json":
		return "json", true
	case "png":
		return "png", true
	default:
		return "", false
	}
}

func CreateDashboard(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		actor := core.ActorFromContext(c.Request().Context())

		if userToken, ok := c.Get("user").(*jwt.Token); ok {
			claims := userToken.Claims.(jwt.MapClaims)
			// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
			if _, hasId := claims["dashboardId"]; hasId {
				return c.JSONPretty(http.StatusUnauthorized,
					struct {
						Error string `json:"error"`
					}{Error: "Unauthorized"}, "  ")
			}
		}

		var request struct {
			Name      string `json:"name"`
			Content   string `json:"content"`
			Path      string `json:"path"`
			Temporary bool   `json:"temporary"`
		}
		if err := c.Bind(&request); err != nil {
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: "Invalid request"}, "  ")
		}

		// API keys and scoped tokens can only create temporary dashboards
		if actor != nil && (actor.Type == core.ActorAPIKey || actor.Type == core.ActorAPIToken || actor.IsScoped()) && !request.Temporary {
			return c.JSONPretty(http.StatusForbidden,
				struct {
					Error string `json:"error"`
				}{Error: "API keys and scoped tokens are only allowed to create temporary dashboards"}, "  ")
		}

		// Allow creating temporary dashboards even if editing is disabled (unless custom SQL is disabled).
		if request.Temporary && app.NoCustomSQL {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Custom SQL is disabled"}, "  ")
		}
		if (app.NoEdit || app.NoCustomSQL) && !request.Temporary {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Editing is disabled"}, "  ")
		}

		// Validate dashboard name
		if !request.Temporary && request.Name == "" {
			return c.JSONPretty(http.StatusBadRequest,
				struct {
					Error string `json:"error"`
				}{Error: "Dashboard name is required"}, "  ")
		}

		// Make sure folder exists
		if !request.Temporary {
			_, err := core.ResolveFolderPath(app, c.Request().Context(), request.Path)
			if err != nil {
				return c.JSONPretty(http.StatusBadRequest,
					struct {
						Error string `json:"error"`
					}{Error: err.Error()}, "  ")
			}
		}

		id, err := core.CreateDashboard(app, c.Request().Context(), request.Name, request.Content, request.Path, request.Temporary, "")
		if err != nil {
			if errors.Is(err, core.ErrTmpDashboardQuotaExceeded) {
				return c.JSONPretty(http.StatusTooManyRequests,
					struct {
						Error string `json:"error"`
					}{Error: err.Error()}, "  ")
			}
			c.Logger().Error("error creating dashboard:", slog.Any("error", err))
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

func GetDashboardInfo(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		claims := c.Get("user").(*jwt.Token).Claims.(jwt.MapClaims)
		// Embedding JWTs that are fixed to a dashboardId are not allowed to edit the board
		// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
		if _, hasId := claims["dashboardId"]; hasId {
			return c.JSONPretty(http.StatusUnauthorized, struct {
				Error string `json:"error"`
			}{Error: "Unauthorized"}, "  ")
		}

		idParam := c.Param("id")
		if app.NoCustomSQL && strings.HasPrefix(idParam, core.TMP_DASHBOARD_PREFIX) {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Custom SQL is disabled"}, "  ")
		}

		dashboard, err := core.GetDashboardInfo(app, c.Request().Context(), idParam)
		if err != nil {
			if errors.Is(err, core.ErrDashboardNotFound) {
				return c.JSONPretty(http.StatusNotFound, struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
			}
			c.Logger().Error("error getting dashboard query:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}

		return c.JSON(http.StatusOK, dashboard)
	}
}

func SaveDashboardName(app *core.App) echo.HandlerFunc {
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
			}{Error: "Dashboard name is required"}, "  ")
		}

		err := core.SaveDashboardName(app, c.Request().Context(), c.Param("id"), request.Name)
		if err != nil {
			if errors.Is(err, core.ErrDashboardNotFound) {
				return c.JSONPretty(http.StatusNotFound, struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
			}
			c.Logger().Error("error saving dashboard name:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}

		return c.JSON(http.StatusOK, map[string]bool{"ok": true})
	}
}

func SaveDashboardVisibility(app *core.App) echo.HandlerFunc {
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
			Visibility string `json:"visibility"`
		}
		if err := c.Bind(&request); err != nil {
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: "Invalid request"}, "  ")
		}

		err := core.SaveDashboardVisibility(app, c.Request().Context(), c.Param("id"), request.Visibility)
		if err != nil {
			if errors.Is(err, core.ErrDashboardNotFound) {
				return c.JSONPretty(http.StatusNotFound, struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
			}
			c.Logger().Error("error saving visibility:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}

		return c.JSON(http.StatusOK, map[string]bool{"ok": true})
	}
}

func SaveDashboardPassword(app *core.App) echo.HandlerFunc {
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
			Password string `json:"password"`
		}
		if err := c.Bind(&request); err != nil {
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: "Invalid request"}, "  ")
		}

		if request.Password == "" {
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: "Password is required"}, "  ")
		}
		if len(request.Password) < core.MinSharePasswordLength {
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: fmt.Sprintf("Password must be at least %d characters long", core.MinSharePasswordLength)}, "  ")
		}

		err := core.SaveDashboardPassword(app, c.Request().Context(), c.Param("id"), request.Password)
		if err != nil {
			if errors.Is(err, core.ErrDashboardNotFound) {
				return c.JSONPretty(http.StatusNotFound, struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
			}
			c.Logger().Error("error saving dashboard password:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}

		return c.JSON(http.StatusOK, map[string]bool{"ok": true})
	}
}

func SaveDashboardQuery(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		actor := core.ActorFromContext(c.Request().Context())

		if userToken, ok := c.Get("user").(*jwt.Token); ok {
			claims := userToken.Claims.(jwt.MapClaims)
			// Embedding JWTs that are fixed to a dashboardId are not allowed to edit the board
			// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
			if _, hasId := claims["dashboardId"]; hasId {
				return c.JSONPretty(http.StatusUnauthorized, struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
			}
		}

		// API keys and scoped tokens can only update temporary dashboards
		if actor != nil && (actor.Type == core.ActorAPIKey || actor.Type == core.ActorAPIToken || actor.IsScoped()) && !strings.HasPrefix(c.Param("id"), core.TMP_DASHBOARD_PREFIX) {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "API keys and scoped tokens are only allowed to update temporary dashboards"}, "  ")
		}

		var request struct {
			Content string `json:"content"`
		}
		if err := c.Bind(&request); err != nil {
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: "Invalid request"}, "  ")
		}

		isTmp := strings.HasPrefix(c.Param("id"), core.TMP_DASHBOARD_PREFIX)
		if isTmp && app.NoCustomSQL {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Custom SQL is disabled"}, "  ")
		}
		if (app.NoEdit || app.NoCustomSQL) && !isTmp {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Editing is disabled"}, "  ")
		}

		err := core.SaveDashboardQuery(app, c.Request().Context(), c.Param("id"), request.Content)
		if err != nil {
			if errors.Is(err, core.ErrDashboardNotFound) {
				return c.JSONPretty(http.StatusNotFound, struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
			}
			if errors.Is(err, core.ErrForbidden) {
				return c.JSONPretty(http.StatusForbidden, struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
			}
			if errors.Is(err, core.ErrTmpDashboardQuotaExceeded) {
				return c.JSONPretty(http.StatusTooManyRequests, struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
			}
			c.Logger().Error("error saving dashboard query:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}

		return c.JSON(http.StatusOK, map[string]bool{"ok": true})
	}
}

func extractDashboardVariables(claims jwt.MapClaims, renderMode string) map[string]any {
	variables := map[string]any{}
	if vars, ok := claims["variables"].(map[string]any); ok {
		for k, v := range vars {
			if strings.EqualFold(k, core.RenderModeVarName) {
				continue
			}
			variables[k] = v
		}
	}
	if renderMode == "" {
		renderMode = core.RenderModeInteractive
	}
	variables[core.RenderModeVarName] = renderMode
	return variables
}

func GetDashboard(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		claims := c.Get("user").(*jwt.Token).Claims.(jwt.MapClaims)
		idParam := c.Param("id")
		renderMode, _ := claims["renderMode"].(string)
		variables := extractDashboardVariables(claims, renderMode)
		idClaim, hasId := claims["dashboardId"]
		if hasId && idClaim != idParam {
			return c.JSONPretty(http.StatusUnauthorized, struct {
				Error string `json:"error"`
			}{Error: "Unauthorized"}, "  ")
		}
		if app.NoCustomSQL && strings.HasPrefix(idParam, core.TMP_DASHBOARD_PREFIX) {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Custom SQL is disabled"}, "  ")
		}
		result, err := core.GetDashboard(app, c.Request().Context(), idParam, c.QueryParams(), variables)
		if err != nil {
			if errors.Is(err, core.ErrDashboardNotFound) {
				return c.JSONPretty(http.StatusNotFound, struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
			}
			if errors.Is(err, core.ErrQueryTimeout) {
				c.Logger().Error("dashboard query timed out:", slog.Any("error", err))
				return c.JSONPretty(http.StatusRequestTimeout, struct {
					Error string `json:"error"`
				}{Error: core.ErrQueryTimeout.Error()}, "  ")
			}
			if errors.Is(err, core.ErrQueryResultTooLarge) {
				c.Logger().Error("dashboard query result too large:", slog.Any("error", err))
				errMsg := err.Error()
				if hasId && !strings.HasPrefix(idParam, core.TMP_DASHBOARD_PREFIX) {
					errMsg = core.ErrQueryResultTooLarge.Error()
				}
				return c.JSONPretty(http.StatusRequestEntityTooLarge, struct {
					Error string `json:"error"`
				}{Error: errMsg}, "  ")
			}
			c.Logger().Error("error getting dashboard:", slog.Any("error", err))
			// If the JWT is restricted to a dashboardId, we don't return the actual error to the client.
			// But if the JWT is generic, we return it.
			// In practice this means that if you are logged in and editing dashboards you see error messages, but if a dashboard is embedded or shared publicly you don't.
			errMsg := err.Error()
			if hasId && !strings.HasPrefix(idParam, core.TMP_DASHBOARD_PREFIX) {
				errMsg = "error getting dashboard"
			}
			return c.JSONPretty(http.StatusInternalServerError, struct {
				Error string `json:"error"`
			}{Error: errMsg}, "  ")
		}
		return c.JSONPretty(http.StatusOK, result, "  ")
	}
}

func DeleteDashboard(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		actor := core.ActorFromContext(c.Request().Context())

		if userToken, ok := c.Get("user").(*jwt.Token); ok {
			claims := userToken.Claims.(jwt.MapClaims)
			// Double check: dashboard-scoped JWTs are also rejected centrally in routes.go middleware.
			if _, hasId := claims["dashboardId"]; hasId {
				return c.JSONPretty(http.StatusUnauthorized,
					struct {
						Error string `json:"error"`
					}{Error: "Unauthorized"}, "  ")
			}
		}

		idParam := c.Param("id")
		isTmp := strings.HasPrefix(idParam, core.TMP_DASHBOARD_PREFIX)

		// API keys and scoped tokens can only delete temporary dashboards
		if actor != nil && (actor.Type == core.ActorAPIKey || actor.Type == core.ActorAPIToken || actor.IsScoped()) && !isTmp {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "API keys and scoped tokens are only allowed to delete temporary dashboards"}, "  ")
		}

		if isTmp && app.NoCustomSQL {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Custom SQL is disabled"}, "  ")
		}
		if (app.NoEdit || app.NoCustomSQL) && !isTmp {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Editing is disabled"}, "  ")
		}

		err := core.DeleteDashboard(app, c.Request().Context(), idParam)
		if err != nil {
			if errors.Is(err, core.ErrDashboardNotFound) {
				return c.JSONPretty(http.StatusNotFound, struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
			}
			if errors.Is(err, core.ErrForbidden) {
				return c.JSONPretty(http.StatusForbidden, struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
			}
			c.Logger().Error("error deleting dashboard:", slog.Any("error", err))
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}

		return c.JSON(http.StatusOK, map[string]bool{"ok": true})
	}
}

func RequestDashboardDownload(app *core.App, internalUrl string, pdfDateFormat string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		actor := core.ActorFromContext(c.Request().Context())
		if actor == nil {
			return c.JSONPretty(http.StatusUnauthorized,
				struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
		}

		claims := jwt.MapClaims{}
		if jwtToken, ok := c.Get("user").(*jwt.Token); ok {
			if c, ok := jwtToken.Claims.(jwt.MapClaims); ok {
				claims = c
			}
		} else if actor.Type == core.ActorAPIKey {
			// TODO: should we also set apiKeyName here? this code is messy
			claims["apiKeyId"] = actor.ID
		} else if actor.Type == core.ActorAPIToken {
			claims["apiToken"] = true
			claims["tokenRev"] = core.ComputeAPITokenRevision(app.APIToken)
		}
		idParam := c.Param("id")
		filename := c.Param("filename")
		queryVarsParam := c.QueryParam("vars")
		queryId := c.QueryParam("query_id")
		varsAsQueryParams := url.Values{}
		if queryVarsParam != "" {
			// base64 decode
			queryVarsJSON, err := base64.StdEncoding.DecodeString(queryVarsParam)
			if err != nil {
				c.Logger().Error("invalid base64 in vars query param:", slog.Any("error", err), slog.String("vars", queryVarsParam))
				return c.JSONPretty(http.StatusBadRequest, struct {
					Error string `json:"error"`
				}{Error: "Invalid vars query parameter"}, "  ")
			}
			err = json.Unmarshal(queryVarsJSON, &varsAsQueryParams)
			if err != nil {
				c.Logger().Error("invalid vars query param:", slog.Any("error", err), slog.String("vars", queryVarsParam), slog.String("json", string(queryVarsJSON)))
				return c.JSONPretty(http.StatusBadRequest, struct {
					Error string `json:"error"`
				}{Error: "Invalid vars query parameter"}, "  ")
			}
		}

		// type is extension of filename
		fileType, ok := parseDownloadFileType(filename)
		if !ok {
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: "Invalid file type"}, "  ")
		}

		if idClaim, hasId := claims["dashboardId"]; hasId && idClaim != idParam {
			sourceDashboardId, ok := idClaim.(string)
			if !ok {
				return c.JSONPretty(http.StatusUnauthorized, struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
			}
			if fileType == "pdf" && !strings.HasPrefix(sourceDashboardId, core.TMP_DASHBOARD_PREFIX) {
				variables := extractDashboardVariables(claims, core.RenderModeInteractive)
				allowed, err := core.ValidateDashboardDownload(app, c.Request().Context(), sourceDashboardId, idParam, varsAsQueryParams, variables)
				if err != nil {
					c.Logger().Error("error validating dashboard download:", slog.Any("error", err))
					return c.JSONPretty(http.StatusUnauthorized, struct {
						Error string `json:"error"`
					}{Error: "Unauthorized"}, "  ")
				}
				if !allowed {
					return c.JSONPretty(http.StatusUnauthorized, struct {
						Error string `json:"error"`
					}{Error: "Unauthorized"}, "  ")
				}
			} else {
				return c.JSONPretty(http.StatusUnauthorized, struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
			}
		}

		if app.NoCustomSQL && strings.HasPrefix(idParam, core.TMP_DASHBOARD_PREFIX) {
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Custom SQL is disabled"}, "  ")
		}

		queryIdInt := -1
		if queryId != "" {
			var err error
			queryIdInt, err = strconv.Atoi(queryId)
			if err != nil {
				c.Logger().Error("invalid query_id query param:", slog.Any("error", err), slog.String("query_id", queryId))
				return c.JSONPretty(http.StatusBadRequest, struct {
					Error string `json:"error"`
				}{Error: "Invalid query_id query parameter"}, "  ")
			}
		}
		// new claims are same as old, but we set a new exp time and set the dashboardId
		newClaims := jwt.MapClaims{}
		for k, v := range claims {
			newClaims[k] = v
		}
		if idClaim, hasId := claims["dashboardId"]; hasId && idClaim != idParam {
			if _, isPublic := claims["public"]; isPublic {
				if _, hasShareID := newClaims["shareDashboardId"]; !hasShareID {
					newClaims["shareDashboardId"] = idClaim
				}
			}
		}
		newClaims["exp"] = time.Now().Add(app.JWTExp).Unix()
		newClaims["dashboardId"] = idParam
		newClaims["renderMode"] = fileType
		signingKey, err := app.GetJWTSigningKey(c.Request().Context())
		if err != nil {
			c.Logger().Error("failed to get download JWT signing key:", slog.Any("error", err))
			return c.JSONPretty(http.StatusInternalServerError, struct {
				Error string `json:"error"`
			}{Error: "Internal server error"}, "  ")
		}
		downloadJWT := jwt.NewWithClaims(jwt.SigningMethodHS256, newClaims)
		downloadJWTStr, err := downloadJWT.SignedString(signingKey)
		if err != nil {
			c.Logger().Error("failed to sign download JWT token:", slog.Any("error", err))
			errMsg := "Internal server error"
			if strings.HasPrefix(idParam, core.TMP_DASHBOARD_PREFIX) {
				errMsg = err.Error()
			}
			return c.JSONPretty(http.StatusInternalServerError, struct {
				Error string `json:"error"`
			}{Error: errMsg}, "  ")
		}
		intent := DownloadIntent{
			Type:        fileType,
			DashboardID: idParam,
			QueryID:     queryIdInt,
			QueryParams: varsAsQueryParams,
			JWTToken:    downloadJWTStr,
		}

		mode := c.QueryParam("mode")
		if mode == "" {
			mode = "default"
		}

		if mode == "default" {
			return streamFile(app, c, internalUrl, pdfDateFormat, intent, filename)
		}

		j, err := json.Marshal(intent)
		if err != nil {
			errMsg := "Internal server error"
			if strings.HasPrefix(idParam, core.TMP_DASHBOARD_PREFIX) {
				errMsg = err.Error()
			}
			return c.JSONPretty(http.StatusInternalServerError, struct {
				Error string `json:"error"`
			}{Error: errMsg}, "  ")
		}

		token, err := generateDownloadToken()
		if err != nil {
			c.Logger().Error("failed to generate download token:", slog.Any("error", err))
			errMsg := "Internal server error"
			if strings.HasPrefix(idParam, core.TMP_DASHBOARD_PREFIX) {
				errMsg = err.Error()
			}
			return c.JSONPretty(http.StatusInternalServerError, struct {
				Error string `json:"error"`
			}{Error: errMsg}, "  ")
		}
		err = app.KVPut(c.Request().Context(), core.KVBucketDownloads, token, j)
		if err != nil {
			c.Logger().Error("failed to put download intent into KV:", slog.Any("error", err))
			errMsg := "Internal server error"
			if strings.HasPrefix(idParam, core.TMP_DASHBOARD_PREFIX) {
				errMsg = err.Error()
			}
			return c.JSONPretty(http.StatusInternalServerError, struct {
				Error string `json:"error"`
			}{Error: errMsg}, "  ")
		}

		bp := webutil.ResolveBasePath(c, app.BasePath)
		u := getDownloadURL(bp, token, filename)

		return c.JSON(http.StatusOK, struct {
			URL string `json:"url"`
		}{
			URL: u,
		})
	}
}

func DownloadFileByKey(app *core.App, internalUrl string, pdfDateFormat string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		key := c.Param("key")
		filename := c.Param("filename")

		entry, err := app.KVGet(c.Request().Context(), core.KVBucketDownloads, key)
		if err != nil {
			return c.JSONPretty(http.StatusNotFound, struct {
				Error string `json:"error"`
			}{Error: "Download not found or expired"}, "  ")
		}

		var intent DownloadIntent
		if err := json.Unmarshal(entry.Value, &intent); err != nil {
			c.Logger().Error("failed to unmarshal download intent:", slog.Any("error", err))
			return c.JSONPretty(http.StatusInternalServerError, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}

		return streamFile(app, c, internalUrl, pdfDateFormat, intent, filename)
	}
}

func DownloadSQL(app *core.App, internalUrl string, pdfDateFormat string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		actor := core.ActorFromContext(c.Request().Context())
		if actor == nil {
			return c.JSONPretty(http.StatusUnauthorized,
				struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
		}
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

		filename := c.Param("filename")
		fileType, ok := parseDownloadFileType(filename)
		if !ok {
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: "Invalid file type"}, "  ")
		}

		var claims jwt.MapClaims
		if actor.Type == core.ActorAPIKey {
			claims = jwt.MapClaims{
				"apiKeyId": actor.ID,
			}
		} else if actor.Type == core.ActorAPIToken {
			claims = jwt.MapClaims{
				"apiToken": true,
				"tokenRev": core.ComputeAPITokenRevision(app.APIToken),
			}
		} else if actor.Type == core.ActorNoAuth {
			claims = jwt.MapClaims{}
		} else {
			return c.JSONPretty(http.StatusUnauthorized,
				struct {
					Error string `json:"error"`
				}{Error: "This endpoint only supports API key authentication"}, "  ")
		}

		// Create temporary dashboard
		id, err := core.CreateDashboard(app, c.Request().Context(), "Download", sql, "", true, "")
		if err != nil {
			if errors.Is(err, core.ErrTmpDashboardQuotaExceeded) {
				return c.JSONPretty(http.StatusTooManyRequests,
					struct {
						Error string `json:"error"`
					}{Error: err.Error()}, "  ")
			}
			c.Logger().Error("error creating temporary dashboard for download:", slog.Any("error", err))
			return c.JSONPretty(http.StatusInternalServerError,
				struct {
					Error string `json:"error"`
				}{Error: err.Error()}, "  ")
		}

		claims["exp"] = time.Now().Add(app.JWTExp).Unix()
		claims["dashboardId"] = id
		claims["renderMode"] = fileType
		signingKey, err := app.GetJWTSigningKey(c.Request().Context())
		if err != nil {
			c.Logger().Error("failed to get download JWT signing key:", slog.Any("error", err))
			return c.JSONPretty(http.StatusInternalServerError, struct {
				Error string `json:"error"`
			}{Error: "Internal server error"}, "  ")
		}
		downloadJWT := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		downloadJWTStr, err := downloadJWT.SignedString(signingKey)
		if err != nil {
			c.Logger().Error("failed to sign download JWT token:", slog.Any("error", err))
			return c.JSONPretty(http.StatusInternalServerError, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}

		intent := DownloadIntent{
			Type:        fileType,
			DashboardID: id,
			QueryID:     -1,
			QueryParams: url.Values{},
			JWTToken:    downloadJWTStr,
		}

		mode := c.QueryParam("mode")
		if mode == "" {
			mode = "default"
		}

		if mode == "default" {
			if app.KVHasBucket(core.KVBucketTmpDashboards) {
				defer func() {
					purgeCtx, purgeCancel := context.WithTimeout(context.WithoutCancel(c.Request().Context()), 5*time.Second)
					defer purgeCancel()
					_ = core.PurgeTmpDashboard(app, purgeCtx, id)
				}()
			}
			return streamFile(app, c, internalUrl, pdfDateFormat, intent, filename)
		}

		j, err := json.Marshal(intent)
		if err != nil {
			return c.JSONPretty(http.StatusInternalServerError, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}

		token, err := generateDownloadToken()
		if err != nil {
			c.Logger().Error("failed to generate download token:", slog.Any("error", err))
			return c.JSONPretty(http.StatusInternalServerError, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}
		err = app.KVPut(c.Request().Context(), core.KVBucketDownloads, token, j)
		if err != nil {
			c.Logger().Error("failed to put download intent into KV:", slog.Any("error", err))
			return c.JSONPretty(http.StatusInternalServerError, struct {
				Error string `json:"error"`
			}{Error: err.Error()}, "  ")
		}

		bp := webutil.ResolveBasePath(c, app.BasePath)
		u := getDownloadURL(bp, token, filename)

		return c.JSON(http.StatusOK, struct {
			URL string `json:"url"`
		}{
			URL: u,
		})
	}
}

func streamFile(app *core.App, c *echo.Context, internalUrl string, pdfDateFormat string, intent DownloadIntent, filename string) error {
	token, err := jwt.Parse(
		intent.JWTToken,
		func(token *jwt.Token) (any, error) {
			if token.Method.Alg() != echojwt.AlgorithmHS256 {
				return nil, &echojwt.TokenError{Token: token, Err: fmt.Errorf("unexpected jwt signing method=%v", token.Header["alg"])}
			}
			return app.GetJWTSigningKey(c.Request().Context())
		},
		jwt.WithValidMethods([]string{echojwt.AlgorithmHS256}),
		jwt.WithExpirationRequired(),
	)
	if err != nil || !token.Valid {
		c.Logger().Error("invalid JWT token in download intent:", slog.Any("error", err))
		errMsg := "Unauthorized"
		if strings.HasPrefix(intent.DashboardID, core.TMP_DASHBOARD_PREFIX) {
			errMsg = err.Error()
		}
		return c.JSONPretty(http.StatusUnauthorized, struct {
			Error string `json:"error"`
		}{Error: errMsg}, "  ")
	}
	claims := token.Claims.(jwt.MapClaims)
	idClaim, hasId := claims["dashboardId"]
	if !hasId || idClaim != intent.DashboardID {
		errMsg := "Unauthorized"
		if strings.HasPrefix(intent.DashboardID, core.TMP_DASHBOARD_PREFIX) {
			errMsg = "Unauthorized: dashboardId mismatch"
		}
		return c.JSONPretty(http.StatusUnauthorized, struct {
			Error string `json:"error"`
		}{Error: errMsg}, "  ")
	}
	if core.ValidateJWTClaims(app, c.Request().Context(), claims) == nil {
		return c.JSONPretty(http.StatusUnauthorized, struct {
			Error string `json:"error"`
		}{Error: "Unauthorized"}, "  ")
	}
	if app.NoCustomSQL && strings.HasPrefix(intent.DashboardID, core.TMP_DASHBOARD_PREFIX) {
		return c.JSONPretty(http.StatusForbidden, struct {
			Error string `json:"error"`
		}{Error: "Custom SQL is disabled"}, "  ")
	}
	fileType, ok := normalizeDownloadFileType(intent.Type)
	if !ok {
		return c.JSONPretty(http.StatusBadRequest, struct {
			Error string `json:"error"`
		}{Error: "Invalid download type"}, "  ")
	}
	variables := extractDashboardVariables(claims, fileType)

	// Set headers based on type
	contentType := "application/octet-stream"
	switch fileType {
	case "pdf":
		contentType = "application/pdf"
	case "png":
		contentType = "image/png"
	case "csv":
		contentType = "text/csv"
	case "json":
		contentType = "application/json"
	case "xlsx":
		contentType = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	}

	c.Response().Header().Set(echo.HeaderContentType, contentType)
	c.Response().Header().Set(echo.HeaderContentDisposition, fmt.Sprintf("attachment; filename=%q", filename))
	// Disable response buffering
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")
	c.Response().Header().Set("Transfer-Encoding", "chunked")
	// Disable caching so CDNs and browsers never cache authenticated download responses or one-time URLs
	c.Response().Header().Set("Cache-Control", "private, no-store")

	// Wrap c.Response() so Echo tracks Committed accurately and we also detect any written bytes locally
	tracker := &writeTracker{w: c.Response()}
	writer := tracker

	var streamErr error
	switch fileType {
	case "pdf":
		streamErr = pdf.StreamDashboardPdf(
			c.Request().Context(),
			app.Logger,
			writer,
			internalUrl,
			pdfDateFormat,
			intent.DashboardID,
			intent.QueryParams,
			token,
			app.NoChromeSandbox,
		)
	case "png":
		streamErr = pdf.StreamDashboardPng(
			c.Request().Context(),
			app.Logger,
			writer,
			internalUrl,
			intent.DashboardID,
			intent.QueryParams,
			token,
			app.NoChromeSandbox,
		)
	case "csv":
		streamErr = core.StreamQueryCSV(
			app,
			c.Request().Context(),
			intent.DashboardID,
			intent.QueryParams,
			intent.QueryID,
			variables,
			writer,
		)
	case "json":
		streamErr = core.StreamQueryJSON(
			app,
			c.Request().Context(),
			intent.DashboardID,
			intent.QueryParams,
			intent.QueryID,
			variables,
			writer,
		)
	case "xlsx":
		streamErr = core.StreamQueryXLSX(
			app,
			c.Request().Context(),
			intent.DashboardID,
			intent.QueryParams,
			intent.QueryID,
			variables,
			writer,
		)
	default:
		return c.JSONPretty(http.StatusBadRequest, struct {
			Error string `json:"error"`
		}{Error: "Invalid download type"}, "  ")
	}

	if streamErr != nil {
		resp, unwrapErr := echo.UnwrapResponse(c.Response())
		if tracker.written || (unwrapErr == nil && resp.Committed) {
			// If we've already started streaming, log the error since we can't modify the response
			c.Logger().Error("streaming error after response started:", slog.Any("error", streamErr))
			return streamErr
		}
		// If headers haven't been sent yet, clear download headers and return JSON error
		c.Response().Header().Del(echo.HeaderContentDisposition)
		c.Response().Header().Del("Transfer-Encoding")
		c.Logger().Error("error downloading file:", slog.Any("error", streamErr))
		statusCode := http.StatusInternalServerError
		errMsg := streamErr.Error()
		if errors.Is(streamErr, core.ErrQueryTimeout) {
			statusCode = http.StatusRequestTimeout
			errMsg = core.ErrQueryTimeout.Error()
		} else if errors.Is(streamErr, core.ErrDownloadTooLarge) || errors.Is(streamErr, core.ErrDownloadTooManyRows) || errors.Is(streamErr, core.ErrQueryResultTooLarge) {
			statusCode = http.StatusRequestEntityTooLarge
			if hasId && !strings.HasPrefix(intent.DashboardID, core.TMP_DASHBOARD_PREFIX) {
				switch {
				case errors.Is(streamErr, core.ErrDownloadTooManyRows):
					errMsg = core.ErrDownloadTooManyRows.Error()
				case errors.Is(streamErr, core.ErrDownloadTooLarge):
					errMsg = core.ErrDownloadTooLarge.Error()
				default:
					errMsg = core.ErrQueryResultTooLarge.Error()
				}
			}
		} else if hasId && !strings.HasPrefix(intent.DashboardID, core.TMP_DASHBOARD_PREFIX) {
			errMsg = "error downloading file"
		}
		// TODO: since these downloads are handled by the browser, the user won't see the JSON. The browser doesn't even load the body for error responses here. need some better experience for errors for downloads. maybe we have to go back to doing downloads via JS?
		return c.JSONPretty(
			statusCode,
			struct {
				Error string `json:"error"`
			}{Error: errMsg},
			"  ",
		)
	}

	return nil
}

func GetDashboardStatus(app *core.App) echo.HandlerFunc {
	return func(c *echo.Context) error {
		idParam := c.Param("id")
		if strings.HasPrefix(idParam, core.TMP_DASHBOARD_PREFIX) {
			return c.JSONPretty(http.StatusNotFound, struct {
				Error string `json:"error"`
			}{Error: "Dashboard Not Found"}, "  ")
		}

		dashboard, err := core.GetDashboardShareInfo(app, c.Request().Context(), idParam)
		if err != nil {
			c.Logger().Error("error getting dashboard status:", slog.Any("error", err))
			return c.JSONPretty(http.StatusNotFound, struct {
				Error string `json:"error"`
			}{Error: "Dashboard Not Found"}, "  ")
		}
		if dashboard.Visibility == nil ||
			(*dashboard.Visibility == "private") ||
			(app.NoPublicSharing && *dashboard.Visibility == "public") ||
			(app.NoPasswordProtectedSharing && *dashboard.Visibility == "password-protected") {
			return c.JSONPretty(http.StatusNotFound, struct {
				Error string `json:"error"`
			}{Error: "Dashboard Not Found"}, "  ")
		}
		return c.JSON(http.StatusOK, struct {
			Visibility string `json:"visibility"`
		}{
			Visibility: *dashboard.Visibility,
		})
	}
}

func generateDownloadToken() (string, error) {
	bytes := make([]byte, 32) // 32 bytes = 64 hex chars
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

func getDownloadURL(basePath, token, filename string) string {
	prefix := strings.TrimSuffix(basePath, "/")
	return fmt.Sprintf("%s/api/download/%s/%s", prefix, token, filename)
}
