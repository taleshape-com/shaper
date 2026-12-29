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

// knownModifiers contains every valid modifier segment across all tags.
var knownModifiers map[string]bool

var (
	tagSegmentRegex    = regexp.MustCompile(`^[a-z][a-z0-9-]*(?:[a-z0-9])?$`)
	arrayTypeSizeRegex = regexp.MustCompile(`^(.+)\[\d*\]$`)
	matchDecimalFull   = regexp.MustCompile(`^DECIMAL\(\d+,\s*\d+\)$`)
	legacyTypeNameSet  map[string]bool
)

var boxplotNonCallPrevKeywords = map[string]bool{
	"TABLE":     true,
	"VIEW":      true,
	"INTO":      true,
	"WITH":      true,
	"AS":        true,
	"MACRO":     true,
	"FUNCTION":  true,
	"EXISTS":    true,
	"FROM":      true,
	"JOIN":      true,
	"CREATE":    true,
	"REPLACE":   true,
	"DROP":      true,
	"ALTER":     true,
	"TEMP":      true,
	"TEMPORARY": true,
	"RECURSIVE": true,
}

func init() {
	dbTypeByDefinition = make(map[string]string, len(dbTypes))
	legacyTypeNameSet = make(map[string]bool, len(dbTypes))
	for _, t := range dbTypes {
		// BARCHART_PERCENT_STACKED shares the same UNION definition as BARCHART_STACKED_PERCENT;
		// keep the canonical name (first occurrence).
		if _, exists := dbTypeByDefinition[t.Definition]; !exists {
			dbTypeByDefinition[t.Definition] = t.Name
		}
		legacyTypeNameSet[strings.ToUpper(t.Name)] = true
	}

	knownBaseTags = make(map[string]bool)
	knownModifiers = make(map[string]bool)
	for k := range columnTagCanonicalMap {
		parts := strings.Split(k, ".")
		knownBaseTags[parts[0]] = true
		for _, mod := range parts[1:] {
			knownModifiers[mod] = true
		}
	}
}

type legacyScanTokKind int

const (
	legacyTokNone legacyScanTokKind = iota
	legacyTokWord
	legacyTokQuotedIdent
	legacyTokColonColon
	legacyTokLParen
	legacyTokRParen
	legacyTokDot
	legacyTokLBracket
	legacyTokRBracket
	legacyTokOther
)

type legacyCastState int

const (
	castStateNone legacyCastState = iota
	castStateAfterAs
	castStateHasType
	castStateInArrayBracket
)

type legacyParenFrame struct {
	isCast   bool
	state    legacyCastState
	typeName string
}

