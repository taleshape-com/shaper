// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"shaper/server/util"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
)

const (
	QUERY_MAX_ROWS        = 3000
	RenderModeVarName     = "_shaper_render_mode"
	RenderModeInteractive = "interactive"
)

func withDefaultRenderMode(variables map[string]any) map[string]any {
	res := make(map[string]any, len(variables)+1)
	hasRenderMode := false
	for k, v := range variables {
		res[k] = v
		if strings.EqualFold(k, RenderModeVarName) {
			hasRenderMode = true
		}
	}
	if !hasRenderMode {
		res[RenderModeVarName] = RenderModeInteractive
	}
	return res
}

var (
	getVariableRegex        = regexp.MustCompile(`(?i)getvariable\s*\(\s*'([^']+)'\s*\)`)
	setVariableRegex        = regexp.MustCompile(`(?i)SET\s+VARIABLE\s+"?([a-zA-Z0-9_]+)"?`)
	resetVariableRegex      = regexp.MustCompile(`(?i)RESET\s+VARIABLE\s+"?([a-zA-Z0-9_]+)"?`)
	castRegex               = regexp.MustCompile(`(?is)^CAST\(.+ AS .+\)$`)
	singleQuoteEscapedRegex = regexp.MustCompile(`(?s)^'(?:[^']|'')*'$`)
	boxplotRegex            = regexp.MustCompile(`(?is)^boxplot\(.+\)$`)
	closeStyleTagRegex      = regexp.MustCompile(`(?i)<\s*/\s*style`)
	isCSSRegex              = regexp.MustCompile(`(?is)(::\s*CSS\b|\b(?:TRY_)?CAST\s*\(.*\bAS\s+CSS\s*\))`)
	canStartSectionRegex    = regexp.MustCompile(`(?is)(::\s*(SECTION|DROPDOWN|DROPDOWN_MULTI|DATEPICKER|DATEPICKER_FROM|DATEPICKER_TO|DOWNLOAD_CSV|DOWNLOAD_XLSX|DOWNLOAD_JSON|DOWNLOAD_PDF|INPUT|TAB|TAB_END)\b|\b(?:TRY_)?CAST\s*\(.*\bAS\s+(SECTION|DROPDOWN|DROPDOWN_MULTI|DATEPICKER|DATEPICKER_FROM|DATEPICKER_TO|DOWNLOAD_CSV|DOWNLOAD_XLSX|DOWNLOAD_JSON|DOWNLOAD_PDF|INPUT|TAB|TAB_END)\s*\))`)
)

func getNameIfSet(name string) string {
	if castRegex.MatchString(name) || singleQuoteEscapedRegex.MatchString(name) || boxplotRegex.MatchString(name) {
		return ""
	}
	return name
}

type DashboardQuery struct {
	Content    string
	ID         string
	Visibility *string
}

// QueryDashboard is where most of the complexity of the dashboarding functionality lies.
// It executes the SQL and generates a dashboard definition from the results that can be rendered in the frontend.
func QueryDashboard(app *App, ctx context.Context, dashboardQuery DashboardQuery, queryParams url.Values, variables map[string]any) (GetResult, error) {
	return queryDashboardWithOptions(app, ctx, dashboardQuery, queryParams, variables, nil)
}

type queryRunnerFactory func(conn *sqlx.Conn) func(queryIndex int, sqlString string, singleVars map[string]string, multiVars map[string][]string) (Rows, []*sql.ColumnType, error)

func queryDashboardWithOptions(app *App, ctx context.Context, dashboardQuery DashboardQuery, queryParams url.Values, variables map[string]any, makeRunner queryRunnerFactory) (GetResult, error) {
	result := GetResult{
		Visibility: dashboardQuery.Visibility,
		Sections:   []Section{},
	}
	cleanContent := util.StripSQLComments(dashboardQuery.Content)
	sqls, err := util.SplitSQLQueries(cleanContent)
	if err != nil {
		return result, err
	}

	conn, inPgTx, cleanup, err := app.getDashboardConn(ctx, variables)
	if err != nil {
		return result, err
	}
	defer cleanup()

	unsetVarsMap := make(map[string]bool)
	unsetVariables := []string{}
	downloadLinkParams := url.Values{}
	minTimeValue := int64(math.MaxInt64)
	maxTimeValue := int64(0)
	headerImage := ""
	footerLink := ""
	footerLinkText := ""
	customCSS := []string{}

	var exec *sqlExecRunner

	currentSections := func() *[]Section {
		if len(exec.tabStack) > 0 {
			return &exec.tabStack[len(exec.tabStack)-1].section.Sections
		}
		return &result.Sections
	}

	recordUnsetVars := func(sqlString string) {
		matches := getVariableRegex.FindAllStringSubmatch(sqlString, -1)
		for _, m := range matches {
			if len(m) > 1 {
				varName := strings.ToLower(m[1])
				if !exec.definedVars[varName] && !unsetVarsMap[varName] {
					unsetVarsMap[varName] = true
					unsetVariables = append(unsetVariables, varName)
				}
			}
		}
	}

	hooks := sqlExecHooks{
		onDownloadDataQuery: func(_ int, sqlString string) {
			recordUnsetVars(sqlString)
		},
		onActiveSQL: func(sqlString string) {
			recordUnsetVars(sqlString)
		},
		onTabActivated: func(tg *tabGroupState, val string) {
			if !tg.isProtected {
				downloadLinkParams.Set(tg.varName, val)
			}
		},
		onTabGroupClosed: func(tg *tabGroupState) {
			if len(tg.section.Tabs) > 0 {
				parentSections := currentSections()
				*parentSections = append(*parentSections, tg.section)
			}
		},
		onSection: func(colTypes []*sql.ColumnType, queryRows Rows) {
			sections := currentSections()
			if sLen := len(*sections); sLen == 0 || (*sections)[sLen-1].Type != "header" || (*sections)[sLen-1].Title != nil || (*sections)[sLen-1].Subtitle != nil || (*sections)[sLen-1].Tooltip != nil || (*sections)[sLen-1].Class != nil {
				*sections = append(*sections, Section{
					Type:    "header",
					Queries: []Query{},
				})
			}
			if len(queryRows) == 0 {
				return
			}
			lastSection := &(*sections)[len(*sections)-1]
			_, sectionIndex := findColumnByTag(colTypes, "SECTION")
			sectionTitle := getUnionStringValue(queryRows, sectionIndex)
			if sectionTitle == "" {
				lastSection.Title = nil
			} else {
				lastSection.Title = &sectionTitle
			}
			_, subtitleIndex := findColumnByTag(colTypes, "SUBTITLE")
			sectionSubtitle := getUnionStringValue(queryRows, subtitleIndex)
			if sectionSubtitle == "" && exec.nextSubtitle != "" {
				sectionSubtitle = exec.nextSubtitle
				exec.nextSubtitle = ""
			}
			if sectionSubtitle == "" {
				lastSection.Subtitle = nil
			} else {
				lastSection.Subtitle = &sectionSubtitle
			}
			_, tooltipIndex := findColumnByTag(colTypes, "TOOLTIP")
			sectionTooltip := getUnionStringValue(queryRows, tooltipIndex)
			if sectionTooltip == "" && exec.nextTooltip != "" {
				sectionTooltip = exec.nextTooltip
				exec.nextTooltip = ""
			}
			if sectionTooltip == "" {
				lastSection.Tooltip = nil
			} else {
				lastSection.Tooltip = &sectionTooltip
			}
			_, classIndex := findColumnByTag(colTypes, "CLASS")
			sectionClass := formatClasses(getUnionStringValue(queryRows, classIndex))
			if sectionClass == "" && exec.nextClass != "" {
				sectionClass = exec.nextClass
				exec.nextClass = ""
			}
			if sectionClass == "" {
				lastSection.Class = nil
			} else {
				lastSection.Class = &sectionClass
			}
		},
		onReload: func(queryRows Rows) error {
			if result.ReloadAt != 0 {
				return fmt.Errorf("Multiple RELOAD queries in dashboard %s", dashboardQuery.ID)
			}
			result.ReloadAt = getScheduleTime(queryRows)
			return nil
		},
		onHeaderImage: func(queryRows Rows) {
			headerImage = getSingleValue(queryRows)
		},
		onFooterLink: func(colTypes []*sql.ColumnType, queryRows Rows) {
			footerLink = getSingleValue(queryRows)
			if col, _ := findColumnByTag(colTypes, "FOOTER_LINK"); col != nil {
				footerLinkText = getNameIfSet(col.Name())
			}
		},
		onCSS: func(colTypes []*sql.ColumnType, queryRows Rows) {
			cssIndices := findAllColumnsByTag(colTypes, "CSS")
			for _, row := range queryRows {
				for _, colIdx := range cssIndices {
					if colIdx < len(row) {
						if str := getUnionOrString(row[colIdx]); str != "" {
							if sanitized := sanitizeCSS(str); sanitized != "" {
								customCSS = append(customCSS, sanitized)
							}
						}
					}
				}
			}
		},
		onRenderQuery: func(queryIndex int, sqlString string, colTypes []*sql.ColumnType, queryRows Rows, rInfo renderInfo) (bool, error) {
			var staticDownloadID string
			if rInfo.Download == "pdf" && rInfo.DownloadIdIndex != nil {
				for _, idIdx := range findAllColumnsByTag(colTypes, "ID") {
					extracted, err := extractStaticDownloadPDFID(sqlString, idIdx, len(colTypes))
					if err != nil {
						return false, fmt.Errorf("Error in query %d: %w", queryIndex+1, err)
					}
					if idIdx == *rInfo.DownloadIdIndex {
						staticDownloadID = extracted
					}
				}
			}
			query := Query{Columns: []Column{}, Rows: queryRows}
			var classValue *string
			if exec.nextClass != "" {
				c := exec.nextClass
				classValue = &c
			}
			var linkValue *string
			if exec.nextLink != "" {
				l := exec.nextLink
				linkValue = &l
			}
			query.Render = Render{
				Type:            rInfo.Type,
				Label:           rInfo.Label,
				Subtitle:        rInfo.Subtitle,
				Tooltip:         rInfo.Tooltip,
				Class:           classValue,
				Link:            linkValue,
				LinkNewTab:      exec.nextLinkNewTab,
				GaugeCategories: rInfo.GaugeCategories,
				MarkLines:       rInfo.MarkLines,
			}

			for colIndex, c := range colTypes {
				nullable, ok := c.Nullable()
				tag := mapTag(colIndex, rInfo)
				colType, err := mapDBType(c.DatabaseTypeName(), colIndex, query.Rows)
				if err != nil {
					return false, err
				}
				col := Column{
					Name:     c.Name(),
					Type:     colType,
					Nullable: ok && nullable,
					Tag:      tag,
				}
				query.Columns = append(query.Columns, col)
				if tag == "download" && len(query.Rows) > 0 {
					v := query.Rows[0][colIndex]
					filename := ""
					if v != nil {
						filename = v.(duckdb.Union).Value.(string)
					}
					queryString := ""
					linkParams := url.Values{}
					// Using query params directly for pdf, but using downloadLinkParams for other downloads since there we don't collect vars again.
					// This matters especially for vars that are not explicitly set and need to be populated with their default value.
					// Hope we can simplify this in the future.
					if rInfo.Download == "pdf" {
						if len(queryParams) > 0 {
							vars, err := json.Marshal(queryParams)
							if err != nil {
								return false, fmt.Errorf("failed to json marshal params for download link: %w", err)
							}
							linkParams.Add("vars", base64.StdEncoding.EncodeToString(vars))
						}
					} else {
						vars, err := json.Marshal(downloadLinkParams)
						if err != nil {
							return false, fmt.Errorf("failed to json marshal params for download link: %w", err)
						}
						linkParams.Add("vars", base64.StdEncoding.EncodeToString(vars))
						linkParams.Add("query_id", strconv.Itoa(queryIndex+1))
					}
					if len(linkParams) > 0 {
						queryString = "?" + linkParams.Encode()
					}
					if rInfo.Download == "pdf" {
						id := dashboardQuery.ID
						if rInfo.DownloadIdIndex != nil {
							v := query.Rows[0][*rInfo.DownloadIdIndex]
							if v == nil {
								return false, fmt.Errorf("Error in query %d: %w", queryIndex+1, ErrDynamicDownloadPDFID)
							}
							u, ok := v.(duckdb.Union)
							runtimeID, strOk := u.Value.(string)
							if !ok || !strOk || runtimeID != staticDownloadID {
								return false, fmt.Errorf("Error in query %d: %w", queryIndex+1, ErrDynamicDownloadPDFID)
							}
							id = staticDownloadID
						}
						query.Rows[0][colIndex] = fmt.Sprintf("api/dashboards/%s/download/%s.%s%s", id, url.QueryEscape(filename), rInfo.Download, queryString)
					} else {
						query.Rows[0][colIndex] = fmt.Sprintf("api/dashboards/%s/download/%s.%s%s", dashboardQuery.ID, url.QueryEscape(filename), rInfo.Download, queryString)
					}
				}
			}

			defaultVal, err := collectVars(exec.singleVars, exec.multiVars, exec.variables, exec.sqlDefaultVars, rInfo.Type, exec.queryParams, query.Columns, query.Rows)
			if err != nil {
				return false, err
			}
			if defaultVal != nil {
				query.Render.DefaultValue = defaultVal
			}
			for k := range exec.singleVars {
				exec.definedVars[k] = true
			}
			for k := range exec.multiVars {
				exec.definedVars[k] = true
			}
			err = collectDownloadLinkParams(downloadLinkParams, exec.sqlDefaultVars, rInfo.Type, exec.queryParams, query.Columns, query.Rows)
			if err != nil {
				return false, err
			}

			for _, row := range query.Rows {
				for i, cell := range row {
					colType := query.Columns[i].Type
					if u, ok := cell.(duckdb.Union); ok {
						if f, ok := u.Value.(float64); ok {
							u.Value = normalizeUnionFloat64(f)
						}
						cell = u.Value
						row[i] = u.Value
					}
					if t, ok := cell.(time.Time); ok {
						if colType == "time" {
							row[i] = formatTime(t)
							continue
						}
						ms := t.UnixMilli()
						// Find min/max time for index axis
						if query.Columns[i].Tag == "index" {
							if ms > maxTimeValue {
								maxTimeValue = ms
							} else if ms < minTimeValue {
								minTimeValue = ms
							}
						}
						if colType == "string" {
							row[i] = strconv.FormatInt(ms, 10)
						} else {
							row[i] = ms
						}
						continue
					}
					if n, ok := cell.(float32); ok {
						f := float64(n)
						if math.IsNaN(f) || math.IsInf(f, 0) {
							row[i] = nil
						} else if colType == "string" {
							row[i] = strconv.FormatFloat(f, 'f', -1, 32)
						} else {
							row[i] = normalizeUnionFloat64(f)
						}
						continue
					}
					if n, ok := cell.(float64); ok {
						if math.IsNaN(n) || math.IsInf(n, 0) {
							row[i] = nil
						} else if colType == "string" {
							row[i] = strconv.FormatFloat(n, 'f', -1, 64)
						}
						continue
					}
					if colTypes[i].DatabaseTypeName() == "UUID" {
						if byteSlice, ok := cell.([]uint8); ok {
							row[i] = formatUUID(byteSlice)
						}
						continue
					}
					if colType == "duration" {
						v := row[i]
						if v != nil {
							row[i] = formatInterval(v)
						}
						continue
					}
					if colType == "stringArray" {
						if arr, ok := cell.([]any); ok {
							s := make([]string, len(arr))
							for i, v := range arr {
								s[i] = fmt.Sprintf("%v", v)
							}
							row[i] = strings.Join(s, ", ")
							continue
						}
					}
					if colType == "number" {
						if d, ok := cell.(duckdb.Decimal); ok {
							row[i] = d.Float64()
						}
					}
					if colType == "object" || colType == "struct" || colType == "map" {
						row[i] = duckMapToMap(cell)
					}
				}
			}

			wantedSectionType := "content"
			if isHeaderRenderType(query.Render.Type) {
				wantedSectionType = "header"
			}
			sections := currentSections()
			if len(*sections) != 0 && (*sections)[len(*sections)-1].Type == wantedSectionType {
				lastSection := &(*sections)[len(*sections)-1]
				lastSection.Queries = append(lastSection.Queries, query)
			} else if !exec.hideNextContentSection || wantedSectionType != "content" {
				*sections = append(*sections, Section{
					Type:    wantedSectionType,
					Queries: []Query{query},
				})
			}
			return false, nil
		},
	}

	if makeRunner != nil {
		hooks.runQuery = makeRunner(conn)
	}

	exec, err = newSQLExecRunner(app, ctx, conn, dashboardQuery.ID, sqls, queryParams, variables, hooks, inPgTx)
	if err != nil {
		return result, err
	}

	if err := exec.runRange(0, len(sqls), 0); err != nil {
		return result, err
	}

	markTopLevelTabs(result.Sections)

	if len(result.Sections) > 0 {
		firstSection := result.Sections[0]
		if firstSection.Title != nil {
			result.Name = *firstSection.Title
		}
	}
	result.MinTimeValue = minTimeValue
	result.MaxTimeValue = maxTimeValue
	if headerImage != "" {
		result.HeaderImage = &headerImage
	}
	if footerLink != "" {
		result.FooterLink = &footerLink
		if footerLinkText != "" {
			result.FooterLinkText = &footerLinkText
		}
	}
	if len(unsetVariables) > 0 {
		result.UnsetVariables = unsetVariables
	}
	if len(customCSS) > 0 {
		joined := strings.Join(customCSS, "\n")
		result.CSS = &joined
	}
	return result, nil
}

