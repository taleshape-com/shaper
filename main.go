// SPDX-License-Identifier: MPL-2.0

package main

import (
	_ "modernc.org/sqlite"

	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/mail"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"shaper/server/comms"
	"shaper/server/core"
	"shaper/server/dev"
	"shaper/server/ingest"
	"shaper/server/metrics"
	"shaper/server/snapshots"
	"shaper/server/util"
	"shaper/server/util/signals"
	"shaper/server/web"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jmoiron/sqlx"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nrednav/cuid2"
	"github.com/peterbourgon/ff/v4"
	"github.com/peterbourgon/ff/v4/ffhelp"
)

const APP_NAME = "shaper"

// Embedding frontend files.
// Has to happen in main package because you cannot embed files from a parent directory.
// That's also the main reason why main.go is in the root of the project.
//
//go:embed dist
var frontendFS embed.FS

// Version is set during build time via ldflags
var Version = "dev"

const USAGE = `Version: {{.Version}}

  Shaper is a minimal data platform built on top of DuckDB and NATS to create analytics dashboards and embed them into your software.

  All configuration options can be set via command line flags, environment variables or config file.
  All options are optional.

  Environment variables must be prefixed with SHAPER_ and use uppercase letters and underscores.
  For example, --nats-token turns into SHAPER_NATS_TOKEN.

  For S3 snapshots, Shaper supports AWS credential chain and auto-discovery. You can use AWS_ACCESS_KEY_ID,
  AWS_SECRET_ACCESS_KEY, and AWS_REGION environment variables, or use IAM roles, AWS credentials file,
  or other standard AWS credential methods. Command line flags can override environment variables.
  If no endpoint is specified, Shaper will automatically use AWS S3.

  The config file format is plain text, with one flag per line. The flag name and value are separated by whitespace.

  For more see: https://taleshape.com/shaper/docs

`

type Config struct {
	DeprecatedSchema            string
	LogLevel                    string
	SessionExp                  time.Duration
	InviteExp                   time.Duration
	Address                     string
	DataDir                     string
	ExecutableModTime           time.Time
	BasePath                    string
	CustomCSS                   string
	CustomCSSFile               string
	Favicon                     string
	JWTExp                      time.Duration
	NoPublicSharing             bool
	NoPasswordProtectedSharing  bool
	NoTasks                     bool
	NoEdit                      bool
	NoCustomSQL                 bool
	NoAPIKeys                   bool
	NoIngest                    bool
	NodeIDFile                  string
	TLSDomain                   string
	TLSEmail                    string
	TLSCache                    string
	HTTPSHost                   string
	PdfDateFormat               string
	CORSDomains                 string
	NatsServers                 string
	NatsHost                    string
	NatsPort                    int
	NatsToken                   string
	NatsJSDir                   string
	NatsJSKey                   string
	NatsMaxStore                int64 // in bytes
	StateStreamName             string
	IngestStreamName            string
	ConfigKVBucketName          string
	TmpDashboardsKVBucketName   string
	TmpDashboardsTTL            time.Duration
	DownloadsKVBucketName       string
	DownloadsTTL                time.Duration
	IngestStreamMaxAge          time.Duration
	StateStreamMaxAge           time.Duration
	IngestConsumerNameFile      string
	IngestSubjectPrefix         string
	StateSubjectPrefix          string
	TasksStreamName             string
	TasksSubjectPrefix          string
	TaskQueueConsumerName       string
	TaskResultsStreamName       string
	TaskResultsSubjectPrefix    string
	TaskResultsStreamMaxAge     time.Duration
	TaskBroadcastSubject        string
	SQLiteDB                    string
	Postgres                    string
	PostgresSchema              string
	NoPostgresListen            bool
	NoNATS                      bool
	AuditLogRetention           time.Duration
	AuditLogRetentionSet        bool
	DuckDB                      string
	DuckDBExtDir                string
	DuckDBSecretDir             string
	AllowedDuckDBExtensions     string
	NoDuckDBCommunityExtensions bool
	BlockedDuckDBFunctions      string
	QueryTimeout                time.Duration
	QueryMaxRows                int
	QueryMaxBytes               int64
	DownloadTimeout             time.Duration
	DownloadMaxRows             int
	DownloadMaxBytes            int64
	InitSQL                     string
	InitSQLFile                 string
	SnapshotTime                string
	SnapshotS3Bucket            string
	SnapshotS3Region            string
	SnapshotS3Endpoint          string
	SnapshotS3AccessKey         string
	SnapshotS3SecretKey         string
	SnapshotStream              string
	SnapshotConsumerName        string
	SnapshotSubjectPrefix       string
	NoSnapshots                 bool
	NoAutoRestore               bool
	NoChromeSandbox             bool
	ThumbnailTTL                time.Duration
	SSOLoginURL                 string
	JWTSecret                   string
	APIToken                    string
	AdminEmail                  string
	AdminPassword               string
	NoPgSessionVars             bool
	PgSessionVarsPrefix         string
	AllowedSQLFunctions         string
	Deploy                      string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rootCmd := buildRootCommand(ctx)
	args := preprocessArgs(rootCmd, os.Args[1:])

	err := rootCmd.ParseAndRun(ctx, args,
		ff.WithEnvVarPrefix("SHAPER"),
		ff.WithConfigFileFlag("config-file"),
		ff.WithConfigFileParser(ff.PlainParser),
	)
	if err != nil {
		// Check if this is a help-related error (help was shown, exit with code 0)
		if errors.Is(err, ff.ErrHelp) {
			os.Exit(0)
		}
		// Check if user interrupted (CTRL-C), exit with code 0
		if errors.Is(err, dev.ErrInterrupted) {
			os.Exit(130)
		}
		fmt.Println(err)
		os.Exit(1)
	}
}

func isBoolFlag(f ff.Flag) bool {
	if f == nil {
		return false
	}
	if bf, ok := f.(interface{ IsBoolFlag() bool }); ok {
		return bf.IsBoolFlag()
	}
	v := reflect.ValueOf(f)
	if v.Kind() == reflect.Pointer && !v.IsNil() {
		v = v.Elem()
	}
	if v.Kind() == reflect.Struct {
		field := v.FieldByName("isBoolFlag")
		if field.IsValid() && field.Kind() == reflect.Bool {
			return field.Bool()
		}
	}
	return false
}

func reorderArgs(flags ff.Flags, args []string) []string {
	var flagArgs []string
	var posArgs []string

	i := 0
	for i < len(args) {
		arg := args[i]

		if arg == "--" {
			posArgs = append(posArgs, args[i:]...)
			break
		}

		if strings.HasPrefix(arg, "-") && arg != "-" {
			if strings.Contains(arg, "=") {
				flagArgs = append(flagArgs, arg)
				i++
				continue
			}

			name := strings.TrimLeft(arg, "-")

			var isBool bool
			var known bool
			if flags != nil {
				if f, ok := flags.GetFlag(name); ok {
					known = true
					isBool = isBoolFlag(f)
				}
			}

			if isBool {
				flagArgs = append(flagArgs, arg)
				i++
			} else {
				flagArgs = append(flagArgs, arg)
				i++
				if i < len(args) {
					if known || !strings.HasPrefix(args[i], "-") {
						flagArgs = append(flagArgs, args[i])
						i++
					}
				}
			}
		} else {
			posArgs = append(posArgs, arg)
			i++
		}
	}

	return append(flagArgs, posArgs...)
}

func preprocessArgs(rootCmd *ff.Command, args []string) []string {
	subcmdIdx := -1
	var subCmd *ff.Command

	i := 0
	for i < len(args) {
		arg := args[i]

		if arg == "--" {
			break
		}

		if strings.HasPrefix(arg, "-") && arg != "-" {
			if strings.Contains(arg, "=") {
				i++
				continue
			}
			name := strings.TrimLeft(arg, "-")
			if f, ok := rootCmd.Flags.GetFlag(name); ok {
				if !isBoolFlag(f) {
					i += 2
					continue
				}
				i++
				continue
			}
			foundSubcmdFlag := false
			for _, sc := range rootCmd.Subcommands {
				if f, ok := sc.Flags.GetFlag(name); ok {
					foundSubcmdFlag = true
					if !isBoolFlag(f) {
						i += 2
					} else {
						i++
					}
					break
				}
			}
			if foundSubcmdFlag {
				continue
			}

			i++
			continue
		}

		for _, sc := range rootCmd.Subcommands {
			if strings.EqualFold(arg, sc.Name) {
				subcmdIdx = i
				subCmd = sc
				break
			}
		}

		if subcmdIdx != -1 {
			break
		}
		i++
	}

	if subcmdIdx != -1 {
		beforeSubcmd := args[:subcmdIdx]
		subcmdName := args[subcmdIdx]
		afterSubcmd := args[subcmdIdx+1:]

		var rootFlags []string
		var subcmdFlags []string

		j := 0
		for j < len(beforeSubcmd) {
			arg := beforeSubcmd[j]

			if arg == "--" {
				rootFlags = append(rootFlags, beforeSubcmd[j:]...)
				break
			}

			if strings.HasPrefix(arg, "-") && arg != "-" {
				var name string
				if strings.Contains(arg, "=") {
					name = strings.SplitN(strings.TrimLeft(arg, "-"), "=", 2)[0]
					if _, ok := rootCmd.Flags.GetFlag(name); ok {
						rootFlags = append(rootFlags, arg)
					} else {
						subcmdFlags = append(subcmdFlags, arg)
					}
					j++
					continue
				}

				name = strings.TrimLeft(arg, "-")
				if f, ok := rootCmd.Flags.GetFlag(name); ok {
					rootFlags = append(rootFlags, arg)
					j++
					if !isBoolFlag(f) && j < len(beforeSubcmd) {
						rootFlags = append(rootFlags, beforeSubcmd[j])
						j++
					}
				} else if f, ok := subCmd.Flags.GetFlag(name); ok {
					subcmdFlags = append(subcmdFlags, arg)
					j++
					if !isBoolFlag(f) && j < len(beforeSubcmd) {
						subcmdFlags = append(subcmdFlags, beforeSubcmd[j])
						j++
					}
				} else {
					subcmdFlags = append(subcmdFlags, arg)
					j++
				}
			} else {
				rootFlags = append(rootFlags, arg)
				j++
			}
		}

		combinedSubcmdArgs := make([]string, 0, len(subcmdFlags)+len(afterSubcmd))
		combinedSubcmdArgs = append(combinedSubcmdArgs, subcmdFlags...)
		combinedSubcmdArgs = append(combinedSubcmdArgs, afterSubcmd...)

		reorderedSubcmdArgs := reorderArgs(subCmd.Flags, combinedSubcmdArgs)

		res := make([]string, 0, len(rootFlags)+1+len(reorderedSubcmdArgs))
		res = append(res, rootFlags...)
		res = append(res, subcmdName)
		res = append(res, reorderedSubcmdArgs...)
		return res
	}

	return reorderArgs(rootCmd.Flags, args)
}

