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

	"github.com/labstack/echo/v4"
)

const (
	defaultPreviewRenderTimeout = 30 * time.Second
	defaultPreviewQueueTimeout  = 10 * time.Second
	defaultPreviewConcurrency   = 2
	defaultPreviewMaxQueued     = 16
	defaultPreviewErrorBackoff  = 30 * time.Second
	previewDirPerm              = 0o700
)

var (
	errPreviewQueueTimeout = errors.New("timed out waiting for preview render slot")
	errPreviewQueueFull    = errors.New("preview render queue is full")
	errPreviewRevoked      = errors.New("dashboard is no longer public or version changed")
)

type previewFlight struct {
	done   chan struct{}
	cancel context.CancelFunc
	err    error
}

// PreviewCache renders and caches public dashboard social preview screenshots on disk.
// Screenshots are keyed by dashboard ID and a version hash derived from dashboard updated_at
// (and custom CSS ETag), with an optional TTL for periodic data refreshes.
type PreviewCache struct {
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
	inFlight           map[string]*previewFlight
	flightsByDashboard map[string]map[string]*previewFlight
	lastErr            map[string]time.Time
}

func NewPreviewCache(app *core.App, cssStore *CustomCSSStore, internalUrl string) *PreviewCache {
	var dir string
	var ttl time.Duration
	if app != nil {
		dir = strings.TrimSpace(app.PreviewCacheDir)
		ttl = app.PreviewTTL
	}
	if ttl < 0 {
		ttl = 0
	}

	chromeAvailable := false
	if dir != "" && internalUrl != "" {
		chromeAvailable = pdf.IsChromeAvailable()
		if !chromeAvailable {
			if app != nil && app.Logger != nil {
				app.Logger.Info("Chrome not found; public dashboard preview thumbnails disabled")
			}
		} else if err := os.MkdirAll(dir, previewDirPerm); err != nil {
			if app != nil && app.Logger != nil {
				app.Logger.Warn("Failed to create preview cache directory; preview thumbnails disabled",
					slog.String("dir", dir), slog.Any("error", err))
			}
			chromeAvailable = false
		}
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())

	p := &PreviewCache{
		app:                app,
		cssStore:           cssStore,
		dir:                dir,
		ttl:                ttl,
		internalUrl:        internalUrl,
		chromeAvailable:    chromeAvailable,
		renderTimeout:      defaultPreviewRenderTimeout,
		queueTimeout:       defaultPreviewQueueTimeout,
		maxQueued:          defaultPreviewMaxQueued,
		errorBackoff:       defaultPreviewErrorBackoff,
		now:                time.Now,
		baseCtx:            baseCtx,
		baseCancel:         baseCancel,
		sem:                make(chan struct{}, defaultPreviewConcurrency),
		inFlight:           make(map[string]*previewFlight),
		flightsByDashboard: make(map[string]map[string]*previewFlight),
		lastErr:            make(map[string]time.Time),
	}
	p.captureFn = func(ctx context.Context, dashboardID string) ([]byte, error) {
		var logger *slog.Logger
		var noSandbox bool
		if app != nil {
			logger = app.Logger
			noSandbox = app.NoChromeSandbox
		}
		return pdf.CaptureDashboardPreview(ctx, logger, internalUrl, dashboardID, noSandbox)
	}

	if app != nil && dir != "" {
		app.SetOnDashboardPreviewInvalidate(p.Delete)
		p.cleanupOrphaned()
	}

	return p
}

// Close cancels all in-flight Chrome preview renders during graceful shutdown.
func (p *PreviewCache) Close() {
	if p == nil {
		return
	}
	p.baseCancel()
}

