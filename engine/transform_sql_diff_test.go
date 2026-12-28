package engine

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// The transform plan has two backends: the Go streaming executor and, for the
// row-wise prefix, generated SQL. A pipeline must produce the same rows
// whichever one the planner picks, or output starts depending on where the
// work happened to run -- the same class of bug as correctness varying with a
// memory threshold.
//
// So every rule is run BOTH ways against a real Postgres and compared. Rules
// the compiler declines are asserted to be declined, which pins the set: a
// rule cannot start being pushed down without a passing comparison here.
//
// Needs a live server, because the divergences at issue are collation, NULL
// handling, and numeric coercion, all of which a fake would define away.
// Point BROKOLI_TEST_POSTGRES_URL at one.

const diffSrcTable = "brokoli_xform_diff"

// diffTableDDL is per-backend only in its type spellings. The DATA is one
// corpus: the same eight rows, chosen for their hostility (case variance,
// numeric-looking text, NULLs, an empty string), land in every backend, so
// no backend gets a fixture that suits it.
var diffTableDDL = map[string]string{
	"postgres": `CREATE TABLE ` + diffSrcTable + ` (
			id bigint, name text, city text, amount numeric, note text, flag boolean
		)`,
	"mysql": `CREATE TABLE ` + diffSrcTable + ` (
			id BIGINT, name TEXT, city TEXT, amount DECIMAL(10,1), note TEXT, flag BOOLEAN
		)`,
}

