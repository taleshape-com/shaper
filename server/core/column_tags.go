// SPDX-License-Identifier: MPL-2.0

package core

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"shaper/server/util"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/duckdb/duckdb-go/v2"
)

// parsedColumn holds normalized tag metadata for a single SQL result column,
// unifying the new column-name tag syntax (`AS "#tag.modifier:Name"`) and the
// deprecated custom DuckDB UNION type-tag syntax (`::TYPE` and `BOXPLOT()`).
type parsedColumn struct {
	Index       int
	Raw         *sql.ColumnType
	Canonical   string   // Normalized tag ID (e.g. "BARCHART_STACKED_PERCENT", "BOXPLOT", "LABEL", "")
	Tag         string   // Base tag name for column-name syntax (e.g. "barchart")
	Modifiers   []string // Sorted modifiers for column-name syntax
	DisplayName string   // Stripped name for #tag syntax; Raw.Name() otherwise
	FromTypeTag bool     // Matched via legacy DuckDB UNION type or BOXPLOT struct
	FromColName bool     // Matched via #tag column name syntax
}

// dbTypeByDefinition maps legacy DuckDB UNION type definitions to their canonical tag name.
var dbTypeByDefinition map[string]string

// columnTagCanonicalMap maps canonicalized "<tag>" or "<tag>.<sorted_mods>" keys
// to canonical internal tag names (matching legacy names for shared downstream logic).
var columnTagCanonicalMap = map[string]string{
	// Line chart
	"linechart":          "LINECHART",
	"linechart.percent":  "LINECHART_PERCENT",
	"linechart.category": "LINECHART_CATEGORY",
	"linechart.color":    "LINECHART_COLOR",

	// Scatterplot
	"scatterplot":          "SCATTERPLOT",
	"scatterplot.percent":  "SCATTERPLOT_PERCENT",
	"scatterplot.category": "SCATTERPLOT_CATEGORY",
	"scatterplot.color":    "SCATTERPLOT_COLOR",

	// Bar chart (modifiers sorted alphabetically: "percent", "stacked")
	"barchart":                 "BARCHART",
	"barchart.percent":         "BARCHART_PERCENT",
	"barchart.stacked":         "BARCHART_STACKED",
	"barchart.percent.stacked": "BARCHART_STACKED_PERCENT",
	"barchart.category":        "BARCHART_CATEGORY",
	"barchart.color":           "BARCHART_COLOR",

	// Pie & Donut chart
	"piechart":            "PIECHART",
	"piechart.percent":    "PIECHART_PERCENT",
	"piechart.category":   "PIECHART_CATEGORY",
	"piechart.color":      "PIECHART_COLOR",
	"donutchart":          "DONUTCHART",
	"donutchart.percent":  "DONUTCHART_PERCENT",
	"donutchart.category": "DONUTCHART_CATEGORY",
	"donutchart.color":    "DONUTCHART_COLOR",

	// Gauge & helpers
	"gauge":         "GAUGE",
	"gauge.percent": "GAUGE_PERCENT",
	"range":         "RANGE",
	"labels":        "LABELS",
	"colors":        "COLORS",

	// Boxplot (single pre-aggregated struct/JSON column)
	"boxplot": "BOXPLOT",

	// Axes, mark lines, bands, series
	"xaxis":      "XAXIS",
	"yaxis":      "YAXIS",
	"xline":      "XLINE",
	"yline":      "YLINE",
	"category":   "CATEGORY",
	"color":      "COLOR",
	"band.lower": "BAND_LOWER",
	"band.upper": "BAND_UPPER",

	// Interactive controls
	"dropdown":        "DROPDOWN",
	"dropdown.multi":  "DROPDOWN_MULTI",
	"datepicker":      "DATEPICKER",
	"datepicker.from": "DATEPICKER_FROM",
	"datepicker.to":   "DATEPICKER_TO",
	"input":           "INPUT",
	"hint":            "HINT",

	// Downloads
	"download.csv":  "DOWNLOAD_CSV",
	"download.xlsx": "DOWNLOAD_XLSX",
	"download.json": "DOWNLOAD_JSON",
	"download.pdf":  "DOWNLOAD_PDF",
	"id":            "ID",

	// Layout & metadata
	"section":     "SECTION",
	"tab":         "TAB",
	"tab.end":     "TAB_END",
	"label":       "LABEL",
	"subtitle":    "SUBTITLE",
	"tooltip":     "TOOLTIP",
	"class":       "CLASS",
	"link":        "LINK",
	"link.newtab": "LINK_NEWTAB",
	"placeholder": "PLACEHOLDER",
	"css":         "CSS",

	// Values & tables
	"compare":     "COMPARE",
	"trend":       "TREND",
	"percent":     "PERCENT",
	"text.small":  "TEXT_SMALL",
	"text.medium": "TEXT_MEDIUM",
	"text.large":  "TEXT_LARGE",

	// Page & task scheduling (SCHEDULE_ALL is deprecated and legacy-only)
	"reload":       "RELOAD",
	"header.image": "HEADER_IMAGE",
	"footer.link":  "FOOTER_LINK",
	"schedule":     "SCHEDULE",
}

