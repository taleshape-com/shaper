// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"shaper/server/util"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jmoiron/sqlx"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	CONFIG_KEY_JWT_SECRET  = "jwt-secret"
	CONFIG_KEY_SETUP_CLAIM = "setup-claim"
	DefaultThumbnailTTL    = 24 * time.Hour
)

type appRuntime struct {
	duckDBInitMu       sync.Mutex
	lazyDuckDB         *sqlx.DB
	lazyInternalDBName string
	taskTimersMu       sync.Mutex
	sqliteWriteMu      sync.Mutex
	jwtSecretMu        sync.RWMutex
	jwtSecret          []byte
	jwtSecretSet       bool
	loginRequired      atomic.Bool
	loginCheckMu       sync.Mutex
	bgCtx              context.Context
	bgCancel           context.CancelFunc
	bgWG               sync.WaitGroup
	initTasksMu        sync.Mutex
	initTasksSeen      map[string][32]byte
	jwtReloadMu        sync.Mutex
	lastJWTReload      time.Time
	pgConnCfg          *pgx.ConnConfig
}

// fallbackRuntimes provides race-free runtime state for App literals constructed directly in tests
// without calling core.New(), while keeping App free of sync/atomic.noCopy fields so value copies pass go vet.
var fallbackRuntimes sync.Map

func (app *App) rt() *appRuntime {
	if app.runtime != nil {
		return app.runtime
	}
	if v, ok := fallbackRuntimes.Load(app); ok {
		return v.(*appRuntime)
	}
	v, _ := fallbackRuntimes.LoadOrStore(app, &appRuntime{})
	return v.(*appRuntime)
}

// GetJWTSecret returns an immutable copy of the current JWT signing secret in a race-free way.
func (app *App) GetJWTSecret() []byte {
	if app == nil {
		return nil
	}
	rt := app.rt()
	rt.jwtSecretMu.RLock()
	if rt.jwtSecretSet {
		s := rt.jwtSecret
		rt.jwtSecretMu.RUnlock()
		return s
	}
	rt.jwtSecretMu.RUnlock()
	return app.JWTSecret
}

// SetJWTSecret atomically replaces the active JWT signing secret.
func (app *App) SetJWTSecret(secret []byte) {
	if app == nil {
		return
	}
	cp := make([]byte, len(secret))
	copy(cp, secret)
	rt := app.rt()
	rt.jwtSecretMu.Lock()
	rt.jwtSecret = cp
	rt.jwtSecretSet = true
	rt.jwtSecretMu.Unlock()
}

// GetJWTSigningKey synchronizes login state (fail-closed) and returns the HS256 signing key.
// It returns an error if authentication is required and no non-empty JWT secret is loaded.
func (app *App) GetJWTSigningKey(ctx context.Context) ([]byte, error) {
	loginRequired := app.SyncLoginRequired(ctx)
	secret := app.GetJWTSecret()
	if loginRequired && len(secret) == 0 {
		return nil, fmt.Errorf("JWT signing secret is not available")
	}
	return secret, nil
}

// IsLoginRequired returns whether authentication is currently enabled (race-free).
func (app *App) IsLoginRequired() bool {
	if app == nil {
		return false
	}
	return app.rt().loginRequired.Load() || app.LoginRequired
}

// SetLoginRequired records whether authentication is enabled (race-free).
func (app *App) SetLoginRequired(v bool) {
	if app == nil {
		return
	}
	app.rt().loginRequired.Store(v)
}

// SetPostgresConnConfig stores the parsed pgx connection config (avoiding raw DSN retention on App).
func (app *App) SetPostgresConnConfig(cfg *pgx.ConnConfig) {
	if app == nil || cfg == nil {
		return
	}
	app.rt().pgConnCfg = cfg.Copy()
}

// GetInternalDBName returns the DuckDB catalog name in a race-free way.
func (app *App) GetInternalDBName() string {
	if app == nil {
		return ""
	}
	if app.InternalDBName != "" {
		return app.InternalDBName
	}
	rt := app.rt()
	rt.duckDBInitMu.Lock()
	name := rt.lazyInternalDBName
	rt.duckDBInitMu.Unlock()
	return name
}

type thumbnailInvalidator struct {
	fn        atomic.Pointer[func(string)]
	cleanupFn atomic.Pointer[func()]
}