func setupDiffTable(t *testing.T, db *sql.DB, dialect string) {
	t.Helper()
	ddl, ok := diffTableDDL[dialect]
	if !ok {
		t.Fatalf("no diff-table DDL for dialect %q", dialect)
	}
	stmts := []string{
		`DROP TABLE IF EXISTS ` + diffSrcTable,
		ddl,
		`INSERT INTO ` + diffSrcTable + ` VALUES
			(1,  'alice', 'Lisbon',  10.5, 'first',  true),
			(2,  'BOB',   'porto',   99,   NULL,     false),
			(3,  '  carol  ', 'Faro', 100,  'third',  true),
			(4,  'dave',  NULL,      100.5,'fourth', NULL),
			(5,  NULL,    'Braga',   NULL, 'fifth',  false),
			(6,  'eve',   'lisbon',  -3,   '',       true),
			(7,  '9',     '10',      9,    'ninth',  false),
			(8,  '10',    '9',       10,   'tenth',  true)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("setup %q: %v", s, err)
		}
	}
	t.Cleanup(func() { _, _ = db.Exec(`DROP TABLE IF EXISTS ` + diffSrcTable) })
}

// normalize renders a dataset as comparable text. Both backends are compared
// on the values a downstream node would see, which is what actually has to
// match, rather than on Go types that never leave the process.
func normalize(cols []string, rows []common.DataRow) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		fields := make([]string, 0, len(cols))
		for _, c := range cols {
			fields = append(fields, fmt.Sprintf("%v", r[c]))
		}
		out = append(out, fmt.Sprint(fields))
	}
	sort.Strings(out)
	return out
}

// prefixDiffCase is one corpus entry. compiled and why are keyed by dialect
// with "default" as the shared expectation -- a per-dialect override is a
// documented divergence between backends, not a loophole, and the runner
// prints which one applied.
type prefixDiffCase struct {
	name     string
	rules    []TransformRule
	compiled map[string]bool
	// why records what the compiler would have to prove before this rule
	// can be pushed down. It is documentation with a test attached.
	why map[string]string
}

func (c prefixDiffCase) wantCompiled(dialect string) bool {
	if v, ok := c.compiled[dialect]; ok {
		return v
	}
	return c.compiled["default"]
}

func (c prefixDiffCase) reason(dialect string) string {
	if v, ok := c.why[dialect]; ok {
		return v
	}
	return c.why["default"]
}

func yes() map[string]bool { return map[string]bool{"default": true} }
func no() map[string]bool  { return map[string]bool{"default": false} }
func onlyPostgres() map[string]bool {
	return map[string]bool{"default": false, "postgres": true}
}

var noTrimSet = because("this backend's TRIM removes one string, not any of a set of characters")

func because(s string) map[string]string {
	return map[string]string{"default": s}
}

var prefixDiffCorpus = []prefixDiffCase{
	{
		name:     "drop_columns",
		rules:    []TransformRule{{Type: "drop_columns", Columns: []string{"note", "flag"}}},
		compiled: yes(),
	},
	{
		name:     "rename_columns",
		rules:    []TransformRule{{Type: "rename_columns", Mapping: map[string]string{"name": "full_name", "city": "town"}}},
		compiled: yes(),
	},
	{
		name: "drop then rename",
		rules: []TransformRule{
			{Type: "drop_columns", Columns: []string{"note"}},
			{Type: "rename_columns", Mapping: map[string]string{"amount": "value"}},
		},
		compiled: yes(),
	},
	{
		name:     "rename onto an existing column is refused",
		rules:    []TransformRule{{Type: "rename_columns", Mapping: map[string]string{"name": "city"}}},
		compiled: no(),
		why:      because("a row has one value for the name, and the query both columns"),
	},
	{
		name:     "rename of two columns to one name is refused",
		rules:    []TransformRule{{Type: "rename_columns", Mapping: map[string]string{"name": "text", "city": "text"}}},
		compiled: no(),
		why:      because("a row has one value for the name, and the query both columns"),
	},
	{
		name:     "rename onto a name that differs in case is refused",
		rules:    []TransformRule{{Type: "rename_columns", Mapping: map[string]string{"name": "City"}}},
		compiled: no(),
		why:      because("MySQL refuses a subquery with both"),
	},
	{
		name:     "rename that changes only the case",
		rules:    []TransformRule{{Type: "rename_columns", Mapping: map[string]string{"name": "Name"}}},
		compiled: yes(),
	},
	{
		name: "two columns swap their names, and a filter reads one",
		rules: []TransformRule{
			{Type: "rename_columns", Mapping: map[string]string{"id": "amount", "amount": "id"}},
			{Type: "filter_rows", Condition: "amount > 4"},
		},
		compiled: yes(),
	},
	{
		name:     "a column takes the name that another gives up",
		rules:    []TransformRule{{Type: "rename_columns", Mapping: map[string]string{"name": "city", "city": "town"}}},
		compiled: yes(),
	},
	{
		name:     "add_column under a name that differs in case is refused",
		rules:    []TransformRule{{Type: "add_column", Name: "ID", Expression: "id * 2"}},
		compiled: no(),
		why:      because("MySQL refuses a subquery with both"),
	},
	{
		name:     "filter numeric",
		rules:    []TransformRule{{Type: "filter_rows", Condition: "amount > 99"}},
		compiled: yes(),
	},
	{
		name:     "filter on text that looks numeric",
		rules:    []TransformRule{{Type: "filter_rows", Condition: "city > 9"}},
		compiled: no(),
		why:      because("city is text; Go parses '10' as a number and compares numerically, SQL compares by collation, so 9 vs 10 order differently"),
	},
	{
		name:     "filter equality on text",
		rules:    []TransformRule{{Type: "filter_rows", Condition: "name = alice"}},
		compiled: yes(),
	},
	{
		name:     "apply_function upper",
		rules:    []TransformRule{{Type: "apply_function", Column: "name", Function: "upper"}},
		compiled: no(),
		why:      because("Go maps one rune to one rune and the database follows its collation, so they differ on letters such as the German sharp s (#326)"),
	},
	{
		name:     "apply_function trim",
		rules:    []TransformRule{{Type: "apply_function", Column: "name", Function: "Trim"}},
		compiled: onlyPostgres(),
		why:      noTrimSet,
	},
	{
		name:     "trim on a number is refused",
		rules:    []TransformRule{{Type: "apply_function", Column: "amount", Function: "trim"}},
		compiled: no(),
		why:      because("the engine turns the number into text, in a spelling SQL would have to match"),
	},
	{
		name:     "trim of a column that is not there",
		rules:    []TransformRule{{Type: "apply_function", Column: "gone", Function: "trim"}},
		compiled: onlyPostgres(),
		why:      noTrimSet,
	},
	{name: "a filter after a trim reads the trimmed value", rules: []TransformRule{
		{Type: "apply_function", Column: "name", Function: "trim"},
		{Type: "filter_rows", Condition: "name = carol"},
	}, compiled: onlyPostgres(), why: noTrimSet},
	{name: "a filter before a trim reads the value as it was", rules: []TransformRule{
		{Type: "filter_rows", Condition: "name = carol"},
		{Type: "apply_function", Column: "name", Function: "trim"},
	}, compiled: onlyPostgres(), why: noTrimSet},
	{name: "trim after a rename", rules: []TransformRule{
		{Type: "rename_columns", Mapping: map[string]string{"name": "full_name"}},
		{Type: "apply_function", Column: "full_name", Function: "trim"},
		{Type: "drop_columns", Columns: []string{"note"}},
	}, compiled: onlyPostgres(), why: noTrimSet},
	{
		name:     "replace_values",
		rules:    []TransformRule{{Type: "replace_values", Column: "city", Mapping: map[string]string{"porto": "Porto", "LISBON": "no", "Faro ": "no", "9": "10", "10": "9"}}},
		compiled: yes(),
	},
	{
		name:     "replace_values of a null and an empty text",
		rules:    []TransformRule{{Type: "replace_values", Column: "note", Mapping: map[string]string{"<nil>": "it's none", "": "<nil>", "first": ""}}},
		compiled: yes(),
	},
	{
		name:     "replace_values of a column that is not there",
		rules:    []TransformRule{{Type: "replace_values", Column: "gone", Mapping: map[string]string{"a": "b", "<nil>": "c"}}},
		compiled: yes(),
	},
	{
		name:     "replace_values with letters beyond ASCII",
		rules:    []TransformRule{{Type: "replace_values", Column: "city", Mapping: map[string]string{"Braga": "São João 你好", "é": "e"}}},
		compiled: onlyPostgres(),
		why:      because("nothing asks this server whether the connection reads the letters as they are"),
	},
	{
		name:     "replace_values with a backslash is refused",
		rules:    []TransformRule{{Type: "replace_values", Column: "city", Mapping: map[string]string{"Braga": `a\b`}}},
		compiled: no(),
		why:      because("a setting of the server decides whether a backslash escapes"),
	},
	{
		name:     "replace_values on a number is refused",
		rules:    []TransformRule{{Type: "replace_values", Column: "amount", Mapping: map[string]string{"99": "x"}}},
		compiled: no(),
		why:      because("the engine looks a number up by its text, in a spelling SQL would have to match, and leaves numbers and text in one column"),
	},
	{name: "replace_values twice, a rename and filters in turn", rules: []TransformRule{
		{Type: "filter_rows", Condition: "city != Faro"},
		{Type: "replace_values", Column: "city", Mapping: map[string]string{"porto": "Faro", "<nil>": "Braga"}},
		{Type: "rename_columns", Mapping: map[string]string{"city": "town"}},
		{Type: "replace_values", Column: "town", Mapping: map[string]string{"Braga": "B", "lisbon": "Lisbon"}},
		{Type: "filter_rows", Condition: "town != Lisbon"},
	}, compiled: yes()},
	{
		name:     "add_column on an integer",
		rules:    []TransformRule{{Type: "add_column", Name: "n", Expression: "-(id - 3) * 0.1 / (id - 4)"}},
		compiled: yes(),
	},
	{
		name:     "add_column on a decimal",
		rules:    []TransformRule{{Type: "add_column", Name: "n", Expression: "amount * 2 + id"}},
		compiled: yes(),
	},
	{name: "add_column, renames, filters and a drop in turn", rules: []TransformRule{
		{Type: "rename_columns", Mapping: map[string]string{"id": "n"}},
		{Type: "add_column", Name: "half", Expression: "n / 2"},
		{Type: "filter_rows", Condition: "half > 1.4"},
		{Type: "add_column", Name: "id", Expression: "half * half - n"},
		{Type: "rename_columns", Mapping: map[string]string{"half": "h"}},
		{Type: "filter_rows", Condition: "id != 7"},
		{Type: "drop_columns", Columns: []string{"n"}},
	}, compiled: yes()},
	{
		name:     "add_column over a column of that name",
		rules:    []TransformRule{{Type: "add_column", Name: "id", Expression: "id * 2"}},
		compiled: no(),
		why:      because("the engine writes over the column and lists its name twice"),
	},
	{
		name:     "add_column that joins text",
		rules:    []TransformRule{{Type: "add_column", Name: "n", Expression: "id + 1"}},
		compiled: onlyPostgres(),
		why:      because("a joined text past max_allowed_packet is null on this server, without an error"),
	},
	{
		name:     "add_column on text that may be a number",
		rules:    []TransformRule{{Type: "add_column", Name: "n", Expression: "city * 2"}},
		compiled: no(),
		why:      because("the engine reads '10' as a number and gives null for 'Faro'; a SQL cast fails on it"),
	},
	{
		name:     "add_column with a function",
		rules:    []TransformRule{{Type: "add_column", Name: "n", Expression: "round(id / 3, 1)"}},
		compiled: onlyPostgres(),
		why:      because("the engine rounds the decimal form of a number, and this server drops digits when it makes one of a double"),
	},
	{
		name:     "add_column that can leave the range of a double",
		rules:    []TransformRule{{Type: "add_column", Name: "n", Expression: strings.Repeat("id*", 15) + "id"}},
		compiled: no(),
		why:      because("the engine gives null for it, the database fails the statement"),
	},
	{name: "filter inequality on text", rules: []TransformRule{{Type: "filter_rows", Condition: "name != alice"}}, compiled: yes()},
	{name: "filter numeric >=", rules: []TransformRule{{Type: "filter_rows", Condition: "amount >= 100"}}, compiled: yes()},
	{name: "filter numeric <", rules: []TransformRule{{Type: "filter_rows", Condition: "amount < 10"}}, compiled: yes()},
	{name: "filter text ordered", rules: []TransformRule{{Type: "filter_rows", Condition: "city > Faro"}}, compiled: yes()},
	{name: "filter equality on numeric column", rules: []TransformRule{{Type: "filter_rows", Condition: "amount = 100"}}, compiled: yes()},
	{name: "filter after a rename follows the new name", rules: []TransformRule{
		{Type: "rename_columns", Mapping: map[string]string{"amount": "value"}},
		{Type: "filter_rows", Condition: "value > 99"},
	}, compiled: yes()},
	{
		// The first documented divergence between backends. On Postgres a
		// boolean is BOOL, pgx hands Go a bool, and %v renders "true" --
		// unclassified, refused. On MySQL, BOOLEAN is TINYINT and the text
		// protocol hands Go the server's own rendering "1"/"0", so the
		// numeric-column comparison forms are proven by the same corpus run
		// that proves them for any other numeric column.
		name:     "filter on a boolean column",
		rules:    []TransformRule{{Type: "filter_rows", Condition: "flag = true"}},
		compiled: map[string]bool{"default": false, "mysql": true},
		why:      because("boolean is unclassified: Go renders it \"true\" and SQL would need a cast whose spelling has to be shown to agree"),
	},
	{name: "filter with in is refused", rules: []TransformRule{{Type: "filter_rows", Condition: "city in [Lisbon, Faro]"}}, compiled: no(),
		why: because("set membership compares rendered text; the rendering of a non-text column has not been demonstrated for every member")},
}

func TestTransformSQLPrefixDifferential(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	runPrefixDifferentialCorpus(t, uri, "postgres")
}

// runPrefixDifferentialCorpus runs the shared corpus against one backend:
// every rule executed BOTH ways -- the Go executor and the generated SQL --
// against a live server, refused rules asserted refused.
func runPrefixDifferentialCorpus(t *testing.T, uri, dialectName string) {
	driver, dsn, err := DetectDriver(uri)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setupDiffTable(t, db, dialectName)

	d, ok := dbdialect.For(dialectName)
	if !ok {
		t.Fatalf("dialect %q not registered", dialectName)
	}

	const srcQuery = `SELECT id, name, city, amount, note, flag FROM ` + diffSrcTable

	for _, tc := range prefixDiffCorpus {
		t.Run(tc.name, func(t *testing.T) {
			plan, ok := planTransformRules(tc.rules)
			if !ok {
				t.Fatalf("planTransformRules refused %v; this test assumes a row-wise prefix", tc.rules)
			}

			srcCols := []string{"id", "name", "city", "amount", "note", "flag"}
			kinds, err := describeQueryColumns(context.Background(), uri, srcQuery, d)
			if err != nil {
				t.Fatalf("describe columns: %v", err)
			}
			compiled, gotCompiled := compilePrefixToSQLTyped(plan.prefix, srcQuery, srcCols, dialectName, kinds)

			want := tc.wantCompiled(dialectName)
			if gotCompiled != want {
				if want {
					t.Fatalf("compiler declined a rule this test expects it to push down on %s", dialectName)
				}
				t.Fatalf("compiler pushed down a rule that is not proven equivalent on %s (%s). "+
					"Adding a rule here requires a passing comparison, not just a compiler branch.", dialectName, tc.reason(dialectName))
			}
			if !want {
				t.Logf("not pushed down on %s, by design: %s", dialectName, tc.reason(dialectName))
				return
			}

			// Backend A: the Go executor over the materialised source.
			goDS, err := QueryDatabase(uri, srcQuery)
			if err != nil {
				t.Fatal(err)
			}
			if err := ApplyTransforms(tc.rules, goDS); err != nil {
				t.Fatalf("go executor: %v", err)
			}

			// Backend B: the generated SQL.
			sqlDS, err := QueryDatabase(uri, compiled.Query)
			if err != nil {
				t.Fatalf("generated SQL failed: %v\n%s", err, compiled.Query)
			}

			if !reflect.DeepEqual(compiled.Columns, goDS.Columns) {
				t.Errorf("column order differs:\n  sql %v\n  go  %v", compiled.Columns, goDS.Columns)
			}
			gotRows := normalize(compiled.Columns, sqlDS.Rows)
			wantRows := normalize(goDS.Columns, goDS.Rows)
			if len(gotRows) != len(wantRows) {
				t.Fatalf("row count differs: sql %d, go %d\n%s", len(gotRows), len(wantRows), compiled.Query)
			}
			for i := range wantRows {
				if gotRows[i] != wantRows[i] {
					t.Errorf("row %d differs:\n  sql %s\n  go  %s\n\n%s", i, gotRows[i], wantRows[i], compiled.Query)
				}
			}
		})
	}
}

// A column name is not a safe SQL fragment. The compiler quotes identifiers,
// and this is the check that it keeps doing so.
func TestPrefixSQLQuotesIdentifiers(t *testing.T) {
	compiled, ok := compilePrefixToSQLTyped(
		[]TransformRule{{Type: "rename_columns", Mapping: map[string]string{`we"ird`: "safe"}}},
		"SELECT 1", []string{`we"ird`, "keep"}, "postgres", nil)
	if !ok {
		t.Fatal("expected a rename to compile")
	}
	if !strings.Contains(compiled.Query, `"we""ird" AS "safe"`) {
		t.Errorf("identifier not escaped: %s", compiled.Query)
	}
}

