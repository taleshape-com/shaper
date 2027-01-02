// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"shaper/server/util"
	"strings"

	"github.com/jmoiron/sqlx"
)

func isHeaderRenderType(renderType string) bool {
	return renderType == "dropdown" ||
		renderType == "dropdownMulti" ||
		renderType == "button" ||
		renderType == "datepicker" ||
		renderType == "daterangePicker" ||
		renderType == "input"
}

type sqlExecHooks struct {
	// onBeforeQuery is invoked after allow-list, tab-skip, and hidden-section
	// checks, and before nextIsDownload skipping. Returning stop=true halts
	// execution immediately without executing sqls[queryIndex].
	onBeforeQuery func(queryIndex int, sqlString string) (stop bool, err error)
	// onDownloadDataQuery is invoked when a query is skipped by nextIsDownload.
	onDownloadDataQuery func(queryIndex int, sqlString string)
	// shouldSkipQuery is invoked after allow-list, tab-skip, hidden-section,
	// onBeforeQuery, and nextIsDownload checks. Returning true skips executing
	// sqls[queryIndex] without halting execution.
	shouldSkipQuery func(queryIndex int, sqlString string, hideNextContentSection bool) bool
	// onActiveSQL is invoked for each non-skipped statement before execution.
	onActiveSQL func(sqlString string)
	// onTabActivated is invoked when a tab value becomes active.
	onTabActivated func(tg *tabGroupState, val string)
	// onTabGroupClosed is invoked right after a tab group pops from tabStack.
	onTabGroupClosed func(tg *tabGroupState)
	// Optional metadata statement hooks.
	onSection     func(cols []parsedColumn, queryRows Rows)
	onReload      func(cols []parsedColumn, queryRows Rows) error
	onHeaderImage func(cols []parsedColumn, queryRows Rows)
	onFooterLink  func(cols []parsedColumn, queryRows Rows)
	onCSS         func(cols []parsedColumn, queryRows Rows)
	// onRenderQuery handles non-metadata queries. Returning stop=true halts execution.
	onRenderQuery func(queryIndex int, sqlString string, cols []parsedColumn, queryRows Rows, rInfo renderInfo) (stop bool, err error)
	// runQuery optionally overrides query execution (used by two-phase validation).
	runQuery func(queryIndex int, sqlString string, singleVars map[string]string, multiVars map[string][]string) (Rows, []*sql.ColumnType, error)
}

// sqlExecRunner is the single canonical execution engine for Shaper dashboard SQL,
// shared by QueryDashboard, ValidateDashboardDownload, and StreamQuery*.
type sqlExecRunner struct {
	app             *App
	ctx             context.Context
	conn            *sqlx.Conn
	dashboardID     string
	queryParams     url.Values
	variables       map[string]any
	sqls            []string
	hooks           sqlExecHooks
	inPgTransaction bool

	singleVars             map[string]string
	multiVars              map[string][]string
	definedVars            map[string]bool
	sqlDefaultVars         map[string]any
	tabStack               []*tabGroupState
	nextLabel              string
	nextSubtitle           string
	nextTooltip            string
	nextClass              string
	nextLink               string
	nextLinkNewTab         bool
	hideNextContentSection bool
	nextIsDownload         bool
	nextMarkLines          []MarkLine
	stopped                bool
	usesLegacySyntax       bool
	totalRenderBytes       int64
}

func newSQLExecRunner(
	app *App,
	ctx context.Context,
	conn *sqlx.Conn,
	dashboardID string,
	sqls []string,
	queryParams url.Values,
	variables map[string]any,
	hooks sqlExecHooks,
	inPgTransaction bool,
) (*sqlExecRunner, error) {
	variables = withDefaultRenderMode(variables)
	singleVars, multiVars, err := getTokenVars(variables)
	if err != nil {
		return nil, err
	}
	definedVars := make(map[string]bool, len(singleVars)+len(multiVars))
	for k := range singleVars {
		definedVars[k] = true
	}
	for k := range multiVars {
		definedVars[k] = true
	}
	return &sqlExecRunner{
		app:             app,
		ctx:             ctx,
		conn:            conn,
		dashboardID:     dashboardID,
		queryParams:     queryParams,
		variables:       variables,
		sqls:            sqls,
		hooks:           hooks,
		inPgTransaction: inPgTransaction,
		singleVars:      singleVars,
		multiVars:       multiVars,
		definedVars:     definedVars,
		sqlDefaultVars:  make(map[string]any),
		nextMarkLines:   []MarkLine{},
	}, nil
}

func (r *sqlExecRunner) resetPendingModifiers() {
	r.nextLabel = ""
	r.nextSubtitle = ""
	r.nextTooltip = ""
	r.nextClass = ""
	r.nextLink = ""
	r.nextLinkNewTab = false
	r.nextMarkLines = []MarkLine{}
	r.nextIsDownload = false
	r.hideNextContentSection = false
}

