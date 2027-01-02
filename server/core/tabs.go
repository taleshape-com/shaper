// SPDX-License-Identifier: MPL-2.0

package core

import (
	"errors"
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
	isTabRegex         = regexp.MustCompile(`(?is)(::\s*TAB\b|\b(?:TRY_)?CAST\s*\([^)]*\bAS\s+TAB\s*\)|\bTAB\s*'')`)
	isTabEndRegex      = regexp.MustCompile(`(?is)(::\s*TAB_END\b|\b(?:TRY_)?CAST\s*\([^)]*\bAS\s+TAB_END\s*\)|\bTAB_END\s*'')`)
	tabAliasInSQLRegex = regexp.MustCompile(`(?is)(?:::\s*TAB\b|\b(?:TRY_)?CAST\s*\([^)]*\bAS\s+TAB\s*\)|\bTAB\s*'')(?:\s+AS)?\s+(?:"([^"]+)"|([a-zA-Z_][a-zA-Z0-9_]*))`)
	sqlClauseKeywords  = map[string]bool{
		"from": true, "where": true, "group": true, "order": true, "having": true,
		"limit": true, "offset": true, "union": true, "except": true, "intersect": true,
		"qualify": true, "window": true, "fetch": true, "values": true, "select": true,
		"into": true, "for": true, "else": true, "end": true, "then": true, "when": true,
		"case": true, "and": true, "or": true, "as": true, "using": true, "on": true,
		"in": true, "is": true, "not": true, "between": true, "like": true, "ilike": true,
		"null": true, "true": true, "false": true, "over": true, "filter": true,
		"within": true, "collate": true, "distinct": true, "all": true, "by": true,
	}
)