// The refusals above are only as good as the reasons attached to them, and a
// reason written in a comment is a claim, not a fact. This runs each refused
// rule against the SQL a naive compiler would have emitted and requires the
// two to actually disagree.
//
// It is deliberately the strict direction: if one of these ever stops
// diverging, the test fails and says so, because that rule is then leaving
// pushdown on the table for no reason. Either the rule gets compiled or the
// reason gets rewritten -- what it cannot do is sit there unexamined.
//
// That has already happened once. apply_function was on this list because
// upper() turned a NULL into the string "<NIL>"; fixing that made the two
// backends agree on a text column, this test failed, and the refusal reason
// was rewritten to the thing that actually blocks it now (no column types).
// TestApplyFunctionOnTextNowMatchesSQL records the agreement it reached.
func TestRefusedRulesReallyDiverge(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	runRefusedRulesReallyDiverge(t, uri, "postgres")
}

// runRefusedRulesReallyDiverge holds refusals to their reasons on one
// backend: each refused rule runs against the SQL a naive compiler would
// have emitted, and the two must actually disagree. The naive statements
// are deliberately portable, so every backend faces the same ones.
func runRefusedRulesReallyDiverge(t *testing.T, uri, dialectName string) {
	driver, dsn, err := DetectDriver(uri)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setupDiffTable(t, db, dialectName)

	const src = `SELECT id, name, city, amount, note, flag FROM ` + diffSrcTable

	cases := []struct {
		name     string
		rules    []TransformRule
		naiveSQL string
	}{
		{
			name:     "filter numeric drops NULL rows only in SQL",
			rules:    []TransformRule{{Type: "filter_rows", Condition: "amount > 99"}},
			naiveSQL: `SELECT id, name, city, amount, note, flag FROM ` + diffSrcTable + ` WHERE amount > 99`,
		},
		{
			name:     "filter on numeric-looking text orders differently",
			rules:    []TransformRule{{Type: "filter_rows", Condition: "city > 9"}},
			naiveSQL: `SELECT id, name, city, amount, note, flag FROM ` + diffSrcTable + ` WHERE city > '9'`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			goDS, err := QueryDatabase(uri, src)
			if err != nil {
				t.Fatal(err)
			}
			if err := ApplyTransforms(tc.rules, goDS); err != nil {
				t.Fatalf("go executor: %v", err)
			}
			sqlDS, err := QueryDatabase(uri, tc.naiveSQL)
			if err != nil {
				t.Fatalf("naive SQL failed: %v\n%s", err, tc.naiveSQL)
			}

			gotGo := normalize(goDS.Columns, goDS.Rows)
			gotSQL := normalize(goDS.Columns, sqlDS.Rows)

			if reflect.DeepEqual(gotGo, gotSQL) {
				t.Fatalf("this rule no longer diverges from naive SQL, so the refusal in "+
					"compilePrefixToSQL needs revisiting: either compile it or rewrite the reason.\n"+
					"  rows: %d\n  sql: %s", len(gotGo), tc.naiveSQL)
			}
			t.Logf("diverges as documented: go %d row(s), sql %d row(s)", len(gotGo), len(gotSQL))
			if len(gotGo) == len(gotSQL) {
				for i := range gotGo {
					if gotGo[i] != gotSQL[i] {
						t.Logf("  first differing row:\n    go  %s\n    sql %s", gotGo[i], gotSQL[i])
						break
					}
				}
			}
		})
	}
}