// knownBaseTags contains every valid base tag name (the segment immediately after `#`).
var knownBaseTags map[string]bool

var (
	tagSegmentRegex     = regexp.MustCompile(`^[a-z][a-z0-9-]*(?:[a-z0-9])?$`)
	arrayTypeSizeRegex  = regexp.MustCompile(`^(.+)\[\d*\]$`)
	matchDecimalFull    = regexp.MustCompile(`^DECIMAL\(\d+,\s*\d+\)$`)
)

func init() {
	dbTypeByDefinition = make(map[string]string, len(dbTypes))
	for _, t := range dbTypes {
		// BARCHART_PERCENT_STACKED shares the same UNION definition as BARCHART_STACKED_PERCENT;
		// keep the canonical name (first occurrence).
		if _, exists := dbTypeByDefinition[t.Definition]; !exists {
			dbTypeByDefinition[t.Definition] = t.Name
		}
	}
	knownBaseTags = make(map[string]bool)
	for k := range columnTagCanonicalMap {
		base, _, _ := strings.Cut(k, ".")
		knownBaseTags[base] = true
	}
}

// isColumnTagCandidate reports whether a column name begins a lowercase Shaper tag.
// Only names starting with `#` followed by a lowercase ASCII letter [a-z] and
// containing no whitespace before the first `:` are parsed as tags. Uppercase names
// (`#ID`, `#Total`, `#BARCHART`), numbered names (`#1`), or spaced headers (`# Users`,
// `#users per day`) remain normal literal column names.
func isColumnTagCandidate(name string) bool {
	if len(name) < 2 || name[0] != '#' || name[1] < 'a' || name[1] > 'z' {
		return false
	}
	spec, _, _ := strings.Cut(name[1:], ":")
	if spec == "" || strings.ContainsAny(spec, " \t\r\n") {
		return false
	}
	return true
}

// parseColumnTagName parses a column name according to the `#tag.modifier:Name` grammar.
// When isTag is false, displayName is the original name and err is nil.
func parseColumnTagName(name string) (canonical string, baseTag string, modifiers []string, displayName string, isTag bool, err error) {
	if !isColumnTagCandidate(name) {
		return "", "", nil, name, false, nil
	}

	spec, afterColon, _ := strings.Cut(name[1:], ":")
	displayName = afterColon

	// Reserve `=` and parentheses for future parameterized modifiers.
	if strings.ContainsAny(spec, "=()") {
		return "", "", nil, "", true, fmt.Errorf("invalid column tag syntax: '=' and parentheses are reserved for future modifier parameters")
	}

	parts := strings.Split(spec, ".")
	baseTag = parts[0]
	if !tagSegmentRegex.MatchString(baseTag) {
		return "", "", nil, "", true, fmt.Errorf("invalid column tag name: tags must be lowercase alphanumeric")
	}
	if !knownBaseTags[baseTag] {
		return "", "", nil, "", true, fmt.Errorf("unknown column tag #%s", baseTag)
	}

	mods := parts[1:]
	seenMods := make(map[string]bool, len(mods))
	sortedMods := make([]string, 0, len(mods))
	for _, m := range mods {
		if m == "" {
			return "", "", nil, "", true, fmt.Errorf("invalid column tag #%s: empty modifier", baseTag)
		}
		if !tagSegmentRegex.MatchString(m) {
			return "", "", nil, "", true, fmt.Errorf("invalid column tag modifier on #%s: modifiers must be lowercase alphanumeric", baseTag)
		}
		if seenMods[m] {
			return "", "", nil, "", true, fmt.Errorf("duplicate modifier %q on column tag #%s", m, baseTag)
		}
		seenMods[m] = true
		sortedMods = append(sortedMods, m)
	}
	sort.Strings(sortedMods)

	lookupKey := baseTag
	if len(sortedMods) > 0 {
		lookupKey = baseTag + "." + strings.Join(sortedMods, ".")
	}
	canonical, ok := columnTagCanonicalMap[lookupKey]
	if !ok {
		if len(sortedMods) == 0 {
			return "", "", nil, "", true, fmt.Errorf("column tag #%s requires a modifier", baseTag)
		}
		return "", "", nil, "", true, fmt.Errorf("invalid modifier combination on column tag #%s", baseTag)
	}

	return canonical, baseTag, sortedMods, displayName, true, nil
}