func buildRootCommand(ctx context.Context) *ff.Command {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		fmt.Printf("Error getting home directory: %v\n", err)
		os.Exit(1)
	}

	flags := ff.NewFlagSet(APP_NAME)
	rootCmd := &ff.Command{
		Name:      APP_NAME,
		Usage:     fmt.Sprintf("%s [FLAGS] | %s <subcommand> [FLAGS]", APP_NAME, APP_NAME),
		ShortHelp: "Shaper is a minimal data platform built on top of DuckDB and NATS to create analytics dashboards",
		Flags:     flags,
	}

	// Add all server configuration flags
	help := flags.Bool('h', "help", "show help")
	version := flags.Bool('v', "version", "show version")
	logLevel := flags.StringLong("log-level", "info", "log level: debug, info, warn, error")
	addr := flags.StringLong("addr", "localhost:5454", "HTTP server address. Not used if --tls-domain is set. In that case, server is automatically listening on the ports 80 and 443.")
	dataDir := flags.String('d', "dir", filepath.Join(homeDir, ".shaper"), "directory to store data, by default set to /data in docker container)")
	customCSS := flags.StringLong("css", "", "CSS string to inject into the frontend")
	customCSSFile := flags.StringLong("css-file", "", "Path to CSS file to inject into the frontend (can be reloaded at runtime by sending SIGHUP)")
	favicon := flags.StringLong("favicon", "", "path to override favicon. Must end .svg or .ico. When not set and basepath is set, the top-level /favicon.ico is used")
	initSQL := flags.StringLong("init-sql", "", "Execute SQL on startup. Supports environment variables in the format $VAR or ${VAR}")
	initSQLFile := flags.StringLong("init-sql-file", "", "Same as init-sql but read SQL from file. Docker by default tries to read /var/lib/shaper/init.sql (default: [--dir]/init.sql)")
	snapshotS3Bucket := flags.StringLong("snapshot-s3-bucket", "", "S3 bucket for snapshots (required for snapshots)")
	snapshotS3Endpoint := flags.StringLong("snapshot-s3-endpoint", "", "S3 endpoint URL (optional, defaults to AWS S3 if not provided)")
	snapshotS3AccessKey := flags.StringLong("snapshot-s3-access-key", "", "S3 access key (optional, can use AWS_ACCESS_KEY_ID environment variable)")
	snapshotS3SecretKey := flags.StringLong("snapshot-s3-secret-key", "", "S3 secret key (optional, can use AWS_SECRET_ACCESS_KEY environment variable)")
	snapshotTime := flags.StringLong("snapshot-time", "01:00", "time to run daily snapshots, format: HH:MM")
	snapshotS3Region := flags.StringLong("snapshot-s3-region", "", "AWS region for S3 (optional, can use AWS_REGION environment variable)")
	noSnapshots := flags.BoolLong("no-snapshots", "Disable automatic snapshots")
	noAutoRestore := flags.BoolLong("no-auto-restore", "Disable automatic restore of latest snapshot on startup")
	noChromeSandbox := flags.BoolLong("no-chrome-sandbox", "Disable Chrome sandbox for PDF/PNG generation")
	thumbnailTTL := flags.DurationLong("thumbnail-ttl", core.DefaultThumbnailTTL, "TTL for cached public dashboard thumbnail screenshots on disk. Set to 0 to only refresh when a dashboard changes")
	noPublicSharing := flags.BoolLong("no-public-sharing", "Disable public sharing of dashboards")
	noPasswordProtectedSharing := flags.BoolLong("no-password-protected-sharing", "Disable sharing dashboards protected with a password")
	noTasks := flags.BoolLong("no-tasks", "Disable task functionality")
	noEdit := flags.BoolLong("no-edit", "Disable saving and editing dashboards, tasks, and folders via the UI")
	noCustomSQL := flags.BoolLong("no-custom-sql", "Disable running custom SQL (also disables editing)")
	noAPIKeys := flags.BoolLong("no-api-keys", "Disable API keys")
	noIngest := flags.BoolLong("no-ingest", "Disable data ingestion")
	noPgSessionVars := flags.BoolLong("no-pg-session-vars", "Disable automatic PostgreSQL session variable propagation for RLS")
	pgSessionVarsPrefix := flags.StringLong("pg-session-vars-prefix", "shaper", "Namespace prefix for PostgreSQL session variables (default: shaper)")
	allowedSQLFunctions := flags.StringLong("allowed-sql-functions", "", "DEPRECATED: Comma-separated list of blocked SQL functions to allow in dashboards (e.g. 'query,postgres_query'). Unsafe escape hatch for migrating existing dashboards; will be removed in a future release.")
	tlsDomain := flags.StringLong("tls-domain", "", "DEPRECATED: Domain name for TLS certificate")
	tlsEmail := flags.StringLong("tls-email", "", "DEPRECATED: Email address for Let's Encrypt registration (optional, used for alerting about certificate expiration)")
	tlsCache := flags.StringLong("tls-cache", "", "DEPRECATED: Path to Let's Encrypt cache directory (default: [--dir]/letsencrypt-cache)")
	httpsHost := flags.StringLong("https-port", "", "DEPRECATED: Overwrite https hostname to not listen on all interfaces")
	basePath := flags.StringLong("basepath", "/", "Base URL the frontend is served from. Override if you are using a reverse proxy and serve the frontend from a subpath. Can be a path starting with a slash or a full URL. Alternatively, configure your reverse proxy to send the X-Forwarded-Prefix header to set the base path dynamically per request (the header takes precedence when present). Does not apply if tls-domain set")
	pdfDateFormat := flags.StringLong("pdf-date-format", "02.01.2006", "Date format for PDF exports, using Go time format, examples: '2006-01-02', '01/02/2006', '02.01.2006', 'Jan 2, 2006'")
	corsDomains := flags.StringLong("cors-domains", "", "Comma-separated list of domains allowed for CORS (e.g. 'example.com,app.example.com')")
	natsHost := flags.StringLong("nats-host", "0.0.0.0", "NATS server host")
	natsPort := flags.Int('p', "nats-port", 0, "NATS server port. If not specified, NATS will not listen on any port.")
	natsToken := flags.String('t', "nats-token", "", "NATS authentication token")
	natsServers := flags.StringLong("nats-servers", "", "Use external NATS servers, specify as comma separated list")
	natsMaxStore := flags.StringLong("nats-max-store", "0", "Maximum storage in bytes, set to 0 for unlimited")
	natsJSKey := flags.StringLong("nats-js-key", "", "JetStream encryption key")
	natsJSDir := flags.StringLong("nats-dir", "", "Override JetStream storage directory (default: [--dir]/nats)")
	sqliteDB := flags.StringLong("sqlite", "", "Override sqlite DB file that is used for system state (default: [--dir]/shaper_internal.sqlite)")
	postgres := flags.StringLong("postgres", "", "PostgreSQL connection URL for system state (enables multi-node mode without NATS)")
	postgresSchema := flags.StringLong("postgres-schema", core.DefaultPostgresSchema, "PostgreSQL schema name for system state tables (default: shaper)")
	noPostgresListen := flags.BoolLong("no-postgres-listen", "Disable PostgreSQL LISTEN/NOTIFY wakeups and use polling only (recommended for transaction-mode poolers like PgBouncer)")
	noNATS := flags.BoolLong("no-nats", "Run single-node SQLite state backend without NATS")
	auditLogRetention := flags.DurationLong("audit-log-retention", core.DefaultAuditLogRetention, "Retention duration for audit_log entries in non-NATS modes (default: 720h / 30 days)")
	duckdb := flags.StringLong("duckdb", "", "Override duckdb DSN (default: [--dir]/shaper.duckdb, or :memory: when --postgres is set)")
	duckdbExtDir := flags.StringLong("duckdb-ext-dir", "", "Override DuckDB extension directory, by default set to /data/duckdb_extensions in docker (default: ~/.duckdb/extensions/)")
	duckdbSecretDir := flags.StringLong("duckdb-secret-dir", "", "Override DuckDB secret directory (default: ~/.duckdb/stored_secrets/)")
	allowedDuckDBExtensions := flags.StringLong("allowed-duckdb-extensions", "", "Comma-separated list of allowed DuckDB extensions (e.g. 'httpfs,parquet,json')")
	noDuckDBCommunityExtensions := flags.BoolLong("no-duckdb-community-extensions", "Disable installing DuckDB community extensions")
	blockedDuckDBFunctions := flags.StringLong("blocked-duckdb-functions", "", "Comma-separated list of DuckDB functions that dashboard SQL may not call (e.g. 'query_table,read_text')")
	queryTimeout := flags.DurationLong("query-timeout", core.DefaultQueryTimeout, "Maximum execution time per dashboard query statement")
	queryMaxRows := flags.IntLong("query-max-rows", core.QUERY_MAX_ROWS, "Maximum number of rows returned per dashboard render query")
	queryMaxBytes := flags.Int64Long("query-max-bytes", core.DefaultQueryMaxBytes, "Maximum estimated result size in bytes per dashboard render query")
	downloadTimeout := flags.DurationLong("download-timeout", core.DefaultDownloadTimeout, "Maximum execution time for download and /api/sql queries")
	downloadMaxRows := flags.IntLong("download-max-rows", core.DefaultDownloadMaxRows, fmt.Sprintf("Maximum number of rows returned by download and /api/sql queries (XLSX downloads are additionally capped at %d rows)", core.DefaultXLSXMaxRows))
	downloadMaxBytes := flags.Int64Long("download-max-bytes", core.DefaultDownloadMaxBytes, fmt.Sprintf("Maximum result size in bytes for download and /api/sql queries (XLSX cell data is additionally capped at %d MiB)", core.DefaultXLSXMaxBytes/(1024*1024)))
	deprecatedSchema := flags.StringLong("schema", "_shaper", "DEPRECATED: Was used for system state in DuckDB, not used in Sqlite after data is migrated")
	jwtExp := flags.DurationLong("jwtexp", 15*time.Minute, "JWT expiration duration")
	ssoLoginURL := flags.StringLong("sso-login-url", "", "SSO Login URL to redirect users when authentication is missing or expired")
	jwtSecret := flags.StringLong("jwt-secret", "", "Static shared secret for signing and validating JWTs")
	apiToken := flags.StringLong("api-token", "", "Static API token for server-to-server authentication (prefer setting via SHAPER_API_TOKEN env var). Acts as a pre-configured API key with all permissions, requires either --sso-login-url or --admin-email/--admin-password, and must be at least 16 characters")
	adminEmail := flags.StringLong("admin-email", "", "Email address for the initial admin user created on first startup when no users exist yet. Ignored on subsequent startups and can be removed after setup.")
	adminPassword := flags.StringLong("admin-password", "", "Password for the initial admin user created on first startup when no users exist yet. Ignored on subsequent startups and can be removed after setup.")
	sessionExp := flags.DurationLong("sessionexp", 30*24*time.Hour, "Session expiration duration")
	inviteExp := flags.DurationLong("inviteexp", 7*24*time.Hour, "Invite expiration duration")
	streamPrefix := flags.StringLong("stream-prefix", "", "Prefix for NATS stream and KV bucket names. Must be a valid NATS subject name")
	nodeIDFile := flags.StringLong("node-id-file", "", "File to store and lookup node ID (default: [--dir]/node-id.txt)")
	ingestStream := flags.StringLong("ingest-stream", "shaper-ingest", "NATS stream name for ingest messages")
	stateStream := flags.StringLong("state-stream", "shaper-state", "NATS stream name for state messages")
	configKVBucket := flags.StringLong("config-kv-bucket", "shaper-config", "Name for NATS config KV bucket")
	tmpDashboardsKVBucket := flags.StringLong("tmp-dashboards-kv-bucket", "shaper-tmp-dashboards", "Name for NATS KV bucket to store temporary dashboards")
	tmpDashboardsTTL := flags.DurationLong("tmp-dashboards-ttl", 24*time.Hour, "TTL for temporary dashboards")
	downloadsKVBucket := flags.StringLong("downloads-kv-bucket", "shaper-downloads", "Name for NATS KV bucket to store download intents")
	downloadsTTL := flags.DurationLong("downloads-ttl", 10*time.Minute, "TTL for download intents")
	tasksStream := flags.StringLong("tasks-stream", "shaper-tasks", "NATS stream name for scheduled task execution")
	taskResultsStream := flags.StringLong("task-results-stream", "shaper-task-results", "NATS stream name for task results")
	ingestStreamMaxAge := flags.DurationLong("ingest-max-age", 0, "Maximum age of messages in the ingest stream. Set to 0 for indefinite retention")
	stateStreamMaxAge := flags.DurationLong("state-max-age", 0, "Maximum age of messages in the state stream. Set to 0 for indefinite retention")
	taskResultsStreamMaxAge := flags.DurationLong("task-results-max-age", 0, "Maximum age of messages in the task-results stream. Set to 0 for indefinite retention")
	ingestConsumerNameFile := flags.StringLong("ingest-consumer-name-file", "", "File to store and lookup name for ingest consumer (default: [--dir]/ingest-consumer-name.txt)")
	_ = flags.StringLong("state-consumer-name-file", "", "DEPRECATED: Using ephermal consumer and storing sequence in sqlite now")
	taskQueueConsumerName := flags.StringLong("task-queue-consumer-name", "shaper-task-queue-consumer", "Name for the task queue consumer")
	_ = flags.StringLong("task-result-consumer-name-file", "", "DEPRECATED: Now storing cursor in sqlite")
	snapshotStream := flags.StringLong("snapshot-stream", "shaper-snapshots", "NATS stream name for scheduled snapshots")
	snapshotConsumerName := flags.StringLong("snapshot-consumer-name", "shaper-snapshot-consumer", "Name for the snapshot consumer")
	subjectPrefix := flags.StringLong("subject-prefix", "", "prefix for NATS subjects. Must be a valid NATS subject name. Should probably end with a dot.")
	ingestSubjectPrefix := flags.StringLong("ingest-subject-prefix", "shaper.ingest.", "prefix for ingest NATS subjects")
	stateSubjectPrefix := flags.StringLong("state-subject-prefix", "shaper.state.", "prefix for state NATS subjects")
	tasksSubjectPrefix := flags.StringLong("tasks-subject-prefix", "shaper.tasks.", "prefix for tasks NATS subjects")
	taskResultsSubjectPrefix := flags.StringLong("task-results-subject-prefix", "shaper.task-results.", "prefix for task-results NATS subjects")
	taskBroadcastSubject := flags.StringLong("task-broadcast-subject", "shaper.task-broadcast", "subject to broadcast tasks to run on all nodes in a cluster when running manual task")
	snapshotSubjectPrefix := flags.StringLong("snapshots-subject-prefix", "shaper.snapshots.", "prefix for snapshots NATS subjects")
	deployDir := flags.StringLong("deploy", "", "Directory path containing dashboards and tasks to deploy on startup")
	_ = flags.StringLong("config-file", "", "path to config file")

	// Collect subcommands so we can include them in help output
	var subcommands []*ff.Command
	subcommands = append(subcommands,
		addDevSubcommand(rootCmd),
		addPreviewSubcommand(rootCmd),
		addPullSubcommand(rootCmd),
		addIdsSubcommand(rootCmd),
		addDeploySubcommand(rootCmd),
		addValidateSubcommand(rootCmd),
		addSchemaSubcommand(rootCmd),
		addLoginSubcommand(rootCmd),
		addLogoutSubcommand(rootCmd),
		addHealthcheckSubcommand(rootCmd),
	)

	// Set up the root command execution
	rootCmd.Exec = func(ctx context.Context, args []string) error {
		// Handle help and version flags
		if *help {
			usage := strings.Replace(USAGE, "{{.Version}}", Version, 1)
			fmt.Printf("%s\n", ffhelp.Flags(flags, usage))
			fmt.Println("\nSUBCOMMANDS:")
			for _, cmd := range subcommands {
				fmt.Printf("  %-12s %s\n", cmd.Name, cmd.ShortHelp)
			}
			return nil
		}
		if *version {
			fmt.Printf("%s version %s\n", APP_NAME, Version)
			return nil
		}

		switch *logLevel {
		case "debug", "info", "warn", "error":
			// valid values
		default:
			fmt.Printf("Invalid log level '%s'. Valid options are: debug, info, warn, error\n", *logLevel)
			os.Exit(1)
		}

		executableModTime, err := getExecutableModTime()
		if err != nil {
			fmt.Printf("Error getting executable modification time: %v\n", err)
			os.Exit(1)
		}

		if *tlsDomain != "" {
			if *addr != "localhost:5454" && *addr != ":5454" {
				fmt.Println("Cannot set addr and tls-domain at the same time.")
				os.Exit(1)
			}
			if *basePath != "/" {
				fmt.Println("Cannot set basepath and tls-domain at the same time.")
				os.Exit(1)
			}
		}

		if util.IsMemoryDuckDBDSN(*duckdb) && *snapshotS3Bucket != "" {
			fmt.Println("Cannot enable backups/snapshots when DuckDB is set to :memory:.")
			os.Exit(1)
		}

		hasSnapshotS3Flags := *snapshotS3Bucket != "" || *snapshotS3Endpoint != "" || *snapshotS3AccessKey != "" || *snapshotS3SecretKey != "" || *snapshotS3Region != ""
		useNonNATS := *postgres != "" || *noNATS
		if useNonNATS {
			if *natsPort > 0 {
				return fmt.Errorf("--nats-port is not supported when running without NATS (--postgres or --no-nats)")
			}
			if *auditLogRetention < 0 {
				return fmt.Errorf("--audit-log-retention must not be negative")
			}
		}
		if *postgres != "" {
			if hasSnapshotS3Flags {
				return fmt.Errorf("S3 snapshot flags (--snapshot-s3-*) are not supported when running with --postgres")
			}
			validSchema, err := core.ValidatePostgresSchema(*postgresSchema)
			if err != nil {
				return err
			}
			*postgresSchema = validSchema
			if *duckdb != "" && !util.IsMemoryDuckDBDSN(*duckdb) && !core.IsRemoteDuckDBDSN(*duckdb) {
				return fmt.Errorf("local DuckDB files are not supported in Postgres mode (--postgres); use --duckdb :memory: (default) or a remote DuckDB DSN (e.g. md:...)")
			}
		}

		if *adminEmail != "" && *ssoLoginURL != "" {
			return fmt.Errorf("cannot set --admin-email and --sso-login-url at the same time")
		}
		if (*adminEmail != "") != (*adminPassword != "") {
			return fmt.Errorf("both --admin-email and --admin-password must be set")
		}
		if *adminEmail != "" {
			addr, err := mail.ParseAddress(*adminEmail)
			if err != nil || addr.Address != *adminEmail {
				return fmt.Errorf("--admin-email must be a valid email address")
			}
		}
		if *apiToken != "" {
			if strings.TrimSpace(*apiToken) != *apiToken {
				return fmt.Errorf("--api-token must not contain leading or trailing whitespace")
			}
			if len(*apiToken) < core.MinAPITokenLength {
				return fmt.Errorf("--api-token must be at least %d characters long", core.MinAPITokenLength)
			}
			if *ssoLoginURL == "" && (*adminEmail == "" || *adminPassword == "") {
				return fmt.Errorf("--api-token requires either --sso-login-url or both --admin-email and --admin-password to be set")
			}
		}

		if *queryTimeout <= 0 {
			return fmt.Errorf("--query-timeout must be greater than 0")
		}
		if *queryMaxRows <= 0 {
			return fmt.Errorf("--query-max-rows must be greater than 0")
		}
		if *queryMaxBytes <= 0 {
			return fmt.Errorf("--query-max-bytes must be greater than 0")
		}
		if *downloadTimeout <= 0 {
			return fmt.Errorf("--download-timeout must be greater than 0")
		}
		if *downloadMaxRows <= 0 {
			return fmt.Errorf("--download-max-rows must be greater than 0")
		}
		if *downloadMaxBytes <= 0 {
			return fmt.Errorf("--download-max-bytes must be greater than 0")
		}

		tlsCacheDir := *tlsCache
		if tlsCacheDir == "" {
			tlsCacheDir = filepath.Join(*dataDir, "letsencrypt-cache")
		}

		maxStore, err := strconv.ParseInt(*natsMaxStore, 10, 64)
		if err != nil {
			fmt.Printf("Invalid value for nats-max-store: %v\n", err)
			os.Exit(1)
		}
		if *natsServers != "" {
			if *natsJSDir != "" || *natsJSKey != "" || maxStore > 0 {
				fmt.Println("when connecting to external NATS servers (nats-servers specified), nats-js-key, nats-dir and nats-max-store must not be specified")
				os.Exit(1)
			}
		}

		natsDir := filepath.Join(*dataDir, "nats")
		if *natsJSDir != "" {
			natsDir = *natsJSDir
		}

		bpath := *basePath
		if *tlsDomain != "" {
			bpath = "https://" + *tlsDomain + "/"
		}
		if bpath == "" {
			bpath = "/"
		}
		if !strings.HasPrefix(bpath, "http://") && !strings.HasPrefix(bpath, "https://") && bpath[0] != '/' {
			bpath = "/" + bpath
		}
		if bpath[len(bpath)-1] != '/' {
			bpath += "/"
		}

		initSQLFilePath := filepath.Join(*dataDir, "init.sql")
		if *initSQLFile != "" {
			initSQLFilePath = *initSQLFile
		}

		auditLogRetentionSet := false
		if f, ok := flags.GetFlag("audit-log-retention"); ok {
			auditLogRetentionSet = f.IsSet()
		}

		config := Config{
			DeprecatedSchema:            *deprecatedSchema,
			LogLevel:                    *logLevel,
			Address:                     *addr,
			DataDir:                     *dataDir,
			ExecutableModTime:           executableModTime,
			BasePath:                    bpath,
			CustomCSS:                   *customCSS,
			CustomCSSFile:               *customCSSFile,
			Favicon:                     *favicon,
			JWTExp:                      *jwtExp,
			SessionExp:                  *sessionExp,
			InviteExp:                   *inviteExp,
			NoPublicSharing:             *noPublicSharing,
			NoPasswordProtectedSharing:  *noPasswordProtectedSharing,
			NoTasks:                     *noTasks,
			NoEdit:                      *noEdit,
			NoCustomSQL:                 *noCustomSQL,
			NoAPIKeys:                   *noAPIKeys,
			NoIngest:                    *noIngest,
			NodeIDFile:                  *nodeIDFile,
			TLSDomain:                   *tlsDomain,
			TLSEmail:                    *tlsEmail,
			TLSCache:                    tlsCacheDir,
			HTTPSHost:                   *httpsHost,
			PdfDateFormat:               *pdfDateFormat,
			CORSDomains:                 *corsDomains,
			NatsServers:                 *natsServers,
			NatsHost:                    *natsHost,
			NatsPort:                    *natsPort,
			NatsToken:                   *natsToken,
			NatsJSDir:                   natsDir,
			NatsJSKey:                   *natsJSKey,
			NatsMaxStore:                maxStore,
			StateStreamName:             *streamPrefix + *stateStream,
			IngestStreamName:            *streamPrefix + *ingestStream,
			ConfigKVBucketName:          *streamPrefix + *configKVBucket,
			TmpDashboardsKVBucketName:   *streamPrefix + *tmpDashboardsKVBucket,
			TmpDashboardsTTL:            *tmpDashboardsTTL,
			DownloadsKVBucketName:       *streamPrefix + *downloadsKVBucket,
			DownloadsTTL:                *downloadsTTL,
			IngestStreamMaxAge:          *ingestStreamMaxAge,
			StateStreamMaxAge:           *stateStreamMaxAge,
			IngestConsumerNameFile:      *ingestConsumerNameFile,
			IngestSubjectPrefix:         *subjectPrefix + *ingestSubjectPrefix,
			StateSubjectPrefix:          *subjectPrefix + *stateSubjectPrefix,
			TasksStreamName:             *streamPrefix + *tasksStream,
			TasksSubjectPrefix:          *subjectPrefix + *tasksSubjectPrefix,
			TaskQueueConsumerName:       *taskQueueConsumerName,
			TaskResultsStreamName:       *streamPrefix + *taskResultsStream,
			TaskResultsSubjectPrefix:    *subjectPrefix + *taskResultsSubjectPrefix,
			TaskResultsStreamMaxAge:     *taskResultsStreamMaxAge,
			TaskBroadcastSubject:        *subjectPrefix + *taskBroadcastSubject,
			SQLiteDB:                    *sqliteDB,
			Postgres:                    *postgres,
			PostgresSchema:              *postgresSchema,
			NoPostgresListen:            *noPostgresListen,
			NoNATS:                      *noNATS,
			AuditLogRetention:           *auditLogRetention,
			AuditLogRetentionSet:        auditLogRetentionSet,
			DuckDB:                      *duckdb,
			DuckDBExtDir:                *duckdbExtDir,
			DuckDBSecretDir:             *duckdbSecretDir,
			AllowedDuckDBExtensions:     *allowedDuckDBExtensions,
			NoDuckDBCommunityExtensions: *noDuckDBCommunityExtensions,
			BlockedDuckDBFunctions:      *blockedDuckDBFunctions,
			QueryTimeout:                *queryTimeout,
			QueryMaxRows:                *queryMaxRows,
			QueryMaxBytes:               *queryMaxBytes,
			DownloadTimeout:             *downloadTimeout,
			DownloadMaxRows:             *downloadMaxRows,
			DownloadMaxBytes:            *downloadMaxBytes,
			InitSQL:                     *initSQL,
			InitSQLFile:                 initSQLFilePath,
			SnapshotTime:                *snapshotTime,
			SnapshotS3Bucket:            *snapshotS3Bucket,
			SnapshotS3Region:            *snapshotS3Region,
			SnapshotS3Endpoint:          *snapshotS3Endpoint,
			SnapshotS3AccessKey:         *snapshotS3AccessKey,
			SnapshotS3SecretKey:         *snapshotS3SecretKey,
			SnapshotStream:              *streamPrefix + *snapshotStream,
			SnapshotConsumerName:        *snapshotConsumerName,
			SnapshotSubjectPrefix:       *subjectPrefix + *snapshotSubjectPrefix,
			NoSnapshots:                 *noSnapshots,
			NoAutoRestore:               *noAutoRestore,
			NoChromeSandbox:             *noChromeSandbox,
			ThumbnailTTL:                *thumbnailTTL,
			SSOLoginURL:                 *ssoLoginURL,
			JWTSecret:                   *jwtSecret,
			APIToken:                    *apiToken,
			AdminEmail:                  *adminEmail,
			AdminPassword:               *adminPassword,
			NoPgSessionVars:             *noPgSessionVars,
			PgSessionVarsPrefix:         *pgSessionVarsPrefix,
			AllowedSQLFunctions:         *allowedSQLFunctions,
			Deploy:                      *deployDir,
		}
		signals.HandleInterrupt(Run(config))
		return nil
	}

	return rootCmd
}