func ValidateDashboardDownload(app *App, ctx context.Context, sourceDashboardId string, targetDashboardId string, queryParams url.Values, variables map[string]any) (bool, error) {
	dashboard, err := GetDashboardInfo(app, ctx, sourceDashboardId)
	if err != nil {
		return false, err
	}

	ctx = context.WithValue(ctx, dashboardPathKey, dashboard.Path)
	cleanContent := util.StripSQLComments(dashboard.Content)
	sqls, err := util.SplitSQLQueries(cleanContent)
	if err != nil {
		return false, err
	}

	conn, inPgTx, cleanup, err := app.getDashboardConn(ctx, variables)
	if err != nil {
		return false, err
	}
	defer cleanup()

	found := false
	var exec *sqlExecRunner
	hooks := sqlExecHooks{
		onRenderQuery: func(_ int, sqlString string, colTypes []*sql.ColumnType, queryRows Rows, rInfo renderInfo) (bool, error) {
			if rInfo.Download == "pdf" {
				var staticDownloadID string
				if rInfo.DownloadIdIndex != nil {
					for _, idIdx := range findAllColumnsByTag(colTypes, "ID") {
						extracted, err := extractStaticDownloadPDFID(sqlString, idIdx, len(colTypes))
						if err != nil {
							return false, err
						}
						if idIdx == *rInfo.DownloadIdIndex {
							staticDownloadID = extracted
						}
					}
				}
				if len(queryRows) > 0 {
					id := sourceDashboardId
					if rInfo.DownloadIdIndex != nil {
						v := queryRows[0][*rInfo.DownloadIdIndex]
						if v == nil {
							return false, ErrDynamicDownloadPDFID
						}
						u, ok := v.(duckdb.Union)
						runtimeID, strOk := u.Value.(string)
						if !ok || !strOk || runtimeID != staticDownloadID {
							return false, ErrDynamicDownloadPDFID
						}
						id = staticDownloadID
					}
					if id == targetDashboardId {
						found = true
						return true, nil
					}
				}
			}
			_, err := exec.collectVarsForQuery(colTypes, queryRows, rInfo)
			return false, err
		},
	}

	exec, err = newSQLExecRunner(app, ctx, conn, sourceDashboardId, sqls, queryParams, variables, hooks, inPgTx)
	if err != nil {
		return false, err
	}

	if err := exec.runRange(0, len(sqls), 0); err != nil {
		return false, err
	}
	return found, nil
}

func GetDashboard(app *App, ctx context.Context, dashboardId string, queryParams url.Values, variables map[string]any) (GetResult, error) {
	dashboard, err := GetDashboardInfo(app, ctx, dashboardId)
	if err != nil {
		return GetResult{}, err
	}

	ctx = context.WithValue(ctx, dashboardPathKey, dashboard.Path)
	return QueryDashboard(app, ctx, DashboardQuery{
		Content:    dashboard.Content,
		ID:         dashboardId,
		Visibility: dashboard.Visibility,
	}, queryParams, variables)
}

func mapTag(index int, rInfo renderInfo) string {
	if rInfo.Type == "linechart" || rInfo.Type == "scatterplot" || rInfo.Type == "barchartHorizontal" || rInfo.Type == "barchartHorizontalStacked" || rInfo.Type == "barchartVertical" || rInfo.Type == "barchartVerticalStacked" || rInfo.Type == "boxplot" || rInfo.Type == "piechart" || rInfo.Type == "donutchart" {
		if rInfo.IndexAxisIndex != nil && index == *rInfo.IndexAxisIndex {
			return "index"
		}
		if rInfo.ValueAxisIndex != nil && index == *rInfo.ValueAxisIndex {
			return "value"
		}
		if rInfo.CategoryIndex != nil && index == *rInfo.CategoryIndex {
			return "category"
		}
		if rInfo.ColorIndex != nil && index == *rInfo.ColorIndex {
			return "color"
		}
		if rInfo.BandLowerIndex != nil && index == *rInfo.BandLowerIndex {
			return "band_lower"
		}
		if rInfo.BandUpperIndex != nil && index == *rInfo.BandUpperIndex {
			return "band_upper"
		}
	}
	if rInfo.Type == "dropdown" || rInfo.Type == "dropdownMulti" {
		if rInfo.ValueIndex != nil && index == *rInfo.ValueIndex {
			return "value"
		}
		if rInfo.LabelIndex != nil && index == *rInfo.LabelIndex {
			return "label"
		}
		if rInfo.HintIndex != nil && index == *rInfo.HintIndex {
			return "hint"
		}
	}
	if rInfo.Type == "datepicker" {
		if rInfo.ValueIndex != nil && index == *rInfo.ValueIndex {
			return "default"
		}
	}
	if rInfo.Type == "daterangePicker" {
		if rInfo.FromIndex != nil && index == *rInfo.FromIndex {
			return "defaultFrom"
		}
		if rInfo.ToIndex != nil && index == *rInfo.ToIndex {
			return "defaultTo"
		}
	}
	if rInfo.Download != "" && (rInfo.DownloadIdIndex == nil || index != *rInfo.DownloadIdIndex) {
		return "download"
	}
	if rInfo.Type == "gauge" {
		if rInfo.ValueAxisIndex != nil && index == *rInfo.ValueAxisIndex {
			return "value"
		}
	}
	if rInfo.Type == "input" {
		if rInfo.HintIndex != nil && index == *rInfo.HintIndex {
			return "hint"
		}
	}
	if rInfo.Type == "value" {
		if rInfo.CompareIndex != nil && index == *rInfo.CompareIndex {
			return "compare"
		}
		if rInfo.ValueSize != "" && (rInfo.ValueIndex == nil || index == *rInfo.ValueIndex) {
			return rInfo.ValueSize
		}
		return "value"
	}
	for _, trendIndex := range rInfo.TrendIndex {
		if index == trendIndex {
			return "trend"
		}
	}
	return ""
}

// regex match for DECIMAL(X,Y)
var matchDecimal = regexp.MustCompile(`DECIMAL\(\d+,\d+\)`)

