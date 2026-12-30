// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nrednav/cuid2"
)

const (
	dbSchedulerPollInterval = 1 * time.Second
	dbTaskLeaseDuration     = 60 * time.Second
	dbTaskLeaseRenewEvery   = 20 * time.Second
	dbCleanupInterval       = 10 * time.Minute
	pgListenRetryInterval   = 15 * time.Second
	dbMaxConcurrentTasks    = 4
	pgNotifyMinInterval     = 100 * time.Millisecond
	pgListenerCloseTimeout  = 2 * time.Second
	dbInitTaskSyncTimeout   = 2 * time.Minute
	// dbTaskErrorRetryDelay is how long to wait before retrying a task whose run failed with an error
	// before a schedule could be determined (e.g. backend validation or DB errors).
	dbTaskErrorRetryDelay = 5 * time.Minute
)

func (app *App) recordInitTaskSeen(taskID string, content string) {
	if app == nil {
		return
	}
	hash := sha256.Sum256([]byte(content))
	rt := app.rt()
	rt.initTasksMu.Lock()
	defer rt.initTasksMu.Unlock()
	if rt.initTasksSeen == nil {
		rt.initTasksSeen = make(map[string][32]byte)
	}
	rt.initTasksSeen[taskID] = hash
}

func (app *App) recordInitTaskSeenWithRollback(taskID string, content string) func() {
	if app == nil {
		return func() {}
	}
	hash := sha256.Sum256([]byte(content))
	rt := app.rt()
	rt.initTasksMu.Lock()
	if rt.initTasksSeen == nil {
		rt.initTasksSeen = make(map[string][32]byte)
	}
	prev, hadPrev := rt.initTasksSeen[taskID]
	rt.initTasksSeen[taskID] = hash
	rt.initTasksMu.Unlock()
	return func() {
		rt.initTasksMu.Lock()
		defer rt.initTasksMu.Unlock()
		if cur, ok := rt.initTasksSeen[taskID]; ok && cur == hash {
			if hadPrev {
				rt.initTasksSeen[taskID] = prev
			} else {
				delete(rt.initTasksSeen, taskID)
			}
		}
	}
}

func (app *App) recordInitTaskSeenIfUnchanged(taskID string, content string, hadPrev bool, expectedPrev [32]byte) {
	if app == nil {
		return
	}
	hash := sha256.Sum256([]byte(content))
	rt := app.rt()
	rt.initTasksMu.Lock()
	defer rt.initTasksMu.Unlock()
	if rt.initTasksSeen == nil {
		rt.initTasksSeen = make(map[string][32]byte)
	}
	cur, ok := rt.initTasksSeen[taskID]
	if hadPrev {
		if !ok || cur != expectedPrev {
			return
		}
	} else if ok {
		return
	}
	rt.initTasksSeen[taskID] = hash
}

func (app *App) forgetInitTaskSeen(taskID string) {
	if app == nil {
		return
	}
	rt := app.rt()
	rt.initTasksMu.Lock()
	defer rt.initTasksMu.Unlock()
	delete(rt.initTasksSeen, taskID)
}

func (app *App) backgroundContext() context.Context {
	rt := app.rt()
	if rt.bgCtx != nil {
		return rt.bgCtx
	}
	return context.Background()
}

// SyncLoginRequired returns whether authentication is required. Once true, it stays true.
// In Postgres mode, while false it checks the database so other nodes lock down immediately
// when the first user is created. Fails closed (returns true) on database errors.
func (app *App) SyncLoginRequired(ctx context.Context) bool {
	if app == nil {
		return false
	}
	if app.IsLoginRequired() {
		// Self-heal if login became required while JWT secret loading had a transient failure.
		if len(app.GetJWTSecret()) == 0 && app.Sqlite != nil {
			rt := app.rt()
			rt.loginCheckMu.Lock()
			if len(app.GetJWTSecret()) == 0 {
				if err := loadJWTSecretForce(app); err != nil && app.Logger != nil {
					app.Logger.Error("Failed to reload JWT secret while login is required", slog.Any("error", err))
				}
			}
			rt.loginCheckMu.Unlock()
		}
		return true
	}
	if !app.IsPostgres() || app.Sqlite == nil {
		return false
	}
	required, err := isLoginRequiredContext(ctx, app.Sqlite)
	if err != nil {
		if app.Logger != nil {
			app.Logger.Error("Failed to check login requirement from database; failing closed", slog.Any("error", err))
		}
		return true
	}
	if !required {
		return false
	}
	rt := app.rt()
	rt.loginCheckMu.Lock()
	defer rt.loginCheckMu.Unlock()
	if !app.IsLoginRequired() || len(app.GetJWTSecret()) == 0 {
		if err := loadJWTSecretForce(app); err != nil && app.Logger != nil {
			app.Logger.Error("Failed to load JWT secret after login became required", slog.Any("error", err))
		}
		app.SetLoginRequired(true)
	}
	return true
}

