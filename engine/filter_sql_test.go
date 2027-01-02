package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// eachFilterDatabase runs check on the databases that compile filters.
func eachFilterDatabase(t *testing.T, check func(t *testing.T, uri, dialect string, db *sql.DB)) {
	for dialect, variable := range map[string]string{"postgres": "BROKOLI_TEST_POSTGRES_URL", "mysql": "BROKOLI_TEST_MYSQL_URL"} {
		t.Run(dialect, func(t *testing.T) {
			uri := os.Getenv(variable)
			if uri == "" {
				t.Skip(variable + " not set")
			}
			driver, dsn, err := DetectDriver(uri)
			if err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open(driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			check(t, uri, dialect, db)
		})
	}
}

// queryKeys is the column k of a query's rows, sorted.
func queryKeys(db *sql.DB, query string) ([]string, error) {
	rows, err := db.Query("SELECT k FROM (" + query + ") AS q")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys, rows.Err()
}

// Every filter keeps the same rows in the database and in the engine, next to
// every value where whole numbers stop being exact as a double, and for text
// that a collation takes for equal.
func TestAFilterInTheDatabaseKeepsTheEnginesRows(t *testing.T) {
	eachFilterDatabase(t, func(t *testing.T, uri, dialect string, db *sql.DB) {
		const table = "brokoli_filter_diff"
		mustExec(t, db, "DROP TABLE IF EXISTS "+table)
		mustExec(t, db, "CREATE TABLE "+table+" (k INT, n BIGINT, s VARCHAR(40))")
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
		numbers := []string{"NULL", "0", "-1", "49", "50", "51", "1000", "9007199254740991", "9007199254740992", "9007199254740993", "9007199254740994",
			"-9007199254740993", "-9007199254740992", "1234567890123456789", "1234567890123456790", "9223372036854775807", "9223372036854775806", "-9223372036854775808"}
		texts := []string{"NULL", "'a'", "'A'", "'a '", "''", "' '", "'50'", "'<nil>'", "'b'", "'<'", "'~'"}
		for i := range max(len(numbers), len(texts)) {
			mustExec(t, db, fmt.Sprintf("INSERT INTO %s VALUES (%d, %s, %s)", table, i, numbers[i%len(numbers)], texts[i%len(texts)]))
		}

		var rules []TransformRule
		var mustCompile []bool
		for _, op := range []string{"=", "==", "!=", "<", "<=", ">", ">="} {
			for _, target := range []string{"50", "050", "50.0", "49.5", "1e3", "-1", "-0", "0", "abc", "9007199254740991", "9007199254740992", "9007199254740993",
				"1234567890123456789", "9223372036854775807", "9223372036854775808", "-9223372036854775808", "NaN", "Inf"} {
				rules = append(rules, TransformRule{Type: "filter_rows", Condition: "n " + op + " " + target})
				mustCompile = append(mustCompile, target == "50" || target == "9223372036854775807")
			}
			for _, target := range []string{"a", "A", "b", "", "<nil>", "<", "50", "~"} {
				rules = append(rules, TransformRule{Type: "filter_rows", Condition: "s " + op + " " + target})
				mustCompile = append(mustCompile, target == "a")
			}
		}
		native := func(op string, left, right map[string]any, must bool) {
			rules = append(rules, TransformRule{Type: "filter_native", ExpressionVersion: 1, Predicate: map[string]any{"op": op, "left": left, "right": right}})
			mustCompile = append(mustCompile, must)
		}
		for _, op := range []string{"eq", "neq", "lt", "lte", "gt", "gte"} {
			for _, v := range []any{50.0, 49.5, int64(50), -1.0, 1e300, 9007199254740991.0, 9007199254740992.0, int64(9007199254740992), int64(9007199254740993),
				int64(1234567890123456789), int64(9223372036854775807), uint64(9223372036854775808), 9223372036854775808.0, int64(-9223372036854775808)} {
				_, whole := v.(int64)
				native(op, nativeColumn("n"), nativeLiteralExpr(v), whole || v == 50.0 || v == 49.5)
				native(op, nativeLiteralExpr(v), nativeColumn("n"), whole || v == 50.0 || v == 49.5)
			}
			for _, v := range []any{"a", "A", "", "b", "~", "50"} {
				native(op, nativeColumn("s"), nativeLiteralExpr(v), v != "50")
				native(op, nativeLiteralExpr(v), nativeColumn("s"), v != "50")
			}
		}

		d, _ := dbdialect.For(dialect)
		query := "SELECT k, n, s FROM " + table
		columns := []string{"k", "n", "s"}
		kinds, err := describeQueryColumns(context.Background(), uri, query, d)
		if err != nil {
			t.Fatal(err)
		}
		all, err := QueryDatabase(uri, query)
		if err != nil {
			t.Fatal(err)
		}
		compiledRules := 0
		for i, rule := range rules {
			says := rule.Condition
			if says == "" {
				raw, _ := json.Marshal(rule.Predicate)
				says = string(raw)
			}
			compiled, ok := compilePrefixToSQLTyped([]TransformRule{rule}, query, columns, dialect, kinds)
			if !ok {
				if mustCompile[i] {
					t.Errorf("%s does not run in the database", says)
				}
				continue
			}
			compiledRules++
			got, err := queryKeys(db, compiled.Query)
			if err != nil {
				t.Errorf("%s: %v\n%s", says, err, compiled.Query)
				continue
			}
			inEngine := &common.DataSet{Columns: columns, Rows: slices.Clone(all.Rows)}
			if err := ApplyTransforms([]TransformRule{rule}, inEngine); err != nil {
				t.Errorf("%s: %v", says, err)
				continue
			}
			var want []string
			for _, row := range inEngine.Rows {
				want = append(want, fmt.Sprint(row["k"]))
			}
			if slices.Sort(want); !slices.Equal(got, want) {
				t.Errorf("%s\n%s\ndatabase %v\nengine   %v", says, compiled.Query, got, want)
			}
		}
		t.Logf("%d of %d filters run in the database", compiledRules, len(rules))
	})
}

// A filter on a key reads that key, not the whole table.
func TestAFilterUsesTheIndex(t *testing.T) {
	eachFilterDatabase(t, func(t *testing.T, uri, dialect string, db *sql.DB) {
		const table = "brokoli_filter_index"
		series := "SELECT i, CAST(i AS CHAR(20)), i FROM generate_series(1, 20000) i"
		analyze := "ANALYZE " + table
		if dialect == "mysql" {
			series = "WITH RECURSIVE s AS (SELECT 1 i UNION ALL SELECT i+1 FROM s WHERE i < 20000) SELECT /*+ SET_VAR(cte_max_recursion_depth=20001) */ i, CONCAT('name ', i), i FROM s"
			analyze = "ANALYZE TABLE " + table
		}
		for _, statement := range []string{"DROP TABLE IF EXISTS " + table,
			"CREATE TABLE " + table + " (id BIGINT PRIMARY KEY, name VARCHAR(40), other BIGINT)", "CREATE INDEX " + table + "_name ON " + table + " (name)",
			"INSERT INTO " + table + " " + series, analyze} {
			mustExec(t, db, statement)
		}
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })

		d, _ := dbdialect.For(dialect)
		query := "SELECT id, name, other FROM " + table
		kinds, err := describeQueryColumns(context.Background(), uri, query, d)
		if err != nil {
			t.Fatal(err)
		}
		native := func(op, column string, v any) TransformRule {
			return TransformRule{Type: "filter_native", ExpressionVersion: 1, Predicate: map[string]any{"op": op, "left": nativeColumn(column), "right": nativeLiteralExpr(v)}}
		}
		plan := func(rule TransformRule) string {
			compiled, ok := compilePrefixToSQLTyped([]TransformRule{rule}, query, []string{"id", "name", "other"}, dialect, kinds)
			if !ok {
				t.Fatalf("%+v does not run in the database", rule)
			}
			explain, err := QueryDatabase(uri, "EXPLAIN "+compiled.Query)
			if err != nil {
				t.Fatal(err)
			}
			return compiled.Query + "\n" + strings.Join(normalize(explain.Columns, explain.Rows), "\n")
		}
		usesIndex := func(plan string) bool {
			if dialect == "postgres" {
				return strings.Contains(plan, "Index Cond")
			}
			return !strings.Contains(plan, " ALL ")
		}
		for name, rule := range map[string]TransformRule{
			"condition =":      {Type: "filter_rows", Condition: "id = 50"},
			"condition >":      {Type: "filter_rows", Condition: "id > 19990"},
			"condition <":      {Type: "filter_rows", Condition: "id < 10"},
			"condition = text": {Type: "filter_rows", Condition: "name = name 50"},
			"predicate eq":     native("eq", "id", 50.0),
			"predicate gt":     native("gt", "id", 19990.0),
			"predicate text":   native("eq", "name", "name 50"),
		} {
			if p := plan(rule); !usesIndex(p) {
				t.Errorf("%s reads the whole table:\n%s", name, p)
			}
		}
		if p := plan(native("eq", "other", 50.0)); usesIndex(p) {
			t.Errorf("a column without an index seems to use one, so this test sees nothing:\n%s", p)
		}
	})
}