// TODO: BIT type is not supported yet by Go duckdb lib
// TODO: Support ARRAY, LIST, more MAP types and generic UNION types
func mapDBType(dbType string, index int, rows Rows) (string, error) {
	t := dbType
	for _, dbType := range dbTypes {
		if dbType.Definition == t {
			if dbType.ResultType == "chart" {
				return getChartType(rows, index)
			}
			if dbType.ResultType == "axis" {
				return getAxisType(rows, index)
			}
			return dbType.ResultType, nil
		}
	}
	switch t {
	case "BOOLEAN":
		return "boolean", nil
	case "VARCHAR":
		// Check if it's a JSON object or array. Unfortunately the database doesn't tell us if it's JSON.
		cell := getFirstNonEmptyCell(rows, index)
		if cell != nil {
			if _, ok := cell.(map[string]any); ok {
				return "object", nil
			}
			if _, ok := cell.([]any); ok {
				return "array", nil
			}
		}
		return "string", nil
	case "DOUBLE":
		return "number", nil
	case "FLOAT":
		return "number", nil
	case "INTEGER":
		return "number", nil
	case "DATE":
		return "date", nil
	case "TIMESTAMP", "TIMESTAMP_NS", "TIMESTAMP_MS", "TIMESTAMP_S", "TIMESTAMPTZ", "TIMESTAMPTZ_NS", "TIMESTAMPTZ_MS", "TIMESTAMPTZ_S", "TIMESTAMP WITH TIME ZONE", "TIMESTAMP_TZ":
		return getTimestampType(rows, index)
	case "INTERVAL":
		return "duration", nil
	case "TIME":
		return "time", nil
	case "JSON":
		cell := getFirstNonEmptyCell(rows, index)
		if cell != nil {
			if _, ok := cell.([]any); ok {
				return "array", nil
			}
			if s, ok := cell.(string); ok {
				trimmed := strings.TrimSpace(s)
				if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
					return "array", nil
				}
			}
		}
		return "object", nil
	case "UUID":
		return "string", nil
	case "UINTEGER":
		return "number", nil
	case "BIGINT":
		return "number", nil
	case "SMALLINT":
		return "number", nil
	case "TINYINT":
		return "number", nil
	case "HUGEINT":
		return "number", nil
	case "UBIGINT":
		return "number", nil
	case "UHUGEINT":
		return "number", nil
	case "USMALLINT":
		return "number", nil
	case "UTINYINT":
		return "number", nil
	case "BLOB":
		return "string", nil
	case "ENUM":
		return "string", nil
	case "VARCHAR[]":
		return "stringArray", nil
	}
	if matchDecimal.MatchString(t) {
		return "number", nil
	}
	trimmedUpper := strings.ToUpper(strings.TrimSpace(t))
	if strings.HasPrefix(trimmedUpper, "STRUCT(") {
		return "struct", nil
	}
	if strings.HasPrefix(trimmedUpper, "MAP(") {
		return "object", nil
	}
	return "", fmt.Errorf("unsupported type: %s", t)
}

func getFirstNonEmptyCell(rows Rows, index int) any {
	for _, row := range rows {
		if row[index] != nil {
			return row[index]
		}
	}
	return nil
}

func findColumnByTag(columns []*sql.ColumnType, tag string) (*sql.ColumnType, int) {
	unionDefinition := ""
	for _, dbType := range dbTypes {
		if dbType.Name == tag {
			unionDefinition = dbType.Definition
			break
		}
	}
	if unionDefinition == "" {
		return nil, -1
	}
	for i, c := range columns {
		if c.DatabaseTypeName() == unionDefinition {
			return c, i
		}
	}
	return nil, -1
}

func findAllColumnsByTag(columns []*sql.ColumnType, tag string) []int {
	unionDefinition := ""
	for _, dbType := range dbTypes {
		if dbType.Name == tag {
			unionDefinition = dbType.Definition
			break
		}
	}
	if unionDefinition == "" {
		return []int{}
	}
	var indices []int
	for i, c := range columns {
		if c.DatabaseTypeName() == unionDefinition {
			indices = append(indices, i)
		}
	}
	return indices
}

func findBoxplotColumnIndex(columns []*sql.ColumnType) int {
	for i, c := range columns {
		if c.DatabaseTypeName() == boxplotType {
			return i
		}
	}
	return -1
}

// TODO: This uses simple string matching. There are some edge cases where hidden section won't end correctly.
// For example, if someone manually writes the union type `UNION("section_varchar" VARCHAR)` instead of `SECTION`, it won't be recognized.
// Also, if you construct the result by reading from a table/view/variable, this might lead to more queries being hidden than intended.
// TODO: Currently header sections are not hidden. The first header section should be hidden though.
func canStartSection(sqlString string) bool {
	return canStartSectionRegex.MatchString(stripSQLQuotes(sqlString, false))
}

func isTag(c *sql.ColumnType, tag string) bool {
	for _, dbType := range dbTypes {
		if dbType.Name == tag {
			return c.DatabaseTypeName() == dbType.Definition
		}
	}
	return false
}

func formatClasses(raw string) string {
	parts := strings.Split(raw, ",")
	classes := make([]string, 0, len(parts))
	for _, p := range parts {
		fields := strings.Fields(p)
		classes = append(classes, fields...)
	}
	return strings.Join(classes, " ")
}

func isLabel(columns []*sql.ColumnType, rows Rows) bool {
	if len(rows) != 1 {
		return false
	}
	hasLabel := false
	hasSubtitle := false
	hasTooltip := false
	hasClass := false
	hasLink := false
	for _, c := range columns {
		if isTag(c, "LABEL") {
			if hasLabel {
				return false
			}
			hasLabel = true
		} else if isTag(c, "SUBTITLE") {
			if hasSubtitle {
				return false
			}
			hasSubtitle = true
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
		} else if isTag(c, "LINK") || isTag(c, "LINK_NEWTAB") {
			if hasLink {
				return false
			}
			hasLink = true
		} else {
			return false
		}
	}
	return hasLabel || hasSubtitle || hasTooltip || hasClass || hasLink
}