// InitDirect initializes the application in direct DB mode (--no-nats SQLite or --postgres)
// without starting or connecting to NATS.
func (app *App) InitDirect() error {
	ctx := context.Background()

	if !app.IsLoginRequired() {
		loginRequired, err := isLoginRequiredContext(ctx, app.Sqlite)
		if err != nil {
			return fmt.Errorf("failed to check login requirement: %w", err)
		}
		app.SetLoginRequired(loginRequired)
		app.LoginRequired = loginRequired
	}

	if err := LoadJWTSecret(app); err != nil {
		return fmt.Errorf("failed to load JWT secret: %w", err)
	}

	if app.AdminEmail != "" && app.AdminPassword != "" {
		_, err := CreateAdminUser(app, ctx, app.AdminEmail, app.AdminPassword, "")
		if err != nil {
			if !errors.Is(err, ErrUserSetupCompleted) {
				return fmt.Errorf("failed to create initial admin user: %w", err)
			}
			logIgnoredAdminFlags(app, ctx)
		} else {
			app.Logger.Info("Created initial admin user", slog.String("email", app.AdminEmail))
		}
	}

	if !app.NoTasks {
		scheduleUntrackedTasksDirect(app, ctx)
		if err := runStartupInitTasksDirect(app, ctx); err != nil {
			return fmt.Errorf("failed to run startup init tasks: %w", err)
		}
		app.Logger.Info("Loaded scheduled tasks")
	}

	app.startDirectBackgroundWorkers()
	return nil
}

// scheduleUntrackedTasksDirect computes and stores the schedule for tasks that have no task_runs row yet.
// This happens for tasks whose create/update events were replayed during a NATS migration drain
// (replay runs with NoTasks, so no schedule is computed). Tasks without a schedule get a placeholder
// row so they are not re-probed on every startup. Init tasks are only recorded here so
// runStartupInitTasksDirect executes them synchronously in deterministic folder/name order.
func scheduleUntrackedTasksDirect(app *App, ctx context.Context) {
	type untrackedTask struct {
		ID      string `db:"id"`
		Content string `db:"content"`
	}
	var tasks []untrackedTask
	err := app.Sqlite.SelectContext(ctx, &tasks, `
		SELECT a.id, a.content
		FROM apps a
		LEFT JOIN task_runs t ON t.task_id = a.id
		WHERE a.type = 'task' AND t.task_id IS NULL`)
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Failed to query untracked tasks", slog.Any("error", err))
		return
	}
	for _, t := range tasks {
		nextRunAt, scheduleType, err := getNextTaskRun(app, ctx, t.Content)
		if err != nil {
			app.Logger.WithGroup("tasks").Error("Error getting next run for untracked task", slog.String("task", t.ID), slog.Any("error", err))
			continue
		}
		if scheduleType == "" {
			scheduleType = "single"
		}
		var nextRunUTC *time.Time
		if scheduleType != "init" && nextRunAt != nil {
			u := nextRunAt.UTC()
			nextRunUTC = &u
		}
		if scheduleType == "init" || nextRunUTC != nil {
			app.Logger.WithGroup("tasks").Info("Scheduling previously untracked task", slog.String("task", t.ID), slog.String("type", scheduleType))
		}
		if !IsPostgresDB(app.Sqlite) {
			app.rt().sqliteWriteMu.Lock()
		}
		_, err = app.Sqlite.ExecContext(ctx,
			`INSERT INTO task_runs (task_id, next_run_at, next_run_type, locked_until, locked_by)
			 VALUES ($1, $2, $3, NULL, NULL)
			 ON CONFLICT(task_id) DO NOTHING`, t.ID, nextRunUTC, scheduleType)
		if !IsPostgresDB(app.Sqlite) {
			app.rt().sqliteWriteMu.Unlock()
		}
		if err != nil {
			app.Logger.WithGroup("tasks").Error("Error tracking untracked task", slog.String("task", t.ID), slog.Any("error", err))
		}
	}
}

