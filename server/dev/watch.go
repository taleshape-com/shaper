// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
	"github.com/nrednav/cuid2"
	"github.com/syncthing/notify"
)

const (
	DASHBOARD_SUFFIX = ".dashboard.sql"
	TASK_SUFFIX      = ".task.sql"
	shaperIDPrefix   = "-- shaperid:"
	shaperSyncPrefix = "-- shapersync:"
)

type DashboardClient interface {
	CreateDashboard(ctx context.Context, name, content, folderPath string) (string, error)
	SaveDashboardQuery(ctx context.Context, dashboardID, content string) error
}

type WatchConfig struct {
	WatchDirPath   string
	Client         DashboardClient
	BaseURL        string
	NoOpen         bool
	DebounceWindow time.Duration
}

type selfWriteRecord struct {
	content string
	modTime time.Time
}

type Dev struct {
	c              chan notify.EventInfo
	stopCh         chan struct{}
	server         *http.Server
	port           int
	connections    map[string][]*websocketConn // dashboardID -> connections
	connMutex      sync.RWMutex
	dashboardFiles map[string]string // dashboardID -> file path
	filesMutex     sync.RWMutex
	client         DashboardClient
	baseURL        string
	noOpen         bool

	debounceWindow time.Duration
	debounceMutex  sync.Mutex
	debounceTimer  *time.Timer
	debounceGen    uint64
	pendingFiles   map[string]struct{}
	stopped        bool

	handleMutex sync.Mutex
	selfWrites  map[string]selfWriteRecord
}

type websocketConn struct {
	conn net.Conn
	id   string
}

type reloadMessage struct {
	Type        string `json:"type"`
	DashboardID string `json:"dashboardId"`
}