func warnIgnoredAuthFile(authFile string) {
	if strings.TrimSpace(authFile) != "" {
		fmt.Fprintln(os.Stderr, "WARNING: --auth-file is deprecated and ignored; use --credentials-file or SHAPER_API_KEY instead")
	}
}

func addDevSubcommand(rootCmd *ff.Command) *ff.Command {
	devFlags := ff.NewFlagSet("dev")
	help := devFlags.Bool('h', "help", "show help")
	devConfigPath := devFlags.StringLong("config", "./shaper.json", "Path to config file")
	devURL := devFlags.StringLong("url", "", "Server URL (overrides url in config file)")
	devCredentialsFile := devFlags.StringLong("credentials-file", "", "Path to credentials store file (overrides default user config location)")
	devAuthFile := devFlags.StringLong("auth-file", "", "DEPRECATED: Ignored; legacy .shaper-auth files are no longer supported (use --credentials-file instead)")
	noOpen := devFlags.BoolLong("no-open", "Disable auto-opening the dashboard in the browser")

	shortHelp := "watch local dashboard files and show preview"
	usage := "watch local dashboard files and show preview.\n\n  Set SHAPER_API_KEY to authenticate with an API key.\n  Set SHAPER_HEADERS to send custom HTTP headers with CLI requests."
	devCmd := &ff.Command{
		Name:      "dev",
		Usage:     "shaper dev [--config path] [--url url] [--credentials-file path] [--no-open]",
		ShortHelp: shortHelp,
		Flags:     devFlags,
		Exec: func(ctx context.Context, args []string) error {
			if *help {
				fmt.Printf("%s\n", ffhelp.Flags(devFlags, usage))
				return nil
			}
			warnIgnoredAuthFile(*devAuthFile)
			return dev.RunDevCommand(ctx, *devConfigPath, *devURL, *devCredentialsFile, *noOpen)
		},
	}
	rootCmd.Subcommands = append(rootCmd.Subcommands, devCmd)
	return devCmd
}