// stripColumnTagDisplayName returns the display name for a column if it uses
// column-name tag syntax (falling back to the original name if not a valid tag).
// Used when formatting headers for CSV/JSON/XLSX downloads.
func stripColumnTagDisplayName(name string) string {
	_, _, _, displayName, isTag, err := parseColumnTagName(name)
	if isTag && err == nil {
		return displayName
	}
	return name
}

// parseColumns parses all SQL result columns into normalized parsedColumn metadata.
// When allowTypeTags is true, legacy DuckDB UNION types and the BOXPLOT struct type
// are also recognized. Using both a legacy type tag and a `#tag` column name on the
// same column returns an error.
func parseColumns(colTypes []*sql.ColumnType, allowTypeTags bool) ([]parsedColumn, error) {
	result := make([]parsedColumn, len(colTypes))
	for i, c := range colTypes {
		pc := parsedColumn{
			Index:       i,
			Raw:         c,
			DisplayName: c.Name(),
		}

		var typeCanonical string
		if allowTypeTags {
			dbType := c.DatabaseTypeName()
			if canon, ok := dbTypeByDefinition[dbType]; ok {
				typeCanonical = canon
				pc.FromTypeTag = true
			} else if dbType == boxplotType {
				typeCanonical = "BOXPLOT"
				pc.FromTypeTag = true
			}
		}

		colCanonical, baseTag, mods, displayName, isTag, err := parseColumnTagName(c.Name())
		if err != nil {
			return nil, err
		}
		if isTag {
			if pc.FromTypeTag {
				return nil, fmt.Errorf("column %d cannot combine type-tag syntax (%s) with column-name tag syntax (#%s)", i+1, typeCanonical, baseTag)
			}
			pc.Canonical = colCanonical
			pc.Tag = baseTag
			pc.Modifiers = mods
			pc.DisplayName = displayName
			pc.FromColName = true
		} else if pc.FromTypeTag {
			pc.Canonical = typeCanonical
		}

		result[i] = pc
	}
	return result, nil
}

// parseTaskColumns parses SQL result columns for task execution.
// Unlike dashboards, tasks only interpret `#schedule` (and legacy `::SCHEDULE` /
// `::SCHEDULE_ALL`); arbitrary `#foo` column names in user ETL queries are left untouched.
func parseTaskColumns(colTypes []*sql.ColumnType, allowTypeTags bool) ([]parsedColumn, error) {
	result := make([]parsedColumn, len(colTypes))
	for i, c := range colTypes {
		pc := parsedColumn{
			Index:       i,
			Raw:         c,
			DisplayName: c.Name(),
		}

		var typeCanonical string
		if allowTypeTags {
			if canon, ok := dbTypeByDefinition[c.DatabaseTypeName()]; ok && (canon == "SCHEDULE" || canon == "SCHEDULE_ALL") {
				typeCanonical = canon
				pc.FromTypeTag = true
			}
		}

		name := c.Name()
		if isColumnTagCandidate(name) {
			spec, _, _ := strings.Cut(name[1:], ":")
			base, _, _ := strings.Cut(spec, ".")
			if base == "schedule" || strings.HasPrefix(base, "schedule=") || strings.HasPrefix(base, "schedule(") {
				colCanonical, baseTag, mods, displayName, _, err := parseColumnTagName(name)
				if err != nil {
					return nil, err
				}
				if pc.FromTypeTag {
					return nil, fmt.Errorf("column %d cannot combine type-tag syntax (%s) with column-name tag syntax (#%s)", i+1, typeCanonical, baseTag)
				}
				pc.Canonical = colCanonical
				pc.Tag = baseTag
				pc.Modifiers = mods
				pc.DisplayName = displayName
				pc.FromColName = true
				result[i] = pc
				continue
			}
		}

		if pc.FromTypeTag {
			pc.Canonical = typeCanonical
		}
		result[i] = pc
	}
	return result, nil
}