func Watch(cfg WatchConfig) (*Dev, error) {
	if cfg.WatchDirPath == "" {
		return nil, fmt.Errorf("watch directory is required")
	}
	if cfg.Client == nil {
		return nil, fmt.Errorf("dashboard client is required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "http://localhost:5454"
	}

	// Create Dev instance with websocket support
	dev := Dev{
		stopCh:         make(chan struct{}),
		connections:    make(map[string][]*websocketConn),
		dashboardFiles: make(map[string]string),
		client:         cfg.Client,
		baseURL:        strings.TrimSuffix(cfg.BaseURL, "/"),
		noOpen:         cfg.NoOpen,
		debounceWindow: cfg.DebounceWindow,
		pendingFiles:   make(map[string]struct{}),
		selfWrites:     make(map[string]selfWriteRecord),
	}

	// Start websocket server on random port
	port, server, err := dev.startWebSocketServer()
	if err != nil {
		return nil, fmt.Errorf("failed to start websocket server: %w", err)
	}
	dev.port = port
	dev.server = server

	fmt.Println("Watching directory:", cfg.WatchDirPath)

	// Make the channel buffered to ensure no event is dropped. Notify will drop
	// an event if the receiver is not able to keep up the sending pace.
	c := make(chan notify.EventInfo, 128)
	dev.c = c

	// Set up a watchpoint listening on events within current working directory.
	// Dispatch each create and remove events separately to c.
	absWatchDir, err := filepath.Abs(cfg.WatchDirPath)
	if err != nil {
		server.Close()
		return nil, err
	}

	fileCount, err := ensureShaperIDsForDir(absWatchDir)
	if err != nil {
		server.Close()
		return nil, fmt.Errorf("failed ensuring shaper IDs for dashboards in %s: %w", absWatchDir, err)
	}

	pluralSuffix := ""
	if fileCount != 1 {
		pluralSuffix = "s"
	}
	fmt.Printf("Found %d dashboard%s in watch directory.\n", fileCount, pluralSuffix)
	fmt.Printf("Dev server listening at :%d\n", port)
	fmt.Println(`
Create or edit any file with the .dashboard.sql extension in the watched directory.
A live-preview automatically opens in your browser.
The filename before the .dashboard.sql extension is the dashboard name.
Create sub-directories to organize dashboards into folders.`)

	if err := notify.Watch(filepath.Join(absWatchDir, "..."), c, notify.Create, notify.Write); err != nil {
		server.Close()
		return nil, err
	}

	go func() {
		for {
			select {
			case ei, ok := <-c:
				if !ok {
					return
				}
				dev.enqueueFileEvent(absWatchDir, ei.Path())
			case <-dev.stopCh:
				return
			}
		}
	}()

	return &dev, nil
}

func (d *Dev) Stop() {
	d.debounceMutex.Lock()
	if d.stopped {
		d.debounceMutex.Unlock()
		return
	}
	d.stopped = true
	if d.debounceTimer != nil {
		d.debounceTimer.Stop()
		d.debounceTimer = nil
	}
	d.pendingFiles = nil
	d.debounceMutex.Unlock()

	if d.c != nil {
		notify.Stop(d.c)
	}
	if d.stopCh != nil {
		close(d.stopCh)
	}
	if d.server != nil {
		d.server.Close()
	}
}

const eventDebounceWindow = 150 * time.Millisecond

func (d *Dev) debounceDuration() time.Duration {
	if d.debounceWindow > 0 {
		return d.debounceWindow
	}
	return eventDebounceWindow
}

func (d *Dev) isStopped() bool {
	d.debounceMutex.Lock()
	stopped := d.stopped
	d.debounceMutex.Unlock()
	return stopped
}

func isAppFile(filePath string) bool {
	return strings.HasSuffix(filePath, DASHBOARD_SUFFIX) || strings.HasSuffix(filePath, TASK_SUFFIX)
}

// enqueueFileEvent debounces filesystem events on the trailing edge so editors that
// save via truncate-then-write or multiple write calls finish writing before the file
// is read. Non-.sql files (editor swap/temp files, .git, etc.) are ignored before
// touching the debounce timer.
func (d *Dev) enqueueFileEvent(absWatchDir, filePath string) {
	if !isAppFile(filePath) && !strings.HasSuffix(filePath, ".sql") {
		return
	}

	d.debounceMutex.Lock()
	defer d.debounceMutex.Unlock()

	if d.stopped {
		return
	}

	if d.pendingFiles == nil {
		d.pendingFiles = make(map[string]struct{})
	}
	d.pendingFiles[filePath] = struct{}{}
	d.debounceGen++
	gen := d.debounceGen

	if d.debounceTimer != nil {
		d.debounceTimer.Stop()
	}
	d.debounceTimer = time.AfterFunc(d.debounceDuration(), func() {
		d.flushPendingEvents(absWatchDir, gen)
	})
}

func (d *Dev) flushPendingEvents(absWatchDir string, gen uint64) {
	d.debounceMutex.Lock()
	if d.stopped || d.debounceGen != gen || len(d.pendingFiles) == 0 {
		d.debounceMutex.Unlock()
		return
	}
	paths := make([]string, 0, len(d.pendingFiles))
	for p := range d.pendingFiles {
		paths = append(paths, p)
	}
	d.pendingFiles = make(map[string]struct{})
	d.debounceTimer = nil
	d.debounceMutex.Unlock()

	sort.Strings(paths)

	d.handleMutex.Lock()
	defer d.handleMutex.Unlock()

	if d.isStopped() {
		return
	}
	d.handlePendingFiles(absWatchDir, paths)
}

func (d *Dev) handlePendingFiles(absWatchDir string, paths []string) {
	var dashboards []string
	var tasks []string

	for _, p := range paths {
		if strings.HasSuffix(p, DASHBOARD_SUFFIX) {
			dashboards = append(dashboards, p)
		} else if strings.HasSuffix(p, TASK_SUFFIX) {
			tasks = append(tasks, p)
		} else if strings.HasSuffix(p, ".sql") {
			fmt.Printf("WARNING: %s ends with .sql but not with %s or %s; ignoring\n", p, DASHBOARD_SUFFIX, TASK_SUFFIX)
		}
	}

	if len(dashboards) == 1 {
		d.handleAppFile(absWatchDir, dashboards[0])
	} else if len(dashboards) > 1 {
		// Multiple dashboard files changed within the same debounce window (e.g., git checkout).
		// Only refresh dashboards that already have an active preview connection so we don't
		// open a flood of browser tabs.
		for _, p := range dashboards {
			if d.hasActiveConnectionForFile(p) {
				d.handleAppFile(absWatchDir, p)
			}
		}
	}

	if len(dashboards) <= 1 && len(tasks) == 1 {
		d.handleAppFile(absWatchDir, tasks[0])
	}
}

func (d *Dev) hasActiveConnectionForFile(filePath string) bool {
	d.filesMutex.RLock()
	existingDashboardID := ""
	for dashID, fp := range d.dashboardFiles {
		if fp == filePath {
			existingDashboardID = dashID
			break
		}
	}
	d.filesMutex.RUnlock()

	if existingDashboardID == "" {
		return false
	}

	d.connMutex.RLock()
	hasConn := len(d.connections[existingDashboardID]) > 0
	d.connMutex.RUnlock()
	return hasConn
}

func (d *Dev) recordSelfWrite(filePath, content string) {
	info, err := os.Stat(filePath)
	if err != nil {
		return
	}
	if d.selfWrites == nil {
		d.selfWrites = make(map[string]selfWriteRecord)
	}
	d.selfWrites[filePath] = selfWriteRecord{
		content: content,
		modTime: info.ModTime(),
	}
}

func (d *Dev) consumeSelfWrite(filePath string) bool {
	rec, ok := d.selfWrites[filePath]
	if !ok {
		return false
	}
	delete(d.selfWrites, filePath)

	info, err := os.Stat(filePath)
	if err != nil || !info.ModTime().Equal(rec.modTime) {
		return false
	}
	contentBytes, err := os.ReadFile(filePath)
	if err != nil {
		return false
	}
	return string(contentBytes) == rec.content
}

func (d *Dev) handleAppFile(absWatchDir, p string) {
	isDashboard := strings.HasSuffix(p, DASHBOARD_SUFFIX)
	isTask := strings.HasSuffix(p, TASK_SUFFIX)

	if !isDashboard && !isTask {
		if strings.HasSuffix(p, ".sql") {
			fmt.Printf("WARNING: %s ends with .sql but not with %s or %s; ignoring\n", p, DASHBOARD_SUFFIX, TASK_SUFFIX)
		}
		return
	}

	if d.consumeSelfWrite(p) {
		return
	}

	fPath, err := relativeWatchFolderPath(absWatchDir, p)
	if err != nil {
		fmt.Printf("ERROR: Failed removing prefix '%s' from dir %s: %s\n", absWatchDir, filepath.Dir(p), err)
		return
	}

	suffix := DASHBOARD_SUFFIX
	if isTask {
		suffix = TASK_SUFFIX
	}
	baseName := filepath.Base(p)
	name, found := strings.CutSuffix(baseName, suffix)
	if !found {
		fmt.Printf("ERROR: Failed removing suffix '%s' from file name '%s'\n", suffix, baseName)
		return
	}

	ctx := context.Background()
	contentBytes, updated, shaperID, err := ensureShaperIDForFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		fmt.Printf("ERROR: Failed ensuring ID comment in file '%s': %s\n", p, err)
		return
	}

	if updated {
		d.recordSelfWrite(p, string(contentBytes))
		fmt.Printf("Set id '%s' for file '%s'\n", shaperID, p)
	}

	if isTask {
		// For tasks, we just ensure the ID is generated but do not preview.
		return
	}

	content := string(contentBytes)
	if strings.TrimSpace(content) == "" {
		return
	}

	// Check if we have an existing dashboard for this file
	d.filesMutex.RLock()
	existingDashboardID := ""
	for dashID, filePath := range d.dashboardFiles {
		if filePath == p {
			existingDashboardID = dashID
			break
		}
	}
	d.filesMutex.RUnlock()

	var dashboardID string
	if existingDashboardID != "" {
		// Update existing dashboard
		err = d.client.SaveDashboardQuery(ctx, existingDashboardID, content)
		if err != nil {
			// Check if the error indicates the dashboard has expired (key not found)
			errStr := err.Error()
			if strings.Contains(errStr, "key not found") || strings.Contains(errStr, "failed to get dashboard") {
				// Dashboard expired, recreate it
				fmt.Printf("Temporary dashboard for '%s' expired, recreating\n", p)

				// Remove the expired dashboard from tracking
				d.filesMutex.Lock()
				delete(d.dashboardFiles, existingDashboardID)
				d.filesMutex.Unlock()

				// Create new dashboard
				dashboardID, err = d.client.CreateDashboard(ctx, name, content, fPath+"/")
				if err != nil {
					fmt.Printf("ERROR: Failed recreating expired dashboard for '%s': %s\n", p, err)
					return
				}

				// Track this file with new dashboard ID
				d.filesMutex.Lock()
				d.dashboardFiles[dashboardID] = p
				d.filesMutex.Unlock()

				fmt.Printf("Recreated expired dashboard for '%s/%s'\n", fPath, name)

				url := fmt.Sprintf("%s/dashboards/%s?dev=ws://localhost:%d/ws", d.baseURL, dashboardID, d.port)
				if !d.noOpen {
					fmt.Fprintf(os.Stdout, "Opening %s ...\n", url)
					if err := OpenURL(url); err != nil {
						fmt.Printf("ERROR: Failed opening '%s' in browser: %s\n", url, err)
					}
				} else {
					fmt.Fprintf(os.Stdout, "Dashboard URL: %s\n", url)
				}
				return
			}

			// Other error, log and return
			fmt.Printf("ERROR: Failed updating dashboard '%s': %s\n", p, err)
			return
		}
		dashboardID = existingDashboardID
		fmt.Printf("Updated %s%s%s\n", fPath+"/", name, DASHBOARD_SUFFIX)

		// Notify websocket clients
		notified := d.notifyClients(dashboardID)
		if !notified {
			url := fmt.Sprintf("%s/dashboards/%s?dev=ws://localhost:%d/ws", d.baseURL, dashboardID, d.port)
			if !d.noOpen {
				fmt.Fprintf(os.Stdout, "Opening %s ...\n", url)
				if err := OpenURL(url); err != nil {
					fmt.Printf("ERROR: Failed opening '%s' in browser: %s\n", url, err)
				}
			} else {
				fmt.Fprintf(os.Stdout, "Dashboard URL: %s\n", url)
			}
		}
		return
	}

	// Create new dashboard
	dashboardID, err = d.client.CreateDashboard(ctx, name, content, fPath+"/")
	if err != nil {
		fmt.Printf("ERROR: Failed creating dashboard for '%s': %s\n", p, err)
		return
	}

	// Track this file
	d.filesMutex.Lock()
	d.dashboardFiles[dashboardID] = p
	d.filesMutex.Unlock()

	fmt.Printf("Created new dashboard for '%s/%s'\n", fPath, name)

	url := fmt.Sprintf("%s/dashboards/%s?dev=ws://localhost:%d/ws", d.baseURL, dashboardID, d.port)
	if !d.noOpen {
		fmt.Fprintf(os.Stdout, "Opening %s ...\n", url)
		if err := OpenURL(url); err != nil {
			fmt.Printf("ERROR: Failed opening '%s' in browser: %s\b", url, err)
		}
	} else {
		fmt.Fprintf(os.Stdout, "Dashboard URL: %s\n", url)
	}
}