func addPreviewSubcommand(rootCmd *ff.Command) *ff.Command {
	previewFlags := ff.NewFlagSet("preview")
	help := previewFlags.Bool('h', "help", "show help")
	previewConfigPath := previewFlags.StringLong("config", "./shaper.json", "Path to config file")
	previewURL := previewFlags.StringLong("url", "", "Server URL (overrides url in config file)")
	previewCredentialsFile := previewFlags.StringLong("credentials-file", "", "Path to credentials store file (overrides default user config location)")
	previewAuthFile := previewFlags.StringLong("auth-file", "", "DEPRECATED: Ignored; legacy .shaper-auth files are no longer supported (use --credentials-file instead)")
	noOpen := previewFlags.BoolLong("no-open", "Disable auto-opening the dashboard in the browser")

	shortHelp := "create a temporary dashboard preview"
	usage := "create a temporary dashboard preview.\n\n  Set SHAPER_API_KEY to authenticate with an API key.\n  Set SHAPER_HEADERS to send custom HTTP headers with CLI requests."
	previewCmd := &ff.Command{
		Name:      "preview",
		Usage:     "shaper preview <path/to/dashboard.dashboard.sql> [--config path] [--url url] [--credentials-file path] [--no-open]",
		ShortHelp: shortHelp,
		Flags:     previewFlags,
		Exec: func(ctx context.Context, args []string) error {
			if *help {
				fmt.Printf("%s\n", ffhelp.Flags(previewFlags, usage))
				return nil
			}
			if len(args) != 1 {
				return fmt.Errorf("preview requires exactly one dashboard file path")
			}
			warnIgnoredAuthFile(*previewAuthFile)
			return dev.RunPreviewCommand(ctx, *previewConfigPath, *previewURL, *previewCredentialsFile, *noOpen, args[0])
		},
	}
	rootCmd.Subcommands = append(rootCmd.Subcommands, previewCmd)
	return previewCmd
}

func addPullSubcommand(rootCmd *ff.Command) *ff.Command {
	pullFlags := ff.NewFlagSet("pull")
	help := pullFlags.Bool('h', "help", "show help")
	pullConfigPath := pullFlags.StringLong("config", "./shaper.json", "Path to config file")
	pullURL := pullFlags.StringLong("url", "", "Server URL (overrides url in config file)")
	pullCredentialsFile := pullFlags.StringLong("credentials-file", "", "Path to credentials store file (overrides default user config location)")
	pullAuthFile := pullFlags.StringLong("auth-file", "", "DEPRECATED: Ignored; legacy .shaper-auth files are no longer supported (use --credentials-file instead)")
	pullYes := pullFlags.Bool('y', "yes", "Skip confirmation prompt")

	shortHelp := "pull dashboards from server to local files"
	usage := "pull dashboards from server to local files.\n\n  Set SHAPER_API_KEY to authenticate with an API key.\n  Set SHAPER_HEADERS to send custom HTTP headers with CLI requests."
	pullCmd := &ff.Command{
		Name:      "pull",
		Usage:     "shaper pull [--config path] [--url url] [--credentials-file path] [--yes]",
		ShortHelp: shortHelp,
		Flags:     pullFlags,
		Exec: func(ctx context.Context, args []string) error {
			if *help {
				fmt.Printf("%s\n", ffhelp.Flags(pullFlags, usage))
				return nil
			}
			warnIgnoredAuthFile(*pullAuthFile)
			return dev.RunPullCommand(ctx, *pullConfigPath, *pullURL, *pullCredentialsFile, *pullYes)
		},
	}
	rootCmd.Subcommands = append(rootCmd.Subcommands, pullCmd)
	return pullCmd
}

func addIdsSubcommand(rootCmd *ff.Command) *ff.Command {
	idsFlags := ff.NewFlagSet("ids")
	help := idsFlags.Bool('h', "help", "show help")
	idsConfigPath := idsFlags.StringLong("config", "./shaper.json", "Path to config file")
	idsURL := idsFlags.StringLong("url", "", "Server URL (overrides url in config file)")

	usage := "add missing IDs to all dashboards in the configured directory"
	idsCmd := &ff.Command{
		Name:      "ids",
		Usage:     "shaper ids [--config path] [--url url]",
		ShortHelp: usage,
		Flags:     idsFlags,
		Exec: func(ctx context.Context, args []string) error {
			if *help {
				fmt.Printf("%s\n", ffhelp.Flags(idsFlags, usage))
				return nil
			}
			return dev.RunIdsCommand(ctx, *idsConfigPath, *idsURL)
		},
	}
	rootCmd.Subcommands = append(rootCmd.Subcommands, idsCmd)
	return idsCmd
}

func addDeploySubcommand(rootCmd *ff.Command) *ff.Command {
	deployFlags := ff.NewFlagSet("deploy")
	help := deployFlags.Bool('h', "help", "show help")
	deployConfigPath := deployFlags.StringLong("config", "./shaper.json", "Path to config file")
	deployURL := deployFlags.StringLong("url", "", "Server URL (overrides url in config file)")
	deployCredentialsFile := deployFlags.StringLong("credentials-file", "", "Path to credentials store file (overrides default user config location)")
	deployAuthFile := deployFlags.StringLong("auth-file", "", "DEPRECATED: Ignored; legacy .shaper-auth files are no longer supported (use --credentials-file instead)")
	deployValidateOnly := deployFlags.BoolLong("validate-only", "Run validation checks without applying any changes")

	shortHelp := `Deploy dashboards from files using API key or user auth. Set SHAPER_API_KEY (or SHAPER_DEPLOY_API_KEY) to authenticate or log in.`
	usage := shortHelp + "\n\n  Set SHAPER_HEADERS to send custom HTTP headers with CLI requests."
	deployCmd := &ff.Command{
		Name:      "deploy",
		Usage:     "shaper deploy [--config path] [--url url] [--credentials-file path] [--validate-only]",
		ShortHelp: shortHelp,
		Flags:     deployFlags,
		Exec: func(ctx context.Context, args []string) error {
			if *help {
				fmt.Printf("%s\n", ffhelp.Flags(deployFlags, usage))
				return nil
			}
			warnIgnoredAuthFile(*deployAuthFile)
			return dev.RunDeployCommand(ctx, *deployConfigPath, *deployURL, *deployCredentialsFile, *deployValidateOnly)
		},
	}
	rootCmd.Subcommands = append(rootCmd.Subcommands, deployCmd)
	return deployCmd
}