// An id in a filter is that id from the pipeline's JSON to the rows.
func TestALargeIDInAFilterIsThatID(t *testing.T) {
	var node models.Node
	if err := json.Unmarshal([]byte(`{"id": "f", "type": "transform", "config": {"rules": [
		{"type": "filter_native", "expression_version": 1, "predicate": {"op": "eq", "left": {"op": "column", "path": ["id"]}, "right": {"op": "literal", "value": 1234567890123456789}}},
		{"type": "project", "expression_version": 1, "projections": [{"name": "id", "expr": {"op": "coalesce", "args": [{"op": "column", "path": ["none"]}, {"op": "literal", "value": 1234567890123456789}]}}]}
	]}}`), &node); err != nil {
		t.Fatal(err)
	}
	stored, err := json.Marshal(node)
	if err != nil {
		t.Fatal(err)
	}
	var again models.Node
	if err := json.Unmarshal(stored, &again); err != nil {
		t.Fatal(err)
	}
	rules, err := parseNodeTransformRules(again)
	if err != nil {
		t.Fatal(err)
	}
	ds := &common.DataSet{Columns: []string{"id"}, Rows: []common.DataRow{
		{"id": int64(1234567890123456788)}, {"id": int64(1234567890123456789)}, {"id": int64(1234567890123456790)}, {"id": nil}}}
	if err := ApplyTransforms(rules, ds); err != nil {
		t.Fatal(err)
	}
	if len(ds.Rows) != 1 || ds.Rows[0]["id"] != int64(1234567890123456789) {
		t.Errorf("rows %v, want only 1234567890123456789", ds.Rows)
	}
}

