// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHasLeadingShaperIDComment(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		expected bool
	}{
		{
			name:     "missing comment",
			content:  "select 1",
			expected: false,
		},
		{
			name:     "valid comment with newline",
			content:  "-- shaperid:ckb0example12345678901234\nselect 1",
			expected: true,
		},
		{
			name:     "valid comment without newline",
			content:  "-- shaperid:ckb0example12345678901234",
			expected: true,
		},
		{
			name:     "comment with trailing spaces is invalid",
			content:  "-- shaperid:ckb0example12345678901234   \nselect 1",
			expected: false,
		},
		{
			name:     "comment with extra text is invalid",
			content:  "-- shaperid:ckb0example12345678901234 extra\nselect 1",
			expected: false,
		},
		{
			name:     "valid comment with CRLF newline",
			content:  "-- shaperid:ckb0example12345678901234\r\nselect 1\r\n",
			expected: true,
		},
		{
			name:     "comment with trailing spaces before CRLF is invalid",
			content:  "-- shaperid:ckb0example12345678901234   \r\nselect 1\r\n",
			expected: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasLeadingShaperIDComment(tc.content); got != tc.expected {
				t.Fatalf("expected %v, got %v for content %q", tc.expected, got, tc.content)
			}
		})
	}
}

func TestPrependAppMetadata(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		expected string
	}{
		{
			name:     "content without leading newline gets newline inserted",
			content:  "select 1",
			expected: "-- shaperid:testid\n\nselect 1",
		},
		{
			name:     "content with leading newline keeps newline",
			content:  "\nselect 1",
			expected: "-- shaperid:testid\n\nselect 1",
		},
		{
			name:     "empty content still ends with newline",
			content:  "",
			expected: "-- shaperid:testid\n\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := prependAppMetadata("testid", nil, tc.content)
			if got != tc.expected {
				t.Fatalf("expected %q, got %q", tc.expected, got)
			}
		})
	}
}

func TestEnsureShaperIDForFile(t *testing.T) {
	tmpDir := t.TempDir()
	filePath := filepath.Join(tmpDir, "sample.dashboard.sql")
	if err := os.WriteFile(filePath, []byte("select 1"), 0o644); err != nil {
		t.Fatalf("failed writing temp file: %v", err)
	}

	contentBytes, updated, newID, err := ensureShaperIDForFile(filePath)
	if err != nil {
		t.Fatalf("ensureShaperIDForFile returned error: %v", err)
	}
	if !updated {
		t.Fatalf("expected file to be updated with new shaper ID")
	}
	if newID == "" {
		t.Fatalf("expected new shaper ID to be returned")
	}
	if !strings.HasPrefix(string(contentBytes), "-- shaperid:"+newID) {
		t.Fatalf("expected file content to start with new shaper ID comment, got %q", string(contentBytes))
	}

	onDisk, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("failed rereading updated file: %v", err)
	}
	if string(onDisk) != string(contentBytes) {
		t.Fatalf("expected file contents to match return value")
	}

	_, updated, _, err = ensureShaperIDForFile(filePath)
	if err != nil {
		t.Fatalf("ensureShaperIDForFile returned error on already tagged file: %v", err)
	}
	if updated {
		t.Fatalf("did not expect second invocation to rewrite file")
	}
}

func TestEnsureShaperIDsForDir(t *testing.T) {
	tmpDir := t.TempDir()
	nestedDir := filepath.Join(tmpDir, "nested")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatalf("failed creating nested dir: %v", err)
	}

	withIDPath := filepath.Join(tmpDir, "with.dashboard.sql")
	if err := os.WriteFile(withIDPath, []byte("-- shaperid:test123\nselect 1"), 0o644); err != nil {
		t.Fatalf("failed writing withID file: %v", err)
	}

	withoutIDPath := filepath.Join(nestedDir, "without.dashboard.sql")
	if err := os.WriteFile(withoutIDPath, []byte("select 2"), 0o644); err != nil {
		t.Fatalf("failed writing withoutID file: %v", err)
	}

	_, err := ensureShaperIDsForDir(tmpDir)
	if err != nil {
		t.Fatalf("ensureShaperIDsForDir returned error: %v", err)
	}

	content, err := os.ReadFile(withoutIDPath)
	if err != nil {
		t.Fatalf("failed reading ensured file: %v", err)
	}
	if !strings.HasPrefix(string(content), "-- shaperid:") {
		t.Fatalf("expected ensured file to start with shaper ID comment, got %q", string(content))
	}
}