func addValidateSubcommand(rootCmd *ff.Command) *ff.Command {
	validateFlags := ff.NewFlagSet("validate")
	help := validateFlags.Bool('h', "help", "show help")
	validateConfigPath := validateFlags.StringLong("config", "./shaper.json", "Path to config file")
	validateURL := validateFlags.StringLong("url", "", "Server URL (overrides url in config file)")
	validateCredentialsFile := validateFlags.StringLong("credentials-file", "", "Path to credentials store file (overrides default user config location)")
	validateAuthFile := validateFlags.StringLong("auth-file", "", "DEPRECATED: Ignored; legacy .shaper-auth files are no longer supported (use --credentials-file instead)")

	usage := `Validate dashboards and tasks.

  If no files are passed, all dashboards in the configured directory are validated.
  Otherwise, pass file paths to .dashboard.sql files or folders.

  Set SHAPER_API_KEY (or SHAPER_DEPLOY_API_KEY) to authenticate.
  Set SHAPER_HEADERS to send custom HTTP headers with CLI requests.`

	validateCmd := &ff.Command{
		Name:      "validate",
		Usage:     "shaper validate [files...] [--config path] [--url url] [--credentials-file path]",
		ShortHelp: "Validate dashboards",
		Flags:     validateFlags,
		Exec: func(ctx context.Context, args []string) error {
			if *help {
				fmt.Printf("%s\n", ffhelp.Flags(validateFlags, usage))
				return nil
			}
			warnIgnoredAuthFile(*validateAuthFile)
			return dev.RunValidateCommand(ctx, *validateConfigPath, *validateURL, *validateCredentialsFile, args)
		},
	}
	rootCmd.Subcommands = append(rootCmd.Subcommands, validateCmd)
	return validateCmd
}

func addSchemaSubcommand(rootCmd *ff.Command) *ff.Command {
	schemaFlags := ff.NewFlagSet("schema")
	help := schemaFlags.Bool('h', "help", "show help")
	schemaConfigPath := schemaFlags.StringLong("config", "./shaper.json", "Path to config file")
	schemaURL := schemaFlags.StringLong("url", "", "Server URL (overrides url in config file)")
	schemaCredentialsFile := schemaFlags.StringLong("credentials-file", "", "Path to credentials store file (overrides default user config location)")
	schemaAuthFile := schemaFlags.StringLong("auth-file", "", "DEPRECATED: Ignored; legacy .shaper-auth files are no longer supported (use --credentials-file instead)")

	shortHelp := "Show database schema as Markdown"
	usage := "Show database schema as Markdown.\n\n  Set SHAPER_API_KEY to authenticate with an API key.\n  Set SHAPER_HEADERS to send custom HTTP headers with CLI requests."
	schemaCmd := &ff.Command{
		Name:      "schema",
		Usage:     "shaper schema [--config path] [--url url] [--credentials-file path]",
		ShortHelp: shortHelp,
		Flags:     schemaFlags,
		Exec: func(ctx context.Context, args []string) error {
			if *help {
				fmt.Printf("%s\n", ffhelp.Flags(schemaFlags, usage))
				return nil
			}
			warnIgnoredAuthFile(*schemaAuthFile)
			return dev.RunSchemaCommand(ctx, *schemaConfigPath, *schemaURL, *schemaCredentialsFile)
		},
	}
	rootCmd.Subcommands = append(rootCmd.Subcommands, schemaCmd)
	return schemaCmd
}

func addLoginSubcommand(rootCmd *ff.Command) *ff.Command {
	loginFlags := ff.NewFlagSet("login")
	help := loginFlags.Bool('h', "help", "show help")
	loginConfigPath := loginFlags.StringLong("config", "./shaper.json", "Path to config file")
	loginURL := loginFlags.StringLong("url", "", "Server URL (overrides url in config file)")
	loginCredentialsFile := loginFlags.StringLong("credentials-file", "", "Path to credentials store file (overrides default user config location)")
	loginAuthFile := loginFlags.StringLong("auth-file", "", "DEPRECATED: Ignored; legacy .shaper-auth files are no longer supported (use --credentials-file instead)")
	noOpen := loginFlags.BoolLong("no-open", "Disable auto-opening the browser")

	shortHelp := "log in to shaper server"
	usage := "log in to shaper server.\n\n  Set SHAPER_HEADERS to send custom HTTP headers with CLI requests."
	loginCmd := &ff.Command{
		Name:      "login",
		Usage:     "shaper login [--config path] [--url url] [--credentials-file path] [--no-open]",
		ShortHelp: shortHelp,
		Flags:     loginFlags,
		Exec: func(ctx context.Context, args []string) error {
			if *help {
				fmt.Printf("%s\n", ffhelp.Flags(loginFlags, usage))
				return nil
			}
			warnIgnoredAuthFile(*loginAuthFile)
			return dev.RunLoginCommand(ctx, *loginConfigPath, *loginURL, *loginCredentialsFile, *noOpen)
		},
	}
	rootCmd.Subcommands = append(rootCmd.Subcommands, loginCmd)
	return loginCmd
}

func addLogoutSubcommand(rootCmd *ff.Command) *ff.Command {
	logoutFlags := ff.NewFlagSet("logout")
	help := logoutFlags.Bool('h', "help", "show help")
	logoutConfigPath := logoutFlags.StringLong("config", "./shaper.json", "Path to config file")
	logoutURL := logoutFlags.StringLong("url", "", "Server URL (overrides url in config file)")
	logoutCredentialsFile := logoutFlags.StringLong("credentials-file", "", "Path to credentials store file (overrides default user config location)")

	shortHelp := "remove stored credentials for a shaper server"
	usage := "remove stored credentials for a shaper server."
	logoutCmd := &ff.Command{
		Name:      "logout",
		Usage:     "shaper logout [--config path] [--url url] [--credentials-file path]",
		ShortHelp: shortHelp,
		Flags:     logoutFlags,
		Exec: func(ctx context.Context, args []string) error {
			if *help {
				fmt.Printf("%s\n", ffhelp.Flags(logoutFlags, usage))
				return nil
			}
			return dev.RunLogoutCommand(*logoutConfigPath, *logoutURL, *logoutCredentialsFile)
		},
	}
	rootCmd.Subcommands = append(rootCmd.Subcommands, logoutCmd)
	return logoutCmd
}

func addHealthcheckSubcommand(rootCmd *ff.Command) *ff.Command {
	healthcheckFlags := ff.NewFlagSet("healthcheck")
	help := healthcheckFlags.Bool('h', "help", "show help")
	healthcheckURL := healthcheckFlags.StringLong("url", "", "Server URL to check (e.g. http://localhost:5454)")
	healthcheckAddr := healthcheckFlags.StringLong("addr", "localhost:5454", "Server address to check")
	tlsDomain := healthcheckFlags.StringLong("tls-domain", "", "DEPRECATED: Domain name for TLS")
	timeout := healthcheckFlags.DurationLong("timeout", 3*time.Second, "Request timeout")
	quiet := healthcheckFlags.Bool('q', "quiet", "Do not print output on success")

	usage := "check the health of a shaper server"
	healthcheckCmd := &ff.Command{
		Name:      "healthcheck",
		Usage:     "shaper healthcheck [url] [--url url] [--addr addr] [--tls-domain domain] [--timeout duration] [--quiet]",
		ShortHelp: usage,
		Flags:     healthcheckFlags,
		Exec: func(ctx context.Context, args []string) error {
			if *help {
				fmt.Printf("%s\n", ffhelp.Flags(healthcheckFlags, usage))
				return nil
			}
			urlVal := *healthcheckURL
			if urlVal == "" && len(args) > 0 {
				urlVal = args[0]
			}
			return dev.RunHealthcheckCommand(ctx, urlVal, *healthcheckAddr, *tlsDomain, *timeout, *quiet)
		},
	}
	rootCmd.Subcommands = append(rootCmd.Subcommands, healthcheckCmd)
	return healthcheckCmd
}

