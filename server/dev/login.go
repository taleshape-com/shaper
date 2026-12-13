// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

func RunLoginCommand(ctx context.Context, configPath, urlOverride, credentialsFile string, noOpen bool) error {
	cfg, err := loadOrPromptConfig(configPath, urlOverride)
	if err != nil {
		return err
	}

	store, err := CredentialStoreForPath(credentialsFile)
	if err != nil {
		return err
	}

	fmt.Println("Connecting to Shaper at: " + cfg.URL)

	systemCfg, sysErr := fetchSystemConfig(ctx, cfg.URL, store)
	if sysErr != nil && !isAuthOrProxyBlockError(sysErr) {
		return sysErr
	}

	loginRequired := true
	if sysErr == nil {
		loginRequired = systemCfg.LoginRequired
	}

	authManager := NewAuthManager(ctx, cfg.URL, store, loginRequired)
	authManager.SetNoOpen(noOpen)

	if !loginRequired {
		fmt.Println("Already logged in.")
		cleanupLegacyAuthFile(configPath)
		return nil
	}

	if err := authManager.Login(); err != nil {
		return err
	}
	cleanupLegacyAuthFile(configPath)
	return nil
}

func RunLogoutCommand(configPath, urlOverride, credentialsFile string) error {
	store, err := CredentialStoreForPath(credentialsFile)
	if err != nil {
		return err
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
	} else {
		fmt.Printf("Logged out of %s (removed from %s)\n", normalized, store.Path())
	}
	cleanupLegacyAuthFile(configPath)
	return nil
}
