// SPDX-License-Identifier: MPL-2.0

package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"shaper/server/core"
	"shaper/server/pdf"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v5"
)

const (
	defaultThumbnailRenderTimeout = 30 * time.Second
	defaultThumbnailQueueTimeout  = 10 * time.Second
	defaultThumbnailConcurrency   = 2
	defaultThumbnailMaxQueued     = 16
	defaultThumbnailErrorBackoff  = 30 * time.Second
	thumbnailDirPerm              = 0o700
)

var (
	errThumbnailQueueTimeout = errors.New("timed out waiting for thumbnail render slot")
	errThumbnailQueueFull    = errors.New("thumbnail render queue is full")
	errThumbnailRevoked      = errors.New("dashboard is no longer public or version changed")
)

type thumbnailFlight struct {
	done   chan struct{}
	cancel context.CancelFunc
	err    error
}

// ThumbnailCache renders and caches public dashboard social thumbnail screenshots on disk.
// Screenshots are keyed by dashboard ID and a version hash derived from dashboard updated_at
// (and custom CSS ETag), with an optional TTL for periodic data refreshes.
type ThumbnailCache struct {
	app             *core.App
	cssStore        *CustomCSSStore
	dir             string
	ttl             time.Duration
	internalUrl     string
	chromeAvailable bool
	renderTimeout   time.Duration
	queueTimeout    time.Duration
	maxQueued       int
	errorBackoff    time.Duration
	now             func() time.Time
	captureFn       func(ctx context.Context, dashboardID string) ([]byte, error)

	baseCtx    context.Context
	baseCancel context.CancelFunc

	sem                chan struct{}
	fileMu             sync.Mutex
	mu                 sync.Mutex
	inFlight           map[string]*thumbnailFlight
	flightsByDashboard map[string]map[string]*thumbnailFlight
	lastErr            map[string]time.Time
}

func NewThumbnailCache(app *core.App, cssStore *CustomCSSStore, internalUrl string) *ThumbnailCache {
	var dir string
	var ttl time.Duration
	if app != nil {
		dir = strings.TrimSpace(app.ThumbnailCacheDir)
		ttl = app.ThumbnailTTL
	}
	if ttl < 0 {
		ttl = 0
	}

	chromeAvailable := false
	if dir != "" && internalUrl != "" {
		chromeAvailable = pdf.IsChromeAvailable()
		if !chromeAvailable {
			if app != nil && app.Logger != nil {
				app.Logger.Info("Chrome not found; public dashboard thumbnails disabled")
			}
		} else if err := os.MkdirAll(dir, thumbnailDirPerm); err != nil {
			if app != nil && app.Logger != nil {
				app.Logger.Warn("Failed to create thumbnail cache directory; public dashboard thumbnails disabled",
					slog.String("dir", dir), slog.Any("error", err))
			}
			chromeAvailable = false
		}
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())

	t := &ThumbnailCache{
		app:                app,
		cssStore:           cssStore,
		dir:                dir,
		ttl:                ttl,
		internalUrl:        internalUrl,
		chromeAvailable:    chromeAvailable,
		renderTimeout:      defaultThumbnailRenderTimeout,
		queueTimeout:       defaultThumbnailQueueTimeout,
		maxQueued:          defaultThumbnailMaxQueued,
		errorBackoff:       defaultThumbnailErrorBackoff,
		now:                time.Now,
		baseCtx:            baseCtx,
		baseCancel:         baseCancel,
		sem:                make(chan struct{}, defaultThumbnailConcurrency),
		inFlight:           make(map[string]*thumbnailFlight),
		flightsByDashboard: make(map[string]map[string]*thumbnailFlight),
		lastErr:            make(map[string]time.Time),
	}
	t.captureFn = func(ctx context.Context, dashboardID string) ([]byte, error) {
		var logger *slog.Logger
		var noSandbox bool
		if app != nil {
			logger = app.Logger
			noSandbox = app.NoChromeSandbox
		}
		return pdf.CaptureDashboardThumbnail(ctx, logger, internalUrl, dashboardID, noSandbox)
	}

	if app != nil && dir != "" {
		t.cleanupOrphaned()
		app.SetOnDashboardThumbnailInvalidate(t.Delete)
		app.SetOnDashboardThumbnailCleanup(t.cleanupOrphaned)
	}

	return t
}

// Close cancels all in-flight Chrome thumbnail renders during graceful shutdown.
func (t *ThumbnailCache) Close() {
	if t == nil {
		return
	}
	t.baseCancel()
}