func Run(cfg Config) func(context.Context) {
	ctx := context.Background()
	var logLevel slog.Level
	switch cfg.LogLevel {
	case "debug":
		logLevel = slog.LevelDebug
	case "info":
		logLevel = slog.LevelInfo
	case "warn":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	default:
		logLevel = slog.LevelInfo
	}

	handlerOptions := &slog.HandlerOptions{
		Level:       logLevel,
		ReplaceAttr: util.RedactSensitiveAttrs,
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, handlerOptions))

	logger.Info("Starting Shaper", slog.String("version", Version))
	logger.Info("For configuration options see --help or visit https://taleshape.com/shaper/docs for more")

	if cfg.TLSDomain != "" {
		logger.Warn("Built-in TLS support (--tls-domain) is deprecated and will be removed in a future release. Please use a reverse proxy instead.")
	}

	if cfg.Favicon != "" {
		logger.Info("Custom favicon: " + cfg.Favicon)
	} else if web.IsBasePathSet(cfg.BasePath) {
		logger.Info("Using top-level favicon")
	}
	inlineCSS := cfg.CustomCSS
	initialModTime := cfg.ExecutableModTime
	if cfg.CustomCSSFile != "" {
		logger.Info("Loading custom CSS file", slog.Any("path", cfg.CustomCSSFile))
		data, err := os.ReadFile(cfg.CustomCSSFile)
		if err != nil {
			logger.Error("Failed to read custom CSS file", slog.String("path", cfg.CustomCSSFile), slog.Any("error", err))
			os.Exit(1)
		}
		if stat, err := os.Stat(cfg.CustomCSSFile); err == nil {
			initialModTime = stat.ModTime()
		}
		if cfg.CustomCSS != "" {
			cfg.CustomCSS += "\n" + string(data)
		} else {
			cfg.CustomCSS = string(data)
		}
	}
	if cfg.CustomCSS != "" {
		logger.Info("Custom CSS injected into frontend")
	}

	cssStore := web.NewCustomCSSStore(cfg.CustomCSSFile, inlineCSS, cfg.CustomCSS, initialModTime, logger)

	if _, err := core.ParseBlockedDuckDBFunctions(cfg.BlockedDuckDBFunctions); err != nil {
		logger.Error("Invalid --blocked-duckdb-functions", slog.Any("error", err))
		os.Exit(1)
	}

	// Make sure data directory exists
	if _, err := os.Stat(cfg.DataDir); os.IsNotExist(err) {
		err := os.Mkdir(cfg.DataDir, 0755)
		if err != nil {
			logger.Error("Failed to create data directory", slog.String("path", cfg.DataDir), slog.Any("error", err))
			os.Exit(1)
		}
		logger.Info("Created data directory", slog.Any("path", cfg.DataDir))
	}

	stateBackend := core.StateBackendNATS
	if cfg.Postgres != "" {
		stateBackend = core.StateBackendPostgres
	} else if cfg.NoNATS {
		stateBackend = core.StateBackendSQLite
	}

	// connect to state DB
	sqliteDBxFile := cfg.SQLiteDB
	if cfg.SQLiteDB == "" {
		sqliteDBxFile = filepath.Join(cfg.DataDir, "shaper_internal.sqlite")
	}

	duckDBFile := cfg.DuckDB
	if cfg.DuckDB == "" {
		if stateBackend == core.StateBackendPostgres {
			duckDBFile = ":memory:"
		} else {
			duckDBFile = filepath.Join(cfg.DataDir, "shaper.duckdb")
		}
	}

	hasSnapshotS3Flags := cfg.SnapshotS3Bucket != "" || cfg.SnapshotS3Endpoint != "" || cfg.SnapshotS3AccessKey != "" || cfg.SnapshotS3SecretKey != "" || cfg.SnapshotS3Region != ""

	// Attempt to restore snapshots if databases don't exist and snapshots are configured.
	// In --no-nats mode, this is only allowed as a one-time migration restore before data is migrated from NATS.
	snapshotConfig := snapshots.Config{
		Logger:                      logger,
		DuckDBExtDir:                cfg.DuckDBExtDir,
		DuckDBSecretDir:             cfg.DuckDBSecretDir,
		AllowedDuckDBExtensions:     cfg.AllowedDuckDBExtensions,
		NoDuckDBCommunityExtensions: cfg.NoDuckDBCommunityExtensions,
		InitSQL:                     cfg.InitSQL,
		InitSQLFile:                 cfg.InitSQLFile,
		S3Bucket:                    cfg.SnapshotS3Bucket,
		S3Region:                    cfg.SnapshotS3Region,
		S3Endpoint:                  cfg.SnapshotS3Endpoint,
		S3AccessKey:                 cfg.SnapshotS3AccessKey,
		S3SecretKey:                 cfg.SnapshotS3SecretKey,
		EnableSnapshots:             !cfg.NoSnapshots,
		EnableRestore:               !cfg.NoAutoRestore,
		Stream:                      cfg.SnapshotStream,
		ConsumerName:                cfg.SnapshotConsumerName,
		SubjectPrefix:               cfg.SnapshotSubjectPrefix,
		ScheduledTime:               cfg.SnapshotTime,
	}
	sqliteExistedBefore := fileExists(sqliteDBxFile)
	duckdbExistedBefore := fileExists(duckDBFile)
	if stateBackend == core.StateBackendNATS {
		if err := snapshots.RestoreLatestSnapshot(sqliteDBxFile, duckDBFile, snapshotConfig); err != nil {
			logger.Error("Failed to restore snapshots", slog.Any("error", err))
			os.Exit(1)
		}
	} else if stateBackend == core.StateBackendSQLite && hasSnapshotS3Flags {
		// In --no-nats mode, S3 snapshots are deprecated (scheduled snapshots do not run).
		// If data has not been migrated from NATS yet, still allow one-time auto-restore when DBs are missing.
		migratedBefore := sqliteExistedBefore && isSQLiteFileMigratedFromNATS(ctx, sqliteDBxFile)
		if !migratedBefore {
			if err := snapshots.RestoreLatestSnapshot(sqliteDBxFile, duckDBFile, snapshotConfig); err != nil {
				logger.Error("Failed to restore snapshots", slog.Any("error", err))
				os.Exit(1)
			}
		}
		logger.Warn("DEPRECATED: S3 snapshot flags (--snapshot-s3-*) are deprecated in --no-nats mode (scheduled snapshots do not run and these flags will be removed after 1.0). Use external SQLite/DuckDB backups instead.")
	}
	restoredFromS3 := (!sqliteExistedBefore && fileExists(sqliteDBxFile)) || (!duckdbExistedBefore && fileExists(duckDBFile))

	var stateDbx *sqlx.DB
	var pgConnCfg *pgx.ConnConfig
	var err error
	if stateBackend == core.StateBackendPostgres {
		stateDbx, pgConnCfg, err = core.OpenPostgres(ctx, cfg.Postgres, cfg.PostgresSchema)
		if err != nil {
			logger.Error("Failed to connect to Postgres", slog.Any("error", err))
			os.Exit(1)
		}
		if err := core.InitStateDB(stateDbx); err != nil {
			logger.Error("Failed to initialize Postgres state schema", slog.Any("error", err))
			os.Exit(1)
		}
		logger.Info("Postgres state database connected", slog.String("schema", cfg.PostgresSchema))
	} else {
		stateDbx, err = sqlx.Connect("sqlite", core.SQLiteDSN(sqliteDBxFile))
		if err != nil {
			logger.Error("Failed to connect to SQLite", slog.String("file", sqliteDBxFile), slog.Any("error", err))
			os.Exit(1)
		}
		logger.Info("SQLite opened", slog.Any("file", sqliteDBxFile))
	}

	nodeID := getOrGenerateNodeID(cfg.DataDir, cfg.NodeIDFile, "node-id.txt")
	ingestConsumerName := getOrGenerateConsumerName(cfg.DataDir, cfg.IngestConsumerNameFile, "ingest-consumer-name.txt", "shaper-ingest-consumer-", nodeID)

	// Load init-sql early so Postgres migration pre-flight checks can recognize remote catalogs attached in init.sql.
	initSQL := loadInitSQL(cfg, logger)

	// One-shot automatic migration to Postgres from existing SQLite/NATS data
	var pendingPostgresMigration *pendingNATSToPostgresMigration
	if stateBackend == core.StateBackendPostgres && !core.IsDBMigratedFromNATS(ctx, stateDbx) {
		pendingPostgresMigration, err = runAutoMigrateToPostgres(ctx, cfg, stateDbx, sqliteDBxFile, duckDBFile, initSQL, nodeID, logger)
		if err != nil {
			logger.Error("Failed to migrate existing data to Postgres", slog.Any("error", err))
			os.Exit(1)
		}
	}

	// connect to duckdb
	duckDBConnector, err := duckdb.NewConnector(duckDBFile, nil)
	if err != nil {
		logger.Error("Failed to create DuckDB connector", slog.String("file", util.RedactDSN(duckDBFile)), slog.Any("error", util.RedactDSNInError(err, duckDBFile)))
		os.Exit(1)
	}
	duckDbSqlDb := sql.OpenDB(duckDBConnector)
	// This is important to avoid leaking variables or temp tables/views. Must not reuse connections.
	duckDbSqlDb.SetMaxIdleConns(0)
	duckdbSqlxDb := sqlx.NewDb(duckDbSqlDb, "duckdb")
	logger.Info("DuckDB opened", slog.Any("file", util.RedactDSN(duckDBFile)))
	if cfg.DuckDBExtDir != "" {
		_, err := duckdbSqlxDb.Exec("SET extension_directory = ?", cfg.DuckDBExtDir)
		if err != nil {
			logger.Error("Failed to set DuckDB extension directory", slog.String("path", cfg.DuckDBExtDir), slog.Any("error", err))
			os.Exit(1)
		}
		logger.Info("Set DuckDB extension directory", slog.Any("path", cfg.DuckDBExtDir))
	}
	if util.IsMemoryDuckDBDSN(duckDBFile) || stateBackend == core.StateBackendPostgres {
		_, err := duckdbSqlxDb.Exec("SET allow_persistent_secrets = false")
		if err != nil {
			logger.Error("Failed to disable persistent secrets", slog.Any("error", err))
			os.Exit(1)
		}
	} else if cfg.DuckDBSecretDir != "" {
		_, err := duckdbSqlxDb.Exec("SET secret_directory = ?", cfg.DuckDBSecretDir)
		if err != nil {
			logger.Error("Failed to set DuckDB secret directory", slog.String("path", cfg.DuckDBSecretDir), slog.Any("error", err))
			os.Exit(1)
		}
		logger.Info("Set DuckDB secret directory", slog.Any("path", cfg.DuckDBSecretDir))
	}

	if cfg.NoDuckDBCommunityExtensions {
		_, err := duckdbSqlxDb.Exec("SET allow_community_extensions = false")
		if err != nil {
			logger.Error("Failed to disable DuckDB community extensions", slog.Any("error", err))
			os.Exit(1)
		}
		logger.Info("DuckDB community extensions disabled")
	}

	if cfg.AllowedDuckDBExtensions != "" {
		_, err := duckdbSqlxDb.Exec("SET autoinstall_known_extensions = false")
		if err != nil {
			logger.Error("Failed to disable DuckDB extension autoinstall", slog.Any("error", err))
			os.Exit(1)
		}
		_, err = duckdbSqlxDb.Exec("SET autoload_known_extensions = false")
		if err != nil {
			logger.Error("Failed to disable DuckDB extension autoload", slog.Any("error", err))
			os.Exit(1)
		}
		logger.Info("DuckDB extension autoinstall and autoload disabled", slog.String("allowed", cfg.AllowedDuckDBExtensions))
	}

	// Stage 1 of one-shot automatic migration from NATS to direct SQLite (--no-nats):
	// drain NATS state + JWT secret before core.New so LoginRequired reflects migrated users.
	// Pending NATS ingest is drained in Stage 2 after core.New executes --init-sql (so attached
	// remote DBs and extensions are loaded first).
	var pendingSQLiteMigration *pendingNATSToSQLiteMigration
	if stateBackend == core.StateBackendSQLite {
		if err := core.InitStateDB(stateDbx); err != nil {
			logger.Error("Failed to initialize SQLite state DB", slog.Any("error", err))
			os.Exit(1)
		}
		alreadyMigrated := core.IsDBMigratedFromNATS(ctx, stateDbx)
		hasNATS := core.HasLocalNATSData(cfg.NatsJSDir) || cfg.NatsServers != ""
		if !alreadyMigrated && hasNATS {
			pendingSQLiteMigration, err = startAutoMigrateNATSToSQLite(ctx, cfg, stateDbx, nodeID, logger)
			if err != nil {
				logger.Error("Failed to migrate NATS state to direct SQLite", slog.Any("error", err))
				os.Exit(1)
			}
		} else if !alreadyMigrated {
			hasExistingData, dataErr := core.SQLiteHasExistingData(ctx, stateDbx)
			if dataErr != nil {
				logger.Error("Failed to inspect SQLite state DB during --no-nats startup", slog.Any("error", dataErr))
				os.Exit(1)
			}
			if restoredFromS3 || hasExistingData {
				if err := core.CheckTasksForDirectMigration(ctx, stateDbx, "direct SQLite (--no-nats)"); err != nil {
					logger.Error("Failed to validate existing SQLite tasks for --no-nats", slog.Any("error", err))
					os.Exit(1)
				}
				if err := core.NormalizeSQLiteTaskRunsTimestamps(ctx, stateDbx); err != nil {
					logger.Error("Failed to normalize SQLite timestamps for --no-nats", slog.Any("error", err))
					os.Exit(1)
				}
				if err := core.MarkDBMigratedFromNATS(ctx, stateDbx, core.StateBackendSQLite, nodeID); err != nil {
					logger.Error("Failed to record SQLite migration marker", slog.Any("error", err))
					os.Exit(1)
				}
				if restoredFromS3 {
					logger.Info("Restored latest S3 snapshot during one-shot migration to --no-nats")
				}
			}
		}
	}

	app, err := core.New(
		APP_NAME,
		nodeID,
		Version,
		stateDbx,
		duckdbSqlxDb,
		duckDBFile,
		cfg.DuckDBExtDir,
		cfg.DuckDBSecretDir,
		cfg.AllowedDuckDBExtensions,
		cfg.NoDuckDBCommunityExtensions,
		initSQL,
		cfg.DeprecatedSchema,
		logger,
		cfg.BasePath,
		cfg.JWTExp,
		cfg.SessionExp,
		cfg.InviteExp,
		cfg.NoPublicSharing,
		cfg.NoPasswordProtectedSharing,
		cfg.NoTasks,
		cfg.NoEdit,
		cfg.NoCustomSQL,
		cfg.NoAPIKeys,
		cfg.NoIngest,
		cfg.NoChromeSandbox,
		cfg.IngestSubjectPrefix,
		cfg.StateSubjectPrefix,
		cfg.StateStreamName,
		cfg.StateStreamMaxAge,
		cfg.ConfigKVBucketName,
		cfg.TmpDashboardsKVBucketName,
		cfg.TmpDashboardsTTL,
		cfg.DownloadsKVBucketName,
		cfg.DownloadsTTL,
		cfg.TasksStreamName,
		cfg.TasksSubjectPrefix,
		cfg.TaskQueueConsumerName,
		cfg.TaskResultsStreamName,
		cfg.TaskResultsSubjectPrefix,
		cfg.TaskResultsStreamMaxAge,
		cfg.TaskBroadcastSubject,
		cfg.SSOLoginURL,
		cfg.JWTSecret,
		cfg.APIToken,
		cfg.AdminEmail,
		cfg.AdminPassword,
		cfg.NoPgSessionVars,
		cfg.PgSessionVarsPrefix,
		cfg.AllowedSQLFunctions,
		cfg.BlockedDuckDBFunctions,
	)
	if err != nil {
		logger.Error("Failed to create application core", slog.String("error", util.RedactDSNInError(err, "")))
		os.Exit(1)
	}
	if pendingSQLiteMigration != nil {
		if err := finishAutoMigrateNATSToSQLite(ctx, cfg, stateDbx, duckDBConnector, duckdbSqlxDb, ingestConsumerName, nodeID, pendingSQLiteMigration, logger); err != nil {
			logger.Error("Failed to finish NATS migration to direct SQLite", slog.Any("error", err))
			os.Exit(1)
		}
	}
	if pendingPostgresMigration != nil {
		if err := finishAutoMigrateToPostgres(ctx, cfg, duckDBConnector, duckdbSqlxDb, duckDBFile, ingestConsumerName, nodeID, pendingPostgresMigration, logger); err != nil {
			logger.Error("Failed to finish NATS migration to Postgres", slog.Any("error", err))
			os.Exit(1)
		}
	}

	app.StateBackend = stateBackend
	app.SetPostgresConnConfig(pgConnCfg)
	app.PostgresSchema = cfg.PostgresSchema
	app.NoPostgresListen = cfg.NoPostgresListen
	app.AuditLogRetention = cfg.AuditLogRetention
	app.AuditLogRetentionSet = cfg.AuditLogRetentionSet
	app.QueryTimeout = cfg.QueryTimeout
	app.QueryMaxRows = cfg.QueryMaxRows
	app.QueryMaxBytes = cfg.QueryMaxBytes
	app.DownloadTimeout = cfg.DownloadTimeout
	app.DownloadMaxRows = cfg.DownloadMaxRows
	app.DownloadMaxBytes = cfg.DownloadMaxBytes
	app.ThumbnailCacheDir = filepath.Join(cfg.DataDir, "thumbnails")
	app.ThumbnailTTL = cfg.ThumbnailTTL

	var c comms.Comms
	var ingestConsumer ingest.Ingest
	var s *snapshots.Service

	if stateBackend == core.StateBackendNATS {
		// TODO: refactor - comms should be part of core
		c, err = comms.New(comms.Config{
			Logger:              logger.WithGroup("nats"),
			Servers:             cfg.NatsServers,
			Host:                cfg.NatsHost,
			Port:                cfg.NatsPort,
			Token:               cfg.NatsToken,
			JSDir:               cfg.NatsJSDir,
			JSKey:               cfg.NatsJSKey,
			MaxStore:            cfg.NatsMaxStore,
			Sqlite:              stateDbx,
			IngestSubjectPrefix: cfg.IngestSubjectPrefix,
			NoAPIKeys:           cfg.NoAPIKeys,
			NoIngest:            cfg.NoIngest,
		})
		if err != nil {
			logger.Error("Failed to create NATS communication layer", slog.Any("error", err))
			os.Exit(1)
		}

		if !cfg.NoIngest {
			ingestConsumer, err = ingest.Start(
				cfg.IngestSubjectPrefix,
				duckDBConnector,
				duckdbSqlxDb,
				logger.WithGroup("ingest"),
				c.Conn,
				cfg.IngestStreamName,
				cfg.IngestStreamMaxAge,
				ingestConsumerName,
			)
			if err != nil {
				logger.Error("Failed to start ingest consumer", slog.Any("error", err))
				os.Exit(1)
			}
		}

		if err := app.Init(c.Conn); err != nil {
			logger.Error("Failed to initialize application", slog.Any("error", err))
			os.Exit(1)
		}

		snapshotConfig.Sqlite = stateDbx
		snapshotConfig.DuckDB = duckdbSqlxDb
		snapshotConfig.Nats = c.Conn
		s, err = snapshots.Start(snapshotConfig)
		if err != nil {
			logger.Error("Failed to start snapshot service", slog.Any("error", err))
			os.Exit(1)
		}
	} else {
		if !cfg.NoIngest {
			directWriter := ingest.NewDirectWriter(
				duckDBConnector,
				duckdbSqlxDb,
				logger.WithGroup("ingest"),
				stateBackend == core.StateBackendPostgres,
			)
			if stateBackend == core.StateBackendPostgres {
				directWriter.SetProtectedPostgresSchema(cfg.PostgresSchema)
			}
			app.DirectIngest = func(ctx context.Context, tableName string, records []core.DirectIngestRecord) error {
				converted := make([]ingest.DirectRecord, len(records))
				for i, r := range records {
					converted[i] = ingest.DirectRecord{
						ID:        r.ID,
						Timestamp: r.Timestamp,
						Data:      r.Data,
					}
				}
				return directWriter.WriteBatch(ctx, tableName, converted)
			}
		}

		if err := app.InitDirect(); err != nil {
			logger.Error("Failed to initialize application", slog.Any("error", err))
			os.Exit(1)
		}
	}

	if cfg.Deploy != "" {
		logger.Info("Deploying apps from directory on startup", slog.String("dir", cfg.Deploy))
		if err := dev.DeployOnStartup(ctx, app, cfg.Deploy); err != nil {
			logger.Error("Failed to deploy apps on startup", slog.String("dir", cfg.Deploy), slog.Any("error", err))
			os.Exit(1)
		}
	}

	stopWeb := web.Start(
		cfg.Address,
		app,
		frontendFS,
		cfg.ExecutableModTime,
		cssStore,
		cfg.Favicon,
		cfg.TLSDomain,
		cfg.TLSEmail,
		cfg.TLSCache,
		cfg.HTTPSHost,
		cfg.PdfDateFormat,
		cfg.CORSDomains,
	)

	stopHUP := signals.ListenHUP(func() {
		logger.Info("SIGHUP received, reloading custom CSS file...")
		_ = cssStore.Reload()
	})

	metrics.Init(cfg.DataDir)

	return func(ctx context.Context) {
		logger.Info("Initiating shutdown...")
		stopHUP()
		if s != nil {
			s.Stop()
		}
		logger.Info("Stopping web server...")
		if err := stopWeb(ctx); err != nil {
			logger.ErrorContext(ctx, "Error stopping server", slog.Any("error", err))
		}
		app.Close()
		if stateBackend == core.StateBackendNATS {
			logger.Info("Stopping NATS...")
			if !cfg.NoIngest {
				ingestConsumer.Close()
			}
			c.Close()
		}
		logger.Info("Closing DB connections...")
		if err := duckdbSqlxDb.Close(); err != nil {
			logger.ErrorContext(ctx, "Error closing DuckDB connection", slog.Any("error", err))
		}
		if err := stateDbx.Close(); err != nil {
			logger.ErrorContext(ctx, "Error closing state DB connection", slog.Any("error", err))
		}
	}
}

