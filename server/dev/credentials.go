// SPDX-License-Identifier: MPL-2.0

package dev

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const credentialsFileVersion = 1

type storedCredential struct {
	Token     string `json:"token"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

type credentialsFile struct {
	Version int                         `json:"version"`
	Servers map[string]storedCredential `json:"servers"`
}

// CredentialStore manages URL-keyed CLI authentication tokens stored in a
// user-private JSON file (0600) outside project workspaces.
type CredentialStore struct {
	path string
}

// DefaultCredentialsFilePath returns the default per-user credentials file path
// (e.g. ~/.config/shaper/credentials.json on Linux, ~/Library/Application Support/shaper/credentials.json on macOS).
func DefaultCredentialsFilePath() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("failed to locate user config directory: %w", err)
	}
	return filepath.Join(configDir, "shaper", "credentials.json"), nil
}

// DefaultCredentialStore returns a CredentialStore backed by the default per-user file.
func DefaultCredentialStore() (*CredentialStore, error) {
	p, err := DefaultCredentialsFilePath()
	if err != nil {
		return nil, err
	}
	return NewCredentialStore(p), nil
}

// CredentialStoreForPath returns a CredentialStore backed by credentialsFile when
// non-empty (expanding ~ and resolving relative paths), or the default per-user store.
func CredentialStoreForPath(credentialsFile string) (*CredentialStore, error) {
	if strings.TrimSpace(credentialsFile) != "" {
		resolved, err := resolveAbsolutePath(credentialsFile)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve credentials file path: %w", err)
		}
		return NewCredentialStore(resolved), nil
	}
	return DefaultCredentialStore()
}

// NewCredentialStore returns a CredentialStore backed by the given file path.
func NewCredentialStore(path string) *CredentialStore {
	return &CredentialStore{path: path}
}

// Path returns the backing file path of the credential store.
func (s *CredentialStore) Path() string {
	return s.path
}

// normalizeServerURL canonicalizes a Shaper server URL for credential lookup:
// lowercase scheme & host, strip default ports (:80 for http, :443 for https),
// trim trailing slashes, and preserve any base-path segments.
func normalizeServerURL(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", fmt.Errorf("server URL cannot be empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid server URL %q: %w", rawURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported server URL scheme %q", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("server URL %q is missing host", rawURL)
	}
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	var hostPort string
	if port != "" {
		hostPort = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		// Bracket bare IPv6 literal
		hostPort = "[" + host + "]"
	} else {
		hostPort = host
	}
	cleanPath := strings.TrimRight(u.Path, "/")
	return fmt.Sprintf("%s://%s%s", scheme, hostPort, cleanPath), nil
}

func (s *CredentialStore) load() (credentialsFile, error) {
	cf := credentialsFile{
		Version: credentialsFileVersion,
		Servers: make(map[string]storedCredential),
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cf, nil
		}
		return cf, fmt.Errorf("failed to read credentials file %s: %w", s.path, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return cf, nil
	}
	if err := json.Unmarshal(data, &cf); err != nil {
		return cf, fmt.Errorf("failed to parse credentials file %s: %w", s.path, err)
	}
	if cf.Version == 0 {
		cf.Version = credentialsFileVersion
	}
	if cf.Servers == nil {
		cf.Servers = make(map[string]storedCredential)
	}
	return cf, nil
}

func (s *CredentialStore) save(cf credentialsFile) error {
	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("failed to create credentials directory: %w", err)
		}
	}

	cf.Version = credentialsFileVersion
	if cf.Servers == nil {
		cf.Servers = make(map[string]storedCredential)
	}
	data, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to encode credentials: %w", err)
	}
	data = append(data, '\n')

	tmpFile, err := os.CreateTemp(dir, ".credentials-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temporary credentials file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := func() {
		_ = os.Remove(tmpPath)
	}

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		cleanupTmp()
		return fmt.Errorf("failed to set permissions on credentials file: %w", err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		cleanupTmp()
		return fmt.Errorf("failed to write credentials file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		cleanupTmp()
		return fmt.Errorf("failed to sync credentials file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		cleanupTmp()
		return fmt.Errorf("failed to close credentials file: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		cleanupTmp()
		return fmt.Errorf("failed to replace credentials file: %w", err)
	}
	return nil
}

// GetToken returns the stored token for serverURL, or "" if none is stored.
func (s *CredentialStore) GetToken(serverURL string) (string, error) {
	key, err := normalizeServerURL(serverURL)
	if err != nil {
		return "", err
	}
	cf, err := s.load()
	if err != nil {
		return "", err
	}
	entry, ok := cf.Servers[key]
	if !ok {
		return "", nil
	}
	return strings.TrimSpace(entry.Token), nil
}

// SetToken stores or updates the token for serverURL while preserving all other
// server entries in the store.
func (s *CredentialStore) SetToken(serverURL, token string) error {
	key, err := normalizeServerURL(serverURL)
	if err != nil {
		return err
	}
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return fmt.Errorf("token cannot be empty")
	}
	cf, err := s.load()
	if err != nil {
		return err
	}
	cf.Servers[key] = storedCredential{
		Token:     trimmed,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	return s.save(cf)
}

// DeleteToken removes the stored token for serverURL. Returns removed=true if
// an entry existed and was deleted.
func (s *CredentialStore) DeleteToken(serverURL string) (bool, error) {
	key, err := normalizeServerURL(serverURL)
	if err != nil {
		return false, err
	}
	cf, err := s.load()
	if err != nil {
		return false, err
	}
	if _, ok := cf.Servers[key]; !ok {
		return false, nil
	}
	delete(cf.Servers, key)
	if err := s.save(cf); err != nil {
		return false, err
	}
	return true, nil
}