func findParsedColumnByTag(columns []parsedColumn, canonical string) (*parsedColumn, int) {
	for i := range columns {
		if columns[i].Canonical == canonical {
			return &columns[i], i
		}
	}
	return nil, -1
}

func findAllParsedColumnsByTag(columns []parsedColumn, canonical string) []int {
	var indices []int
	for i := range columns {
		if columns[i].Canonical == canonical {
			indices = append(indices, i)
		}
	}
	return indices
}

func isParsedTag(pc parsedColumn, canonical string) bool {
	return pc.Canonical == canonical
}

// --- SQL type classification helpers ---

func isSQLNullType(dbType string) bool {
	upper := strings.ToUpper(strings.TrimSpace(dbType))
	return upper == "" || upper == "SQLNULL" || upper == "NULL"
}

func isNumericSQLType(dbType string) bool {
	upper := strings.ToUpper(strings.TrimSpace(dbType))
	switch upper {
	case "TINYINT", "SMALLINT", "INTEGER", "BIGINT", "HUGEINT",
		"UTINYINT", "USMALLINT", "UINTEGER", "UBIGINT", "UHUGEINT",
		"FLOAT", "DOUBLE":
		return true
	}
	return matchDecimalFull.MatchString(upper)
}

func isTimestampSQLType(dbType string) bool {
	upper := strings.ToUpper(strings.TrimSpace(dbType))
	switch upper {
	case "TIMESTAMP", "TIMESTAMP_NS", "TIMESTAMP_MS", "TIMESTAMP_S",
		"TIMESTAMPTZ", "TIMESTAMPTZ_NS", "TIMESTAMPTZ_MS", "TIMESTAMPTZ_S",
		"TIMESTAMP WITH TIME ZONE", "TIMESTAMP_TZ":
		return true
	}
	return false
}

func isDateSQLType(dbType string) bool {
	return strings.EqualFold(strings.TrimSpace(dbType), "DATE")
}

func isTimeSQLType(dbType string) bool {
	return strings.EqualFold(strings.TrimSpace(dbType), "TIME")
}

func isIntervalSQLType(dbType string) bool {
	return strings.EqualFold(strings.TrimSpace(dbType), "INTERVAL")
}

func isStringifiableScalarSQLType(dbType string) bool {
	if isSQLNullType(dbType) || isNumericSQLType(dbType) || isDateSQLType(dbType) || isTimestampSQLType(dbType) || isTimeSQLType(dbType) {
		return true
	}
	upper := strings.ToUpper(strings.TrimSpace(dbType))
	switch upper {
	case "VARCHAR", "ENUM", "UUID", "BOOLEAN", "BLOB":
		return true
	}
	return false
}

func unwrapArrayElemSQLType(dbType string) (string, bool) {
	trimmed := strings.TrimSpace(dbType)
	m := arrayTypeSizeRegex.FindStringSubmatch(trimmed)
	if len(m) != 2 {
		return "", false
	}
	return strings.TrimSpace(m[1]), true
}

func isStructSQLType(dbType string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(dbType)), "STRUCT(")
}

// validateParsedColumns checks that every column using `#tag` syntax has a SQL type
// (and, where applicable, values) compatible with its tag.
func validateParsedColumns(columns []parsedColumn, rows Rows) error {
	for _, pc := range columns {
		if !pc.FromColName {
			continue
		}
		if err := validateColumnTagType(pc, rows); err != nil {
			return err
		}
	}
	return nil
}

func formatColTagLabel(pc parsedColumn) string {
	if len(pc.Modifiers) == 0 {
		return "#" + pc.Tag
	}
	return "#" + pc.Tag + "." + strings.Join(pc.Modifiers, ".")
}

