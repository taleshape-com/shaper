// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/nrednav/cuid2"
	"github.com/stretchr/testify/assert"
	_ "modernc.org/sqlite"
)

func setupTestApp(t *testing.T) (*App, func()) {
	// Use unique name to avoid interference between tests
	dbName := cuid2.Generate()
	sdb, err := sqlx.Open("sqlite", fmt.Sprintf("file:%s?mode=memory&cache=shared", dbName))
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}

	if err := InitSQLite(sdb); err != nil {
		t.Fatalf("failed to init sqlite: %v", err)
	}

	ddb, err := sqlx.Open("duckdb", ":memory:")
	if err != nil {
		t.Fatalf("failed to open duckdb: %v", err)
	}
	ddb.SetMaxOpenConns(1) // Ensure sharing for :memory:

	_, err = initDuckDB(ddb)
	if err != nil {
		t.Fatalf("failed to init duckdb: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := &App{
		Sqlite:         sdb,
		DuckDB:         ddb,
		DuckDBDSN:      "test", // Bypass ":memory:" check in GetDuckDB to reuse ddb
		InternalDBName: "",     // Simplify varPrefix
		Logger:         logger,
		TaskTimers:     make(map[string]*time.Timer),
	}

	cleanup := func() {
		sdb.Close()
		ddb.Close()
	}

	return app, cleanup
}

func TestInitTask(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	ctx := context.Background()

	t.Run("Basic init task", func(t *testing.T) {
		content := `
			SELECT 'init'::SCHEDULE;
			CREATE TABLE init_test (id INTEGER);
			INSERT INTO init_test VALUES (42);
		`
		result, err := RunTask(app, ctx, content)
		assert.NoError(t, err)
		assert.True(t, result.Success)
		assert.Equal(t, int64(-1), result.NextRunAt)
		assert.Equal(t, "all", result.ScheduleType)

		// Verify table was created and data inserted (since no transaction for init)
		var val int32
		err = app.DuckDB.Get(&val, "SELECT id FROM init_test")
		assert.NoError(t, err)
		assert.Equal(t, int32(42), val)
	})

	t.Run("Init task with ATTACH", func(t *testing.T) {
		content := `
			SELECT 'init'::SCHEDULE;
			ATTACH ':memory:' AS extra_db;
			CREATE TABLE extra_db.test (val TEXT);
			INSERT INTO extra_db.test VALUES ('hello');
		`
		result, err := RunTask(app, ctx, content)
		assert.NoError(t, err)
		assert.True(t, result.Success)

		var val string
		err = app.DuckDB.Get(&val, "SELECT val FROM extra_db.test")
		assert.NoError(t, err)
		assert.Equal(t, "hello", val)
	})

	t.Run("Non-init task can ATTACH", func(t *testing.T) {
		content := `
			SELECT (now() + interval '1 day')::SCHEDULE;
			ATTACH ':memory:' AS non_init_db;
			CREATE TABLE non_init_db.test (val TEXT);
			INSERT INTO non_init_db.test VALUES ('global');
		`
		result, err := RunTask(app, ctx, content)
		assert.NoError(t, err)
		assert.True(t, result.Success)

		var val string
		err = app.DuckDB.Get(&val, "SELECT val FROM non_init_db.test")
		assert.NoError(t, err)
		assert.Equal(t, "global", val)
	})

	t.Run("Task with SET fails", func(t *testing.T) {
		content := `
			SELECT 'init'::SCHEDULE;
			SET memory_limit='2GB';
		`
		result, err := RunTask(app, ctx, content)
		assert.NoError(t, err)
		assert.False(t, result.Success)
		assert.Contains(t, *result.Queries[0].Error, "Statement not allowed in tasks")
	})

	t.Run("Task without schedule works", func(t *testing.T) {
		content := `
			CREATE TABLE no_schedule (val INT);
			INSERT INTO no_schedule VALUES (42);
		`
		result, err := RunTask(app, ctx, content)
		assert.NoError(t, err)
		assert.True(t, result.Success)
		assert.Equal(t, int64(0), result.NextRunAt)

		var val int
		err = app.DuckDB.Get(&val, "SELECT val FROM no_schedule")
		assert.NoError(t, err)
		assert.Equal(t, 42, val)
	})
}

