// SPDX-License-Identifier: MPL-2.0

package web

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"shaper/server/core"
	"shaper/server/web/handler"
	"shaper/server/web/webutil"
	"strconv"
	"strings"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	echojwt "github.com/labstack/echo-jwt/v5"
	echoprometheus "github.com/labstack/echo-prometheus"
	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	"golang.org/x/time/rate"
)

// isAllowedDashboardRoute returns true only for routes that dashboard-scoped tokens may access:
// - GET /api/dashboards/:id
// - GET /api/dashboards/:id/download/:filename
func isAllowedDashboardRoute(c *echo.Context) bool {
	if c.Request().Method != http.MethodGet {
		return false
	}
	path := strings.TrimSuffix(c.Path(), "/")
	if path == "/api/dashboards/:id" || path == "/api/dashboards/:id/download/:filename" {
		return true
	}
	if path == "" {
		reqPath := strings.TrimSuffix(c.Request().URL.Path, "/")
		parts := strings.Split(strings.Trim(reqPath, "/"), "/")
		if len(parts) == 3 && parts[0] == "api" && parts[1] == "dashboards" {
			return true
		}
		if len(parts) == 5 && parts[0] == "api" && parts[1] == "dashboards" && parts[3] == "download" {
			return true
		}
	}
	return false
}

// Actor is either a user or an API key.
// This is useful for audit logging and saving that context to the database.
func SetActor(app *core.App) func(next echo.HandlerFunc) echo.HandlerFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			rawUser := c.Get("user")
			if rawUser == nil {
				return c.JSONPretty(http.StatusUnauthorized, struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
			}
			token, ok := rawUser.(*jwt.Token)
			if !ok {
				return c.JSONPretty(http.StatusUnauthorized, struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
			}
			claims, ok := token.Claims.(jwt.MapClaims)
			if !ok {
				return c.JSONPretty(http.StatusUnauthorized, struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
			}

			actor := core.ValidateJWTClaims(app, c.Request().Context(), claims)
			if actor == nil {
				return c.JSONPretty(http.StatusUnauthorized, struct {
					Error string `json:"error"`
				}{Error: "Unauthorized"}, "  ")
			}

			c.SetRequest(c.Request().WithContext(core.ContextWithActor(c.Request().Context(), actor)))

			// Reject any dashboard-scoped JWTs on routes other than the allowed dashboard routes.
			if _, hasDashboardID := claims["dashboardId"]; hasDashboardID {
				if !isAllowedDashboardRoute(c) {
					return c.JSONPretty(http.StatusUnauthorized, struct {
						Error string `json:"error"`
					}{Error: "Unauthorized"}, "  ")
				}
			}

			if actor.Type == core.ActorPublic {
				if !isAllowedDashboardRoute(c) {
					return c.JSONPretty(http.StatusUnauthorized, struct {
						Error string `json:"error"`
					}{Error: "Unauthorized"}, "  ")
				}
			}

			return next(c)
		}
	}
}

func SetAPIKeyActor(app *core.App, contextKey string) func(next echo.HandlerFunc) echo.HandlerFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if !app.SyncLoginRequired(c.Request().Context()) {
				actor := &core.Actor{
					Type: core.ActorNoAuth,
				}
				ctx := core.ContextWithActor(c.Request().Context(), actor)
				c.SetRequest(c.Request().WithContext(ctx))
				return next(c)
			}

			// Check if this request was authenticated via the static API token
			if isAPIToken, _ := c.Get(apiTokenContextKey).(bool); isAPIToken {
				actor := &core.Actor{
					Type: core.ActorAPIToken,
				}
				ctx := core.ContextWithActor(c.Request().Context(), actor)
				c.SetRequest(c.Request().WithContext(ctx))
				return next(c)
			}

			if app.NoAPIKeys {
				return next(c)
			}

			raw := c.Get(contextKey)
			token, _ := raw.(string)
			if token == "" {
				return next(c)
			}

			apiKeyID := core.GetAPIKeyID(token)
			if apiKeyID == "" {
				return next(c)
			}

			actor := &core.Actor{
				Type: core.ActorAPIKey,
				ID:   apiKeyID,
			}
			ctx := core.ContextWithActor(c.Request().Context(), actor)
			c.SetRequest(c.Request().WithContext(ctx))

			return next(c)
		}
	}
}

