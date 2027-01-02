// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

const (
	maxFolderDepth      = 64
	stateHandlerTimeout = 30 * time.Second
)

// getFolderDepth returns the nesting depth of folderID (0 for root nil, 1 for direct child of root).
func getFolderDepth(q sqlx.QueryerContext, ctx context.Context, folderID *string) (int, error) {
	if folderID == nil {
		return 0, nil
	}
	var depth int
	err := sqlx.GetContext(ctx, q, &depth, `
		WITH RECURSIVE anc(id, parent_folder_id) AS (
			SELECT id, parent_folder_id FROM folders WHERE id = $1
			UNION
			SELECT f.id, f.parent_folder_id FROM folders f
			JOIN anc a ON f.id = a.parent_folder_id
			WHERE a.parent_folder_id IS NOT NULL
		)
		SELECT COUNT(*) FROM anc
	`, *folderID)
	return depth, err
}

// getFolderSubtreeHeight returns the maximum descendant depth below folderID (0 for a leaf folder).
func getFolderSubtreeHeight(q sqlx.QueryerContext, ctx context.Context, folderID string) (int, error) {
	var height int
	err := sqlx.GetContext(ctx, q, &height, `
		WITH RECURSIVE sub(id, depth) AS (
			SELECT id, 0 FROM folders WHERE id = $1
			UNION
			SELECT f.id, s.depth + 1 FROM folders f
			JOIN sub s ON f.parent_folder_id = s.id
			WHERE s.depth < $2
		)
		SELECT COALESCE(MAX(depth), 0) FROM sub
	`, folderID, maxFolderDepth)
	return height, err
}

// isFolderInSubtree reports whether destFolderID equals folderID or has folderID as an ancestor.
// Uses UNION (deduplicating) so it always terminates even if a cycle exists in the database.
func isFolderInSubtree(q sqlx.QueryerContext, ctx context.Context, folderID, destFolderID string) (bool, error) {
	if folderID == destFolderID {
		return true, nil
	}
	var isCircular bool
	err := sqlx.GetContext(ctx, q, &isCircular, `
		WITH RECURSIVE folder_ancestors(id) AS (
			SELECT id FROM folders WHERE id = $1
			UNION
			SELECT f.parent_folder_id FROM folders f
			JOIN folder_ancestors fa ON f.id = fa.id
			WHERE f.parent_folder_id IS NOT NULL
		)
		SELECT EXISTS(SELECT 1 FROM folder_ancestors WHERE id = $2)
	`, destFolderID, folderID)
	return isCircular, err
}