func validateColumnTagType(pc parsedColumn, rows Rows) error {
	dbType := pc.Raw.DatabaseTypeName()
	if isSQLNullType(dbType) {
		return nil
	}
	upper := strings.ToUpper(strings.TrimSpace(dbType))
	tagLabel := formatColTagLabel(pc)

	switch pc.Canonical {
	case "PERCENT", "TREND",
		"LINECHART_PERCENT", "SCATTERPLOT_PERCENT",
		"BARCHART_PERCENT", "BARCHART_STACKED_PERCENT",
		"GAUGE_PERCENT",
		"PIECHART", "PIECHART_PERCENT",
		"DONUTCHART", "DONUTCHART_PERCENT":
		if !isNumericSQLType(dbType) {
			return fmt.Errorf("incompatible type for column tag %s: expected a numeric type", tagLabel)
		}

	case "LINECHART", "SCATTERPLOT",
		"BARCHART", "BARCHART_STACKED",
		"GAUGE", "COMPARE",
		"BAND_LOWER", "BAND_UPPER":
		if !isNumericSQLType(dbType) && !isIntervalSQLType(dbType) {
			return fmt.Errorf("incompatible type for column tag %s: expected a numeric or interval type", tagLabel)
		}

	case "XAXIS", "YAXIS", "XLINE", "YLINE":
		if !isStringifiableScalarSQLType(dbType) && !isIntervalSQLType(dbType) {
			return fmt.Errorf("incompatible type for column tag %s: expected a string, date, timestamp, time, interval, or numeric type", tagLabel)
		}

	case "DATEPICKER", "DATEPICKER_FROM", "DATEPICKER_TO":
		if isDateSQLType(dbType) || isTimestampSQLType(dbType) {
			return nil
		}
		if upper == "VARCHAR" {
			for _, row := range rows {
				if pc.Index >= len(row) || row[pc.Index] == nil {
					continue
				}
				if _, ok := cellToTime(row[pc.Index]); !ok {
					return fmt.Errorf("incompatible value for column tag %s: string cannot be parsed as a date", tagLabel)
				}
			}
			return nil
		}
		return fmt.Errorf("incompatible type for column tag %s: expected DATE, TIMESTAMP, or ISO date string", tagLabel)

	case "RELOAD":
		if isTimestampSQLType(dbType) || isDateSQLType(dbType) || isIntervalSQLType(dbType) {
			return nil
		}
		if upper == "VARCHAR" {
			for _, row := range rows {
				if pc.Index >= len(row) || row[pc.Index] == nil {
					continue
				}
				if _, ok := cellToTime(row[pc.Index]); !ok {
					return fmt.Errorf("incompatible value for column tag %s: string cannot be parsed as a timestamp", tagLabel)
				}
			}
			return nil
		}
		return fmt.Errorf("incompatible type for column tag %s: expected TIMESTAMP, DATE, or INTERVAL", tagLabel)

	case "SCHEDULE":
		if isTimestampSQLType(dbType) || isDateSQLType(dbType) || isIntervalSQLType(dbType) {
			return nil
		}
		if upper == "VARCHAR" {
			for _, row := range rows {
				if pc.Index >= len(row) || row[pc.Index] == nil {
					continue
				}
				s, ok := row[pc.Index].(string)
				if !ok {
					return fmt.Errorf("incompatible value for column tag %s: expected timestamp, interval, or 'init'", tagLabel)
				}
				if strings.EqualFold(strings.TrimSpace(s), "init") {
					continue
				}
				if _, ok := parseDateTimeString(s); !ok {
					return fmt.Errorf("incompatible value for column tag %s: expected timestamp, interval, or 'init'", tagLabel)
				}
			}
			return nil
		}
		return fmt.Errorf("incompatible type for column tag %s: expected TIMESTAMP, DATE, INTERVAL, or 'init'", tagLabel)

	case "RANGE":
		elemType, ok := unwrapArrayElemSQLType(dbType)
		if !ok || (!isNumericSQLType(elemType) && !isIntervalSQLType(elemType)) {
			return fmt.Errorf("incompatible type for column tag %s: expected an array of numbers or intervals", tagLabel)
		}

	case "LABELS", "COLORS":
		elemType, ok := unwrapArrayElemSQLType(dbType)
		if !ok || !isStringifiableScalarSQLType(elemType) {
			return fmt.Errorf("incompatible type for column tag %s: expected an array of strings", tagLabel)
		}

	case "BOXPLOT":
		if !isStructSQLType(dbType) && upper != "JSON" && upper != "VARCHAR" {
			return fmt.Errorf("incompatible type for column tag %s: expected a STRUCT or JSON object with min, q1, median (or q2), q3, max fields", tagLabel)
		}
		for _, row := range rows {
			if pc.Index >= len(row) || row[pc.Index] == nil {
				continue
			}
			if _, err := normalizeBoxplotCell(row[pc.Index]); err != nil {
				return err
			}
		}

	case "TAB_END":
		// Any scalar or NULL value is accepted for #tab.end (e.g. SELECT '' AS "#tab.end" or SELECT NULL AS "#tab.end").
		if !isStringifiableScalarSQLType(dbType) {
			return fmt.Errorf("incompatible type for column tag %s: expected a scalar or NULL value", tagLabel)
		}

	case "LABEL", "SUBTITLE", "TOOLTIP", "CLASS", "SECTION", "TAB",
		"DROPDOWN", "DROPDOWN_MULTI", "HINT", "INPUT",
		"CATEGORY", "LINECHART_CATEGORY", "SCATTERPLOT_CATEGORY", "BARCHART_CATEGORY", "PIECHART_CATEGORY", "DONUTCHART_CATEGORY",
		"COLOR", "LINECHART_COLOR", "SCATTERPLOT_COLOR", "BARCHART_COLOR", "PIECHART_COLOR", "DONUTCHART_COLOR",
		"LINK", "LINK_NEWTAB",
		"DOWNLOAD_CSV", "DOWNLOAD_XLSX", "DOWNLOAD_JSON", "DOWNLOAD_PDF", "ID",
		"PLACEHOLDER", "HEADER_IMAGE", "FOOTER_LINK", "CSS",
		"TEXT_SMALL", "TEXT_MEDIUM", "TEXT_LARGE":
		if !isStringifiableScalarSQLType(dbType) {
			return fmt.Errorf("incompatible type for column tag %s: expected a string or scalar value", tagLabel)
		}
	}

	return nil
}

