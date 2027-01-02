// SPDX-License-Identifier: MPL-2.0

package main

import (
	"context"
	"path/filepath"
	"shaper/server/core"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/peterbourgon/ff/v4"
)

func TestPreprocessArgsSubcommandFlagsBeforeSubcommand(t *testing.T) {
	ctx := context.Background()

	var schemaURL string
	var schemaConfig string

	schemaFlags := ff.NewFlagSet("schema")
	sConfig := schemaFlags.StringLong("config", "./shaper.json", "Path to config file")
	sURL := schemaFlags.StringLong("url", "", "Server URL")

	schemaCmd := &ff.Command{
		Name:  "schema",
		Flags: schemaFlags,
		Exec: func(ctx context.Context, args []string) error {
			schemaURL = *sURL
			schemaConfig = *sConfig
			return nil
		},
	}

	var previewURL string
	var previewFile string

	previewFlags := ff.NewFlagSet("preview")
	pConfig := previewFlags.StringLong("config", "./shaper.json", "Path to config file")
	pURL := previewFlags.StringLong("url", "", "Server URL")

	previewCmd := &ff.Command{
		Name:  "preview",
		Flags: previewFlags,
		Exec: func(ctx context.Context, args []string) error {
			previewURL = *pURL
			_ = *pConfig
			if len(args) == 1 {
				previewFile = args[0]
			}
			return nil
		},
	}

	rootFlags := ff.NewFlagSet("shaper")
	rLogLevel := rootFlags.StringLong("log-level", "info", "log level")

	rootCmd := &ff.Command{
		Name:        "shaper",
		Flags:       rootFlags,
		Subcommands: []*ff.Command{schemaCmd, previewCmd},
	}

	t.Run("shaper --url https://example.com schema", func(t *testing.T) {
		_ = rootCmd.Reset()
		schemaURL = ""

		inputArgs := []string{"--url", "https://example.com", "schema"}
		processedArgs := preprocessArgs(rootCmd, inputArgs)

		err := rootCmd.ParseAndRun(ctx, processedArgs)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if schemaURL != "https://example.com" {
			t.Errorf("expected schemaURL 'https://example.com', got '%s'", schemaURL)
		}
	})

	t.Run("shaper --config ./myconfig.json --url https://example.com schema", func(t *testing.T) {
		_ = rootCmd.Reset()
		schemaURL = ""
		schemaConfig = ""

		inputArgs := []string{"--config", "./myconfig.json", "--url", "https://example.com", "schema"}
		processedArgs := preprocessArgs(rootCmd, inputArgs)

		err := rootCmd.ParseAndRun(ctx, processedArgs)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if schemaURL != "https://example.com" {
			t.Errorf("expected schemaURL 'https://example.com', got '%s'", schemaURL)
		}
		if schemaConfig != "./myconfig.json" {
			t.Errorf("expected schemaConfig './myconfig.json', got '%s'", schemaConfig)
		}
	})

	t.Run("shaper --log-level debug --url https://example.com preview mydashboard.dashboard.sql", func(t *testing.T) {
		_ = rootCmd.Reset()
		previewURL = ""
		previewFile = ""

		inputArgs := []string{"--log-level", "debug", "--url", "https://example.com", "preview", "mydashboard.dashboard.sql"}
		processedArgs := preprocessArgs(rootCmd, inputArgs)

		err := rootCmd.ParseAndRun(ctx, processedArgs)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if *rLogLevel != "debug" {
			t.Errorf("expected rLogLevel 'debug', got '%s'", *rLogLevel)
		}
		if previewURL != "https://example.com" {
			t.Errorf("expected previewURL 'https://example.com', got '%s'", previewURL)
		}
		if previewFile != "mydashboard.dashboard.sql" {
			t.Errorf("expected previewFile 'mydashboard.dashboard.sql', got '%s'", previewFile)
		}
	})
}

func TestCORSDomainsFlag(t *testing.T) {
	ctx := context.Background()
	rootCmd := buildRootCommand(ctx)

	flag, ok := rootCmd.Flags.GetFlag("cors-domains")
	if !ok {
		t.Fatal("expected --cors-domains flag to be registered on root command")
	}

	err := rootCmd.Flags.Parse([]string{"--cors-domains", "example.com,https://app.test.com"})
	if err != nil {
		t.Fatalf("unexpected error parsing --cors-domains flag: %v", err)
	}

	if flag.GetDefault() != "" {
		t.Errorf("expected default empty string, got %q", flag.GetDefault())
	}
}

