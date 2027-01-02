// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"shaper/server/api"
	"strings"
	"time"
)

const (
	// MaxObjectNameLength bounds dashboard, folder, and task names.
	MaxObjectNameLength = 255
	// MaxSearchQueryLength bounds the GET /api/apps query parameter.
	MaxSearchQueryLength = 256
	// MaxFolderPathLength bounds folder path query parameters.
	MaxFolderPathLength = 4096

	listAppsQueryTimeout = 10 * time.Second
)

var ErrInvalidListAppsInput = errors.New("invalid list apps parameter")

type AppDbRecord struct {
	ID              string     `db:"id"`
	Path            string     `db:"path"`
	FolderID        *string    `db:"folder_id"`
	Name            string     `db:"name"`
	Content         string     `db:"content"`
	CreatedAt       time.Time  `db:"created_at"`
	UpdatedAt       time.Time  `db:"updated_at"`
	CreatedBy       *string    `db:"created_by"`
	UpdatedBy       *string    `db:"updated_by"`
	Visibility      *string    `db:"visibility"`
	Type            string     `db:"type"`
	LastRunAt       *time.Time `db:"last_run_at"`
	LastRunSuccess  *bool      `db:"last_run_success"`
	LastRunDuration *int64     `db:"last_run_duration"`
	NextRunAt       *time.Time `db:"next_run_at"`
	NextRunType     *string    `db:"next_run_type"`
}

type ListAppsOptions struct {
	Sort                     string
	Order                    string
	Path                     string
	Query                    string
	IncludeSubfolders        bool
	IncludeContent           bool
	IncludeDeprecatedSummary bool
	Limit                    int
	Offset                   int
}