// --- Value unwrapping and safe auto-casting helpers ---

func unwrapCell(v any) any {
	if u, ok := v.(duckdb.Union); ok {
		return u.Value
	}
	return v
}

func cellToFloat64(v any) (float64, bool) {
	v = unwrapCell(v)
	if v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return normalizeUnionFloat64(float64(n)), true
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case duckdb.Decimal:
		return n.Float64(), true
	case *big.Int:
		if n == nil {
			return 0, false
		}
		f, _ := n.Float64()
		return f, true
	}
	return 0, false
}

func cellToString(v any, dbType string) string {
	v = unwrapCell(v)
	if v == nil {
		return ""
	}
	switch val := v.(type) {
	case string:
		return val
	case []uint8:
		if strings.EqualFold(dbType, "UUID") && len(val) == 16 {
			return formatUUID(val)
		}
		return string(val)
	case duckdb.Decimal:
		return strconv.FormatFloat(val.Float64(), 'f', -1, 64)
	case float32:
		f := normalizeUnionFloat64(float64(val))
		return strconv.FormatFloat(f, 'f', -1, 32)
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	case *big.Int:
		if val == nil {
			return ""
		}
		return val.String()
	case time.Time:
		if isDateSQLType(dbType) {
			return val.UTC().Format(time.DateOnly)
		}
		if isTimeSQLType(dbType) {
			return val.UTC().Format("15:04:05")
		}
		return val.UTC().Format(time.RFC3339)
	case bool:
		return strconv.FormatBool(val)
	default:
		return fmt.Sprintf("%v", val)
	}
}

var dateTimeParseLayouts = []string{
	time.DateOnly,
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
}