func TestCompareValues(t *testing.T) {
	for _, tc := range []struct {
		left, right any
		order       string // of left: <, = or >
	}{
		{int64(1), 1.0, "="}, {1, 1.5, "<"}, {uint8(3), int32(2), ">"}, {float32(0.5), 0.5, "="},
		{int64(9007199254740993), int64(9007199254740992), ">"},
		{int64(9007199254740993), 9007199254740992.0, ">"},
		{float32(9007199254740992), int64(9007199254740993), "<"},
		{int64(-9007199254740993), int64(-9007199254740992), "<"},
		{uint64(18446744073709551615), uint64(18446744073709551614), ">"},
		{uint64(18446744073709551615), 1e300, "<"},
		{1e300, 1e300, "="}, {"10", "9", "<"}, {"1", 1.0, "="}, {"a", 1.0, ">"}, {true, "true", "="},
	} {
		for op, holds := range map[string]string{"eq": "=", "neq": "<>", "lt": "<", "lte": "<=", "gt": ">", "gte": ">="} {
			if got, err := compareValues(op, tc.left, tc.right); err != nil || got != strings.Contains(holds, tc.order) {
				t.Errorf("%v (%T) %s %v (%T) is %v, %v", tc.left, tc.left, op, tc.right, tc.right, got, err)
			}
		}
	}
	nan, inf := math.NaN(), math.Inf(1)
	for _, op := range []string{"eq", "neq", "lt", "lte", "gt", "gte"} {
		if got, err := compareValues(op, nan, 1.0); err != nil || got != (op == "neq") {
			t.Errorf("NaN %s 1 is %v, %v", op, got, err)
		}
		if got, err := compareValues(op, inf, inf); err != nil || got != slices.Contains([]string{"eq", "lte", "gte"}, op) {
			t.Errorf("infinity %s itself is %v, %v", op, got, err)
		}
	}
	if _, err := compareValues("like", 1.0, 1.0); err == nil {
		t.Error("an operator that does not exist is accepted")
	}
}