// startWebSocketServer starts a websocket server on a random port
func (d *Dev) startWebSocketServer() (int, *http.Server, error) {
	// Find a random available port
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		return 0, nil, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/ws", d.handleWebSocket())

	server := &http.Server{
		Addr:    fmt.Sprintf(":%d", port),
		Handler: mux,
	}

	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fmt.Printf("ERROR: WebSocket server error: %s\n", err)
		}
	}()

	return port, server, nil
}

// handleWebSocket handles websocket connections
func (d *Dev) handleWebSocket() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		dashboardID := r.URL.Query().Get("dashboardId")
		if dashboardID == "" {
			http.Error(w, "dashboardId parameter required", http.StatusBadRequest)
			return
		}

		conn, _, _, err := ws.UpgradeHTTP(r, w)
		if err != nil {
			fmt.Printf("ERROR: WebSocket upgrade failed: %s\n", err)
			return
		}

		wsConn := &websocketConn{
			conn: conn,
			id:   fmt.Sprintf("%s-%d", dashboardID, time.Now().UnixNano()),
		}

		// Add connection to the map
		d.connMutex.Lock()
		if d.connections[dashboardID] == nil {
			d.connections[dashboardID] = make([]*websocketConn, 0)
		}
		d.connections[dashboardID] = append(d.connections[dashboardID], wsConn)
		d.connMutex.Unlock()

		fmt.Printf("WebSocket connection established for dashboard '%s'\n", dashboardID)

		// Handle connection cleanup when it closes
		go func() {
			defer func() {
				conn.Close()
				d.removeConnection(dashboardID, wsConn.id)
				fmt.Printf("WebSocket connection closed for dashboard '%s'\n", dashboardID)
			}()

			// Keep connection alive by reading messages (though we don't expect any)
			for {
				_, _, err := wsutil.ReadClientData(conn)
				if err != nil {
					return
				}
			}
		}()
	}
}