func TestGetNextTaskRun(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	ctx := context.Background()

	t.Run("Does not execute non-schedule statements", func(t *testing.T) {
		content := `
			CREATE TABLE side_effect_check (val INT);
			INSERT INTO side_effect_check VALUES (99);
		`
		nextRun, runType, err := getNextTaskRun(app, ctx, content)
		assert.NoError(t, err)
		assert.Nil(t, nextRun)
		assert.Equal(t, "single", runType)

		// Table should NOT have been created because getNextTaskRun skipped non-schedule statements
		var exists int
		err = app.DuckDB.Get(&exists, "SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'side_effect_check'")
		assert.NoError(t, err)
		assert.Equal(t, 0, exists)
	})

	t.Run("Finds schedule statement even if not first statement", func(t *testing.T) {
		content := `
			CREATE TABLE dummy_table (val INT);
			SELECT 'init'::SCHEDULE;
			INSERT INTO dummy_table VALUES (1);
		`
		nextRun, runType, err := getNextTaskRun(app, ctx, content)
		assert.NoError(t, err)
		assert.Nil(t, nextRun)
		assert.Equal(t, "init", runType)

		// dummy_table should NOT have been created during getNextTaskRun
		var exists int
		err = app.DuckDB.Get(&exists, "SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'dummy_table'")
		assert.NoError(t, err)
		assert.Equal(t, 0, exists)
	})

	t.Run("Supports SET VARIABLE before SCHEDULE", func(t *testing.T) {
		content := `
			SET VARIABLE run_interval = INTERVAL '2 hours';
			SELECT getvariable('run_interval')::SCHEDULE;
			CREATE TABLE should_not_exist_var (val INT);
		`
		before := time.Now()
		nextRun, runType, err := getNextTaskRun(app, ctx, content)
		assert.NoError(t, err)
		assert.Equal(t, "single", runType)
		if assert.NotNil(t, nextRun) {
			assert.True(t, nextRun.After(before.Add(time.Hour)), "expected nextRun > 1h from now, got %v", nextRun)
		}

		// Persistent DDL after SCHEDULE must not have run
		var exists int
		err = app.DuckDB.Get(&exists, "SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'should_not_exist_var'")
		assert.NoError(t, err)
		assert.Equal(t, 0, exists)

		// Session variable must not leak onto pooled DuckDB connection
		var leaked any
		err = app.DuckDB.Get(&leaked, "SELECT getvariable('run_interval')")
		assert.NoError(t, err)
		assert.Nil(t, leaked)
	})

	t.Run("Cleans up quoted SET VARIABLE names with special characters", func(t *testing.T) {
		content := `
			SET VARIABLE "my-schedule-interval" = INTERVAL '1 hour';
			SELECT getvariable('my-schedule-interval')::SCHEDULE;
		`
		nextRun, runType, err := getNextTaskRun(app, ctx, content)
		assert.NoError(t, err)
		assert.Equal(t, "single", runType)
		assert.NotNil(t, nextRun)

		var leaked any
		err = app.DuckDB.Get(&leaked, `SELECT getvariable('my-schedule-interval')`)
		assert.NoError(t, err)
		assert.Nil(t, leaked)
	})

	t.Run("Rejects parenthesized transaction control statements as schedule candidates", func(t *testing.T) {
		assert.False(t, isScheduleQueryCandidate("(SELECT 'a' AS schedule) UNION (COMMIT)"))
		assert.False(t, isScheduleQueryCandidate("(COMMIT)"))
		assert.True(t, isScheduleQueryCandidate("(SELECT (INTERVAL '1 hour')::SCHEDULE)"))
	})

	t.Run("Supports SET VARIABLE with init and SCHEDULE_ALL", func(t *testing.T) {
		initContent := `
			SET VARIABLE mode = 'init';
			SELECT getvariable('mode')::SCHEDULE;
		`
		nextRun, runType, err := getNextTaskRun(app, ctx, initContent)
		assert.NoError(t, err)
		assert.Nil(t, nextRun)
		assert.Equal(t, "init", runType)

		allContent := `
			SET VARIABLE step = INTERVAL '30 minutes';
			SELECT getvariable('step')::SCHEDULE_ALL;
		`
		nextRun, runType, err = getNextTaskRun(app, ctx, allContent)
		assert.NoError(t, err)
		assert.NotNil(t, nextRun)
		assert.Equal(t, "all", runType)
	})

	t.Run("Supports RESET VARIABLE before SCHEDULE", func(t *testing.T) {
		content := `
			SET VARIABLE step = INTERVAL '1 hour';
			RESET VARIABLE step;
			SELECT getvariable('step')::SCHEDULE;
		`
		nextRun, runType, err := getNextTaskRun(app, ctx, content)
		assert.NoError(t, err)
		assert.Nil(t, nextRun)
		assert.Equal(t, "single", runType)
	})

	t.Run("Supports CREATE TEMP TABLE, VIEW, and MACRO before SCHEDULE without leaking", func(t *testing.T) {
		content := `
			CREATE TEMP TABLE sched_cfg AS SELECT INTERVAL '45 minutes' AS freq;
			CREATE TEMP VIEW sched_view AS SELECT freq FROM sched_cfg;
			CREATE TEMP MACRO next_sched(i) AS (now() + i);
			SELECT next_sched((SELECT freq FROM sched_view))::SCHEDULE;
		`
		nextRun, runType, err := getNextTaskRun(app, ctx, content)
		assert.NoError(t, err)
		assert.Equal(t, "single", runType)
		assert.NotNil(t, nextRun)

		// Temp table must not persist after getNextTaskRun rolls back / closes conn
		var exists int
		err = app.DuckDB.Get(&exists, "SELECT COUNT(*) FROM duckdb_tables() WHERE table_name = 'sched_cfg'")
		assert.NoError(t, err)
		assert.Equal(t, 0, exists)
	})

	t.Run("Returns error when SCHEDULE query fails instead of silently swallowing it", func(t *testing.T) {
		content := `
			SELECT (SELECT next_ts FROM missing_schedule_table)::SCHEDULE;
		`
		nextRun, runType, err := getNextTaskRun(app, ctx, content)
		assert.Error(t, err)
		assert.Nil(t, nextRun)
		assert.Equal(t, "single", runType)
	})

	t.Run("Ignores failing unrelated setup or false-positive candidate before real SCHEDULE", func(t *testing.T) {
		content := `
			CREATE TABLE not_yet_created (x INT);
			SET VARIABLE unrelated_binder = (SELECT max(x) FROM not_yet_created);
			SET VARIABLE unrelated_runtime = (SELECT CAST('not_a_number' AS INT));
			SELECT * FROM not_yet_created WHERE 'SCHEDULE' = 'SCHEDULE';
			SET VARIABLE actual_interval = INTERVAL '1 hour';
			SELECT getvariable('actual_interval')::SCHEDULE;
		`
		nextRun, runType, err := getNextTaskRun(app, ctx, content)
		assert.NoError(t, err)
		assert.Equal(t, "single", runType)
		assert.NotNil(t, nextRun)
	})

	t.Run("Does not execute WITH DML containing SCHEDULE", func(t *testing.T) {
		_, err := app.DuckDB.Exec("CREATE TABLE with_dml_schedule_probe (val INT)")
		assert.NoError(t, err)

		content := `
			WITH cte AS (SELECT 1 AS val)
			INSERT INTO with_dml_schedule_probe SELECT val FROM cte;
		`
		nextRun, runType, err := getNextTaskRun(app, ctx, content)
		assert.NoError(t, err)
		assert.Nil(t, nextRun)
		assert.Equal(t, "single", runType)

		var count int
		err = app.DuckDB.Get(&count, "SELECT COUNT(*) FROM with_dml_schedule_probe")
		assert.NoError(t, err)
		assert.Equal(t, 0, count)
	})

	t.Run("ManualTaskRun still succeeds when false-positive candidate references table created in task", func(t *testing.T) {
		content := `
			CREATE TABLE manual_schedules (val INT);
			INSERT INTO manual_schedules VALUES (7);
			SELECT val FROM manual_schedules;
		`
		res, err := ManualTaskRun(app, ctx, content)
		assert.NoError(t, err)
		assert.True(t, res.Success)
		if assert.Len(t, res.Queries, 3) && assert.Len(t, res.Queries[2].ResultRows, 1) {
			assert.Equal(t, int32(7), res.Queries[2].ResultRows[0][0])
		}
	})

	t.Run("scheduleAndTrackNextTaskRun schedules task whose SCHEDULE depends on SET VARIABLE", func(t *testing.T) {
		taskID := "t_var_sched"
		content := `
			SET VARIABLE freq = INTERVAL '1 hour';
			SELECT getvariable('freq')::SCHEDULE;
			SELECT 1;
		`
		_, err := app.Sqlite.Exec(
			`INSERT INTO apps (id, type, name, content, created_at, updated_at) VALUES (?, 'task', 'var_sched_task', ?, datetime('now'), datetime('now'))`,
			taskID, content,
		)
		assert.NoError(t, err)

		scheduleAndTrackNextTaskRun(app, ctx, taskID, content)
		defer unscheduleTask(app, taskID)

		_, hasTimer := app.TaskTimers[taskID]
		assert.True(t, hasTimer)

		var nextRunAt *time.Time
		var nextRunType string
		err = app.Sqlite.QueryRow(`SELECT next_run_at, next_run_type FROM task_runs WHERE task_id = ?`, taskID).Scan(&nextRunAt, &nextRunType)
		assert.NoError(t, err)
		assert.NotNil(t, nextRunAt)
		assert.Equal(t, "single", nextRunType)
	})
}