const keyAuthContextKey = "api_key_token"
const apiTokenContextKey = "api_token_auth"

func RejectScopedTokens() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			actor := core.ActorFromContext(c.Request().Context())
			if actor != nil && actor.IsScoped() {
				return c.JSONPretty(http.StatusForbidden, struct {
					Error string `json:"error"`
				}{Error: "Missing required permission"}, "  ")
			}
			return next(c)
		}
	}
}

func RequirePermission(app *core.App, permissions ...string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			actor := core.ActorFromContext(c.Request().Context())
			if actor == nil {
				return echo.ErrUnauthorized
			}
			for _, permission := range permissions {
				if actor.HasPermission(c.Request().Context(), app.Sqlite, permission) {
					return next(c)
				}
			}
			return c.JSONPretty(http.StatusForbidden, struct {
				Error string `json:"error"`
			}{Error: "Missing required permission"}, "  ")
		}
	}
}

// createRateLimiterWithIdentifier creates an Echo rate limiter middleware with a custom identifier extractor.
func createRateLimiterWithIdentifier(r rate.Limit, burst int, expiresIn time.Duration, errorMessage string, extractor func(ctx *echo.Context) (string, error)) echo.MiddlewareFunc {
	return createRateLimiterWithRetryAfter(r, burst, expiresIn, errorMessage, "60", extractor)
}

// createRateLimiterWithRetryAfter creates an Echo rate limiter middleware with a custom identifier extractor and Retry-After header value.
func createRateLimiterWithRetryAfter(r rate.Limit, burst int, expiresIn time.Duration, errorMessage string, retryAfter string, extractor func(ctx *echo.Context) (string, error)) echo.MiddlewareFunc {
	return middleware.RateLimiterWithConfig(middleware.RateLimiterConfig{
		Skipper: middleware.DefaultSkipper,
		Store: middleware.NewRateLimiterMemoryStoreWithConfig(
			middleware.RateLimiterMemoryStoreConfig{
				Rate:      float64(r),
				Burst:     burst,
				ExpiresIn: expiresIn,
			},
		),
		IdentifierExtractor: extractor,
		ErrorHandler: func(c *echo.Context, err error) error {
			return c.JSONPretty(http.StatusBadRequest, struct {
				Error string `json:"error"`
			}{Error: "Failed to determine client IP"}, "  ")
		},
		DenyHandler: func(c *echo.Context, identifier string, err error) error {
			c.Response().Header().Set("Retry-After", retryAfter)
			return c.JSONPretty(http.StatusTooManyRequests, struct {
				Error string `json:"error"`
			}{Error: errorMessage}, "  ")
		},
	})
}

// retryAfterForRate computes the Retry-After delta-seconds header value matching a token bucket refill rate.
func retryAfterForRate(r rate.Limit) string {
	f := float64(r)
	if math.IsNaN(f) || f <= 0 {
		return "60"
	}
	if math.IsInf(f, 1) || r == rate.Inf {
		return "1"
	}
	raw := math.Ceil(1.0 / f)
	const maxRetryAfterSecs = 86400
	if math.IsInf(raw, 0) || raw >= maxRetryAfterSecs {
		return strconv.Itoa(maxRetryAfterSecs)
	}
	secs := int(raw)
	if secs < 1 {
		secs = 1
	}
	return strconv.Itoa(secs)
}

// createRateLimiter creates an Echo rate limiter middleware with common client IP extraction and JSON error formatting.
func createRateLimiter(r rate.Limit, burst int, expiresIn time.Duration, errorMessage string) echo.MiddlewareFunc {
	return createRateLimiterWithIdentifier(r, burst, expiresIn, errorMessage, func(ctx *echo.Context) (string, error) {
		return webutil.ExtractClientIP(ctx), nil
	})
}