func sameFolderPtr(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

type CreateFolderRequest struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type MoveItemsRequest struct {
	Apps    []string `json:"apps"`
	Folders []string `json:"folders"`
	Path    string   `json:"path"`
}

// ResolveFolderPath resolves a folder path to a folder ID
// Returns nil for root path ("/") or empty path
// Supports trailing slashes (e.g., "/Marketing/" is equivalent to "/Marketing")
func ResolveFolderPath(app *App, ctx context.Context, path string) (*string, error) {
	// Root path or empty path
	if path == "" || path == "/" {
		return nil, nil
	}

	// Remove leading slash if present
	if path[0] == '/' {
		path = path[1:]
	}

	// Remove trailing slash if present
	if len(path) > 0 && path[len(path)-1] == '/' {
		path = path[:len(path)-1]
	}

	// If path is now empty, it was just "/"
	if path == "" {
		return nil, nil
	}

	// Split path into components
	components := []string{}
	for _, component := range strings.Split(path, "/") {
		if component != "" {
			components = append(components, component)
		}
	}

	if len(components) == 0 {
		return nil, nil
	}

	// Walk the path from root
	var currentFolderID *string = nil
	for _, folderName := range components {
		var folderID string
		err := app.Sqlite.GetContext(ctx, &folderID, `
			SELECT id FROM folders WHERE parent_folder_id IS NOT DISTINCT FROM $1 AND name = $2
		`, currentFolderID, folderName)
		if err != nil {
			return nil, fmt.Errorf("folder not found in path '%s': %w", path, err)
		}
		currentFolderID = &folderID
	}

	return currentFolderID, nil
}

// ResolveFolderIDToPath resolves a folder ID to its full path
// Returns "/" for root folder (nil folderID) or empty path
func ResolveFolderIDToPath(app *App, ctx context.Context, folderID *string) (string, error) {
	// Root folder
	if folderID == nil {
		return "/", nil
	}

	// Build path by walking up the folder hierarchy with cycle and depth protection
	var pathComponents []string
	visited := make(map[string]struct{})
	currentFolderID := folderID

	for currentFolderID != nil {
		if _, seen := visited[*currentFolderID]; seen {
			return "", fmt.Errorf("circular folder reference detected at folder %s", *currentFolderID)
		}
		if len(visited) >= maxFolderDepth {
			return "", fmt.Errorf("folder nesting depth exceeded maximum (%d)", maxFolderDepth)
		}
		visited[*currentFolderID] = struct{}{}
		var folderInfo struct {
			Name           string  `db:"name"`
			ParentFolderID *string `db:"parent_folder_id"`
		}

		err := app.Sqlite.GetContext(ctx, &folderInfo, `
			SELECT name, parent_folder_id FROM folders WHERE id = $1
		`, *currentFolderID)

		if err != nil {
			return "", fmt.Errorf("failed to get folder info: %w", err)
		}

		pathComponents = append([]string{folderInfo.Name}, pathComponents...)
		currentFolderID = folderInfo.ParentFolderID
	}

	if len(pathComponents) == 0 {
		return "/", nil
	}

	return "/" + strings.Join(pathComponents, "/") + "/", nil
}

func CreateFolder(app *App, ctx context.Context, req CreateFolderRequest) (FolderListItem, error) {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return FolderListItem{}, fmt.Errorf("no actor in context")
	}

	// Validate folder name
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		return FolderListItem{}, fmt.Errorf("folder name cannot be empty")
	}
	if len(req.Name) > MaxObjectNameLength {
		return FolderListItem{}, fmt.Errorf("folder name exceeds maximum length (%d characters)", MaxObjectNameLength)
	}
	if strings.Contains(req.Name, "/") {
		return FolderListItem{}, fmt.Errorf("folder name cannot contain slashes")
	}

	// Resolve parent path to folder ID
	parentFolderID, err := ResolveFolderPath(app, ctx, req.Path)
	if err != nil {
		return FolderListItem{}, fmt.Errorf("error resolving parent path: %w", err)
	}

	// Enforce maximum folder nesting depth
	parentDepth, err := getFolderDepth(app.Sqlite, ctx, parentFolderID)
	if err != nil {
		return FolderListItem{}, fmt.Errorf("error checking folder depth: %w", err)
	}
	if parentDepth >= maxFolderDepth {
		return FolderListItem{}, fmt.Errorf("folder nesting depth exceeds maximum (%d)", maxFolderDepth)
	}

	// Check if a folder with the same parent folder and name already exists
	var count int
	err = app.Sqlite.GetContext(ctx, &count, `
		SELECT COUNT(*) FROM folders WHERE parent_folder_id IS NOT DISTINCT FROM $1 AND name = $2
	`, parentFolderID, req.Name)
	if err != nil {
		return FolderListItem{}, fmt.Errorf("error checking for duplicate folder: %w", err)
	}
	if count > 0 {
		parentDesc := "root"
		if parentFolderID != nil {
			parentDesc = fmt.Sprintf("path '%s'", req.Path)
		}
		return FolderListItem{}, fmt.Errorf("a folder with the name '%s' already exists in %s", req.Name, parentDesc)
	}

	// Generate a unique ID for the folder
	id := uuid.New().String()
	now := time.Now()

	// Create the payload and submit to NATS
	payload := CreateFolderPayload{
		ID:             id,
		ParentFolderID: parentFolderID,
		Name:           req.Name,
		Timestamp:      now,
		CreatedBy:      actor.String(),
	}

	err = app.SubmitState(ctx, "create_folder", payload)
	if err != nil {
		return FolderListItem{}, fmt.Errorf("error creating folder: %w", err)
	}

	// Verify this folder was actually created and not rejected by the uniqueness constraint
	// due to a concurrent creation race.
	var created bool
	err = app.Sqlite.GetContext(ctx, &created, `SELECT EXISTS(SELECT 1 FROM folders WHERE id = $1)`, id)
	if err != nil {
		return FolderListItem{}, fmt.Errorf("error verifying folder creation: %w", err)
	}
	if !created {
		if parentFolderID != nil {
			var parentExists bool
			if pErr := app.Sqlite.GetContext(ctx, &parentExists, `SELECT EXISTS(SELECT 1 FROM folders WHERE id = $1)`, *parentFolderID); pErr == nil && !parentExists {
				return FolderListItem{}, fmt.Errorf("parent folder no longer exists")
			}
		}
		parentDesc := "root"
		if parentFolderID != nil {
			parentDesc = fmt.Sprintf("path '%s'", req.Path)
		}
		return FolderListItem{}, fmt.Errorf("a folder with the name '%s' already exists in %s", req.Name, parentDesc)
	}

	// Return the created folder
	return FolderListItem{
		ID:             id,
		ParentFolderID: parentFolderID,
		Name:           req.Name,
		CreatedAt:      now,
		UpdatedAt:      now,
		CreatedBy:      &actor.ID,
		UpdatedBy:      &actor.ID,
	}, nil
}