func (r *sqlExecRunner) activateTab(tg *tabGroupState, val string) {
	if !tg.isProtected {
		r.singleVars[tg.varNameLower] = "'" + util.EscapeSQLString(val) + "'"
		r.definedVars[tg.varNameLower] = true
	}
	if r.hooks.onTabActivated != nil {
		r.hooks.onTabActivated(tg, val)
	}
}

func (r *sqlExecRunner) closeTopTabGroup(endIdx int) error {
	tg := r.tabStack[len(r.tabStack)-1]
	if tg.hasFirstTab && tg.firstTabEndIdx == -1 {
		tg.firstTabEndIdx = endIdx
	}
	if !tg.matched && tg.hasFirstTab && !tg.isProtected {
		tg.active = true
		tg.matched = true
		tg.section.ActiveTab = tg.firstTabValue
		r.activateTab(tg, tg.firstTabValue)
		r.resetPendingModifiers()
		if err := r.runRange(tg.firstTabStartIdx, tg.firstTabEndIdx, len(r.tabStack)); err != nil {
			return err
		}
		if r.stopped {
			return nil
		}
	}
	r.tabStack = r.tabStack[:len(r.tabStack)-1]
	r.resetPendingModifiers()
	if r.hooks.onTabGroupClosed != nil {
		r.hooks.onTabGroupClosed(tg)
	}
	return nil
}

func (r *sqlExecRunner) handleTab(cols []parsedColumn, queryRows Rows, queryIndex int) error {
	varName, options, err := parseTabQuery(cols, queryRows)
	if err != nil {
		return err
	}
	varNameLower := strings.ToLower(varName)
	r.resetPendingModifiers()

	var tg *tabGroupState
	if len(r.tabStack) > 0 && r.tabStack[len(r.tabStack)-1].varNameLower == varNameLower {
		tg = r.tabStack[len(r.tabStack)-1]
	} else if len(r.tabStack) >= 2 && r.tabStack[len(r.tabStack)-2].varNameLower == varNameLower {
		// Sibling of outer tab group implicitly closes inner tab group
		if err := r.closeTopTabGroup(queryIndex); err != nil {
			return err
		}
		if r.stopped {
			return nil
		}
		tg = r.tabStack[len(r.tabStack)-1]
	} else {
		if len(r.tabStack) >= MaxTabNestingDepth {
			return fmt.Errorf("maximum tab nesting depth (%d) exceeded", MaxTabNestingDepth)
		}
		tg = newTabGroupState(varName, r.queryParams, r.variables, r.sqlDefaultVars)
		r.tabStack = append(r.tabStack, tg)
	}

	if val, activated := tg.applyTabOptions(options, queryIndex); activated {
		r.activateTab(tg, val)
	}
	return nil
}

func (r *sqlExecRunner) handleTabEnd(queryIndex int) error {
	r.resetPendingModifiers()
	if len(r.tabStack) == 0 {
		return nil
	}
	return r.closeTopTabGroup(queryIndex)
}