func TestResolveNextTaskRun(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	ctx := context.Background()

	t.Run("Preserves schedule when earlier statement stops execution with false", func(t *testing.T) {
		content := `
			SET VARIABLE freq = INTERVAL '1 hour';
			SELECT false;
			SELECT getvariable('freq')::SCHEDULE;
		`
		runResult, err := RunTask(app, ctx, content)
		assert.NoError(t, err)
		assert.True(t, runResult.Success)
		assert.Equal(t, int64(0), runResult.NextRunAt)
		assert.Equal(t, "", runResult.ScheduleType)

		nextRunAt, scheduleType := resolveNextTaskRun(app, ctx, "t_early_stop", content, runResult)
		assert.NotNil(t, nextRunAt)
		assert.Equal(t, "single", scheduleType)
	})

	t.Run("Preserves schedule when earlier statement fails before SCHEDULE", func(t *testing.T) {
		content := `
			SET VARIABLE freq = INTERVAL '1 hour';
			SELECT * FROM nonexistent_table_before_schedule;
			SELECT getvariable('freq')::SCHEDULE;
		`
		runResult, err := RunTask(app, ctx, content)
		assert.NoError(t, err)
		assert.False(t, runResult.Success)
		assert.Equal(t, int64(0), runResult.NextRunAt)
		assert.Equal(t, "", runResult.ScheduleType)

		nextRunAt, scheduleType := resolveNextTaskRun(app, ctx, "t_early_fail", content, runResult)
		assert.NotNil(t, nextRunAt)
		assert.Equal(t, "single", scheduleType)
	})

	t.Run("Respects NULL::SCHEDULE when schedule query ran", func(t *testing.T) {
		content := `
			SELECT NULL::SCHEDULE;
			SELECT 1;
		`
		runResult, err := RunTask(app, ctx, content)
		assert.NoError(t, err)
		assert.True(t, runResult.Success)
		assert.Equal(t, int64(0), runResult.NextRunAt)
		assert.Equal(t, "single", runResult.ScheduleType)

		nextRunAt, scheduleType := resolveNextTaskRun(app, ctx, "t_null_sched", content, runResult)
		assert.Nil(t, nextRunAt)
		assert.Equal(t, "single", scheduleType)
	})

	t.Run("Preserves init schedule type", func(t *testing.T) {
		content := `SELECT 'init'::SCHEDULE; SELECT 1;`
		runResult, err := RunTask(app, ctx, content)
		assert.NoError(t, err)
		assert.True(t, runResult.Success)

		nextRunAt, scheduleType := resolveNextTaskRun(app, ctx, "t_init", content, runResult)
		assert.Nil(t, nextRunAt)
		assert.Equal(t, "init", scheduleType)
	})

	t.Run("Returns nil for unscheduled task", func(t *testing.T) {
		content := `SELECT 1;`
		runResult, err := RunTask(app, ctx, content)
		assert.NoError(t, err)
		assert.True(t, runResult.Success)

		nextRunAt, scheduleType := resolveNextTaskRun(app, ctx, "t_unsched", content, runResult)
		assert.Nil(t, nextRunAt)
		assert.Equal(t, "single", scheduleType)
	})
}