func DeleteFolder(app *App, ctx context.Context, id string) error {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}

	// Check if folder exists before submitting the event
	var exists bool
	err := app.Sqlite.GetContext(ctx, &exists, `SELECT EXISTS(SELECT 1 FROM folders WHERE id = $1)`, id)
	if err != nil {
		return fmt.Errorf("error checking folder existence: %w", err)
	}
	if !exists {
		return fmt.Errorf("folder not found")
	}

	// Create the payload and submit to NATS
	payload := DeleteFolderPayload{
		ID:        id,
		Timestamp: time.Now(),
		DeletedBy: actor.String(),
	}

	err = app.SubmitState(ctx, "delete_folder", payload)
	if err != nil {
		return fmt.Errorf("error deleting folder: %w", err)
	}

	return nil
}

func MoveItems(app *App, ctx context.Context, req MoveItemsRequest) error {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}

	// Validate that we have items to move
	if len(req.Apps) == 0 && len(req.Folders) == 0 {
		return fmt.Errorf("no items to move")
	}

	// Resolve destination path to folder ID
	toFolderID, err := ResolveFolderPath(app, ctx, req.Path)
	if err != nil {
		return fmt.Errorf("error resolving destination path: %w", err)
	}

	// Validate that all apps and folders exist before submitting the event
	for _, appID := range req.Apps {
		if appID == "" {
			continue
		}
		var exists bool
		err := app.Sqlite.GetContext(ctx, &exists, `SELECT EXISTS(SELECT 1 FROM apps WHERE id = $1)`, appID)
		if err != nil {
			return fmt.Errorf("error checking app existence: %w", err)
		}
		if !exists {
			return fmt.Errorf("app %s not found", appID)
		}
	}

	destDepth, err := getFolderDepth(app.Sqlite, ctx, toFolderID)
	if err != nil {
		return fmt.Errorf("error checking destination folder depth: %w", err)
	}

	seenMovedFolderNames := make(map[string]string, len(req.Folders))
	for _, folderID := range req.Folders {
		if folderID == "" {
			continue
		}
		var exists bool
		err := app.Sqlite.GetContext(ctx, &exists, `SELECT EXISTS(SELECT 1 FROM folders WHERE id = $1)`, folderID)
		if err != nil {
			return fmt.Errorf("error checking folder existence: %w", err)
		}
		if !exists {
			return fmt.Errorf("folder %s not found", folderID)
		}

		// Check for circular references - prevent moving a folder into itself or its own subtree
		if toFolderID != nil {
			isCircular, err := isFolderInSubtree(app.Sqlite, ctx, folderID, *toFolderID)
			if err != nil {
				return fmt.Errorf("error checking for circular reference for folder %s: %w", folderID, err)
			}
			if isCircular {
				return fmt.Errorf("cannot move folder into its own subtree")
			}
		}

		// Enforce maximum folder nesting depth including moved folder's subtree
		subHeight, err := getFolderSubtreeHeight(app.Sqlite, ctx, folderID)
		if err != nil {
			return fmt.Errorf("error checking moved folder depth: %w", err)
		}
		if destDepth+1+subHeight > maxFolderDepth {
			return fmt.Errorf("folder nesting depth exceeds maximum (%d)", maxFolderDepth)
		}

		// Check for duplicate folder names in destination and among the moved batch itself
		var folderName string
		err = app.Sqlite.GetContext(ctx, &folderName, `SELECT name FROM folders WHERE id = $1`, folderID)
		if err != nil {
			return fmt.Errorf("error getting folder name: %w", err)
		}
		if prevID, dup := seenMovedFolderNames[folderName]; dup && prevID != folderID {
			destinationDesc := "root"
			if toFolderID != nil {
				destinationDesc = "this location"
			}
			return fmt.Errorf("a folder with the name '%s' already exists in %s", folderName, destinationDesc)
		}
		seenMovedFolderNames[folderName] = folderID

		var duplicateCount int
		err = app.Sqlite.GetContext(ctx, &duplicateCount, `
			SELECT COUNT(*) FROM folders
			WHERE parent_folder_id IS NOT DISTINCT FROM $1 AND name = $2 AND id != $3
		`, toFolderID, folderName, folderID)
		if err != nil {
			return fmt.Errorf("error checking for duplicate folder name: %w", err)
		}
		if duplicateCount > 0 {
			destinationDesc := "root"
			if toFolderID != nil {
				destinationDesc = "this location"
			}
			return fmt.Errorf("a folder with the name '%s' already exists in %s", folderName, destinationDesc)
		}
	}

	// Create the payload and submit to NATS
	payload := MoveItemsPayload{
		Apps:       req.Apps,
		Folders:    req.Folders,
		Path:       req.Path,
		ToFolderID: toFolderID,
		Timestamp:  time.Now(),
		MovedBy:    actor.String(),
	}

	err = app.SubmitState(ctx, "move_items", payload)
	if err != nil {
		return fmt.Errorf("error moving items: %w", err)
	}

	// Verify moved folders were not rejected by concurrent conflict/cycle checks in HandleMoveItems
	for _, folderID := range req.Folders {
		if folderID == "" {
			continue
		}
		var current struct {
			Name           string  `db:"name"`
			ParentFolderID *string `db:"parent_folder_id"`
		}
		if err := app.Sqlite.GetContext(ctx, &current, `SELECT name, parent_folder_id FROM folders WHERE id = $1`, folderID); err != nil {
			continue
		}
		if !sameFolderPtr(current.ParentFolderID, toFolderID) {
			if toFolderID != nil {
				if isCircular, err := isFolderInSubtree(app.Sqlite, ctx, folderID, *toFolderID); err == nil && isCircular {
					return fmt.Errorf("cannot move folder into its own subtree")
				}
			}
			var dupExists bool
			if err := app.Sqlite.GetContext(ctx, &dupExists, `
				SELECT EXISTS(SELECT 1 FROM folders WHERE parent_folder_id IS NOT DISTINCT FROM $1 AND name = $2 AND id != $3)
			`, toFolderID, current.Name, folderID); err == nil && dupExists {
				destinationDesc := "root"
				if toFolderID != nil {
					destinationDesc = "this location"
				}
				return fmt.Errorf("a folder with the name '%s' already exists in %s", current.Name, destinationDesc)
			}
		}
	}

	return nil
}