func isSectionTitle(columns []*sql.ColumnType, rows Rows) bool {
	if len(rows) != 0 && len(rows) != 1 {
		return false
	}
	hasSection := false
	hasSubtitle := false
	hasTooltip := false
	hasClass := false
	for _, c := range columns {
		if isTag(c, "SECTION") {
			if hasSection {
				return false
			}
			hasSection = true
		} else if isTag(c, "SUBTITLE") {
			if hasSubtitle {
				return false
			}
			hasSubtitle = true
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
	return hasSection
}

func isPlaceholder(columns []*sql.ColumnType, rows Rows) bool {
	col, _ := findColumnByTag(columns, "PLACEHOLDER")
	if col == nil {
		return false
	}
	return (len(rows) == 1 && len(rows[0]) == 1)
}

func getMarkLines(columns []*sql.ColumnType, rows Rows) ([]MarkLine, bool) {
	axis := ""
	valueIndex := -1
	if col, i := findColumnByTag(columns, "XLINE"); col != nil {
		axis = "x"
		valueIndex = i
	} else if col, i := findColumnByTag(columns, "YLINE"); col != nil {
		axis = "y"
		valueIndex = i
	}
	_, labelIndex := findColumnByTag(columns, "LABEL")
	lines := []MarkLine{}
	if axis == "" || valueIndex == -1 {
		return lines, false
	}
	for _, row := range rows {
		if len(row) <= valueIndex {
			continue
		}
		v := row[valueIndex]
		if v == nil {
			continue
		}
		u, ok := v.(duckdb.Union)
		if !ok || u.Value == nil {
			continue
		}
		line := MarkLine{IsYaxis: axis == "y"}
		// Format values according to same logic as chart values
		switch val := u.Value.(type) {
		case string:
			line.Value = val
		case float64:
			if math.IsNaN(val) || math.IsInf(val, 0) {
				continue
			}
			line.Value = normalizeUnionFloat64(val)
		case int64:
			line.Value = float64(val)
		case int32:
			line.Value = float64(val)
		case int:
			line.Value = float64(val)
		case time.Time:
			if strings.HasSuffix(u.Tag, "_time") {
				line.Value = formatTime(val)
			} else {
				line.Value = val.UnixMilli()
			}
		case duckdb.Interval:
			line.Value = formatInterval(val)
		}
		// Set label if specified
		if labelIndex != -1 && labelIndex < len(row) {
			if u, ok := row[labelIndex].(duckdb.Union); ok {
				if l, ok := u.Value.(string); ok {
					line.Label = l
				}
			}
		}
		lines = append(lines, line)
	}
	return lines, true
}

func getDownloadType(columns []*sql.ColumnType) string {
	csvColumn, _ := findColumnByTag(columns, "DOWNLOAD_CSV")
	if csvColumn != nil {
		return "csv"
	}
	xlsxColumn, _ := findColumnByTag(columns, "DOWNLOAD_XLSX")
	if xlsxColumn != nil {
		return "xlsx"
	}
	jsonColumn, _ := findColumnByTag(columns, "DOWNLOAD_JSON")
	if jsonColumn != nil {
		return "json"
	}
	pdfColumn, _ := findColumnByTag(columns, "DOWNLOAD_PDF")
	if pdfColumn != nil {
		return "pdf"
	}
	return ""
}

func getRenderInfo(columns []*sql.ColumnType, rows Rows, label string, subtitle string, tooltip string, markLines []MarkLine) renderInfo {
	var labelValue *string
	if label != "" {
		labelValue = &label
	}
	var subtitleValue *string
	if subtitle != "" {
		subtitleValue = &subtitle
	}
	var tooltipValue *string
	if tooltip != "" {
		tooltipValue = &tooltip
	}
	xaxis, xaxisIndex := findColumnByTag(columns, "XAXIS")

	linechart, linechartIndex := findColumnByTag(columns, "LINECHART")
	if linechart == nil {
		linechart, linechartIndex = findColumnByTag(columns, "LINECHART_PERCENT")
	}
	if linechart != nil && xaxis != nil {
		lineCat, lineCatIndex := findColumnByTag(columns, "LINECHART_CATEGORY")
		if lineCat == nil {
			lineCat, lineCatIndex = findColumnByTag(columns, "CATEGORY")
		}
		lineColor, lineColorIndex := findColumnByTag(columns, "LINECHART_COLOR")
		if lineColor == nil {
			lineColor, lineColorIndex = findColumnByTag(columns, "COLOR")
		}
		bandLower, bandLowerIndex := findColumnByTag(columns, "BAND_LOWER")
		bandUpper, bandUpperIndex := findColumnByTag(columns, "BAND_UPPER")
		r := renderInfo{
			Label:          labelValue,
			Subtitle:       subtitleValue,
			Tooltip:        tooltipValue,
			Type:           "linechart",
			IndexAxisIndex: &xaxisIndex,
			ValueAxisIndex: &linechartIndex,
			MarkLines:      markLines,
		}
		if lineCat != nil {
			r.CategoryIndex = &lineCatIndex
		}
		if lineColor != nil {
			r.ColorIndex = &lineColorIndex
		}
		if bandLower != nil {
			r.BandLowerIndex = &bandLowerIndex
		}
		if bandUpper != nil {
			r.BandUpperIndex = &bandUpperIndex
		}
		return r
	}

	scatterplot, scatterplotIndex := findColumnByTag(columns, "SCATTERPLOT")
	if scatterplot == nil {
		scatterplot, scatterplotIndex = findColumnByTag(columns, "SCATTERPLOT_PERCENT")
	}
	if scatterplot != nil && xaxis != nil {
		scatterCat, scatterCatIndex := findColumnByTag(columns, "SCATTERPLOT_CATEGORY")
		if scatterCat == nil {
			scatterCat, scatterCatIndex = findColumnByTag(columns, "CATEGORY")
		}
		scatterColor, scatterColorIndex := findColumnByTag(columns, "SCATTERPLOT_COLOR")
		if scatterColor == nil {
			scatterColor, scatterColorIndex = findColumnByTag(columns, "COLOR")
		}
		r := renderInfo{
			Label:          labelValue,
			Subtitle:       subtitleValue,
			Tooltip:        tooltipValue,
			Type:           "scatterplot",
			IndexAxisIndex: &xaxisIndex,
			ValueAxisIndex: &scatterplotIndex,
			MarkLines:      markLines,
		}
		if scatterCat != nil {
			r.CategoryIndex = &scatterCatIndex
		}
		if scatterColor != nil {
			r.ColorIndex = &scatterColorIndex
		}
		return r
	}

	barchart, barchartIndex := findColumnByTag(columns, "BARCHART")
	if barchart == nil {
		barchart, barchartIndex = findColumnByTag(columns, "BARCHART_PERCENT")
	}
	barCat, barCatIndex := findColumnByTag(columns, "BARCHART_CATEGORY")
	if barCat == nil {
		barCat, barCatIndex = findColumnByTag(columns, "CATEGORY")
	}
	barColor, barColorIndex := findColumnByTag(columns, "BARCHART_COLOR")
	if barColor == nil {
		barColor, barColorIndex = findColumnByTag(columns, "COLOR")
	}
	if barchart != nil && xaxis != nil {
		r := renderInfo{
			Label:          labelValue,
			Subtitle:       subtitleValue,
			Tooltip:        tooltipValue,
			Type:           "barchartHorizontal",
			IndexAxisIndex: &xaxisIndex,
			ValueAxisIndex: &barchartIndex,
			MarkLines:      markLines,
		}
		if barCat != nil {
			r.CategoryIndex = &barCatIndex
		}
		if barColor != nil {
			r.ColorIndex = &barColorIndex
		}
		return r
	}
	barchartStacked, barchartStackedIndex := findColumnByTag(columns, "BARCHART_STACKED")
	if barchartStacked == nil {
		barchartStacked, barchartStackedIndex = findColumnByTag(columns, "BARCHART_STACKED_PERCENT")
	}
	if barchartStacked == nil {
		// Alias for BARCHART_STACKED_PERCENT
		barchartStacked, barchartStackedIndex = findColumnByTag(columns, "BARCHART_PERCENT_STACKED")
	}
	if barchartStacked != nil && xaxis != nil {
		r := renderInfo{
			Label:          labelValue,
			Subtitle:       subtitleValue,
			Tooltip:        tooltipValue,
			Type:           "barchartHorizontalStacked",
			IndexAxisIndex: &xaxisIndex,
			ValueAxisIndex: &barchartStackedIndex,
			MarkLines:      markLines,
		}
		if barCat != nil {
			r.CategoryIndex = &barCatIndex
		}
		if barColor != nil {
			r.ColorIndex = &barColorIndex
		}
		return r
	}

	yaxis, yaxisIndex := findColumnByTag(columns, "YAXIS")
	if barchart != nil && yaxis != nil {
		r := renderInfo{
			Label:          labelValue,
			Subtitle:       subtitleValue,
			Tooltip:        tooltipValue,
			Type:           "barchartVertical",
			IndexAxisIndex: &yaxisIndex,
			ValueAxisIndex: &barchartIndex,
			MarkLines:      markLines,
		}
		if barCat != nil {
			r.CategoryIndex = &barCatIndex
		}
		if barColor != nil {
			r.ColorIndex = &barColorIndex
		}
		return r
	}
	if barchartStacked != nil && yaxis != nil {
		r := renderInfo{
			Label:          labelValue,
			Subtitle:       subtitleValue,
			Tooltip:        tooltipValue,
			Type:           "barchartVerticalStacked",
			IndexAxisIndex: &yaxisIndex,
			ValueAxisIndex: &barchartStackedIndex,
			MarkLines:      markLines,
		}
		if barCat != nil {
			r.CategoryIndex = &barCatIndex
		}
		if barColor != nil {
			r.ColorIndex = &barColorIndex
		}
		return r
	}

	dropdown, dropdownIndex := findColumnByTag(columns, "DROPDOWN")
	if dropdown != nil {
		label, labelIndex := findColumnByTag(columns, "LABEL")
		r := renderInfo{
			Label:      labelValue,
			Subtitle:   subtitleValue,
			Tooltip:    tooltipValue,
			Type:       "dropdown",
			ValueIndex: &dropdownIndex,
		}
		if label != nil {
			r.LabelIndex = &labelIndex
		}
		return r
	}

	dropdownMulti, dropdownMultiIndex := findColumnByTag(columns, "DROPDOWN_MULTI")
	if dropdownMulti != nil {
		label, labelIndex := findColumnByTag(columns, "LABEL")
		hint, hintIndex := findColumnByTag(columns, "HINT")
		r := renderInfo{
			Label:      labelValue,
			Subtitle:   subtitleValue,
			Tooltip:    tooltipValue,
			Type:       "dropdownMulti",
			ValueIndex: &dropdownMultiIndex,
		}
		if label != nil {
			r.LabelIndex = &labelIndex
		}
		if hint != nil {
			r.HintIndex = &hintIndex
		}
		return r
	}

	datepicker, datepickerIndex := findColumnByTag(columns, "DATEPICKER")
	if datepicker != nil {
		return renderInfo{
			Label:      labelValue,
			Subtitle:   subtitleValue,
			Tooltip:    tooltipValue,
			Type:       "datepicker",
			ValueIndex: &datepickerIndex,
		}
	}

	daterangeFrom, daterangeFromIndex := findColumnByTag(columns, "DATEPICKER_FROM")
	daterangeTo, daterangeToIndex := findColumnByTag(columns, "DATEPICKER_TO")
	if daterangeFrom != nil && daterangeTo != nil {
		return renderInfo{
			Label:     labelValue,
			Subtitle:  subtitleValue,
			Tooltip:   tooltipValue,
			Type:      "daterangePicker",
			FromIndex: &daterangeFromIndex,
			ToIndex:   &daterangeToIndex,
		}
	}

	downloadType := getDownloadType(columns)
	if downloadType != "" {
		var downloadIdIndex *int
		if downloadType == "pdf" {
			if idCol, idColIndex := findColumnByTag(columns, "ID"); idCol != nil {
				downloadIdIndex = &idColIndex
			}
		}
		return renderInfo{
			Label:           labelValue,
			Subtitle:        subtitleValue,
			Tooltip:         tooltipValue,
			Type:            "button",
			Download:        downloadType,
			DownloadIdIndex: downloadIdIndex,
		}
	}

	if isPlaceholder(columns, rows) {
		return renderInfo{
			Label:    labelValue,
			Subtitle: subtitleValue,
			Tooltip:  tooltipValue,
			Type:     "placeholder",
		}
	}

	gauge, gaugeIndex := findColumnByTag(columns, "GAUGE")
	isGaugePercent := false
	if gauge == nil {
		gauge, gaugeIndex = findColumnByTag(columns, "GAUGE_PERCENT")
		isGaugePercent = true
	}
	if gauge != nil && len(rows) == 1 {
		rangeCol, rangeIndex := findColumnByTag(columns, "RANGE")
		labelsCol, labelsIndex := findColumnByTag(columns, "LABELS")
		colorsCol, colorsIndex := findColumnByTag(columns, "COLORS")
		row := rows[0]
		rangeArr := []any{}
		if rangeCol != nil {
			if rangeUnion, ok := row[rangeIndex].(duckdb.Union); ok {
				// TODO: Assert that gaugeUnion.Tag and rangeUnion.Tag match; gaugeUnion := row[gaugeIndex].(duckdb.Union)
				if arr, ok := rangeUnion.Value.([]any); ok {
					rangeArr = arr
				}
			}
		}
		// TODO: warn if range length is less than 2
		if lessThanTwoUniqueRangeValues(rangeArr) {
			// default values
			var gaugeValue float64 = 0.0
			var isInterval bool = false
			var singleValue float64
			hasSingleValue := false
			if len(rangeArr) == 1 {
				switch v := rangeArr[0].(type) {
				case float64:
					singleValue = normalizeUnionFloat64(v)
					hasSingleValue = true
				case duckdb.Interval:
					singleValue = float64(formatInterval(v))
					hasSingleValue = true
				}
			}
			if gauge, ok := row[gaugeIndex].(duckdb.Union); ok {
				switch v := gauge.Value.(type) {
				case float64:
					gaugeValue = normalizeUnionFloat64(v)
				case duckdb.Interval:
					isInterval = true
				}
			}
			if hasSingleValue && singleValue > 0 && gaugeValue >= 0 {
				rangeArr = []any{0.0, singleValue}
			} else if isInterval {
				// 1 hour in milliseconds
				rangeArr = []any{0.0, float64(60 * 60 * 1000)}
			} else if isGaugePercent && gaugeValue >= 0 && gaugeValue <= 1 {
				rangeArr = []any{0.0, 1.0}
			} else {
				absValue := math.Abs(gaugeValue)
				var nextPower float64 = 10.0
				if absValue > 0 {
					nextPower = math.Pow(10, math.Ceil(math.Log10(absValue)))
				}
				if gaugeValue < 0 {
					rangeArr = []any{-nextPower, nextPower}
				} else if gaugeValue > 0 {
					rangeArr = []any{0.0, nextPower}
				} else {
					rangeArr = []any{0.0, 10.0}
				}
			}
		}
		labelsArr := []any{}
		if labelsCol != nil {
			if labelsUnion, ok := row[labelsIndex].(duckdb.Union); ok {
				if arr, ok := labelsUnion.Value.([]any); ok {
					labelsArr = arr
				}
			}
		}
		// TODO: warn if labels length doesn't match range length
		labelsLen := len(labelsArr)
		colorsArr := []any{}
		if colorsCol != nil {
			if colorsUnion, ok := row[colorsIndex].(duckdb.Union); ok {
				if arr, ok := colorsUnion.Value.([]any); ok {
					colorsArr = arr
				}
			}
		}
		// TODO: warn if colors length doesn't match range length
		colorsLen := len(colorsArr)
		categories := []GaugeCategory{}
		fromAny := rangeArr[0]
		from, ok := fromAny.(float64)
		if ok {
			from = normalizeUnionFloat64(from)
		} else {
			from = float64(formatInterval(fromAny))
		}
		for i := 1; i < len(rangeArr); i++ {
			toAny := rangeArr[i]
			to, ok := toAny.(float64)
			if ok {
				to = normalizeUnionFloat64(to)
			} else {
				to = float64(formatInterval(toAny))
			}
			g := GaugeCategory{
				From: from,
				To:   to,
			}
			if labelsLen >= i {
				if labelValue, ok := labelsArr[i-1].(string); ok {
					g.Label = labelValue
				}
			}
			if colorsLen >= i {
				if colorValue, ok := colorsArr[i-1].(string); ok {
					g.Color = colorValue
				}
			}
			categories = append(categories, g)
			from = to
		}
		r := renderInfo{
			Label:           labelValue,
			Subtitle:        subtitleValue,
			Tooltip:         tooltipValue,
			Type:            "gauge",
			ValueAxisIndex:  &gaugeIndex,
			GaugeCategories: categories,
		}
		return r
	}

	// Pie chart detection
	piechart, piechartIndex := findColumnByTag(columns, "PIECHART")
	if piechart == nil {
		piechart, piechartIndex = findColumnByTag(columns, "PIECHART_PERCENT")
	}
	isDonut := false
	if piechart == nil {
		piechart, piechartIndex = findColumnByTag(columns, "DONUTCHART")
		isDonut = true
	}
	if piechart == nil {
		piechart, piechartIndex = findColumnByTag(columns, "DONUTCHART_PERCENT")
		isDonut = true
	}
	if piechart != nil {
		pieCat, pieCatIndex := findColumnByTag(columns, "PIECHART_CATEGORY")
		if pieCat == nil {
			pieCat, pieCatIndex = findColumnByTag(columns, "DONUTCHART_CATEGORY")
		}
		if pieCat == nil {
			pieCat, pieCatIndex = findColumnByTag(columns, "CATEGORY")
		}
		pieColor, pieColorIndex := findColumnByTag(columns, "PIECHART_COLOR")
		if pieColor == nil {
			pieColor, pieColorIndex = findColumnByTag(columns, "COLOR")
		}
		renderType := "piechart"
		if isDonut {
			renderType = "donutchart"
		}
		r := renderInfo{
			Label:          labelValue,
			Subtitle:       subtitleValue,
			Tooltip:        tooltipValue,
			Type:           renderType,
			ValueAxisIndex: &piechartIndex,
		}
		if pieCat != nil {
			r.CategoryIndex = &pieCatIndex
		}
		if pieColor != nil {
			r.ColorIndex = &pieColorIndex
		}
		return r
	}

	boxplotIndex := findBoxplotColumnIndex(columns)
	boxplotColor, boxplotColorIndex := findColumnByTag(columns, "COLOR")
	if boxplotIndex > -1 && xaxis != nil {
		r := renderInfo{
			Label:          labelValue,
			Subtitle:       subtitleValue,
			Tooltip:        tooltipValue,
			Type:           "boxplot",
			IndexAxisIndex: &xaxisIndex,
			ValueAxisIndex: &boxplotIndex,
			MarkLines:      markLines,
		}
		if boxplotColor != nil {
			r.ColorIndex = &boxplotColorIndex
		}
		return r
	}

	inputTag, inputTagIndex := findColumnByTag(columns, "INPUT")
	if inputTag != nil && len(rows) == 1 {
		return renderInfo{
			Label:     labelValue,
			Subtitle:  subtitleValue,
			Tooltip:   tooltipValue,
			Type:      "input",
			HintIndex: &inputTagIndex,
		}
	}

	if len(rows) == 1 {
		firstRow := rows[0]
		valueSize := ""
		var valueIndex *int
		if _, i := findColumnByTag(columns, "TEXT_SMALL"); i != -1 {
			valueSize = "small"
			valueIndex = &i
		} else if _, i := findColumnByTag(columns, "TEXT_MEDIUM"); i != -1 {
			valueSize = "medium"
			valueIndex = &i
		} else if _, i := findColumnByTag(columns, "TEXT_LARGE"); i != -1 {
			valueSize = "large"
			valueIndex = &i
		}

		if len(firstRow) == 1 {
			return renderInfo{
				Label:      labelValue,
				Subtitle:   subtitleValue,
				Tooltip:    tooltipValue,
				Type:       "value",
				ValueSize:  valueSize,
				ValueIndex: valueIndex,
			}
		}
		compareTag, compareTagIndex := findColumnByTag(columns, "COMPARE")
		if compareTag != nil && len(firstRow) == 2 {
			return renderInfo{
				Label:        labelValue,
				Subtitle:     subtitleValue,
				Tooltip:      tooltipValue,
				CompareIndex: &compareTagIndex,
				Type:         "value",
				ValueSize:    valueSize,
				ValueIndex:   valueIndex,
			}
		}
	}

	trendTagIndices := findAllColumnsByTag(columns, "TREND")
	r := renderInfo{
		Label:    labelValue,
		Subtitle: subtitleValue,
		Tooltip:  tooltipValue,
		Type:     "table",
	}
	if len(trendTagIndices) > 0 {
		r.TrendIndex = trendTagIndices
	}
	return r
}

func getTimestampType(rows Rows, index int) (string, error) {
	hasYear := false
	hasMonth := false
	hasDay := false
	hasHour := false
	hasMSN := false
	for _, row := range rows {
		r := row[index]
		if r == nil {
			continue
		}
		t, ok := r.(time.Time)
		if !ok {
			return "", fmt.Errorf("invalid timestamp value: %v", row[index])
		}
		if t.Minute() != 0 || t.Second() != 0 || t.Nanosecond() != 0 {
			hasMSN = true
		}
		if t.Hour() != 0 {
			hasHour = true
		}
		if t.Year() != 1 {
			hasYear = true
		}
		if t.Month() != 1 {
			hasMonth = true
		}
		if t.Day() != 1 {
			hasDay = true
		}
		if hasMSN && (hasYear || hasMonth || hasDay) {
			// timestamp is the only type that allows to stop checking values early
			// for the rest we have to check all values to be sure
			return "timestamp", nil
		}
	}
	if len(rows) < 2 {
		return "timestamp", nil
	}
	if !hasDay && !hasMonth && !hasYear && (hasHour || hasMSN) {
		return "time", nil
	}
	if hasMSN {
		return "timestamp", nil
	}
	if hasHour {
		return "hour", nil
	}
	if hasDay {
		return "date", nil
	}
	if hasMonth {
		return "month", nil
	}
	return "year", nil
}

// TODO: We can make this more performant for TIME values since we can know if it's time by checking union.Tag
func getUnionTimestampType(rows Rows, index int) (string, error) {
	hasYear := false
	hasMonth := false
	hasDay := false
	hasHour := false
	hasMSN := false
	for _, row := range rows {
		r := row[index]
		if r == nil {
			continue
		}
		u, ok := r.(duckdb.Union)
		if !ok {
			return "", fmt.Errorf("invalid timestamp union value: %v", row[index])
		}
		t, ok := u.Value.(time.Time)
		if !ok {
			return "", fmt.Errorf("invalid timestamp value: %v", row[index])
		}
		if t.Minute() != 0 || t.Second() != 0 || t.Nanosecond() != 0 {
			hasMSN = true
		}
		if t.Hour() != 0 {
			hasHour = true
		}
		if t.Year() != 1 {
			hasYear = true
		}
		if t.Month() != 1 {
			hasMonth = true
		}
		if t.Day() != 1 {
			hasDay = true
		}
		if hasMSN && (hasYear || hasMonth || hasDay) {
			// timestamp is the only type that allows to stop checking values early
			// for the rest we have to check all values to be sure
			return "timestamp", nil
		}
	}
	if len(rows) < 2 {
		return "timestamp", nil
	}
	if !hasDay && !hasMonth && !hasYear && (hasHour || hasMSN) {
		return "time", nil
	}
	if hasMSN {
		return "timestamp", nil
	}
	if hasHour {
		return "hour", nil
	}
	if hasDay {
		return "date", nil
	}
	if hasMonth {
		return "month", nil
	}
	return "year", nil
}

func getChartType(rows Rows, index int) (string, error) {
	if len(rows) == 0 {
		return "number", nil
	}
	if union, ok := rows[0][index].(duckdb.Union); ok {
		if _, ok := union.Value.(duckdb.Interval); ok {
			return "duration", nil
		}
	}
	return "number", nil
}

func getAxisType(rows Rows, index int) (string, error) {
	if len(rows) == 0 {
		return "string", nil
	}
	// Try timestamp first
	if s, err := getUnionTimestampType(rows, index); err == nil {
		return s, nil
	}
	// Then try number and fallback to string
	for _, row := range rows {
		union, ok := row[index].(duckdb.Union)
		if !ok {
			return "", fmt.Errorf("invalid union value for axis value, got: %v (type %T, column %v)", row[index], row[index], index)
		}
		if strings.HasSuffix(union.Tag, "_interval") {
			return "duration", nil
		}
		if strings.HasSuffix(union.Tag, "_time") {
			return "time", nil
		}
		if strings.HasSuffix(union.Tag, "_double") {
			return "number", nil
		}
	}
	return "string", nil
}

func readSQLVariables(app *App, ctx context.Context, conn *sqlx.Conn, setMatches [][]string, sqlDefaultVars map[string]any, remainingBudget int64) (int64, error) {
	var totalBytes int64
	maxVarBytes := app.queryMaxBytes()
	for _, m := range setMatches {
		if len(m) > 1 {
			varName := strings.ToLower(m[1])
			if !util.IsValidVariableName(varName) {
				continue
			}
			queryCtx, cancel := withQueryTimeout(ctx, app.queryTimeout())
			rows, err := conn.QueryxContext(queryCtx, fmt.Sprintf("SELECT getvariable('%s');", util.EscapeSQLString(varName)))
			if err != nil {
				err = wrapQueryTimeoutErr(queryCtx, ctx, err)
				cancel()
				return totalBytes, fmt.Errorf("failed to read variable %q: %w", varName, err)
			}
			if rows.Next() {
				row, err := rows.SliceScan()
				if err != nil {
					err = wrapQueryTimeoutErr(queryCtx, ctx, err)
					_ = rows.Close()
					cancel()
					return totalBytes, fmt.Errorf("failed to scan variable %q: %w", varName, err)
				}
				if len(row) > 0 {
					budget := maxVarBytes
					if remainingBudget > 0 && (budget <= 0 || remainingBudget-totalBytes < budget) {
						budget = remainingBudget - totalBytes
						if budget < 0 {
							budget = 0
						}
					}
					valBytes, exceeded := estimateValueBytesBounded(row[0], budget)
					if exceeded || (maxVarBytes > 0 && valBytes > maxVarBytes) {
						_ = rows.Close()
						cancel()
						return totalBytes, fmt.Errorf("%w (%d bytes) reading variable %q", ErrQueryResultTooLarge, maxVarBytes, varName)
					}
					totalBytes += valBytes
					if remainingBudget > 0 && totalBytes > remainingBudget {
						_ = rows.Close()
						cancel()
						return totalBytes, fmt.Errorf("%w (%d bytes total across dashboard)", ErrQueryResultTooLarge, app.dashboardMaxBytes())
					}
					sqlDefaultVars[varName] = row[0]
				}
			}
			if err := rows.Err(); err != nil {
				err = wrapQueryTimeoutErr(queryCtx, ctx, err)
				_ = rows.Close()
				cancel()
				return totalBytes, fmt.Errorf("failed reading variable %q: %w", varName, err)
			}
			if err := rows.Close(); err != nil {
				cancel()
				return totalBytes, fmt.Errorf("failed to close rows for variable %q: %w", varName, err)
			}
			cancel()
		}
	}
	return totalBytes, nil
}

func extractSQLDefaultString(val any) string {
	if val == nil {
		return ""
	}
	if s, ok := val.(string); ok {
		return s
	}
	if arr, ok := val.([]any); ok {
		if len(arr) == 0 || arr[0] == nil {
			return ""
		}
		if s, ok := arr[0].(string); ok {
			return s
		}
		return fmt.Sprint(arr[0])
	}
	if arr, ok := val.([]string); ok {
		if len(arr) == 0 {
			return ""
		}
		return arr[0]
	}
	return fmt.Sprint(val)
}

func extractSQLDefaultSlice(val any) []string {
	if val == nil {
		return []string{}
	}
	if arr, ok := val.([]any); ok {
		res := make([]string, 0, len(arr))
		for _, item := range arr {
			if item == nil {
				res = append(res, "")
			} else if s, ok := item.(string); ok {
				res = append(res, s)
			} else {
				res = append(res, fmt.Sprint(item))
			}
		}
		return res
	}
	if arr, ok := val.([]string); ok {
		return arr
	}
	if s, ok := val.(string); ok {
		return []string{s}
	}
	return []string{fmt.Sprint(val)}
}

func isDropdownValueInData(data Rows, columnIndex int, target string) (bool, error) {
	for i, row := range data {
		union, ok := row[columnIndex].(duckdb.Union)
		if !ok {
			return false, fmt.Errorf("invalid union value for dropdown value, got: %v (type %t, row, %v, column %v)", row[columnIndex], row[columnIndex], i, columnIndex)
		}
		val, ok := union.Value.(string)
		if !ok {
			if union.Value == nil {
				val = ""
			} else {
				return false, fmt.Errorf("invalid string value for dropdown value, got: %v (type %t, row, %v, column %v)", row[columnIndex], row[columnIndex], i, columnIndex)
			}
		}
		if val == target {
			return true, nil
		}
	}
	return false, nil
}

func filterDropdownMultiValues(data Rows, columnIndex int, candidates []string) ([]string, error) {
	if len(candidates) == 0 {
		return []string{}, nil
	}
	paramsToCheck := map[string]bool{}
	for _, param := range candidates {
		paramsToCheck[param] = true
	}
	for i, row := range data {
		union, ok := row[columnIndex].(duckdb.Union)
		if !ok {
			return nil, fmt.Errorf("invalid union value for dropdown-multi value, got: %v (type %T, row %v, column %v)", row[columnIndex], row[columnIndex], i, columnIndex)
		}
		val, ok := union.Value.(string)
		if !ok {
			if union.Value == nil {
				val = ""
			} else {
				return nil, fmt.Errorf("invalid string value for dropdown-multi value, got: %v (type %T, row %v, column %v)", row[columnIndex], row[columnIndex], i, columnIndex)
			}
		}
		if paramsToCheck[val] {
			delete(paramsToCheck, val)
			if len(paramsToCheck) == 0 {
				break
			}
		}
	}
	if len(paramsToCheck) == 0 {
		return candidates, nil
	}
	cleanedParams := make([]string, 0, len(candidates)-len(paramsToCheck))
	for _, param := range candidates {
		if paramsToCheck[param] {
			continue
		}
		cleanedParams = append(cleanedParams, param)
	}
	return cleanedParams, nil
}

// TODO: test and harden variable escaping
// TODO: assert that variables in query are set. otherwise it silently falls back to empty string
// NOTE: Technically we don't need to reset variables since we are not reusing connections. I just have a better feeling with this.
func collectVars(singleVars map[string]string, multiVars map[string][]string, protectedVariables map[string]any, sqlDefaultVars map[string]any, renderType string, queryParams url.Values, columns []Column, data Rows) (any, error) {
	protectedLower := make(map[string]bool, len(protectedVariables))
	for k := range protectedVariables {
		protectedLower[strings.ToLower(k)] = true
	}
	var defaultValue any

	// Fetch vars from dropdown
	if renderType == "dropdown" {
		columnName := ""
		columnIndex := -1
		for i, col := range columns {
			if col.Tag == "value" {
				columnName = col.Name
				columnIndex = i
				break
			}
		}
		if columnName == "" {
			return nil, fmt.Errorf("missing value column for dropdown")
		}
		if !util.IsValidVariableName(columnName) {
			return nil, fmt.Errorf("invalid variable name %q for dropdown", columnName)
		}
		varName := strings.ToLower(columnName)
		if protectedLower[varName] {
			return nil, nil
		}

		var sqlDefaultStr *string
		if rawDefault, hasSQLDefault := sqlDefaultVars[varName]; hasSQLDefault {
			candidate := extractSQLDefaultString(rawDefault)
			isValid, err := isDropdownValueInData(data, columnIndex, candidate)
			if err != nil {
				return nil, err
			}
			if isValid {
				sqlDefaultStr = &candidate
				defaultValue = candidate
			}
		}

		param := queryParams.Get(columnName)
		hasValidParam := false
		if queryParams.Has(columnName) {
			isValidVar, err := isDropdownValueInData(data, columnIndex, param)
			if err != nil {
				return nil, err
			}
			if isValidVar {
				hasValidParam = true
			}
		}
		if !hasValidParam {
			if sqlDefaultStr != nil {
				param = *sqlDefaultStr
			} else {
				if len(data) == 0 {
					// No vars for dropdown without options
					return nil, nil
				}
				// Set default value to first row
				union, ok := data[0][columnIndex].(duckdb.Union)
				if !ok {
					return nil, fmt.Errorf("invalid union value as first value for default dropdown value, got: %v (type %T, column %v)", data[0][columnIndex], data[0][columnIndex], columnIndex)
				}
				param, ok = union.Value.(string)
				if !ok {
					if union.Value == nil {
						param = ""
					} else {
						return nil, fmt.Errorf("invalid string value as first value for default dropdown value, got: %v (type %T, column %v)", data[0][columnIndex], data[0][columnIndex], columnIndex)
					}
				}
			}
		}
		singleVars[varName] = "'" + util.EscapeSQLString(param) + "'"
	}

	// Fetch vars from dropdownMulti
	if renderType == "dropdownMulti" {
		columnName := ""
		columnIndex := -1
		for i, col := range columns {
			if col.Tag == "value" {
				columnName = col.Name
				columnIndex = i
				break
			}
		}
		if columnName == "" {
			return nil, fmt.Errorf("missing value column for dropdownMulti")
		}
		if !util.IsValidVariableName(columnName) {
			return nil, fmt.Errorf("invalid variable name %q for dropdownMulti", columnName)
		}
		varName := strings.ToLower(columnName)
		if protectedLower[varName] {
			return nil, nil
		}

		var sqlDefaultParams []string
		rawDefault, hasSQLDefault := sqlDefaultVars[varName]
		if hasSQLDefault {
			candidates := extractSQLDefaultSlice(rawDefault)
			if len(candidates) > util.MaxMultiVariableCount {
				return nil, fmt.Errorf("dropdownMulti variable %q item count (%d) exceeds maximum allowed count of %d", columnName, len(candidates), util.MaxMultiVariableCount)
			}
			for _, item := range candidates {
				if len(item) > util.MaxMultiVariableItemLength {
					return nil, fmt.Errorf("dropdownMulti variable %q item exceeds maximum allowed length of %d characters", columnName, util.MaxMultiVariableItemLength)
				}
			}
			var err error
			sqlDefaultParams, err = filterDropdownMultiValues(data, columnIndex, candidates)
			if err != nil {
				return nil, err
			}
			defaultValue = sqlDefaultParams
		}

		params := queryParams[columnName]
		if len(params) > util.MaxMultiVariableCount {
			return nil, fmt.Errorf("dropdownMulti variable %q item count (%d) exceeds maximum allowed count of %d", columnName, len(params), util.MaxMultiVariableCount)
		}
		for _, param := range params {
			if len(param) > util.MaxMultiVariableItemLength {
				return nil, fmt.Errorf("dropdownMulti variable %q item exceeds maximum allowed length of %d characters", columnName, util.MaxMultiVariableItemLength)
			}
		}
		paramWasProvided := queryParams.Has(columnName)
		if len(params) > 0 {
			var err error
			params, err = filterDropdownMultiValues(data, columnIndex, params)
			if err != nil {
				return nil, err
			}
		}
		if len(params) == 0 && !paramWasProvided {
			if hasSQLDefault {
				params = sqlDefaultParams
			} else {
				// Set default value to all rows only when no parameter was provided
				for i, row := range data {
					union, ok := row[columnIndex].(duckdb.Union)
					if !ok {
						return nil, fmt.Errorf("invalid union value for default dropdown-multi value, got: %v (type %T, row %v, column %v)", row[columnIndex], row[columnIndex], i, columnIndex)
					} else {
						val, ok := union.Value.(string)
						if !ok {
							if union.Value == nil {
								val = ""
							} else {
								return nil, fmt.Errorf("invalid string value for default dropdown-multi value, got: %v (type %T, row %v, column %v)", row[columnIndex], row[columnIndex], i, columnIndex)
							}
						}
						params = append(params, val)
					}
				}
			}
		}
		// If paramWasProvided but params is empty, we keep it as empty array
		multiVars[varName] = params
	}

	// Fetch vars from datepicker
	if renderType == "datepicker" {
		if len(data) == 0 {
			return nil, nil
		}
		columnName := ""
		defaultValueIndex := -1
		for i, col := range columns {
			if col.Tag == "default" {
				columnName = col.Name
				defaultValueIndex = i
				break
			}
		}
		if columnName == "" {
			return nil, fmt.Errorf("missing datepicker column")
		}
		if !util.IsValidVariableName(columnName) {
			return nil, fmt.Errorf("invalid variable name %q for datepicker", columnName)
		}
		varName := strings.ToLower(columnName)
		if protectedLower[varName] {
			return nil, nil
		}
		param := queryParams.Get(columnName)
		if param == "" {
			// Set default value
			if defaultValueIndex != -1 {
				val := data[0][defaultValueIndex].(duckdb.Union).Value
				if val != nil {
					date := val.(time.Time)
					param = date.Format(time.DateOnly)
				}
			}
		} else {
			// Check if param is a valid date
			if !isDateString(param) {
				return nil, fmt.Errorf("invalid date for datepicker query param '%s': %s", columnName, param)
			}
		}
		if param != "" {
			singleVars[varName] = "DATE '" + util.EscapeSQLString(param) + "'"
		}
	}

	// Fetch vars from daterangePicker
	if renderType == "daterangePicker" {
		if len(data) == 0 {
			return nil, nil
		}
		fromColumnName := ""
		toColumnName := ""
		fromDefaultValueIndex := -1
		toDefaultValueIndex := -1
		for i, col := range columns {
			if col.Tag == "defaultFrom" {
				fromColumnName = col.Name
				fromDefaultValueIndex = i
			}
			if col.Tag == "defaultTo" {
				toColumnName = col.Name
				toDefaultValueIndex = i
			}
		}
		if fromColumnName == "" {
			return nil, fmt.Errorf("missing DATEPICKER_FROM column")
		}
		if !util.IsValidVariableName(fromColumnName) {
			return nil, fmt.Errorf("invalid variable name %q for daterangePicker (from)", fromColumnName)
		}
		if toColumnName == "" {
			return nil, fmt.Errorf("missing DATEPICKER_TO column")
		}
		if !util.IsValidVariableName(toColumnName) {
			return nil, fmt.Errorf("invalid variable name %q for daterangePicker (to)", toColumnName)
		}
		fromVarName := strings.ToLower(fromColumnName)
		toVarName := strings.ToLower(toColumnName)
		if protectedLower[fromVarName] {
			return nil, nil
		}
		if protectedLower[toVarName] {
			return nil, nil
		}
		fromParam := queryParams.Get(fromColumnName)
		if fromParam == "" {
			// Set default value
			if fromDefaultValueIndex != -1 {
				val := data[0][fromDefaultValueIndex].(duckdb.Union).Value
				if val != nil {
					date := val.(time.Time)
					fromParam = date.Format(time.DateOnly)
				}
			}
		} else {
			// Check if fromParam is a valid date
			if !isDateString(fromParam) {
				return nil, fmt.Errorf("invalid date for datepicker query fromParam '%s': %s", fromColumnName, fromParam)
			}
		}
		if fromParam != "" {
			singleVars[fromVarName] = "TIMESTAMP '" + util.EscapeSQLString(fromParam) + "'"
		}
		toParam := queryParams.Get(toColumnName)
		if toParam == "" {
			// Set default value
			if toDefaultValueIndex != -1 {
				val := data[0][toDefaultValueIndex].(duckdb.Union).Value
				if val != nil {
					date := val.(time.Time)
					toParam = date.Format(time.DateOnly)
				}
			}
		} else {
			// Check if toParam is a valid date
			if !isDateString(toParam) {
				return nil, fmt.Errorf("invalid date for datepicker query toParam '%s': %s", toColumnName, toParam)
			}
		}
		if toParam != "" {
			singleVars[toVarName] = "TIMESTAMP '" + util.EscapeSQLString(toParam) + " 23:59:59.999999'"
		}
	}

	// Fetch vars from input
	if renderType == "input" {
		columnName := ""
		for _, col := range columns {
			if col.Tag == "hint" {
				columnName = col.Name
				break
			}
		}
		if columnName == "" {
			return nil, fmt.Errorf("missing hint column for input")
		}
		if !util.IsValidVariableName(columnName) {
			return nil, fmt.Errorf("invalid variable name %q for input", columnName)
		}
		varName := strings.ToLower(columnName)
		if protectedLower[varName] {
			return nil, nil
		}
		param := queryParams.Get(columnName)
		if rawDefault, hasSQLDefault := sqlDefaultVars[varName]; hasSQLDefault {
			sqlDefaultStr := extractSQLDefaultString(rawDefault)
			defaultValue = sqlDefaultStr
			if !queryParams.Has(columnName) {
				param = sqlDefaultStr
			}
		}
		if len(param) > util.MaxInputVariableLength {
			return nil, fmt.Errorf("input variable %q value exceeds maximum allowed length of %d characters", columnName, util.MaxInputVariableLength)
		}
		singleVars[varName] = "'" + util.EscapeSQLString(param) + "'"
	}
	return defaultValue, nil
}

// TODO: This shares a lot of code with collectVars. Also, should we really collect vars upfront like this? Or should we collect them when doing the actual download?
func collectDownloadLinkParams(downloadLinkParams url.Values, sqlDefaultVars map[string]any, renderType string, queryParams url.Values, columns []Column, data Rows) error {
	// Fetch vars from dropdown
	if renderType == "dropdown" {
		columnName := ""
		columnIndex := -1
		for i, col := range columns {
			if col.Tag == "value" {
				columnName = col.Name
				columnIndex = i
				break
			}
		}
		if columnName == "" {
			return fmt.Errorf("missing value column for dropdown")
		}
		if !util.IsValidVariableName(columnName) {
			return fmt.Errorf("invalid variable name %q for dropdown", columnName)
		}
		varName := strings.ToLower(columnName)
		var sqlDefaultStr *string
		if rawDefault, hasSQLDefault := sqlDefaultVars[varName]; hasSQLDefault {
			candidate := extractSQLDefaultString(rawDefault)
			isValid, err := isDropdownValueInData(data, columnIndex, candidate)
			if err != nil {
				return err
			}
			if isValid {
				sqlDefaultStr = &candidate
			}
		}
		param := queryParams.Get(columnName)
		hasValidParam := false
		if queryParams.Has(columnName) {
			isValidVar, err := isDropdownValueInData(data, columnIndex, param)
			if err != nil {
				return err
			}
			if isValidVar {
				hasValidParam = true
			}
		}
		if !hasValidParam {
			if sqlDefaultStr != nil {
				param = *sqlDefaultStr
			} else {
				if len(data) == 0 {
					// No vars for dropdown without options
					return nil
				}
				// Set default value to first row
				union, ok := data[0][columnIndex].(duckdb.Union)
				if !ok {
					return fmt.Errorf("invalid union value as first value for default dropdown value, got: %v (type %T, column %v)", data[0][columnIndex], data[0][columnIndex], columnIndex)
				}
				param, ok = union.Value.(string)
				if !ok {
					if union.Value == nil {
						param = ""
					} else {
						return fmt.Errorf("invalid string value as first value for default dropdown value, got: %v (type %T, column %v)", data[0][columnIndex], data[0][columnIndex], columnIndex)
					}
				}
			}
		}
		downloadLinkParams.Set(columnName, param)
	}

	// Fetch vars from dropdownMulti
	if renderType == "dropdownMulti" {
		columnName := ""
		columnIndex := -1
		for i, col := range columns {
			if col.Tag == "value" {
				columnName = col.Name
				columnIndex = i
				break
			}
		}
		if columnName == "" {
			return fmt.Errorf("missing value column for dropdownMulti")
		}
		if !util.IsValidVariableName(columnName) {
			return fmt.Errorf("invalid variable name %q for dropdownMulti", columnName)
		}
		varName := strings.ToLower(columnName)
		var sqlDefaultParams []string
		rawDefault, hasSQLDefault := sqlDefaultVars[varName]
		if hasSQLDefault {
			candidates := extractSQLDefaultSlice(rawDefault)
			if len(candidates) > util.MaxMultiVariableCount {
				return fmt.Errorf("dropdownMulti variable %q item count (%d) exceeds maximum allowed count of %d", columnName, len(candidates), util.MaxMultiVariableCount)
			}
			for _, item := range candidates {
				if len(item) > util.MaxMultiVariableItemLength {
					return fmt.Errorf("dropdownMulti variable %q item exceeds maximum allowed length of %d characters", columnName, util.MaxMultiVariableItemLength)
				}
			}
			var err error
			sqlDefaultParams, err = filterDropdownMultiValues(data, columnIndex, candidates)
			if err != nil {
				return err
			}
		}
		params := queryParams[columnName]
		if len(params) > util.MaxMultiVariableCount {
			return fmt.Errorf("dropdownMulti variable %q item count (%d) exceeds maximum allowed count of %d", columnName, len(params), util.MaxMultiVariableCount)
		}
		for _, param := range params {
			if len(param) > util.MaxMultiVariableItemLength {
				return fmt.Errorf("dropdownMulti variable %q item exceeds maximum allowed length of %d characters", columnName, util.MaxMultiVariableItemLength)
			}
		}
		paramWasProvided := queryParams.Has(columnName)
		if len(params) > 0 {
			var err error
			params, err = filterDropdownMultiValues(data, columnIndex, params)
			if err != nil {
				return err
			}
		}
		if len(params) == 0 && !paramWasProvided {
			if hasSQLDefault {
				params = sqlDefaultParams
			} else {
				// Set default value to all rows only when no parameter was provided
				for i, row := range data {
					union, ok := row[columnIndex].(duckdb.Union)
					if !ok {
						return fmt.Errorf("invalid union value for default dropdown-multi value, got: %v (type %T, row %v, column %v)", row[columnIndex], row[columnIndex], i, columnIndex)
					} else {
						val, ok := union.Value.(string)
						if !ok {
							if union.Value == nil {
								val = ""
							} else {
								return fmt.Errorf("invalid string value for default dropdown-multi value, got: %v (type %T, row %v, column %v)", row[columnIndex], row[columnIndex], i, columnIndex)
							}
						}
						params = append(params, val)
					}
				}
			}
		}
		// If paramWasProvided or hasSQLDefault with empty params, keep it as empty array in downloadLinkParams
		if len(params) == 0 && (paramWasProvided || hasSQLDefault) {
			downloadLinkParams[columnName] = []string{}
		} else {
			for _, param := range params {
				downloadLinkParams.Add(columnName, param)
			}
		}
	}

	// Fetch vars from datepicker
	if renderType == "datepicker" {
		if len(data) == 0 {
			return nil
		}
		columnName := ""
		defaultValueIndex := -1
		for i, col := range columns {
			if col.Tag == "default" {
				columnName = col.Name
				defaultValueIndex = i
				break
			}
		}
		if columnName == "" {
			return fmt.Errorf("missing datepicker column")
		}
		if !util.IsValidVariableName(columnName) {
			return fmt.Errorf("invalid variable name %q for datepicker", columnName)
		}
		param := queryParams.Get(columnName)
		if param == "" {
			// Set default value
			if defaultValueIndex != -1 {
				val := data[0][defaultValueIndex].(duckdb.Union).Value
				if val != nil {
					date := val.(time.Time)
					param = date.Format(time.DateOnly)
				}
			}
		} else {
			// Check if param is a valid date
			if !isDateString(param) {
				return fmt.Errorf("invalid date for datepicker query param '%s': %s", columnName, param)
			}
		}
		if param != "" {
			downloadLinkParams.Set(columnName, param)
		}
	}

	// Fetch vars from daterangePicker
	if renderType == "daterangePicker" {
		if len(data) == 0 {
			return nil
		}
		fromColumnName := ""
		toColumnName := ""
		fromDefaultValueIndex := -1
		toDefaultValueIndex := -1
		for i, col := range columns {
			if col.Tag == "defaultFrom" {
				fromColumnName = col.Name
				fromDefaultValueIndex = i
			}
			if col.Tag == "defaultTo" {
				toColumnName = col.Name
				toDefaultValueIndex = i
			}
		}
		if fromColumnName == "" {
			return fmt.Errorf("missing DATEPICKER_FROM column")
		}
		if !util.IsValidVariableName(fromColumnName) {
			return fmt.Errorf("invalid variable name %q for daterangePicker (from)", fromColumnName)
		}
		if toColumnName == "" {
			return fmt.Errorf("missing DATEPICKER_TO column")
		}
		if !util.IsValidVariableName(toColumnName) {
			return fmt.Errorf("invalid variable name %q for daterangePicker (to)", toColumnName)
		}
		fromParam := queryParams.Get(fromColumnName)
		if fromParam == "" {
			// Set default value
			if fromDefaultValueIndex != -1 {
				val := data[0][fromDefaultValueIndex].(duckdb.Union).Value
				if val != nil {
					date := val.(time.Time)
					fromParam = date.Format(time.DateOnly)
				}
			}
		} else {
			// Check if fromParam is a valid date
			if !isDateString(fromParam) {
				return fmt.Errorf("invalid date for datepicker query fromParam '%s': %s", fromColumnName, fromParam)
			}
		}
		if fromParam != "" {
			downloadLinkParams.Set(fromColumnName, fromParam)
		}
		toParam := queryParams.Get(toColumnName)
		if toParam == "" {
			// Set default value
			if toDefaultValueIndex != -1 {
				val := data[0][toDefaultValueIndex].(duckdb.Union).Value
				if val != nil {
					date := val.(time.Time)
					toParam = date.Format(time.DateOnly)
				}
			}
		} else {
			// Check if toParam is a valid date
			if !isDateString(toParam) {
				return fmt.Errorf("invalid date for datepicker query toParam '%s': %s", toColumnName, toParam)
			}
		}
		if toParam != "" {
			downloadLinkParams.Set(toColumnName, toParam)
		}
	}

	// Fetch vars from input
	if renderType == "input" {
		columnName := ""
		for _, col := range columns {
			if col.Tag == "hint" {
				columnName = col.Name
				break
			}
		}
		if columnName == "" {
			return fmt.Errorf("missing hint column for input")
		}
		if !util.IsValidVariableName(columnName) {
			return fmt.Errorf("invalid variable name %q for input", columnName)
		}
		varName := strings.ToLower(columnName)
		param := queryParams.Get(columnName)
		if !queryParams.Has(columnName) {
			if rawDefault, hasSQLDefault := sqlDefaultVars[varName]; hasSQLDefault {
				param = extractSQLDefaultString(rawDefault)
			}
		}
		if len(param) > util.MaxInputVariableLength {
			return fmt.Errorf("input variable %q value exceeds maximum allowed length of %d characters", columnName, util.MaxInputVariableLength)
		}
		if param != "" || queryParams.Has(columnName) {
			downloadLinkParams.Set(columnName, param)
		}
	}
	return nil
}

func isDateString(stringDate string) bool {
	_, err := time.Parse(time.DateOnly, stringDate)
	return err == nil
}

func getTokenVars(variables map[string]any) (map[string]string, map[string][]string, error) {
	singleVars := map[string]string{}
	multiVars := map[string][]string{}
	keys := make([]string, 0, len(variables))
	for k := range variables {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	seenLower := make(map[string]string, len(keys))
	for _, k := range keys {
		v := variables[k]
		if !util.IsValidVariableName(k) {
			return singleVars, multiVars, fmt.Errorf("invalid variable name %q: must match ^[a-zA-Z_][a-zA-Z0-9_]*$ and be at most %d characters", k, util.MaxVariableNameLength)
		}
		lowerK := strings.ToLower(k)
		if prev, exists := seenLower[lowerK]; exists {
			return singleVars, multiVars, fmt.Errorf("duplicate variable name differing only in case: %q and %q", prev, k)
		}
		seenLower[lowerK] = k
		switch v := v.(type) {
		case string:
			if len(v) > util.MaxInputVariableLength {
				return singleVars, multiVars, fmt.Errorf("variable %q value exceeds maximum allowed length of %d characters", k, util.MaxInputVariableLength)
			}
			singleVars[lowerK] = "'" + util.EscapeSQLString(v) + "'"
		case []any:
			if len(v) > util.MaxMultiVariableCount {
				return singleVars, multiVars, fmt.Errorf("variable %q array size (%d) exceeds maximum allowed count of %d", k, len(v), util.MaxMultiVariableCount)
			}
			strSlice := make([]string, 0, len(v))
			for _, item := range v {
				if str, ok := item.(string); ok {
					if len(str) > util.MaxMultiVariableItemLength {
						return singleVars, multiVars, fmt.Errorf("variable %q array item exceeds maximum allowed length of %d characters", k, util.MaxMultiVariableItemLength)
					}
					strSlice = append(strSlice, str)
				} else {
					return singleVars, multiVars, fmt.Errorf("invalid type in array for key %s: %T", k, item)
				}
			}
			multiVars[lowerK] = strSlice
		default:
			return singleVars, multiVars, fmt.Errorf("unsupported type for key %s: %T", k, v)
		}
	}
	return singleVars, multiVars, nil
}

// Format as standard UUID string format (8-4-4-4-12)
func formatUUID(s []uint8) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", s[0:4], s[4:6], s[6:8], s[8:10], s[10:16])
}

// interval in milliseconds
func formatInterval(v any) int64 {
	interval := v.(duckdb.Interval)
	ms := interval.Micros / 1000
	ms += int64(interval.Days) * 24 * 60 * 60 * 1000
	ms += int64(interval.Months) * 30 * 24 * 60 * 60 * 1000
	return ms
}

// Convert time to ms since midnight
func formatTime(t time.Time) int64 {
	seconds := t.Hour()*3600 + t.Minute()*60 + t.Second()
	return int64(seconds*1000) + int64(t.Nanosecond()/1000000)
}

// Must be a single column and a single row.
// Row value must be a timestamp or interval.
// Column type must the be custom RELOAD type
func isReload(columns []*sql.ColumnType, rows Rows) bool {
	col, _ := findColumnByTag(columns, "RELOAD")
	if col == nil {
		return false
	}
	return (len(rows) == 0 || (len(rows) == 1 && len(rows[0]) == 1))
}

func getScheduleTime(rows Rows) int64 {
	if len(rows) == 0 {
		return 0
	}
	row := rows[0]
	if len(row) == 0 {
		return 0
	}
	val := rows[0][0]
	if len(row) == 0 || val == nil {
		return 0
	}
	if union, ok := val.(duckdb.Union); ok {
		if interval, ok := union.Value.(duckdb.Interval); ok {
			return time.Now().Add(time.Millisecond * time.Duration(formatInterval(interval))).UnixMilli()
		}
		if t, ok := union.Value.(time.Time); ok {
			// Convert to milliseconds since epoch
			return t.UnixMilli()
		}
		if s, ok := union.Value.(string); ok {
			if strings.ToLower(s) == "init" {
				return -1
			}
		}
		return 0
	}
	return 0
}

func isHeaderImage(columns []*sql.ColumnType, rows Rows) bool {
	col, _ := findColumnByTag(columns, "HEADER_IMAGE")
	if col == nil {
		return false
	}
	return len(rows) == 1 && len(rows[0]) == 1
}
func isFooterLink(columns []*sql.ColumnType, rows Rows) bool {
	col, _ := findColumnByTag(columns, "FOOTER_LINK")
	if col == nil {
		return false
	}
	return len(rows) == 1 && len(rows[0]) == 1
}

func isCSS(columns []*sql.ColumnType) bool {
	if len(columns) == 0 {
		return false
	}
	cssCols := findAllColumnsByTag(columns, "CSS")
	return len(cssCols) == len(columns)
}

func isCSSQuery(sqlString string) bool {
	return isCSSRegex.MatchString(stripSQLQuotes(sqlString, false))
}

func getUnionOrString(v any) string {
	if v == nil {
		return ""
	}
	if union, ok := v.(duckdb.Union); ok {
		if union.Value == nil {
			return ""
		}
		if str, ok := union.Value.(string); ok {
			return str
		}
		return fmt.Sprintf("%v", union.Value)
	}
	if str, ok := v.(string); ok {
		return str
	}
	return ""
}

func getUnionStringValue(rows Rows, colIndex int) string {
	if len(rows) == 0 || colIndex < 0 {
		return ""
	}
	row := rows[0]
	if colIndex >= len(row) || row[colIndex] == nil {
		return ""
	}
	if union, ok := row[colIndex].(duckdb.Union); ok {
		if str, ok := union.Value.(string); ok {
			return str
		}
		return ""
	}
	return ""
}

func getSingleValue(rows Rows) string {
	return getUnionStringValue(rows, 0)
}

func (app *App) getDashboardConn(ctx context.Context, variables map[string]any) (*sqlx.Conn, bool, func(), error) {
	setupCtx, cancel := withQueryTimeout(ctx, app.queryTimeout())
	defer cancel()

	db, dbCleanup, err := app.GetDuckDB(setupCtx)
	if err != nil {
		return nil, false, nil, fmt.Errorf("Error getting DB: %w", wrapQueryTimeoutErr(setupCtx, ctx, err))
	}
	// Register the per-DB budget UDF before opening a read-only PostgreSQL session-vars transaction.
	ensureBudgetUDFForDB(setupCtx, db)

	conn, err := db.Connx(setupCtx)
	if err != nil {
		dbCleanup()
		return nil, false, nil, fmt.Errorf("Error getting conn: %w", wrapQueryTimeoutErr(setupCtx, ctx, err))
	}

	if internalDBName := app.GetInternalDBName(); internalDBName != "" {
		searchPath := fmt.Sprintf("SET search_path = 'main,\"%s\".main,system';", util.EscapeSQLIdentifier(internalDBName))
		if _, err := conn.ExecContext(setupCtx, searchPath); err != nil {
			conn.Close()
			dbCleanup()
			return nil, false, nil, fmt.Errorf("Error setting search path: %w", wrapQueryTimeoutErr(setupCtx, ctx, err))
		}
	}

	inTransaction := false
	if !app.NoPgSessionVars && variables != nil {
		inTransaction, err = setupPgSessionVars(setupCtx, conn, app, variables)
		if err != nil {
			conn.Close()
			dbCleanup()
			return nil, false, nil, fmt.Errorf("Error setting up PostgreSQL session variables: %w", wrapQueryTimeoutErr(setupCtx, ctx, err))
		}
	}

	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			if inTransaction {
				rollbackPgTransaction(app, conn)
			}
			conn.Close()
			dbCleanup()
		})
	}

	return conn, inTransaction, cleanup, nil
}