// cleanupOrphaned removes cached thumbnail files on disk that no longer correspond to a public
// dashboard (e.g. deleted or un-published while this node was offline) as well as stale temp files.
func (t *ThumbnailCache) cleanupOrphaned() {
	if t == nil || t.dir == "" || t.app == nil || t.app.Sqlite == nil {
		return
	}
	t.fileMu.Lock()
	defer t.fileMu.Unlock()

	entries, err := os.ReadDir(t.dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && t.app.Logger != nil {
			t.app.Logger.Warn("failed to read thumbnail cache directory during startup cleanup",
				slog.String("dir", t.dir), slog.Any("error", err))
		}
		return
	}
	if len(entries) == 0 {
		return
	}

	validPrefixes := make(map[string]struct{})
	if !t.app.NoPublicSharing {
		var ids []string
		if err := t.app.Sqlite.Select(&ids, `SELECT id FROM apps WHERE type = 'dashboard' AND visibility = 'public'`); err != nil {
			if t.app.Logger != nil {
				t.app.Logger.Warn("failed to query public dashboards during thumbnail cache cleanup", slog.Any("error", err))
			}
			return
		}
		for _, id := range ids {
			validPrefixes[thumbnailIDHash(id)] = struct{}{}
		}
	}

	now := t.now()
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		fullPath := filepath.Join(t.dir, name)
		if strings.HasSuffix(name, ".tmp") {
			if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) >= t.renderTimeout {
				_ = os.Remove(fullPath)
			}
			continue
		}
		if !strings.HasSuffix(name, ".png") {
			continue
		}
		idHash, _, ok := strings.Cut(name, "-")
		if !ok {
			continue
		}
		if _, valid := validPrefixes[idHash]; !valid {
			_ = os.Remove(fullPath)
		}
	}
}

// Enabled reports whether thumbnail rendering is active (Chrome is available and cache directory is configured).
func (t *ThumbnailCache) Enabled() bool {
	return t != nil && t.chromeAvailable && t.dir != ""
}

// VersionHash returns a deterministic short hash bound to the dashboard's updated_at timestamp
// and current custom CSS ETag.
func (t *ThumbnailCache) VersionHash(info *core.PublicDashboardInfo) string {
	cssEtag := ""
	if t != nil && t.cssStore != nil {
		_, cssEtag, _, _ = t.cssStore.Get()
	}
	raw := info.ID + "\x00" + info.UpdatedAt.UTC().Format(time.RFC3339Nano) + "\x00" + cssEtag
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:8])
}

func thumbnailIDHash(dashboardID string) string {
	sum := sha256.Sum256([]byte(dashboardID))
	return hex.EncodeToString(sum[:8])
}

func (t *ThumbnailCache) filePath(dashboardID, versionHash string) string {
	return filepath.Join(t.dir, thumbnailIDHash(dashboardID)+"-"+versionHash+".png")
}

func (t *ThumbnailCache) etagFor(versionHash string, modTime time.Time) string {
	if t.ttl > 0 {
		return fmt.Sprintf("%s-%x", versionHash, modTime.UTC().Unix())
	}
	return versionHash
}

// Delete cancels any in-flight renders and removes all cached thumbnail screenshots on disk
// for the given dashboard ID.
func (t *ThumbnailCache) Delete(dashboardID string) {
	if t == nil || dashboardID == "" {
		return
	}

	t.mu.Lock()
	var cancels []context.CancelFunc
	if flights, ok := t.flightsByDashboard[dashboardID]; ok {
		for _, f := range flights {
			if f.cancel != nil {
				cancels = append(cancels, f.cancel)
			}
		}
	}
	errPrefix := dashboardID + ":"
	for k := range t.lastErr {
		if strings.HasPrefix(k, errPrefix) {
			delete(t.lastErr, k)
		}
	}
	t.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}

	if t.dir == "" {
		return
	}
	t.fileMu.Lock()
	defer t.fileMu.Unlock()
	t.removeFilesWithPrefixLocked(thumbnailIDHash(dashboardID)+"-", "")
}

func (t *ThumbnailCache) removeFilesWithPrefixLocked(prefix string, keepBase string) {
	entries, err := os.ReadDir(t.dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if keepBase != "" && name == keepBase {
			continue
		}
		_ = os.Remove(filepath.Join(t.dir, name))
	}
}