func parseDateTimeString(s string) (time.Time, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return time.Time{}, false
	}
	for _, layout := range dateTimeParseLayouts {
		if t, err := time.Parse(layout, trimmed); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func cellToTime(v any) (time.Time, bool) {
	v = unwrapCell(v)
	if v == nil {
		return time.Time{}, false
	}
	switch val := v.(type) {
	case time.Time:
		return val, true
	case string:
		return parseDateTimeString(val)
	}
	return time.Time{}, false
}

// normalizeBoxplotCell validates and normalizes a `#boxplot` STRUCT or JSON object
// into the canonical `{min, q1, q2, q3, max, outliers}` shape expected by the frontend.
func normalizeBoxplotCell(v any) (map[string]any, error) {
	v = unwrapCell(v)
	if v == nil {
		return nil, nil
	}

	var m map[string]any
	switch raw := v.(type) {
	case map[string]any:
		m = raw
	case string:
		trimmed := strings.TrimSpace(raw)
		if !strings.HasPrefix(trimmed, "{") || !strings.HasSuffix(trimmed, "}") {
			return nil, fmt.Errorf("invalid #boxplot value: expected a STRUCT or JSON object")
		}
		if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
			return nil, fmt.Errorf("invalid #boxplot value: failed to parse JSON object")
		}
	default:
		if converted, ok := duckMapToMap(v).(map[string]any); ok {
			m = converted
		} else {
			return nil, fmt.Errorf("invalid #boxplot value: expected a STRUCT or JSON object")
		}
	}

	_, hasMedian := m["median"]
	_, hasQ2 := m["q2"]
	if hasMedian && hasQ2 {
		return nil, fmt.Errorf("invalid #boxplot struct: specify either \"median\" or \"q2\", not both")
	}
	if !hasMedian && !hasQ2 {
		return nil, fmt.Errorf("invalid #boxplot struct: missing required field \"median\" (or \"q2\")")
	}

	extractStat := func(key string) (any, error) {
		val, exists := m[key]
		if !exists {
			return nil, fmt.Errorf("invalid #boxplot struct: missing required field %q", key)
		}
		val = unwrapCell(val)
		if val == nil {
			return nil, nil
		}
		f, ok := cellToFloat64(val)
		if !ok {
			return nil, fmt.Errorf("invalid #boxplot struct: field %q must be numeric", key)
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, nil
		}
		return normalizeUnionFloat64(f), nil
	}

	minVal, err := extractStat("min")
	if err != nil {
		return nil, err
	}
	q1Val, err := extractStat("q1")
	if err != nil {
		return nil, err
	}
	medianKey := "median"
	if !hasMedian {
		medianKey = "q2"
	}
	q2Val, err := extractStat(medianKey)
	if err != nil {
		return nil, err
	}
	q3Val, err := extractStat("q3")
	if err != nil {
		return nil, err
	}
	maxVal, err := extractStat("max")
	if err != nil {
		return nil, err
	}

	outliers := []any{}
	if rawOutliers, hasOutliers := m["outliers"]; hasOutliers && rawOutliers != nil {
		arr, ok := unwrapCell(rawOutliers).([]any)
		if !ok {
			return nil, fmt.Errorf("invalid #boxplot struct: field \"outliers\" must be a list")
		}
		outliers = make([]any, 0, len(arr))
		for _, elem := range arr {
			elem = unwrapCell(elem)
			if elem == nil {
				continue
			}
			// Form 1: plain numeric outlier value
			if f, ok := cellToFloat64(elem); ok {
				if math.IsNaN(f) || math.IsInf(f, 0) {
					continue
				}
				outliers = append(outliers, map[string]any{
					"value": normalizeUnionFloat64(f),
					"info":  map[string]any{},
				})
				continue
			}
			// Form 2 & 3: struct with {value, info} or flat {value, ...extraFields}
			elemMap, ok := duckMapToMap(elem).(map[string]any)
			if !ok {
				return nil, fmt.Errorf("invalid #boxplot struct: outlier entries must be numbers or structs with a \"value\" field")
			}
			rawVal, hasVal := elemMap["value"]
			if !hasVal || rawVal == nil {
				return nil, fmt.Errorf("invalid #boxplot struct: outlier struct is missing numeric \"value\" field")
			}
			f, ok := cellToFloat64(rawVal)
			if !ok {
				return nil, fmt.Errorf("invalid #boxplot struct: outlier \"value\" field must be numeric")
			}
			if math.IsNaN(f) || math.IsInf(f, 0) {
				continue
			}
			info := map[string]any{}
			if rawInfo, hasInfo := elemMap["info"]; hasInfo && len(elemMap) == 2 {
				if rawInfo == nil {
					// Empty nested info map
				} else if infoMap, ok := rawInfo.(map[string]any); ok {
					for k, iv := range infoMap {
						if iv != nil {
							info[k] = fmt.Sprintf("%v", iv)
						}
					}
				} else {
					// Flat struct with a scalar "info" field
					info["info"] = fmt.Sprintf("%v", rawInfo)
				}
			} else {
				for k, iv := range elemMap {
					if k == "value" || iv == nil {
						continue
					}
					info[k] = fmt.Sprintf("%v", iv)
				}
			}
			outliers = append(outliers, map[string]any{
				"value": normalizeUnionFloat64(f),
				"info":  info,
			})
		}
	}

	return map[string]any{
		"min":      minVal,
		"q1":       q1Val,
		"q2":       q2Val,
		"q3":       q3Val,
		"max":      maxVal,
		"outliers": outliers,
	}, nil
}