type RenameFolderRequest struct {
	Name string `json:"name"`
}

func RenameFolder(app *App, ctx context.Context, id string, req RenameFolderRequest) error {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}

	// Validate folder name
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		return fmt.Errorf("folder name cannot be empty")
	}
	if len(req.Name) > MaxObjectNameLength {
		return fmt.Errorf("folder name exceeds maximum length (%d characters)", MaxObjectNameLength)
	}
	if strings.Contains(req.Name, "/") {
		return fmt.Errorf("folder name cannot contain slashes")
	}

	// Check if folder exists
	var exists bool
	err := app.Sqlite.GetContext(ctx, &exists, `SELECT EXISTS(SELECT 1 FROM folders WHERE id = $1)`, id)
	if err != nil {
		return fmt.Errorf("error checking folder existence: %w", err)
	}
	if !exists {
		return fmt.Errorf("folder not found")
	}

	// Get the folder's parent to check for duplicate names
	var parentFolderID *string
	err = app.Sqlite.GetContext(ctx, &parentFolderID, `SELECT parent_folder_id FROM folders WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("error getting folder parent: %w", err)
	}

	// Check if a folder with the same parent folder and name already exists
	var count int
	err = app.Sqlite.GetContext(ctx, &count, `
		SELECT COUNT(*) FROM folders WHERE parent_folder_id IS NOT DISTINCT FROM $1 AND name = $2 AND id != $3
	`, parentFolderID, req.Name, id)
	if err != nil {
		return fmt.Errorf("error checking for duplicate folder name: %w", err)
	}
	if count > 0 {
		parentDesc := "root"
		if parentFolderID != nil {
			parentDesc = "this location"
		}
		return fmt.Errorf("a folder with the name '%s' already exists in %s", req.Name, parentDesc)
	}

	// Create the payload and submit to NATS
	payload := RenameFolderPayload{
		ID:        id,
		Name:      req.Name,
		Timestamp: time.Now(),
		RenamedBy: actor.String(),
	}

	err = app.SubmitState(ctx, "rename_folder", payload)
	if err != nil {
		return fmt.Errorf("error renaming folder: %w", err)
	}

	// Verify rename was not rejected by concurrent duplicate name check in HandleRenameFolder
	var actualName string
	if err := app.Sqlite.GetContext(ctx, &actualName, `SELECT name FROM folders WHERE id = $1`, id); err == nil && actualName != req.Name {
		var dupExists bool
		if err := app.Sqlite.GetContext(ctx, &dupExists, `
			SELECT EXISTS(SELECT 1 FROM folders WHERE parent_folder_id IS NOT DISTINCT FROM $1 AND name = $2 AND id != $3)
		`, parentFolderID, req.Name, id); err == nil && dupExists {
			parentDesc := "root"
			if parentFolderID != nil {
				parentDesc = "this location"
			}
			return fmt.Errorf("a folder with the name '%s' already exists in %s", req.Name, parentDesc)
		}
	}

	return nil
}

// Event payloads for NATS
type CreateFolderPayload struct {
	ID             string    `json:"id"`
	ParentFolderID *string   `json:"parentFolderId"`
	Name           string    `json:"name"`
	Timestamp      time.Time `json:"timestamp"`
	CreatedBy      string    `json:"createdBy"`
}

type DeleteFolderPayload struct {
	ID        string    `json:"id"`
	Timestamp time.Time `json:"timestamp"`
	DeletedBy string    `json:"deletedBy"`
}

type MoveItemsPayload struct {
	Apps       []string  `json:"apps"`
	Folders    []string  `json:"folders"`
	Path       string    `json:"path"`
	ToFolderID *string   `json:"toFolderId"`
	Timestamp  time.Time `json:"timestamp"`
	MovedBy    string    `json:"movedBy"`
}

type RenameFolderPayload struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Timestamp time.Time `json:"timestamp"`
	RenamedBy string    `json:"renamedBy"`
}

// Event handlers
func HandleCreateFolder(app *App, data []byte) bool {
	var payload CreateFolderPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal create folder payload", slog.Any("error", err))
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), stateHandlerTimeout)
	defer cancel()

	tx, err := app.Sqlite.BeginTxx(ctx, nil)
	if err != nil {
		app.Logger.Error("failed to begin transaction for folder creation", slog.Any("error", err))
		return false
	}
	defer func() { _ = tx.Rollback() }()

	if payload.ParentFolderID != nil {
		var parentExists bool
		if err := tx.GetContext(ctx, &parentExists, `SELECT EXISTS(SELECT 1 FROM folders WHERE id = $1)`, *payload.ParentFolderID); err != nil {
			app.Logger.Error("failed to check parent folder existence", slog.String("parentFolderId", *payload.ParentFolderID), slog.Any("error", err))
			return false
		}
		if !parentExists {
			app.Logger.Warn("ignoring create_folder event because parent folder no longer exists", slog.String("parentFolderId", *payload.ParentFolderID))
			return true
		}
		parentDepth, err := getFolderDepth(tx, ctx, payload.ParentFolderID)
		if err != nil {
			app.Logger.Error("failed to check parent folder depth", slog.String("parentFolderId", *payload.ParentFolderID), slog.Any("error", err))
			return false
		}
		if parentDepth >= maxFolderDepth {
			app.Logger.Warn("ignoring create_folder event because folder depth limit exceeded", slog.String("parentFolderId", *payload.ParentFolderID))
			return true
		}
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO folders (
			id, parent_folder_id, name, created_at, updated_at, created_by, updated_by
		) VALUES ($1, $2, $3, $4, $4, $5, $5) ON CONFLICT DO NOTHING`,
		payload.ID, payload.ParentFolderID, payload.Name, payload.Timestamp, payload.CreatedBy,
	)
	if err != nil {
		app.Logger.Error("failed to insert folder into DB", slog.Any("error", err))
		return false
	}
	if err := tx.Commit(); err != nil {
		app.Logger.Error("failed to commit folder creation", slog.Any("error", err))
		return false
	}
	return true
}