func TestScheduleExistingInitTasks(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	ctx := context.Background()

	// Create a folder and an init task
	folderID := "f1"
	_, err := app.Sqlite.Exec(`INSERT INTO folders (id, name, created_at, updated_at) VALUES (?, ?, datetime('now'), datetime('now'))`, folderID, "folder1")
	assert.NoError(t, err)

	task1ID := "t1"
	task1Content := "SELECT 'init'::SCHEDULE; CREATE TABLE t1_ran (val BOOLEAN); INSERT INTO t1_ran VALUES (true);"
	_, err = app.Sqlite.Exec(`INSERT INTO apps (id, type, folder_id, name, content, created_at, updated_at) VALUES (?, 'task', ?, 'task1', ?, datetime('now'), datetime('now'))`, task1ID, folderID, task1Content)
	assert.NoError(t, err)

	_, err = app.Sqlite.Exec(`INSERT INTO task_runs (task_id, next_run_type) VALUES (?, 'init')`, task1ID)
	assert.NoError(t, err)

	// Top level task
	task2ID := "t2"
	task2Content := "SELECT 'init'::SCHEDULE; CREATE TABLE t2_ran (val BOOLEAN); INSERT INTO t2_ran VALUES (true);"
	_, err = app.Sqlite.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at) VALUES (?, 'task', 'task2', ?, datetime('now'), datetime('now'))`, task2ID, task2Content)
	assert.NoError(t, err)

	_, err = app.Sqlite.Exec(`INSERT INTO task_runs (task_id, next_run_type) VALUES (?, 'init')`, task2ID)
	assert.NoError(t, err)

	err = scheduleExistingTasks(app, ctx)
	assert.NoError(t, err)

	// Verify both ran
	var exists bool
	err = app.DuckDB.Get(&exists, "SELECT count(*) > 0 FROM t1_ran")
	assert.NoError(t, err)
	assert.True(t, exists)

	err = app.DuckDB.Get(&exists, "SELECT count(*) > 0 FROM t2_ran")
	assert.NoError(t, err)
	assert.True(t, exists)
}

func TestGetDuckDBMemoryModeFolderFiltering(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	// Switch to :memory: mode for testing
	app.DuckDBDSN = ":memory:"

	ctx := context.Background()

	// 1. Create folders
	// Root is parent_folder_id = nil.
	// /Marketing
	marketingFolderID := "f_marketing"
	_, err := app.Sqlite.Exec(`INSERT INTO folders (id, name, created_at, updated_at) VALUES (?, ?, datetime('now'), datetime('now'))`, marketingFolderID, "Marketing")
	assert.NoError(t, err)

	// /Sales
	salesFolderID := "f_sales"
	_, err = app.Sqlite.Exec(`INSERT INTO folders (id, name, created_at, updated_at) VALUES (?, ?, datetime('now'), datetime('now'))`, salesFolderID, "Sales")
	assert.NoError(t, err)

	// /Marketing/Campaigns
	campaignsFolderID := "f_campaigns"
	_, err = app.Sqlite.Exec(`INSERT INTO folders (id, name, parent_folder_id, created_at, updated_at) VALUES (?, ?, ?, datetime('now'), datetime('now'))`, campaignsFolderID, "Campaigns", marketingFolderID)
	assert.NoError(t, err)

	// 2. Create init tasks in SQLite
	// Root task (folder_id = nil)
	_, err = app.Sqlite.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at) VALUES (?, 'task', 'root_task', ?, datetime('now'), datetime('now'))`, "t_root", "SELECT 'init'::SCHEDULE; CREATE TABLE root_table (val INT);")
	assert.NoError(t, err)
	_, err = app.Sqlite.Exec(`INSERT INTO task_runs (task_id, next_run_type) VALUES (?, 'init')`, "t_root")
	assert.NoError(t, err)

	// Marketing task
	_, err = app.Sqlite.Exec(`INSERT INTO apps (id, type, folder_id, name, content, created_at, updated_at) VALUES (?, 'task', ?, 'marketing_task', ?, datetime('now'), datetime('now'))`, "t_marketing", marketingFolderID, "SELECT 'init'::SCHEDULE; CREATE TABLE marketing_table (val INT);")
	assert.NoError(t, err)
	_, err = app.Sqlite.Exec(`INSERT INTO task_runs (task_id, next_run_type) VALUES (?, 'init')`, "t_marketing")
	assert.NoError(t, err)

	// Campaigns task
	_, err = app.Sqlite.Exec(`INSERT INTO apps (id, type, folder_id, name, content, created_at, updated_at) VALUES (?, 'task', ?, 'campaigns_task', ?, datetime('now'), datetime('now'))`, "t_campaigns", campaignsFolderID, "SELECT 'init'::SCHEDULE; CREATE TABLE campaigns_table (val INT);")
	assert.NoError(t, err)
	_, err = app.Sqlite.Exec(`INSERT INTO task_runs (task_id, next_run_type) VALUES (?, 'init')`, "t_campaigns")
	assert.NoError(t, err)

	// Sales task
	_, err = app.Sqlite.Exec(`INSERT INTO apps (id, type, folder_id, name, content, created_at, updated_at) VALUES (?, 'task', ?, 'sales_task', ?, datetime('now'), datetime('now'))`, "t_sales", salesFolderID, "SELECT 'init'::SCHEDULE; CREATE TABLE sales_table (val INT);")
	assert.NoError(t, err)
	_, err = app.Sqlite.Exec(`INSERT INTO task_runs (task_id, next_run_type) VALUES (?, 'init')`, "t_sales")
	assert.NoError(t, err)

	// Helper to check table existence
	checkTableExists := func(db *sqlx.DB, tableName string) bool {
		var exists int
		err := db.Get(&exists, "SELECT COUNT(*) FROM information_schema.tables WHERE table_name = ?", tableName)
		if err != nil {
			return false
		}
		return exists > 0
	}

	t.Run("Case A: dashboard in /Marketing/", func(t *testing.T) {
		testCtx := context.WithValue(ctx, dashboardPathKey, "/Marketing/")
		db, dbCleanup, err := app.GetDuckDB(testCtx)
		assert.NoError(t, err)
		defer dbCleanup()

		assert.True(t, checkTableExists(db, "root_table"))
		assert.True(t, checkTableExists(db, "marketing_table"))
		assert.False(t, checkTableExists(db, "campaigns_table"))
		assert.False(t, checkTableExists(db, "sales_table"))
	})

	t.Run("Case B: dashboard in /Marketing/Campaigns/", func(t *testing.T) {
		testCtx := context.WithValue(ctx, dashboardPathKey, "/Marketing/Campaigns/")
		db, dbCleanup, err := app.GetDuckDB(testCtx)
		assert.NoError(t, err)
		defer dbCleanup()

		assert.True(t, checkTableExists(db, "root_table"))
		assert.True(t, checkTableExists(db, "marketing_table"))
		assert.True(t, checkTableExists(db, "campaigns_table"))
		assert.False(t, checkTableExists(db, "sales_table"))
	})

	t.Run("Case C: dashboard in /", func(t *testing.T) {
		testCtx := context.WithValue(ctx, dashboardPathKey, "/")
		db, dbCleanup, err := app.GetDuckDB(testCtx)
		assert.NoError(t, err)
		defer dbCleanup()

		assert.True(t, checkTableExists(db, "root_table"))
		assert.False(t, checkTableExists(db, "marketing_table"))
		assert.False(t, checkTableExists(db, "campaigns_table"))
		assert.False(t, checkTableExists(db, "sales_table"))
	})

	t.Run("Case D: dashboard in /Sales/", func(t *testing.T) {
		testCtx := context.WithValue(ctx, dashboardPathKey, "/Sales/")
		db, dbCleanup, err := app.GetDuckDB(testCtx)
		assert.NoError(t, err)
		defer dbCleanup()

		assert.True(t, checkTableExists(db, "root_table"))
		assert.False(t, checkTableExists(db, "marketing_table"))
		assert.False(t, checkTableExists(db, "campaigns_table"))
		assert.True(t, checkTableExists(db, "sales_table"))
	})

	t.Run("Case E: no dashboard path context (run all)", func(t *testing.T) {
		db, dbCleanup, err := app.GetDuckDB(ctx)
		assert.NoError(t, err)
		defer dbCleanup()

		assert.True(t, checkTableExists(db, "root_table"))
		assert.True(t, checkTableExists(db, "marketing_table"))
		assert.True(t, checkTableExists(db, "campaigns_table"))
		assert.True(t, checkTableExists(db, "sales_table"))
	})
}

