// SPDX-License-Identifier: MPL-2.0

package core

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/xuri/excelize/v2"
	_ "modernc.org/sqlite"
)

func TestStreamSQLToCSV(t *testing.T) {
	db, err := sqlx.Open("duckdb", "")
	if err != nil {
		t.Fatalf("failed to open duckdb: %v", err)
	}
	defer db.Close()

	app := &App{DuckDB: db}
	ctx := context.Background()
	buf := &bytes.Buffer{}

	sql := "SELECT 1 as id, 'hello' as name UNION ALL SELECT 2, 'world'"
	err = StreamSQLToCSV(app, ctx, sql, buf)
	if err != nil {
		t.Fatalf("StreamSQLToCSV failed: %v", err)
	}

	// CSV output uses \r\n on some systems or just \n. encoding/csv uses \n by default.
	expected := "id,name\n1,hello\n2,world\n"
	if buf.String() != expected {
		t.Errorf("expected %q, got %q", expected, buf.String())
	}
}

func TestStreamSQLToJSON(t *testing.T) {
	db, err := sqlx.Open("duckdb", "")
	if err != nil {
		t.Fatalf("failed to open duckdb: %v", err)
	}
	defer db.Close()

	app := &App{DuckDB: db}
	ctx := context.Background()
	buf := &bytes.Buffer{}

	sql := "SELECT 1 as id, 'hello' as name UNION ALL SELECT 2, 'world'"
	err = StreamSQLToJSON(app, ctx, sql, buf)
	if err != nil {
		t.Fatalf("StreamSQLToJSON failed: %v", err)
	}

	// json.Encoder adds newlines
	// Note: maps in Go are randomized, but since we only have 2 columns, it should be stable enough or we should check for contents
	// For this simple test with few columns it usually works, but it's better to be careful.
	// Actually for 1.21+ Go maps have some order but not guaranteed.
	// Let's just check if it contains expected strings.
	got := buf.String()
	if !strings.Contains(got, "{\"id\":1,\"name\":\"hello\"}") && !strings.Contains(got, "{\"name\":\"hello\",\"id\":1}") {
		t.Errorf("got %q, missing expected object", got)
	}
	if !strings.Contains(got, "{\"id\":2,\"name\":\"world\"}") && !strings.Contains(got, "{\"name\":\"world\",\"id\":2}") {
		t.Errorf("got %q, missing expected object", got)
	}
}