func HandleDeleteFolder(app *App, data []byte) bool {
	var payload DeleteFolderPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal delete folder payload", slog.Any("error", err))
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), stateHandlerTimeout)
	defer cancel()

	tx, err := app.Sqlite.BeginTxx(ctx, nil)
	if err != nil {
		app.Logger.Error("failed to begin transaction for folder deletion", slog.Any("error", err))
		return false
	}
	defer func() { _ = tx.Rollback() }()

	// Execute DELETE as the first statement in the transaction so SQLite immediately acquires
	// a write lock (honoring busy_timeout instead of risking a DEFERRED read-to-write
	// SQLITE_BUSY_SNAPSHOT), and use UNION (deduplicating) so a cyclic parent reference
	// cannot cause infinite recursion.
	var deletedApps []struct {
		ID   string `db:"id"`
		Type string `db:"type"`
	}
	if err := tx.SelectContext(ctx, &deletedApps, `
		WITH RECURSIVE folder_tree(id) AS (
			SELECT id FROM folders WHERE id = $1
			UNION
			SELECT f.id FROM folders f JOIN folder_tree ft ON f.parent_folder_id = ft.id
		)
		DELETE FROM apps WHERE folder_id IN (SELECT id FROM folder_tree)
		RETURNING id, type
	`, payload.ID); err != nil {
		app.Logger.Error("failed to delete apps in folder", slog.Any("error", err))
		return false
	}

	result, err := tx.ExecContext(ctx, `
		WITH RECURSIVE folder_tree(id) AS (
			SELECT id FROM folders WHERE id = $1
			UNION
			SELECT f.id FROM folders f JOIN folder_tree ft ON f.parent_folder_id = ft.id
		)
		DELETE FROM folders WHERE id IN (SELECT id FROM folder_tree)
	`, payload.ID)
	if err != nil {
		app.Logger.Error("failed to delete folder from DB", slog.Any("error", err))
		return false
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		app.Logger.Error("failed to get rows affected for folder deletion", slog.Any("error", err))
		return false
	}
	if rowsAffected == 0 {
		app.Logger.Warn("folder not found for deletion", slog.String("folderId", payload.ID))
	}

	if err := tx.Commit(); err != nil {
		app.Logger.Error("failed to commit folder deletion", slog.Any("error", err))
		return false
	}

	for _, deleted := range deletedApps {
		if deleted.Type == "dashboard" {
			app.InvalidateDashboardThumbnail(deleted.ID)
		}
	}

	// Find orphaned task_runs (those without matching apps) and unschedule them
	var orphanedTaskIDs []string
	err = app.Sqlite.Select(&orphanedTaskIDs, `
		SELECT task_id FROM task_runs
		WHERE task_id NOT IN (SELECT id FROM apps WHERE type = 'task')
	`)
	if err != nil {
		app.Logger.Error("failed to find orphaned task_runs", slog.Any("error", err))
	} else {
		// Unschedule orphaned tasks
		for _, taskID := range orphanedTaskIDs {
			unscheduleTask(app, taskID)
		}

		// Clean up orphaned task_runs
		if len(orphanedTaskIDs) > 0 {
			_, err = app.Sqlite.Exec(`
				DELETE FROM task_runs
				WHERE task_id NOT IN (SELECT id FROM apps WHERE type = 'task')
			`)
			if err != nil {
				app.Logger.Error("failed to clean up orphaned task_runs", slog.Any("error", err))
			}
		}
	}

	return true
}

