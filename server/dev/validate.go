// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	maxValidateRateLimitRetries = 6
	maxValidateRetryAfter       = 60 * time.Second
)

type ValidateResponse struct {
	Valid    bool     `json:"valid"`
	Duration int64    `json:"duration"`
	Error    string   `json:"error,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

func RunValidateCommand(ctx context.Context, configPath, urlOverride, credentialsFile string, args []string) error {
	cfg, err := loadOrPromptConfig(configPath, urlOverride)
	if err != nil {
		return err
	}

	store, err := CredentialStoreForPath(credentialsFile)
	if err != nil {
		return err
	}

	systemCfg, err := fetchSystemConfig(ctx, cfg.URL, store)
	if err != nil {
		return err
	}
	if systemCfg.NoCustomSQL() {
		return fmt.Errorf("dashboard validation is disabled on this server because custom SQL is disabled")
	}

	client, err := newCLIClient(ctx, cfg.URL, store, systemCfg.LoginRequired)
	if err != nil {
		return err
	}

	// Figure out files to validate
	var filesToValidate []string
	if len(args) == 0 {
		// Scan directory
		watchDir, err := resolvePathRelativeToConfig(cfg.Directory, configPath)
		if err != nil {
			return fmt.Errorf("failed to resolve directory: %w", err)
		}
		if err := ensureDirExists(watchDir); err != nil {
			return err
		}

		err = filepath.WalkDir(watchDir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			isDashboard := strings.HasSuffix(d.Name(), DASHBOARD_SUFFIX)
			if isDashboard {
				filesToValidate = append(filesToValidate, p)
			}
			return nil
		})
		if err != nil {
			return err
		}
	} else {
		// Walk provided paths
		for _, arg := range args {
			stat, err := os.Stat(arg)
			if err != nil {
				return fmt.Errorf("invalid path %s: %w", arg, err)
			}
			if stat.IsDir() {
				err = filepath.WalkDir(arg, func(p string, d fs.DirEntry, walkErr error) error {
					if walkErr != nil {
						return walkErr
					}
					if d.IsDir() {
						return nil
					}
					isDashboard := strings.HasSuffix(d.Name(), DASHBOARD_SUFFIX)
					if isDashboard {
						filesToValidate = append(filesToValidate, p)
					}
					return nil
				})
				if err != nil {
					return err
				}
			} else {
				isDashboard := strings.HasSuffix(stat.Name(), DASHBOARD_SUFFIX)
				isTask := strings.HasSuffix(stat.Name(), TASK_SUFFIX)
				if isTask {
					return fmt.Errorf("task validation is not supported yet: %s", arg)
				}
				if !isDashboard {
					return fmt.Errorf("file %s is not a dashboard (must end with %s)", arg, DASHBOARD_SUFFIX)
				}
				filesToValidate = append(filesToValidate, arg)
			}
		}
	}

	if len(filesToValidate) == 0 {
		fmt.Println("No dashboards found to validate.")
		return nil
	}

	fmt.Printf("Validating %d dashboards...\n\n", len(filesToValidate))

	hasErrors := false
	var errorsCount int
	var warningsCount int

	absConfigPath, err := resolveAbsolutePath(configPath)
	if err != nil {
		return fmt.Errorf("failed to resolve config path: %w", err)
	}
	configDir := filepath.Dir(absConfigPath)

	for _, p := range filesToValidate {
		displayPath := p
		if absP, err := resolveAbsolutePath(p); err == nil {
			if rel, err := filepath.Rel(configDir, absP); err == nil {
				displayPath = rel
			}
		}

		contentBytes, err := os.ReadFile(p)
		if err != nil {
			fmt.Printf("ERROR reading %s: %v\n", displayPath, err)
			errorsCount++
			hasErrors = true
			continue
		}

		content := string(contentBytes)

		meta := extractAppMetadata(content)
		if meta.ID == "" {
			fmt.Printf("❌ %s\n   Error: missing shaperid comment. Run `shaper ids` to generate IDs for all apps.\n", displayPath)
			errorsCount++
			hasErrors = true
			continue
		}

		reqBody, err := json.Marshal(map[string]string{
			"type": "dashboard",
			"sql":  content,
		})
		if err != nil {
			return err
		}

		resp, err := doValidateRequest(ctx, client, reqBody, displayPath, sleepWithContext)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			fmt.Printf("ERROR communicating with server for %s: %v\n", displayPath, err)
			errorsCount++
			hasErrors = true
			continue
		}

		if resp.StatusCode != http.StatusOK {
			err := decodeAPIError(resp)
			resp.Body.Close()
			fmt.Printf("ERROR from server for %s: %v\n", displayPath, err)
			errorsCount++
			hasErrors = true
			continue
		}

		var valResp ValidateResponse
		if err := json.NewDecoder(resp.Body).Decode(&valResp); err != nil {
			fmt.Printf("ERROR decoding response for %s: %v\n", displayPath, err)
			resp.Body.Close()
			errorsCount++
			hasErrors = true
			continue
		}
		resp.Body.Close()

		safePath := sanitizeTerminalOutput(displayPath)
		if valResp.Valid {
			if valResp.Duration > 0 {
				fmt.Printf("✅ %s (%dms)\n", safePath, valResp.Duration)
			} else {
				fmt.Printf("✅ %s\n", safePath)
			}
			for _, w := range valResp.Warnings {
				fmt.Printf("   ⚠️  Warning: %s\n", sanitizeTerminalOutput(w))
				warningsCount++
			}
		} else {
			safeErr := sanitizeTerminalOutput(valResp.Error)
			if valResp.Duration > 0 {
				fmt.Printf("❌ %s (%dms)\n   Error: %s\n", safePath, valResp.Duration, safeErr)
			} else {
				fmt.Printf("❌ %s\n   Error: %s\n", safePath, safeErr)
			}
			for _, w := range valResp.Warnings {
				fmt.Printf("   ⚠️  Warning: %s\n", sanitizeTerminalOutput(w))
			}
			errorsCount++
			hasErrors = true
		}
	}

	if hasErrors {
		return fmt.Errorf("validation failed for %d dashboard(s)", errorsCount)
	}

	if warningsCount > 0 {
		fmt.Printf("\nAll dashboards are valid (%d warning(s)).\n", warningsCount)
	} else {
		fmt.Println("\nAll dashboards are valid!")
	}
	return nil
}

func doValidateRequest(ctx context.Context, client appsRequester, reqBody []byte, displayPath string, sleepFn func(context.Context, time.Duration) error) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		resp, err := client.DoRequest(ctx, http.MethodPost, "/api/validate", reqBody)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusTooManyRequests || attempt >= maxValidateRateLimitRetries {
			return resp, nil
		}

		wait := parseRetryAfter(resp.Header.Get("Retry-After"), attempt)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()

		if wait >= 2*time.Second {
			fmt.Fprintf(os.Stderr, "Rate limited, waiting %s before retrying %s...\n", wait.Round(time.Second), displayPath)
		}
		if err := sleepFn(ctx, wait); err != nil {
			return nil, err
		}
	}
}

func parseRetryAfter(header string, attempt int) time.Duration {
	const maxRetryAfterSecs = int(maxValidateRetryAfter / time.Second)
	header = strings.TrimSpace(header)
	if header != "" {
		if secs, err := strconv.Atoi(header); err == nil && secs > 0 {
			if secs >= maxRetryAfterSecs {
				return maxValidateRetryAfter
			}
			return time.Duration(secs) * time.Second
		}
		if retryTime, err := http.ParseTime(header); err == nil {
			wait := time.Until(retryTime)
			if wait > 0 {
				if wait > maxValidateRetryAfter {
					return maxValidateRetryAfter
				}
				return wait
			}
		}
	}
	// Missing, invalid, zero, or past Retry-After falls back to bounded exponential backoff
	// rather than retrying immediately in a tight loop.
	if attempt < 0 {
		attempt = 0
	}
	if attempt >= 6 {
		return maxValidateRetryAfter
	}
	wait := time.Second << attempt
	if wait > maxValidateRetryAfter {
		return maxValidateRetryAfter
	}
	return wait
}

// sanitizeTerminalOutput strips ANSI/OSC escape sequences and C0/C1 control
// characters (preserving \n and \t) so untrusted server messages or filenames
// cannot spoof terminal output.
func sanitizeTerminalOutput(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\n' || r == '\t' || (r >= 0x20 && r != 0x7f && !(r >= 0x80 && r <= 0x9f)) {
			b.WriteRune(r)
		} else {
			b.WriteByte('?')
		}
	}
	return b.String()
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