// cleanupOrphaned removes cached preview files on disk that no longer correspond to a public
// dashboard (e.g. deleted or un-published while this node was offline) as well as stale temp files.
func (p *PreviewCache) cleanupOrphaned() {
	if p == nil || p.dir == "" || p.app == nil || p.app.Sqlite == nil {
		return
	}
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && p.app.Logger != nil {
			p.app.Logger.Warn("failed to read preview cache directory during startup cleanup",
				slog.String("dir", p.dir), slog.Any("error", err))
		}
		return
	}
	if len(entries) == 0 {
		return
	}

	validPrefixes := make(map[string]struct{})
	if !p.app.NoPublicSharing {
		var ids []string
		if err := p.app.Sqlite.Select(&ids, `SELECT id FROM apps WHERE type = 'dashboard' AND visibility = 'public'`); err != nil {
			if p.app.Logger != nil {
				p.app.Logger.Warn("failed to query public dashboards during preview cache cleanup", slog.Any("error", err))
			}
			return
		}
		for _, id := range ids {
			validPrefixes[previewIDHash(id)] = struct{}{}
		}
	}

	now := p.now()
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		fullPath := filepath.Join(p.dir, name)
		if strings.HasSuffix(name, ".tmp") {
			if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) >= p.renderTimeout {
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

// Enabled reports whether preview rendering is active (Chrome is available and cache directory is configured).
func (p *PreviewCache) Enabled() bool {
	return p != nil && p.chromeAvailable && p.dir != ""
}

// VersionHash returns a deterministic short hash bound to the dashboard's updated_at timestamp
// and current custom CSS ETag.
func (p *PreviewCache) VersionHash(info *core.PublicDashboardInfo) string {
	cssEtag := ""
	if p != nil && p.cssStore != nil {
		_, cssEtag, _, _ = p.cssStore.Get()
	}
	raw := info.ID + "\x00" + info.UpdatedAt.UTC().Format(time.RFC3339Nano) + "\x00" + cssEtag
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:8])
}

func previewIDHash(dashboardID string) string {
	sum := sha256.Sum256([]byte(dashboardID))
	return hex.EncodeToString(sum[:8])
}

func (p *PreviewCache) filePath(dashboardID, versionHash string) string {
	return filepath.Join(p.dir, previewIDHash(dashboardID)+"-"+versionHash+".png")
}

func (p *PreviewCache) etagFor(versionHash string, modTime time.Time) string {
	if p.ttl > 0 {
		return fmt.Sprintf("%s-%x", versionHash, modTime.UTC().Unix())
	}
	return versionHash
}

// Delete cancels any in-flight renders and removes all cached preview screenshots on disk
// for the given dashboard ID.
func (p *PreviewCache) Delete(dashboardID string) {
	if p == nil || dashboardID == "" {
		return
	}

	p.mu.Lock()
	var cancels []context.CancelFunc
	if flights, ok := p.flightsByDashboard[dashboardID]; ok {
		for _, f := range flights {
			if f.cancel != nil {
				cancels = append(cancels, f.cancel)
			}
		}
	}
	errPrefix := dashboardID + ":"
	for k := range p.lastErr {
		if strings.HasPrefix(k, errPrefix) {
			delete(p.lastErr, k)
		}
	}
	p.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}

	if p.dir == "" {
		return
	}
	p.fileMu.Lock()
	defer p.fileMu.Unlock()
	p.removeFilesWithPrefixLocked(previewIDHash(dashboardID)+"-", "")
}

func (p *PreviewCache) removeFilesWithPrefixLocked(prefix string, keepBase string) {
	entries, err := os.ReadDir(p.dir)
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
		_ = os.Remove(filepath.Join(p.dir, name))
	}
}

// Prewarm triggers an asynchronous screenshot render if the preview is missing or expired.
// Skips silently if a render for this dashboard is already in flight or the render pool is busy.
func (p *PreviewCache) Prewarm(info *core.PublicDashboardInfo) {
	if !p.Enabled() || info == nil {
		return
	}

	// Avoid recursive pre-warming when Chrome itself loads /view/:id, and avoid queuing
	// background renders from unauthenticated /view/:id traffic when Chrome slots are busy.
	p.mu.Lock()
	alreadyRendering := len(p.flightsByDashboard[info.ID]) > 0
	busy := len(p.inFlight) >= cap(p.sem)
	p.mu.Unlock()
	if alreadyRendering || busy {
		return
	}

	versionHash := p.VersionHash(info)
	path := p.filePath(info.ID, versionHash)
	if stat, err := os.Stat(path); err == nil && stat.Mode().IsRegular() {
		if p.ttl <= 0 || p.now().Sub(stat.ModTime()) < p.ttl {
			return
		}
	}
	_, _ = p.startRender(info.ID, versionHash)
}