func HandleMoveItems(app *App, data []byte) bool {
	var payload MoveItemsPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal move items payload", slog.Any("error", err))
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), stateHandlerTimeout)
	defer cancel()

	// Start a transaction to ensure atomicity
	tx, err := app.Sqlite.BeginTxx(ctx, nil)
	if err != nil {
		app.Logger.Error("failed to begin transaction", slog.Any("error", err))
		return false
	}
	defer func() { _ = tx.Rollback() }()

	// Verify destination folder still exists so a concurrent delete cannot cause
	// an FK failure that blocks the ordered state consumer.
	if payload.ToFolderID != nil {
		var destExists bool
		if err := tx.GetContext(ctx, &destExists, `SELECT EXISTS(SELECT 1 FROM folders WHERE id = $1)`, *payload.ToFolderID); err != nil {
			if app.Logger != nil {
				app.Logger.Error("failed to check destination folder existence", slog.String("toFolderId", *payload.ToFolderID), slog.Any("error", err))
			}
			return false
		}
		if !destExists {
			if app.Logger != nil {
				app.Logger.Warn("ignoring move_items event because destination folder no longer exists", slog.String("toFolderId", *payload.ToFolderID))
			}
			return true
		}
	}

	destDepth, err := getFolderDepth(tx, ctx, payload.ToFolderID)
	if err != nil {
		app.Logger.Error("failed to check destination folder depth", slog.Any("error", err))
		return false
	}

	// Move apps
	for _, appID := range payload.Apps {
		if appID == "" {
			continue
		}

		result, err := tx.ExecContext(ctx, `
			UPDATE apps
			SET folder_id = $1, updated_at = $2, updated_by = $3
			WHERE id = $4
		`, payload.ToFolderID, payload.Timestamp, payload.MovedBy, appID)

		if err != nil {
			app.Logger.Error("failed to move app", slog.String("appId", appID), slog.Any("error", err))
			return false
		}

		rowsAffected, err := result.RowsAffected()
		if err != nil {
			app.Logger.Error("failed to get rows affected for app", slog.String("appId", appID), slog.Any("error", err))
			return false
		}

		if rowsAffected == 0 {
			app.Logger.Warn("app not found for move", slog.String("appId", appID))
		}
	}

	// Move folders
	for _, folderID := range payload.Folders {
		if folderID == "" {
			continue
		}

		// Check for circular references - prevent moving a folder into itself or its own subtree
		if payload.ToFolderID != nil {
			isCircular, err := isFolderInSubtree(tx, ctx, folderID, *payload.ToFolderID)
			if err != nil {
				app.Logger.Error("failed to check for circular reference", slog.String("folderId", folderID), slog.Any("error", err))
				return false
			}
			if isCircular {
				app.Logger.Warn("ignoring move_items event that would move folder into its own subtree", slog.String("folderId", folderID))
				return true
			}
		}

		subHeight, err := getFolderSubtreeHeight(tx, ctx, folderID)
		if err != nil {
			app.Logger.Error("failed to check moved folder subtree height", slog.String("folderId", folderID), slog.Any("error", err))
			return false
		}
		if destDepth+1+subHeight > maxFolderDepth {
			app.Logger.Warn("ignoring move_items event because folder depth limit exceeded", slog.String("folderId", folderID))
			return true
		}

		// Enforce folder name uniqueness in the destination inside the state transaction
		var dupExists bool
		if err := tx.GetContext(ctx, &dupExists, `
			SELECT EXISTS(
				SELECT 1 FROM folders dest
				JOIN folders src ON src.id = $2
				WHERE dest.parent_folder_id IS NOT DISTINCT FROM $1 AND dest.name = src.name AND dest.id != $2
			)
		`, payload.ToFolderID, folderID); err != nil {
			app.Logger.Error("failed to check for duplicate folder name in destination", slog.String("folderId", folderID), slog.Any("error", err))
			return false
		}
		if dupExists {
			app.Logger.Warn("ignoring move_items event due to duplicate folder name in destination", slog.String("folderId", folderID))
			return true
		}

		// Update the folder itself
		result, err := tx.ExecContext(ctx, `
			UPDATE folders
			SET parent_folder_id = $1, updated_at = $2, updated_by = $3
			WHERE id = $4
		`, payload.ToFolderID, payload.Timestamp, payload.MovedBy, folderID)

		if err != nil {
			app.Logger.Error("failed to move folder", slog.String("folderId", folderID), slog.Any("error", err))
			return false
		}

		rowsAffected, err := result.RowsAffected()
		if err != nil {
			app.Logger.Error("failed to get rows affected for folder", slog.String("folderId", folderID), slog.Any("error", err))
			return false
		}

		if rowsAffected == 0 {
			app.Logger.Warn("folder not found for move", slog.String("folderId", folderID))
		}
	}

	// Commit the transaction
	if err := tx.Commit(); err != nil {
		app.Logger.Error("failed to commit transaction", slog.Any("error", err))
		return false
	}

	return true
}

