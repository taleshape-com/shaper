// SPDX-License-Identifier: MPL-2.0

package core

import (
	"database/sql"
	"fmt"
	"net/url"
	"regexp"
	"shaper/server/util"
	"strings"
)

const (
	DefaultTabVarName  = "current_tab"
	MaxTabNestingDepth = 2
)

var (
	isTabRegex         = regexp.MustCompile(`(?i)(::\s*TAB\b|\bAS\s+TAB\s*\))`)
	isTabEndRegex      = regexp.MustCompile(`(?i)(::\s*TAB_END\b|\bAS\s+TAB_END\s*\))`)
	tabAliasInSQLRegex = regexp.MustCompile(`(?i)(?:::\s*TAB\b|\bAS\s+TAB\s*\))(?:\s+AS)?\s+(?:"([^"]+)"|([a-zA-Z_][a-zA-Z0-9_]*))`)
	sqlClauseKeywords  = map[string]bool{
		"from": true, "where": true, "group": true, "order": true, "having": true,
		"limit": true, "offset": true, "union": true, "except": true, "intersect": true,
		"qualify": true, "window": true, "fetch": true, "values": true, "select": true,
		"into": true, "for": true,
	}
)

func isTabQuery(sqlString string) bool {
	return isTabRegex.MatchString(sqlString)
}

func isTabEndQuery(sqlString string) bool {
	return isTabEndRegex.MatchString(sqlString)
}

// extractTabVarNameFromSQL inspects a ::TAB SQL statement before execution to
// determine its lowercased variable name (defaulting to DefaultTabVarName).
// This is used while skipping an inactive outer tab so nested ::TAB queries
// (which may reference skipped temp tables) are not executed.
func extractTabVarNameFromSQL(sqlString string) string {
	m := tabAliasInSQLRegex.FindStringSubmatch(sqlString)
	if len(m) >= 3 {
		if m[1] != "" {
			return strings.ToLower(m[1])
		}
		if m[2] != "" {
			lower := strings.ToLower(m[2])
			if !sqlClauseKeywords[lower] {
				return lower
			}
		}
	}
	return DefaultTabVarName
}

func isTab(columns []*sql.ColumnType) bool {
	if len(columns) == 0 {
		return false
	}
	hasTab := false
	hasLabel := false
	hasHint := false
	hasTooltip := false
	hasClass := false
	for _, c := range columns {
		if isTag(c, "TAB") {
			if hasTab {
				return false
			}
			hasTab = true
		} else if isTag(c, "LABEL") {
			if hasLabel {
				return false
			}
			hasLabel = true
		} else if isTag(c, "HINT") {
			if hasHint {
				return false
			}
			hasHint = true
		} else if isTag(c, "TOOLTIP") {
			if hasTooltip {
				return false
			}
			hasTooltip = true
		} else if isTag(c, "CLASS") {
			if hasClass {
				return false
			}
			hasClass = true
		} else {
			return false
		}
	}
	return hasTab
}

func isTabEnd(columns []*sql.ColumnType) bool {
	if len(columns) != 1 {
		return false
	}
	return isTag(columns[0], "TAB_END")
}

func parseTabQuery(columns []*sql.ColumnType, rows Rows) (string, []TabOption, error) {
	tabCol, tabIndex := findColumnByTag(columns, "TAB")
	if tabCol == nil {
		return "", nil, fmt.Errorf("missing TAB column")
	}
	varName := getNameIfSet(tabCol.Name())
	if varName == "" {
		varName = DefaultTabVarName
	}
	if !util.IsValidVariableName(varName) {
		return "", nil, fmt.Errorf("invalid variable name %q for TAB", varName)
	}

	_, labelIndex := findColumnByTag(columns, "LABEL")
	_, hintIndex := findColumnByTag(columns, "HINT")
	_, tooltipIndex := findColumnByTag(columns, "TOOLTIP")
	_, classIndex := findColumnByTag(columns, "CLASS")

	options := make([]TabOption, 0, len(rows))
	for _, row := range rows {
		if tabIndex >= len(row) {
			continue
		}
		val := getUnionOrString(row[tabIndex])
		label := val
		if labelIndex >= 0 && labelIndex < len(row) {
			if l := getUnionOrString(row[labelIndex]); l != "" {
				label = l
			}
		}
		opt := TabOption{
			Value: val,
			Label: label,
		}
		if hintIndex >= 0 && hintIndex < len(row) {
			if h := getUnionOrString(row[hintIndex]); h != "" {
				opt.Hint = &h
			}
		}
		if tooltipIndex >= 0 && tooltipIndex < len(row) {
			if tt := getUnionOrString(row[tooltipIndex]); tt != "" {
				opt.Tooltip = &tt
			}
		}
		if classIndex >= 0 && classIndex < len(row) {
			if cls := formatClasses(getUnionOrString(row[classIndex])); cls != "" {
				opt.Class = &cls
			}
		}
		options = append(options, opt)
	}
	return varName, options, nil
}

func getProtectedSingleVar(variables map[string]any, varNameLower string) (string, bool) {
	for k, v := range variables {
		if strings.ToLower(k) == varNameLower {
			if s, ok := v.(string); ok {
				return s, true
			}
			return "", true
		}
	}
	return "", false
}

type tabGroupState struct {
	varName            string
	varNameLower       string
	section            Section
	isProtected        bool
	requestedVal       string
	hasRequestedVal    bool
	matched            bool
	active             bool
	seenValues         map[string]bool
	hasFirstTab        bool
	firstTabValue      string
	firstTabStartIdx   int
	firstTabEndIdx     int
	skippedNestedDepth int
}