// Handler serves GET/HEAD /api/public/:id/preview.png directly from the disk cache,
// generating the screenshot on demand when needed.
func (p *PreviewCache) Handler() echo.HandlerFunc {
	return func(c echo.Context) error {
		dashboardID := c.Param("id")
		if dashboardID == "" {
			return c.NoContent(http.StatusNotFound)
		}

		// Always verify public visibility in SQLite before touching the cache so
		// deleted, private, or password-protected dashboards never leak cached images.
		info := core.GetPublicDashboardInfo(p.app, c.Request().Context(), dashboardID)
		if info == nil {
			return c.NoContent(http.StatusNotFound)
		}

		if !p.Enabled() {
			return c.NoContent(http.StatusNotFound)
		}

		versionHash := p.VersionHash(info)
		path := p.filePath(info.ID, versionHash)

		served, expired, err := p.serveFile(c, path, versionHash)
		if err != nil {
			return err
		}
		if served {
			if expired {
				// Stale-while-revalidate: response was served immediately so social crawlers
				// don't time out; refresh in the background for subsequent requests.
				_, _ = p.startRender(info.ID, versionHash)
			}
			return nil
		}

		if err := p.ensureRendered(c.Request().Context(), info.ID, versionHash); err != nil {
			if errors.Is(err, errPreviewRevoked) {
				return c.NoContent(http.StatusNotFound)
			}
			if c.Request().Context().Err() != nil {
				return nil
			}
			if p.app != nil && p.app.Logger != nil {
				p.app.Logger.Warn("failed to render public dashboard preview",
					slog.String("dashboardId", info.ID), slog.Any("error", err))
			}
			return p.writeUnavailable(c)
		}

		if c.Request().Context().Err() != nil {
			return nil
		}

		// Re-check visibility without deleting on client cancellation; Delete() handles revocation.
		if core.GetPublicDashboardInfo(p.app, c.Request().Context(), dashboardID) == nil {
			return c.NoContent(http.StatusNotFound)
		}

		served, _, err = p.serveFile(c, path, versionHash)
		if err != nil {
			return err
		}
		if !served {
			return p.writeUnavailable(c)
		}
		return nil
	}
}

func (p *PreviewCache) writeUnavailable(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	retrySecs := int(p.errorBackoff.Seconds())
	if retrySecs < 1 {
		retrySecs = 10
	}
	c.Response().Header().Set("Retry-After", strconv.Itoa(retrySecs))
	return c.NoContent(http.StatusServiceUnavailable)
}

func (p *PreviewCache) serveFile(c echo.Context, path string, versionHash string) (served bool, expired bool, err error) {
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

	expired = p.ttl > 0 && p.now().Sub(stat.ModTime()) >= p.ttl
	etag := p.etagFor(versionHash, stat.ModTime())

	c.Response().Header().Set("ETag", `"`+etag+`"`)
	c.Response().Header().Set("Cache-Control", "public, max-age=0, must-revalidate")
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")

	// http.ServeContent handles If-None-Match (304 Not Modified), If-Modified-Since,
	// HEAD requests, Range requests, and Content-Type ("image/png") directly from disk.
	http.ServeContent(c.Response(), c.Request(), "preview.png", stat.ModTime(), f)
	return true, expired, nil
}