type initTaskWithMeta struct {
	TaskID     string    `db:"task_id"`
	Content    string    `db:"content"`
	UpdatedAt  time.Time `db:"updated_at"`
	TaskName   string    `db:"task_name"`
	FolderPath string    `db:"folder_path"`
	Depth      int       `db:"depth"`
}

func queryInitTasksWithMeta(app *App, ctx context.Context) ([]initTaskWithMeta, error) {
	query := `WITH RECURSIVE folder_paths AS (
			SELECT id, name, CAST(name AS TEXT) as full_path, 0 as depth
			FROM folders
			WHERE parent_folder_id IS NULL
			UNION ALL
			SELECT f.id, f.name, fp.full_path || '/' || f.name, fp.depth + 1
			FROM folders f
			JOIN folder_paths fp ON f.parent_folder_id = fp.id
			WHERE fp.depth < 100
		)
		SELECT
			t.task_id,
			a.content,
			a.updated_at,
			a.name as task_name,
			COALESCE(fp.full_path, '') as folder_path,
			COALESCE(fp.depth, -1) as depth
		FROM task_runs t
		JOIN apps a ON a.id = t.task_id
		LEFT JOIN folder_paths fp ON fp.id = a.folder_id
		WHERE a.type = 'task' AND t.next_run_type = 'init'
		ORDER BY
			depth ASC,
			folder_path ASC,
			task_name ASC`
	var tasks []initTaskWithMeta
	err := app.Sqlite.SelectContext(ctx, &tasks, query)
	return tasks, err
}

func runStartupInitTasksDirect(app *App, ctx context.Context) error {
	tasks, err := queryInitTasksWithMeta(app, ctx)
	if err != nil {
		return err
	}
	taskCtx := ContextWithActor(ctx, &Actor{Type: ActorTask})
	for _, r := range tasks {
		app.Logger.WithGroup("tasks").Info("Running init task", slog.String("task", r.TaskID), slog.String("path", r.FolderPath+"/"+r.TaskName))
		runResult, err := RunTask(app, taskCtx, r.Content)
		if err != nil {
			app.Logger.WithGroup("tasks").Error("Error running init task", slog.String("task", r.TaskID), slog.Any("error", err))
		}
		var totalDuration time.Duration
		for _, qr := range runResult.Queries {
			totalDuration += time.Duration(qr.Duration) * time.Millisecond
		}
		trackTaskRun(app, taskCtx, TaskResultPayload{
			TaskID:        r.TaskID,
			StartedAt:     time.UnixMilli(runResult.StartedAt).UTC(),
			Success:       runResult.Success,
			TotalDuration: totalDuration,
			NextRunAt:     nil,
			NextRunType:   "init",
		})
		app.recordInitTaskSeen(r.TaskID, r.Content)
	}
	return nil
}