// LoginAccountRateLimiterStore returns a new RateLimiterMemoryStore configured for per-account login attempts.
// By default, it allows up to 5 requests per minute with a burst of 5 requests per IP+email.
func LoginAccountRateLimiterStore() middleware.RateLimiterStore {
	return LoginAccountRateLimiterStoreWithConfig(5.0/60.0, 5, 3*time.Minute)
}

// LoginAccountRateLimiterStoreWithConfig returns a RateLimiterMemoryStore with custom login rate limit settings.
func LoginAccountRateLimiterStoreWithConfig(r rate.Limit, burst int, expiresIn time.Duration) middleware.RateLimiterStore {
	return middleware.NewRateLimiterMemoryStoreWithConfig(middleware.RateLimiterMemoryStoreConfig{
		Rate:      float64(r),
		Burst:     burst,
		ExpiresIn: expiresIn,
	})
}

// LoginRateLimiter returns an Echo middleware that protects the login route against broad brute-force and credential stuffing.
// By default, it allows up to 60 requests per minute with a burst of 30 requests per IP address, accommodating shared corporate networks.
func LoginRateLimiter() echo.MiddlewareFunc {
	return LoginRateLimiterWithConfig(1.0, 30, 3*time.Minute)
}

// LoginRateLimiterWithConfig returns a login rate limiting middleware with custom rate limit settings.
func LoginRateLimiterWithConfig(r rate.Limit, burst int, expiresIn time.Duration) echo.MiddlewareFunc {
	return createRateLimiter(r, burst, expiresIn, "Too many login attempts, please try again later")
}

// PublicAuthRateLimiterStore returns a new RateLimiterMemoryStore configured for password-protected dashboard auth attempts.
// By default, it allows up to 20 requests per minute with a burst of 25 requests per IP+dashboard.
func PublicAuthRateLimiterStore() middleware.RateLimiterStore {
	return PublicAuthRateLimiterStoreWithConfig(20.0/60.0, 25, 3*time.Minute)
}

// PublicAuthRateLimiterStoreWithConfig returns a RateLimiterMemoryStore with custom rate limit settings.
func PublicAuthRateLimiterStoreWithConfig(r rate.Limit, burst int, expiresIn time.Duration) middleware.RateLimiterStore {
	return middleware.NewRateLimiterMemoryStoreWithConfig(middleware.RateLimiterMemoryStoreConfig{
		Rate:      float64(r),
		Burst:     burst,
		ExpiresIn: expiresIn,
	})
}

// PublicAuthRateLimiter returns an Echo middleware that rate limits public and password-protected dashboard auth attempts.
// By default, it allows up to 20 requests per minute with a burst of 25 requests.
func PublicAuthRateLimiter() echo.MiddlewareFunc {
	return PublicAuthRateLimiterWithConfig(20.0/60.0, 25, 3*time.Minute)
}

// PublicAuthRateLimiterWithConfig returns a public auth rate limiting middleware with custom rate limit settings.
func PublicAuthRateLimiterWithConfig(r rate.Limit, burst int, expiresIn time.Duration) echo.MiddlewareFunc {
	return createRateLimiter(r, burst, expiresIn, "Too many requests, please try again later")
}

// InviteRateLimiter returns an Echo middleware that rate limits invite code queries and claims.
// It limits per IP + invite code to prevent brute forcing an invite code while allowing multiple invitees on the same network.
// By default, it allows up to 20 requests per minute with a burst of 15 requests.
func InviteRateLimiter() echo.MiddlewareFunc {
	return InviteRateLimiterWithConfig(20.0/60.0, 15, 3*time.Minute)
}

// InviteRateLimiterWithConfig returns an invite rate limiting middleware with custom rate limit settings.
func InviteRateLimiterWithConfig(r rate.Limit, burst int, expiresIn time.Duration) echo.MiddlewareFunc {
	return createRateLimiterWithIdentifier(r, burst, expiresIn, "Too many invite requests, please try again later", func(ctx *echo.Context) (string, error) {
		code := ctx.Param("code")
		ip := webutil.ExtractClientIP(ctx)
		if code != "" {
			return ip + ":" + code, nil
		}
		return ip, nil
	})
}

