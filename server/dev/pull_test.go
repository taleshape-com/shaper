// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"os"
	"path/filepath"
	"shaper/server/api"
	"testing"
	"time"
)

func TestValidateInsideBaseDir(t *testing.T) {
	baseDir := t.TempDir()

	tests := []struct {
		name      string
		target    string
		expectErr bool
	}{
		{name: "same directory", target: baseDir, expectErr: false},
		{name: "subdirectory", target: filepath.Join(baseDir, "sub", "dir"), expectErr: false},
		{name: "parent traversal", target: filepath.Join(baseDir, "..", "escape"), expectErr: true},
		{name: "double parent traversal", target: filepath.Join(baseDir, "..", "..", "escape"), expectErr: true},
		{name: "nested then escape", target: filepath.Join(baseDir, "sub", "..", "..", "escape"), expectErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateInsideBaseDir(baseDir, tc.target)
			if tc.expectErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !tc.expectErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestWriteAppFilePathTraversal(t *testing.T) {
	baseDir := t.TempDir()

	app := api.App{
		ID:        "test-id",
		Name:      "test",
		Type:      "dashboard",
		Path:      "/../../etc",
		Content:   "SELECT 1",
		UpdatedAt: time.Now(),
	}

	err := writeAppFile(baseDir, app)
	if err == nil {
		t.Fatal("expected path traversal to be rejected")
	}

	escapedDir := filepath.Join(baseDir, "..", "..", "etc")
	if _, statErr := os.Stat(escapedDir); statErr == nil {
		t.Fatal("directory was created outside base dir")
	}
}

func TestWriteAppFileSafePath(t *testing.T) {
	baseDir := t.TempDir()

	app := api.App{
		ID:        "test-id",
		Name:      "test",
		Type:      "dashboard",
		Path:      "/dashboards/analytics",
		Content:   "SELECT 1",
		UpdatedAt: time.Now(),
	}

	err := writeAppFile(baseDir, app)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	filePath := filepath.Join(baseDir, "dashboards", "analytics", "test"+DASHBOARD_SUFFIX)
	if _, err := os.Stat(filePath); err != nil {
		t.Fatalf("expected file to exist at %s: %v", filePath, err)
	}
}

func TestSanitizeFileNameForOS(t *testing.T) {
	tests := []struct {
		name  string
		goos  string
		input string
		want  string
	}{
		{name: "linux keeps colon", goos: "linux", input: "Sales: Q1?", want: "Sales: Q1?"},
		{name: "linux replaces slashes", goos: "linux", input: "a/b\\c", want: "a_b_c"},
		{name: "windows replaces forbidden chars", goos: "windows", input: `Sales: Q1 <2026> "Rev" | *?`, want: "Sales_ Q1 _2026_ _Rev_ _ __"},
		{name: "windows trims trailing dots and spaces", goos: "windows", input: "Revenue. . ", want: "Revenue"},
		{name: "windows prefixes reserved CON", goos: "windows", input: "CON", want: "_CON"},
		{name: "windows prefixes reserved nul lowercase", goos: "windows", input: "nul", want: "_nul"},
		{name: "windows prefixes reserved COM1 with dot", goos: "windows", input: "com1.report", want: "_com1.report"},
		{name: "windows all dots falls back to underscore", goos: "windows", input: "...", want: "_"},
		{name: "windows normal name unchanged", goos: "windows", input: "Weekly Revenue", want: "Weekly Revenue"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeFileNameForOS(tc.input, tc.goos); got != tc.want {
				t.Fatalf("sanitizeFileNameForOS(%q, %q) = %q, want %q", tc.input, tc.goos, got, tc.want)
			}
		})
	}
}

func TestCanonicalPathKeyForOS(t *testing.T) {
	if got := canonicalPathKeyForOS("Reports/Sales.dashboard.sql", "windows"); got != canonicalPathKeyForOS("reports/sales.dashboard.sql", "windows") {
		t.Fatalf("expected case-insensitive canonical key on windows, got %q", got)
	}
	if canonicalPathKeyForOS("Reports/Sales.dashboard.sql", "linux") == canonicalPathKeyForOS("reports/sales.dashboard.sql", "linux") {
		t.Fatal("expected case-sensitive canonical key on linux")
	}
}

func TestIsSameFile(t *testing.T) {
	dir := t.TempDir()
	fileA := filepath.Join(dir, "a.sql")
	fileB := filepath.Join(dir, "b.sql")
	if err := os.WriteFile(fileA, []byte("SELECT 1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("SELECT 2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !isSameFile(fileA, fileA) {
		t.Fatal("expected fileA to be the same file as itself")
	}
	if isSameFile(fileA, fileB) {
		t.Fatal("expected fileA and fileB to be different files")
	}
}