// Prewarm triggers an asynchronous screenshot render if the thumbnail is missing or expired.
// Skips silently if a render for this dashboard is already in flight or the render pool is busy.
func (t *ThumbnailCache) Prewarm(info *core.PublicDashboardInfo) {
	if !t.Enabled() || info == nil {
		return
	}

	// Avoid recursive pre-warming when Chrome itself loads /view/:id, and avoid queuing
	// background renders from unauthenticated /view/:id traffic when Chrome slots are busy.
	t.mu.Lock()
	alreadyRendering := len(t.flightsByDashboard[info.ID]) > 0
	busy := len(t.inFlight) >= cap(t.sem)
	t.mu.Unlock()
	if alreadyRendering || busy {
		return
	}

	versionHash := t.VersionHash(info)
	path := t.filePath(info.ID, versionHash)
	if stat, err := os.Stat(path); err == nil && stat.Mode().IsRegular() {
		if t.ttl <= 0 || t.now().Sub(stat.ModTime()) < t.ttl {
			return
		}
	}
	_, _ = t.startRender(info.ID, versionHash)
}

// Handler serves GET/HEAD /api/public/:id/thumbnail.png directly from the disk cache,
// generating the screenshot on demand when needed.
func (t *ThumbnailCache) Handler() echo.HandlerFunc {
	return func(c *echo.Context) error {
		dashboardID := c.Param("id")
		if dashboardID == "" {
			return c.NoContent(http.StatusNotFound)
		}

		// Always verify public visibility in SQLite before touching the cache so
		// deleted, private, or password-protected dashboards never leak cached images.
		info := core.GetPublicDashboardInfo(t.app, c.Request().Context(), dashboardID)
		if info == nil {
			return c.NoContent(http.StatusNotFound)
		}

		if !t.Enabled() {
			return c.NoContent(http.StatusNotFound)
		}

		versionHash := t.VersionHash(info)
		path := t.filePath(info.ID, versionHash)

		served, expired, err := t.serveFile(c, path, versionHash)
		if err != nil {
			return err
		}
		if served {
			if expired {
				// Stale-while-revalidate: response was served immediately so social crawlers
				// don't time out; refresh in the background for subsequent requests.
				_, _ = t.startRender(info.ID, versionHash)
			}
			return nil
		}

		if err := t.ensureRendered(c.Request().Context(), info.ID, versionHash); err != nil {
			if c.Request().Context().Err() != nil {
				return nil
			}
			if errors.Is(err, errThumbnailRevoked) || errors.Is(err, context.Canceled) {
				if core.GetPublicDashboardInfo(t.app, c.Request().Context(), dashboardID) == nil {
					return c.NoContent(http.StatusNotFound)
				}
				return t.writeUnavailable(c)
			}
			if t.app != nil && t.app.Logger != nil {
				t.app.Logger.Warn("failed to render public dashboard thumbnail",
					slog.String("dashboardId", info.ID), slog.Any("error", err))
			}
			return t.writeUnavailable(c)
		}

		if c.Request().Context().Err() != nil {
			return nil
		}

		// Re-check visibility without deleting on client cancellation; Delete() handles revocation.
		if core.GetPublicDashboardInfo(t.app, c.Request().Context(), dashboardID) == nil {
			return c.NoContent(http.StatusNotFound)
		}

		served, _, err = t.serveFile(c, path, versionHash)
		if err != nil {
			return err
		}
		if !served {
			return t.writeUnavailable(c)
		}
		return nil
	}
}

func (t *ThumbnailCache) writeUnavailable(c *echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	retrySecs := int(t.errorBackoff.Seconds())
	if retrySecs < 1 {
		retrySecs = 10
	}
	c.Response().Header().Set("Retry-After", strconv.Itoa(retrySecs))
	return c.NoContent(http.StatusServiceUnavailable)
}

func (t *ThumbnailCache) serveFile(c *echo.Context, path string, versionHash string) (served bool, expired bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false, nil
		}
		return false, false, err
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false, nil
		}
		return false, false, err
	}
	if !stat.Mode().IsRegular() {
		return false, false, nil
	}

	expired = t.ttl > 0 && t.now().Sub(stat.ModTime()) >= t.ttl
	etag := t.etagFor(versionHash, stat.ModTime())

	c.Response().Header().Set("ETag", `"`+etag+`"`)
	c.Response().Header().Set("Cache-Control", "public, max-age=0, must-revalidate")
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")

	// http.ServeContent handles If-None-Match (304 Not Modified), If-Modified-Since,
	// HEAD requests, Range requests, and Content-Type ("image/png") directly from disk.
	http.ServeContent(c.Response(), c.Request(), "thumbnail.png", stat.ModTime(), f)
	return true, expired, nil
}