func HandleRenameFolder(app *App, data []byte) bool {
	var payload RenameFolderPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal rename folder payload", slog.Any("error", err))
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), stateHandlerTimeout)
	defer cancel()

	tx, err := app.Sqlite.BeginTxx(ctx, nil)
	if err != nil {
		app.Logger.Error("failed to begin transaction for folder rename", slog.Any("error", err))
		return false
	}
	defer func() { _ = tx.Rollback() }()

	var dupExists bool
	if err := tx.GetContext(ctx, &dupExists, `
		SELECT EXISTS(
			SELECT 1 FROM folders sibling
			JOIN folders target ON target.id = $2
			WHERE sibling.parent_folder_id IS NOT DISTINCT FROM target.parent_folder_id
			  AND sibling.name = $1
			  AND sibling.id != $2
		)
	`, payload.Name, payload.ID); err != nil {
		app.Logger.Error("failed to check duplicate folder name on rename", slog.Any("error", err))
		return false
	}
	if dupExists {
		app.Logger.Warn("ignoring rename_folder event due to duplicate folder name", slog.String("folderId", payload.ID))
		return true
	}

	_, err = tx.ExecContext(ctx,
		`UPDATE folders
		 SET name = $1, updated_at = $2, updated_by = $3
		 WHERE id = $4`,
		payload.Name, payload.Timestamp, payload.RenamedBy, payload.ID,
	)
	if err != nil {
		app.Logger.Error("failed to rename folder in DB", slog.Any("error", err))
		return false
	}
	if err := tx.Commit(); err != nil {
		app.Logger.Error("failed to commit folder rename", slog.Any("error", err))
		return false
	}
	return true
}
