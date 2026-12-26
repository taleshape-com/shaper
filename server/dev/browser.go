// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"fmt"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
)

// OpenURL opens the specified HTTP(S) URL in the default browser of the user.
func OpenURL(rawURL string) error {
	if err := validateBrowserURL(rawURL); err != nil {
		return err
	}
	cmd, args := browserCommand(runtime.GOOS, isWSL(), rawURL)
	return exec.Command(cmd, args...).Start()
}

func validateBrowserURL(rawURL string) error {
	if strings.ContainsAny(rawURL, "\x00\r\n") {
		return fmt.Errorf("invalid browser URL: contains control characters")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid browser URL: %w", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported browser URL scheme %q (only http and https are allowed)", parsed.Scheme)
	}
	if parsed.Host == "" {
		return fmt.Errorf("invalid browser URL: missing host")
	}
	return nil
}

func browserCommand(goos string, wsl bool, targetURL string) (string, []string) {
	switch goos {
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", targetURL}
	case "darwin":
		return "open", []string{targetURL}
	default:
		if wsl {
			// Use rundll32.exe directly instead of cmd.exe /c start so query strings
			// containing '&' (e.g. dev-login?port=...&state=...) are not interpreted
			// as shell command separators.
			return "rundll32.exe", []string{"url.dll,FileProtocolHandler", targetURL}
		}
		return "xdg-open", []string{targetURL}
	}
}

// isWSL checks if the Go program is running inside Windows Subsystem for Linux
func isWSL() bool {
	releaseData, err := exec.Command("uname", "-r").Output()
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(releaseData)), "microsoft")
}