type pendingNATSToSQLiteMigration struct {
	comms    comms.Comms
	configKV jetstream.KeyValue
}

func startAutoMigrateNATSToSQLite(
	ctx context.Context,
	cfg Config,
	sqliteDbx *sqlx.DB,
	nodeID string,
	logger *slog.Logger,
) (*pendingNATSToSQLiteMigration, error) {
	logger.Info("Existing NATS data detected; running one-shot migration to direct SQLite (--no-nats)")
	// Pre-flight: SCHEDULE_ALL is not supported without NATS. Fail before draining anything.
	if err := core.CheckTasksForDirectMigration(ctx, sqliteDbx, "direct SQLite (--no-nats)"); err != nil {
		return nil, err
	}
	c, err := comms.New(comms.Config{
		Logger:              logger.WithGroup("nats"),
		Servers:             cfg.NatsServers,
		Host:                cfg.NatsHost,
		Port:                0, // Never open a network port during migration
		Token:               cfg.NatsToken,
		JSDir:               cfg.NatsJSDir,
		JSKey:               cfg.NatsJSKey,
		MaxStore:            cfg.NatsMaxStore,
		Sqlite:              sqliteDbx,
		IngestSubjectPrefix: cfg.IngestSubjectPrefix,
		NoAPIKeys:           cfg.NoAPIKeys,
		NoIngest:            cfg.NoIngest,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to NATS for migration: %w", err)
	}

	configKV, err := core.DrainNATSToSQLite(ctx, c.Conn, sqliteDbx, core.NATSDrainConfig{
		Logger:                   logger,
		NodeID:                   nodeID,
		TargetBackend:            core.StateBackendSQLite,
		StateStreamName:          cfg.StateStreamName,
		StateSubjectPrefix:       cfg.StateSubjectPrefix,
		TaskResultsStreamName:    cfg.TaskResultsStreamName,
		TaskResultsSubjectPrefix: cfg.TaskResultsSubjectPrefix,
		ConfigKVBucketName:       cfg.ConfigKVBucketName,
		AuditLogRetention:        cfg.AuditLogRetention,
		AuditLogRetentionSet:     cfg.AuditLogRetentionSet,
		SessionExp:               cfg.SessionExp,
		JWTSecretStatic:          cfg.JWTSecret != "",
	})
	if err != nil {
		c.Close()
		return nil, err
	}
	// Re-check after draining in case pending NATS state messages introduced SCHEDULE_ALL tasks.
	// The migration marker has not been written yet, so the next start retries cleanly.
	if err := core.CheckTasksForDirectMigration(ctx, sqliteDbx, "direct SQLite (--no-nats)"); err != nil {
		c.Close()
		return nil, err
	}
	return &pendingNATSToSQLiteMigration{comms: c, configKV: configKV}, nil
}

func finishAutoMigrateNATSToSQLite(
	ctx context.Context,
	cfg Config,
	sqliteDbx *sqlx.DB,
	duckDBConnector *duckdb.Connector,
	duckdbSqlxDb *sqlx.DB,
	ingestConsumerName string,
	nodeID string,
	pending *pendingNATSToSQLiteMigration,
	logger *slog.Logger,
) error {
	defer pending.comms.Close()

	if !cfg.NoIngest {
		if err := ingest.DrainPendingNATS(ctx, pending.comms.Conn, cfg.IngestSubjectPrefix, cfg.IngestStreamName, ingestConsumerName, duckDBConnector, duckdbSqlxDb, logger.WithGroup("ingest")); err != nil {
			return fmt.Errorf("failed to drain pending NATS ingest messages: %w", err)
		}
	}

	if err := core.MarkDBMigratedFromNATS(ctx, sqliteDbx, core.StateBackendSQLite, nodeID); err != nil {
		return fmt.Errorf("failed to record SQLite migration marker: %w", err)
	}
	if err := core.WriteNATSMigratedMarker(ctx, pending.configKV, core.StateBackendSQLite, nodeID, logger); err != nil {
		logger.Error("SQLite migration committed, but failed to write migrated-to marker in NATS ConfigKV; do not restart Shaper in NATS mode against this NATS store — delete the NATS data directory or streams to prevent split-brain", slog.String("nats_dir", cfg.NatsJSDir), slog.Any("error", err))
	}

	logger.Info("Migrated from NATS to direct SQLite mode. You can safely delete the NATS data directory once verified.", slog.String("nats_dir", cfg.NatsJSDir))
	return nil
}

func fileExists(p string) bool {
	if p == "" || util.IsMemoryDuckDBDSN(p) {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

func loadInitSQL(cfg Config, logger *slog.Logger) string {
	initSQL := ""
	if cfg.InitSQLFile != "" {
		logger.Info("Loading init-sql-file", slog.Any("path", cfg.InitSQLFile))
		data, err := os.ReadFile(cfg.InitSQLFile)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				logger.Info("init-sql-file does not exist, skipping", slog.Any("path", cfg.InitSQLFile))
			} else {
				logger.Error("Failed to read init-sql-file", slog.String("path", cfg.InitSQLFile), slog.Any("error", err))
				os.Exit(1)
			}
		} else {
			trimmed := strings.TrimSpace(util.StripSQLComments(string(data)))
			expanded := os.ExpandEnv(trimmed)
			if expanded != trimmed {
				logger.Warn("Using environment variables in init-sql-file via $VAR or ${VAR} is deprecated. Use the getenv() SQL function instead.")
			}
			if len(expanded) == 0 {
				logger.Info("init-sql-file is empty, skipping", slog.Any("path", cfg.InitSQLFile))
			} else {
				initSQL += expanded + ";\n"
			}
		}
	}
	if cfg.InitSQL != "" {
		trimmed := strings.TrimSpace(util.StripSQLComments(cfg.InitSQL))
		expanded := os.ExpandEnv(trimmed)
		if expanded != trimmed {
			logger.Warn("Using environment variables in init-sql via $VAR or ${VAR} is deprecated. Use the getenv() SQL function instead.")
		}
		if expanded != "" {
			initSQL += expanded + ";\n"
		}
	}
	return initSQL
}

func isSQLiteFileMigratedFromNATS(ctx context.Context, sqlitePath string) bool {
	dsn := sqlitePath
	if strings.Contains(dsn, "?") {
		dsn += "&_pragma=query_only(1)"
	} else {
		dsn += "?_pragma=query_only(1)"
	}
	db, err := sqlx.Open("sqlite", dsn)
	if err != nil {
		return false
	}
	defer db.Close()
	var exists int
	err = db.GetContext(ctx, &exists,
		`SELECT 1 FROM kv_store WHERE bucket = $1 AND key = $2 LIMIT 1`,
		core.KVBucketConfig, core.CONFIG_KEY_MIGRATED_FROM_NATS,
	)
	return err == nil && exists == 1
}

func copySQLiteToTemp(srcPath string) (tmpFile string, cleanup func(), err error) {
	tmpDir, err := os.MkdirTemp("", "shaper-sqlite-mig-*")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(tmpDir) }
	base := filepath.Base(srcPath)
	dst := filepath.Join(tmpDir, base)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		s := srcPath + suffix
		if _, statErr := os.Stat(s); statErr != nil {
			if suffix == "" {
				cleanup()
				return "", nil, statErr
			}
			continue
		}
		in, openErr := os.Open(s)
		if openErr != nil {
			cleanup()
			return "", nil, openErr
		}
		out, createErr := os.OpenFile(dst+suffix, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if createErr != nil {
			_ = in.Close()
			cleanup()
			return "", nil, createErr
		}
		_, copyErr := io.Copy(out, in)
		_ = in.Close()
		closeErr := out.Close()
		if copyErr != nil {
			cleanup()
			return "", nil, copyErr
		}
		if closeErr != nil {
			cleanup()
			return "", nil, closeErr
		}
	}
	return dst, cleanup, nil
}