func TestHealthcheckSubcommand(t *testing.T) {
	ctx := context.Background()
	rootCmd := buildRootCommand(ctx)

	var healthcheckCmd *ff.Command
	for _, sc := range rootCmd.Subcommands {
		if sc.Name == "healthcheck" {
			healthcheckCmd = sc
			break
		}
	}
	if healthcheckCmd == nil {
		t.Fatal("expected healthcheck subcommand to be registered")
	}

	for _, flagName := range []string{"url", "addr", "tls-domain", "timeout", "quiet"} {
		if _, ok := healthcheckCmd.Flags.GetFlag(flagName); !ok {
			t.Errorf("expected --%s flag on healthcheck subcommand", flagName)
		}
	}

	t.Run("preprocessArgs with healthcheck", func(t *testing.T) {
		inputArgs := []string{"--url", "http://localhost:5454", "healthcheck"}
		processedArgs := preprocessArgs(rootCmd, inputArgs)
		if len(processedArgs) < 2 || processedArgs[0] != "healthcheck" {
			t.Errorf("expected healthcheck subcommand first after preprocessing, got: %v", processedArgs)
		}
	})
}

func TestTLSFlagsDeprecated(t *testing.T) {
	ctx := context.Background()
	rootCmd := buildRootCommand(ctx)

	for _, flagName := range []string{"tls-domain", "tls-email", "tls-cache", "https-port"} {
		flag, ok := rootCmd.Flags.GetFlag(flagName)
		if !ok {
			t.Fatalf("expected --%s flag to be registered on root command", flagName)
		}
		if !strings.HasPrefix(flag.GetUsage(), "DEPRECATED:") {
			t.Errorf("expected --%s usage to start with 'DEPRECATED:', got %q", flagName, flag.GetUsage())
		}
	}
}

func TestAllowedSQLFunctionsFlagDeprecated(t *testing.T) {
	ctx := context.Background()
	rootCmd := buildRootCommand(ctx)

	flag, ok := rootCmd.Flags.GetFlag("allowed-sql-functions")
	if !ok {
		t.Fatal("expected --allowed-sql-functions flag to be registered on root command")
	}
	if !strings.HasPrefix(flag.GetUsage(), "DEPRECATED:") {
		t.Errorf("expected --allowed-sql-functions usage to start with 'DEPRECATED:', got %q", flag.GetUsage())
	}
	if flag.GetDefault() != "" {
		t.Errorf("expected default empty string, got %q", flag.GetDefault())
	}
	if err := rootCmd.Flags.Parse([]string{"--allowed-sql-functions", "query,postgres_query"}); err != nil {
		t.Fatalf("unexpected error parsing --allowed-sql-functions flag: %v", err)
	}
}

func TestAdminEmailFlagsValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("flags are registered with empty defaults", func(t *testing.T) {
		rootCmd := buildRootCommand(ctx)
		for _, flagName := range []string{"admin-email", "admin-password"} {
			flag, ok := rootCmd.Flags.GetFlag(flagName)
			if !ok {
				t.Fatalf("expected --%s flag to be registered on root command", flagName)
			}
			if flag.GetDefault() != "" {
				t.Errorf("expected default empty string for --%s, got %q", flagName, flag.GetDefault())
			}
		}
	})

	t.Run("fails when only admin-email is set", func(t *testing.T) {
		rootCmd := buildRootCommand(ctx)
		err := rootCmd.ParseAndRun(ctx, []string{"--admin-email", "admin@example.com"})
		if err == nil {
			t.Fatal("expected error when only --admin-email is set, got nil")
		}
	})

	t.Run("fails when only admin-password is set", func(t *testing.T) {
		rootCmd := buildRootCommand(ctx)
		err := rootCmd.ParseAndRun(ctx, []string{"--admin-password", "secret123"})
		if err == nil {
			t.Fatal("expected error when only --admin-password is set, got nil")
		}
	})

	t.Run("fails when only SHAPER_ADMIN_EMAIL env var is set", func(t *testing.T) {
		t.Setenv("SHAPER_ADMIN_EMAIL", "admin@example.com")
		rootCmd := buildRootCommand(ctx)
		err := rootCmd.ParseAndRun(ctx, []string{}, ff.WithEnvVarPrefix("SHAPER"))
		if err == nil {
			t.Fatal("expected error when only SHAPER_ADMIN_EMAIL is set, got nil")
		}
	})

	t.Run("fails when only SHAPER_ADMIN_PASSWORD env var is set", func(t *testing.T) {
		t.Setenv("SHAPER_ADMIN_PASSWORD", "secret123")
		rootCmd := buildRootCommand(ctx)
		err := rootCmd.ParseAndRun(ctx, []string{}, ff.WithEnvVarPrefix("SHAPER"))
		if err == nil {
			t.Fatal("expected error when only SHAPER_ADMIN_PASSWORD is set, got nil")
		}
	})

	t.Run("fails when admin-email is not a valid email address", func(t *testing.T) {
		for _, invalid := range []string{"admin", "not-an-email@", "@example.com", "Admin <admin@example.com>"} {
			rootCmd := buildRootCommand(ctx)
			err := rootCmd.ParseAndRun(ctx, []string{
				"--admin-email", invalid,
				"--admin-password", "secret123",
			})
			if err == nil {
				t.Fatalf("expected error for invalid --admin-email %q, got nil", invalid)
			}
		}
	})

	t.Run("fails when SHAPER_ADMIN_EMAIL is not a valid email address", func(t *testing.T) {
		t.Setenv("SHAPER_ADMIN_EMAIL", "not-an-email")
		t.Setenv("SHAPER_ADMIN_PASSWORD", "secret123")
		rootCmd := buildRootCommand(ctx)
		err := rootCmd.ParseAndRun(ctx, []string{}, ff.WithEnvVarPrefix("SHAPER"))
		if err == nil {
			t.Fatal("expected error when SHAPER_ADMIN_EMAIL is invalid, got nil")
		}
	})

	t.Run("fails when admin-email and sso-login-url are both set", func(t *testing.T) {
		rootCmd := buildRootCommand(ctx)
		err := rootCmd.ParseAndRun(ctx, []string{
			"--admin-email", "admin@example.com",
			"--admin-password", "secret123",
			"--sso-login-url", "https://sso.example.com/login",
		})
		if err == nil {
			t.Fatal("expected error when --admin-email and --sso-login-url are set at the same time, got nil")
		}
	})

	t.Run("fails when SHAPER_ADMIN_EMAIL and SHAPER_SSO_LOGIN_URL env vars are both set", func(t *testing.T) {
		t.Setenv("SHAPER_ADMIN_EMAIL", "admin@example.com")
		t.Setenv("SHAPER_ADMIN_PASSWORD", "secret123")
		t.Setenv("SHAPER_SSO_LOGIN_URL", "https://sso.example.com/login")
		rootCmd := buildRootCommand(ctx)
		err := rootCmd.ParseAndRun(ctx, []string{}, ff.WithEnvVarPrefix("SHAPER"))
		if err == nil {
			t.Fatal("expected error when SHAPER_ADMIN_EMAIL and SHAPER_SSO_LOGIN_URL are set at the same time, got nil")
		}
	})
}

func TestAPITokenFlagValidation(t *testing.T) {
	ctx := context.Background()
	validToken := "valid-static-api-token-123456"

	t.Run("flag is registered with empty default", func(t *testing.T) {
		rootCmd := buildRootCommand(ctx)
		flag, ok := rootCmd.Flags.GetFlag("api-token")
		if !ok {
			t.Fatal("expected --api-token flag to be registered on root command")
		}
		if flag.GetDefault() != "" {
			t.Errorf("expected default empty string for --api-token, got %q", flag.GetDefault())
		}
	})

	t.Run("fails when api-token is set without sso or admin credentials", func(t *testing.T) {
		rootCmd := buildRootCommand(ctx)
		err := rootCmd.ParseAndRun(ctx, []string{"--api-token", validToken})
		if err == nil {
			t.Fatal("expected error when --api-token is set without SSO or admin credentials, got nil")
		}
	})

	t.Run("fails when SHAPER_API_TOKEN env var is set without sso or admin credentials", func(t *testing.T) {
		t.Setenv("SHAPER_API_TOKEN", validToken)
		rootCmd := buildRootCommand(ctx)
		err := rootCmd.ParseAndRun(ctx, []string{}, ff.WithEnvVarPrefix("SHAPER"))
		if err == nil {
			t.Fatal("expected error when SHAPER_API_TOKEN is set without SSO or admin credentials, got nil")
		}
	})

	t.Run("fails when api-token is shorter than minimum length", func(t *testing.T) {
		rootCmd := buildRootCommand(ctx)
		err := rootCmd.ParseAndRun(ctx, []string{
			"--api-token", "too-short",
			"--sso-login-url", "https://sso.example.com/login",
		})
		if err == nil {
			t.Fatal("expected error when --api-token is too short, got nil")
		}
	})

	t.Run("fails when api-token has leading or trailing whitespace", func(t *testing.T) {
		for _, bad := range []string{" " + validToken, validToken + " ", "                "} {
			rootCmd := buildRootCommand(ctx)
			err := rootCmd.ParseAndRun(ctx, []string{
				"--api-token", bad,
				"--sso-login-url", "https://sso.example.com/login",
			})
			if err == nil {
				t.Fatalf("expected error for --api-token %q, got nil", bad)
			}
		}
	})
}

func TestPostgresAndNoNATSFlagsValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("flags are registered with expected defaults", func(t *testing.T) {
		rootCmd := buildRootCommand(ctx)
		pgFlag, ok := rootCmd.Flags.GetFlag("postgres")
		if !ok || pgFlag.GetDefault() != "" {
			t.Fatalf("expected --postgres flag with empty default")
		}
		schemaFlag, ok := rootCmd.Flags.GetFlag("postgres-schema")
		if !ok || schemaFlag.GetDefault() != "shaper" {
			t.Fatalf("expected --postgres-schema flag with default 'shaper', got %q", schemaFlag.GetDefault())
		}
		if _, ok := rootCmd.Flags.GetFlag("no-nats"); !ok {
			t.Fatalf("expected --no-nats flag to be registered")
		}
		retFlag, ok := rootCmd.Flags.GetFlag("audit-log-retention")
		if !ok || retFlag.GetDefault() != "720h0m0s" {
			t.Fatalf("expected --audit-log-retention flag with default 720h0m0s, got %q", retFlag.GetDefault())
		}
	})

	t.Run("isSQLiteFileMigratedFromNATS detects migrated vs unmigrated SQLite files", func(t *testing.T) {
		dir := t.TempDir()
		unmigPath := filepath.Join(dir, "unmig.sqlite")
		sdb, err := sqlx.Open("sqlite", core.SQLiteDSN(unmigPath))
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		if err := core.InitStateDB(sdb); err != nil {
			t.Fatalf("init sqlite: %v", err)
		}
		_ = sdb.Close()
		if isSQLiteFileMigratedFromNATS(ctx, unmigPath) {
			t.Fatalf("expected unmigrated SQLite file to return false")
		}

		migPath := filepath.Join(dir, "mig.sqlite")
		sdb2, err := sqlx.Open("sqlite", core.SQLiteDSN(migPath))
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		if err := core.InitStateDB(sdb2); err != nil {
			t.Fatalf("init sqlite: %v", err)
		}
		if err := core.MarkDBMigratedFromNATS(ctx, sdb2, core.StateBackendSQLite, "node-1"); err != nil {
			t.Fatalf("mark migrated: %v", err)
		}
		_ = sdb2.Close()
		if !isSQLiteFileMigratedFromNATS(ctx, migPath) {
			t.Fatalf("expected migrated SQLite file to return true")
		}
	})

	t.Run("snapshot flags error with --postgres", func(t *testing.T) {
		rootCmd := buildRootCommand(ctx)
		err := rootCmd.ParseAndRun(ctx, []string{"--postgres", "postgres://localhost/db", "--snapshot-s3-bucket", "my-bucket"})
		if err == nil || !strings.Contains(err.Error(), "snapshot") {
			t.Fatalf("expected snapshot error with --postgres, got %v", err)
		}
	})

	t.Run("nats-port errors with --no-nats and --postgres", func(t *testing.T) {
		for _, args := range [][]string{
			{"--no-nats", "--nats-port", "4222", "--nats-token", "tok"},
			{"--postgres", "postgres://localhost/db", "--nats-port", "4222", "--nats-token", "tok"},
		} {
			rootCmd := buildRootCommand(ctx)
			err := rootCmd.ParseAndRun(ctx, args)
			if err == nil || !strings.Contains(err.Error(), "nats-port") {
				t.Fatalf("expected nats-port error for %v, got %v", args, err)
			}
		}
	})

	t.Run("local DuckDB file errors with --postgres", func(t *testing.T) {
		rootCmd := buildRootCommand(ctx)
		err := rootCmd.ParseAndRun(ctx, []string{"--postgres", "postgres://localhost/db", "--duckdb", "/tmp/local.duckdb"})
		if err == nil || !strings.Contains(err.Error(), "local DuckDB files are not supported") {
			t.Fatalf("expected local DuckDB error with --postgres, got %v", err)
		}
	})

	t.Run("invalid postgres-schema errors", func(t *testing.T) {
		for _, bad := range []string{"bad-schema", "1bad", "MySchema", "pg_catalog", "pg_temp", "information_schema", "shaper; DROP TABLE x"} {
			rootCmd := buildRootCommand(ctx)
			err := rootCmd.ParseAndRun(ctx, []string{"--postgres", "postgres://localhost/db", "--postgres-schema", bad})
			if err == nil || !strings.Contains(err.Error(), "postgres-schema") {
				t.Fatalf("expected postgres-schema error for %q, got %v", bad, err)
			}
		}
	})
}