func TestExtractAppMetadataCRLF(t *testing.T) {
	content := "-- shaperid:abc123\r\n-- shapersync:2026-01-02T03:04:05Z\r\n\r\nSELECT 1;\r\n"
	meta := extractAppMetadata(content)
	if meta.ID != "abc123" {
		t.Fatalf("expected ID 'abc123', got %q", meta.ID)
	}
	if meta.SyncTimestamp == nil || meta.SyncTimestamp.Format("2006-01-02T15:04:05Z") != "2026-01-02T03:04:05Z" {
		t.Fatalf("expected parsed SyncTimestamp, got %v", meta.SyncTimestamp)
	}
}

func TestRelativeWatchFolderPath(t *testing.T) {
	watchDir := t.TempDir()

	rootFile := filepath.Join(watchDir, "sales.dashboard.sql")
	got, err := relativeWatchFolderPath(watchDir, rootFile)
	if err != nil {
		t.Fatalf("unexpected error for root file: %v", err)
	}
	if got != "" {
		t.Fatalf("expected empty folder path for root file, got %q", got)
	}

	nestedFile := filepath.Join(watchDir, "team", "q1", "sales.dashboard.sql")
	got, err = relativeWatchFolderPath(watchDir, nestedFile)
	if err != nil {
		t.Fatalf("unexpected error for nested file: %v", err)
	}
	if got != "/team/q1" {
		t.Fatalf("expected '/team/q1', got %q", got)
	}

	outsideFile := filepath.Join(filepath.Dir(watchDir), "other", "sales.dashboard.sql")
	if _, err := relativeWatchFolderPath(watchDir, outsideFile); err == nil {
		t.Fatal("expected error for file outside watch directory")
	}
}

type recordedCall struct {
	op          string // "create" or "save"
	dashboardID string
	name        string
	content     string
	folderPath  string
}

type mockDashboardClient struct {
	mu      sync.Mutex
	calls   []recordedCall
	nextID  int
	notifyC chan recordedCall
}

func newMockDashboardClient() *mockDashboardClient {
	return &mockDashboardClient{
		notifyC: make(chan recordedCall, 64),
	}
}

func (m *mockDashboardClient) CreateDashboard(_ context.Context, name, content, folderPath string) (string, error) {
	m.mu.Lock()
	m.nextID++
	id := fmt.Sprintf("shaper-tmp.test-%d", m.nextID)
	call := recordedCall{
		op:          "create",
		dashboardID: id,
		name:        name,
		content:     content,
		folderPath:  folderPath,
	}
	m.calls = append(m.calls, call)
	m.mu.Unlock()
	m.notifyC <- call
	return id, nil
}

func (m *mockDashboardClient) SaveDashboardQuery(_ context.Context, dashboardID, content string) error {
	m.mu.Lock()
	call := recordedCall{
		op:          "save",
		dashboardID: dashboardID,
		content:     content,
	}
	m.calls = append(m.calls, call)
	m.mu.Unlock()
	m.notifyC <- call
	return nil
}

func (m *mockDashboardClient) waitCall(t *testing.T, timeout time.Duration) recordedCall {
	t.Helper()
	select {
	case c := <-m.notifyC:
		return c
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for dashboard client call after %v", timeout)
		return recordedCall{}
	}
}

func (m *mockDashboardClient) expectNoCall(t *testing.T, duration time.Duration) {
	t.Helper()
	select {
	case c := <-m.notifyC:
		t.Fatalf("unexpected dashboard client call: %+v", c)
	case <-time.After(duration):
	}
}

func (m *mockDashboardClient) allCalls() []recordedCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]recordedCall, len(m.calls))
	copy(out, m.calls)
	return out
}