func TestNoTasksServiceGuards(t *testing.T) {
	app, cleanup := setupTestApp(t)
	defer cleanup()

	app.NoTasks = true
	ctx := ContextWithActor(context.Background(), &Actor{Type: ActorUser, ID: "u1"})

	_, err := CreateTask(app, ctx, "test", "SELECT 'init'::SCHEDULE; CREATE TABLE should_not_exist (x INT);", "/", "")
	assert.ErrorContains(t, err, "tasks are disabled")

	_, err = GetTask(app, ctx, "t1")
	assert.ErrorContains(t, err, "tasks are disabled")

	err = SaveTaskContent(app, ctx, "t1", "SELECT 1;")
	assert.ErrorContains(t, err, "tasks are disabled")

	err = SaveTaskName(app, ctx, "t1", "new-name")
	assert.ErrorContains(t, err, "tasks are disabled")

	err = DeleteTask(app, ctx, "t1")
	assert.ErrorContains(t, err, "tasks are disabled")

	_, err = RunTask(app, ctx, "CREATE TABLE should_not_exist (x INT);")
	assert.ErrorContains(t, err, "tasks are disabled")

	_, err = ManualTaskRun(app, ctx, "CREATE TABLE should_not_exist (x INT);")
	assert.ErrorContains(t, err, "tasks are disabled")

	// Even if HandleCreateTask is replayed from NATS state stream when NoTasks is true, it must not execute or schedule the task
	payload := `{"id":"replayed-task","timestamp":"2026-01-01T00:00:00Z","path":"/","name":"replayed","content":"SELECT 'init'::SCHEDULE; CREATE TABLE replayed_probe (x INT);","createdBy":"user:u1"}`
	ok := HandleCreateTask(app, []byte(payload))
	assert.True(t, ok)

	var tableCount int
	err = app.DuckDB.Get(&tableCount, "SELECT COUNT(*) FROM information_schema.tables WHERE table_name IN ('should_not_exist', 'replayed_probe')")
	assert.NoError(t, err)
	assert.Equal(t, 0, tableCount)
}