// stripSQLQuotes removes the interior of single-quoted string literals,
// dollar-quoted string literals, and optionally double-quoted identifiers so
// SQL keyword/cast regexes never false-positive on literal text.
func stripSQLQuotes(s string, keepDoubleQuotes bool) string {
	s = util.NormalizeSQLUnicodeSpaces(s)
	var b strings.Builder
	b.Grow(len(s))
	n := len(s)
	for i := 0; i < n; i++ {
		kind, end, _ := util.SQLQuotedSpan(s, i)
		switch kind {
		case util.SQLQuoteSingle, util.SQLQuoteDollar:
			b.WriteString("''")
			i = end - 1
		case util.SQLQuoteDouble:
			if keepDoubleQuotes {
				b.WriteString(s[i:end])
			} else {
				b.WriteString(`""`)
			}
			i = end - 1
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func isTabQuery(sqlString string, allowTypeTags bool) bool {
	if isSideEffect(nil, sqlString) {
		return false
	}
	if isTopLevelTabTagQuery(sqlString) {
		return true
	}
	if !allowTypeTags {
		return false
	}
	return isTabRegex.MatchString(stripSQLQuotes(sqlString, false))
}

func isTabEndQuery(sqlString string, allowTypeTags bool) bool {
	if isSideEffect(nil, sqlString) {
		return false
	}
	if isTopLevelTabEndTagQuery(sqlString) {
		return true
	}
	if !allowTypeTags {
		return false
	}
	return isTabEndRegex.MatchString(stripSQLQuotes(sqlString, false))
}

// extractTabVarNameFromSQL inspects a TAB SQL statement before execution to
// determine its lowercased variable name (defaulting to DefaultTabVarName).
// This is used while skipping an inactive outer tab so nested TAB queries
// (which may reference skipped temp tables) are not executed.
func extractTabVarNameFromSQL(sqlString string, allowTypeTags bool) string {
	if varName, ok := extractQuotedTabVarName(sqlString); ok {
		return varName
	}
	if !allowTypeTags {
		return DefaultTabVarName
	}
	stripped := stripSQLQuotes(sqlString, true)
	m := tabAliasInSQLRegex.FindStringSubmatch(stripped)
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

// checkTabScannerParity fails closed when a query produces a `TAB` or `TAB_END`
// result at runtime (via `#tag` or legacy `::TYPE`) that the pre-execution scanner
// (isTabQuery / isTabEndQuery / extractTabVarNameFromSQL) would not recognize.
// Skipping inside inactive (e.g. JWT-protected) tabs relies on the scanner, so a
// tab that only becomes visible at runtime (such as `SELECT "#tab:x" FROM t`,
// `SELECT * FROM view_with_tab`, or `PIVOT`) would make a later `#tab.end` close
// the wrong tab group and expose protected content.
func checkTabScannerParity(cols []parsedColumn, sqlString string, allowTypeTags bool) error {
	hasTabTag := false
	for _, c := range cols {
		if c.Canonical == "TAB" || c.Canonical == "TAB_END" {
			hasTabTag = true
			break
		}
	}
	if !hasTabTag {
		return nil
	}
	if isTabEnd(cols) && !isTabEndQuery(sqlString, allowTypeTags) {
		return errors.New(`#tab.end must be written as a top-level alias, e.g. SELECT '' AS "#tab.end"`)
	}
	if isTab(cols) {
		if !isTabQuery(sqlString, allowTypeTags) {
			return errors.New(`#tab queries must declare every column as an explicit top-level alias, e.g. SELECT 'A' AS "#tab:var"`)
		}
		varName, _, err := parseTabQuery(cols, nil)
		if err == nil && !strings.EqualFold(varName, extractTabVarNameFromSQL(sqlString, allowTypeTags)) {
			return errors.New(`#tab queries must declare every column as an explicit top-level alias, e.g. SELECT 'A' AS "#tab:var"`)
		}
	}
	return nil
}

func isTab(columns []parsedColumn) bool {
	if len(columns) == 0 {
		return false
	}
	hasTab := false
	hasLabel := false
	hasHint := false
	hasTooltip := false
	hasClass := false
	for _, c := range columns {
		if isParsedTag(c, "TAB") {
			if hasTab {
				return false
			}
			hasTab = true
		} else if isParsedTag(c, "LABEL") {
			if hasLabel {
				return false
			}
			hasLabel = true
		} else if isParsedTag(c, "HINT") {
			if hasHint {
				return false
			}
			hasHint = true
		} else if isParsedTag(c, "TOOLTIP") {
			if hasTooltip {
				return false
			}
			hasTooltip = true
		} else if isParsedTag(c, "CLASS") {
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

func isTabEnd(columns []parsedColumn) bool {
	if len(columns) != 1 {
		return false
	}
	return isParsedTag(columns[0], "TAB_END")
}

func parseTabQuery(columns []parsedColumn, rows Rows) (string, []TabOption, error) {
	tabCol, tabIndex := findParsedColumnByTag(columns, "TAB")
	if tabCol == nil {
		return "", nil, fmt.Errorf("missing TAB column")
	}
	varName := tabCol.DisplayName
	if !tabCol.FromColName {
		varName = getNameIfSet(varName)
	}
	if varName == "" {
		varName = DefaultTabVarName
	}
	if !util.IsValidVariableName(varName) {
		return "", nil, fmt.Errorf("invalid variable name %q for TAB", varName)
	}

	_, labelIndex := findParsedColumnByTag(columns, "LABEL")
	_, hintIndex := findParsedColumnByTag(columns, "HINT")
	_, tooltipIndex := findParsedColumnByTag(columns, "TOOLTIP")
	_, classIndex := findParsedColumnByTag(columns, "CLASS")

	options := make([]TabOption, 0, len(rows))
	for _, row := range rows {
		if tabIndex >= len(row) {
			continue
		}
		val := cellToString(row[tabIndex], columns[tabIndex].Raw.DatabaseTypeName())
		label := val
		if labelIndex >= 0 && labelIndex < len(row) {
			if l := cellToString(row[labelIndex], columns[labelIndex].Raw.DatabaseTypeName()); l != "" {
				label = l
			}
		}
		opt := TabOption{
			Value: val,
			Label: label,
		}
		if hintIndex >= 0 && hintIndex < len(row) {
			if h := cellToString(row[hintIndex], columns[hintIndex].Raw.DatabaseTypeName()); h != "" {
				opt.Hint = &h
			}
		}
		if tooltipIndex >= 0 && tooltipIndex < len(row) {
			if tt := cellToString(row[tooltipIndex], columns[tooltipIndex].Raw.DatabaseTypeName()); tt != "" {
				opt.Tooltip = &tt
			}
		}
		if classIndex >= 0 && classIndex < len(row) {
			if cls := formatClasses(cellToString(row[classIndex], columns[classIndex].Raw.DatabaseTypeName())); cls != "" {
				opt.Class = &cls
			}
		}
		options = append(options, opt)
	}
	return varName, options, nil
}

// getProtectedSingleVar checks whether a JWT/protected variable with the given
// lowercased name exists. Returns (stringValue, matchable, isProtected).
// Non-string (e.g. array) protected variables return matchable=false so they
// cannot match empty/NULL tab values.
func getProtectedSingleVar(variables map[string]any, varNameLower string) (string, bool, bool) {
	for k, v := range variables {
		if strings.ToLower(k) == varNameLower {
			if s, ok := v.(string); ok {
				return s, true, true
			}
			return "", false, true
		}
	}
	return "", false, false
}

type tabGroupState struct {
	varName               string
	varNameLower          string
	section               Section
	isProtected           bool
	unmatchable           bool
	requestedVal          string
	hasRequestedVal       bool
	matched               bool
	active                bool
	seenValues            map[string]bool
	hasFirstTab           bool
	firstTabValue         string
	firstTabStartIdx      int
	firstTabEndIdx        int
	skippedNestedDepth    int
	skippedNestedVarLower string
	// skippedPossibleTab is set when a query skipped inside this inactive group
	// mentions `#tab` without being recognized as a tab query by the scanner, so
	// it might have opened a nested tab group at runtime. A following `#tab.end`
	// is then ambiguous and fails closed.
	skippedPossibleTab bool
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

	if jwtVal, matchable, isProtected := getProtectedSingleVar(protectedVariables, varNameLower); isProtected {
		tg.isProtected = true
		tg.hasRequestedVal = true
		if matchable {
			tg.requestedVal = jwtVal
		} else {
			tg.unmatchable = true
		}
	} else if queryParams.Has(varName) {
		tg.requestedVal = queryParams.Get(varName)
		tg.hasRequestedVal = true
	} else if rawDefault, ok := sqlDefaultVars[varNameLower]; ok {
		tg.requestedVal = extractSQLDefaultString(rawDefault, "")
		tg.hasRequestedVal = true
	}
	return tg
}

// shouldSkipInTabStack decides whether sqlString should be skipped without
// executing when inside an inactive tab. Returns (skip, err).
func shouldSkipInTabStack(tabStack []*tabGroupState, sqlString string, allowTypeTags bool) (bool, error) {
	if len(tabStack) == 0 {
		return false, nil
	}
	top := tabStack[len(tabStack)-1]
	if top.active {
		return false, nil
	}

	if top.skippedNestedDepth > 0 {
		if isTabEndQuery(sqlString, allowTypeTags) {
			if top.skippedPossibleTab {
				return false, errAmbiguousSkippedTab
			}
			top.skippedNestedDepth--
			if top.skippedNestedDepth == 0 {
				top.skippedNestedVarLower = ""
			}
			return true, nil
		}
		if isTabQuery(sqlString, allowTypeTags) {
			varLower := extractTabVarNameFromSQL(sqlString, allowTypeTags)
			if varLower == top.varNameLower {
				// Outer sibling tab implicitly closes skipped nested tab group
				top.skippedNestedDepth = 0
				top.skippedNestedVarLower = ""
				top.skippedPossibleTab = false
				return false, nil
			}
			if varLower == top.skippedNestedVarLower {
				// Sibling tab inside the skipped nested tab group
				return true, nil
			}
			return false, fmt.Errorf("maximum tab nesting depth (%d) exceeded", MaxTabNestingDepth)
		}
		markPossibleTab(top, sqlString, allowTypeTags)
		return true, nil
	}

	// top is inactive and we are directly at top's depth
	if isTabEndQuery(sqlString, allowTypeTags) {
		if top.skippedPossibleTab {
			return false, errAmbiguousSkippedTab
		}
		return false, nil
	}
	if isTabQuery(sqlString, allowTypeTags) {
		varLower := extractTabVarNameFromSQL(sqlString, allowTypeTags)
		if varLower == top.varNameLower {
			top.skippedPossibleTab = false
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
		top.skippedNestedVarLower = varLower
		return true, nil
	}
	markPossibleTab(top, sqlString, allowTypeTags)
	return true, nil
}

var errAmbiguousSkippedTab = errors.New(`#tab.end follows a query that may produce a #tab column but is not written as a top-level alias; nested #tab queries must declare every column as an explicit alias, e.g. SELECT 'A' AS "#tab:var"`)

var (
	possibleTabTagRegex       = regexp.MustCompile(`#tab(?:[:."'\s]|$)`)
	possibleLegacyTabTagRegex = regexp.MustCompile(`(?i)(?:\bTAB\b|tab_varchar|tab_end_varchar)`)
)

// markPossibleTab flags top when a skipped (not executed) query could open a
// nested tab group at runtime (e.g. `SELECT "#tab:x" FROM t`,
// `SELECT * FROM (SELECT 'A' AS "#tab:x")`, legacy `::"TAB"`, `union_value(tab_varchar := ...)`,
// or `PIVOT`), while avoiding false positives on `#table` CSS selectors, `#tabs`
// URL fragments, or `#tables` columns.
func markPossibleTab(top *tabGroupState, sqlString string, allowTypeTags bool) {
	if isSideEffect(nil, sqlString) {
		return
	}
	clean := util.NormalizeSQLUnicodeSpaces(util.StripSQLComments(sqlString))
	if allowTypeTags && possibleLegacyTabTagRegex.MatchString(stripSQLQuotes(clean, true)) {
		top.skippedPossibleTab = true
		return
	}
	if projs := extractTopLevelSelectProjections(sqlString); len(projs) > 0 {
		allExplicitNonTab := true
		for _, p := range projs {
			if p.multi || !p.has {
				allExplicitNonTab = false
				break
			}
			canon, _, _, _, isTag, err := parseColumnTagName(p.alias)
			if err != nil || (isTag && canon == "TAB") {
				allExplicitNonTab = false
				break
			}
		}
		if allExplicitNonTab {
			return
		}
	}
	if possibleTabTagRegex.MatchString(clean) || containsPivotKeyword(clean) {
		top.skippedPossibleTab = true
	}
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

	if len(blockValues) == 0 || tg.matched || tg.unmatchable {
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