// writeTruncateThenChunked simulates how editors save larger files in place:
// open with O_TRUNC (emitting a Write event while 0 bytes), pause briefly, then write in chunks.
func writeTruncateThenChunked(t *testing.T, filePath, content string, truncPause time.Duration, chunkSize int) {
	t.Helper()
	f, err := os.OpenFile(filePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("failed opening file with O_TRUNC: %v", err)
	}
	if truncPause > 0 {
		time.Sleep(truncPause)
	}
	data := []byte(content)
	for offset := 0; offset < len(data); offset += chunkSize {
		end := offset + chunkSize
		if end > len(data) {
			end = len(data)
		}
		if _, err := f.Write(data[offset:end]); err != nil {
			f.Close()
			t.Fatalf("failed writing chunk: %v", err)
		}
		if end < len(data) {
			time.Sleep(2 * time.Millisecond)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatalf("failed closing file: %v", err)
	}
}

func TestWatch_TruncateThenWriteNeverSavesEmptyContent(t *testing.T) {
	tmpDir := t.TempDir()
	filePath := filepath.Join(tmpDir, "feature-demo.dashboard.sql")
	baseBody := strings.Repeat("SELECT 1 AS a, 'feature demo query padding' AS b;\n", 600) // ~30KB
	initial := "-- shaperid:demo123\n\n" + baseBody
	if err := os.WriteFile(filePath, []byte(initial), 0o644); err != nil {
		t.Fatalf("failed writing initial dashboard: %v", err)
	}

	client := newMockDashboardClient()
	watcher, err := Watch(WatchConfig{
		WatchDirPath:   tmpDir,
		Client:         client,
		NoOpen:         true,
		DebounceWindow: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Watch failed: %v", err)
	}
	defer watcher.Stop()

	// Perform 5 consecutive truncate-then-chunked saves (first creates, subsequent saves update).
	for i := 1; i <= 5; i++ {
		want := fmt.Sprintf("-- shaperid:demo123\n\n-- save %d\n%s", i, baseBody)
		writeTruncateThenChunked(t, filePath, want, 10*time.Millisecond, 8192)

		call := client.waitCall(t, 2*time.Second)
		expectedOp := "save"
		if i == 1 {
			expectedOp = "create"
		}
		if call.op != expectedOp {
			t.Fatalf("save %d: expected op %q, got %q", i, expectedOp, call.op)
		}
		if call.content != want {
			t.Fatalf("save %d: expected content length %d, got length %d", i, len(want), len(call.content))
		}
	}

	// Ensure no stray empty updates arrive afterwards.
	client.expectNoCall(t, 150*time.Millisecond)
}

func TestWatch_SlowTruncateBeyondDebounceSkipsEmptyUpdate(t *testing.T) {
	tmpDir := t.TempDir()
	filePath := filepath.Join(tmpDir, "feature-demo.dashboard.sql")
	initial := "-- shaperid:demo123\n\nSELECT 'v1';"
	if err := os.WriteFile(filePath, []byte(initial), 0o644); err != nil {
		t.Fatalf("failed writing initial dashboard: %v", err)
	}

	client := newMockDashboardClient()
	watcher, err := Watch(WatchConfig{
		WatchDirPath:   tmpDir,
		Client:         client,
		NoOpen:         true,
		DebounceWindow: 40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Watch failed: %v", err)
	}
	defer watcher.Stop()

	// First save creates the dashboard.
	v1 := "-- shaperid:demo123\n\nSELECT 'v1-saved';"
	if err := os.WriteFile(filePath, []byte(v1), 0o644); err != nil {
		t.Fatalf("failed writing v1: %v", err)
	}
	first := client.waitCall(t, 2*time.Second)
	if first.op != "create" || first.content != v1 {
		t.Fatalf("unexpected first call: %+v", first)
	}

	// Truncate the file and wait longer than the debounce window before writing v2.
	v2 := "-- shaperid:demo123\n\nSELECT 'v2-saved';"
	writeTruncateThenChunked(t, filePath, v2, 120*time.Millisecond, 4096)

	second := client.waitCall(t, 2*time.Second)
	if second.op != "save" {
		t.Fatalf("expected save op, got %q", second.op)
	}
	if second.content != v2 {
		t.Fatalf("expected content %q, got %q", v2, second.content)
	}

	for _, c := range client.allCalls() {
		if strings.TrimSpace(c.content) == "" {
			t.Fatalf("client received empty content call: %+v", c)
		}
	}
}

func TestWatch_EmptyNewFileThenWriteSuppressesSelfWrite(t *testing.T) {
	tmpDir := t.TempDir()
	client := newMockDashboardClient()
	watcher, err := Watch(WatchConfig{
		WatchDirPath:   tmpDir,
		Client:         client,
		NoOpen:         true,
		DebounceWindow: 40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Watch failed: %v", err)
	}
	defer watcher.Stop()

	// Create empty file first (like an AI agent or editor creating a blank file).
	filePath := filepath.Join(tmpDir, "fresh.dashboard.sql")
	if err := os.WriteFile(filePath, []byte(""), 0o644); err != nil {
		t.Fatalf("failed creating empty file: %v", err)
	}
	client.expectNoCall(t, 120*time.Millisecond)

	// Now write actual SQL without a shaperid comment.
	if err := os.WriteFile(filePath, []byte("SELECT 42;"), 0o644); err != nil {
		t.Fatalf("failed writing content: %v", err)
	}

	call := client.waitCall(t, 2*time.Second)
	if call.op != "create" {
		t.Fatalf("expected create op, got %q", call.op)
	}
	if !strings.HasPrefix(call.content, "-- shaperid:") || !strings.Contains(call.content, "SELECT 42;") {
		t.Fatalf("expected prepended shaperid and SQL, got %q", call.content)
	}

	// Self-write from ensureShaperIDForFile must not trigger a duplicate SaveDashboardQuery.
	client.expectNoCall(t, 150*time.Millisecond)

	// A subsequent user save of the exact same content (e.g., Ctrl+S reload) must still trigger SaveDashboardQuery.
	time.Sleep(15 * time.Millisecond)
	onDisk, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("failed reading file: %v", err)
	}
	if err := os.WriteFile(filePath, onDisk, 0o644); err != nil {
		t.Fatalf("failed resaving file: %v", err)
	}
	resave := client.waitCall(t, 2*time.Second)
	if resave.op != "save" || resave.content != string(onDisk) {
		t.Fatalf("expected resave to trigger save with full content, got %+v", resave)
	}
}

func TestWatch_TempSwapFileDoesNotBlockDashboardSave(t *testing.T) {
	tmpDir := t.TempDir()
	filePath := filepath.Join(tmpDir, "session.dashboard.sql")
	if err := os.WriteFile(filePath, []byte("-- shaperid:sess1\n\nSELECT 1;"), 0o644); err != nil {
		t.Fatalf("failed writing initial file: %v", err)
	}

	client := newMockDashboardClient()
	watcher, err := Watch(WatchConfig{
		WatchDirPath:   tmpDir,
		Client:         client,
		NoOpen:         true,
		DebounceWindow: 40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Watch failed: %v", err)
	}
	defer watcher.Stop()

	// Editor writes a swap/temp file right before saving the real dashboard file.
	swapPath := filepath.Join(tmpDir, ".session.dashboard.sql.swp")
	if err := os.WriteFile(swapPath, []byte("swap"), 0o644); err != nil {
		t.Fatalf("failed writing swap file: %v", err)
	}
	want := "-- shaperid:sess1\n\nSELECT 2;"
	if err := os.WriteFile(filePath, []byte(want), 0o644); err != nil {
		t.Fatalf("failed writing dashboard file: %v", err)
	}

	call := client.waitCall(t, 2*time.Second)
	if call.op != "create" || call.content != want {
		t.Fatalf("expected create with %q, got %+v", want, call)
	}
}

func TestWatch_BulkChangesOnlyRefreshConnectedDashboards(t *testing.T) {
	tmpDir := t.TempDir()
	connectedPath := filepath.Join(tmpDir, "open.dashboard.sql")
	untracked1 := filepath.Join(tmpDir, "other1.dashboard.sql")
	untracked2 := filepath.Join(tmpDir, "other2.dashboard.sql")

	for i, p := range []string{connectedPath, untracked1, untracked2} {
		content := fmt.Sprintf("-- shaperid:bulk%d\n\nSELECT %d;", i, i)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("failed writing %s: %v", p, err)
		}
	}

	client := newMockDashboardClient()
	watcher, err := Watch(WatchConfig{
		WatchDirPath:   tmpDir,
		Client:         client,
		NoOpen:         true,
		DebounceWindow: 60 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Watch failed: %v", err)
	}
	defer watcher.Stop()

	// First save opens/tracks connectedPath.
	if err := os.WriteFile(connectedPath, []byte("-- shaperid:bulk0\n\nSELECT 100;"), 0o644); err != nil {
		t.Fatalf("failed writing connectedPath: %v", err)
	}
	created := client.waitCall(t, 2*time.Second)
	if created.op != "create" {
		t.Fatalf("expected create, got %+v", created)
	}

	// Simulate an active WebSocket connection for connectedPath.
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	go func() {
		buf := make([]byte, 256)
		for {
			if _, err := clientConn.Read(buf); err != nil {
				return
			}
		}
	}()
	watcher.connMutex.Lock()
	watcher.connections[created.dashboardID] = []*websocketConn{{conn: serverConn, id: "test-conn"}}
	watcher.connMutex.Unlock()

	// Simulate git checkout modifying all 3 dashboards simultaneously.
	wantConnected := "-- shaperid:bulk0\n\nSELECT 200;"
	if err := os.WriteFile(connectedPath, []byte(wantConnected), 0o644); err != nil {
		t.Fatalf("failed writing connectedPath: %v", err)
	}
	if err := os.WriteFile(untracked1, []byte("-- shaperid:bulk1\n\nSELECT 201;"), 0o644); err != nil {
		t.Fatalf("failed writing untracked1: %v", err)
	}
	if err := os.WriteFile(untracked2, []byte("-- shaperid:bulk2\n\nSELECT 202;"), 0o644); err != nil {
		t.Fatalf("failed writing untracked2: %v", err)
	}

	updated := client.waitCall(t, 2*time.Second)
	if updated.op != "save" || updated.dashboardID != created.dashboardID || updated.content != wantConnected {
		t.Fatalf("expected only connected dashboard to update, got %+v", updated)
	}

	// Untracked dashboards must not be created during a bulk change.
	client.expectNoCall(t, 180*time.Millisecond)
}