func (app *App) runDashboardQuery(ctx context.Context, conn *sqlx.Conn, sqlString string, queryIndex int, dashboardID string, singleVars map[string]string, multiVars map[string][]string) (Rows, []*sql.ColumnType, error) {
	rows, colTypes, _, err := app.runDashboardQueryWithBudget(ctx, conn, sqlString, queryIndex, dashboardID, singleVars, multiVars, 0)
	return rows, colTypes, err
}

func (app *App) runDashboardQueryWithBudget(ctx context.Context, conn *sqlx.Conn, sqlString string, queryIndex int, dashboardID string, singleVars map[string]string, multiVars map[string][]string, remainingDashboardBytes int64) (Rows, []*sql.ColumnType, int64, error) {
	queryCtx, cancel := withQueryTimeout(ctx, app.queryTimeout())
	defer cancel()

	varPrefix, varCleanup := buildVarPrefixNoSearchPath(app, singleVars, multiVars)
	if varPrefix != "" {
		if _, err := conn.ExecContext(queryCtx, varPrefix); err != nil {
			err = wrapQueryTimeoutErr(queryCtx, ctx, err)
			if varCleanup != "" {
				cCtx, cCancel := cleanupContext(ctx)
				_, _ = conn.ExecContext(cCtx, varCleanup)
				cCancel()
			}
			return nil, nil, 0, fmt.Errorf("Error setting vars in query %d: %w", queryIndex, err)
		}
	}
	maxRows := app.queryMaxRows()
	maxBytes := app.queryMaxBytes()
	effectiveMaxBytes := maxBytes
	dashboardBounded := false
	if remainingDashboardBytes > 0 && (effectiveMaxBytes <= 0 || remainingDashboardBytes < effectiveMaxBytes) {
		effectiveMaxBytes = remainingDashboardBytes
		dashboardBounded = true
	}

	execSQL, isBudgetExceeded, budgetCleanup := prepareBoundedSelectQuery(app.hasBudgetUDF(queryCtx), sqlString, maxRows, inEngineRenderBudget(effectiveMaxBytes))
	defer budgetCleanup()

	budgetTooLargeErr := func() error {
		if dashboardBounded {
			return fmt.Errorf("%w (%d bytes total across dashboard)", ErrQueryResultTooLarge, app.dashboardMaxBytes())
		}
		return fmt.Errorf("%w (%d bytes) in query %d", ErrQueryResultTooLarge, maxBytes, queryIndex+1)
	}

	rows, err := conn.QueryxContext(queryCtx, execSQL+";")
	if err != nil {
		if isBudgetExceeded() || isBudgetExceededErr(err) {
			err = budgetTooLargeErr()
		} else {
			err = wrapQueryTimeoutErr(queryCtx, ctx, err)
		}
	}
	if varCleanup != "" {
		cCtx, cCancel := cleanupContext(ctx)
		_, cleanupErr := conn.ExecContext(cCtx, varCleanup)
		cCancel()
		if cleanupErr != nil {
			if rows != nil {
				_ = rows.Close()
			}
			if err != nil {
				return nil, nil, 0, fmt.Errorf("Error querying DB in query %d: %w", queryIndex, err)
			}
			return nil, nil, 0, fmt.Errorf("Error cleaning up vars in query %d: %w", queryIndex, cleanupErr)
		}
	}
	if err != nil {
		return nil, nil, 0, fmt.Errorf("Error querying DB in query %d: %w", queryIndex, err)
	}
	defer rows.Close()

	queryRows, colTypes, scannedBytes, scanErr := app.scanDashboardRowsWithBudget(queryCtx, rows, queryIndex, dashboardID, remainingDashboardBytes)
	if scanErr != nil {
		if isBudgetExceeded() || isBudgetExceededErr(scanErr) {
			return nil, nil, scannedBytes, budgetTooLargeErr()
		}
		return nil, nil, scannedBytes, wrapQueryTimeoutErr(queryCtx, ctx, scanErr)
	}
	return queryRows, colTypes, scannedBytes, nil
}