// apply_function rendered its input with %v before transforming it, so a NULL
// became the literal string "<NIL>" (upper) or "<nil>" (lower/trim/title) and
// travelled downstream as real data. Found by comparing the Go executor with
// SQL, where UPPER(NULL) is NULL.
func TestApplyFunctionLeavesNullAlone(t *testing.T) {
	for _, fn := range []string{"upper", "lower", "trim", "title"} {
		t.Run(fn, func(t *testing.T) {
			ds := &common.DataSet{
				Columns: []string{"name"},
				Rows: []common.DataRow{
					{"name": nil},
					{"name": "alice"},
				},
			}
			if err := ApplyTransforms([]TransformRule{{Type: "apply_function", Column: "name", Function: fn}}, ds); err != nil {
				t.Fatal(err)
			}
			if got := ds.Rows[0]["name"]; got != nil {
				t.Errorf("%s turned a NULL into %#v", fn, got)
			}
			if got := ds.Rows[1]["name"]; got == nil {
				t.Errorf("%s dropped a real value", fn)
			}
		})
	}
}

// On letters both sides know, apply_function produces what SQL does. What
// keeps upper and lower in the engine is the letters where they differ (#326).
func TestApplyFunctionOnTextNowMatchesSQL(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	db, err := sql.Open("pgx", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setupDiffTable(t, db, "postgres")

	const src = `SELECT id, name, city, amount, note, flag FROM ` + diffSrcTable
	for _, fn := range []struct{ rule, sqlFn string }{
		{"upper", "UPPER"}, {"lower", "LOWER"}, {"trim", "BTRIM"},
	} {
		t.Run(fn.rule, func(t *testing.T) {
			goDS, err := QueryDatabase(uri, src)
			if err != nil {
				t.Fatal(err)
			}
			if err := ApplyTransforms([]TransformRule{{Type: "apply_function", Column: "name", Function: fn.rule}}, goDS); err != nil {
				t.Fatal(err)
			}
			sqlDS, err := QueryDatabase(uri,
				`SELECT id, `+fn.sqlFn+`(name) AS name, city, amount, note, flag FROM `+diffSrcTable)
			if err != nil {
				t.Fatal(err)
			}
			gotGo := normalize(goDS.Columns, goDS.Rows)
			gotSQL := normalize(goDS.Columns, sqlDS.Rows)
			if !reflect.DeepEqual(gotGo, gotSQL) {
				t.Errorf("%s still differs from SQL on a text column:\n  go  %v\n  sql %v", fn.rule, gotGo, gotSQL)
			}
		})
	}
}

// Every character Go trims, at both ends and inside, and some it does not:
// the two have to agree on each of them, not only on the ordinary space.
func TestTrimAgreesOnEverySpace(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	db, err := sql.Open("pgx", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const table = "brokoli_trim_spaces"
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.Exec(stmt, args...); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	exec(`DROP TABLE IF EXISTS ` + table)
	exec(`CREATE TABLE ` + table + ` (id int, v text, fixed varchar(6))`)
	t.Cleanup(func() { _, _ = db.Exec(`DROP TABLE IF EXISTS ` + table) })

	// Not spaces to Go: zero width space, word joiner, byte order mark, a
	// Mongolian vowel separator, a backslash and a quote.
	chars := append([]rune(trimmedSpace()), '\u200b', '\u2060', '\ufeff', '\u180e', '\\', '\'')
	for i, r := range chars {
		c := string(r)
		exec(`INSERT INTO `+table+` VALUES ($1, $2, $3)`, i, c+c+"a"+c+"b"+c, c+"x"+c)
	}
	exec(`INSERT INTO `+table+` VALUES ($1, $2, '')`, len(chars), trimmedSpace())

	d, _ := dbdialect.For("postgres")
	const src = `SELECT id, v, fixed FROM ` + table
	kinds, err := describeQueryColumns(context.Background(), uri, src, d)
	if err != nil {
		t.Fatal(err)
	}
	rules := []TransformRule{
		{Type: "apply_function", Column: "v", Function: "trim"},
		{Type: "apply_function", Column: "fixed", Function: "trim"},
	}
	compiled, ok := compilePrefixToSQLTyped(rules, src, []string{"id", "v", "fixed"}, "postgres", kinds)
	if !ok {
		t.Fatal("trim was not compiled")
	}
	inSQL, err := QueryDatabase(uri, compiled.Query)
	if err != nil {
		t.Fatal(err)
	}
	inGo, err := QueryDatabase(uri, src)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApplyTransforms(rules, inGo); err != nil {
		t.Fatal(err)
	}
	quoted := func(ds *common.DataSet) []string {
		out := make([]string, len(ds.Rows))
		for i, r := range ds.Rows {
			out[i] = fmt.Sprintf("%v %+q %+q", r["id"], r["v"], r["fixed"])
		}
		sort.Strings(out)
		return out
	}
	if a, b := quoted(inSQL), quoted(inGo); len(a) != len(chars)+1 || !reflect.DeepEqual(a, b) {
		t.Errorf("trimmed in SQL %v\nin the engine %v", a, b)
	}
}

// A LATIN1 database reads each of the wider spaces as three letters, and would
// trim those: an accented a is one of them. The planner has to notice and
// leave the transform to the engine.
func TestATrimTheDatabaseWouldMisreadRunsInTheEngine(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	db, err := sql.Open("pgx", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const latin = "brokoli_latin1"
	_, _ = db.Exec(`DROP DATABASE IF EXISTS ` + latin)
	if _, err := db.Exec(`CREATE DATABASE ` + latin + ` ENCODING 'LATIN1' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0`); err != nil {
		t.Skipf("cannot create a LATIN1 database: %v", err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DROP DATABASE IF EXISTS ` + latin + ` WITH (FORCE)`) })
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}

	trim := TransformRule{Type: "apply_function", Column: "v", Function: "trim"}
	replace := TransformRule{Type: "replace_values", Column: "v", Mapping: map[string]string{"x": "你好"}}
	count := TransformRule{Type: "aggregate", GroupBy: []string{"v"}, AggFields: []AggField{{Function: "count", Column: "v", Alias: "n"}}}
	pushed := func(uri string, rules ...TransformRule) bool {
		maps := make([]any, len(rules))
		for i, rule := range rules {
			maps[i] = transformRuleToMap(rule)
		}
		transform := models.Node{ID: "clean", Type: models.NodeTypeTransform, Config: map[string]any{"rules": maps}}
		r := &Runner{ctx: context.Background(), pipe: &models.Pipeline{
			Nodes: []models.Node{transform, {ID: "save", Type: models.NodeTypeSinkDB}},
			Edges: []models.Edge{{From: "clean", To: "save"}},
		}}
		_, ok := r.composeTransformOntoTableRef(transform, &TableRef{
			ConnURI: uri, Query: `SELECT 'x'::text AS v`, Columns: []string{"v"}, Dialect: "postgres",
		})
		return ok
	}
	for _, c := range []struct {
		database, options string
		want              bool
	}{
		{u.Path, "", true},
		{"/" + latin, "", false},
		{"/" + latin, "&client_encoding=UTF8", false},
	} {
		at := *u
		at.Path = c.database
		at.RawQuery += c.options
		if got := pushed(at.String(), trim); got != c.want {
			t.Errorf("in %s%s the trim was pushed down: %v, want %v", c.database, c.options, got, c.want)
		}
		if got := pushed(at.String(), replace); got != c.want {
			t.Errorf("in %s%s the replacement was pushed down: %v, want %v", c.database, c.options, got, c.want)
		}
		if got := pushed(at.String(), trim, count); got != c.want {
			t.Errorf("in %s%s the trim and count were pushed down: %v, want %v", c.database, c.options, got, c.want)
		}
		if !pushed(at.String(), count) {
			t.Errorf("in %s%s a transform that trims nothing was not pushed down", c.database, c.options)
		}
	}
}

// The types that count as text have limits of their own, and a replacement is
// not cut to them.
func TestReplaceValuesOnEveryTextType(t *testing.T) {
	long := strings.Repeat("x", 100)
	rules := []TransformRule{{Type: "replace_values", Column: "v", Mapping: map[string]string{"a": long, "<nil>": "none"}}}
	for _, c := range []struct {
		dialect, env string
		types        []string
	}{
		{"postgres", "BROKOLI_TEST_POSTGRES_URL", []string{"text", "varchar(3)", "name"}},
		{"mysql", "BROKOLI_TEST_MYSQL_URL", []string{"TEXT", "LONGTEXT", "VARCHAR(3)", "CHAR(3)", "VARCHAR(3) CHARACTER SET latin1"}},
	} {
		uri := os.Getenv(c.env)
		if uri == "" {
			t.Logf("%s not set", c.env)
			continue
		}
		driver, dsn, err := DetectDriver(uri)
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open(driver, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		d, _ := dbdialect.For(c.dialect)
		for _, typ := range c.types {
			t.Run(c.dialect+" "+typ, func(t *testing.T) {
				for _, statement := range []string{
					"DROP TABLE IF EXISTS brokoli_replace", "CREATE TABLE brokoli_replace (id INT, v " + typ + ")",
					"INSERT INTO brokoli_replace VALUES (1, 'a'), (2, 'b'), (3, NULL), (4, 'é')",
				} {
					if _, err := db.Exec(statement); err != nil {
						t.Fatalf("%s: %v", statement, err)
					}
				}
				defer func() { _, _ = db.Exec("DROP TABLE brokoli_replace") }()
				const src = "SELECT id, v FROM brokoli_replace"
				kinds, err := describeQueryColumns(context.Background(), uri, src, d)
				if err != nil {
					t.Fatal(err)
				}
				for _, more := range [][]TransformRule{nil, {{Type: "filter_rows", Condition: "v != b"}}} {
					all := slices.Concat(more, rules, more)
					compiled, ok := compilePrefixToSQLTyped(all, src, []string{"id", "v"}, c.dialect, kinds)
					if !ok {
						t.Fatalf("not compiled, the kind is %v", kinds["v"])
					}
					inSQL, err := QueryDatabase(uri, compiled.Query)
					if err != nil {
						t.Fatalf("%s: %v", compiled.Query, err)
					}
					inGo, err := QueryDatabase(uri, src)
					if err != nil {
						t.Fatal(err)
					}
					if err := ApplyTransforms(all, inGo); err != nil {
						t.Fatal(err)
					}
					if a, b := normalize(compiled.Columns, inSQL.Rows), normalize(inGo.Columns, inGo.Rows); !reflect.DeepEqual(a, b) {
						t.Errorf("in SQL %v\nin the engine %v", a, b)
					}
				}
			})
		}
	}
}

func TestReplaceTextSQLRefuses(t *testing.T) {
	d := pgDialect(t)
	many := map[string]string{}
	for i := range 1000 {
		many[fmt.Sprintf("key %d", i)] = "value"
	}
	for name, mapping := range map[string]map[string]string{
		"a NUL": {"a": "\x00"}, "a line break": {"a\n": "b"}, "broken UTF-8": {"a": "\xff"}, "a backslash": {`\`: "b"}, "too many": many,
	} {
		if expr, ok := replaceTextSQL(`"v"`, mapping, d, func(string) {}); ok {
			t.Errorf("%s compiled to %.80s", name, expr)
		}
	}
}

// PostgreSQL's one-byte "char" takes no collation, so a filter on it that
// compares bytes in the database would fail.
func TestAFilterOnTheOneByteCharIsNotCompiled(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	const src = `SELECT 'a'::"char" AS v`
	kinds, err := describeQueryColumns(context.Background(), uri, src, pgDialect(t))
	if err != nil {
		t.Fatal(err)
	}
	filter := []TransformRule{{Type: "filter_rows", Condition: "v = a"}}
	if compiled, ok := compilePrefixToSQLTyped(filter, src, []string{"v"}, "postgres", kinds); ok {
		_, err := QueryDatabase(uri, compiled.Query)
		t.Errorf("compiled to %s, which gives %v", compiled.Query, err)
	}
}

// A rule that lacks a part is left to the engine, which says what is missing.
func TestAnIncompleteRuleIsNotCompiled(t *testing.T) {
	text := map[string]sqlColumnKind{"a": kindText, "b": kindText}
	predicate := map[string]any{"op": "is_null", "arg": nativeColumn("a")}
	for name, c := range map[string]struct{ whole, lacking TransformRule }{
		"drop":    {TransformRule{Type: "drop_columns", Columns: []string{"a"}}, TransformRule{Type: "drop_columns"}},
		"all":     {TransformRule{Type: "drop_columns", Columns: []string{"a"}}, TransformRule{Type: "drop_columns", Columns: []string{"a", "b"}}},
		"rename":  {TransformRule{Type: "rename_columns", Mapping: map[string]string{"a": "c"}}, TransformRule{Type: "rename_columns"}},
		"replace": {TransformRule{Type: "replace_values", Column: "a", Mapping: map[string]string{"x": "y"}}, TransformRule{Type: "replace_values", Column: "a"}},
		"add":     {TransformRule{Type: "add_column", Name: "c", Expression: "concat(a, b)"}, TransformRule{Type: "add_column", Expression: "concat(a, b)"}},
		"filter":  {TransformRule{Type: "filter_rows", Condition: "a = x"}, TransformRule{Type: "filter_rows"}},
		"native": {TransformRule{Type: "filter_native", ExpressionVersion: 1, Predicate: predicate},
			TransformRule{Type: "filter_native", ExpressionVersion: 2, Predicate: predicate}},
		"function": {TransformRule{Type: "apply_function", Column: "a", Function: "trim"}, TransformRule{Type: "apply_function", Column: "a"}},
	} {
		for i, rule := range []TransformRule{c.whole, c.lacking} {
			if q, ok := compilePrefixToSQLTyped([]TransformRule{rule}, "SELECT a, b FROM t", []string{"a", "b"}, "postgres", text); ok != (i == 0) {
				t.Errorf("%s: %+v is compiled: %v, %s", name, rule, ok, q.Query)
			}
		}
	}
}