// TODO: Rename App struct + file to Core to not confuse with apps data type
type App struct {
	Name                        string
	NodeID                      string
	Version                     string
	StateBackend                StateBackend
	PostgresSchema              string
	NoPostgresListen            bool
	AuditLogRetention           time.Duration
	AuditLogRetentionSet        bool
	Sqlite                      *sqlx.DB
	DuckDB                      *sqlx.DB
	DuckDBDSN                   string
	DuckDBExtDir                string
	DuckDBSecretDir             string
	AllowedDuckDBExtensions     []string
	NoDuckDBCommunityExtensions bool
	// BlockedDuckDBFunctions are additional functions dashboards may not call.
	BlockedDuckDBFunctions []string
	InitSQL                string
	Logger                 *slog.Logger
	LoginRequired          bool
	BasePath               string
	SSOLoginURL            string
	AdminEmail             string
	AdminPassword          string
	JWTSecret              []byte
	JWTSecretStatic        bool
	APIToken               string

	JWTExp                     time.Duration
	SessionExp                 time.Duration
	InviteExp                  time.Duration
	NoPublicSharing            bool
	NoPasswordProtectedSharing bool
	NoTasks                    bool
	NoEdit                     bool
	NoCustomSQL                bool
	NoAPIKeys                  bool
	NoIngest                   bool
	NoChromeSandbox            bool
	StateConsumeCtx            jetstream.ConsumeContext
	TaskConsumeCtx             jetstream.ConsumeContext
	TaskResultConsumeCtx       jetstream.ConsumeContext
	JetStream                  jetstream.JetStream
	ConfigKV                   jetstream.KeyValue
	TmpDashboardsKv            jetstream.KeyValue
	DownloadsKv                jetstream.KeyValue
	NATSConn                   *nats.Conn
	StateSubjectPrefix         string
	IngestSubjectPrefix        string
	StateStreamName            string
	StateStreamMaxAge          time.Duration
	StateConsumer              jetstream.Consumer
	ConfigKVBucketName         string
	TmpDashboardsKVBucketName  string
	TmpDashboardsTTL           time.Duration
	DownloadsKVBucketName      string
	DownloadsTTL               time.Duration
	TasksStreamName            string
	TasksSubjectPrefix         string
	TaskQueueConsumerName      string
	TaskResultsStreamName      string
	TaskResultsSubjectPrefix   string
	TaskResultsStreamMaxAge    time.Duration
	TaskBroadcastSubject       string
	TaskBroadcastSubscription  *nats.Subscription
	TaskTimers                 map[string]*time.Timer
	InternalDBName             string
	NoPgSessionVars            bool
	PgSessionVarsPrefix        string
	AllowedSQLFunctions        []string
	DirectIngest               func(ctx context.Context, tableName string, records []DirectIngestRecord) error
	QueryTimeout               time.Duration
	QueryMaxRows               int
	QueryMaxBytes              int64
	DashboardMaxBytes          int64
	DownloadTimeout            time.Duration
	DownloadMaxRows            int
	DownloadMaxBytes           int64
	ThumbnailCacheDir          string
	ThumbnailTTL               time.Duration
	thumbnailInvalidator       *thumbnailInvalidator
	tmpDashboardTracker        *tmpDashboardTracker

	runtime *appRuntime
}

var fallbackTmpDashboardTracker tmpDashboardTracker

func (app *App) getTmpDashboardTracker() *tmpDashboardTracker {
	if app != nil && app.tmpDashboardTracker != nil {
		return app.tmpDashboardTracker
	}
	return &fallbackTmpDashboardTracker
}

// SetOnDashboardThumbnailInvalidate registers a thread-safe callback invoked when a dashboard's
// cached thumbnail screenshot should be invalidated (e.g. deleted or made non-public).
// On App instances created directly as struct literals (outside core.New), call this during
// initialization before concurrent state handlers run.
func (app *App) SetOnDashboardThumbnailInvalidate(fn func(dashboardID string)) {
	if app == nil {
		return
	}
	if app.thumbnailInvalidator == nil {
		app.thumbnailInvalidator = &thumbnailInvalidator{}
	}
	if fn == nil {
		app.thumbnailInvalidator.fn.Store(nil)
		return
	}
	app.thumbnailInvalidator.fn.Store(&fn)
}

// InvalidateDashboardThumbnail invokes the registered thumbnail invalidation callback, if any.
func (app *App) InvalidateDashboardThumbnail(dashboardID string) {
	if app == nil || dashboardID == "" || app.thumbnailInvalidator == nil {
		return
	}
	if fnPtr := app.thumbnailInvalidator.fn.Load(); fnPtr != nil && *fnPtr != nil {
		(*fnPtr)(dashboardID)
	}
}

// SetOnDashboardThumbnailCleanup registers a thread-safe callback invoked periodically to sweep
// orphaned cached thumbnails on disk (for example on peer nodes in multi-node Postgres mode).
func (app *App) SetOnDashboardThumbnailCleanup(fn func()) {
	if app == nil {
		return
	}
	if app.thumbnailInvalidator == nil {
		app.thumbnailInvalidator = &thumbnailInvalidator{}
	}
	if fn == nil {
		app.thumbnailInvalidator.cleanupFn.Store(nil)
		return
	}
	app.thumbnailInvalidator.cleanupFn.Store(&fn)
}

// CleanupDashboardThumbnails invokes the registered orphaned-thumbnail cleanup callback, if any.
func (app *App) CleanupDashboardThumbnails() {
	if app == nil || app.thumbnailInvalidator == nil {
		return
	}
	if fnPtr := app.thumbnailInvalidator.cleanupFn.Load(); fnPtr != nil && *fnPtr != nil {
		(*fnPtr)()
	}
}