// DownloadRateLimiter returns an Echo middleware that rate limits file/report downloads and Chromium renders.
// For authenticated requests, it limits per user or API key actor ID so users on shared networks don't interfere with each other.
// For unauthenticated requests (such as downloads via key), it falls back to client IP.
// By default, it allows up to 10 requests per minute with a burst of 10 requests.
func DownloadRateLimiter() echo.MiddlewareFunc {
	return DownloadRateLimiterWithConfig(10.0/60.0, 10, 3*time.Minute)
}

// DownloadRateLimiterWithConfig returns a download rate limiting middleware with custom rate limit settings.
func DownloadRateLimiterWithConfig(r rate.Limit, burst int, expiresIn time.Duration) echo.MiddlewareFunc {
	return createRateLimiterWithIdentifier(r, burst, expiresIn, "Too many download requests, please try again later", func(ctx *echo.Context) (string, error) {
		actor := core.ActorFromContext(ctx.Request().Context())
		if actor != nil && actor.ID != "" {
			return "actor:" + actor.ID, nil
		}
		return "ip:" + webutil.ExtractClientIP(ctx), nil
	})
}

// DashboardCreateRateLimiter returns an Echo middleware that rate limits POST /api/dashboards
// requests per authenticated actor (or client IP) to bound temporary dashboard creation.
func DashboardCreateRateLimiter() echo.MiddlewareFunc {
	return createRateLimiterWithRetryAfter(30.0/60.0, 30, 3*time.Minute, "Too many dashboard creation requests, please try again later", retryAfterForRate(30.0/60.0), func(ctx *echo.Context) (string, error) {
		actor := core.ActorFromContext(ctx.Request().Context())
		if actor != nil && actor.ID != "" {
			return "actor:" + actor.String(), nil
		}
		return "ip:" + webutil.ExtractClientIP(ctx), nil
	})
}

// PublicStatusRateLimiter returns an Echo middleware that rate limits unauthenticated
// GET /api/public/:id/status requests per client IP.
func PublicStatusRateLimiter() echo.MiddlewareFunc {
	return createRateLimiter(120.0/60.0, 60, 3*time.Minute, "Too many status requests, please try again later")
}

// ThumbnailRateLimiter returns an Echo middleware that rate limits public dashboard thumbnail screenshot requests per client IP.
// By default, it allows up to 30 requests per minute with a burst of 30 requests.
func ThumbnailRateLimiter() echo.MiddlewareFunc {
	return ThumbnailRateLimiterWithConfig(30.0/60.0, 30, 3*time.Minute)
}

// ThumbnailRateLimiterWithConfig returns a thumbnail rate limiting middleware with custom rate limit settings.
func ThumbnailRateLimiterWithConfig(r rate.Limit, burst int, expiresIn time.Duration) echo.MiddlewareFunc {
	return createRateLimiter(r, burst, expiresIn, "Too many thumbnail requests, please try again later")
}

// ValidateRateLimiter returns an Echo middleware that rate limits /api/validate requests
// per authenticated actor (or client IP) to mitigate side-channel probing.
// By default, it allows 300 requests per minute (5 req/s) with a burst of 500 requests
// so bulk validation of large dashboard repositories completes without hitting 429s.
func ValidateRateLimiter() echo.MiddlewareFunc {
	return ValidateRateLimiterWithConfig(5.0, 500, 3*time.Minute)
}

// ValidateRateLimiterWithConfig returns a validate rate limiting middleware with custom settings.
func ValidateRateLimiterWithConfig(r rate.Limit, burst int, expiresIn time.Duration) echo.MiddlewareFunc {
	return createRateLimiterWithRetryAfter(r, burst, expiresIn, "Too many validation requests, please try again later", retryAfterForRate(r), func(ctx *echo.Context) (string, error) {
		actor := core.ActorFromContext(ctx.Request().Context())
		if actor != nil && actor.ID != "" {
			return "actor:" + actor.String(), nil
		}
		return "ip:" + webutil.ExtractClientIP(ctx), nil
	})
}