// removeConnection removes a websocket connection from tracking
func (d *Dev) removeConnection(dashboardID, connID string) {
	d.connMutex.Lock()
	defer d.connMutex.Unlock()

	connections := d.connections[dashboardID]
	for i, conn := range connections {
		if conn.id == connID {
			d.connections[dashboardID] = append(connections[:i], connections[i+1:]...)
			break
		}
	}

	// Clean up empty dashboard entries
	if len(d.connections[dashboardID]) == 0 {
		delete(d.connections, dashboardID)
	}
}

// notifyClients sends a reload message to all connected clients for a dashboard
func (d *Dev) notifyClients(dashboardID string) bool {
	d.connMutex.RLock()
	connections := d.connections[dashboardID]
	d.connMutex.RUnlock()

	if len(connections) == 0 {
		return false
	}

	message := reloadMessage{
		Type:        "reload",
		DashboardID: dashboardID,
	}

	messageBytes := fmt.Sprintf(`{"type":"%s","dashboardId":"%s"}`, message.Type, message.DashboardID)

	for _, conn := range connections {
		go func(c *websocketConn) {
			err := wsutil.WriteServerMessage(c.conn, ws.OpText, []byte(messageBytes))
			if err != nil {
				// Connection is likely closed, it will be cleaned up by the read goroutine
				return
			}
		}(conn)
	}
	return true
}
// AppMetadata represents the metadata stored in comments at the top of an app file.
type AppMetadata struct {
	ID            string
	SyncTimestamp *time.Time
}