func TestResolveDownloadQueryID(t *testing.T) {
	tests := []struct {
		name         string
		sqls         []string
		downloadType string
		want         int
		wantErr      bool
	}{
		{
			name: "single matching download type",
			sqls: []string{
				"SELECT 'Shaper Demo Dashboard'::SECTION;",
				"SELECT ('sessions-' || today())::DOWNLOAD_CSV AS CSV;",
				"SELECT * FROM dataset;",
			},
			downloadType: "csv",
			want:         2,
		},
		{
			name: "single matching json download type",
			sqls: []string{
				"SELECT 'Shaper Demo Dashboard'::SECTION;",
				"SELECT ('sessions-' || today())::DOWNLOAD_JSON AS JSON;",
				"SELECT * FROM dataset;",
			},
			downloadType: "json",
			want:         2,
		},
		{
			name: "single data query (no special types)",
			sqls: []string{
				"SELECT 'Label'::LABEL;",
				"SELECT 'Hello World';",
			},
			downloadType: "csv",
			want:         1,
		},
		{
			name: "multiple matching download types (fail)",
			sqls: []string{
				"SELECT ('sessions-' || today())::DOWNLOAD_CSV AS CSV;",
				"SELECT * FROM dataset;",
				"SELECT ('sessions-' || today())::DOWNLOAD_CSV AS CSV;",
				"SELECT * FROM dataset;",
			},
			downloadType: "csv",
			wantErr:      true,
		},
		{
			name: "multiple data queries (fail)",
			sqls: []string{
				"SELECT 1 as id",
				"SELECT 2 as id",
			},
			downloadType: "csv",
			wantErr:      true,
		},
		{
			name: "labels plural is fine",
			sqls: []string{
				"SELECT 'GAUGE with RANGE, LABELS and COLORS'::LABEL;",
				"SELECT 75::GAUGE, [0, 33, 66, 100]::RANGE, ['Bad', 'Okay', 'Good']::LABELS;",
			},
			downloadType: "csv",
			want:         1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveDownloadQueryID(nil, tt.sqls, tt.downloadType)
			if (err != nil) != tt.wantErr {
				t.Errorf("resolveDownloadQueryID() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("resolveDownloadQueryID() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetVarPrefixOnlyQueriesBeforeDownload(t *testing.T) {
	db, err := sqlx.Open("duckdb", "")
	if err != nil {
		t.Fatalf("failed to open duckdb: %v", err)
	}
	defer db.Close()

	if _, err := initDuckDB(db); err != nil {
		t.Fatalf("failed to init duckdb: %v", err)
	}

	app := &App{DuckDB: db}
	ctx := context.Background()
	conn, err := db.Connx(ctx)
	if err != nil {
		t.Fatalf("failed to get conn: %v", err)
	}
	defer conn.Close()

	sqls := []string{
		"SELECT 'bar'::DROPDOWN AS my_var;",
		"SELECT 1 AS result;",
		"SELECT INVALID SYNTAX HERE;",
	}

	queryID := 1 // download query is at index 1

	// When passing sqls[:queryID], the invalid query at index 2 should not be evaluated
	varPrefix, _, err := getVarPrefix(app, conn, ctx, sqls[:queryID], nil, nil)
	if err != nil {
		t.Fatalf("getVarPrefix failed: %v", err)
	}

	if !strings.Contains(varPrefix, "my_var") {
		t.Errorf("expected varPrefix to contain my_var, got: %q", varPrefix)
	}

	// Test SET VARIABLE defaults in getVarPrefix
	sqlsWithDefaults := []string{
		"SET VARIABLE cat = [];",
		"SELECT 'a'::DROPDOWN_MULTI AS cat UNION ALL SELECT 'b';",
		"SET VARIABLE drop_var = 'second';",
		"SELECT 'first'::DROPDOWN AS drop_var UNION ALL SELECT 'second';",
		"SET VARIABLE search_var = 'hello';",
		"SELECT 'Hint'::INPUT AS search_var;",
	}
	varPrefixDefaults, _, err := getVarPrefix(app, conn, ctx, sqlsWithDefaults, url.Values{}, nil)
	if err != nil {
		t.Fatalf("getVarPrefix with defaults failed: %v", err)
	}
	if !strings.Contains(varPrefixDefaults, `SET VARIABLE "cat" = []::VARCHAR[];`) {
		t.Errorf("expected varPrefix to have empty cat array, got: %q", varPrefixDefaults)
	}
	if !strings.Contains(varPrefixDefaults, `SET VARIABLE "drop_var" = 'second';`) {
		t.Errorf("expected varPrefix to have drop_var='second', got: %q", varPrefixDefaults)
	}
	if !strings.Contains(varPrefixDefaults, `SET VARIABLE "search_var" = 'hello';`) {
		t.Errorf("expected varPrefix to have search_var='hello', got: %q", varPrefixDefaults)
	}
}

func TestStreamQueryXLSXNumericTypes(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer sdb.Close()

	if err := InitSQLite(sdb); err != nil {
		t.Fatalf("failed to init sqlite: %v", err)
	}

	db, err := sqlx.Open("duckdb", "")
	if err != nil {
		t.Fatalf("failed to open duckdb: %v", err)
	}
	defer db.Close()

	if _, err := initDuckDB(db); err != nil {
		t.Fatalf("failed to init duckdb: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := &App{
		Sqlite: sdb,
		DuckDB: db,
		Logger: logger,
	}

	content := `SELECT 'T'::LABEL;
SELECT category, count(*) AS n, sum(qty) AS total_qty, sum(price) AS revenue
FROM (VALUES ('a', 2, 10.50::DECIMAL(10,2)), ('a', 3, 4.25::DECIMAL(10,2)), ('b', 1, 7.00::DECIMAL(10,2))) t(category, qty, price)
GROUP BY ALL ORDER BY ALL;`

	_, err = sdb.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at, visibility)
		VALUES (?, ?, ?, ?, datetime('now'), datetime('now'), ?)`,
		"xlsx-dash", "dashboard", "XLSX Test", content, "public")
	if err != nil {
		t.Fatalf("failed to insert dashboard: %v", err)
	}

	buf := &bytes.Buffer{}
	err = StreamQueryXLSX(app, context.Background(), "xlsx-dash", url.Values{}, -1, nil, buf)
	if err != nil {
		t.Fatalf("StreamQueryXLSX failed: %v", err)
	}

	rawXLSX := buf.Bytes()
	xlsx, err := excelize.OpenReader(bytes.NewReader(rawXLSX))
	if err != nil {
		t.Fatalf("failed to open generated xlsx: %v", err)
	}
	defer xlsx.Close()

	// Check cell types and values for row 2 ('a', 2, 5, 14.75) and row 3 ('b', 1, 1, 7)
	type expectedCell struct {
		cell     string
		wantVal  string
		wantType excelize.CellType
	}
	expected := []expectedCell{
		{cell: "A2", wantVal: "a", wantType: excelize.CellTypeInlineString},
		{cell: "B2", wantVal: "2", wantType: excelize.CellTypeUnset}, // numbers in Excel have unset or number cell type
		{cell: "C2", wantVal: "5", wantType: excelize.CellTypeUnset},
		{cell: "D2", wantVal: "14.75", wantType: excelize.CellTypeUnset},
		{cell: "A3", wantVal: "b", wantType: excelize.CellTypeInlineString},
		{cell: "B3", wantVal: "1", wantType: excelize.CellTypeUnset},
		{cell: "C3", wantVal: "1", wantType: excelize.CellTypeUnset},
		{cell: "D3", wantVal: "7", wantType: excelize.CellTypeUnset},
	}

	for _, exp := range expected {
		ct, err := xlsx.GetCellType("Sheet1", exp.cell)
		if err != nil {
			t.Fatalf("GetCellType(%s) failed: %v", exp.cell, err)
		}
		if ct != exp.wantType {
			t.Errorf("cell %s type = %v, want %v", exp.cell, ct, exp.wantType)
		}
		val, err := xlsx.GetCellValue("Sheet1", exp.cell)
		if err != nil {
			t.Fatalf("GetCellValue(%s) failed: %v", exp.cell, err)
		}
		if val != exp.wantVal {
			t.Errorf("cell %s value = %q, want %q", exp.cell, val, exp.wantVal)
		}
	}

	// Verify autoFilter was serialized into Sheet1 XML (must be configured before StreamWriter.Flush)
	zr, err := zip.NewReader(bytes.NewReader(rawXLSX), int64(len(rawXLSX)))
	if err != nil {
		t.Fatalf("failed to open xlsx as zip: %v", err)
	}
	foundAutoFilter := false
	for _, f := range zr.File {
		if f.Name == "xl/worksheets/sheet1.xml" {
			rc, err := f.Open()
			if err != nil {
				t.Fatalf("failed to open sheet1.xml: %v", err)
			}
			xmlBytes, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				t.Fatalf("failed to read sheet1.xml: %v", err)
			}
			if strings.Contains(string(xmlBytes), "<autoFilter") {
				foundAutoFilter = true
			}
		}
	}
	if !foundAutoFilter {
		t.Errorf("expected <autoFilter> element in xl/worksheets/sheet1.xml")
	}
}

func TestStreamQueryCSVInTab(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer sdb.Close()

	if err := InitSQLite(sdb); err != nil {
		t.Fatalf("failed to init sqlite: %v", err)
	}

	db, err := sqlx.Open("duckdb", "")
	if err != nil {
		t.Fatalf("failed to open duckdb: %v", err)
	}
	defer db.Close()

	if _, err := initDuckDB(db); err != nil {
		t.Fatalf("failed to init duckdb: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := &App{
		Sqlite: sdb,
		DuckDB: db,
		Logger: logger,
	}

	content := `SELECT 'Tab 1'::TAB;
CREATE TEMP TABLE tab_tmp AS (SELECT 'from_tab_1' AS src);
SELECT 'tab1'::DOWNLOAD_CSV AS "CSV";
SELECT src, getvariable('current_tab') AS tab FROM tab_tmp;

SELECT 'Tab 2'::TAB;
CREATE TEMP TABLE tab_tmp AS (SELECT 'from_tab_2' AS src);
SELECT 'tab2'::DOWNLOAD_CSV AS "CSV";
SELECT src, getvariable('current_tab') AS tab FROM tab_tmp;`

	_, err = sdb.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at, visibility)
		VALUES (?, ?, ?, ?, datetime('now'), datetime('now'), ?)`,
		"tab-csv-dash", "dashboard", "Tab CSV Test", content, "public")
	if err != nil {
		t.Fatalf("failed to insert dashboard: %v", err)
	}

	// Stream Tab 2 CSV (query index 7): skips Tab 1's tab_tmp, sets current_tab='Tab 2'
	buf := &bytes.Buffer{}
	err = StreamQueryCSV(app, context.Background(), "tab-csv-dash", url.Values{"current_tab": []string{"Tab 2"}}, 7, nil, buf)
	if err != nil {
		t.Fatalf("StreamQueryCSV failed: %v", err)
	}
	got := strings.TrimSpace(buf.String())
	want := "src,tab\nfrom_tab_2,Tab 2"
	if got != want {
		t.Errorf("CSV output mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestStreamQueryTabsSecurity(t *testing.T) {
	sdb, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer sdb.Close()
	if err := InitSQLite(sdb); err != nil {
		t.Fatalf("failed to init sqlite: %v", err)
	}

	db, err := sqlx.Open("duckdb", "")
	if err != nil {
		t.Fatalf("failed to open duckdb: %v", err)
	}
	defer db.Close()
	if _, err := initDuckDB(db); err != nil {
		t.Fatalf("failed to init duckdb: %v", err)
	}

	app := &App{
		Sqlite: sdb,
		DuckDB: db,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx := context.Background()

	insertDash := func(id, content string) {
		t.Helper()
		_, err := sdb.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at, visibility)
			VALUES (?, ?, ?, ?, datetime('now'), datetime('now'), ?)`,
			id, "dashboard", id, content, "public")
		if err != nil {
			t.Fatalf("failed to insert dashboard %s: %v", id, err)
		}
	}

	t.Run("SR-01: reject CSV/JSON/XLSX download of inactive conditional tab", func(t *testing.T) {
		insertDash("sr01-cond", `
			SELECT 'Admin'::TAB AS view WHERE getvariable('role') = 'admin';
			SELECT 'SECRET_ALL_TENANTS_ROW' AS secret_data;
			SELECT 'Customer'::TAB AS view;
			SELECT 'PUBLIC_ROW' AS public_data;
		`)

		for _, tc := range []struct {
			name string
			fn   func(buf *bytes.Buffer) error
		}{
			{"CSV", func(buf *bytes.Buffer) error {
				return StreamQueryCSV(app, ctx, "sr01-cond", url.Values{}, 1, map[string]any{"role": "customer"}, buf)
			}},
			{"JSON", func(buf *bytes.Buffer) error {
				return StreamQueryJSON(app, ctx, "sr01-cond", url.Values{}, 1, map[string]any{"role": "customer"}, buf)
			}},
			{"XLSX", func(buf *bytes.Buffer) error {
				return StreamQueryXLSX(app, ctx, "sr01-cond", url.Values{}, 1, map[string]any{"role": "customer"}, buf)
			}},
		} {
			buf := &bytes.Buffer{}
			err := tc.fn(buf)
			if err == nil {
				t.Errorf("%s: expected error downloading inactive conditional tab, got nil (output: %q)", tc.name, buf.String())
			}
			if strings.Contains(buf.String(), "SECRET_ALL_TENANTS_ROW") {
				t.Errorf("%s: leaked secret data in output", tc.name)
			}
		}

		// Authorized admin can download query 1
		buf := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "sr01-cond", url.Values{"view": []string{"Admin"}}, 1, map[string]any{"role": "admin"}, buf); err != nil {
			t.Fatalf("admin StreamQueryCSV failed: %v", err)
		}
		if !strings.Contains(buf.String(), "SECRET_ALL_TENANTS_ROW") {
			t.Errorf("expected admin data, got %q", buf.String())
		}
	})

	t.Run("SR-01: reject download of Tab 1 when Tab 2 is selected (no truncation fallback)", func(t *testing.T) {
		insertDash("sr01-inactive-tab1", `
			SELECT 'Tab 1'::TAB;
			SELECT 'TAB1_DATA' AS d;
			SELECT 'Tab 2'::TAB;
			SELECT 'TAB2_DATA' AS d;
		`)

		buf := &bytes.Buffer{}
		err := StreamQueryCSV(app, ctx, "sr01-inactive-tab1", url.Values{"current_tab": []string{"Tab 2"}}, 1, nil, buf)
		if err == nil {
			t.Fatalf("expected error downloading Tab 1 while Tab 2 is active, got output: %q", buf.String())
		}
	})

	t.Run("SR-01: reject download of query inside hidden SECTION WHERE FALSE", func(t *testing.T) {
		insertDash("sr01-hidden-sec", `
			SELECT 'Hidden'::SECTION WHERE FALSE;
			SELECT 'HIDDEN_SECRET' AS d;
		`)

		buf := &bytes.Buffer{}
		err := StreamQueryCSV(app, ctx, "sr01-hidden-sec", url.Values{}, 1, nil, buf)
		if err == nil {
			t.Fatalf("expected error downloading hidden section query, got output: %q", buf.String())
		}
	})

	t.Run("SR-01: query_id=-1 resolves only within active tab and rejects when no tab active", func(t *testing.T) {
		insertDash("sr01-auto-id", `
			SELECT 'Admin'::TAB AS view;
			SELECT 'admin_export'::DOWNLOAD_CSV AS CSV;
			SELECT 'ADMIN_SECRET' AS v;
			SELECT 'Public'::TAB AS view;
			SELECT 'public_export'::DOWNLOAD_CSV AS CSV;
			SELECT 'PUBLIC_VAL' AS v;
		`)

		// Active tab = Public -> auto-resolves to Public's query
		buf := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "sr01-auto-id", url.Values{"view": []string{"Public"}}, -1, nil, buf); err != nil {
			t.Fatalf("expected Public auto-resolution to succeed, got: %v", err)
		}
		if !strings.Contains(buf.String(), "PUBLIC_VAL") || strings.Contains(buf.String(), "ADMIN_SECRET") {
			t.Errorf("unexpected output: %q", buf.String())
		}

		// JWT mismatch -> no tab active -> query_id=-1 must reject
		bufMismatch := &bytes.Buffer{}
		err := StreamQueryCSV(app, ctx, "sr01-auto-id", url.Values{}, -1, map[string]any{"view": "None"}, bufMismatch)
		if err == nil {
			t.Fatalf("expected error when JWT matches no tab, got output: %q", bufMismatch.String())
		}
	})

	t.Run("SR-04a: DOWNLOAD_PDF immediately before TAB does not skip TAB in StreamQueryCSV", func(t *testing.T) {
		insertDash("sr04a-pdf-tab", `
			SELECT 'Report'::DOWNLOAD_PDF AS PDF;
			SELECT 'Tab 1'::TAB;
			SELECT 't1' AS v;
			SELECT 'Tab 2'::TAB;
			SELECT 't2' AS v, getvariable('current_tab') AS tab;
		`)

		buf := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "sr04a-pdf-tab", url.Values{"current_tab": []string{"Tab 2"}}, 4, nil, buf); err != nil {
			t.Fatalf("StreamQueryCSV after DOWNLOAD_PDF failed: %v", err)
		}
		got := strings.TrimSpace(buf.String())
		want := "v,tab\nt2,Tab 2"
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("Fallback replay works in StreamQueryCSV for invalid URL tab param", func(t *testing.T) {
		insertDash("tab-fallback-csv", `
			SELECT 'Tab 1'::TAB;
			CREATE TEMP TABLE t1_data AS (SELECT 'from_fallback' AS src);
			SELECT src, getvariable('current_tab') AS tab FROM t1_data;
			SELECT 'Tab 2'::TAB;
			SELECT 't2' AS src;
		`)

		buf := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "tab-fallback-csv", url.Values{"current_tab": []string{"Invalid"}}, 2, nil, buf); err != nil {
			t.Fatalf("StreamQueryCSV fallback replay failed: %v", err)
		}
		got := strings.TrimSpace(buf.String())
		want := "src,tab\nfrom_fallback,Tab 1"
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}

func TestClassifySQLCustomTypes(t *testing.T) {
	varOrControlTrue := []string{
		"SELECT 'a'::DROPDOWN AS v",
		`SELECT 'a'::"DROPDOWN" AS v`,
		"SELECT 'a'::main.DROPDOWN AS v",
		`SELECT 'Hidden'::"my-db".main.SECTION WHERE FALSE`,
		"SELECT SECTION 'Hidden' WHERE FALSE",
		"SELECT TAB 'Admin' AS view WHERE getvariable('role') = 'admin'",
		"SELECT DROPDOWN 'a' AS v",
		"SELECT CAST('a' AS DROPDOWN_MULTI) AS v",
		`SELECT TRY_CAST('2026-01-01' AS "DATEPICKER") AS d`,
		"SELECT '2026-01-01'::DATE::DATEPICKER_FROM AS f, '2026-01-02'::DATE::DATEPICKER_TO AS t",
		"SELECT 'Hint'::INPUT AS q",
		"SELECT ''::TAB_END",
		`SELECT 'a'::UNION("dropdown_varchar" VARCHAR) AS v`,
		`SELECT CAST('a' AS UNION("dropdown_varchar" VARCHAR)) AS v`,
		`SELECT CAST(['Hidden'] AS SECTION[])[1] WHERE FALSE`,
		`SELECT ({'s': 'Hidden'}::STRUCT(s SECTION)).s WHERE FALSE`,
		`SELECT ({'s': 'Hidden'}::STRUCT(s UNION("section_varchar" VARCHAR))).s WHERE FALSE`,
		`SELECT (MAP {'k': 'Hidden'}::MAP(VARCHAR, SECTION))['k'] WHERE FALSE`,
		`SELECT union_value(section_varchar := 'Hidden') WHERE FALSE`,
		`WITH cte AS (SELECT 'a'::DROPDOWN AS v) SELECT * FROM cte`,
	}
	for _, q := range varOrControlTrue {
		info := classifySQLCustomTypes(q)
		if !info.parsedOK || !info.hasVarOrControl {
			t.Errorf("expected classifySQLCustomTypes(%q) parsedOK=true, hasVarOrControl=true; got %+v", q, info)
		}
	}

	varOrControlFalse := []string{
		"SELECT 1 AS result",
		"SELECT 'Title'::LABEL",
		"SELECT x::XAXIS, y::LINECHART FROM huge_table",
		"SELECT '::DROPDOWN' AS literal_text",
		"SELECT $$::DROPDOWN$$ AS dollar_literal",
		`SELECT E'\'::DROPDOWN' AS esc_literal`,
		"SELECT 1 /* ::DROPDOWN */ -- ::SECTION",
		`SELECT 1 AS "foo::DROPDOWN"`,
		`WITH t AS (SELECT CAST(1 AS INT), 2 AS section) SELECT * FROM t`,
		"SELECT dropdown, input, section, tab FROM some_table",
		"SELECT 1 UNION (SELECT 2)",
		"SELECT 'export'::DOWNLOAD_CSV AS CSV",
		"SELECT 'report'::DOWNLOAD_PDF AS PDF",
	}
	for _, q := range varOrControlFalse {
		info := classifySQLCustomTypes(q)
		if !info.parsedOK || info.hasVarOrControl {
			t.Errorf("expected classifySQLCustomTypes(%q) parsedOK=true, hasVarOrControl=false; got %+v", q, info)
		}
	}

	for _, q := range []string{
		"SELECT 'export'::DOWNLOAD_CSV AS CSV",
		"SELECT DOWNLOAD_CSV 'export' AS CSV",
		`SELECT CAST('export' AS "DOWNLOAD_XLSX")`,
		`SELECT 'export'::UNION("download_json_varchar" VARCHAR)`,
	} {
		info := classifySQLCustomTypes(q)
		if !info.parsedOK || !info.hasDataDownload {
			t.Errorf("expected classifySQLCustomTypes(%q) hasDataDownload=true; got %+v", q, info)
		}
	}

	pdfInfo := classifySQLCustomTypes("SELECT DOWNLOAD_PDF 'report' AS PDF")
	if !pdfInfo.parsedOK || !pdfInfo.hasPDFDownload || pdfInfo.hasDataDownload {
		t.Errorf("expected DOWNLOAD_PDF to set hasPDFDownload only; got %+v", pdfInfo)
	}

	// Non-SELECT statements and dynamic type-parsing functions must fail closed (parsedOK=false)
	for _, q := range []string{
		"PIVOT (SELECT 1 AS a, 2 AS b) ON a USING sum(b)",
		`SELECT from_json('{"section_varchar": "Hidden"}', '"SECTION"') WHERE FALSE`,
		`SELECT json_transform('{"section_varchar": "Hidden"}', '"SECTION"') WHERE FALSE`,
		`SELECT * FROM read_csv('file.csv', columns={'s': 'SECTION'})`,
		`SELECT * FROM read_csv('file.csv', columns := {'s': 'SECTION'})`,
		`SELECT * FROM read_json_auto('file.json', columns={'s': 'SECTION'})`,
	} {
		if info := classifySQLCustomTypes(q); info.parsedOK {
			t.Errorf("expected %q to fail closed (parsedOK=false), got %+v", q, info)
		}
	}
}

func TestDownloadSkipsNonVariableQueriesAndDownloadDef(t *testing.T) {
	newTestApp := func(t *testing.T) (*App, *sqlx.DB, func(id, content string)) {
		t.Helper()
		sdb, err := sqlx.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatalf("failed to open sqlite: %v", err)
		}
		t.Cleanup(func() { _ = sdb.Close() })
		if err := InitSQLite(sdb); err != nil {
			t.Fatalf("failed to init sqlite: %v", err)
		}
		db, err := sqlx.Open("duckdb", "")
		if err != nil {
			t.Fatalf("failed to open duckdb: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if _, err := initDuckDB(db); err != nil {
			t.Fatalf("failed to init duckdb: %v", err)
		}
		app := &App{
			Sqlite: sdb,
			DuckDB: db,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		insertDash := func(id, content string) {
			t.Helper()
			_, err := sdb.Exec(`INSERT INTO apps (id, type, name, content, created_at, updated_at, visibility)
				VALUES (?, ?, ?, ?, datetime('now'), datetime('now'), ?)`,
				id, "dashboard", id, content, "public")
			if err != nil {
				t.Fatalf("failed to insert dashboard %s: %v", id, err)
			}
		}
		return app, db, insertDash
	}

	ctx := context.Background()

	t.Run("getVarPrefix skips non-variable queries, DOWNLOAD_PDF, and trailing download definition", func(t *testing.T) {
		app, db, _ := newTestApp(t)
		conn, err := db.Connx(ctx)
		if err != nil {
			t.Fatalf("failed to get conn: %v", err)
		}
		defer conn.Close()

		sqls := []string{
			"SET VARIABLE pick = 'b';",
			"SELECT (SELECT name FROM nonexistent_pdf_table)::DOWNLOAD_PDF AS PDF;",
			"SELECT 'a'::DROPDOWN AS pick UNION ALL SELECT 'b';",
			"SELECT '2026-01-15'::DATE::DATEPICKER AS dt;",
			"SELECT 'hint'::INPUT AS search;",
			"CREATE TEMP TABLE prep_tbl AS SELECT 42 AS n;",
			"SELECT 'Title'::LABEL;",
			"SELECT * FROM nonexistent_chart_table;",
			"SELECT x::XAXIS, y::LINECHART FROM nonexistent_linechart_table;",
			"SELECT (SELECT name FROM nonexistent_download_def_table)::DOWNLOAD_CSV AS CSV;",
		}

		varPrefix, _, err := getVarPrefix(app, conn, ctx, sqls, url.Values{"search": []string{"abc"}}, nil)
		if err != nil {
			t.Fatalf("getVarPrefix failed: %v", err)
		}
		if !strings.Contains(varPrefix, `SET VARIABLE "pick" = 'b';`) {
			t.Errorf("expected pick='b' in varPrefix, got: %q", varPrefix)
		}
		if !strings.Contains(varPrefix, `SET VARIABLE "dt" = DATE '2026-01-15';`) {
			t.Errorf("expected dt in varPrefix, got: %q", varPrefix)
		}
		if !strings.Contains(varPrefix, `SET VARIABLE "search" = 'abc';`) {
			t.Errorf("expected search='abc' in varPrefix, got: %q", varPrefix)
		}
		var n int
		if err := conn.GetContext(ctx, &n, "SELECT n FROM prep_tbl"); err != nil || n != 42 {
			t.Errorf("expected temp table prep_tbl to be created with n=42, got n=%d err=%v", n, err)
		}
	})

	t.Run("StreamQuery CSV/JSON/XLSX with explicit query_id skip charts, download def, and trailing queries", func(t *testing.T) {
		app, _, insertDash := newTestApp(t)
		insertDash("skip-non-vars", `
			SET VARIABLE pick = 'second';
			SELECT 'first'::DROPDOWN AS pick UNION ALL SELECT 'second';
			CREATE OR REPLACE TEMP TABLE dl_src AS SELECT 7 AS num;
			SELECT 'Big Chart'::LABEL;
			SELECT * FROM nonexistent_chart_before_download;
			SELECT (SELECT name FROM nonexistent_download_def)::DOWNLOAD_CSV AS CSV;
			SELECT num, getvariable('pick') AS picked FROM dl_src;
			SELECT INVALID SYNTAX AFTER DOWNLOAD;
		`)

		bufCSV := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "skip-non-vars", url.Values{}, 6, nil, bufCSV); err != nil {
			t.Fatalf("StreamQueryCSV failed: %v", err)
		}
		if got := strings.TrimSpace(bufCSV.String()); got != "num,picked\n7,second" {
			t.Errorf("CSV got %q", got)
		}

		bufJSON := &bytes.Buffer{}
		if err := StreamQueryJSON(app, ctx, "skip-non-vars", url.Values{}, 6, nil, bufJSON); err != nil {
			t.Fatalf("StreamQueryJSON failed: %v", err)
		}
		if !strings.Contains(bufJSON.String(), `"picked":"second"`) {
			t.Errorf("JSON got %q", bufJSON.String())
		}

		bufXLSX := &bytes.Buffer{}
		if err := StreamQueryXLSX(app, ctx, "skip-non-vars", url.Values{}, 6, nil, bufXLSX); err != nil {
			t.Fatalf("StreamQueryXLSX failed: %v", err)
		}
		if bufXLSX.Len() == 0 {
			t.Errorf("expected non-empty XLSX output")
		}
	})

	t.Run("StreamQueryCSV with query_id=-1 skips unrelated charts when DOWNLOAD_CSV is present", func(t *testing.T) {
		app, _, insertDash := newTestApp(t)
		insertDash("skip-non-vars-auto", `
			SELECT 'bar'::DROPDOWN AS my_var;
			SELECT * FROM nonexistent_chart_before;
			SELECT 'export'::DOWNLOAD_CSV AS CSV;
			SELECT getvariable('my_var') AS val;
			SELECT * FROM nonexistent_chart_after;
		`)

		buf := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "skip-non-vars-auto", url.Values{}, -1, nil, buf); err != nil {
			t.Fatalf("StreamQueryCSV auto-discovery failed: %v", err)
		}
		if got := strings.TrimSpace(buf.String()); got != "val\nbar" {
			t.Errorf("got %q, want %q", got, "val\nbar")
		}
	})

	t.Run("query_id=-1 detects multi-row DROPDOWN row 2+ and falls back when DOWNLOAD_CSV is only in inactive tab", func(t *testing.T) {
		app, _, insertDash := newTestApp(t)
		insertDash("auto-multi-row-dd", `
			SELECT 'opt1'::DROPDOWN AS mode UNION ALL SELECT 'opt2';
			SELECT 'Tab A'::TAB AS view WHERE getvariable('mode') = 'opt1';
			SELECT 'exp'::DOWNLOAD_CSV AS CSV;
			SELECT 'from_a' AS v;
			SELECT 'Tab B'::TAB AS view;
			SELECT 'from_b' AS v, getvariable('mode') AS m;
		`)

		buf := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "auto-multi-row-dd", url.Values{"mode": []string{"opt2"}}, -1, nil, buf); err != nil {
			t.Fatalf("StreamQueryCSV failed: %v", err)
		}
		if got := strings.TrimSpace(buf.String()); got != "v,m\nfrom_b,opt2" {
			t.Errorf("got %q, want %q", got, "v,m\nfrom_b,opt2")
		}
	})

	t.Run("query_id=-1 rejects ambiguous downloads including typed literal DOWNLOAD_CSV", func(t *testing.T) {
		app, _, insertDash := newTestApp(t)
		insertDash("ambiguous-typed-dl", `
			SELECT 'exp1'::DOWNLOAD_CSV AS CSV;
			SELECT 1 AS a;
			SELECT DOWNLOAD_CSV 'exp2' AS CSV;
			SELECT 2 AS b;
		`)

		buf := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "ambiguous-typed-dl", url.Values{}, -1, nil, buf); err == nil {
			t.Fatalf("expected ambiguity error for two DOWNLOAD_CSV definitions, got output: %q", buf.String())
		}
	})

	t.Run("SR-01: typed literals and compound casts for SECTION and TAB are not skipped", func(t *testing.T) {
		app, _, insertDash := newTestApp(t)
		cases := []struct {
			id      string
			content string
			queryID int
			vars    map[string]any
		}{
			{
				id:      "sr01-typed-literal-section",
				content: "SELECT SECTION 'Hidden' WHERE FALSE;\nSELECT 'SECRET' AS d;",
				queryID: 1,
			},
			{
				id:      "sr01-array-cast-section",
				content: "SELECT CAST(['Hidden'] AS SECTION[])[1] WHERE FALSE;\nSELECT 'SECRET' AS d;",
				queryID: 1,
			},
			{
				id:      "sr01-struct-cast-section",
				content: "SELECT ({'s': 'Hidden'}::STRUCT(s SECTION)).s WHERE FALSE;\nSELECT 'SECRET' AS d;",
				queryID: 1,
			},
			{
				id:      "sr01-struct-union-cast-section",
				content: `SELECT ({'s': 'Hidden'}::STRUCT(s UNION("section_varchar" VARCHAR))).s WHERE FALSE;` + "\nSELECT 'SECRET' AS d;",
				queryID: 1,
			},
			{
				id:      "sr01-union-value-section",
				content: "SELECT union_value(section_varchar := 'Hidden') WHERE FALSE;\nSELECT 'SECRET' AS d;",
				queryID: 1,
			},
			{
				id: "sr01-typed-literal-tab",
				content: `
					SELECT TAB 'Admin' AS view WHERE getvariable('role') = 'admin';
					SELECT 'SECRET' AS d;
					SELECT 'Customer'::TAB AS view;
					SELECT 'PUBLIC' AS d;
				`,
				queryID: 1,
				vars:    map[string]any{"role": "customer"},
			},
			{
				id:      "sr01-set-variable-section",
				content: "SET VARIABLE my_sec = SECTION 'Hidden';\nSELECT getvariable('my_sec') WHERE FALSE;\nSELECT 'SECRET' AS d;",
				queryID: 2,
			},
			{
				id:      "sr01-explain-analyze-temp-view",
				content: "EXPLAIN ANALYZE CREATE TEMP VIEW my_sec AS SELECT 'Hidden'::SECTION WHERE FALSE;\nSELECT * FROM my_sec;\nSELECT 'SECRET' AS d;",
				queryID: 2,
			},
			{
				id:      "sr01-from-json-section",
				content: `SELECT from_json('{"section_varchar": "Hidden"}', '"SECTION"') WHERE FALSE;` + "\nSELECT 'SECRET' AS d;",
				queryID: 1,
			},
			{
				id:      "sr01-json-transform-section",
				content: `SELECT json_transform('{"section_varchar": "Hidden"}', '"' || 'SEC' || 'TION"') WHERE FALSE;` + "\nSELECT 'SECRET' AS d;",
				queryID: 1,
			},
			{
				id:      "sr01-macro-default-param-section",
				content: "CREATE TEMP MACRO sneaky(x := 'Hidden'::UNION(section_varchar VARCHAR)) AS x;\nSELECT sneaky() WHERE FALSE;\nSELECT 'SECRET' AS d;",
				queryID: 2,
			},
			{
				id:      "sr01-macro-typed-param-section",
				content: "CREATE TEMP MACRO typed_m(x SECTION) AS x;\nSELECT typed_m('Hidden') WHERE FALSE;\nSELECT 'SECRET' AS d;",
				queryID: 2,
			},
			{
				id:      "sr01-temp-boxplot-shadow-macro",
				content: "CREATE OR REPLACE TEMP MACRO BOXPLOT(x := 'Hidden'::UNION(section_varchar VARCHAR)) AS x;\nSELECT BOXPLOT() WHERE FALSE;\nSELECT 'SECRET' AS d;",
				queryID: 2,
			},
		}

		for _, tc := range cases {
			t.Run(tc.id, func(t *testing.T) {
				insertDash(tc.id, tc.content)
				buf := &bytes.Buffer{}
				err := StreamQueryCSV(app, ctx, tc.id, url.Values{}, tc.queryID, tc.vars, buf)
				if err == nil {
					t.Fatalf("%s: expected error downloading hidden/inactive query, got nil (output: %q)", tc.id, buf.String())
				}
				if !strings.Contains(err.Error(), "is not active") {
					t.Errorf("%s: expected 'is not active' error (not SQL/setup error), got: %v", tc.id, err)
				}
				if strings.Contains(buf.String(), "SECRET") {
					t.Errorf("%s: leaked SECRET in output", tc.id)
				}
			})
		}

		if !isEffectiveSideEffect(app, "EXPLAIN (ANALYZE) CREATE TEMP TABLE t AS SELECT 1") {
			t.Errorf("expected isEffectiveSideEffect to unwrap EXPLAIN (ANALYZE) CREATE TEMP TABLE")
		}
	})

	t.Run("SR-01: persistent views, macros, and custom type aliases returning control types are not skipped", func(t *testing.T) {
		t.Run("persistent view hidden section", func(t *testing.T) {
			app, db, insertDash := newTestApp(t)
			if _, err := db.Exec(`CREATE VIEW persistent_hidden_sec AS SELECT 'Hidden'::SECTION WHERE FALSE;`); err != nil {
				t.Fatalf("create view failed: %v", err)
			}
			insertDash("persist-sec", "SELECT * FROM persistent_hidden_sec;\nSELECT 'SECRET' AS d;")
			buf := &bytes.Buffer{}
			if err := StreamQueryCSV(app, ctx, "persist-sec", url.Values{}, 1, nil, buf); err == nil {
				t.Fatalf("expected error downloading query hidden by persistent view, got: %q", buf.String())
			}
		})

		t.Run("persistent macro returning dropdown", func(t *testing.T) {
			app, db, insertDash := newTestApp(t)
			if _, err := db.Exec(`CREATE MACRO make_dd(x) AS x::DROPDOWN;`); err != nil {
				t.Fatalf("create macro failed: %v", err)
			}
			insertDash("persist-macro", "SELECT make_dd('macro_val') AS my_var;\nSELECT getvariable('my_var') AS res;")
			buf := &bytes.Buffer{}
			if err := StreamQueryCSV(app, ctx, "persist-macro", url.Values{}, 1, nil, buf); err != nil {
				t.Fatalf("StreamQueryCSV failed: %v", err)
			}
			if got := strings.TrimSpace(buf.String()); got != "res\nmacro_val" {
				t.Errorf("got %q, want %q", got, "res\nmacro_val")
			}
		})

		t.Run("persistent custom type alias for SECTION", func(t *testing.T) {
			app, db, insertDash := newTestApp(t)
			if _, err := db.Exec(`CREATE TYPE MY_SEC_ALIAS AS UNION("section_varchar" VARCHAR);`); err != nil {
				t.Fatalf("create type failed: %v", err)
			}
			insertDash("persist-type", "SELECT 'Hidden'::MY_SEC_ALIAS WHERE FALSE;\nSELECT 'SECRET' AS d;")
			buf := &bytes.Buffer{}
			if err := StreamQueryCSV(app, ctx, "persist-type", url.Values{}, 1, nil, buf); err == nil {
				t.Fatalf("expected error downloading query hidden by custom type alias, got: %q", buf.String())
			}
		})

		t.Run("shadowed built-in type name in another schema", func(t *testing.T) {
			app, db, insertDash := newTestApp(t)
			if _, err := db.Exec(`CREATE SCHEMA s; CREATE TYPE s.COLOR AS UNION("section_varchar" VARCHAR);`); err != nil {
				t.Fatalf("create schema/type failed: %v", err)
			}
			insertDash("persist-shadow-type", "SELECT 'Hidden'::s.COLOR WHERE FALSE;\nSELECT 'SECRET' AS d;")
			buf := &bytes.Buffer{}
			if err := StreamQueryCSV(app, ctx, "persist-shadow-type", url.Values{}, 1, nil, buf); err == nil {
				t.Fatalf("expected error downloading query hidden by shadowed schema type, got: %q", buf.String())
			}
		})
	})

	t.Run("EXPLAIN ANALYZE CREATE TEMP TABLE is executed before download", func(t *testing.T) {
		app, _, insertDash := newTestApp(t)
		insertDash("explain-temp-tbl", `
			EXPLAIN ANALYZE CREATE TEMP TABLE ea_tbl AS SELECT 99 AS val;
			SELECT * FROM nonexistent_chart_after_explain;
			SELECT val FROM ea_tbl;
		`)
		buf := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "explain-temp-tbl", url.Values{}, 2, nil, buf); err != nil {
			t.Fatalf("StreamQueryCSV failed: %v", err)
		}
		if got := strings.TrimSpace(buf.String()); got != "val\n99" {
			t.Errorf("got %q, want %q", got, "val\n99")
		}
	})

	t.Run("StreamQueryCSV preserves DOWNLOAD_CSV and DOWNLOAD_PDF clearing hidden SECTION", func(t *testing.T) {
		app, _, insertDash := newTestApp(t)
		insertDash("hidden-sec-then-download", `
			SELECT 'Hidden'::SECTION WHERE FALSE;
			SELECT 'export'::DOWNLOAD_CSV AS CSV;
			SELECT 'visible_row' AS v;
		`)
		buf := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "hidden-sec-then-download", url.Values{}, 2, nil, buf); err != nil {
			t.Fatalf("StreamQueryCSV failed: %v", err)
		}
		if got := strings.TrimSpace(buf.String()); got != "v\nvisible_row" {
			t.Errorf("got %q, want %q", got, "v\nvisible_row")
		}

		insertDash("hidden-sec-then-pdf", `
			SELECT 'Hidden'::SECTION WHERE FALSE;
			SELECT 'report'::DOWNLOAD_PDF AS PDF;
			SELECT 'visible_after_pdf' AS v;
		`)
		bufPDF := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "hidden-sec-then-pdf", url.Values{}, 2, nil, bufPDF); err != nil {
			t.Fatalf("StreamQueryCSV after DOWNLOAD_PDF failed: %v", err)
		}
		if got := strings.TrimSpace(bufPDF.String()); got != "v\nvisible_after_pdf" {
			t.Errorf("got %q, want %q", got, "v\nvisible_after_pdf")
		}
	})

	t.Run("StreamQueryCSV handles temp view producing DROPDOWN and hidden SECTION", func(t *testing.T) {
		app, _, insertDash := newTestApp(t)
		insertDash("temp-view-dropdown", `
			CREATE TEMP VIEW my_dd AS SELECT DROPDOWN 'from_view' AS v;
			SELECT * FROM my_dd;
			SELECT getvariable('v') AS res;
		`)
		buf := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "temp-view-dropdown", url.Values{}, 2, nil, buf); err != nil {
			t.Fatalf("StreamQueryCSV with temp view dropdown failed: %v", err)
		}
		if got := strings.TrimSpace(buf.String()); got != "res\nfrom_view" {
			t.Errorf("got %q, want %q", got, "res\nfrom_view")
		}

		insertDash("temp-view-hidden-sec", `
			CREATE TEMP VIEW my_sec AS SELECT SECTION 'Hidden' WHERE FALSE;
			SELECT * FROM my_sec;
			SELECT 'SECRET' AS res;
		`)
		bufHidden := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "temp-view-hidden-sec", url.Values{}, 2, nil, bufHidden); err == nil {
			t.Fatalf("expected error downloading query hidden via temp view section, got: %q", bufHidden.String())
		}
	})

	t.Run("Earlier DOWNLOAD_CSV skips following DROPDOWN and side-effect statements", func(t *testing.T) {
		app, _, insertDash := newTestApp(t)
		insertDash("earlier-download-skips-next", `
			SELECT 'first'::DOWNLOAD_CSV AS CSV;
			SELECT 'should_not_be_collected'::DROPDOWN AS leaked_var;
			SELECT 'second'::DOWNLOAD_CSV AS CSV;
			SET VARIABLE skipped_var = 'nope';
			SELECT 'third'::DOWNLOAD_CSV AS CSV;
			SELECT coalesce(getvariable('leaked_var'), 'unset') AS v1, coalesce(getvariable('skipped_var'), 'unset') AS v2;
		`)
		buf := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "earlier-download-skips-next", url.Values{}, 5, nil, buf); err != nil {
			t.Fatalf("StreamQueryCSV failed: %v", err)
		}
		if got := strings.TrimSpace(buf.String()); got != "v1,v2\nunset,unset" {
			t.Errorf("expected leaked_var and skipped_var to be unset, got %q", got)
		}
	})

	t.Run("Tab fallback replay skips unrelated charts and download definition", func(t *testing.T) {
		app, _, insertDash := newTestApp(t)
		insertDash("tab-fallback-skip", `
			SELECT 'Tab 1'::TAB;
			SELECT 'fb_val'::DROPDOWN AS fb_var;
			SELECT * FROM nonexistent_tab1_chart;
			SELECT (SELECT name FROM nonexistent_tab1_dl)::DOWNLOAD_CSV AS CSV;
			SELECT getvariable('fb_var') AS v, getvariable('current_tab') AS tab;
			SELECT 'Tab 2'::TAB;
			SELECT * FROM nonexistent_tab2_chart;
		`)
		buf := &bytes.Buffer{}
		if err := StreamQueryCSV(app, ctx, "tab-fallback-skip", url.Values{"current_tab": []string{"Invalid"}}, 4, nil, buf); err != nil {
			t.Fatalf("StreamQueryCSV fallback replay failed: %v", err)
		}
		if got := strings.TrimSpace(buf.String()); got != "v,tab\nfb_val,Tab 1" {
			t.Errorf("got %q, want %q", got, "v,tab\nfb_val,Tab 1")
		}
	})

	t.Run("Column-name #tag syntax: skips non-variable charts and preserves controls/downloads/views (with NoTypeTagSyntax)", func(t *testing.T) {
		t.Run("skips unrelated #barchart and #download.pdf while collecting #dropdown/#datepicker/#input/#tab", func(t *testing.T) {
			app, _, insertDash := newTestApp(t)
			app.NoTypeTagSyntax = true
			insertDash("tag-skip-basic", `
				SELECT 'Tab A' AS "#tab:view";
				SELECT 'Electronics' AS "#dropdown:cat";
				SELECT '2025-05-01'::DATE AS "#datepicker:d";
				SELECT 'search_init' AS "#input:q";
				SELECT x AS "#xaxis", y AS "#barchart" FROM nonexistent_chart_table;
				SELECT 'pdf-report' AS "#download.pdf:PDF";
				SELECT 'export' AS "#download.csv:CSV";
				SELECT getvariable('view') AS view, getvariable('cat') AS cat, getvariable('d')::VARCHAR AS d, getvariable('q') AS q;
				SELECT 'Tab B' AS "#tab:view";
				SELECT * FROM nonexistent_tab_b_table;
			`)

			// Explicit query_id skips #barchart, #download.pdf, and #download.csv def
			params := url.Values{"q": []string{"search_val"}}
			buf := &bytes.Buffer{}
			if err := StreamQueryCSV(app, ctx, "tag-skip-basic", params, 7, nil, buf); err != nil {
				t.Fatalf("StreamQueryCSV explicit query_id failed: %v", err)
			}
			want := "view,cat,d,q\nTab A,Electronics,2025-05-01,search_val"
			if got := strings.TrimSpace(buf.String()); got != want {
				t.Errorf("got %q, want %q", got, want)
			}

			// query_id=-1 discovers #download.csv target while skipping #barchart
			bufAuto := &bytes.Buffer{}
			if err := StreamQueryCSV(app, ctx, "tag-skip-basic", params, -1, nil, bufAuto); err != nil {
				t.Fatalf("StreamQueryCSV query_id=-1 failed: %v", err)
			}
			if got := strings.TrimSpace(bufAuto.String()); got != want {
				t.Errorf("query_id=-1 got %q, want %q", got, want)
			}
		})

		t.Run("hidden #section and views with #section/#dropdown column names are not skipped", func(t *testing.T) {
			app, db, insertDash := newTestApp(t)
			app.NoTypeTagSyntax = true

			// Direct hidden #section
			insertDash("tag-hidden-sec", `
				SELECT 'Hidden' AS "#section" WHERE FALSE;
				SELECT 'SECRET' AS d;
			`)
			buf := &bytes.Buffer{}
			if err := StreamQueryCSV(app, ctx, "tag-hidden-sec", url.Values{}, 1, nil, buf); err == nil || !strings.Contains(err.Error(), "is not active") {
				t.Fatalf("expected 'is not active' error for hidden #section, got err=%v output=%q", err, buf.String())
			}

			// #download.csv clears hidden #section
			insertDash("tag-hidden-sec-cleared-by-dl", `
				SELECT 'Hidden' AS "#section" WHERE FALSE;
				SELECT 'export' AS "#download.csv:CSV";
				SELECT 'visible' AS v;
			`)
			bufClear := &bytes.Buffer{}
			if err := StreamQueryCSV(app, ctx, "tag-hidden-sec-cleared-by-dl", url.Values{}, 2, nil, bufClear); err != nil {
				t.Fatalf("expected #download.csv to clear hidden #section, got: %v", err)
			}
			if got := strings.TrimSpace(bufClear.String()); got != "v\nvisible" {
				t.Errorf("got %q, want %q", got, "v\nvisible")
			}

			// Persistent view returning #section column name is caught by hasCatalogControlObjects
			if _, err := db.Exec(`CREATE VIEW v_tag_hidden_sec AS SELECT 'Hidden' AS "#section" WHERE FALSE;`); err != nil {
				t.Fatalf("create view failed: %v", err)
			}
			insertDash("tag-view-hidden-sec", "SELECT * FROM v_tag_hidden_sec;\nSELECT 'SECRET' AS d;")
			bufViewSec := &bytes.Buffer{}
			if err := StreamQueryCSV(app, ctx, "tag-view-hidden-sec", url.Values{}, 1, nil, bufViewSec); err == nil || !strings.Contains(err.Error(), "is not active") {
				t.Fatalf("expected 'is not active' error for view hidden #section, got err=%v output=%q", err, bufViewSec.String())
			}

			// Temp view returning #dropdown:v column name is not skipped
			insertDash("tag-temp-view-dd", `
				CREATE TEMP VIEW v_tag_dd AS SELECT 'from_tag_view' AS "#dropdown:tv";
				SELECT * FROM v_tag_dd;
				SELECT getvariable('tv') AS res;
			`)
			bufViewDD := &bytes.Buffer{}
			if err := StreamQueryCSV(app, ctx, "tag-temp-view-dd", url.Values{}, 2, nil, bufViewDD); err != nil {
				t.Fatalf("temp view #dropdown failed: %v", err)
			}
			if got := strings.TrimSpace(bufViewDD.String()); got != "res\nfrom_tag_view" {
				t.Errorf("got %q, want %q", got, "res\nfrom_tag_view")
			}
		})

		t.Run("CTE column aliases, VALUES aliases, and STAR RENAME with #tag are not skipped", func(t *testing.T) {
			app, _, insertDash := newTestApp(t)
			app.NoTypeTagSyntax = true

			insertDash("tag-cte-rename-dd", `
				WITH cte("#dropdown:cvar") AS (SELECT 'from_cte') SELECT * FROM cte;
				SELECT * RENAME (x AS "#dropdown:rvar") FROM (SELECT 'from_rename' AS x);
				SELECT * FROM (VALUES ('from_values')) AS t("#dropdown:vvar");
				SELECT getvariable('cvar') AS c, getvariable('rvar') AS r, getvariable('vvar') AS v;
			`)
			buf := &bytes.Buffer{}
			if err := StreamQueryCSV(app, ctx, "tag-cte-rename-dd", url.Values{}, 3, nil, buf); err != nil {
				t.Fatalf("StreamQueryCSV failed: %v", err)
			}
			if got := strings.TrimSpace(buf.String()); got != "c,r,v\nfrom_cte,from_rename,from_values" {
				t.Errorf("got %q, want %q", got, "c,r,v\nfrom_cte,from_rename,from_values")
			}
		})

		t.Run("duplicate unnamed #tag aliases are preserved by bounded query wrapper", func(t *testing.T) {
			app, _, _ := newTestApp(t)
			app.NoTypeTagSyntax = true

			res, err := QueryDashboard(app, ctx, DashboardQuery{
				ID:      "dup-percent-bounded",
				Content: `SELECT 0.15 AS "#percent", 0.25 AS "#percent";`,
			}, nil, nil)
			if err != nil {
				t.Fatalf("QueryDashboard failed: %v", err)
			}
			if len(res.Sections) != 1 || len(res.Sections[0].Queries) != 1 {
				t.Fatalf("expected 1 section and 1 query, got %+v", res.Sections)
			}
			q := res.Sections[0].Queries[0]
			if len(q.Columns) != 2 || q.Columns[0].Type != "percent" || q.Columns[1].Type != "percent" || q.Columns[0].Name != "" || q.Columns[1].Name != "" {
				t.Fatalf("expected both #percent columns to preserve tag without _1 renaming, got %+v", q.Columns)
			}

			// Unaliased COLUMN_REF colliding with explicit #tag alias preserves both
			resColRef, err := QueryDashboard(app, ctx, DashboardQuery{
				ID:      "dup-colref-bounded",
				Content: `SELECT "#percent", 0.5 AS "#percent" FROM (SELECT 0.1 AS "#percent");`,
			}, nil, nil)
			if err != nil {
				t.Fatalf("QueryDashboard colref dup failed: %v", err)
			}
			qColRef := resColRef.Sections[0].Queries[0]
			if len(qColRef.Columns) != 2 || qColRef.Columns[0].Type != "percent" || qColRef.Columns[1].Type != "percent" {
				t.Fatalf("expected both colref and aliased #percent columns to have percent type, got %+v", qColRef.Columns)
			}

			// UNNEST(struct) and nested COLUMNS(*) do not drop columns or mis-align aliases
			resUnnest, err := QueryDashboard(app, ctx, DashboardQuery{
				ID:      "dup-unnest-bounded",
				Content: `SELECT UNNEST({'a': 1, 'b': 2}), 0.1 AS "#percent:P1", 0.2 AS "#percent:P1";`,
			}, nil, nil)
			if err != nil {
				t.Fatalf("QueryDashboard unnest failed: %v", err)
			}
			if gotCols := len(resUnnest.Sections[0].Queries[0].Columns); gotCols != 4 {
				t.Fatalf("expected 4 columns from UNNEST(struct) + 2 cols, got %d", gotCols)
			}

			resCols, err := QueryDashboard(app, ctx, DashboardQuery{
				ID:      "dup-columns-expr-bounded",
				Content: `SELECT SUM(COLUMNS(*)), 0.1 AS "#percent:P1", 0.2 AS "#percent:P1" FROM (SELECT 1 AS a, 2 AS b);`,
			}, nil, nil)
			if err != nil {
				t.Fatalf("QueryDashboard nested COLUMNS(*) failed: %v", err)
			}
			if gotCols := len(resCols.Sections[0].Queries[0].Columns); gotCols != 4 {
				t.Fatalf("expected 4 columns from SUM(COLUMNS(*)) + 2 cols, got %d", gotCols)
			}
		})

		t.Run("security: PIVOT/UNPIVOT, UNNEST(STRUCT), from_json, and COLUMNS regex aliases cannot bypass hidden #section", func(t *testing.T) {
			app, _, insertDash := newTestApp(t)
			app.NoTypeTagSyntax = true

			bypassCases := []struct {
				id      string
				content string
				queryID int
			}{
				{
					id:      "tag-bypass-inline-pivot",
					content: "SELECT * FROM (SELECT '#section' AS k, 'Hidden' AS v) PIVOT (FIRST(v) FOR k IN ('#section')) WHERE FALSE;\nSELECT 'SECRET' AS d;",
					queryID: 1,
				},
				{
					id:      "tag-bypass-unpivot",
					content: "UNPIVOT (SELECT 'Hidden' AS a WHERE FALSE) ON a INTO NAME \"#section\" VALUE \"#subtitle\";\nSELECT 'SECRET' AS d;",
					queryID: 1,
				},
				{
					id:      "tag-bypass-unnest-cast-struct",
					content: "SELECT UNNEST(CAST(ROW('Hidden') AS STRUCT(\"#section\" VARCHAR))) WHERE FALSE;\nSELECT 'SECRET' AS d;",
					queryID: 1,
				},
				{
					id:      "tag-bypass-unnest-from-json",
					content: `SELECT UNNEST(from_json('{"#section":"Hidden"}', '{"#section":"VARCHAR"}')) WHERE FALSE;` + "\nSELECT 'SECRET' AS d;",
					queryID: 1,
				},
				{
					id:      "tag-bypass-unnest-var-struct",
					content: "SET VARIABLE s = {'#section': 'Hidden'};\nSELECT UNNEST(getvariable('s')) WHERE FALSE;\nSELECT 'SECRET' AS d;",
					queryID: 2,
				},
				{
					id:      "tag-bypass-columns-regex-alias",
					content: "SELECT COLUMNS('(.*)') AS '#\\1' FROM (SELECT 'Hidden' AS section) WHERE FALSE;\nSELECT 'SECRET' AS d;",
					queryID: 1,
				},
			}
			for _, tc := range bypassCases {
				t.Run(tc.id, func(t *testing.T) {
					insertDash(tc.id, tc.content)
					buf := &bytes.Buffer{}
					err := StreamQueryCSV(app, ctx, tc.id, url.Values{}, tc.queryID, nil, buf)
					if err == nil || !strings.Contains(err.Error(), "is not active") {
						t.Fatalf("%s: expected 'is not active' error, got err=%v output=%q", tc.id, err, buf.String())
					}
					if strings.Contains(buf.String(), "SECRET") {
						t.Fatalf("%s: leaked SECRET", tc.id)
					}
				})
			}
		})

		t.Run("security: ValidateDashboard redacted mode blocks UNION type exfiltration and from_json oracle", func(t *testing.T) {
			app, db, _ := newTestApp(t)
			const secret = "top_secret_union_leak_42"
			if _, err := db.Exec(`CREATE TABLE sec_union (secret VARCHAR); INSERT INTO sec_union VALUES (?);`, secret); err != nil {
				t.Fatalf("seed secrets failed: %v", err)
			}

			// Phase 1 + StaticOnly: dynamic UNION cast conversion error must not leak secret
			phase1SQL := `
				SET VARIABLE s = (SELECT secret FROM sec_union LIMIT 1);
				SELECT CAST(from_json('{}', to_json('UNION("' || replace(getvariable('s'), '"', '""') || '" INT)')) AS UNION(a VARCHAR));
			`
			for _, opts := range []ValidateOptions{{RedactDataErrors: true}, {RedactDataErrors: true, StaticOnly: true}} {
				err := ValidateDashboard(app, ctx, phase1SQL, opts)
				if err == nil {
					t.Fatalf("expected validation error for opts=%+v", opts)
				}
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("leaked secret in Phase 1 validation error (opts=%+v): %v", opts, err)
				}
			}

			// Post-query unsupported type error must not leak secret
			postQuerySQL := `
				SET VARIABLE s = (SELECT secret FROM sec_union LIMIT 1);
				SELECT from_json('{}', to_json('UNION("' || replace(getvariable('s'), '"', '""') || '" INT)')) AS x;
			`
			if err := ValidateDashboard(app, ctx, postQuerySQL, ValidateOptions{RedactDataErrors: true}); err == nil {
				t.Fatalf("expected post-query unsupported type error")
			} else if strings.Contains(err.Error(), secret) {
				t.Fatalf("leaked secret in post-query unsupported type error: %v", err)
			}

			// No-space typed literal TAB'Admin' and Unicode-space PDF ID bypass hardening
			if !isTabQuery(`SELECT TAB'Admin' AS view;`, true) {
				t.Errorf("expected isTabQuery to match no-space typed literal TAB'Admin'")
			}
			if isTabQuery(`SELECT CAST(1 AS INT), (SELECT 1 FROM t AS tab);`, true) {
				t.Errorf("expected isTabQuery NOT to false-positive across closing ')' of CAST")
			}
			if _, err := extractStaticDownloadPDFID("SELECT 'safe' AS \"#id\", 'PDF' AS \"#download.pdf\" FROM (SELECT 1) t WHERE FALSE\u00A0UNION\u00A0ALL SELECT getvariable('x'), 'PDF'", 0, 2); err == nil {
				t.Errorf("expected extractStaticDownloadPDFID to reject Unicode-space UNION ALL")
			}
		})
	})
}
