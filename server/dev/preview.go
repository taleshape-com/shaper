// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func RunPreviewCommand(ctx context.Context, configPath, urlOverride, credentialsFile string, noOpen bool, dashboardPath string) error {
	if !strings.HasSuffix(dashboardPath, DASHBOARD_SUFFIX) {
		return fmt.Errorf("file %s is not a dashboard (must end with %s)", dashboardPath, DASHBOARD_SUFFIX)
	}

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
		return fmt.Errorf("dashboard preview is disabled on this server because custom SQL is disabled")
	}

	client, err := newCLIClient(ctx, cfg.URL, store, systemCfg.LoginRequired)
	if err != nil {
		return fmt.Errorf("failed to initialize API client: %w", err)
	}

	content, err := os.ReadFile(dashboardPath)
	if err != nil {
		return fmt.Errorf("failed to read dashboard file: %w", err)
	}

	name := strings.TrimSuffix(filepath.Base(dashboardPath), DASHBOARD_SUFFIX)

	dashboardID, err := client.CreateDashboard(ctx, name, string(content), "/")
	if err != nil {
		return fmt.Errorf("failed to create preview dashboard: %w", err)
	}

	url := fmt.Sprintf("%s/dashboards/%s?preview=true", strings.TrimSuffix(cfg.URL, "/"), dashboardID)
	fmt.Printf("Preview created: %s\n", url)

	if !noOpen {
		fmt.Printf("Opening %s in browser...\n", url)
		if err := OpenURL(url); err != nil {
			fmt.Printf("WARNING: Failed to open browser: %v\n", err)
		}
	}

	return nil
}