func newTabGroupState(varName string, queryParams url.Values, protectedVariables map[string]any, sqlDefaultVars map[string]any) *tabGroupState {
	varNameLower := strings.ToLower(varName)
	tg := &tabGroupState{
		varName:        varName,
		varNameLower:   varNameLower,
		seenValues:     make(map[string]bool),
		firstTabEndIdx: -1,
		section: Section{
			Type:     "tabs",
			Variable: varName,
			Tabs:     []TabOption{},
			Sections: []Section{},
		},
	}

	if jwtVal, isProtected := getProtectedSingleVar(protectedVariables, varNameLower); isProtected {
		tg.isProtected = true
		tg.requestedVal = jwtVal
		tg.hasRequestedVal = true
	} else if queryParams.Has(varName) {
		tg.requestedVal = queryParams.Get(varName)
		tg.hasRequestedVal = true
	} else if rawDefault, ok := sqlDefaultVars[varNameLower]; ok {
		tg.requestedVal = extractSQLDefaultString(rawDefault)
		tg.hasRequestedVal = true
	}
	return tg
}

// shouldSkipInTabStack decides whether sqlString at queryIndex should be skipped
// without executing when inside an inactive tab. Returns (skip, err).
func shouldSkipInTabStack(tabStack []*tabGroupState, sqlString string) (bool, error) {
	if len(tabStack) == 0 {
		return false, nil
	}
	top := tabStack[len(tabStack)-1]
	if top.active {
		return false, nil
	}

	if top.skippedNestedDepth > 0 {
		if isTabEndQuery(sqlString) {
			top.skippedNestedDepth--
			return true, nil
		}
		if isTabQuery(sqlString) {
			varLower := extractTabVarNameFromSQL(sqlString)
			if varLower == top.varNameLower {
				// Outer sibling tab implicitly closes skipped nested tab group
				top.skippedNestedDepth = 0
				return false, nil
			}
			// Still inside or sibling of the skipped nested tab group
			return true, nil
		}
		return true, nil
	}

	// top is inactive and we are directly at top's depth
	if isTabEndQuery(sqlString) {
		return false, nil
	}
	if isTabQuery(sqlString) {
		varLower := extractTabVarNameFromSQL(sqlString)
		if varLower == top.varNameLower {
			return false, nil
		}
		// Sibling of an enclosing outer tab implicitly closes top
		if len(tabStack) >= 2 && varLower == tabStack[len(tabStack)-2].varNameLower {
			return false, nil
		}
		if len(tabStack) >= MaxTabNestingDepth {
			return false, fmt.Errorf("maximum tab nesting depth (%d) exceeded", MaxTabNestingDepth)
		}
		// Entering a nested tab group inside an inactive outer tab: skip without executing
		top.skippedNestedDepth = 1
		return true, nil
	}
	return true, nil
}

// applyTabOptions updates a tabGroupState with options from a ::TAB query at queryIndex.
// Returns (activatedVal, activated).
func (tg *tabGroupState) applyTabOptions(options []TabOption, queryIndex int) (string, bool) {
	// Close the first-tab fallback slice boundary if we just moved past the first tab block
	if tg.hasFirstTab && tg.firstTabEndIdx == -1 {
		tg.firstTabEndIdx = queryIndex
	}

	// Deduplicate new options while tracking which ones belong to this query block
	blockValues := make([]string, 0, len(options))
	for _, opt := range options {
		if !tg.seenValues[opt.Value] {
			tg.seenValues[opt.Value] = true
			tg.section.Tabs = append(tg.section.Tabs, opt)
			blockValues = append(blockValues, opt.Value)
		}
	}

	if len(blockValues) == 0 {
		tg.active = false
		return "", false
	}

	if tg.matched {
		tg.active = false
		return "", false
	}

	if !tg.hasRequestedVal {
		// No explicit target -> activate the very first discovered tab immediately
		val := blockValues[0]
		tg.active = true
		tg.matched = true
		tg.section.ActiveTab = val
		return val, true
	}

	for _, v := range blockValues {
		if v == tg.requestedVal {
			tg.active = true
			tg.matched = true
			tg.section.ActiveTab = v
			return v, true
		}
	}

	// Did not match requestedVal; record as fallback if this is the first non-empty tab block
	tg.active = false
	if !tg.hasFirstTab {
		tg.hasFirstTab = true
		tg.firstTabValue = blockValues[0]
		tg.firstTabStartIdx = queryIndex + 1
		tg.firstTabEndIdx = -1
	}
	return "", false
}

// markTopLevelTabs sets IsTopLevel = true on a depth-1 tab group when it is the
// only root-level tab group and no rendered sections follow it.
func markTopLevelTabs(sections []Section) {
	rootTabIdx := -1
	rootTabCount := 0
	for i := range sections {
		if sections[i].Type == "tabs" {
			rootTabIdx = i
			rootTabCount++
		}
	}
	if rootTabCount != 1 {
		return
	}
	for j := rootTabIdx + 1; j < len(sections); j++ {
		s := sections[j]
		if s.Type == "tabs" || len(s.Queries) > 0 || s.Title != nil || s.Subtitle != nil || s.Tooltip != nil {
			return
		}
	}
	sections[rootTabIdx].IsTopLevel = true
}