// relativeWatchFolderPath returns the slash-normalized folder path of filePath
// relative to absWatchDir: "" for files directly inside absWatchDir, or "/sub/dir"
// for files in subdirectories.
func relativeWatchFolderPath(absWatchDir, filePath string) (string, error) {
	relDir, err := filepath.Rel(absWatchDir, filepath.Dir(filePath))
	if err != nil {
		return "", err
	}
	if relDir == ".." || strings.HasPrefix(relDir, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path %s is outside watch directory %s", filePath, absWatchDir)
	}
	if relDir == "." {
		return "", nil
	}
	return "/" + filepath.ToSlash(relDir), nil
}

// extractAppMetadata reads the leading comments from the file content to extract the Shaper ID and Sync Timestamp.
func extractAppMetadata(content string) AppMetadata {
	var meta AppMetadata
	lines := strings.Split(content, "\n")
	for _, line := range lines {
		// Strip trailing CR so CRLF files on Windows parse cleanly while preserving
		// trailing space/tab validation.
		line = strings.TrimSuffix(line, "\r")
		// Use raw line for prefix matching to catch trailing spaces correctly
		if strings.HasPrefix(line, shaperIDPrefix) {
			id := strings.TrimPrefix(line, shaperIDPrefix)
			if id != "" && !strings.ContainsAny(id, " \t\r") {
				meta.ID = id
			}
		} else if strings.HasPrefix(line, shaperSyncPrefix) {
			timeStr := strings.TrimSpace(strings.TrimPrefix(line, shaperSyncPrefix))
			if t, err := time.Parse(time.RFC3339, timeStr); err == nil {
				meta.SyncTimestamp = &t
			}
		} else if strings.TrimSpace(line) != "" {
			// Stop searching once we hit a non-empty, non-metadata line
			break
		}
	}
	return meta
}