type FolderListItem struct {
	ID             string    `json:"id"`
	Path           string    `json:"path"`
	ParentFolderID *string   `json:"parentFolderId,omitempty"`
	Name           string    `json:"name"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
	CreatedBy      *string   `json:"createdBy,omitempty"`
	UpdatedBy      *string   `json:"updatedBy,omitempty"`
}

type FolderDbRecord struct {
	ID             string    `db:"id"`
	Path           string    `db:"path"`
	ParentFolderID *string   `db:"parent_folder_id"`
	Name           string    `db:"name"`
	CreatedAt      time.Time `db:"created_at"`
	UpdatedAt      time.Time `db:"updated_at"`
	CreatedBy      *string   `db:"created_by"`
	UpdatedBy      *string   `db:"updated_by"`
}

type FolderListResponse struct {
	Folders []FolderListItem `json:"folders"`
}

func ListApps(app *App, ctx context.Context, opts ListAppsOptions) (api.AppsResponse, error) {
	if len(opts.Query) > MaxSearchQueryLength {
		return api.AppsResponse{}, fmt.Errorf("%w: search query exceeds maximum length (%d characters)", ErrInvalidListAppsInput, MaxSearchQueryLength)
	}
	if len(opts.Path) > MaxFolderPathLength {
		return api.AppsResponse{}, fmt.Errorf("%w: path exceeds maximum length (%d characters)", ErrInvalidListAppsInput, MaxFolderPathLength)
	}

	ctx, cancel := withQueryTimeout(ctx, listAppsQueryTimeout)
	defer cancel()

	sort := opts.Sort
	order := opts.Order
	path := opts.Path
	if path != "" && path != "/" {
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		if !strings.HasSuffix(path, "/") {
			path += "/"
		}
	}
	var orderColumn string

	switch sort {
	case "created":
		orderColumn = "created_at"
	case "name":
		orderColumn = "name"
	default:
		orderColumn = "updated_at"
	}

	if order != "asc" && order != "desc" {
		order = "desc"
	}

	// Build folder filters
	var folderIDFilter string
	var folderIDArgs []interface{}

	if opts.IncludeSubfolders {
		if path == "/" || path == "" {
			folderIDFilter = "WHERE 1=1"
		} else {
			folderIDFilter = "WHERE SUBSTR(COALESCE(fp.path, '/'), 1, LENGTH(?)) = ?"
			folderIDArgs = append(folderIDArgs, path, path)
		}
	} else {
		if path == "/" || path == "" {
			folderIDFilter = "WHERE a.folder_id IS NULL"
		} else {
			folderIDFilter = "WHERE a.folder_id = (SELECT id FROM folder_path WHERE path = ?)"
			folderIDArgs = append(folderIDArgs, path)
		}
	}

	if folderIDFilter == "" {
		folderIDFilter = "WHERE 1=1"
	}

	// Build type filter
	if app.NoTasks {
		if strings.Contains(folderIDFilter, "WHERE") {
			folderIDFilter += " AND a.type = 'dashboard'"
		} else {
			folderIDFilter = "WHERE a.type = 'dashboard'"
		}
	}

	// Build query filter for name search
	var queryFilter string
	if opts.Query != "" {
		if strings.Contains(folderIDFilter, "WHERE") {
			queryFilter = " AND INSTR(LOWER(a.name), ?) > 0"
		} else {
			queryFilter = "WHERE INSTR(LOWER(a.name), ?) > 0"
		}
		folderIDFilter += queryFilter
		folderIDArgs = append(folderIDArgs, strings.ToLower(opts.Query))
	}

	var paginationClause string
	if opts.Limit > 0 {
		if opts.Offset > 0 {
			paginationClause = " LIMIT ? OFFSET ?"
		} else {
			paginationClause = " LIMIT ?"
		}
	} else if opts.Offset > 0 {
		paginationClause = " LIMIT -1 OFFSET ?"
	}

	// Special handling for search queries - use simpler query with relevance ordering
	contentExpr := "a.content"
	if !opts.IncludeContent && !app.allowTypeTagSyntax() {
		contentExpr = "'' as content"
	}

	if opts.Query != "" {
		lowerQuery := strings.ToLower(opts.Query)
		typeFilter := ""
		if app.NoTasks {
			typeFilter = " AND a.type = 'dashboard'"
		}
		querySearch := fmt.Sprintf(`
			WITH RECURSIVE folder_path(id, parent_folder_id, name, path, depth) AS (
				SELECT id, parent_folder_id, name, '/' || name || '/' as path, 0 as depth
				FROM folders
				WHERE parent_folder_id IS NULL

				UNION ALL

				SELECT f.id, f.parent_folder_id, f.name, fp.path || f.name || '/' as path, fp.depth + 1
				FROM folders f
				JOIN folder_path fp ON f.parent_folder_id = fp.id
				WHERE fp.depth < 256
			),
			ranked AS (
				SELECT
					a.id,
					COALESCE(fp.path, '/') as path,
					a.folder_id,
					a.name,
					%s,
					a.created_at,
					a.updated_at,
					a.created_by,
					a.updated_by,
					a.visibility,
					a.type,
					t.last_run_at,
					t.last_run_success,
					t.last_run_duration,
					t.next_run_at,
					t.next_run_type,
					CASE
						WHEN LOWER(a.name) = ? THEN 1
						WHEN INSTR(LOWER(a.name), ?) = 1 THEN 2
						ELSE 3
					END as relevance
				FROM apps a
				LEFT JOIN folder_path fp ON a.folder_id = fp.id
				LEFT JOIN task_runs t ON t.task_id = a.id AND a.type = 'task'
				WHERE INSTR(LOWER(a.name), ?) > 0%s
			)
			SELECT
				id, path, folder_id, name, content, created_at, updated_at,
				created_by, updated_by, visibility, type,
				last_run_at, last_run_success, last_run_duration, next_run_at, next_run_type
			FROM ranked
			ORDER BY relevance ASC, name ASC%s`, contentExpr, typeFilter, paginationClause)

		// Args: apps exact, apps prefix, apps contains
		searchArgs := []interface{}{
			lowerQuery, lowerQuery, lowerQuery,
		}
		if opts.Limit > 0 {
			searchArgs = append(searchArgs, opts.Limit)
			if opts.Offset > 0 {
				searchArgs = append(searchArgs, opts.Offset)
			}
		} else if opts.Offset > 0 {
			searchArgs = append(searchArgs, opts.Offset)
		}

		apps, knownByID, err := scanAppsQuery(ctx, app, opts.IncludeContent, querySearch, searchArgs...)
		if err != nil {
			return api.AppsResponse{}, fmt.Errorf("error listing apps: %w", err)
		}

		pageSize := opts.Limit
		if pageSize == 0 {
			pageSize = len(apps)
			if pageSize == 0 {
				pageSize = 1
			}
		}
		page := 1
		if pageSize > 0 && opts.Offset > 0 {
			page = (opts.Offset / pageSize) + 1
		}

		var deprecatedSyntax *api.DeprecatedSyntaxSummary
		if opts.IncludeDeprecatedSummary {
			deprecatedSyntax, err = computeDeprecatedSyntaxSummary(app, ctx, knownByID)
			if err != nil {
				return api.AppsResponse{}, fmt.Errorf("error checking deprecated syntax: %w", err)
			}
		}

		return api.AppsResponse{
			Apps:             apps,
			Page:             page,
			PageSize:         pageSize,
			DeprecatedSyntax: deprecatedSyntax,
		}, nil
	}

	// Build the query with recursive CTE for folder paths
	queryWithFolders := fmt.Sprintf(`
		WITH RECURSIVE folder_path(id, parent_folder_id, name, path, depth) AS (
			SELECT id, parent_folder_id, name, '/' || name || '/' as path, 0 as depth
			FROM folders
			WHERE parent_folder_id IS NULL

			UNION ALL

			SELECT f.id, f.parent_folder_id, f.name, fp.path || f.name || '/' as path, fp.depth + 1
			FROM folders f
			JOIN folder_path fp ON f.parent_folder_id = fp.id
			WHERE fp.depth < 256
		)
		SELECT
			a.id,
			COALESCE(fp.path, '/') as path,
			a.folder_id,
			a.name,
			%s,
			a.created_at,
			a.updated_at,
			a.created_by,
			a.updated_by,
			a.visibility,
			a.type,
			t.last_run_at,
			t.last_run_success,
			t.last_run_duration,
			t.next_run_at,
			t.next_run_type
		FROM apps a
		LEFT JOIN folder_path fp ON a.folder_id = fp.id
		LEFT JOIN task_runs t ON t.task_id = a.id AND a.type = 'task'
		%s

		UNION ALL

		SELECT
			f.id,
			COALESCE(fp.path, '/') as path,
			f.parent_folder_id as folder_id,
			f.name as name,
			'' as content,
			f.created_at,
			f.updated_at,
			f.created_by,
			f.updated_by,
			NULL as visibility,
			'_folder' as type,
			NULL as last_run_at,
			NULL as last_run_success,
			NULL as last_run_duration,
			NULL as next_run_at,
			NULL as next_run_type
		FROM folders f
		LEFT JOIN folder_path fp ON f.parent_folder_id = fp.id
		WHERE f.parent_folder_id %s
		ORDER BY type, %s %s%s`, contentExpr, folderIDFilter,
		func() string {
			if path == "/" || path == "" {
				return "IS NULL"
			}
			return "= (SELECT id FROM folder_path WHERE path = ?)"
		}(), orderColumn, order, paginationClause)

	queryAppsOnly := fmt.Sprintf(`
		WITH RECURSIVE folder_path(id, parent_folder_id, name, path, depth) AS (
			SELECT id, parent_folder_id, name, '/' || name || '/' as path, 0 as depth
			FROM folders
			WHERE parent_folder_id IS NULL

			UNION ALL

			SELECT f.id, f.parent_folder_id, f.name, fp.path || f.name || '/' as path, fp.depth + 1
			FROM folders f
			JOIN folder_path fp ON f.parent_folder_id = fp.id
			WHERE fp.depth < 256
		)
		SELECT
			a.id,
			COALESCE(fp.path, '/') as path,
			a.folder_id,
			a.name,
			%s,
			a.created_at,
			a.updated_at,
			a.created_by,
			a.updated_by,
			a.visibility,
			a.type,
			t.last_run_at,
			t.last_run_success,
			t.last_run_duration,
			t.next_run_at,
			t.next_run_type
		FROM apps a
		LEFT JOIN folder_path fp ON a.folder_id = fp.id
		LEFT JOIN task_runs t ON t.task_id = a.id AND a.type = 'task'
		%s

		UNION ALL

		SELECT
			f.id,
			COALESCE(fp.path, '/') as path,
			f.parent_folder_id as folder_id,
			f.name as name,
			'' as content,
			f.created_at,
			f.updated_at,
			f.created_by,
			f.updated_by,
			NULL as visibility,
			'_folder' as type,
			NULL as last_run_at,
			NULL as last_run_success,
			NULL as last_run_duration,
			NULL as next_run_at,
			NULL as next_run_type
		FROM folders f
		LEFT JOIN folder_path fp ON f.parent_folder_id = fp.id
		WHERE %s
		ORDER BY type, %s %s%s`, contentExpr, folderIDFilter,
		func() string {
			// Build folder filter for recursive mode
			if path == "/" || path == "" {
				return "1=1" // Include all folders
			} else {
				// Include folders at the path or in subfolders
				return "SUBSTR(COALESCE(fp.path, '/'), 1, LENGTH(?)) = ?"
			}
		}(), orderColumn, order, paginationClause)

	// Prepare arguments
	args := folderIDArgs
	if opts.IncludeSubfolders && path != "/" && path != "" {
		// For recursive mode, we need to duplicate path args for the folder query part
		args = append(args, path, path)
	} else if !opts.IncludeSubfolders && path != "/" && path != "" {
		args = append(args, path) // For the folder query in non-recursive mode
	}

	if opts.Limit > 0 {
		args = append(args, opts.Limit)
		if opts.Offset > 0 {
			args = append(args, opts.Offset)
		}
	} else if opts.Offset > 0 {
		args = append(args, opts.Offset)
	}

	var query string
	if opts.IncludeSubfolders {
		query = queryAppsOnly
	} else {
		query = queryWithFolders
	}

	apps, knownByID, err := scanAppsQuery(ctx, app, opts.IncludeContent, query, args...)
	if err != nil {
		err = fmt.Errorf("error listing apps: %w", err)
	}

	// Calculate pagination info from limit/offset
	pageSize := opts.Limit
	if pageSize == 0 {
		pageSize = len(apps)
		if pageSize == 0 {
			pageSize = 1 // Avoid division by zero
		}
	}
	page := 1
	if pageSize > 0 && opts.Offset > 0 {
		page = (opts.Offset / pageSize) + 1
	}

	var deprecatedSyntax *api.DeprecatedSyntaxSummary
	if err == nil && opts.IncludeDeprecatedSummary {
		if opts.IncludeSubfolders && (path == "/" || path == "") && opts.Limit == 0 && opts.Offset == 0 {
			deprecatedSyntax = summarizeDeprecatedSyntaxFromApps(app, apps)
		} else {
			deprecatedSyntax, err = computeDeprecatedSyntaxSummary(app, ctx, knownByID)
			if err != nil {
				err = fmt.Errorf("error checking deprecated syntax: %w", err)
			}
		}
	}

	return api.AppsResponse{
		Apps:             apps,
		Page:             page,
		PageSize:         pageSize,
		DeprecatedSyntax: deprecatedSyntax,
	}, err
}

func scanAppsQuery(ctx context.Context, app *App, includeContent bool, query string, args ...any) ([]api.App, map[string]bool, error) {
	rows, err := app.Sqlite.QueryxContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	apps := []api.App{}
	var knownByID map[string]bool
	if app.allowTypeTagSyntax() {
		knownByID = make(map[string]bool)
	}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		var a AppDbRecord
		if err := rows.StructScan(&a); err != nil {
			return nil, nil, err
		}
		item := api.App{
			ID:         a.ID,
			Path:       a.Path,
			FolderID:   a.FolderID,
			Name:       a.Name,
			CreatedAt:  a.CreatedAt,
			UpdatedAt:  a.UpdatedAt,
			CreatedBy:  a.CreatedBy,
			UpdatedBy:  a.UpdatedBy,
			Visibility: a.Visibility,
			Type:       a.Type,
		}
		if includeContent {
			item.Content = a.Content
		}
		if app.allowTypeTagSyntax() && (a.Type == "dashboard" || a.Type == "task") {
			item.LegacySyntax = ContainsLegacyTypeTagSyntax(a.Content)
			knownByID[a.ID] = item.LegacySyntax
		}
		item.TaskInfo = &api.TaskInfo{
			LastRunAt:       a.LastRunAt,
			LastRunSuccess:  a.LastRunSuccess,
			LastRunDuration: a.LastRunDuration,
			NextRunAt:       a.NextRunAt,
		}
		if a.NextRunType != nil {
			item.TaskInfo.NextRunType = *a.NextRunType
		}
		if app.NoPublicSharing && item.Visibility != nil && *item.Visibility == "public" {
			item.Visibility = nil
		}
		if app.NoPasswordProtectedSharing && item.Visibility != nil && *item.Visibility == "password-protected" {
			item.Visibility = nil
		}
		apps = append(apps, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return apps, knownByID, nil
}

func summarizeDeprecatedSyntaxFromApps(app *App, apps []api.App) *api.DeprecatedSyntaxSummary {
	if !app.allowTypeTagSyntax() {
		return nil
	}
	summary := &api.DeprecatedSyntaxSummary{
		InitSQL: app.InitSQLUsesLegacySyntax,
	}
	for _, a := range apps {
		if !a.LegacySyntax {
			continue
		}
		switch a.Type {
		case "dashboard":
			summary.Dashboards++
		case "task":
			if !app.NoTasks {
				summary.Tasks++
			}
		}
	}
	if summary.Dashboards == 0 && summary.Tasks == 0 && !summary.InitSQL {
		return nil
	}
	return summary
}

func computeDeprecatedSyntaxSummary(app *App, ctx context.Context, knownByID map[string]bool) (*api.DeprecatedSyntaxSummary, error) {
	if !app.allowTypeTagSyntax() {
		return nil, nil
	}

	query := "SELECT id, type, content FROM apps WHERE type IN ('dashboard', 'task')"
	if app.NoTasks {
		query = "SELECT id, type, content FROM apps WHERE type = 'dashboard'"
	}
	rows, err := app.Sqlite.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	summary := &api.DeprecatedSyntaxSummary{
		InitSQL: app.InitSQLUsesLegacySyntax,
	}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var id, appType, content string
		if err := rows.Scan(&id, &appType, &content); err != nil {
			return nil, err
		}
		var isLegacy bool
		if known, ok := knownByID[id]; ok {
			isLegacy = known
		} else {
			isLegacy = ContainsLegacyTypeTagSyntax(content)
		}
		if !isLegacy {
			continue
		}
		switch appType {
		case "dashboard":
			summary.Dashboards++
		case "task":
			summary.Tasks++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if summary.Dashboards == 0 && summary.Tasks == 0 && !summary.InitSQL {
		return nil, nil
	}
	return summary, nil
}