func (r *sqlExecRunner) runRange(startIdx int, endIdx int, baseDepth int) error {
	for queryIndex := startIdx; queryIndex < endIdx; queryIndex++ {
		if r.stopped {
			return nil
		}
		sqlString := strings.TrimSpace(r.sqls[queryIndex])
		if sqlString == "" {
			continue
		}

		if err := checkDashboardStatement(r.app, queryIndex, sqlString); err != nil {
			return err
		}
		if r.inPgTransaction && isTransactionControlStatement(sqlString) {
			return fmt.Errorf("Disallowed SQL statement in query %d: transaction control statements are not allowed while PostgreSQL session variables are enabled", queryIndex+1)
		}

		allowTypeTags := r.app.allowTypeTagSyntax()
		wasInInactiveTab := len(r.tabStack) > 0 && !r.tabStack[len(r.tabStack)-1].active
		skipTab, err := shouldSkipInTabStack(r.tabStack, sqlString, allowTypeTags)
		if err != nil {
			return err
		}
		if skipTab {
			continue
		}
		if wasInInactiveTab && isSideEffect(r.app, sqlString) {
			return fmt.Errorf("Error in query %d: side-effect statements cannot open or close tabs", queryIndex+1)
		}

		if r.hideNextContentSection && !canStartSection(sqlString, allowTypeTags) && !isCSSQuery(sqlString, allowTypeTags) {
			continue
		}

		if !wasInInactiveTab && !r.hideNextContentSection && r.hooks.onBeforeQuery != nil {
			stop, err := r.hooks.onBeforeQuery(queryIndex, sqlString)
			if err != nil {
				return err
			}
			if stop {
				r.stopped = true
				return nil
			}
		}

		if r.nextIsDownload {
			if r.hooks.onDownloadDataQuery != nil {
				r.hooks.onDownloadDataQuery(queryIndex, sqlString)
			}
			r.nextIsDownload = false
			continue
		}

		if r.hooks.shouldSkipQuery != nil && r.hooks.shouldSkipQuery(queryIndex, sqlString, r.hideNextContentSection) {
			continue
		}

		if r.hooks.onActiveSQL != nil {
			r.hooks.onActiveSQL(sqlString)
		}

		// Track SET VARIABLE / RESET VARIABLE statements (normalize DuckDB Unicode spaces)
		normSQL := util.NormalizeSQLUnicodeSpaces(sqlString)
		setMatches := setVariableRegex.FindAllStringSubmatch(normSQL, -1)
		for _, m := range setMatches {
			if len(m) > 1 {
				varName := strings.ToLower(m[1])
				r.definedVars[varName] = true
			}
		}
		resetMatches := resetVariableRegex.FindAllStringSubmatch(normSQL, -1)
		for _, m := range resetMatches {
			if len(m) > 1 {
				varName := strings.ToLower(m[1])
				if varName != RenderModeVarName {
					delete(r.definedVars, varName)
				}
				delete(r.sqlDefaultVars, varName)
			}
		}

		var (
			queryRows    Rows
			colTypes     []*sql.ColumnType
			scannedBytes int64
		)
		dashMaxBytes := r.app.dashboardMaxBytes()
		var remainingBudget int64
		if dashMaxBytes > 0 {
			remainingBudget = dashMaxBytes - r.totalRenderBytes
			if remainingBudget <= 0 {
				return fmt.Errorf("%w (%d bytes total across dashboard)", ErrQueryResultTooLarge, dashMaxBytes)
			}
		}
		if r.hooks.runQuery != nil {
			queryRows, colTypes, err = r.hooks.runQuery(queryIndex, sqlString, r.singleVars, r.multiVars)
			if err != nil {
				return err
			}
			if dashMaxBytes > 0 {
				for _, row := range queryRows {
					rem := dashMaxBytes - r.totalRenderBytes
					if rem < 0 {
						rem = 0
					}
					rowBytes, exceeded := estimateRowBytesBounded(row, rem)
					r.totalRenderBytes += rowBytes
					if exceeded || r.totalRenderBytes > dashMaxBytes {
						return fmt.Errorf("%w (%d bytes total across dashboard)", ErrQueryResultTooLarge, dashMaxBytes)
					}
				}
			}
		} else {
			queryRows, colTypes, scannedBytes, err = r.app.runDashboardQueryWithBudget(r.ctx, r.conn, sqlString, queryIndex, r.dashboardID, r.singleVars, r.multiVars, remainingBudget)
			if err != nil {
				return err
			}
			r.totalRenderBytes += scannedBytes
		}
		if len(setMatches) > 0 {
			var varBudget int64
			if dashMaxBytes > 0 {
				varBudget = dashMaxBytes - r.totalRenderBytes
				if varBudget <= 0 {
					return fmt.Errorf("%w (%d bytes total across dashboard)", ErrQueryResultTooLarge, dashMaxBytes)
				}
			}
			varBytes, err := readSQLVariables(r.app, r.ctx, r.conn, setMatches, r.sqlDefaultVars, varBudget)
			if err != nil {
				return err
			}
			r.totalRenderBytes += varBytes
		}

		if isSideEffect(r.app, sqlString) {
			continue
		}

		cols, err := parseColumns(colTypes, r.app.allowTypeTagSyntax())
		if err != nil {
			return fmt.Errorf("Error in query %d: %w", queryIndex+1, err)
		}
		if hasLegacyTypeTagColumns(cols) {
			r.usesLegacySyntax = true
		}
		normBytes, err := validateParsedColumns(cols, queryRows)
		if err != nil {
			return fmt.Errorf("Error in query %d: %w", queryIndex+1, err)
		}
		if normBytes > 0 {
			r.totalRenderBytes += normBytes
			if dashMaxBytes > 0 && r.totalRenderBytes > dashMaxBytes {
				return fmt.Errorf("%w (%d bytes total across dashboard)", ErrQueryResultTooLarge, dashMaxBytes)
			}
		}

		if err := checkTabScannerParity(cols, sqlString, allowTypeTags); err != nil {
			return fmt.Errorf("Error in query %d: %w", queryIndex+1, err)
		}
		if wasInInactiveTab && !isTab(cols) && !isTabEnd(cols) {
			return fmt.Errorf("Error in query %d: query in inactive tab did not produce a valid #tab or #tab.end result", queryIndex+1)
		}

		if isTabEnd(cols) {
			if err := r.handleTabEnd(queryIndex); err != nil {
				return err
			}
			if r.stopped {
				return nil
			}
			continue
		}

		if isTab(cols) {
			if err := r.handleTab(cols, queryRows, queryIndex); err != nil {
				return err
			}
			if r.stopped {
				return nil
			}
			continue
		}

		if isLabel(cols, queryRows) {
			_, labelIndex := findParsedColumnByTag(cols, "LABEL")
			if labelIndex >= 0 {
				r.nextLabel = getParsedStringValue(cols, queryRows, labelIndex)
			}
			_, subtitleIndex := findParsedColumnByTag(cols, "SUBTITLE")
			if subtitleIndex >= 0 {
				r.nextSubtitle = getParsedStringValue(cols, queryRows, subtitleIndex)
			}
			_, tooltipIndex := findParsedColumnByTag(cols, "TOOLTIP")
			if tooltipIndex >= 0 {
				r.nextTooltip = getParsedStringValue(cols, queryRows, tooltipIndex)
			}
			_, classIndex := findParsedColumnByTag(cols, "CLASS")
			if classIndex >= 0 {
				r.nextClass = formatClasses(getParsedStringValue(cols, queryRows, classIndex))
			}
			_, linkIndex := findParsedColumnByTag(cols, "LINK")
			if linkIndex >= 0 {
				r.nextLink = getParsedStringValue(cols, queryRows, linkIndex)
				r.nextLinkNewTab = false
			}
			_, linkNewTabIndex := findParsedColumnByTag(cols, "LINK_NEWTAB")
			if linkNewTabIndex >= 0 {
				r.nextLink = getParsedStringValue(cols, queryRows, linkNewTabIndex)
				r.nextLinkNewTab = true
			}
			continue
		}

		if isSectionTitle(cols, queryRows) {
			r.hideNextContentSection = len(queryRows) == 0
			if r.hooks.onSection != nil {
				r.hooks.onSection(cols, queryRows)
			}
			continue
		}

		if isReload(cols, queryRows) {
			if r.hooks.onReload != nil {
				if err := r.hooks.onReload(cols, queryRows); err != nil {
					return err
				}
			}
			continue
		}

		if isHeaderImage(cols, queryRows) {
			if r.hooks.onHeaderImage != nil {
				r.hooks.onHeaderImage(cols, queryRows)
			}
			continue
		}

		if isFooterLink(cols, queryRows) {
			if r.hooks.onFooterLink != nil {
				r.hooks.onFooterLink(cols, queryRows)
			}
			continue
		}

		if isCSS(cols) {
			if r.hooks.onCSS != nil {
				r.hooks.onCSS(cols, queryRows)
			}
			continue
		}

		if lines, ok := getMarkLines(cols, queryRows); ok {
			r.nextMarkLines = append(r.nextMarkLines, lines...)
			continue
		}

		rInfo := getRenderInfo(cols, queryRows, r.nextLabel, r.nextSubtitle, r.nextTooltip, r.nextMarkLines)

		if rInfo.Download == "csv" || rInfo.Download == "xlsx" || rInfo.Download == "json" {
			r.nextIsDownload = true
		}

		if isHeaderRenderType(rInfo.Type) {
			r.hideNextContentSection = false
		}
		if r.hideNextContentSection {
			r.nextLabel = ""
			r.nextSubtitle = ""
			r.nextTooltip = ""
			r.nextClass = ""
			r.nextLink = ""
			r.nextLinkNewTab = false
			r.nextMarkLines = []MarkLine{}
			continue
		}

		if r.hooks.onRenderQuery != nil {
			stop, err := r.hooks.onRenderQuery(queryIndex, sqlString, cols, queryRows, rInfo)
			if err != nil {
				return err
			}
			if stop {
				r.stopped = true
				return nil
			}
		}

		r.nextLabel = ""
		r.nextSubtitle = ""
		r.nextTooltip = ""
		r.nextClass = ""
		r.nextLink = ""
		r.nextLinkNewTab = false
		r.nextMarkLines = []MarkLine{}
	}

	for !r.stopped && len(r.tabStack) > baseDepth {
		if err := r.closeTopTabGroup(endIdx); err != nil {
			return err
		}
	}
	return nil
}

func (r *sqlExecRunner) collectVarsForQuery(cols []parsedColumn, queryRows Rows, rInfo renderInfo) (any, error) {
	columns := make([]Column, 0, len(cols))
	for colIndex, c := range cols {
		columns = append(columns, Column{
			Name: c.DisplayName,
			Tag:  mapTag(colIndex, rInfo),
		})
	}
	defaultVal, err := collectVars(r.singleVars, r.multiVars, r.variables, r.sqlDefaultVars, rInfo.Type, r.queryParams, columns, cols, queryRows)
	if err != nil {
		return nil, err
	}
	for k := range r.singleVars {
		r.definedVars[k] = true
	}
	for k := range r.multiVars {
		r.definedVars[k] = true
	}
	return defaultVal, nil
}