func (t *ThumbnailCache) ensureRendered(ctx context.Context, dashboardID, versionHash string) error {
	flight, err := t.startRender(dashboardID, versionHash)
	if err != nil {
		return err
	}
	select {
	case <-flight.done:
		return flight.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *ThumbnailCache) startRender(dashboardID, versionHash string) (*thumbnailFlight, error) {
	key := dashboardID + ":" + versionHash

	t.mu.Lock()
	if f, ok := t.inFlight[key]; ok {
		t.mu.Unlock()
		return f, nil
	}
	if t.errorBackoff > 0 {
		if failedAt, ok := t.lastErr[key]; ok {
			if t.now().Sub(failedAt) < t.errorBackoff {
				t.mu.Unlock()
				return nil, fmt.Errorf("thumbnail render temporarily backed off after recent error")
			}
			delete(t.lastErr, key)
		}
	}
	if t.maxQueued > 0 && len(t.inFlight) >= t.maxQueued {
		t.mu.Unlock()
		return nil, errThumbnailQueueFull
	}
	flightCtx, flightCancel := context.WithCancel(t.baseCtx)
	f := &thumbnailFlight{
		done:   make(chan struct{}),
		cancel: flightCancel,
	}
	t.inFlight[key] = f
	if t.flightsByDashboard[dashboardID] == nil {
		t.flightsByDashboard[dashboardID] = make(map[string]*thumbnailFlight)
	}
	t.flightsByDashboard[dashboardID][key] = f
	t.mu.Unlock()

	go func() {
		var renderErr error
		defer close(f.done)
		defer func() {
			if r := recover(); r != nil {
				renderErr = fmt.Errorf("panic during thumbnail capture: %v", r)
			}
			flightCancel()

			t.mu.Lock()
			delete(t.inFlight, key)
			if byDash, ok := t.flightsByDashboard[dashboardID]; ok {
				delete(byDash, key)
				if len(byDash) == 0 {
					delete(t.flightsByDashboard, dashboardID)
				}
			}
			if renderErr != nil && !errors.Is(renderErr, errThumbnailQueueTimeout) && !errors.Is(renderErr, errThumbnailRevoked) && !errors.Is(renderErr, context.Canceled) {
				now := t.now()
				t.lastErr[key] = now
				// Prune expired backoff entries so lastErr cannot grow unboundedly.
				if t.errorBackoff > 0 {
					for k, ts := range t.lastErr {
						if now.Sub(ts) >= t.errorBackoff {
							delete(t.lastErr, k)
						}
					}
				}
			} else if renderErr == nil {
				delete(t.lastErr, key)
			}
			t.mu.Unlock()

			f.err = renderErr
		}()

		renderErr = t.renderToDisk(flightCtx, dashboardID, versionHash)
	}()

	return f, nil
}

func (t *ThumbnailCache) renderToDisk(flightCtx context.Context, dashboardID, versionHash string) error {
	// Acquire a Chrome concurrency slot with a dedicated queue-wait timeout so queued renders
	// don't lose their render budget or poison error backoff.
	queueCtx, queueCancel := context.WithTimeout(flightCtx, t.queueTimeout)
	select {
	case t.sem <- struct{}{}:
		queueCancel()
		defer func() { <-t.sem }()
	case <-queueCtx.Done():
		queueCancel()
		if flightCtx.Err() != nil {
			return flightCtx.Err()
		}
		return errThumbnailQueueTimeout
	}

	renderCtx, renderCancel := context.WithTimeout(flightCtx, t.renderTimeout)
	defer renderCancel()

	pngBytes, err := t.captureFn(renderCtx, dashboardID)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(t.dir, thumbnailDirPerm); err != nil {
		return fmt.Errorf("failed to create thumbnail cache dir: %w", err)
	}

	idPrefix := thumbnailIDHash(dashboardID) + "-"
	tmpFile, err := os.CreateTemp(t.dir, idPrefix+"*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp thumbnail file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(pngBytes); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to write thumbnail file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close thumbnail file: %w", err)
	}

	// Atomically verify the dashboard is still public at the same version before publishing
	// the file and pruning older versions. Serialized with Delete() via fileMu so a revoked
	// or superseded render can never leave stale files on disk or clobber a newer version.
	t.fileMu.Lock()
	defer t.fileMu.Unlock()

	if flightCtx.Err() != nil {
		return flightCtx.Err()
	}
	checkCtx, checkCancel := context.WithTimeout(t.baseCtx, 5*time.Second)
	current := core.GetPublicDashboardInfo(t.app, checkCtx, dashboardID)
	checkCancel()
	if current == nil || t.VersionHash(current) != versionHash {
		return errThumbnailRevoked
	}

	finalPath := t.filePath(dashboardID, versionHash)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("failed to rename thumbnail file: %w", err)
	}
	cleanupTmp = false

	t.removeFilesWithPrefixLocked(idPrefix, filepath.Base(finalPath))
	return nil
}