func TestRemoveTaskSchedule(t *testing.T) {
	t.Run("Removing timed schedule clears DB and prevents rescheduling on restart", func(t *testing.T) {
		app, cleanup := setupTestApp(t)
		defer cleanup()

		ctx := context.Background()
		taskID := "t_timed"
		scheduledContent := "SELECT (now() + interval '1 hour')::SCHEDULE; SELECT 1;"

		_, err := app.Sqlite.Exec(
			`INSERT INTO apps (id, type, name, content, created_at, updated_at) VALUES (?, 'task', 'timed_task', ?, datetime('now'), datetime('now'))`,
			taskID, scheduledContent,
		)
		assert.NoError(t, err)

		// Schedule the task and record a previous run
		scheduleAndTrackNextTaskRun(app, ctx, taskID, scheduledContent)
		_, hasTimer := app.TaskTimers[taskID]
		assert.True(t, hasTimer)

		lastRunAt := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
		_, err = app.Sqlite.Exec(
			`UPDATE task_runs SET last_run_at = ?, last_run_success = true, last_run_duration = 123 WHERE task_id = ?`,
			lastRunAt, taskID,
		)
		assert.NoError(t, err)

		// Remove schedule via content update
		unscheduledContent := "SELECT 1;"
		_, err = app.Sqlite.Exec(`UPDATE apps SET content = ? WHERE id = ?`, unscheduledContent, taskID)
		assert.NoError(t, err)
		scheduleAndTrackNextTaskRun(app, ctx, taskID, unscheduledContent)

		// Timer should be removed
		_, hasTimer = app.TaskTimers[taskID]
		assert.False(t, hasTimer)

		// DB should have next_run_at cleared while preserving last run info
		var row struct {
			NextRunAt       *time.Time `db:"next_run_at"`
			NextRunType     string     `db:"next_run_type"`
			LastRunAt       *time.Time `db:"last_run_at"`
			LastRunSuccess  *bool      `db:"last_run_success"`
			LastRunDuration *int64     `db:"last_run_duration"`
		}
		err = app.Sqlite.Get(&row, `SELECT next_run_at, next_run_type, last_run_at, last_run_success, last_run_duration FROM task_runs WHERE task_id = ?`, taskID)
		assert.NoError(t, err)
		assert.Nil(t, row.NextRunAt)
		assert.Equal(t, "single", row.NextRunType)
		assert.NotNil(t, row.LastRunAt)
		if assert.NotNil(t, row.LastRunSuccess) {
			assert.True(t, *row.LastRunSuccess)
		}
		if assert.NotNil(t, row.LastRunDuration) {
			assert.Equal(t, int64(123), *row.LastRunDuration)
		}

		// Simulate server restart: scheduleExistingTasks must not schedule the task
		app.TaskTimers = make(map[string]*time.Timer)
		err = scheduleExistingTasks(app, ctx)
		assert.NoError(t, err)
		_, hasTimer = app.TaskTimers[taskID]
		assert.False(t, hasTimer)
	})

	t.Run("Removing init schedule clears DB and prevents running on restart", func(t *testing.T) {
		app, cleanup := setupTestApp(t)
		defer cleanup()

		ctx := context.Background()
		taskID := "t_init_remove"
		initContent := "SELECT 'init'::SCHEDULE; CREATE TABLE should_not_run_on_restart (val INT);"

		_, err := app.Sqlite.Exec(
			`INSERT INTO apps (id, type, name, content, created_at, updated_at) VALUES (?, 'task', 'init_task', ?, datetime('now'), datetime('now'))`,
			taskID, initContent,
		)
		assert.NoError(t, err)
		_, err = app.Sqlite.Exec(`INSERT INTO task_runs (task_id, next_run_type) VALUES (?, 'init')`, taskID)
		assert.NoError(t, err)

		// Remove init schedule
		unscheduledContent := "CREATE TABLE should_not_run_on_restart (val INT);"
		_, err = app.Sqlite.Exec(`UPDATE apps SET content = ? WHERE id = ?`, unscheduledContent, taskID)
		assert.NoError(t, err)
		scheduleAndTrackNextTaskRun(app, ctx, taskID, unscheduledContent)

		// DB should no longer mark it as init
		var nextRunType string
		var nextRunAt *time.Time
		err = app.Sqlite.QueryRow(`SELECT next_run_at, next_run_type FROM task_runs WHERE task_id = ?`, taskID).Scan(&nextRunAt, &nextRunType)
		assert.NoError(t, err)
		assert.Nil(t, nextRunAt)
		assert.Equal(t, "single", nextRunType)

		// GetInitTasks should not return it
		initTasks, err := GetInitTasks(app, ctx)
		assert.NoError(t, err)
		assert.Empty(t, initTasks)

		// Simulate server restart: scheduleExistingTasks must not run it
		err = scheduleExistingTasks(app, ctx)
		assert.NoError(t, err)

		var exists int
		err = app.DuckDB.Get(&exists, "SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'should_not_run_on_restart'")
		assert.NoError(t, err)
		assert.Equal(t, 0, exists)
	})
}