func New(
	name string,
	nodeID string,
	version string,
	sqliteDbx *sqlx.DB,
	duckDbx *sqlx.DB,
	duckDBDSN string,
	duckDBExtDir string,
	duckDBSecretDir string,
	allowedDuckDBExtensions string,
	noDuckDBCommunityExtensions bool,
	initSQL string,
	deprecatedSchema string,
	logger *slog.Logger,
	baseURL string,
	jwtExp time.Duration,
	sessionExp time.Duration,
	inviteExp time.Duration,
	noPublicSharing bool,
	noPasswordProtectedSharing bool,
	noTasks bool,
	noEdit bool,
	noCustomSQL bool,
	noAPIKeys bool,
	noIngest bool,
	noChromeSandbox bool,
	ingestSubjectPrefix string,
	stateSubjectPrefix string,
	stateStreamName string,
	stateStreamMaxAge time.Duration,
	configKVBucketName string,
	tmpDashboardsKVBucketName string,
	tmpDashboardsTTL time.Duration,
	downloadsKVBucketName string,
	downloadsTTL time.Duration,
	tasksStreamName string,
	tasksSubjectPrefix string,
	taskQueueConsumerName string,
	taskResultsStreamName string,
	taskResultsSubjectPrefix string,
	taskResultsStreamMaxAge time.Duration,
	taskBroadcastSubject string,
	ssoLoginURL string,
	jwtSecret string,
	apiToken string,
	adminEmail string,
	adminPassword string,
	noPgSessionVars bool,
	pgSessionVarsPrefix string,
	allowedSQLFunctions string,
	blockedDuckDBFunctions string,
) (*App, error) {
	if adminEmail != "" && ssoLoginURL != "" {
		return nil, fmt.Errorf("cannot set admin-email and sso-login-url at the same time")
	}
	if (adminEmail != "") != (adminPassword != "") {
		return nil, fmt.Errorf("both admin-email and admin-password must be set")
	}
	if adminEmail != "" {
		addr, err := mail.ParseAddress(adminEmail)
		if err != nil || addr.Address != adminEmail {
			return nil, fmt.Errorf("admin-email must be a valid email address")
		}
	}
	if apiToken != "" {
		if strings.TrimSpace(apiToken) != apiToken {
			return nil, fmt.Errorf("api-token must not contain leading or trailing whitespace")
		}
		if len(apiToken) < MinAPITokenLength {
			return nil, fmt.Errorf("api-token must be at least %d characters long", MinAPITokenLength)
		}
		if ssoLoginURL == "" && (adminEmail == "" || adminPassword == "") {
			return nil, fmt.Errorf("api-token requires either sso-login-url or both admin-email and admin-password to be set")
		}
	}

	validPgPrefix, err := ValidatePgSessionVarsPrefix(pgSessionVarsPrefix)
	if err != nil {
		return nil, err
	}

	logger.Info("Setting up state database")
	if err := InitStateDB(sqliteDbx); err != nil {
		return nil, err
	}

	internalDBName := ""
	if duckDbx != nil {
		logger.Info("Setting up DuckDB")
		if util.IsMemoryDuckDBDSN(duckDBDSN) || IsPostgresDB(sqliteDbx) {
			if _, err := duckDbx.Exec("SET allow_persistent_secrets = false"); err != nil {
				return nil, fmt.Errorf("failed to disable persistent secrets: %w", err)
			}
		}
		var err error
		internalDBName, err = initDuckDB(duckDbx)
		if err != nil {
			return nil, err
		}

		if !util.IsMemoryDuckDBDSN(duckDBDSN) && !IsPostgresDB(sqliteDbx) {
			// TODO: Remove this once data is migrated for all active users
			logger.Info("Migrating data")
			if err := migrateSystemData(sqliteDbx, duckDbx, deprecatedSchema, logger); err != nil {
				return nil, err
			}
		}

		if initSQL != "" {
			logger.Info("Executing init-sql")
			varPrefix, _ := buildVarPrefixWithDBName(internalDBName, nil, nil)

			conn, err := duckDbx.Conn(context.Background())
			if err != nil {
				return nil, fmt.Errorf("failed to get connection for init-sql: %w", err)
			}
			defer conn.Close()

			getenv := &util.GetEnvFunc{}
			getenv.Enable()
			if err := duckdb.RegisterScalarUDF(conn, "getenv", getenv); err != nil {
				return nil, fmt.Errorf("failed to register getenv UDF: %w", err)
			}
			defer getenv.Disable()

			if _, err := conn.ExecContext(context.Background(), varPrefix+initSQL); err != nil {
				return nil, fmt.Errorf("failed to execute init-sql: %w", err)
			}
		}

		if !noPgSessionVars {
			if err := disablePgCtidScanIfAvailable(context.Background(), duckDbx); err != nil {
				return nil, fmt.Errorf("failed to configure PostgreSQL session variables: %w", err)
			}
		}

		if _, err := duckDbx.Exec("SET lock_configuration = true"); err != nil {
			return nil, fmt.Errorf("failed to lock DuckDB configuration: %w", err)
		}
	}

	loginRequired, err := isLoginRequired(sqliteDbx)
	if err != nil {
		return nil, err
	}
	if ssoLoginURL != "" || adminEmail != "" || apiToken != "" {
		loginRequired = true
	}
	if !loginRequired && ssoLoginURL == "" {
		logger.Warn("No users found. Authentication is disabled until first user is created. Make sure you don't expose sensitive data publicly.")
	}

	if noPublicSharing {
		logger.Info("Publicly sharing dashboards is disabled.")
	}
	if noPasswordProtectedSharing {
		logger.Info("Sharing dashboards protected with a password is disabled.")
	}
	if noTasks {
		logger.Info("Tasks functionality disabled.")
	}
	if noCustomSQL {
		noEdit = true
		logger.Info("Running custom SQL disabled (editing also disabled).")
	} else if noEdit {
		logger.Info("Saving and editing via UI disabled.")
	}
	if noAPIKeys {
		logger.Info("API keys disabled.")
	}
	if noIngest {
		logger.Info("Data ingestion disabled.")
	}
	if apiToken != "" {
		logger.Info("Static API token configured (SHAPER_API_TOKEN). Login is required.")
	}
	if noChromeSandbox {
		logger.Info("Chrome sandbox disabled for PDF/PNG generation.")
	}
	if noDuckDBCommunityExtensions {
		logger.Info("DuckDB community extensions disabled.")
	}
	if noPgSessionVars {
		logger.Info("Automatic PostgreSQL session variable propagation disabled.")
	}
	var allowedExts []string
	if allowedDuckDBExtensions != "" {
		for _, ext := range strings.Split(allowedDuckDBExtensions, ",") {
			trimmed := strings.ToLower(strings.TrimSpace(ext))
			if trimmed != "" {
				allowedExts = append(allowedExts, trimmed)
			}
		}
		logger.Info("DuckDB allowed extensions configured", slog.Any("extensions", allowedExts))
	}
	var allowedSQLFuncs []string
	if allowedSQLFunctions != "" {
		for _, fn := range strings.Split(allowedSQLFunctions, ",") {
			trimmed := strings.ToLower(strings.TrimSpace(fn))
			if trimmed != "" {
				allowedSQLFuncs = append(allowedSQLFuncs, trimmed)
			}
		}
		if len(allowedSQLFuncs) > 0 {
			logger.Warn("DEPRECATED: --allowed-sql-functions is set; allowing blocked SQL functions weakens dashboard SQL validation and will be removed in a future release", slog.Any("functions", allowedSQLFuncs))
		}
	}
	blockedSQLFuncs, err := ParseBlockedDuckDBFunctions(blockedDuckDBFunctions)
	if err != nil {
		return nil, fmt.Errorf("invalid --blocked-duckdb-functions: %w", err)
	}
	if len(blockedSQLFuncs) > 0 {
		logger.Info("Blocked DuckDB functions configured", slog.Any("functions", blockedSQLFuncs))
	}

	app := &App{
		Name:                        name,
		NodeID:                      nodeID,
		Version:                     version,
		Sqlite:                      sqliteDbx,
		DuckDB:                      duckDbx,
		DuckDBDSN:                   duckDBDSN,
		DuckDBExtDir:                duckDBExtDir,
		DuckDBSecretDir:             duckDBSecretDir,
		AllowedDuckDBExtensions:     allowedExts,
		NoDuckDBCommunityExtensions: noDuckDBCommunityExtensions,
		BlockedDuckDBFunctions:      blockedSQLFuncs,
		InitSQL:                     initSQL,
		Logger:                      logger,
		LoginRequired:               loginRequired,
		BasePath:                    baseURL,
		SSOLoginURL:                 ssoLoginURL,
		AdminEmail:                  adminEmail,
		AdminPassword:               adminPassword,
		JWTSecret:                   []byte(jwtSecret),
		JWTSecretStatic:             jwtSecret != "",
		APIToken:                    apiToken,
		JWTExp:                      jwtExp,
		SessionExp:                  sessionExp,
		InviteExp:                   inviteExp,
		NoPublicSharing:             noPublicSharing,
		NoPasswordProtectedSharing:  noPasswordProtectedSharing,
		NoTasks:                     noTasks,
		NoEdit:                      noEdit,
		NoCustomSQL:                 noCustomSQL,
		NoAPIKeys:                   noAPIKeys,
		NoIngest:                    noIngest,
		NoChromeSandbox:             noChromeSandbox,
		IngestSubjectPrefix:         ingestSubjectPrefix,
		StateSubjectPrefix:          stateSubjectPrefix,
		StateStreamName:             stateStreamName,
		StateStreamMaxAge:           stateStreamMaxAge,
		ConfigKVBucketName:          configKVBucketName,
		TmpDashboardsKVBucketName:   tmpDashboardsKVBucketName,
		TmpDashboardsTTL:            tmpDashboardsTTL,
		DownloadsKVBucketName:       downloadsKVBucketName,
		DownloadsTTL:                downloadsTTL,
		TasksStreamName:             tasksStreamName,
		TasksSubjectPrefix:          tasksSubjectPrefix,
		TaskQueueConsumerName:       taskQueueConsumerName,
		TaskResultsStreamName:       taskResultsStreamName,
		TaskResultsSubjectPrefix:    taskResultsSubjectPrefix,
		TaskResultsStreamMaxAge:     taskResultsStreamMaxAge,
		TaskBroadcastSubject:        taskBroadcastSubject,
		TaskTimers:                  make(map[string]*time.Timer),
		InternalDBName:              internalDBName,
		NoPgSessionVars:             noPgSessionVars,
		PgSessionVarsPrefix:         validPgPrefix,
		AllowedSQLFunctions:         allowedSQLFuncs,
		ThumbnailTTL:                DefaultThumbnailTTL,
		thumbnailInvalidator:        &thumbnailInvalidator{},
		tmpDashboardTracker:         &tmpDashboardTracker{},
	}
	rt := &appRuntime{}
	rt.loginRequired.Store(loginRequired)
	if jwtSecret != "" {
		rt.jwtSecret = []byte(jwtSecret)
		rt.jwtSecretSet = true
	}
	app.runtime = rt
	return app, nil
}