func (app *App) scanDashboardRows(ctx context.Context, rows *sqlx.Rows, queryIndex int, dashboardID string) (Rows, []*sql.ColumnType, error) {
	queryRows, colTypes, _, err := app.scanDashboardRowsWithBudget(ctx, rows, queryIndex, dashboardID, 0)
	return queryRows, colTypes, err
}

func (app *App) scanDashboardRowsWithBudget(ctx context.Context, rows *sqlx.Rows, queryIndex int, dashboardID string, remainingDashboardBytes int64) (Rows, []*sql.ColumnType, int64, error) {
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, nil, 0, err
	}

	maxRows := app.queryMaxRows()
	maxBytes := app.queryMaxBytes()
	effectiveMaxBytes := maxBytes
	dashboardBounded := false
	if remainingDashboardBytes > 0 && (effectiveMaxBytes <= 0 || remainingDashboardBytes < effectiveMaxBytes) {
		effectiveMaxBytes = remainingDashboardBytes
		dashboardBounded = true
	}

	var totalBytes int64
	truncatedByRows := false

	queryRows := [][]any{}
	for rows.Next() {
		if len(queryRows) >= maxRows {
			truncatedByRows = true
			if app != nil && app.Logger != nil {
				app.Logger.InfoContext(ctx, "Query result too large, truncating", "dashboard", dashboardID, "queryIndex", queryIndex, "maxRows", maxRows)
			}
			break
		}
		row, err := rows.SliceScan()
		if err != nil {
			return nil, nil, totalBytes, err
		}
		var rowBudget int64
		if effectiveMaxBytes > 0 {
			rowBudget = effectiveMaxBytes - totalBytes
			if rowBudget < 0 {
				rowBudget = 0
			}
		}
		rowBytes, exceeded := estimateRowBytesBounded(row, rowBudget)
		totalBytes += rowBytes
		if exceeded || (effectiveMaxBytes > 0 && totalBytes > effectiveMaxBytes) {
			if dashboardBounded {
				return nil, nil, totalBytes, fmt.Errorf("%w (%d bytes total across dashboard)", ErrQueryResultTooLarge, app.dashboardMaxBytes())
			}
			return nil, nil, totalBytes, fmt.Errorf("%w (%d bytes) in query %d", ErrQueryResultTooLarge, maxBytes, queryIndex+1)
		}
		queryRows = append(queryRows, row)
	}
	if !truncatedByRows {
		if err := rows.Err(); err != nil {
			return nil, nil, totalBytes, err
		}
	}
	return queryRows, colTypes, totalBytes, nil
}