// ContainsLegacyTypeTagSyntax reports whether sqlString uses any deprecated Shaper
// SQL type-tag syntax (::TYPE, CAST(... AS TYPE), TRY_CAST(... AS TYPE), or BOXPLOT(...)).
// Uses a single-pass O(n) tokenizer so adversarial nested/unclosed expressions cannot
// cause quadratic CPU usage. SQL comments and string literals are ignored.
func ContainsLegacyTypeTagSyntax(sqlString string) bool {
	if strings.TrimSpace(sqlString) == "" {
		return false
	}
	clean := util.StripSQLComments(sqlString)
	n := len(clean)

	var (
		prevKind     legacyScanTokKind
		prevVal      string
		prevPrevKind legacyScanTokKind
		prevPrevVal  string

		afterColonColon bool
		colonTypeName   string

		parenStack []legacyParenFrame
	)

	updateTopCastFrame := func(kind legacyScanTokKind, val string) {
		if len(parenStack) == 0 {
			return
		}
		top := &parenStack[len(parenStack)-1]
		if !top.isCast {
			return
		}
		switch top.state {
		case castStateNone:
			if kind == legacyTokWord && val == "AS" {
				top.state = castStateAfterAs
				top.typeName = ""
			}
		case castStateAfterAs:
			if kind == legacyTokWord || kind == legacyTokQuotedIdent {
				top.state = castStateHasType
				top.typeName = val
			} else {
				top.state = castStateNone
				top.typeName = ""
			}
		case castStateHasType:
			switch kind {
			case legacyTokDot:
				// Schema/catalog qualifier (e.g. CAST(x AS main.BARCHART))
				top.state = castStateAfterAs
				top.typeName = ""
			case legacyTokLBracket:
				// Array suffix (e.g. CAST(x AS LABEL[]))
				top.state = castStateInArrayBracket
			default:
				if kind == legacyTokWord && val == "AS" {
					top.state = castStateAfterAs
					top.typeName = ""
				} else {
					top.state = castStateNone
					top.typeName = ""
				}
			}
		case castStateInArrayBracket:
			if kind == legacyTokRBracket {
				top.state = castStateHasType
			} else if kind != legacyTokOther || !isAllDigits(val) {
				top.state = castStateNone
				top.typeName = ""
			}
		}
	}

	i := 0
	for i < n {
		c := clean[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v' {
			i++
			continue
		}

		var kind legacyScanTokKind
		var val string

		if qKind, end, _ := util.SQLQuotedSpan(clean, i); qKind != util.SQLQuoteNone {
			if qKind == util.SQLQuoteDouble {
				kind = legacyTokQuotedIdent
				if unescaped, ok := unescapeSQLQuoteSpan(clean, qKind, i, end); ok {
					val = strings.ToUpper(unescaped)
				}
			} else {
				kind = legacyTokOther
			}
			i = end
		} else if c == ':' && i+1 < n && clean[i+1] == ':' {
			kind = legacyTokColonColon
			i += 2
		} else if c == '(' {
			kind = legacyTokLParen
			i++
		} else if c == ')' {
			kind = legacyTokRParen
			i++
		} else if c == '.' {
			kind = legacyTokDot
			i++
		} else if c == '[' {
			kind = legacyTokLBracket
			i++
		} else if c == ']' {
			kind = legacyTokRBracket
			i++
		} else if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
			start := i
			i++
			for i < n && ((clean[i] >= 'a' && clean[i] <= 'z') || (clean[i] >= 'A' && clean[i] <= 'Z') || (clean[i] >= '0' && clean[i] <= '9') || clean[i] == '_' || clean[i] == '$') {
				i++
			}
			// Skip E'...' prefix so E'foo' is read as a single string token on next iteration
			if (i-start == 1) && (clean[start] == 'E' || clean[start] == 'e') && i < n && clean[i] == '\'' {
				if _, end, _ := util.SQLQuotedSpan(clean, i); end > i {
					kind = legacyTokOther
					i = end
				} else {
					kind = legacyTokWord
					val = "E"
				}
			} else {
				kind = legacyTokWord
				val = strings.ToUpper(clean[start:i])
			}
		} else if c >= '0' && c <= '9' {
			start := i
			i++
			for i < n && clean[i] >= '0' && clean[i] <= '9' {
				i++
			}
			kind = legacyTokOther
			val = clean[start:i]
		} else {
			kind = legacyTokOther
			i++
		}

		// Handle ::TYPE / ::main.TYPE / ::"TYPE"
		if afterColonColon {
			if colonTypeName == "" {
				if kind == legacyTokWord || kind == legacyTokQuotedIdent {
					colonTypeName = val
				} else {
					afterColonColon = false
				}
			} else if kind == legacyTokDot {
				// Qualified type name (e.g. ::main.SECTION): wait for next identifier
				colonTypeName = ""
			} else {
				if legacyTypeNameSet[colonTypeName] {
					return true
				}
				afterColonColon = false
				colonTypeName = ""
			}
		}
		if kind == legacyTokColonColon {
			afterColonColon = true
			colonTypeName = ""
		}

		// Handle BOXPLOT(...) macro calls (excluding DDL/DML/CTE/alias/other-schema calls)
		if kind == legacyTokLParen && prevKind == legacyTokWord && prevVal == "BOXPLOT" {
			isNonCall := false
			if prevPrevKind == legacyTokWord && boxplotNonCallPrevKeywords[prevPrevVal] {
				isNonCall = true
			} else if prevPrevKind == legacyTokDot {
				// Only treat schema.boxplot(...) as legacy if it is not another schema;
				// skip qualified calls to avoid false positives on external schemas.
				isNonCall = true
			}
			if !isNonCall {
				return true
			}
		}

		// Handle CAST(... AS TYPE) / TRY_CAST(... AS TYPE) via O(n) paren stack
		if kind == legacyTokLParen {
			if len(parenStack) > 0 && parenStack[len(parenStack)-1].isCast {
				parenStack[len(parenStack)-1].state = castStateNone
				parenStack[len(parenStack)-1].typeName = ""
			}
			isCast := prevKind == legacyTokWord && (prevVal == "CAST" || prevVal == "TRY_CAST") && prevPrevKind != legacyTokDot
			parenStack = append(parenStack, legacyParenFrame{isCast: isCast})
		} else if kind == legacyTokRParen {
			if len(parenStack) > 0 {
				top := parenStack[len(parenStack)-1]
				parenStack = parenStack[:len(parenStack)-1]
				if top.isCast && top.state == castStateHasType && legacyTypeNameSet[top.typeName] {
					return true
				}
				if len(parenStack) > 0 && parenStack[len(parenStack)-1].isCast {
					parenStack[len(parenStack)-1].state = castStateNone
					parenStack[len(parenStack)-1].typeName = ""
				}
			}
		} else {
			updateTopCastFrame(kind, val)
		}

		prevPrevKind = prevKind
		prevPrevVal = prevVal
		prevKind = kind
		prevVal = val
	}

	if afterColonColon && colonTypeName != "" && legacyTypeNameSet[colonTypeName] {
		return true
	}
	return false
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func hasLegacyTypeTagColumns(cols []parsedColumn) bool {
	for _, pc := range cols {
		if pc.FromTypeTag {
			return true
		}
	}
	return false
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

	// Only names whose base segment is a known tag are treated as tags. Any other
	// `#name` (e.g. `#orders`, `#id_old`) is an ordinary column name so existing
	// dashboards and tables with `#`-prefixed columns keep working.
	baseEnd := strings.IndexAny(spec, ".=()")
	if baseEnd < 0 {
		baseEnd = len(spec)
	}
	if !knownBaseTags[spec[:baseEnd]] {
		return "", "", nil, name, false, nil
	}
	displayName = afterColon

	// Reserve `=` and parentheses for future parameterized modifiers.
	if strings.ContainsAny(spec, "=()") {
		return "", "", nil, "", true, fmt.Errorf("invalid column tag syntax: '=' and parentheses are reserved for future modifier parameters")
	}

	parts := strings.Split(spec, ".")
	baseTag = parts[0]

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
		if !knownModifiers[m] {
			return "", "", nil, "", true, fmt.Errorf("invalid modifier combination on column tag #%s", baseTag)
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
// column-name tag syntax (falling back to the base tag name when no `:<name>`
// is specified, or the original name if not a valid tag).
// Used when formatting headers for CSV/JSON/XLSX downloads.
func stripColumnTagDisplayName(name string) string {
	_, baseTag, _, displayName, isTag, err := parseColumnTagName(name)
	if isTag && err == nil {
		if displayName != "" {
			return displayName
		}
		return baseTag
	}
	return name
}

// deduplicateColumnNames ensures every column header in a slice is unique by
// appending _2, _3, ... to colliding names (used by JSON downloads so unnamed
// or duplicate column headers never overwrite each other in row objects).
func deduplicateColumnNames(names []string) []string {
	out := make([]string, len(names))
	counts := make(map[string]int, len(names))
	used := make(map[string]bool, len(names))
	for i, name := range names {
		if name == "" {
			name = fmt.Sprintf("column_%d", i+1)
		}
		counts[name]++
		candidate := name
		if counts[name] > 1 || used[candidate] {
			suffix := counts[name]
			if suffix < 2 {
				suffix = 2
			}
			for {
				candidate = fmt.Sprintf("%s_%d", name, suffix)
				if !used[candidate] {
					break
				}
				suffix++
			}
		}
		used[candidate] = true
		out[i] = candidate
	}
	return out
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
			if base == "schedule" || strings.HasPrefix(base, "schedule=") || strings.HasPrefix(base, "schedule(") || strings.HasPrefix(base, "schedule)") {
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
	if isSQLNullType(dbType) || isNumericSQLType(dbType) || isDateSQLType(dbType) || isTimestampSQLType(dbType) || isTimeSQLType(dbType) || isIntervalSQLType(dbType) {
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
		if !ok || (!isSQLNullType(elemType) && !isNumericSQLType(elemType) && !isIntervalSQLType(elemType)) {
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
		if (strings.EqualFold(dbType, "UUID") && len(val) == 16) || (dbType == "" && isUUID(val)) {
			return formatUUID(val)
		}
		return string(val)
	case duckdb.Decimal:
		return val.String()
	case duckdb.Interval:
		return intervalToString(val)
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
			return val.UTC().Format("15:04:05.999999")
		}
		return val.UTC().Format(time.RFC3339Nano)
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
			return t.UTC(), true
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
			elemMap, ok := toRawStringMap(elem)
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
				rawInfo = unwrapCell(rawInfo)
				if rawInfo == nil {
					// Empty nested info map
				} else if infoMap, ok := toRawStringMap(rawInfo); ok {
					for k, iv := range infoMap {
						if iv != nil {
							info[k] = formatBoxplotInfoValue(iv)
						}
					}
				} else {
					// Flat struct with a scalar "info" field
					info["info"] = formatBoxplotInfoValue(rawInfo)
				}
			} else {
				for k, iv := range elemMap {
					if k == "value" || iv == nil {
						continue
					}
					info[k] = formatBoxplotInfoValue(iv)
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

// toRawStringMap converts a Go map or DuckDB Map/OrderedMap into a shallow
// map[string]any without altering leaf value types (preserving duckdb.Interval,
// duckdb.Decimal, time.Time, and UUID []byte for type-aware formatting).
func toRawStringMap(v any) (map[string]any, bool) {
	v = unwrapCell(v)
	switch raw := v.(type) {
	case map[string]any:
		return raw, true
	case duckdb.Map:
		m := make(map[string]any, len(raw))
		for k, val := range raw {
			m[fmt.Sprint(k)] = val
		}
		return m, true
	case duckdb.OrderedMap:
		keys := raw.Keys()
		vals := raw.Values()
		m := make(map[string]any, len(keys))
		for i := range keys {
			m[fmt.Sprint(keys[i])] = vals[i]
		}
		return m, true
	case *duckdb.OrderedMap:
		if raw == nil {
			return nil, false
		}
		keys := raw.Keys()
		vals := raw.Values()
		m := make(map[string]any, len(keys))
		for i := range keys {
			m[fmt.Sprint(keys[i])] = vals[i]
		}
		return m, true
	}
	return nil, false
}

func formatBoxplotInfoValue(v any) string {
	v = unwrapCell(v)
	if v == nil {
		return ""
	}
	switch val := v.(type) {
	case string:
		return val
	case []uint8:
		if isUUID(val) {
			return formatUUID(val)
		}
		return string(val)
	case duckdb.Decimal:
		return val.String()
	case duckdb.Interval:
		return intervalToString(val)
	case time.Time:
		u := val.UTC()
		if u.Hour() == 0 && u.Minute() == 0 && u.Second() == 0 && u.Nanosecond() == 0 && u.Year() > 1 {
			return u.Format(time.DateOnly)
		}
		if u.Year() == 1 && u.Month() == 1 && u.Day() == 1 {
			return u.Format("15:04:05.999999")
		}
		return u.Format(time.RFC3339Nano)
	case map[string]any, duckdb.Map, duckdb.OrderedMap, *duckdb.OrderedMap, []any:
		if b, err := json.Marshal(jsonValue(val)); err == nil {
			return string(b)
		}
	}
	return cellToString(v, "")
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

type selectProjectionAlias struct {
	alias string
	has   bool
}

// extractTopLevelSelectProjections parses a single SQL statement and returns the
// alias (if any) of every top-level SELECT projection item, ignoring WITH CTEs,
// subqueries, FROM/WHERE clauses, comments, and string literals.
// Recognizes:
//   - explicit aliases: `<expr> AS "#tag"` and DuckDB single-quoted `<expr> AS '#tag'`
//   - implicit double-quoted aliases: `<expr> "#tag"`
//   - DuckDB prefix aliases: `"#tag": <expr>` and `'#tag': <expr>`
func extractTopLevelSelectProjections(sqlString string) []selectProjectionAlias {
	cleaned := strings.TrimSpace(util.StripSQLComments(sqlString))
	for strings.HasSuffix(cleaned, ";") {
		cleaned = strings.TrimSpace(strings.TrimSuffix(cleaned, ";"))
	}
	if cleaned == "" {
		return nil
	}

	// Unwrap optional leading WITH CTEs and outer parentheses. For set operations
	// like `(SELECT ...) UNION ALL (SELECT ...)`, inspecting the first parenthesized
	// branch matches SQL's rule that the first SELECT determines output column names.
	for {
		cleaned = strings.TrimSpace(cleaned)
		if strings.HasPrefix(cleaned, "(") {
			endParen, err := findClosingParen(cleaned, 0)
			if err != nil || endParen <= 0 {
				return nil
			}
			cleaned = strings.TrimSpace(cleaned[1:endParen])
			continue
		}
		if matchesPrefix(strings.ToUpper(cleaned), []string{"WITH"}) {
			remaining, _, err := splitWithStatement(cleaned)
			if err != nil {
				return nil
			}
			cleaned = strings.TrimSpace(remaining)
			continue
		}
		break
	}

	// Support DuckDB's FROM-first syntax (`FROM tbl SELECT ...`).
	if matchesPrefix(strings.ToUpper(cleaned), []string{"FROM"}) {
		idx := findTopLevelSelectKeyword(cleaned)
		if idx < 0 {
			return nil
		}
		cleaned = strings.TrimSpace(cleaned[idx:])
	}

	if !matchesPrefix(strings.ToUpper(cleaned), []string{"SELECT"}) {
		return nil
	}

	pos := skipSpaces(cleaned, len("SELECT"))
	if kw, next := readSQLWordAt(cleaned, pos); strings.EqualFold(kw, "ALL") && next < len(cleaned) && isSpace(cleaned[next]) {
		pos = skipSpaces(cleaned, next)
	} else if strings.EqualFold(kw, "DISTINCT") && next < len(cleaned) && (isSpace(cleaned[next]) || cleaned[next] == '(' || cleaned[next] == '\'' || cleaned[next] == '"') {
		pos = skipSpaces(cleaned, next)
		if kw2, next2 := readSQLWordAt(cleaned, pos); strings.EqualFold(kw2, "ON") {
			pos2 := skipSpaces(cleaned, next2)
			if pos2 < len(cleaned) && cleaned[pos2] == '(' {
				endParen, err := findClosingParen(cleaned, pos2)
				if err != nil {
					return nil
				}
				pos = skipSpaces(cleaned, endParen+1)
			}
		}
	}

	items, _, err := splitSelectProjections(cleaned, pos)
	if err != nil || len(items) == 0 {
		return nil
	}

	res := make([]selectProjectionAlias, len(items))
	for i, item := range items {
		alias, ok := extractProjectionAlias(item)
		res[i] = selectProjectionAlias{alias: alias, has: ok}
	}
	return res
}

func findTopLevelSelectKeyword(sql string) int {
	depth := 0
	prevWasDot := false
	for i := 0; i < len(sql); i++ {
		if kind, end, closed := util.SQLQuotedSpan(sql, i); kind != util.SQLQuoteNone {
			if !closed {
				return -1
			}
			prevWasDot = false
			i = end - 1
			continue
		}
		if end := util.SQLBlockCommentEnd(sql, i); end != i {
			i = end - 1
			continue
		}
		if end := util.SQLLineCommentEnd(sql, i); end != i {
			i = end - 1
			continue
		}
		c := sql[i]
		if c == '(' || c == '[' || c == '{' {
			depth++
			prevWasDot = false
			continue
		}
		if c == ')' || c == ']' || c == '}' {
			depth--
			if depth < 0 {
				return -1
			}
			prevWasDot = false
			continue
		}
		if depth != 0 {
			continue
		}
		if isSQLWordStart(c) {
			word, end := readSQLWordAt(sql, i)
			if !prevWasDot && strings.EqualFold(word, "SELECT") {
				return i
			}
			prevWasDot = false
			i = end - 1
			continue
		}
		if !isSpace(c) {
			prevWasDot = (c == '.')
		}
	}
	return -1
}

func unescapeSQLQuoteSpan(sql string, kind util.SQLQuoteKind, start, end int) (string, bool) {
	if end-start < 2 {
		return "", false
	}
	switch kind {
	case util.SQLQuoteDouble:
		return strings.ReplaceAll(sql[start+1:end-1], `""`, `"`), true
	case util.SQLQuoteSingle:
		return strings.ReplaceAll(sql[start+1:end-1], `''`, `'`), true
	default:
		return "", false
	}
}

func extractProjectionAlias(item string) (string, bool) {
	item = strings.TrimSpace(item)
	if item == "" {
		return "", false
	}

	// Form 1: DuckDB prefix alias `"#tag": <expr>` or `'#tag': <expr>`
	if kind, end, closed := util.SQLQuotedSpan(item, 0); (kind == util.SQLQuoteDouble || kind == util.SQLQuoteSingle) && closed {
		next := skipSpaces(item, end)
		if next < len(item) && item[next] == ':' && (next+1 >= len(item) || item[next+1] != ':') {
			return unescapeSQLQuoteSpan(item, kind, 0, end)
		}
	}

	// Scan top-level tokens of item to identify trailing `AS "<alias>"`, `AS '<alias>'`,
	// or implicit `<expr> "<alias>"`.
	type projTokKind int
	const (
		tokOther projTokKind = iota
		tokWord
		tokDoubleQuote
		tokSingleQuote
		tokExprEnd // ), ], }, number, dollar-string
	)
	type projTok struct {
		kind  projTokKind
		start int
		end   int
		word  string
	}

	var tokens []projTok
	depth := 0
	for i := 0; i < len(item); i++ {
		if end := util.SQLBlockCommentEnd(item, i); end != i {
			i = end - 1
			continue
		}
		if end := util.SQLLineCommentEnd(item, i); end != i {
			i = end - 1
			continue
		}
		if kind, end, closed := util.SQLQuotedSpan(item, i); kind != util.SQLQuoteNone {
			if !closed {
				return "", false
			}
			if depth == 0 {
				switch kind {
				case util.SQLQuoteDouble:
					tokens = append(tokens, projTok{kind: tokDoubleQuote, start: i, end: end})
				case util.SQLQuoteSingle:
					tokens = append(tokens, projTok{kind: tokSingleQuote, start: i, end: end})
				default:
					tokens = append(tokens, projTok{kind: tokExprEnd, start: i, end: end})
				}
			}
			i = end - 1
			continue
		}
		c := item[i]
		if isSpace(c) {
			continue
		}
		if c == '(' || c == '[' || c == '{' {
			depth++
			continue
		}
		if c == ')' || c == ']' || c == '}' {
			depth--
			if depth < 0 {
				return "", false
			}
			if depth == 0 {
				tokens = append(tokens, projTok{kind: tokExprEnd, start: i, end: i + 1})
			}
			continue
		}
		if depth != 0 {
			continue
		}
		if c >= '0' && c <= '9' {
			end := skipSQLNumber(item, i)
			tokens = append(tokens, projTok{kind: tokExprEnd, start: i, end: end})
			i = end - 1
			continue
		}
		if isSQLWordStart(c) {
			word, end := readSQLWordAt(item, i)
			tokens = append(tokens, projTok{kind: tokWord, start: i, end: end, word: word})
			i = end - 1
			continue
		}
		tokens = append(tokens, projTok{kind: tokOther, start: i, end: i + 1})
	}
	if depth != 0 || len(tokens) < 2 {
		return "", false
	}

	last := tokens[len(tokens)-1]
	prev := tokens[len(tokens)-2]

	// Form 2: `<expr> AS "<alias>"` or `<expr> AS '<alias>'`
	if prev.kind == tokWord && strings.EqualFold(prev.word, "AS") && len(tokens) >= 3 {
		if last.kind == tokDoubleQuote {
			return unescapeSQLQuoteSpan(item, util.SQLQuoteDouble, last.start, last.end)
		}
		if last.kind == tokSingleQuote {
			return unescapeSQLQuoteSpan(item, util.SQLQuoteSingle, last.start, last.end)
		}
	}

	// Form 3: implicit `<expr> "<alias>"` (without AS)
	if last.kind == tokDoubleQuote {
		if prev.kind == tokWord || prev.kind == tokExprEnd || prev.kind == tokDoubleQuote || prev.kind == tokSingleQuote {
			return unescapeSQLQuoteSpan(item, util.SQLQuoteDouble, last.start, last.end)
		}
	}

	return "", false
}

// hasQuotedTag reports whether sqlString contains a top-level SELECT alias whose
// parsed column-name tag matches any of the given canonical tag names.
func hasQuotedTag(sqlString string, canonicals ...string) bool {
	if !strings.Contains(sqlString, "#") {
		return false
	}
	for _, p := range extractTopLevelSelectProjections(sqlString) {
		if !p.has || !strings.HasPrefix(p.alias, "#") {
			continue
		}
		canon, _, _, _, isTag, err := parseColumnTagName(p.alias)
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

// hasExactTopLevelTags reports whether sqlString has at least one top-level SELECT
// projection, contains at least one projection matching requiredCanonical, and every
// top-level projection alias parses to a tag in allowedCanonicals (with no duplicate
// requiredCanonical if singleOnly is true).
func hasExactTopLevelTags(sqlString string, requiredCanonical string, allowedCanonicals map[string]bool, singleProjectionOnly bool) bool {
	if !strings.Contains(sqlString, "#") {
		return false
	}
	projs := extractTopLevelSelectProjections(sqlString)
	if len(projs) == 0 {
		return false
	}
	if singleProjectionOnly && len(projs) != 1 {
		return false
	}
	seenRequired := false
	for _, p := range projs {
		if !p.has || !strings.HasPrefix(p.alias, "#") {
			return false
		}
		canon, _, _, _, isTag, err := parseColumnTagName(p.alias)
		if err != nil || !isTag || !allowedCanonicals[canon] {
			return false
		}
		if canon == requiredCanonical {
			seenRequired = true
		}
	}
	return seenRequired
}

var (
	topLevelTabAllowedTags     = map[string]bool{"TAB": true, "LABEL": true, "HINT": true, "TOOLTIP": true, "CLASS": true}
	topLevelTabEndAllowedTags  = map[string]bool{"TAB_END": true}
	topLevelSectionAllowedTags = map[string]bool{"SECTION": true, "SUBTITLE": true, "TOOLTIP": true, "CLASS": true}
	topLevelCSSAllowedTags     = map[string]bool{"CSS": true}
)

func isTopLevelTabTagQuery(sqlString string) bool {
	return hasExactTopLevelTags(sqlString, "TAB", topLevelTabAllowedTags, false)
}

func isTopLevelTabEndTagQuery(sqlString string) bool {
	return hasExactTopLevelTags(sqlString, "TAB_END", topLevelTabEndAllowedTags, true)
}

func isTopLevelSectionTagQuery(sqlString string) bool {
	return hasExactTopLevelTags(sqlString, "SECTION", topLevelSectionAllowedTags, false)
}

func isTopLevelCSSTagQuery(sqlString string) bool {
	return hasExactTopLevelTags(sqlString, "CSS", topLevelCSSAllowedTags, false)
}

// extractQuotedTabVarName finds the top-level `#tab` or `#tab:<var>` alias in
// sqlString (when sqlString is a valid top-level tab query) and returns its
// lowercased variable name (defaulting to DefaultTabVarName when no `:<var>` is given).
func extractQuotedTabVarName(sqlString string) (string, bool) {
	if !strings.Contains(sqlString, "#") {
		return "", false
	}
	if !isTopLevelTabTagQuery(sqlString) {
		return "", false
	}
	for _, p := range extractTopLevelSelectProjections(sqlString) {
		if !p.has || !strings.HasPrefix(p.alias, "#") {
			continue
		}
		canon, _, _, displayName, isTag, err := parseColumnTagName(p.alias)
		if err == nil && isTag && canon == "TAB" {
			if displayName == "" {
				return DefaultTabVarName, true
			}
			return strings.ToLower(displayName), true
		}
	}
	return "", false
}

// sqlHasLiteralVarName reports whether sqlContent contains a top-level SELECT
// alias whose display/variable name equals varName (ignoring SQL comments).
func sqlHasLiteralVarName(sqlContent string, varName string) bool {
	clean := util.StripSQLComments(sqlContent)
	queries, err := util.SplitSQLQueries(clean)
	if err != nil {
		return false
	}
	for _, q := range queries {
		for _, p := range extractTopLevelSelectProjections(q) {
			if !p.has {
				continue
			}
			if p.alias == varName {
				return true
			}
			if _, _, _, displayName, isTag, err := parseColumnTagName(p.alias); err == nil && isTag && displayName == varName {
				return true
			}
		}
	}
	return false
}
