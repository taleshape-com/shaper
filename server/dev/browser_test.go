// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"reflect"
	"testing"
)

func TestBrowserCommand(t *testing.T) {
	testURL := "http://localhost:5454/dev-login?port=1234&state=abc"

	tests := []struct {
		name     string
		goos     string
		wsl      bool
		wantCmd  string
		wantArgs []string
	}{
		{
			name:     "windows",
			goos:     "windows",
			wsl:      false,
			wantCmd:  "rundll32",
			wantArgs: []string{"url.dll,FileProtocolHandler", testURL},
		},
		{
			name:     "darwin",
			goos:     "darwin",
			wsl:      false,
			wantCmd:  "open",
			wantArgs: []string{testURL},
		},
		{
			name:     "linux native",
			goos:     "linux",
			wsl:      false,
			wantCmd:  "xdg-open",
			wantArgs: []string{testURL},
		},
		{
			name:     "linux wsl",
			goos:     "linux",
			wsl:      true,
			wantCmd:  "rundll32.exe",
			wantArgs: []string{"url.dll,FileProtocolHandler", testURL},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd, args := browserCommand(tc.goos, tc.wsl, testURL)
			if cmd != tc.wantCmd {
				t.Fatalf("expected cmd %q, got %q", tc.wantCmd, cmd)
			}
			if !reflect.DeepEqual(args, tc.wantArgs) {
				t.Fatalf("expected args %v, got %v", tc.wantArgs, args)
			}
		})
	}
}

func TestValidateBrowserURL(t *testing.T) {
	valid := []string{
		"http://localhost:5454/dashboards/abc?dev=ws://localhost:1234/ws",
		"https://analytics.example.com/dev-login?port=1234&state=xyz",
	}
	for _, u := range valid {
		if err := validateBrowserURL(u); err != nil {
			t.Errorf("expected valid URL %q, got error: %v", u, err)
		}
	}

	invalid := []string{
		"",
		"file:///C:/Windows/System32/calc.exe",
		`\\attacker\share\evil.exe`,
		"javascript:alert(1)",
		"http://localhost:5454/\r\ncalc.exe",
		"https:///missing-host",
	}
	for _, u := range invalid {
		if err := validateBrowserURL(u); err == nil {
			t.Errorf("expected error for unsafe URL %q, got nil", u)
		}
	}
}