// limitTmpDashboardOnly applies limiter only when the :id route parameter targets a temporary dashboard (tmp_*).
func limitTmpDashboardOnly(limiter echo.MiddlewareFunc) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		limited := limiter(next)
		return func(c *echo.Context) error {
			if strings.HasPrefix(c.Param("id"), core.TMP_DASHBOARD_PREFIX) {
				return limited(c)
			}
			return next(c)
		}
	}
}

// skipRateLimitForDataReaders skips the wrapped rate limiter for actors that already
// have direct data-reading permissions (unscoped users, no-auth, or API keys with
// data:query / dashboard:read), since side-channel probing mitigation only applies
// to redacted/scoped callers.
func skipRateLimitForDataReaders(app *core.App, limiter echo.MiddlewareFunc) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		limited := limiter(next)
		return func(c *echo.Context) error {
			ctx := c.Request().Context()
			actor := core.ActorFromContext(ctx)
			if actor != nil && app != nil && actor.CanReadData(ctx, app.Sqlite) {
				return next(c)
			}
			return limited(c)
		}
	}
}

func routes(e *echo.Echo, app *core.App, frontendFS fs.FS, modTime time.Time, customCSS any, favicon string, internalUrl string, pdfDateFormat string) func() {
	jwtMiddleware := echojwt.WithConfig(echojwt.Config{
		TokenLookup: "header:Authorization",
		// Custom token parsing to handle with and without bearer prefix to support outdated shaper cli clients that don't send bearer prefix
		ParseTokenFunc: func(c *echo.Context, auth string) (any, error) {
			if len(c.Request().Header.Values(echo.HeaderAuthorization)) > 1 {
				return nil, errors.New("multiple authorization headers")
			}
			tokenString := strings.TrimSpace(auth)
			if len(tokenString) >= 7 && strings.EqualFold(tokenString[:7], "bearer ") {
				tokenString = strings.TrimSpace(tokenString[7:])
			}
			token, err := jwt.Parse(
				tokenString,
				getJWTKeyfuncWithContext(app, c.Request().Context()),
				jwt.WithValidMethods([]string{echojwt.AlgorithmHS256}),
				jwt.WithExpirationRequired(),
			)
			if err != nil || !token.Valid {
				if err == nil {
					err = errors.New("invalid token")
				}
				return nil, err
			}
			return token, nil
		},
	})
	apiWithAuth := e.Group("/api",
		jwtMiddleware,
		SetActor(app),
		RejectScopedTokens(),
	)

	keyAuthConfig := middleware.KeyAuthConfig{
		Skipper: func(c *echo.Context) bool {
			return !app.SyncLoginRequired(c.Request().Context())
		},
		KeyLookup: "header:" + echo.HeaderAuthorization + ":Bearer ",
		Validator: func(c *echo.Context, key string, _ middleware.ExtractorSource) (bool, error) {
			if len(c.Request().Header.Values(echo.HeaderAuthorization)) > 1 {
				return false, nil
			}
			if core.ValidateAPIToken(app, key) {
				c.Set(apiTokenContextKey, true)
				return true, nil
			}
			if app.NoAPIKeys {
				return false, nil
			}
			ok, err := core.ValidateAPIKey(app.Sqlite, c.Request().Context(), key)
			if err != nil {
				return false, err
			}
			if ok {
				c.Set(keyAuthContextKey, key)
			}
			return ok, nil
		},
	}
	apiKeyActor := SetAPIKeyActor(app, keyAuthContextKey)

	hasAPIKeyAuth := !app.NoAPIKeys || app.APIToken != ""

	e.HEAD("/", func(c *echo.Context) error {
		return c.NoContent(http.StatusOK)
	})
	e.GET("/health", func(c *echo.Context) error {
		return c.NoContent(http.StatusOK)
	})
	e.HEAD("/health", func(c *echo.Context) error {
		return c.NoContent(http.StatusOK)
	})
	if hasAPIKeyAuth {
		e.GET("/metrics", echoprometheus.NewHandler(), middleware.KeyAuthWithConfig(keyAuthConfig), apiKeyActor, RequirePermission(app, core.PermissionReadMetrics))
	}

	inviteLimiter := InviteRateLimiter()
	downloadLimiter := DownloadRateLimiter()
	thumbnailLimiter := ThumbnailRateLimiter()
	publicStatusLimiter := PublicStatusRateLimiter()
	dashboardCreateLimiter := DashboardCreateRateLimiter()
	tmpDashboardMutateLimiter := limitTmpDashboardOnly(DashboardCreateRateLimiter())
	validateLimiter := ValidateRateLimiter()
	publicAuthLimiter := PublicAuthRateLimiterStore()
	loginLimiter := LoginRateLimiter()
	loginAccountLimiter := LoginAccountRateLimiterStore()

	cssStore := resolveCustomCSSStore(customCSS, modTime)
	thumbnailCache := NewThumbnailCache(app, cssStore, internalUrl)

	// API routes - no caching
	e.GET("/api/system/config", handler.GetSystemConfig(app))
	if app.SSOLoginURL == "" {
		e.POST("/api/login", handler.Login(app, loginAccountLimiter), loginLimiter)
	}
	e.POST("/api/auth/token", handler.TokenAuth(app))
	e.POST("/api/auth/public", handler.PublicAuth(app, publicAuthLimiter))
	if app.SSOLoginURL == "" {
		e.POST("/api/auth/setup", handler.Setup(app))
		e.GET("/api/invites/:code", handler.GetInvite(app), inviteLimiter)
		e.POST("/api/invites/:code/claim", handler.ClaimInvite(app), inviteLimiter)
	}
	if !app.NoIngest && hasAPIKeyAuth {
		e.POST("/api/data/:table_name", handler.PostEvent(app), middleware.KeyAuthWithConfig(keyAuthConfig), apiKeyActor, RequirePermission(app, core.PermissionIngestData))
	}
	e.POST("/api/deploy", handler.Deploy(app), jwtOrAPIKeyMiddleware(app, jwtMiddleware, SetActor(app), middleware.KeyAuthWithConfig(keyAuthConfig), apiKeyActor), RequirePermission(app, core.PermissionDeploy))
	e.POST("/api/validate", handler.Validate(app), jwtOrAPIKeyMiddleware(app, jwtMiddleware, SetActor(app), middleware.KeyAuthWithConfig(keyAuthConfig), apiKeyActor), RequirePermission(app, core.PermissionDeploy, core.PermissionDeployValidate), skipRateLimitForDataReaders(app, validateLimiter))
	if hasAPIKeyAuth {
		e.POST("/api/sql", handler.ExecuteSQL(app), middleware.KeyAuthWithConfig(keyAuthConfig), apiKeyActor, RequirePermission(app, core.PermissionQueryData))
	}
	e.GET("/api/schema", handler.GetSchema(app), jwtOrAPIKeyMiddleware(app, jwtMiddleware, SetActor(app), middleware.KeyAuthWithConfig(keyAuthConfig), apiKeyActor), RequirePermission(app, core.PermissionReadSchema))
	if hasAPIKeyAuth {
		e.POST("/api/download/:filename", handler.DownloadSQL(app, internalUrl, pdfDateFormat), middleware.KeyAuthWithConfig(keyAuthConfig), apiKeyActor, RequirePermission(app, core.PermissionQueryData), downloadLimiter)
	}
	e.GET("/api/apps", handler.ListApps(app), jwtOrAPIKeyMiddleware(app, jwtMiddleware, SetActor(app), middleware.KeyAuthWithConfig(keyAuthConfig), apiKeyActor), RequirePermission(app, core.PermissionDeploy, core.PermissionDeployValidate))
	e.GET("/api/public/:id/status", handler.GetDashboardStatus(app), publicStatusLimiter)
	e.GET("/api/public/:id/thumbnail.png", thumbnailCache.Handler(), thumbnailLimiter)
	e.HEAD("/api/public/:id/thumbnail.png", thumbnailCache.Handler(), thumbnailLimiter)
	apiWithAuth.GET("/version", handler.GetVersion(app))
	if app.SSOLoginURL == "" {
		apiWithAuth.POST("/logout", handler.Logout(app))
	}
	apiWithAuth.POST("/folders", handler.CreateFolder(app))
	apiWithAuth.DELETE("/folders/:id", handler.DeleteFolder(app))
	apiWithAuth.POST("/folders/:id/name", handler.RenameFolder(app))
	apiWithAuth.POST("/move", handler.MoveItems(app))
	e.POST("/api/dashboards", handler.CreateDashboard(app), jwtOrAPIKeyMiddleware(app, jwtMiddleware, SetActor(app), middleware.KeyAuthWithConfig(keyAuthConfig), apiKeyActor), RequirePermission(app, core.PermissionDashboardPreview, core.PermissionQueryData), dashboardCreateLimiter)

	apiWithAuth.GET("/dashboards/:id", handler.GetDashboard(app))
	e.DELETE("/api/dashboards/:id", handler.DeleteDashboard(app), jwtOrAPIKeyMiddleware(app, jwtMiddleware, SetActor(app), middleware.KeyAuthWithConfig(keyAuthConfig), apiKeyActor), RequirePermission(app, core.PermissionDashboardPreview, core.PermissionQueryData), tmpDashboardMutateLimiter)
	apiWithAuth.GET("/dashboards/:id/info", handler.GetDashboardInfo(app))
	e.POST("/api/dashboards/:id/query", handler.SaveDashboardQuery(app), jwtOrAPIKeyMiddleware(app, jwtMiddleware, SetActor(app), middleware.KeyAuthWithConfig(keyAuthConfig), apiKeyActor), RequirePermission(app, core.PermissionDashboardPreview), tmpDashboardMutateLimiter)
	apiWithAuth.POST("/dashboards/:id/name", handler.SaveDashboardName(app))
	apiWithAuth.POST("/dashboards/:id/visibility", handler.SaveDashboardVisibility(app))
	apiWithAuth.POST("/dashboards/:id/password", handler.SaveDashboardPassword(app))
	// If user auth with JWT generated by a JWT, the api key permission check checks for the `jwt` permission. Makes sense that you can download a dashboard if you can generate a JWT for it.
	e.GET("/api/dashboards/:id/download/:filename", handler.RequestDashboardDownload(app, internalUrl, pdfDateFormat), jwtOrAPIKeyMiddleware(app, jwtMiddleware, SetActor(app), middleware.KeyAuthWithConfig(keyAuthConfig), apiKeyActor), RequirePermission(app, core.PermissionReadDashboard, core.PermissionGenerateJWT), downloadLimiter)
	e.GET("/api/download/:key/:filename", handler.DownloadFileByKey(app, internalUrl, pdfDateFormat), downloadLimiter)
	if !app.NoTasks {
		apiWithAuth.POST("/tasks", handler.CreateTask(app))
		apiWithAuth.GET("/tasks/:id", handler.GetTask(app))
		apiWithAuth.DELETE("/tasks/:id", handler.DeleteTask(app))
		apiWithAuth.POST("/tasks/:id/content", handler.SaveTaskContent(app))
		apiWithAuth.POST("/tasks/:id/name", handler.SaveTaskName(app))
		apiWithAuth.POST("/run/task", handler.RunTask(app))
	}
	if app.SSOLoginURL == "" {
		apiWithAuth.GET("/users", handler.ListUsers(app))
		apiWithAuth.POST("/users/:id/password", handler.UpdatePassword(app))
		apiWithAuth.POST("/users/:id/name", handler.UpdateName(app))
		apiWithAuth.DELETE("/users/:id", handler.DeleteUser(app))
		apiWithAuth.DELETE("/invites/:email", handler.DeleteInvite(app))
		apiWithAuth.POST("/invites", handler.CreateInvite(app))
	}
	if !app.NoAPIKeys {
		apiWithAuth.GET("/keys", handler.ListAPIKeys(app))
		apiWithAuth.POST("/keys", handler.CreateAPIKey(app))
		apiWithAuth.POST("/keys/:id/permissions", handler.UpdateAPIKeyPermissions(app))
		apiWithAuth.DELETE("/keys/:id", handler.DeleteAPIKey(app))
	}
	if !app.JWTSecretStatic {
		apiWithAuth.POST("/admin/reset-jwt-secret", handler.ResetJWTSecret(app))
	}

	// Static assets - aggressive caching
	assetsGroup := e.Group("/assets", CacheControl(CacheConfig{
		MaxAge:    365 * 24 * time.Hour, // 1 year
		Public:    true,
		Immutable: true,
	}))
	assetsGroup.GET("/*", frontend(frontendFS))

	// Unversioned entrypoints - cached with revalidation (ETags)
	revalidateCache := CacheControl(CacheConfig{
		MaxAge:         0,
		Public:         true,
		MustRevalidate: true,
	})

	e.GET("/embed/custom.css", serveCustomCSS(cssStore, modTime), revalidateCache)
	e.GET("/embed/*", serveEmbedJS(frontendFS, modTime), revalidateCache)
	e.GET("/view/:id", serveViewHTML(app, frontendFS, modTime, cssStore, thumbnailCache), revalidateCache)
	e.GET("/_internal/pdfview/:id", servePdfViewHTML(frontendFS, modTime), revalidateCache)

	// Icon - moderate caching
	faviconHandler := serveFavicon(frontendFS, favicon, modTime)
	faviconCache := CacheControl(CacheConfig{
		MaxAge: 24 * time.Hour, // 1 day
		Public: true,
	})
	e.GET("/favicon.ico", func(c *echo.Context) error {
		c.Response().Header().Add("Vary", "X-Forwarded-Prefix")
		bp := webutil.ResolveBasePath(c, app.BasePath)
		if IsBasePathSet(bp) && favicon == "" {
			return c.String(http.StatusNotFound, "Not Found")
		}
		return faviconCache(faviconHandler)(c)
	})

	// Index HTML - light caching with revalidation
	e.GET("/*", indexHTMLWithCache(frontendFS, modTime, app.BasePath, favicon))

	return thumbnailCache.Close
}