func lessThanTwoUniqueRangeValues(r []any) bool {
	if len(r) < 2 {
		return true
	}
	uniqueValues := make(map[float64]bool)
	for _, v := range r {
		switch v := v.(type) {
		case float64:
			uniqueValues[v] = true
		case duckdb.Interval:
			ms := float64(formatInterval(v))
			uniqueValues[ms] = true
		default:
			return true // Unsupported type
		}
		if len(uniqueValues) >= 2 {
			return false
		}
	}
	return true
}

func duckMapToMap(value any) any {
	if value == nil {
		return nil
	}

	switch v := value.(type) {
	case map[string]any:
		m := make(map[string]any)
		for k, val := range v {
			m[k] = duckMapToMap(val)
		}
		return m
	case duckdb.Map:
		m := make(map[string]any)
		for k, val := range v {
			m[fmt.Sprint(k)] = duckMapToMap(val)
		}
		return m
	case duckdb.OrderedMap:
		m := make(map[string]any)
		keys := v.Keys()
		values := v.Values()
		for i := 0; i < len(keys); i++ {
			m[fmt.Sprint(keys[i])] = duckMapToMap(values[i])
		}
		return m
	case *duckdb.OrderedMap:
		m := make(map[string]any)
		keys := v.Keys()
		values := v.Values()
		for i := 0; i < len(keys); i++ {
			m[fmt.Sprint(keys[i])] = duckMapToMap(values[i])
		}
		return m
	case []any:
		arr := make([]any, len(v))
		for i, val := range v {
			arr[i] = duckMapToMap(val)
		}
		return arr
	case duckdb.Union:
		return duckMapToMap(v.Value)
	case duckdb.Decimal:
		return v.Float64()
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
		return normalizeUnionFloat64(f)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil
		}
		return normalizeUnionFloat64(v)
	case duckdb.Interval:
		return formatInterval(v)
	case string:
		trimmed := strings.TrimSpace(v)
		if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
			var m map[string]any
			if err := json.Unmarshal([]byte(trimmed), &m); err == nil {
				return duckMapToMap(m)
			}
		} else if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			var arr []any
			if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
				return duckMapToMap(arr)
			}
		}
	}

	return value
}

// normalizeUnionFloat64 cleans up float32-to-float64 precision artifacts caused
// by DuckDB implicitly casting FLOAT values to DOUBLE inside Shaper's UNION types.
// When a float32 is cast to float64, its lower 29 mantissa bits are zero (float64(float32(n)) == n).
// Re-formatting with 32-bit shortest-decimal precision turns 0.33000001311302185 back into 0.33.
func normalizeUnionFloat64(n float64) float64 {
	if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) == n {
		return n
	}
	if float64(float32(n)) == n {
		s := strconv.FormatFloat(n, 'g', -1, 32)
		if parsed, err := strconv.ParseFloat(s, 64); err == nil {
			return parsed
		}
	}
	return n
}