func hasLeadingShaperIDComment(content string) bool {
	meta := extractAppMetadata(content)
	return meta.ID != ""
}

func prependAppMetadata(id string, syncTime *time.Time, content string) string {
	var sb strings.Builder
	sb.WriteString(shaperIDPrefix)
	sb.WriteString(id)
	sb.WriteString("\n")

	if syncTime != nil {
		sb.WriteString(shaperSyncPrefix)
		sb.WriteString(syncTime.Format(time.RFC3339))
		sb.WriteString("\n")
	}

	if content != "" {
		if content[0] != '\n' && content[0] != '\r' {
			sb.WriteString("\n")
		}
		sb.WriteString(content)
	} else {
		sb.WriteString("\n")
	}
	return sb.String()
}

func ensureShaperIDForFile(filePath string) ([]byte, bool, string, error) {
	contentBytes, err := os.ReadFile(filePath)
	if err != nil {
		return nil, false, "", err
	}

	content := string(contentBytes)
	meta := extractAppMetadata(content)
	
	if meta.ID != "" || strings.TrimSpace(content) == "" {
		return contentBytes, false, meta.ID, nil
	}

	newID := cuid2.Generate()
	newContent := prependAppMetadata(newID, meta.SyncTimestamp, content)

	fileInfo, err := os.Stat(filePath)
	if err != nil {
		return nil, false, "", err
	}

	if err := os.WriteFile(filePath, []byte(newContent), fileInfo.Mode()); err != nil {
		return nil, false, "", err
	}

	return []byte(newContent), true, newID, nil
}

func ensureShaperIDsForDir(dir string) (int, error) {
	var aggregated error
	var fileCount int

	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		isDashboard := strings.HasSuffix(d.Name(), DASHBOARD_SUFFIX)
		isTask := strings.HasSuffix(d.Name(), TASK_SUFFIX)

		if !isDashboard && !isTask {
			if strings.HasSuffix(d.Name(), ".sql") {
				fmt.Printf("WARNING: %s ends with .sql but not with %s or %s; ignoring\n", p, DASHBOARD_SUFFIX, TASK_SUFFIX)
			}
			return nil
		}

		fileCount++

		_, updated, shaperID, err := ensureShaperIDForFile(p)
		if err != nil {
			fmt.Printf("ERROR: Failed ensuring ID comment in file '%s': %s\n", p, err)
			aggregated = errors.Join(aggregated, fmt.Errorf("%s: %w", p, err))
			return nil
		}

		if updated {
			fmt.Printf("Set id '%s' for file '%s'\n", shaperID, p)
		}

		return nil
	})

	if err != nil {
		return fileCount, err
	}

	return fileCount, aggregated
}