func jwtOrAPIKeyMiddleware(app *core.App, jwtMiddleware echo.MiddlewareFunc, setActorMid echo.MiddlewareFunc, keyAuthMiddleware echo.MiddlewareFunc, apiKeyActorMid echo.MiddlewareFunc) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		jwtChain := jwtMiddleware(setActorMid(next))
		apiKeyChain := keyAuthMiddleware(apiKeyActorMid(next))
		return func(c *echo.Context) error {
			if len(c.Request().Header.Values(echo.HeaderAuthorization)) > 1 {
				return echo.ErrUnauthorized
			}
			token := extractAuthorizationToken(c)
			if (!app.NoAPIKeys && core.IsAPIKeyToken(token)) || core.ValidateAPIToken(app, token) || (!app.SyncLoginRequired(c.Request().Context()) && token == "") {
				return apiKeyChain(c)
			}
			return jwtChain(c)
		}
	}
}

func extractAuthorizationToken(c *echo.Context) string {
	header := strings.TrimSpace(c.Request().Header.Get(echo.HeaderAuthorization))
	if header == "" {
		return ""
	}
	const bearerPrefix = "Bearer "
	if len(header) > len(bearerPrefix) && strings.EqualFold(header[:len(bearerPrefix)], bearerPrefix) {
		return strings.TrimSpace(header[len(bearerPrefix):])
	}
	return header
}

// We overide the Keyfunc handler to handle if our JWT secret changes
func GetJWTKeyfunc(app *core.App) jwt.Keyfunc {
	return getJWTKeyfuncWithContext(app, context.Background())
}

func getJWTKeyfuncWithContext(app *core.App, ctx context.Context) jwt.Keyfunc {
	return func(token *jwt.Token) (any, error) {
		if token.Method.Alg() != echojwt.AlgorithmHS256 {
			return nil, &echojwt.TokenError{Token: token, Err: fmt.Errorf("unexpected jwt signing method=%v", token.Header["alg"])}
		}
		key, err := app.GetJWTSigningKey(ctx)
		if err != nil {
			return nil, &echojwt.TokenError{Token: token, Err: err}
		}
		return key, nil
	}
}