func (app *App) startDirectBackgroundWorkers() {
	rt := app.rt()
	bgCtx, cancel := context.WithCancel(context.Background())
	rt.bgCtx = bgCtx
	rt.bgCancel = cancel

	wakeCh := make(chan string, 16)
	taskWorkerSem := make(chan struct{}, dbMaxConcurrentTasks)
	initSyncSem := make(chan struct{}, 1)

	// Main polling loop: lightweight cross-node sync + dispatching due tasks to bounded workers.
	rt.bgWG.Add(1)
	go func() {
		defer rt.bgWG.Done()
		ticker := time.NewTicker(dbSchedulerPollInterval)
		defer ticker.Stop()

		var lastWake time.Time
		for {
			select {
			case <-bgCtx.Done():
				return
			case ev := <-wakeCh:
				// Coalesce bursts of NOTIFY messages so rapid writes cannot trigger query storms.
				if time.Since(lastWake) < pgNotifyMinInterval {
					timer := time.NewTimer(pgNotifyMinInterval - time.Since(lastWake))
					select {
					case <-bgCtx.Done():
						timer.Stop()
						return
					case <-timer.C:
					}
				}
				// Drain any queued notifications, preserving jwt_secret if present.
				for {
					select {
					case nextEv := <-wakeCh:
						if nextEv == pgNotifyJWTSecret {
							ev = nextEv
						}
					default:
						goto drained
					}
				}
			drained:
				lastWake = time.Now()
				app.handleDirectTick(bgCtx, ev, taskWorkerSem, initSyncSem)
			case <-ticker.C:
				lastWake = time.Now()
				app.handleDirectTick(bgCtx, "", taskWorkerSem, initSyncSem)
			}
		}
	}()

	// Optional Postgres LISTEN/NOTIFY loop for low-latency wakeups (polling remains the baseline).
	if app.IsPostgres() && !app.NoPostgresListen && rt.pgConnCfg != nil {
		rt.bgWG.Add(1)
		go func() {
			defer rt.bgWG.Done()
			app.runPostgresListener(bgCtx, wakeCh)
		}()
	}

	// Periodic cleanup of expired KV entries and old audit_log rows.
	rt.bgWG.Add(1)
	go func() {
		defer rt.bgWG.Done()
		ticker := time.NewTicker(dbCleanupInterval)
		defer ticker.Stop()
		for {
			select {
			case <-bgCtx.Done():
				return
			case <-ticker.C:
				app.runPeriodicCleanup(bgCtx)
			}
		}
	}()
}

func (app *App) runPeriodicCleanup(ctx context.Context) {
	func() {
		if !IsPostgresDB(app.Sqlite) {
			rt := app.rt()
			rt.sqliteWriteMu.Lock()
			defer rt.sqliteWriteMu.Unlock()
		}
		if _, err := CleanupExpiredKV(ctx, app.Sqlite); err != nil && app.Logger != nil {
			app.Logger.Warn("Failed to cleanup expired KV entries", slog.Any("error", err))
		}
		retention := app.AuditLogRetention
		if !app.AuditLogRetentionSet && retention == 0 {
			retention = DefaultAuditLogRetention
		}
		if retention > 0 {
			if _, err := CleanupExpiredAuditLog(ctx, app.Sqlite, retention); err != nil && app.Logger != nil {
				app.Logger.Warn("Failed to cleanup expired audit_log entries", slog.Any("error", err))
			}
		}
	}()
	// Sweep orphaned thumbnail cache files (covers multi-node Postgres peer nodes and --no-postgres-listen).
	app.CleanupDashboardThumbnails()
}

var errPostgresListenUnsupported = errors.New("postgres LISTEN is not persisted on this connection (transaction-mode pooler detected)")

func (app *App) runPostgresListener(ctx context.Context, wakeCh chan<- string) {
	for {
		if ctx.Err() != nil {
			return
		}
		err := app.listenOnce(ctx, wakeCh)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errPostgresListenUnsupported) {
			if app.Logger != nil {
				app.Logger.Info("Disabling Postgres LISTEN/NOTIFY (transaction-mode connection pooler detected); using polling instead. Pass --no-postgres-listen to skip this probe.")
			}
			return
		}
		if err != nil && app.Logger != nil {
			app.Logger.Debug("Postgres LISTEN loop disconnected, falling back to polling until reconnect", slog.Any("error", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pgListenRetryInterval):
		}
	}
}

