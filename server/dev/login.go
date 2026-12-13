// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

func RunLoginCommand(ctx context.Context, configPath, urlOverride, authFile string, noOpen bool) error {
	cfg, err := loadOrPromptConfig(configPath, urlOverride)
	if err != nil {
		return err
	}

	explicitAuthFile, legacyAuthFile, err := resolveCLIAuthPaths(authFile, configPath)
	if err != nil {
		return err
	}

	fmt.Println("Connecting to Shaper at: " + cfg.URL)

	systemCfg, sysErr := fetchSystemConfig(ctx, cfg.URL, explicitAuthFile, legacyAuthFile)
	if sysErr != nil && !isAuthOrProxyBlockError(sysErr) {
		return sysErr
	}

	loginRequired := true
	if sysErr == nil {
		loginRequired = systemCfg.LoginRequired
	}

	authManager := NewAuthManager(ctx, cfg.URL, explicitAuthFile, loginRequired)
	if legacyAuthFile != "" {
		authManager.SetLegacyAuthFile(legacyAuthFile)
	}
	authManager.SetNoOpen(noOpen)

	if !loginRequired {
		fmt.Println("Already logged in.")
		return nil
	}

	return authManager.Login()
}

func RunLogoutCommand(configPath, urlOverride, authFile string) error {
	if strings.TrimSpace(authFile) != "" {
		explicitAuthFile, err := resolvePathRelativeToConfig(authFile, configPath)
		if err != nil {
			return fmt.Errorf("failed to resolve auth file path: %w", err)
		}
		if err := os.Remove(explicitAuthFile); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				fmt.Printf("No auth file found at %s\n", explicitAuthFile)
				return nil
			}
			return fmt.Errorf("failed to remove auth file %s: %w", explicitAuthFile, err)
		}
		fmt.Printf("Removed credentials from %s\n", explicitAuthFile)
		return nil
	}

	var serverURL string
	if strings.TrimSpace(urlOverride) != "" {
		cfg, err := normalizeConfig(Config{URL: urlOverride})
		if err != nil {
			return err
		}
		serverURL = cfg.URL
	} else {
		cfg, err := LoadConfig(configPath, urlOverride)
		if err != nil {
			if errors.Is(err, ErrConfigNotFound) {
				return fmt.Errorf("no config file found; specify the server with --url or create a shaper.json config file")
			}
			return err
		}
		serverURL = cfg.URL
	}

	store, err := DefaultCredentialStore()
	if err != nil {
		return err
	}
	removed, err := store.DeleteToken(serverURL)
	if err != nil {
		return err
	}
	normalized, _ := normalizeServerURL(serverURL)
	if normalized == "" {
		normalized = serverURL
	}
	if !removed {
		fmt.Printf("No stored credentials found for %s\n", normalized)
		return nil
	}
	fmt.Printf("Logged out of %s (removed from %s)\n", normalized, store.Path())

	if legacyPath, err := resolvePathRelativeToConfig(defaultAuthFile, configPath); err == nil {
		if _, err := os.Stat(legacyPath); err == nil {
			fmt.Fprintf(os.Stderr, "Note: legacy auth file %s still exists; remove it to fully log out\n", legacyPath)
		}
	}
	return nil
}
