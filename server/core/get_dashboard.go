// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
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
		onSection: func(cols []parsedColumn, queryRows Rows) {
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
			_, sectionIndex := findParsedColumnByTag(cols, "SECTION")
			sectionTitle := getParsedStringValue(cols, queryRows, sectionIndex)
			if sectionTitle == "" {
				lastSection.Title = nil
			} else {
				lastSection.Title = &sectionTitle
			}
			_, subtitleIndex := findParsedColumnByTag(cols, "SUBTITLE")
			sectionSubtitle := getParsedStringValue(cols, queryRows, subtitleIndex)
			if sectionSubtitle == "" && exec.nextSubtitle != "" {
				sectionSubtitle = exec.nextSubtitle
				exec.nextSubtitle = ""
			}
			if sectionSubtitle == "" {
				lastSection.Subtitle = nil
			} else {
				lastSection.Subtitle = &sectionSubtitle
			}
			_, tooltipIndex := findParsedColumnByTag(cols, "TOOLTIP")
			sectionTooltip := getParsedStringValue(cols, queryRows, tooltipIndex)
			if sectionTooltip == "" && exec.nextTooltip != "" {
				sectionTooltip = exec.nextTooltip
				exec.nextTooltip = ""
			}
			if sectionTooltip == "" {
				lastSection.Tooltip = nil
			} else {
				lastSection.Tooltip = &sectionTooltip
			}
			_, classIndex := findParsedColumnByTag(cols, "CLASS")
			sectionClass := formatClasses(getParsedStringValue(cols, queryRows, classIndex))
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
		onReload: func(cols []parsedColumn, queryRows Rows) error {
			if result.ReloadAt != 0 {
				return fmt.Errorf("Multiple RELOAD queries in dashboard %s", dashboardQuery.ID)
			}
			reloadAt, _, err := getScheduleTimeWithErr(cols, queryRows)
			if err != nil {
				return err
			}
			result.ReloadAt = reloadAt
			return nil
		},
		onHeaderImage: func(cols []parsedColumn, queryRows Rows) {
			headerImage = getParsedStringValue(cols, queryRows, 0)
		},
		onFooterLink: func(cols []parsedColumn, queryRows Rows) {
			footerLink = getParsedStringValue(cols, queryRows, 0)
			if pc, _ := findParsedColumnByTag(cols, "FOOTER_LINK"); pc != nil {
				if pc.FromColName {
					footerLinkText = pc.DisplayName
				} else {
					footerLinkText = getNameIfSet(pc.DisplayName)
				}
			}
		},
		onCSS: func(cols []parsedColumn, queryRows Rows) {
			cssIndices := findAllParsedColumnsByTag(cols, "CSS")
			for _, row := range queryRows {
				for _, colIdx := range cssIndices {
					if colIdx < len(row) {
						if str := cellToString(row[colIdx], cols[colIdx].Raw.DatabaseTypeName()); str != "" {
							if sanitized := sanitizeCSS(str); sanitized != "" {
								customCSS = append(customCSS, sanitized)
							}
						}
					}
				}
			}
		},
		onRenderQuery: func(queryIndex int, sqlString string, cols []parsedColumn, queryRows Rows, rInfo renderInfo) (bool, error) {
			var staticDownloadID string
			if rInfo.Download == "pdf" && rInfo.DownloadIdIndex != nil {
				for _, idIdx := range findAllParsedColumnsByTag(cols, "ID") {
					extracted, err := extractStaticDownloadPDFID(sqlString, idIdx, len(cols))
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

			for colIndex, pc := range cols {
				c := pc.Raw
				nullable, ok := c.Nullable()
				tag := mapTag(colIndex, rInfo)
				colType, err := mapParsedDBType(pc, colIndex, query.Rows, app.allowTypeTagSyntax())
				if err != nil {
					return false, err
				}
				col := Column{
					Name:     pc.DisplayName,
					Type:     colType,
					Nullable: ok && nullable,
					Tag:      tag,
				}
				query.Columns = append(query.Columns, col)
				if tag == "download" && len(query.Rows) > 0 {
					v := query.Rows[0][colIndex]
					filename := ""
					if v != nil {
						filename = cellToString(v, c.DatabaseTypeName())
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
							runtimeID, strOk := unwrapCell(v).(string)
							if !strOk || runtimeID != staticDownloadID {
								return false, fmt.Errorf("Error in query %d: %w", queryIndex+1, ErrDynamicDownloadPDFID)
							}
							id = staticDownloadID
						}
						query.Rows[0][colIndex] = fmt.Sprintf("api/dashboards/%s/download/%s.%s%s", url.PathEscape(id), url.QueryEscape(filename), rInfo.Download, queryString)
					} else {
						query.Rows[0][colIndex] = fmt.Sprintf("api/dashboards/%s/download/%s.%s%s", url.PathEscape(dashboardQuery.ID), url.QueryEscape(filename), rInfo.Download, queryString)
					}
				}
			}

			defaultVal, err := collectVars(exec.singleVars, exec.multiVars, exec.variables, exec.sqlDefaultVars, rInfo.Type, exec.queryParams, query.Columns, cols, query.Rows)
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
			err = collectDownloadLinkParams(downloadLinkParams, exec.sqlDefaultVars, rInfo.Type, exec.queryParams, query.Columns, cols, query.Rows)
			if err != nil {
				return false, err
			}

			for _, row := range query.Rows {
				for i, cell := range row {
					colType := query.Columns[i].Type
					pc := cols[i]
					dbTypeName := pc.Raw.DatabaseTypeName()
					if u, ok := cell.(duckdb.Union); ok {
						if f, ok := u.Value.(float64); ok {
							u.Value = normalizeUnionFloat64(f)
						}
						cell = u.Value
						row[i] = u.Value
					}
					if pc.FromColName && pc.Canonical == "BOXPLOT" {
						if nb, ok := cell.(normalizedBoxplot); ok {
							row[i] = map[string]any(nb)
							continue
						}
						norm, err := normalizeBoxplotCell(cell)
						if err != nil {
							return false, err
						}
						row[i] = norm
						continue
					}
					if pc.FromColName && (isStringCanonicalTag(pc.Canonical) || ((pc.Canonical == "XAXIS" || pc.Canonical == "YAXIS") && colType == "string")) {
						if cell != nil {
							row[i] = cellToString(cell, dbTypeName)
						}
						continue
					}
					if pc.FromColName && (pc.Canonical == "DATEPICKER" || pc.Canonical == "DATEPICKER_FROM" || pc.Canonical == "DATEPICKER_TO") {
						if s, ok := cell.(string); ok {
							if t, ok := parseDateTimeString(s); ok {
								row[i] = t.UnixMilli()
							}
							continue
						}
					}
					if pc.Canonical == "RANGE" || pc.Canonical == "LABELS" || pc.Canonical == "COLORS" {
						row[i] = duckMapToMap(cell)
						continue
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
					if dbTypeName == "UUID" {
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
							for j, v := range arr {
								s[j] = fmt.Sprintf("%v", v)
							}
							row[i] = strings.Join(s, ", ")
							continue
						}
					}
					if colType == "number" || colType == "percent" {
						if d, ok := cell.(duckdb.Decimal); ok {
							row[i] = d.Float64()
						} else if bi, ok := cell.(*big.Int); ok && bi != nil {
							if bi.IsInt64() {
								row[i] = bi.Int64()
							} else {
								f, _ := bi.Float64()
								row[i] = f
							}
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
	result.UsesLegacySyntax = exec.usesLegacySyntax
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
		onRenderQuery: func(_ int, sqlString string, cols []parsedColumn, queryRows Rows, rInfo renderInfo) (bool, error) {
			if rInfo.Download == "pdf" {
				var staticDownloadID string
				if rInfo.DownloadIdIndex != nil {
					for _, idIdx := range findAllParsedColumnsByTag(cols, "ID") {
						extracted, err := extractStaticDownloadPDFID(sqlString, idIdx, len(cols))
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
						runtimeID, strOk := unwrapCell(v).(string)
						if !strOk || runtimeID != staticDownloadID {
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
			_, err := exec.collectVarsForQuery(cols, queryRows, rInfo)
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

// mapParsedDBType maps a parsedColumn (supporting both #tag syntax and legacy
// DuckDB UNION custom types) to Shaper's frontend column type string.
func mapParsedDBType(pc parsedColumn, index int, rows Rows, allowTypeTags bool) (string, error) {
	if pc.FromColName {
		dbType := pc.Raw.DatabaseTypeName()
		switch pc.Canonical {
		case "PERCENT", "LINECHART_PERCENT", "SCATTERPLOT_PERCENT",
			"BARCHART_PERCENT", "BARCHART_STACKED_PERCENT",
			"GAUGE_PERCENT", "PIECHART_PERCENT", "DONUTCHART_PERCENT":
			return "percent", nil
		case "TREND":
			return "number", nil
		case "PIECHART", "DONUTCHART":
			return "number", nil
		case "LINECHART", "SCATTERPLOT", "BARCHART", "BARCHART_STACKED",
			"GAUGE", "COMPARE", "BAND_LOWER", "BAND_UPPER":
			if isIntervalSQLType(dbType) {
				return "duration", nil
			}
			return "number", nil
		case "XAXIS", "YAXIS", "XLINE", "YLINE":
			if isSQLNullType(dbType) {
				return "string", nil
			}
			if isDateSQLType(dbType) {
				if len(rows) >= 2 {
					return getTimestampType(rows, index)
				}
				return "date", nil
			}
			if isTimeSQLType(dbType) {
				return "time", nil
			}
			if isIntervalSQLType(dbType) {
				return "duration", nil
			}
			if isTimestampSQLType(dbType) {
				return getTimestampType(rows, index)
			}
			if isNumericSQLType(dbType) {
				return "number", nil
			}
			return "string", nil
		case "DATEPICKER", "DATEPICKER_FROM", "DATEPICKER_TO":
			return "date", nil
		case "RELOAD", "SCHEDULE":
			if isIntervalSQLType(dbType) {
				return "duration", nil
			}
			return "timestamp", nil
		case "RANGE", "LABELS", "COLORS":
			return "array", nil
		case "BOXPLOT":
			return "struct", nil
		default:
			if isStringCanonicalTag(pc.Canonical) {
				return "string", nil
			}
		}
	}
	if pc.FromTypeTag {
		if pc.Canonical == "BOXPLOT" {
			return "struct", nil
		}
		return mapDBType(pc.Raw.DatabaseTypeName(), index, rows, allowTypeTags)
	}
	return mapDBType(pc.Raw.DatabaseTypeName(), index, rows, allowTypeTags)
}

// TODO: BIT type is not supported yet by Go duckdb lib
// TODO: Support ARRAY, LIST, more MAP types and generic UNION types
func mapDBType(dbType string, index int, rows Rows, allowTypeTags bool) (string, error) {
	t := dbType
	if allowTypeTags {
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

// TODO: Currently header sections are not hidden. The first header section should be hidden though.
func canStartSection(sqlString string, allowTypeTags bool) bool {
	if isTopLevelSectionTagQuery(sqlString) ||
		isTopLevelTabTagQuery(sqlString) ||
		isTopLevelTabEndTagQuery(sqlString) ||
		hasQuotedTag(sqlString,
			"DROPDOWN", "DROPDOWN_MULTI",
			"DATEPICKER", "DATEPICKER_FROM", "DATEPICKER_TO",
			"DOWNLOAD_CSV", "DOWNLOAD_XLSX", "DOWNLOAD_JSON", "DOWNLOAD_PDF",
			"INPUT",
		) {
		return true
	}
	if !allowTypeTags {
		return false
	}
	return canStartSectionRegex.MatchString(stripSQLQuotes(sqlString, false))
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

func isLabel(columns []parsedColumn, rows Rows) bool {
	if len(rows) != 1 {
		return false
	}
	hasLabel := false
	hasSubtitle := false
	hasTooltip := false
	hasClass := false
	hasLink := false
	for _, c := range columns {
		if isParsedTag(c, "LABEL") {
			if hasLabel {
				return false
			}
			hasLabel = true
		} else if isParsedTag(c, "SUBTITLE") {
			if hasSubtitle {
				return false
			}
			hasSubtitle = true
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
		} else if isParsedTag(c, "LINK") || isParsedTag(c, "LINK_NEWTAB") {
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

func isSectionTitle(columns []parsedColumn, rows Rows) bool {
	if len(rows) != 0 && len(rows) != 1 {
		return false
	}
	hasSection := false
	hasSubtitle := false
	hasTooltip := false
	hasClass := false
	for _, c := range columns {
		if isParsedTag(c, "SECTION") {
			if hasSection {
				return false
			}
			hasSection = true
		} else if isParsedTag(c, "SUBTITLE") {
			if hasSubtitle {
				return false
			}
			hasSubtitle = true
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
	return hasSection
}

func isPlaceholder(columns []parsedColumn, rows Rows) bool {
	col, _ := findParsedColumnByTag(columns, "PLACEHOLDER")
	if col == nil {
		return false
	}
	return len(columns) == 1 && len(rows) == 1 && len(rows[0]) == 1
}

func getMarkLines(columns []parsedColumn, rows Rows) ([]MarkLine, bool) {
	axis := ""
	valueIndex := -1
	if col, i := findParsedColumnByTag(columns, "XLINE"); col != nil {
		axis = "x"
		valueIndex = i
	} else if col, i := findParsedColumnByTag(columns, "YLINE"); col != nil {
		axis = "y"
		valueIndex = i
	}
	_, labelIndex := findParsedColumnByTag(columns, "LABEL")
	lines := []MarkLine{}
	if axis == "" || valueIndex == -1 {
		return lines, false
	}
	valueDBType := columns[valueIndex].Raw.DatabaseTypeName()
	for _, row := range rows {
		if len(row) <= valueIndex {
			continue
		}
		v := row[valueIndex]
		if v == nil {
			continue
		}
		var unionTag string
		if u, ok := v.(duckdb.Union); ok {
			if u.Value == nil {
				continue
			}
			unionTag = u.Tag
			v = u.Value
		}
		line := MarkLine{IsYaxis: axis == "y"}
		// Format values according to same logic as chart values
		switch val := v.(type) {
		case string:
			line.Value = val
		case time.Time:
			if strings.HasSuffix(unionTag, "_time") || isTimeSQLType(valueDBType) {
				line.Value = formatTime(val)
			} else {
				line.Value = val.UnixMilli()
			}
		case duckdb.Interval:
			line.Value = formatInterval(val)
		default:
			if f, ok := cellToFloat64(val); ok {
				if math.IsNaN(f) || math.IsInf(f, 0) {
					continue
				}
				line.Value = normalizeUnionFloat64(f)
			} else {
				line.Value = cellToString(val, valueDBType)
			}
		}
		// Set label if specified
		if labelIndex != -1 && labelIndex < len(row) && row[labelIndex] != nil {
			line.Label = cellToString(row[labelIndex], columns[labelIndex].Raw.DatabaseTypeName())
		}
		lines = append(lines, line)
	}
	return lines, true
}

func getDownloadType(columns []parsedColumn) string {
	csvColumn, _ := findParsedColumnByTag(columns, "DOWNLOAD_CSV")
	if csvColumn != nil {
		return "csv"
	}
	xlsxColumn, _ := findParsedColumnByTag(columns, "DOWNLOAD_XLSX")
	if xlsxColumn != nil {
		return "xlsx"
	}
	jsonColumn, _ := findParsedColumnByTag(columns, "DOWNLOAD_JSON")
	if jsonColumn != nil {
		return "json"
	}
	pdfColumn, _ := findParsedColumnByTag(columns, "DOWNLOAD_PDF")
	if pdfColumn != nil {
		return "pdf"
	}
	return ""
}

func getRenderInfo(columns []parsedColumn, rows Rows, label string, subtitle string, tooltip string, markLines []MarkLine) renderInfo {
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
	xaxis, xaxisIndex := findParsedColumnByTag(columns, "XAXIS")

	linechart, linechartIndex := findParsedColumnByTag(columns, "LINECHART")
	if linechart == nil {
		linechart, linechartIndex = findParsedColumnByTag(columns, "LINECHART_PERCENT")
	}
	if linechart != nil && xaxis != nil {
		lineCat, lineCatIndex := findParsedColumnByTag(columns, "LINECHART_CATEGORY")
		if lineCat == nil {
			lineCat, lineCatIndex = findParsedColumnByTag(columns, "CATEGORY")
		}
		lineColor, lineColorIndex := findParsedColumnByTag(columns, "LINECHART_COLOR")
		if lineColor == nil {
			lineColor, lineColorIndex = findParsedColumnByTag(columns, "COLOR")
		}
		bandLower, bandLowerIndex := findParsedColumnByTag(columns, "BAND_LOWER")
		bandUpper, bandUpperIndex := findParsedColumnByTag(columns, "BAND_UPPER")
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

	scatterplot, scatterplotIndex := findParsedColumnByTag(columns, "SCATTERPLOT")
	if scatterplot == nil {
		scatterplot, scatterplotIndex = findParsedColumnByTag(columns, "SCATTERPLOT_PERCENT")
	}
	if scatterplot != nil && xaxis != nil {
		scatterCat, scatterCatIndex := findParsedColumnByTag(columns, "SCATTERPLOT_CATEGORY")
		if scatterCat == nil {
			scatterCat, scatterCatIndex = findParsedColumnByTag(columns, "CATEGORY")
		}
		scatterColor, scatterColorIndex := findParsedColumnByTag(columns, "SCATTERPLOT_COLOR")
		if scatterColor == nil {
			scatterColor, scatterColorIndex = findParsedColumnByTag(columns, "COLOR")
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

	barchart, barchartIndex := findParsedColumnByTag(columns, "BARCHART")
	if barchart == nil {
		barchart, barchartIndex = findParsedColumnByTag(columns, "BARCHART_PERCENT")
	}
	barCat, barCatIndex := findParsedColumnByTag(columns, "BARCHART_CATEGORY")
	if barCat == nil {
		barCat, barCatIndex = findParsedColumnByTag(columns, "CATEGORY")
	}
	barColor, barColorIndex := findParsedColumnByTag(columns, "BARCHART_COLOR")
	if barColor == nil {
		barColor, barColorIndex = findParsedColumnByTag(columns, "COLOR")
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
	barchartStacked, barchartStackedIndex := findParsedColumnByTag(columns, "BARCHART_STACKED")
	if barchartStacked == nil {
		barchartStacked, barchartStackedIndex = findParsedColumnByTag(columns, "BARCHART_STACKED_PERCENT")
	}
	if barchartStacked == nil {
		// Alias for BARCHART_STACKED_PERCENT
		barchartStacked, barchartStackedIndex = findParsedColumnByTag(columns, "BARCHART_PERCENT_STACKED")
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

	yaxis, yaxisIndex := findParsedColumnByTag(columns, "YAXIS")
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

	dropdown, dropdownIndex := findParsedColumnByTag(columns, "DROPDOWN")
	if dropdown != nil {
		label, labelIndex := findParsedColumnByTag(columns, "LABEL")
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

	dropdownMulti, dropdownMultiIndex := findParsedColumnByTag(columns, "DROPDOWN_MULTI")
	if dropdownMulti != nil {
		label, labelIndex := findParsedColumnByTag(columns, "LABEL")
		hint, hintIndex := findParsedColumnByTag(columns, "HINT")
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

	datepicker, datepickerIndex := findParsedColumnByTag(columns, "DATEPICKER")
	if datepicker != nil {
		return renderInfo{
			Label:      labelValue,
			Subtitle:   subtitleValue,
			Tooltip:    tooltipValue,
			Type:       "datepicker",
			ValueIndex: &datepickerIndex,
		}
	}

	daterangeFrom, daterangeFromIndex := findParsedColumnByTag(columns, "DATEPICKER_FROM")
	daterangeTo, daterangeToIndex := findParsedColumnByTag(columns, "DATEPICKER_TO")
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
			if idCol, idColIndex := findParsedColumnByTag(columns, "ID"); idCol != nil {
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

	gauge, gaugeIndex := findParsedColumnByTag(columns, "GAUGE")
	isGaugePercent := false
	if gauge == nil {
		gauge, gaugeIndex = findParsedColumnByTag(columns, "GAUGE_PERCENT")
		isGaugePercent = true
	}
	if gauge != nil && len(rows) == 1 {
		rangeCol, rangeIndex := findParsedColumnByTag(columns, "RANGE")
		labelsCol, labelsIndex := findParsedColumnByTag(columns, "LABELS")
		colorsCol, colorsIndex := findParsedColumnByTag(columns, "COLORS")
		row := rows[0]
		rangeArr := []any{}
		if rangeCol != nil {
			if arr, ok := unwrapCell(row[rangeIndex]).([]any); ok {
				rangeArr = arr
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
				rawSingle := unwrapCell(rangeArr[0])
				if iv, ok := rawSingle.(duckdb.Interval); ok {
					singleValue = float64(formatInterval(iv))
					hasSingleValue = true
				} else if f, ok := cellToFloat64(rawSingle); ok {
					singleValue = normalizeUnionFloat64(f)
					hasSingleValue = true
				}
			}
			rawGauge := unwrapCell(row[gaugeIndex])
			if _, ok := rawGauge.(duckdb.Interval); ok {
				isInterval = true
			} else if f, ok := cellToFloat64(rawGauge); ok {
				gaugeValue = normalizeUnionFloat64(f)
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
		labelsElemType := ""
		if labelsCol != nil {
			labelsElemType, _ = unwrapArrayElemSQLType(labelsCol.Raw.DatabaseTypeName())
			if arr, ok := unwrapCell(row[labelsIndex]).([]any); ok {
				labelsArr = arr
			}
		}
		// TODO: warn if labels length doesn't match range length
		labelsLen := len(labelsArr)
		colorsArr := []any{}
		colorsElemType := ""
		if colorsCol != nil {
			colorsElemType, _ = unwrapArrayElemSQLType(colorsCol.Raw.DatabaseTypeName())
			if arr, ok := unwrapCell(row[colorsIndex]).([]any); ok {
				colorsArr = arr
			}
		}
		// TODO: warn if colors length doesn't match range length
		colorsLen := len(colorsArr)
		categories := []GaugeCategory{}
		toGaugeBound := func(v any) float64 {
			v = unwrapCell(v)
			if f, ok := cellToFloat64(v); ok {
				if math.IsNaN(f) || math.IsInf(f, 0) {
					return 0
				}
				return normalizeUnionFloat64(f)
			}
			return float64(formatInterval(v))
		}
		from := toGaugeBound(rangeArr[0])
		for i := 1; i < len(rangeArr); i++ {
			to := toGaugeBound(rangeArr[i])
			g := GaugeCategory{
				From: from,
				To:   to,
			}
			if labelsLen >= i && labelsArr[i-1] != nil {
				g.Label = cellToString(labelsArr[i-1], labelsElemType)
			}
			if colorsLen >= i && colorsArr[i-1] != nil {
				g.Color = cellToString(colorsArr[i-1], colorsElemType)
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
	piechart, piechartIndex := findParsedColumnByTag(columns, "PIECHART")
	if piechart == nil {
		piechart, piechartIndex = findParsedColumnByTag(columns, "PIECHART_PERCENT")
	}
	isDonut := false
	if piechart == nil {
		piechart, piechartIndex = findParsedColumnByTag(columns, "DONUTCHART")
		isDonut = true
	}
	if piechart == nil {
		piechart, piechartIndex = findParsedColumnByTag(columns, "DONUTCHART_PERCENT")
		isDonut = true
	}
	if piechart != nil {
		pieCat, pieCatIndex := findParsedColumnByTag(columns, "PIECHART_CATEGORY")
		if pieCat == nil {
			pieCat, pieCatIndex = findParsedColumnByTag(columns, "DONUTCHART_CATEGORY")
		}
		if pieCat == nil {
			pieCat, pieCatIndex = findParsedColumnByTag(columns, "CATEGORY")
		}
		pieColor, pieColorIndex := findParsedColumnByTag(columns, "PIECHART_COLOR")
		if pieColor == nil {
			pieColor, pieColorIndex = findParsedColumnByTag(columns, "DONUTCHART_COLOR")
		}
		if pieColor == nil {
			pieColor, pieColorIndex = findParsedColumnByTag(columns, "COLOR")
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

	_, boxplotIndex := findParsedColumnByTag(columns, "BOXPLOT")
	boxplotColor, boxplotColorIndex := findParsedColumnByTag(columns, "COLOR")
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

	inputTag, inputTagIndex := findParsedColumnByTag(columns, "INPUT")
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
		if _, i := findParsedColumnByTag(columns, "TEXT_SMALL"); i != -1 {
			valueSize = "small"
			valueIndex = &i
		} else if _, i := findParsedColumnByTag(columns, "TEXT_MEDIUM"); i != -1 {
			valueSize = "medium"
			valueIndex = &i
		} else if _, i := findParsedColumnByTag(columns, "TEXT_LARGE"); i != -1 {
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
		compareTag, compareTagIndex := findParsedColumnByTag(columns, "COMPARE")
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

	trendTagIndices := findAllParsedColumnsByTag(columns, "TREND")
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

func extractSQLDefaultString(val any, dbType string) string {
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
		return cellToString(arr[0], dbType)
	}
	if arr, ok := val.([]string); ok {
		if len(arr) == 0 {
			return ""
		}
		return arr[0]
	}
	return cellToString(val, dbType)
}

func extractSQLDefaultSlice(val any, dbType string) []string {
	if val == nil {
		return []string{}
	}
	if arr, ok := val.([]any); ok {
		res := make([]string, 0, len(arr))
		for _, item := range arr {
			if item == nil {
				res = append(res, "")
			} else {
				res = append(res, cellToString(item, dbType))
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
	return []string{cellToString(val, dbType)}
}

func extractDropdownRowString(raw any, pc parsedColumn, rowIdx int, columnIndex int, label string) (string, error) {
	if pc.FromColName {
		return cellToString(raw, pc.Raw.DatabaseTypeName()), nil
	}
	union, ok := raw.(duckdb.Union)
	if !ok {
		return "", fmt.Errorf("invalid union value for %s, got: %v (type %T, row %v, column %v)", label, raw, raw, rowIdx, columnIndex)
	}
	if union.Value == nil {
		return "", nil
	}
	val, ok := union.Value.(string)
	if !ok {
		return "", fmt.Errorf("invalid string value for %s, got: %v (type %T, row %v, column %v)", label, raw, raw, rowIdx, columnIndex)
	}
	return val, nil
}

func isDropdownValueInData(data Rows, pc parsedColumn, columnIndex int, target string) (bool, error) {
	for i, row := range data {
		val, err := extractDropdownRowString(row[columnIndex], pc, i, columnIndex, "dropdown value")
		if err != nil {
			return false, err
		}
		if val == target {
			return true, nil
		}
	}
	return false, nil
}

func filterDropdownMultiValues(data Rows, pc parsedColumn, columnIndex int, candidates []string) ([]string, error) {
	if len(candidates) == 0 {
		return []string{}, nil
	}
	paramsToCheck := map[string]bool{}
	for _, param := range candidates {
		paramsToCheck[param] = true
	}
	for i, row := range data {
		val, err := extractDropdownRowString(row[columnIndex], pc, i, columnIndex, "dropdown-multi value")
		if err != nil {
			return nil, err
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
func collectVars(singleVars map[string]string, multiVars map[string][]string, protectedVariables map[string]any, sqlDefaultVars map[string]any, renderType string, queryParams url.Values, columns []Column, parsedCols []parsedColumn, data Rows) (any, error) {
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
			return nil, fmt.Errorf("missing value column for dropdown (use AS \"#dropdown:var_name\")")
		}
		if !util.IsValidVariableName(columnName) {
			return nil, fmt.Errorf("invalid variable name %q for dropdown", columnName)
		}
		varName := strings.ToLower(columnName)
		if protectedLower[varName] {
			return nil, nil
		}
		pc := parsedCols[columnIndex]

		var sqlDefaultStr *string
		if rawDefault, hasSQLDefault := sqlDefaultVars[varName]; hasSQLDefault {
			candidate := extractSQLDefaultString(rawDefault, pc.Raw.DatabaseTypeName())
			isValid, err := isDropdownValueInData(data, pc, columnIndex, candidate)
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
			isValidVar, err := isDropdownValueInData(data, pc, columnIndex, param)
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
				var err error
				param, err = extractDropdownRowString(data[0][columnIndex], pc, 0, columnIndex, "default dropdown value")
				if err != nil {
					return nil, err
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
			return nil, fmt.Errorf("missing value column for dropdownMulti (use AS \"#dropdown.multi:var_name\")")
		}
		if !util.IsValidVariableName(columnName) {
			return nil, fmt.Errorf("invalid variable name %q for dropdownMulti", columnName)
		}
		varName := strings.ToLower(columnName)
		if protectedLower[varName] {
			return nil, nil
		}
		pc := parsedCols[columnIndex]

		var sqlDefaultParams []string
		rawDefault, hasSQLDefault := sqlDefaultVars[varName]
		if hasSQLDefault {
			candidates := extractSQLDefaultSlice(rawDefault, pc.Raw.DatabaseTypeName())
			if len(candidates) > util.MaxMultiVariableCount {
				return nil, fmt.Errorf("dropdownMulti variable %q item count (%d) exceeds maximum allowed count of %d", columnName, len(candidates), util.MaxMultiVariableCount)
			}
			for _, item := range candidates {
				if len(item) > util.MaxMultiVariableItemLength {
					return nil, fmt.Errorf("dropdownMulti variable %q item exceeds maximum allowed length of %d characters", columnName, util.MaxMultiVariableItemLength)
				}
			}
			var err error
			sqlDefaultParams, err = filterDropdownMultiValues(data, pc, columnIndex, candidates)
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
			params, err = filterDropdownMultiValues(data, pc, columnIndex, params)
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
					val, err := extractDropdownRowString(row[columnIndex], pc, i, columnIndex, "default dropdown-multi value")
					if err != nil {
						return nil, err
					}
					params = append(params, val)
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
			return nil, fmt.Errorf("missing datepicker column (use AS \"#datepicker:var_name\")")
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
				if date, ok := cellToTime(data[0][defaultValueIndex]); ok {
					param = date.UTC().Format(time.DateOnly)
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
			return nil, fmt.Errorf("missing DATEPICKER_FROM column (use AS \"#datepicker.from:var_name\")")
		}
		if !util.IsValidVariableName(fromColumnName) {
			return nil, fmt.Errorf("invalid variable name %q for daterangePicker (from)", fromColumnName)
		}
		if toColumnName == "" {
			return nil, fmt.Errorf("missing DATEPICKER_TO column (use AS \"#datepicker.to:var_name\")")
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
				if date, ok := cellToTime(data[0][fromDefaultValueIndex]); ok {
					fromParam = date.UTC().Format(time.DateOnly)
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
				if date, ok := cellToTime(data[0][toDefaultValueIndex]); ok {
					toParam = date.UTC().Format(time.DateOnly)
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
			return nil, fmt.Errorf("missing hint column for input (use AS \"#input:var_name\")")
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
			sqlDefaultStr := extractSQLDefaultString(rawDefault, "")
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
func collectDownloadLinkParams(downloadLinkParams url.Values, sqlDefaultVars map[string]any, renderType string, queryParams url.Values, columns []Column, parsedCols []parsedColumn, data Rows) error {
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
			return fmt.Errorf("missing value column for dropdown (use AS \"#dropdown:var_name\")")
		}
		if !util.IsValidVariableName(columnName) {
			return fmt.Errorf("invalid variable name %q for dropdown", columnName)
		}
		varName := strings.ToLower(columnName)
		pc := parsedCols[columnIndex]
		var sqlDefaultStr *string
		if rawDefault, hasSQLDefault := sqlDefaultVars[varName]; hasSQLDefault {
			candidate := extractSQLDefaultString(rawDefault, pc.Raw.DatabaseTypeName())
			isValid, err := isDropdownValueInData(data, pc, columnIndex, candidate)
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
			isValidVar, err := isDropdownValueInData(data, pc, columnIndex, param)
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
				var err error
				param, err = extractDropdownRowString(data[0][columnIndex], pc, 0, columnIndex, "default dropdown value")
				if err != nil {
					return err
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
			return fmt.Errorf("missing value column for dropdownMulti (use AS \"#dropdown.multi:var_name\")")
		}
		if !util.IsValidVariableName(columnName) {
			return fmt.Errorf("invalid variable name %q for dropdownMulti", columnName)
		}
		varName := strings.ToLower(columnName)
		pc := parsedCols[columnIndex]
		var sqlDefaultParams []string
		rawDefault, hasSQLDefault := sqlDefaultVars[varName]
		if hasSQLDefault {
			candidates := extractSQLDefaultSlice(rawDefault, pc.Raw.DatabaseTypeName())
			if len(candidates) > util.MaxMultiVariableCount {
				return fmt.Errorf("dropdownMulti variable %q item count (%d) exceeds maximum allowed count of %d", columnName, len(candidates), util.MaxMultiVariableCount)
			}
			for _, item := range candidates {
				if len(item) > util.MaxMultiVariableItemLength {
					return fmt.Errorf("dropdownMulti variable %q item exceeds maximum allowed length of %d characters", columnName, util.MaxMultiVariableItemLength)
				}
			}
			var err error
			sqlDefaultParams, err = filterDropdownMultiValues(data, pc, columnIndex, candidates)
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
			params, err = filterDropdownMultiValues(data, pc, columnIndex, params)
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
					val, err := extractDropdownRowString(row[columnIndex], pc, i, columnIndex, "default dropdown-multi value")
					if err != nil {
						return err
					}
					params = append(params, val)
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
			return fmt.Errorf("missing datepicker column (use AS \"#datepicker:var_name\")")
		}
		if !util.IsValidVariableName(columnName) {
			return fmt.Errorf("invalid variable name %q for datepicker", columnName)
		}
		param := queryParams.Get(columnName)
		if param == "" {
			// Set default value
			if defaultValueIndex != -1 {
				if date, ok := cellToTime(data[0][defaultValueIndex]); ok {
					param = date.UTC().Format(time.DateOnly)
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
			return fmt.Errorf("missing DATEPICKER_FROM column (use AS \"#datepicker.from:var_name\")")
		}
		if !util.IsValidVariableName(fromColumnName) {
			return fmt.Errorf("invalid variable name %q for daterangePicker (from)", fromColumnName)
		}
		if toColumnName == "" {
			return fmt.Errorf("missing DATEPICKER_TO column (use AS \"#datepicker.to:var_name\")")
		}
		if !util.IsValidVariableName(toColumnName) {
			return fmt.Errorf("invalid variable name %q for daterangePicker (to)", toColumnName)
		}
		fromParam := queryParams.Get(fromColumnName)
		if fromParam == "" {
			// Set default value
			if fromDefaultValueIndex != -1 {
				if date, ok := cellToTime(data[0][fromDefaultValueIndex]); ok {
					fromParam = date.UTC().Format(time.DateOnly)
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
				if date, ok := cellToTime(data[0][toDefaultValueIndex]); ok {
					toParam = date.UTC().Format(time.DateOnly)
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
			return fmt.Errorf("missing hint column for input (use AS \"#input:var_name\")")
		}
		if !util.IsValidVariableName(columnName) {
			return fmt.Errorf("invalid variable name %q for input", columnName)
		}
		varName := strings.ToLower(columnName)
		param := queryParams.Get(columnName)
		if !queryParams.Has(columnName) {
			if rawDefault, hasSQLDefault := sqlDefaultVars[varName]; hasSQLDefault {
				param = extractSQLDefaultString(rawDefault, "")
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
	interval, ok := v.(duckdb.Interval)
	if !ok {
		return 0
	}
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

// Must be a single column and a single row (or empty).
// Row value must be a timestamp, date, or interval.
func isReload(columns []parsedColumn, rows Rows) bool {
	if len(columns) != 1 {
		return false
	}
	col, _ := findParsedColumnByTag(columns, "RELOAD")
	if col == nil {
		return false
	}
	return len(rows) == 0 || (len(rows) == 1 && len(rows[0]) == 1)
}

func getScheduleTimeWithErr(columns []parsedColumn, rows Rows) (int64, bool, error) {
	if len(rows) == 0 {
		return 0, false, nil
	}
	row := rows[0]
	if len(row) == 0 || row[0] == nil {
		return 0, false, nil
	}
	raw := unwrapCell(row[0])
	if raw == nil {
		return 0, false, nil
	}
	if interval, ok := raw.(duckdb.Interval); ok {
		ms := formatInterval(interval)
		if ms <= 0 {
			return 0, false, nil
		}
		// Guard against time.Duration overflow (~292 years in nanoseconds)
		const maxDurationMs = math.MaxInt64 / int64(time.Millisecond)
		if ms > maxDurationMs {
			ms = maxDurationMs
		}
		return time.Now().Add(time.Millisecond * time.Duration(ms)).UnixMilli(), false, nil
	}
	if t, ok := raw.(time.Time); ok {
		return t.UnixMilli(), false, nil
	}
	if s, ok := raw.(string); ok {
		if strings.EqualFold(strings.TrimSpace(s), "init") {
			return 0, true, nil
		}
		if t, ok := parseDateTimeString(s); ok {
			return t.UnixMilli(), false, nil
		}
		if len(columns) > 0 && columns[0].FromColName {
			return 0, false, fmt.Errorf("incompatible value for column tag %s: expected timestamp, interval, or 'init'", formatColTagLabel(columns[0]))
		}
		return 0, false, nil
	}
	if len(columns) > 0 && columns[0].FromColName {
		return 0, false, fmt.Errorf("incompatible type for column tag %s: expected TIMESTAMP, DATE, or INTERVAL", formatColTagLabel(columns[0]))
	}
	return 0, false, nil
}

func isHeaderImage(columns []parsedColumn, rows Rows) bool {
	if len(columns) != 1 {
		return false
	}
	col, _ := findParsedColumnByTag(columns, "HEADER_IMAGE")
	if col == nil {
		return false
	}
	return len(rows) == 1 && len(rows[0]) == 1
}
func isFooterLink(columns []parsedColumn, rows Rows) bool {
	if len(columns) != 1 {
		return false
	}
	col, _ := findParsedColumnByTag(columns, "FOOTER_LINK")
	if col == nil {
		return false
	}
	return len(rows) == 1 && len(rows[0]) == 1
}

func isCSS(columns []parsedColumn) bool {
	if len(columns) == 0 {
		return false
	}
	cssCols := findAllParsedColumnsByTag(columns, "CSS")
	return len(cssCols) == len(columns)
}

func isCSSQuery(sqlString string, allowTypeTags bool) bool {
	if isTopLevelCSSTagQuery(sqlString) {
		return true
	}
	if !allowTypeTags {
		return false
	}
	return isCSSRegex.MatchString(stripSQLQuotes(sqlString, false))
}

func getParsedStringValue(columns []parsedColumn, rows Rows, colIndex int) string {
	if len(rows) == 0 || colIndex < 0 || colIndex >= len(columns) {
		return ""
	}
	row := rows[0]
	if colIndex >= len(row) || row[colIndex] == nil {
		return ""
	}
	return cellToString(row[colIndex], columns[colIndex].Raw.DatabaseTypeName())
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

	if dbName := app.internalDBName(); dbName != "" {
		searchPath := fmt.Sprintf("SET search_path = 'main,\"%s\".main,system';", util.EscapeSQLIdentifier(dbName))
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
		v = unwrapCell(v)
		if v == nil {
			return true
		}
		if iv, ok := v.(duckdb.Interval); ok {
			ms := float64(formatInterval(iv))
			uniqueValues[ms] = true
		} else if f, ok := cellToFloat64(v); ok {
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return true
			}
			uniqueValues[f] = true
		} else {
			return true // Unsupported type
		}
	}
	return len(uniqueValues) < 2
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