type pendingNATSToPostgresMigration struct {
	comms    comms.Comms
	configKV jetstream.KeyValue
}

func runAutoMigrateToPostgres(
	ctx context.Context,
	cfg Config,
	pgDbx *sqlx.DB,
	sqliteFilePath string,
	duckDBFile string,
	initSQL string,
	nodeID string,
	logger *slog.Logger,
) (*pendingNATSToPostgresMigration, error) {
	// Check Postgres state FIRST before touching local SQLite, legacy DuckDB, or NATS.
	pgReady, err := core.PostgresHasDataOrMigrated(ctx, pgDbx)
	if err != nil {
		return nil, fmt.Errorf("failed to check Postgres state before migration: %w", err)
	}
	if pgReady {
		if cfg.NatsServers != "" {
			logger.Warn("Postgres already contains data; skipping automatic migration. You can remove --nats-servers from your configuration.")
		}
		return nil, nil
	}

	_, sqliteStatErr := os.Stat(sqliteFilePath)
	hasSQLite := sqliteStatErr == nil
	hasNATS := core.HasLocalNATSData(cfg.NatsJSDir) || cfg.NatsServers != ""
	if !hasSQLite && !hasNATS {
		return nil, nil
	}

	// Pre-flight check: verify legacy local DuckDB does not contain persisted user tables
	legacyDuckDBPath := filepath.Join(cfg.DataDir, "shaper.duckdb")
	if err := core.CheckLegacyLocalDuckDBForPostgresMigration(ctx, legacyDuckDBPath, cfg.DeprecatedSchema); err != nil {
		return nil, err
	}

	var srcSQLite *sqlx.DB
	if hasSQLite {
		// Copy local SQLite (and WAL/SHM) to a temp dir so the original file stays completely untouched as a backup.
		tmpSQLitePath, cleanupTmp, err := copySQLiteToTemp(sqliteFilePath)
		if err != nil {
			return nil, fmt.Errorf("failed to stage local SQLite %s for Postgres migration: %w", sqliteFilePath, err)
		}
		defer cleanupTmp()

		srcSQLite, err = sqlx.Connect("sqlite", core.SQLiteDSN(tmpSQLitePath))
		if err != nil {
			return nil, fmt.Errorf("failed to open staged SQLite copy for Postgres migration: %w", err)
		}
		defer srcSQLite.Close()
		if err := core.InitStateDB(srcSQLite); err != nil {
			return nil, fmt.Errorf("failed to prepare staged SQLite for Postgres migration: %w", err)
		}
	} else {
		// External NATS without a local SQLite file: materialize into a temporary in-memory SQLite first.
		var err error
		srcSQLite, err = sqlx.Connect("sqlite", ":memory:")
		if err != nil {
			return nil, fmt.Errorf("failed to open temp SQLite for NATS->Postgres migration: %w", err)
		}
		srcSQLite.SetMaxOpenConns(1)
		defer srcSQLite.Close()
		if err := core.InitStateDB(srcSQLite); err != nil {
			return nil, fmt.Errorf("failed to init temp SQLite for NATS->Postgres migration: %w", err)
		}
	}

	var natsComms *comms.Comms
	var configKV jetstream.KeyValue
	keepCommsOpen := false
	defer func() {
		if natsComms != nil && !keepCommsOpen {
			natsComms.Close()
		}
	}()
	if hasNATS && !core.IsDBMigratedFromNATS(ctx, srcSQLite) {
		c, err := comms.New(comms.Config{
			Logger:              logger.WithGroup("nats"),
			Servers:             cfg.NatsServers,
			Host:                cfg.NatsHost,
			Port:                0,
			Token:               cfg.NatsToken,
			JSDir:               cfg.NatsJSDir,
			JSKey:               cfg.NatsJSKey,
			MaxStore:            cfg.NatsMaxStore,
			Sqlite:              srcSQLite,
			IngestSubjectPrefix: cfg.IngestSubjectPrefix,
			NoAPIKeys:           cfg.NoAPIKeys,
			NoIngest:            cfg.NoIngest,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to connect to NATS for Postgres migration: %w", err)
		}
		natsComms = &c

		configKV, err = core.DrainNATSToSQLite(ctx, c.Conn, srcSQLite, core.NATSDrainConfig{
			Logger:                   logger,
			NodeID:                   nodeID,
			TargetBackend:            core.StateBackendPostgres,
			StateStreamName:          cfg.StateStreamName,
			StateSubjectPrefix:       cfg.StateSubjectPrefix,
			TaskResultsStreamName:    cfg.TaskResultsStreamName,
			TaskResultsSubjectPrefix: cfg.TaskResultsSubjectPrefix,
			ConfigKVBucketName:       cfg.ConfigKVBucketName,
			AuditLogRetention:        cfg.AuditLogRetention,
			AuditLogRetentionSet:     cfg.AuditLogRetentionSet,
			SessionExp:               cfg.SessionExp,
			JWTSecretStatic:          cfg.JWTSecret != "",
		})
		if err != nil {
			return nil, err
		}
	}

	// Pre-flight check: reject non-init tasks that write to local DuckDB before committing Postgres migration.
	if err := core.CheckTasksForPostgresLocalWrites(ctx, srcSQLite, duckDBFile, initSQL); err != nil {
		return nil, err
	}

	migrated, err := core.MigrateSQLiteToPostgres(ctx, pgDbx, srcSQLite, nodeID, logger)
	if err != nil {
		return nil, err
	}
	if migrated && natsComms != nil {
		// Keep NATS open for Stage 2 after core.New runs init-sql so pending NATS ingest messages
		// targeting remote DBs can be drained before writing the NATS migrated-to marker.
		keepCommsOpen = true
		return &pendingNATSToPostgresMigration{comms: *natsComms, configKV: configKV}, nil
	}
	if migrated && cfg.NatsServers != "" {
		logger.Warn("Migration to Postgres is complete; you can now remove --nats-servers from your configuration.")
	}
	return nil, nil
}

func finishAutoMigrateToPostgres(
	ctx context.Context,
	cfg Config,
	duckDBConnector *duckdb.Connector,
	duckdbSqlxDb *sqlx.DB,
	duckDBFile string,
	ingestConsumerName string,
	nodeID string,
	pending *pendingNATSToPostgresMigration,
	logger *slog.Logger,
) error {
	defer pending.comms.Close()

	if !cfg.NoIngest {
		rejectLocal := !util.IsRemoteDuckDBDSN(duckDBFile)
		if err := ingest.DrainPendingNATSWithOptions(ctx, pending.comms.Conn, cfg.IngestSubjectPrefix, cfg.IngestStreamName, ingestConsumerName, duckDBConnector, duckdbSqlxDb, logger.WithGroup("ingest"), rejectLocal, cfg.PostgresSchema); err != nil {
			return fmt.Errorf("failed to drain pending NATS ingest messages for Postgres migration: %w", err)
		}
	}

	if pending.configKV != nil {
		if err := core.WriteNATSMigratedMarker(ctx, pending.configKV, core.StateBackendPostgres, nodeID, logger); err != nil {
			logger.Error("Postgres migration committed, but failed to write migrated-to marker in NATS ConfigKV; do not restart Shaper in NATS mode against this NATS store — remove NATS data or streams to prevent split-brain", slog.Any("error", err))
		}
	}
	if cfg.NatsServers != "" {
		logger.Warn("Migration to Postgres is complete; you can now remove --nats-servers from your configuration.")
	}
	return nil
}

func getExecutableModTime() (time.Time, error) {
	ex, err := os.Executable()
	if err != nil {
		return time.Time{}, err
	}
	stat, err := os.Stat(ex)
	return stat.ModTime(), err
}

// Node ID is a CUID2 and it's stored in the given file.
// Binding the Node ID to the local file system means it resets when the file system is reset.
// This works well together with Docker containers.
func getOrGenerateNodeID(dataDir, nameFile, defaultFileName string) string {
	fileName := nameFile
	if fileName == "" {
		fileName = filepath.Join(dataDir, defaultFileName)
	}
	name := ""
	if _, err := os.Stat(fileName); err == nil {
		content, err := os.ReadFile(fileName)
		if err != nil {
			fmt.Printf("Failed to read node ID file %s: %v\n", fileName, err)
			os.Exit(1)
		}
		name = strings.TrimSpace(string(content))
	} else {
		name = cuid2.Generate()
		err := os.WriteFile(fileName, []byte(name), 0644)
		if err != nil {
			fmt.Printf("Failed to write node ID file %s: %v\n", fileName, err)
			os.Exit(1)
		}
	}
	return name
}

// Consumer name defaults to the Node ID with a prefix.
// Consumer names can also be read from a file to set them explicitly. This is for backwards compatibility from before the concept of Node IDs was introduced.
// Binding consumer names to the local file system means they reset when the file system is reset.
// This works well together with Docker containers.
func getOrGenerateConsumerName(dataDir, nameFile, defaultFileName, prefix, nodeID string) string {
	fileName := nameFile
	if fileName == "" {
		fileName = filepath.Join(dataDir, defaultFileName)
	}
	name := ""
	if _, err := os.Stat(fileName); err == nil {
		content, err := os.ReadFile(fileName)
		if err != nil {
			fmt.Printf("Failed to read consumer name file %s: %v\n", fileName, err)
			os.Exit(1)
		}
		name = strings.TrimSpace(string(content))
	} else {
		name = prefix + nodeID
	}
	return name
}