func TestGetNextTaskRunWithColumnNameScheduleAndSetupReplay(t *testing.T) {
	ctx := context.Background()

	t.Run("SET VARIABLE and CREATE TEMP TABLE replay across failing earlier candidate with NoTypeTagSyntax", func(t *testing.T) {
		app, cleanup := setupTestApp(t)
		defer cleanup()
		app.NoTypeTagSyntax = true

		content := `
			SET VARIABLE sched_interval = INTERVAL '10 minutes';
			CREATE TEMP TABLE sched_cfg AS SELECT getvariable('sched_interval') AS iv;
			SELECT * FROM nonexistent_schedule_probe;
			SELECT iv AS "#schedule" FROM sched_cfg;
		`
		nextRun, schedType, err := getNextTaskRun(app, ctx, content)
		assert.NoError(t, err)
		assert.Equal(t, "single", schedType)
		if assert.NotNil(t, nextRun) {
			delta := time.Until(*nextRun)
			assert.Greater(t, delta, 9*time.Minute)
			assert.Less(t, delta, 11*time.Minute)
		}
	})

	t.Run("Multi-row #schedule query is rejected cleanly", func(t *testing.T) {
		app, cleanup := setupTestApp(t)
		defer cleanup()

		content := `SELECT INTERVAL '5 minutes' AS "#schedule" FROM range(2);`
		_, _, err := getNextTaskRun(app, ctx, content)
		assert.ErrorContains(t, err, "invalid #schedule query")
	})
}