func (app *App) listenOnce(ctx context.Context, wakeCh chan<- string) error {
	rt := app.rt()
	if rt.pgConnCfg == nil {
		return fmt.Errorf("postgres connection config is not set")
	}
	cfg := rt.pgConnCfg.Copy()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), pgListenerCloseTimeout)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()

	channel := pgNotifyChannelForSchema(app.PostgresSchema)
	if _, err := conn.Exec(ctx, `LISTEN `+channel); err != nil {
		return err
	}
	// Verify session-scoped LISTEN persists across round-trips; behind transaction-mode poolers
	// that rotate backend connections, stop using LISTEN and rely on polling instead.
	var listening bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_listening_channels() WHERE pg_listening_channels = $1)`, channel).Scan(&listening); err == nil && !listening {
		return errPostgresListenUnsupported
	}

	for {
		notification, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		if id, ok := strings.CutPrefix(notification.Payload, pgNotifyThumbnailPrefix); ok {
			app.InvalidateDashboardThumbnail(id)
			continue
		}
		select {
		case wakeCh <- notification.Payload:
		default:
		}
	}
}

func (app *App) handleDirectTick(ctx context.Context, notifyEvent string, taskWorkerSem chan struct{}, initSyncSem chan struct{}) {
	if app.IsPostgres() {
		if !app.IsLoginRequired() {
			app.SyncLoginRequired(ctx)
		}
		if !app.JWTSecretStatic && (notifyEvent == pgNotifyJWTSecret || app.shouldPollJWTSecret()) {
			if err := ReloadJWTSecretFromDB(app, ctx); err != nil && app.Logger != nil {
				app.Logger.Debug("Failed to reload JWT secret from DB", slog.Any("error", err))
			}
		}
		if notifyEvent == pgNotifyThumbnailCleanup {
			app.CleanupDashboardThumbnails()
		}
		if !app.NoTasks {
			// Run init-task sync asynchronously in a single-flight bounded goroutine so a slow
			// remote init task never stalls JWT secret reloads or due-task claiming.
			select {
			case initSyncSem <- struct{}{}:
				rt := app.rt()
				rt.bgWG.Add(1)
				go func() {
					defer rt.bgWG.Done()
					defer func() { <-initSyncSem }()
					syncCtx, cancel := context.WithTimeout(ctx, dbInitTaskSyncTimeout)
					defer cancel()
					app.syncUpdatedInitTasks(syncCtx)
				}()
			default:
			}
		}
	}

	if !app.NoTasks {
		app.drainDueTasksDirect(ctx, taskWorkerSem)
	}
}

func (app *App) shouldPollJWTSecret() bool {
	rt := app.rt()
	rt.jwtReloadMu.Lock()
	defer rt.jwtReloadMu.Unlock()
	if time.Since(rt.lastJWTReload) < 5*time.Second {
		return false
	}
	rt.lastJWTReload = time.Now()
	return true
}

// syncUpdatedInitTasks detects init tasks created or modified on other nodes (by content hash)
// and runs them locally.
func (app *App) syncUpdatedInitTasks(ctx context.Context) {
	tasks, err := queryInitTasksWithMeta(app, ctx)
	if err != nil {
		if app.Logger != nil {
			app.Logger.WithGroup("tasks").Debug("Failed to poll init tasks", slog.Any("error", err))
		}
		return
	}

	type pendingInitTask struct {
		meta     initTaskWithMeta
		hadPrev  bool
		prevHash [32]byte
	}
	currentIDs := make(map[string]bool, len(tasks))
	var toRun []pendingInitTask

	rt := app.rt()
	rt.initTasksMu.Lock()
	if rt.initTasksSeen == nil {
		rt.initTasksSeen = make(map[string][32]byte)
	}
	for _, t := range tasks {
		currentIDs[t.TaskID] = true
		contentHash := sha256.Sum256([]byte(t.Content))
		seenHash, ok := rt.initTasksSeen[t.TaskID]
		if !ok || seenHash != contentHash {
			toRun = append(toRun, pendingInitTask{meta: t, hadPrev: ok, prevHash: seenHash})
		}
	}
	for id := range rt.initTasksSeen {
		if !currentIDs[id] {
			delete(rt.initTasksSeen, id)
		}
	}
	rt.initTasksMu.Unlock()

	if len(toRun) == 0 {
		return
	}

	taskCtx := ContextWithActor(ctx, &Actor{Type: ActorTask})
	for _, item := range toRun {
		if taskCtx.Err() != nil {
			return
		}
		t := item.meta
		// Re-verify the updated content is still an init task before running it so a task
		// concurrently edited from init -> non-init cannot run with non-init SQL during the
		// brief window before task_runs.next_run_type is updated.
		_, schedType, err := getNextTaskRun(app, taskCtx, t.Content)
		if err != nil {
			if taskCtx.Err() != nil {
				return
			}
			if app.Logger != nil {
				app.Logger.WithGroup("tasks").Warn("Failed to verify updated init task schedule", slog.String("task", t.TaskID), slog.Any("error", err))
			}
			continue
		}
		if schedType != "init" {
			app.forgetInitTaskSeen(t.TaskID)
			continue
		}
		if app.Logger != nil {
			app.Logger.WithGroup("tasks").Info("Running updated init task", slog.String("task", t.TaskID), slog.String("path", t.FolderPath+"/"+t.TaskName))
		}
		runResult, err := RunTask(app, taskCtx, t.Content)
		if taskCtx.Err() != nil {
			// Do not mark as seen when cancelled or timed out so a subsequent tick retries it.
			return
		}
		if err != nil && app.Logger != nil {
			app.Logger.WithGroup("tasks").Error("Error running updated init task", slog.String("task", t.TaskID), slog.Any("error", err))
		} else if !runResult.Success && app.Logger != nil {
			app.Logger.WithGroup("tasks").Error("Updated init task failed", slog.String("task", t.TaskID))
		}
		app.recordInitTaskSeenIfUnchanged(t.TaskID, t.Content, item.hadPrev, item.prevHash)
	}
}

func (app *App) drainDueTasksDirect(ctx context.Context, taskWorkerSem chan struct{}) {
	rt := app.rt()
	for {
		if ctx.Err() != nil {
			return
		}
		// Only claim a due task if a worker slot is available so we don't block the sync loop
		// or hold leases on tasks waiting for a worker.
		select {
		case taskWorkerSem <- struct{}{}:
		default:
			return
		}

		taskID, leaseToken, claimed, err := app.claimNextDueTaskWithToken(ctx)
		if err != nil {
			<-taskWorkerSem
			if app.Logger != nil {
				app.Logger.WithGroup("tasks").Error("Failed to claim due task", slog.Any("error", err))
			}
			return
		}
		if !claimed {
			<-taskWorkerSem
			return
		}

		rt.bgWG.Add(1)
		go func(id, token string) {
			defer rt.bgWG.Done()
			defer func() { <-taskWorkerSem }()
			app.executeClaimedTask(ctx, id, token)
		}(taskID, leaseToken)
	}
}

func (app *App) claimNextDueTask(ctx context.Context) (string, bool, error) {
	taskID, _, claimed, err := app.claimNextDueTaskWithToken(ctx)
	return taskID, claimed, err
}

func (app *App) claimNextDueTaskWithToken(ctx context.Context) (string, string, bool, error) {
	if IsPostgresDB(app.Sqlite) {
		return app.claimNextDueTaskPostgres(ctx)
	}
	return app.claimNextDueTaskSQLite(ctx)
}

func (app *App) newTaskLeaseToken() string {
	return app.NodeID + ":" + cuid2.Generate()
}

func (app *App) claimNextDueTaskPostgres(ctx context.Context) (string, string, bool, error) {
	tx, err := app.Sqlite.BeginTxx(ctx, nil)
	if err != nil {
		return "", "", false, err
	}
	defer func() { _ = tx.Rollback() }()

	// Use PostgreSQL server NOW() for both due-time checks and lease expiration to eliminate
	// clock skew between nodes.
	var taskID string
	err = tx.GetContext(ctx, &taskID, `
		SELECT task_id FROM task_runs
		WHERE next_run_type = 'single'
		  AND next_run_at IS NOT NULL
		  AND next_run_at <= NOW()
		  AND (locked_until IS NULL OR locked_until < NOW())
		ORDER BY next_run_at ASC
		LIMIT 1
		FOR UPDATE SKIP LOCKED`,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", false, nil
		}
		return "", "", false, err
	}

	leaseToken := app.newTaskLeaseToken()
	leaseSeconds := int(dbTaskLeaseDuration.Seconds())
	res, err := tx.ExecContext(ctx,
		`UPDATE task_runs
		 SET locked_until = NOW() + ($1 * INTERVAL '1 second'), locked_by = $2
		 WHERE task_id = $3 AND (locked_until IS NULL OR locked_until < NOW())`,
		leaseSeconds, leaseToken, taskID,
	)
	if err != nil {
		return "", "", false, err
	}
	rows, err := res.RowsAffected()
	if err != nil || rows == 0 {
		return "", "", false, err
	}

	if err := tx.Commit(); err != nil {
		return "", "", false, err
	}
	return taskID, leaseToken, true, nil
}

func (app *App) claimNextDueTaskSQLite(ctx context.Context) (string, string, bool, error) {
	rt := app.rt()
	rt.sqliteWriteMu.Lock()
	defer rt.sqliteWriteMu.Unlock()

	now := time.Now().UTC()
	leaseUntil := now.Add(dbTaskLeaseDuration)

	tx, err := app.Sqlite.BeginTxx(ctx, nil)
	if err != nil {
		return "", "", false, err
	}
	defer func() { _ = tx.Rollback() }()

	var taskID string
	err = tx.GetContext(ctx, &taskID, `
		SELECT task_id FROM task_runs
		WHERE next_run_type = 'single'
		  AND next_run_at IS NOT NULL
		  AND next_run_at <= $1
		  AND (locked_until IS NULL OR locked_until < $1)
		ORDER BY next_run_at ASC
		LIMIT 1`, now,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", false, nil
		}
		return "", "", false, err
	}

	leaseToken := app.newTaskLeaseToken()
	res, err := tx.ExecContext(ctx,
		`UPDATE task_runs
		 SET locked_until = $1, locked_by = $2
		 WHERE task_id = $3 AND (locked_until IS NULL OR locked_until < $4)`,
		leaseUntil, leaseToken, taskID, now,
	)
	if err != nil {
		return "", "", false, err
	}
	rows, err := res.RowsAffected()
	if err != nil || rows == 0 {
		return "", "", false, err
	}

	if err := tx.Commit(); err != nil {
		return "", "", false, err
	}
	return taskID, leaseToken, true, nil
}

// releaseTaskLease clears this claim's lease on a task without touching its schedule.
func (app *App) releaseTaskLease(taskID, leaseToken string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !IsPostgresDB(app.Sqlite) {
		rt := app.rt()
		rt.sqliteWriteMu.Lock()
		defer rt.sqliteWriteMu.Unlock()
	}
	_, err := app.Sqlite.ExecContext(ctx,
		`UPDATE task_runs SET locked_until = NULL, locked_by = NULL WHERE task_id = $1 AND locked_by = $2`,
		taskID, leaseToken,
	)
	if err != nil && app.Logger != nil {
		app.Logger.WithGroup("tasks").Warn("Failed to release task lease", slog.String("task", taskID), slog.Any("error", err))
	}
}

func (app *App) renewTaskLease(ctx context.Context, taskID, leaseToken string) error {
	if IsPostgresDB(app.Sqlite) {
		leaseSeconds := int(dbTaskLeaseDuration.Seconds())
		_, err := app.Sqlite.ExecContext(ctx,
			`UPDATE task_runs SET locked_until = NOW() + ($1 * INTERVAL '1 second') WHERE task_id = $2 AND locked_by = $3`,
			leaseSeconds, taskID, leaseToken,
		)
		return err
	}
	rt := app.rt()
	rt.sqliteWriteMu.Lock()
	defer rt.sqliteWriteMu.Unlock()
	_, err := app.Sqlite.ExecContext(ctx,
		`UPDATE task_runs SET locked_until = $1 WHERE task_id = $2 AND locked_by = $3`,
		time.Now().UTC().Add(dbTaskLeaseDuration), taskID, leaseToken,
	)
	return err
}

func (app *App) executeClaimedTask(ctx context.Context, taskID, leaseToken string) {
	taskCtx := ContextWithActor(ctx, &Actor{Type: ActorTask})
	task, err := GetTask(app, taskCtx, taskID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if app.Logger != nil {
				app.Logger.WithGroup("tasks").Warn("Claimed task no longer exists. Removing task_runs entry.", slog.String("task", taskID))
			}
			delCtx, cancelDel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancelDel()
			if !IsPostgresDB(app.Sqlite) {
				rt := app.rt()
				rt.sqliteWriteMu.Lock()
				_, _ = app.Sqlite.ExecContext(delCtx, `DELETE FROM task_runs WHERE task_id = $1 AND locked_by = $2`, taskID, leaseToken)
				rt.sqliteWriteMu.Unlock()
			} else {
				_, _ = app.Sqlite.ExecContext(delCtx, `DELETE FROM task_runs WHERE task_id = $1 AND locked_by = $2`, taskID, leaseToken)
			}
			return
		}
		if app.Logger != nil {
			app.Logger.WithGroup("tasks").Warn("Failed to fetch claimed task. Releasing lease.", slog.String("task", taskID), slog.Any("error", err))
		}
		app.releaseTaskLease(taskID, leaseToken)
		return
	}

	// Keep renewing the lease while the task runs so long-running tasks don't get double-executed.
	renewCtx, cancelRenew := context.WithCancel(ctx)
	var renewWG sync.WaitGroup
	renewWG.Add(1)
	go func() {
		defer renewWG.Done()
		ticker := time.NewTicker(dbTaskLeaseRenewEvery)
		defer ticker.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				if err := app.renewTaskLease(renewCtx, taskID, leaseToken); err != nil && renewCtx.Err() == nil && app.Logger != nil {
					app.Logger.WithGroup("tasks").Warn("Failed to renew task lease", slog.String("task", taskID), slog.Any("error", err))
				}
			}
		}
	}()

	runResult, err := RunTask(app, taskCtx, task.Content)
	cancelRenew()
	renewWG.Wait()

	// Run was interrupted (e.g. shutdown): keep the existing schedule and only release the lease,
	// so the task is picked up again after restart instead of being de-scheduled.
	if ctx.Err() != nil {
		app.releaseTaskLease(taskID, leaseToken)
		return
	}

	if err != nil && app.Logger != nil {
		app.Logger.WithGroup("tasks").Error("Error running task", slog.String("task", taskID), slog.Any("error", err))
	}

	nextRunAt, scheduleType := resolveNextTaskRun(app, taskCtx, taskID, task.Content, runResult)
	if nextRunAt == nil && scheduleType != "init" && err != nil {
		// RunTask failed before a schedule was determined and fallback resolution found none.
		// Retry later instead of silently de-scheduling.
		t := time.Now().UTC().Add(dbTaskErrorRetryDelay)
		nextRunAt = &t
	}
	if runResult.StartedAt == 0 {
		runResult.StartedAt = time.Now().UnixMilli()
	}
	var totalDuration time.Duration
	for _, qr := range runResult.Queries {
		totalDuration += time.Duration(qr.Duration) * time.Millisecond
	}

	// Conditional UPDATE scoped to our per-claim fencing token (WHERE task_id = $6 AND locked_by = $7):
	// - Never resurrects a task deleted while running.
	// - Never overwrites a task whose schedule was edited while running (edit clears locked_by).
	// - Never clears another claim's lease even if the same node reclaimed after lease expiry.
	startedAt := time.UnixMilli(runResult.StartedAt).UTC()
	updateCtx, cancelUpdate := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelUpdate()
	if !IsPostgresDB(app.Sqlite) {
		rt := app.rt()
		rt.sqliteWriteMu.Lock()
		defer rt.sqliteWriteMu.Unlock()
	}
	_, execErr := app.Sqlite.ExecContext(updateCtx, `
		UPDATE task_runs
		SET last_run_at = $1,
		    last_run_success = $2,
		    last_run_duration = $3,
		    next_run_at = $4,
		    next_run_type = $5,
		    locked_until = NULL,
		    locked_by = NULL
		WHERE task_id = $6 AND locked_by = $7`,
		startedAt,
		runResult.Success,
		totalDuration.Milliseconds(),
		nextRunAt,
		scheduleType,
		taskID,
		leaseToken,
	)
	if execErr != nil && app.Logger != nil {
		app.Logger.WithGroup("tasks").Error("Error saving claimed task run result", slog.String("task", taskID), slog.Any("error", execErr))
	}
}