func (p *PreviewCache) ensureRendered(ctx context.Context, dashboardID, versionHash string) error {
	flight, err := p.startRender(dashboardID, versionHash)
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

func (p *PreviewCache) startRender(dashboardID, versionHash string) (*previewFlight, error) {
	key := dashboardID + ":" + versionHash

	p.mu.Lock()
	if f, ok := p.inFlight[key]; ok {
		p.mu.Unlock()
		return f, nil
	}
	if p.errorBackoff > 0 {
		if failedAt, ok := p.lastErr[key]; ok {
			if p.now().Sub(failedAt) < p.errorBackoff {
				p.mu.Unlock()
				return nil, fmt.Errorf("preview render temporarily backed off after recent error")
			}
			delete(p.lastErr, key)
		}
	}
	if p.maxQueued > 0 && len(p.inFlight) >= p.maxQueued {
		p.mu.Unlock()
		return nil, errPreviewQueueFull
	}
	flightCtx, flightCancel := context.WithCancel(p.baseCtx)
	f := &previewFlight{
		done:   make(chan struct{}),
		cancel: flightCancel,
	}
	p.inFlight[key] = f
	if p.flightsByDashboard[dashboardID] == nil {
		p.flightsByDashboard[dashboardID] = make(map[string]*previewFlight)
	}
	p.flightsByDashboard[dashboardID][key] = f
	p.mu.Unlock()

	go func() {
		var renderErr error
		defer close(f.done)
		defer func() {
			if r := recover(); r != nil {
				renderErr = fmt.Errorf("panic during preview capture: %v", r)
			}
			flightCancel()

			p.mu.Lock()
			delete(p.inFlight, key)
			if byDash, ok := p.flightsByDashboard[dashboardID]; ok {
				delete(byDash, key)
				if len(byDash) == 0 {
					delete(p.flightsByDashboard, dashboardID)
				}
			}
			if renderErr != nil && !errors.Is(renderErr, errPreviewQueueTimeout) && !errors.Is(renderErr, errPreviewRevoked) && !errors.Is(renderErr, context.Canceled) {
				now := p.now()
				p.lastErr[key] = now
				// Prune expired backoff entries so lastErr cannot grow unboundedly.
				if p.errorBackoff > 0 {
					for k, ts := range p.lastErr {
						if now.Sub(ts) >= p.errorBackoff {
							delete(p.lastErr, k)
						}
					}
				}
			} else if renderErr == nil {
				delete(p.lastErr, key)
			}
			p.mu.Unlock()

			f.err = renderErr
		}()

		renderErr = p.renderToDisk(flightCtx, dashboardID, versionHash)
	}()

	return f, nil
}

func (p *PreviewCache) renderToDisk(flightCtx context.Context, dashboardID, versionHash string) error {
	// Acquire a Chrome concurrency slot with a dedicated queue-wait timeout so queued renders
	// don't lose their render budget or poison error backoff.
	queueCtx, queueCancel := context.WithTimeout(flightCtx, p.queueTimeout)
	select {
	case p.sem <- struct{}{}:
		queueCancel()
		defer func() { <-p.sem }()
	case <-queueCtx.Done():
		queueCancel()
		if flightCtx.Err() != nil {
			return flightCtx.Err()
		}
		return errPreviewQueueTimeout
	}

	renderCtx, renderCancel := context.WithTimeout(flightCtx, p.renderTimeout)
	defer renderCancel()

	pngBytes, err := p.captureFn(renderCtx, dashboardID)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(p.dir, previewDirPerm); err != nil {
		return fmt.Errorf("failed to create preview cache dir: %w", err)
	}

	idPrefix := previewIDHash(dashboardID) + "-"
	tmpFile, err := os.CreateTemp(p.dir, idPrefix+"*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp preview file: %w", err)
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
		return fmt.Errorf("failed to write preview file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close preview file: %w", err)
	}

	// Atomically verify the dashboard is still public at the same version before publishing
	// the file and pruning older versions. Serialized with Delete() via fileMu so a revoked
	// or superseded render can never leave stale files on disk or clobber a newer version.
	p.fileMu.Lock()
	defer p.fileMu.Unlock()

	if flightCtx.Err() != nil {
		return flightCtx.Err()
	}
	checkCtx, checkCancel := context.WithTimeout(p.baseCtx, 5*time.Second)
	current := core.GetPublicDashboardInfo(p.app, checkCtx, dashboardID)
	checkCancel()
	if current == nil || p.VersionHash(current) != versionHash {
		return errPreviewRevoked
	}

	finalPath := p.filePath(dashboardID, versionHash)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("failed to rename preview file: %w", err)
	}
	cleanupTmp = false

	p.removeFilesWithPrefixLocked(idPrefix, filepath.Base(finalPath))
	return nil
}