const dashboardPathKey contextKey = "dashboardPath"

func (app *App) IsNATSMode() bool {
	return app == nil || app.StateBackend == "" || app.StateBackend == StateBackendNATS
}

func (app *App) IsPostgres() bool {
	return app != nil && app.StateBackend == StateBackendPostgres
}

func (app *App) IsDirectDB() bool {
	return app != nil && (app.StateBackend == StateBackendSQLite || app.StateBackend == StateBackendPostgres)
}

// IsRemoteDuckDBDSN reports whether dsn points to a remote DuckDB service (such as MotherDuck)
// rather than a local file or :memory:. Explicitly excludes local file:// URIs and local DuckLake files.
func IsRemoteDuckDBDSN(dsn string) bool {
	return util.IsRemoteDuckDBDSN(dsn)
}

func (app *App) GetDuckDB(ctx context.Context) (*sqlx.DB, func(), error) {
	if app.DuckDB != nil {
		return app.DuckDB, func() {}, nil
	}
	if !util.IsMemoryDuckDBDSN(app.DuckDBDSN) {
		return nil, nil, fmt.Errorf("DuckDB is not initialized")
	}

	// Lazy single shared :memory: initialization for unit tests that construct App without calling New.
	rt := app.rt()
	rt.duckDBInitMu.Lock()
	defer rt.duckDBInitMu.Unlock()
	if rt.lazyDuckDB != nil {
		return rt.lazyDuckDB, func() {}, nil
	}

	connector, err := duckdb.NewConnector(":memory:", nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create DuckDB connector: %w", err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxIdleConns(0)
	dbx := sqlx.NewDb(db, "duckdb")

	// Always disable persistent secrets for in-memory mode to ensure isolation from central secret store
	if _, err := dbx.Exec("SET allow_persistent_secrets = false"); err != nil {
		_ = dbx.Close()
		return nil, nil, fmt.Errorf("failed to disable persistent secrets: %w", err)
	}
	if app.DuckDBExtDir != "" {
		if _, err := dbx.Exec("SET extension_directory = ?", app.DuckDBExtDir); err != nil {
			_ = dbx.Close()
			return nil, nil, fmt.Errorf("failed to set DuckDB extension directory: %w", err)
		}
	}
	if app.NoDuckDBCommunityExtensions {
		if _, err := dbx.Exec("SET allow_community_extensions = false"); err != nil {
			_ = dbx.Close()
			return nil, nil, fmt.Errorf("failed to disable DuckDB community extensions: %w", err)
		}
	}
	if len(app.AllowedDuckDBExtensions) > 0 {
		if _, err := dbx.Exec("SET autoinstall_known_extensions = false"); err != nil {
			_ = dbx.Close()
			return nil, nil, fmt.Errorf("failed to disable DuckDB extension autoinstall: %w", err)
		}
		if _, err := dbx.Exec("SET autoload_known_extensions = false"); err != nil {
			_ = dbx.Close()
			return nil, nil, fmt.Errorf("failed to disable DuckDB extension autoload: %w", err)
		}
	}
	dbName, err := initDuckDB(dbx)
	if err != nil {
		_ = dbx.Close()
		return nil, nil, fmt.Errorf("failed to initialize DuckDB: %w", err)
	}
	rt.lazyInternalDBName = dbName

	if app.InitSQL != "" {
		varPrefix, _ := buildVarPrefixWithDBName(dbName, nil, nil)
		conn, err := dbx.Conn(ctx)
		if err != nil {
			unregisterBudgetUDFForDB(dbx)
			_ = dbx.Close()
			return nil, nil, fmt.Errorf("failed to get connection for init-sql: %w", err)
		}
		getenv := &util.GetEnvFunc{}
		getenv.Enable()
		if err := duckdb.RegisterScalarUDF(conn, "getenv", getenv); err != nil {
			_ = conn.Close()
			unregisterBudgetUDFForDB(dbx)
			_ = dbx.Close()
			return nil, nil, fmt.Errorf("failed to register getenv UDF: %w", err)
		}
		_, execErr := conn.ExecContext(ctx, varPrefix+app.InitSQL)
		getenv.Disable()
		_ = conn.Close()
		if execErr != nil {
			unregisterBudgetUDFForDB(dbx)
			_ = dbx.Close()
			return nil, nil, fmt.Errorf("failed to execute init-sql: %w", execErr)
		}
	}

	if !app.NoPgSessionVars {
		if err := disablePgCtidScanIfAvailable(ctx, dbx); err != nil {
			unregisterBudgetUDFForDB(dbx)
			_ = dbx.Close()
			return nil, nil, fmt.Errorf("failed to configure PostgreSQL session variables: %w", err)
		}
	}
	if _, err := dbx.Exec("SET lock_configuration = true"); err != nil {
		unregisterBudgetUDFForDB(dbx)
		_ = dbx.Close()
		return nil, nil, fmt.Errorf("failed to lock configuration: %w", err)
	}

	rt.lazyDuckDB = dbx
	return rt.lazyDuckDB, func() {}, nil
}

func (app *App) Init(nc *nats.Conn) error {
	app.NATSConn = nc
	js, err := jetstream.New(nc)
	app.JetStream = js
	if err != nil {
		return fmt.Errorf("failed to create jetstream: %w", err)
	}

	// Create stream and consumer
	if err := app.setupStreamAndConsumer(); err != nil {
		return fmt.Errorf("failed to setup streams and consumers: %w", err)
	}

	if !app.IsLoginRequired() {
		loginRequired, err := isLoginRequired(app.Sqlite)
		if err != nil {
			return fmt.Errorf("failed to re-check login requirement after stream replay: %w", err)
		}
		app.SetLoginRequired(loginRequired)
	}
	app.LoginRequired = app.IsLoginRequired()

	if err := LoadJWTSecret(app); err != nil {
		return fmt.Errorf("failed to load JWT secret: %w", err)
	}

	if app.AdminEmail != "" && app.AdminPassword != "" {
		_, err := CreateAdminUser(app, context.Background(), app.AdminEmail, app.AdminPassword, "")
		if err != nil {
			if !errors.Is(err, ErrUserSetupCompleted) {
				return fmt.Errorf("failed to create initial admin user: %w", err)
			}
			logIgnoredAdminFlags(app, context.Background())
		} else {
			app.Logger.Info("Created initial admin user", slog.String("email", app.AdminEmail))
		}
	}

	if !app.NoTasks {
		if err := scheduleExistingTasks(app, context.Background()); err != nil {
			return fmt.Errorf("failed to schedule existing tasks: %w", err)
		}
		app.Logger.Info("Loaded scheduled tasks")
	}

	return nil
}

// TODO: allow setting MaxMsg, MaxBytes per stream
func (app *App) setupStreamAndConsumer() error {
	initCtx, initCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer initCancel()

	// All app changes go through state stream. Think event sourcing.
	stream, err := app.JetStream.CreateOrUpdateStream(initCtx, jetstream.StreamConfig{
		Name:     app.StateStreamName,
		Subjects: []string{app.StateSubjectPrefix + ">"},
		Storage:  jetstream.FileStorage,
		MaxAge:   app.StateStreamMaxAge,
	})
	if err != nil {
		return fmt.Errorf("failed to create or update state stream: %w", err)
	}

	startSeq, err := getConsumerStartSeq(initCtx, app, INTERNAL_STATE_CONSUMER_NAME)
	if err != nil {
		return fmt.Errorf("failed to get state consumer start sequence: %w", err)
	}
	streamState := stream.CachedInfo().State
	// If NATS has less data than seq in DB we only process new messages in NATS.
	// This likely means we restored a snapshot with empty NATS.
	consumerCfg := jetstream.OrderedConsumerConfig{}
	var targetSeq uint64
	if streamState.Msgs > 0 && startSeq <= streamState.LastSeq {
		consumerCfg.DeliverPolicy = jetstream.DeliverByStartSequencePolicy
		consumerCfg.OptStartSeq = startSeq
		targetSeq = streamState.LastSeq
	} else {
		consumerCfg.DeliverPolicy = jetstream.DeliverNewPolicy
	}
	stateConsumer, err := stream.OrderedConsumer(initCtx, consumerCfg)
	if err != nil {
		return fmt.Errorf("failed to create or update state consumer: %w", err)
	}
	app.StateConsumer = stateConsumer

	// For now only the JWT secret is stored in NATS KV. It fits the persistence model nicely since it's fine if it resets.
	configKV, err := app.JetStream.CreateOrUpdateKeyValue(initCtx, jetstream.KeyValueConfig{
		Bucket: app.ConfigKVBucketName,
	})
	if err != nil {
		return fmt.Errorf("failed to create or update config KV: %w", err)
	}
	if err := CheckNATSMigrated(initCtx, configKV); err != nil {
		return err
	}
	app.ConfigKV = configKV

	tmpDashboardsKV, err := app.JetStream.CreateOrUpdateKeyValue(initCtx, jetstream.KeyValueConfig{
		Bucket:       app.TmpDashboardsKVBucketName,
		TTL:          app.TmpDashboardsTTL,
		MaxBytes:     256 * 1024 * 1024,        // 256 MiB total cap for temporary dashboards
		MaxValueSize: MaxTmpDashboardValueSize, // 2 MiB max per temporary dashboard
	})
	if err != nil {
		return fmt.Errorf("failed to create or update temporary dashboards KV: %w", err)
	}
	app.TmpDashboardsKv = tmpDashboardsKV

	downloadsKV, err := app.JetStream.CreateOrUpdateKeyValue(initCtx, jetstream.KeyValueConfig{
		Bucket: app.DownloadsKVBucketName,
		TTL:    app.DownloadsTTL,
	})
	if err != nil {
		return fmt.Errorf("failed to create or update downloads KV: %w", err)
	}
	app.DownloadsKv = downloadsKV

	if !app.NoTasks {
		if !app.NoEdit && !app.NoCustomSQL {
			taskBroadcastSub, err := app.NATSConn.Subscribe(app.TaskBroadcastSubject, app.HandleTaskBroadcast)
			if err != nil {
				return fmt.Errorf("failed to subscribe to task broadcast: %w", err)
			}
			app.TaskBroadcastSubscription = taskBroadcastSub
		}

		// Task run results are published to all nodes in the cluster via this stream to ensure all nodes have task state in the database and schedule tasks.
		// We are not using the state stream for results since task results have different persistence requirements. Task results potentitally happen more frequently than state changes, but they do not need to be retained after each node processed them.
		taskResultsStream, err := app.JetStream.CreateOrUpdateStream(initCtx, jetstream.StreamConfig{
			Name:              app.TaskResultsStreamName,
			Subjects:          []string{app.TaskResultsSubjectPrefix + ">"},
			Storage:           jetstream.FileStorage,
			MaxAge:            app.TaskResultsStreamMaxAge,
			MaxMsgsPerSubject: 1,
		})
		if err != nil {
			return fmt.Errorf("failed to create or update task results stream: %w", err)
		}
		taskResultStatSeq, err := getConsumerStartSeq(initCtx, app, INTERNAL_TASK_RESULTS_CONSUMER_NAME)
		if err != nil {
			return fmt.Errorf("failed to get task result consumer start sequence: %w", err)
		}
		consumerCfg := jetstream.OrderedConsumerConfig{}
		if taskResultStatSeq <= taskResultsStream.CachedInfo().State.LastSeq {
			consumerCfg.DeliverPolicy = jetstream.DeliverByStartSequencePolicy
			consumerCfg.OptStartSeq = taskResultStatSeq
		} else {
			consumerCfg.DeliverPolicy = jetstream.DeliverNewPolicy
		}
		taskResultConsumer, err := taskResultsStream.OrderedConsumer(initCtx, consumerCfg)
		if err != nil {
			return fmt.Errorf("failed to create or update task result consumer: %w", err)
		}
		taskResultConsumeCtx, err := taskResultConsumer.Consume(app.HandleTaskResult)
		if err != nil {
			return fmt.Errorf("failed to consume task results: %w", err)
		}
		app.TaskResultConsumeCtx = taskResultConsumeCtx

		// Task invocations are coordinate via this NATS work queue stream to ensure that tasks only run on one node in a Shaper cluster.
		tasksStream, err := app.JetStream.CreateOrUpdateStream(initCtx, jetstream.StreamConfig{
			Name:                 app.TasksStreamName,
			Subjects:             []string{app.TasksSubjectPrefix + ">"},
			Storage:              jetstream.FileStorage,
			DiscardNewPerSubject: true,
			Discard:              jetstream.DiscardNew,
			MaxMsgsPerSubject:    1,
			Retention:            jetstream.WorkQueuePolicy,
		})
		if err != nil {
			return fmt.Errorf("failed to create or update tasks stream: %w", err)
		}
		taskConsumer, err := tasksStream.CreateOrUpdateConsumer(initCtx, jetstream.ConsumerConfig{
			Durable: app.TaskQueueConsumerName,
		})
		if err != nil {
			return fmt.Errorf("failed to create or update task consumer: %w", err)
		}
		taskConsumeCtx, err := taskConsumer.Consume(app.HandleTask, jetstream.PullMaxMessages(1))
		if err != nil {
			return fmt.Errorf("failed to consume tasks: %w", err)
		}
		app.TaskConsumeCtx = taskConsumeCtx
	}

	var catchUpDone chan struct{}
	var progressCh chan struct{}
	if targetSeq > 0 {
		if info := stateConsumer.CachedInfo(); info == nil || info.NumPending > 0 {
			catchUpDone = make(chan struct{})
			progressCh = make(chan struct{}, 1)
		}
	}

	var catchUpOnce sync.Once
	stateHandler := func(msg jetstream.Msg) {
		app.HandleState(msg)
		if catchUpDone != nil {
			select {
			case progressCh <- struct{}{}:
			default:
			}
			if meta, err := msg.Metadata(); err == nil && meta.Sequence.Stream >= targetSeq {
				catchUpOnce.Do(func() {
					close(catchUpDone)
				})
			}
		}
	}

	stateConsumeCtx, err := stateConsumer.Consume(stateHandler)
	if err != nil {
		return fmt.Errorf("failed to consume state: %w", err)
	}
	app.StateConsumeCtx = stateConsumeCtx

	if catchUpDone != nil {
		app.Logger.Info("Waiting for state DB to catch up with NATS",
			slog.Uint64("start_seq", startSeq),
			slog.Uint64("target_seq", targetSeq),
		)
		const catchUpIdleTimeout = 30 * time.Second
		timer := time.NewTimer(catchUpIdleTimeout)
		defer timer.Stop()
		for {
			select {
			case <-catchUpDone:
				app.Logger.Info("State DB caught up with NATS", slog.Uint64("target_seq", targetSeq))
				return nil
			case <-progressCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(catchUpIdleTimeout)
			case <-timer.C:
				checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
				info, infoErr := stateConsumer.Info(checkCtx)
				checkCancel()
				if infoErr == nil && info.NumPending == 0 {
					app.Logger.Info("State DB caught up with NATS (no pending messages)", slog.Uint64("target_seq", targetSeq))
					return nil
				}
				stateConsumeCtx.Stop()
				app.StateConsumeCtx = nil
				return fmt.Errorf("timed out waiting for state DB to catch up with NATS (target seq %d)", targetSeq)
			}
		}
	}

	return nil
}

func (app *App) Close() {
	var rt *appRuntime
	if app.runtime != nil {
		rt = app.runtime
	} else if v, ok := fallbackRuntimes.LoadAndDelete(app); ok {
		rt = v.(*appRuntime)
	}
	// 1. Stop any NATS-mode local task timers first so no new publishes/runs fire during shutdown.
	if rt != nil {
		rt.taskTimersMu.Lock()
		for id, timer := range app.TaskTimers {
			if timer != nil {
				timer.Stop()
			}
			delete(app.TaskTimers, id)
		}
		rt.taskTimersMu.Unlock()
	}
	// 2. Drain NATS consumers/subscriptions BEFORE waiting on background goroutines and closing DuckDB,
	//    so in-flight message handlers finish cleanly and cannot spawn work after bgWG.Wait().
	if app.StateConsumeCtx != nil {
		app.StateConsumeCtx.Drain()
		<-app.StateConsumeCtx.Closed()
	}
	if app.TaskConsumeCtx != nil {
		app.TaskConsumeCtx.Drain()
		<-app.TaskConsumeCtx.Closed()
	}
	if app.TaskResultConsumeCtx != nil {
		app.TaskResultConsumeCtx.Drain()
		<-app.TaskResultConsumeCtx.Closed()
	}
	if app.TaskBroadcastSubscription != nil {
		_ = app.TaskBroadcastSubscription.Unsubscribe()
	}
	// 3. Cancel direct-mode workers (if started), unconditionally wait for all background goroutines
	//    (including async init tasks in NATS mode), and finally close lazyDuckDB.
	if rt != nil {
		if rt.bgCancel != nil {
			rt.bgCancel()
		}
		rt.bgWG.Wait()
		rt.duckDBInitMu.Lock()
		if rt.lazyDuckDB != nil {
			unregisterBudgetUDFForDB(rt.lazyDuckDB)
			_ = rt.lazyDuckDB.Close()
			rt.lazyDuckDB = nil
		}
		rt.duckDBInitMu.Unlock()
	}
}

func isLoginRequired(sdb *sqlx.DB) (bool, error) {
	return isLoginRequiredContext(context.Background(), sdb)
}

func isLoginRequiredContext(ctx context.Context, sdb *sqlx.DB) (bool, error) {
	var count int
	err := sdb.GetContext(ctx, &count, `
		SELECT count(*)
		FROM users
	`)
	return count > 0, err
}

// TODO: This init costs us 27ms on startup. No need to recreate types and func ever time
func initDuckDB(duckDbx *sqlx.DB) (string, error) {
	var name string
	if err := duckDbx.Get(&name, "SELECT current_database()"); err != nil {
		return "", err
	}
	// Create custom types
	for _, t := range dbTypes {
		if err := createType(duckDbx, t.Name, t.Definition); err != nil {
			return "", fmt.Errorf("failed to create custom type %s: %w", t.Name, err)
		}
	}
	if err := createBoxlotFunction(duckDbx); err != nil {
		return "", fmt.Errorf("failed to create BOXPLOT function: %w", err)
	}
	ensureBudgetUDFForDB(context.Background(), duckDbx)
	return name, nil
}

// buildVarPrefix prepends session state like search_path and variables to SQL queries.
func buildVarPrefix(app *App, singleVars map[string]string, multiVars map[string][]string) (string, string) {
	dbName := ""
	if app != nil {
		dbName = app.GetInternalDBName()
	}
	return buildVarPrefixWithDBName(dbName, singleVars, multiVars)
}

func buildVarPrefixWithDBName(dbName string, singleVars map[string]string, multiVars map[string][]string) (string, string) {
	varPrefix := strings.Builder{}
	varCleanup := strings.Builder{}

	if dbName != "" {
		varPrefix.WriteString(fmt.Sprintf("SET search_path = 'main,\"%s\".main,system';\n", util.EscapeSQLIdentifier(dbName)))
	}

	vPrefix, vCleanup := buildVariablesPrefix(singleVars, multiVars)
	varPrefix.WriteString(vPrefix)
	varCleanup.WriteString(vCleanup)

	return varPrefix.String(), varCleanup.String()
}

func buildVarPrefixNoSearchPath(app *App, singleVars map[string]string, multiVars map[string][]string) (string, string) {
	return buildVariablesPrefix(singleVars, multiVars)
}

func buildVariablesPrefix(singleVars map[string]string, multiVars map[string][]string) (string, string) {
	varPrefix := strings.Builder{}
	varCleanup := strings.Builder{}

	for k, v := range singleVars {
		if !util.IsValidVariableName(k) {
			continue
		}
		varPrefix.WriteString(fmt.Sprintf("SET VARIABLE \"%s\" = %s;\n", util.EscapeSQLIdentifier(k), v))
		varCleanup.WriteString(fmt.Sprintf("RESET VARIABLE \"%s\";\n", util.EscapeSQLIdentifier(k)))
	}
	for k, v := range multiVars {
		if !util.IsValidVariableName(k) {
			continue
		}
		l := ""
		for i, p := range v {
			prefix := ", "
			if i == 0 {
				prefix = ""
			}
			l += fmt.Sprintf("%s'%s'", prefix, util.EscapeSQLString(p))
		}
		varPrefix.WriteString(fmt.Sprintf("SET VARIABLE \"%s\" = [%s]::VARCHAR[];\n", util.EscapeSQLIdentifier(k), l))
		varCleanup.WriteString(fmt.Sprintf("RESET VARIABLE \"%s\";\n", util.EscapeSQLIdentifier(k)))
	}
	return varPrefix.String(), varCleanup.String()
}

var builtinDuckDBExtensions = map[string]bool{
	"autocomplete":   true,
	"core_functions": true,
	"icu":            true,
	"jemalloc":       true,
	"json":           true,
	"parquet":        true,
}

func (app *App) IsExtensionAllowed(name string) bool {
	if app == nil || len(app.AllowedDuckDBExtensions) == 0 {
		return true
	}
	clean := strings.ToLower(strings.TrimSpace(name))
	if builtinDuckDBExtensions[clean] {
		return true
	}
	for _, allowed := range app.AllowedDuckDBExtensions {
		if strings.ToLower(strings.TrimSpace(allowed)) == clean {
			return true
		}
	}
	return false
}

func (app *App) IsSQLFunctionAllowed(name string) bool {
	if app == nil || len(app.AllowedSQLFunctions) == 0 {
		return false
	}
	clean := strings.ToLower(strings.TrimSpace(name))
	for _, allowed := range app.AllowedSQLFunctions {
		if strings.ToLower(strings.TrimSpace(allowed)) == clean {
			return true
		}
	}
	return false
}