// isStringCanonicalTag reports whether a canonical tag produces string-typed cells
// (where non-VARCHAR scalar SQL values should be stringified in Go).
func isStringCanonicalTag(canonical string) bool {
	switch canonical {
	case "LABEL", "SUBTITLE", "TOOLTIP", "CLASS", "SECTION", "TAB", "TAB_END",
		"DROPDOWN", "DROPDOWN_MULTI", "HINT", "INPUT",
		"CATEGORY", "LINECHART_CATEGORY", "SCATTERPLOT_CATEGORY", "BARCHART_CATEGORY", "PIECHART_CATEGORY", "DONUTCHART_CATEGORY",
		"COLOR", "LINECHART_COLOR", "SCATTERPLOT_COLOR", "BARCHART_COLOR", "PIECHART_COLOR", "DONUTCHART_COLOR",
		"LINK", "LINK_NEWTAB",
		"DOWNLOAD_CSV", "DOWNLOAD_XLSX", "DOWNLOAD_JSON", "DOWNLOAD_PDF", "ID",
		"PLACEHOLDER", "HEADER_IMAGE", "FOOTER_LINK", "CSS",
		"TEXT_SMALL", "TEXT_MEDIUM", "TEXT_LARGE":
		return true
	}
	return false
}

// extractQuotedTagIdentifiers returns the unescaped content of every double-quoted
// SQL identifier in sqlString that begins with `#`, skipping single-quoted strings,
// dollar-quoted strings, and SQL comments.
func extractQuotedTagIdentifiers(sqlString string) []string {
	var idents []string
	n := len(sqlString)
	for i := 0; i < n; i++ {
		if end := util.SQLBlockCommentEnd(sqlString, i); end != i {
			i = end - 1
			continue
		}
		if end := util.SQLLineCommentEnd(sqlString, i); end != i {
			i = end - 1
			continue
		}
		if kind, end, closed := util.SQLQuotedSpan(sqlString, i); kind != util.SQLQuoteNone {
			if kind == util.SQLQuoteDouble && closed && end-i >= 2 {
				inner := strings.ReplaceAll(sqlString[i+1:end-1], `""`, `"`)
				if strings.HasPrefix(inner, "#") {
					idents = append(idents, inner)
				}
			}
			i = end - 1
			continue
		}
	}
	return idents
}

// hasQuotedTag reports whether sqlString contains a double-quoted identifier whose
// parsed column-name tag matches any of the given canonical tag names.
func hasQuotedTag(sqlString string, canonicals ...string) bool {
	if !strings.Contains(sqlString, "#") {
		return false
	}
	for _, ident := range extractQuotedTagIdentifiers(sqlString) {
		canon, _, _, _, isTag, err := parseColumnTagName(ident)
		if err != nil || !isTag {
			continue
		}
		for _, target := range canonicals {
			if canon == target {
				return true
			}
		}
	}
	return false
}

// extractQuotedTabVarName finds the first double-quoted `#tab` or `#tab:<var>`
// identifier in sqlString and returns its lowercased variable name (defaulting to
// DefaultTabVarName when no `:<var>` is given).
func extractQuotedTabVarName(sqlString string) (string, bool) {
	if !strings.Contains(sqlString, "#") {
		return "", false
	}
	for _, ident := range extractQuotedTagIdentifiers(sqlString) {
		canon, _, _, displayName, isTag, err := parseColumnTagName(ident)
		if err == nil && isTag && canon == "TAB" {
			if displayName == "" {
				return DefaultTabVarName, true
			}
			return strings.ToLower(displayName), true
		}
	}
	return "", false
}
