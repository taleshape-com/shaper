// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"context"
	"fmt"
)

func RunDevCommand(ctx context.Context, configPath, urlOverride, credentialsFile string, noOpen bool) error {
	fmt.Printf("Starting Shaper Dev File Watcher...\n\n")

	cfg, err := loadOrPromptConfig(configPath, urlOverride)
	if err != nil {
		return err
	}

	watchDir, err := resolvePathRelativeToConfig(cfg.Directory, configPath)
	if err != nil {
		return fmt.Errorf("failed to resolve watch directory: %w", err)
	}
	if err := ensureDirExists(watchDir); err != nil {
		return err
	}

	store, err := CredentialStoreForPath(credentialsFile)
	if err != nil {
		return err
	}

	fmt.Println("Connecting to Shaper at: " + cfg.URL)

	systemCfg, err := fetchSystemConfig(ctx, cfg.URL, store)
	if err != nil {
		return err
	}
	if systemCfg.NoCustomSQL() {
		return fmt.Errorf("dev mode preview is disabled on this server because custom SQL is disabled")
	}

	client, err := newCLIClient(ctx, cfg.URL, store, systemCfg.LoginRequired)
	if err != nil {
		return fmt.Errorf("failed to initialize API client: %w", err)
	}

	watcher, err := Watch(WatchConfig{
		WatchDirPath: watchDir,
		Client:       client,
		BaseURL:      cfg.URL,
		NoOpen:       noOpen,
	})
	if err != nil {
		return fmt.Errorf("failed to start watcher: %w", err)
	}

	fmt.Println("\nPress Ctrl+C to stop")

	<-ctx.Done()
	watcher.Stop()
	fmt.Println("Stopped dev watcher")
	return nil
}
