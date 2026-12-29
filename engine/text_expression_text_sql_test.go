package engine

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

func TestTextExpressionInTheDatabasePostgres(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	db, err := sql.Open("pgx", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runTextExpressionDifferential(t, db, uri, "postgres", "NUMERIC")
}

func TestTextExpressionInTheDatabaseMySQL(t *testing.T) {
	uri := mysqlTestURI(t)
	runTextExpressionDifferential(t, openMySQLForTest(t, uri), uri, "mysql", "DECIMAL")
}

// Random expressions over text that the two sides could take for something
// else: numbers in several spellings, letters in both cases, spaces at the
// end, and nulls. Every result has to be the same bytes.
func runTextExpressionDifferential(t *testing.T, db *sql.DB, uri, dialect, decimal string) {
	const table = "brokoli_text_expr_diff"
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS " + table,
		"CREATE TABLE " + table + " (code VARCHAR(40), note TEXT, i BIGINT, price " + decimal + "(20, 4))",
		"INSERT INTO " + table + ` VALUES
			('paid', 'PAID', 1, 10.5), ('Paid ', ' paid', 0, 0), ('10', '1.0', 10, 10), ('1', '1e0', 1, 1),
			('NaN', 'inf', 9223372036854775807, 0.0001), ('', ' ', -7, -7.25), ('é', 'É', 3, 3), ('<nil>', 'true', 2, 2),
			(NULL, 'open', NULL, 5), ('open', NULL, 4, NULL), (NULL, NULL, NULL, NULL), ('0x10', '1_0', 16, 1234567890123456.7891)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })

	random := rand.New(rand.NewPCG(3, 4))
	oneOf := func(s ...string) string { return s[random.IntN(len(s))] }
	words := []string{"'paid'", "'Paid '", `"it's"`, "'<nil>'", "''", "'open'", "' '", "'1_0'"}
	if dialect == "postgres" {
		words = append(words, "'é'")
	}
	var text, condition func(depth int) string
	condition = func(depth int) string {
		if depth > 0 && random.IntN(4) == 0 {
			return "(" + condition(depth-1) + ")" + oneOf(" and ", " or ") + "not (" + condition(depth-1) + ")"
		}
		switch random.IntN(5) {
		case 0:
			return text(depth) + oneOf(" = null", " != null")
		case 3:
			return "length(" + text(depth) + ")" + oneOf(" = ", " > ", " <= ") + oneOf("4", "length(note)", "i")
		case 1:
			return oneOf("i", "price") + oneOf(" > ", " = ", " != ") + oneOf("1", "10", "i", "'paid'")
		case 2:
			return oneOf(words...) + oneOf(" = ", " != ") + text(depth)
		}
		return text(depth) + oneOf(" = ", " == ", " != ", " <> ", " < ", " >= ") + oneOf(append(words, "'10'", "'1e999'", "code", "10")...)
	}
	text = func(depth int) string {
		if depth == 0 || random.IntN(5) == 0 {
			return oneOf(append(words, "code", "note", "code", "note", "'10'")...)
		}
		n := 2
		if dialect == "postgres" {
			n = 5
		}
		switch random.IntN(n) {
		case 0:
			return "if(" + condition(depth-1) + ", " + text(depth-1) + oneOf("", ", null", ", "+text(depth-1)) + ")"
		case 1:
			return "coalesce(" + text(depth-1) + ", " + text(depth-1) + oneOf("", ", null", ", 'none'") + ")"
		case 2:
			return "trim(" + oneOf(text(depth-1), "i", "price") + ")"
		case 3:
			return "(" + text(depth-1) + " + '-' + " + oneOf("i", "price", text(depth-1)) + ")"
		}
		return "concat(" + text(depth-1) + ", " + oneOf("i", "price", "code", "null", "5", "0.25", "length("+text(depth-1)+")", text(depth-1)) + ")"
	}

	query := "SELECT code, note, i, price FROM " + table
	columns := []string{"code", "note", "i", "price"}
	d, _ := dbdialect.For(dialect)
	kinds, err := describeQueryColumns(context.Background(), uri, query, d)
	if err != nil {
		t.Fatal(err)
	}
	// What a rule computes is read by the rules after it.
	rules := []TransformRule{
		{Type: "add_column", Name: "state", Expression: "if(code = 'paid', 'done', note)"},
		{Type: "add_column", Name: "again", Expression: "coalesce(state, 'none')"},
		{Type: "add_column", Name: "count", Expression: "if(again != 'done', i * 2, 0)"},
		{Type: "replace_values", Column: "again", Mapping: map[string]string{"none": "nothing", "1.0": "one"}},
	}
	first := len(rules)
	tried := 0
	for len(rules) < first+300 {
		if tried++; tried > 3000 {
			t.Fatalf("only %d of %d expressions compiled", len(rules), tried)
		}
		expr := text(1 + random.IntN(3))
		switch random.IntN(8) {
		case 0:
			expr = oneOf("shop-a", "'shop a'", "42", "code", "not-started", "a + b", "note + 'x", "'a' + 'b'", "price + i", "true")
		case 1:
			expr = oneOf("code", "i", "price") + oneOf("+", " + ") + oneOf("note", "' - '", "word", "7") + " + " + oneOf("i", "code", "''", "")
		case 2, 3:
			expr = "if(" + condition(2) + ", 1, 0)"
		case 4:
			expr = "length(" + oneOf("i", "price", text(1)) + ")" + oneOf("", " * 2", " % 3")
		}
		rule := TransformRule{Type: "add_column", Name: fmt.Sprintf("r%d", len(rules)), Expression: expr}
		if _, ok := compilePrefixToSQLTyped([]TransformRule{rule}, query, columns, dialect, kinds); ok {
			rules = append(rules, rule)
		}
	}
	rules = append(rules, TransformRule{Type: "filter_rows", Condition: "state != done"})
	compiled, ok := compilePrefixToSQLTyped(rules, query, columns, dialect, kinds)
	if !ok {
		t.Fatal("the rules compile one by one and not together")
	}
	inSQL, err := QueryDatabase(uri, compiled.Query)
	if err != nil {
		t.Fatal(err)
	}
	inGo, err := QueryDatabase(uri, query)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApplyTransforms(rules, inGo); err != nil {
		t.Fatal(err)
	}
	if len(inSQL.Rows) != len(inGo.Rows) || len(inGo.Rows) == 0 {
		t.Fatalf("the database gave %d rows, the engine %d", len(inSQL.Rows), len(inGo.Rows))
	}
	texts, nulls, different := 0, 0, map[string]bool{}
	for i, want := range inGo.Rows {
		for _, rule := range rules[:len(rules)-1] {
			name := rule.Name + rule.Column
			a, b := want[name], inSQL.Rows[i][name]
			if a == nil && b == nil {
				nulls++
				continue
			}
			x, isNumber := a.(float64)
			y, alsoNumber := b.(float64)
			if length, ok := a.(int); ok {
				a = int64(length) // what the driver has for any whole number
			}
			if a != b && !(isNumber && alsoNumber && x == y) {
				t.Errorf("%s\n  on %q %q %v %v: engine %#v, database %#v", rule.Expression, want["code"], want["note"], want["i"], want["price"], a, b)
			}
			texts++
			different[fmt.Sprint(a)] = true
		}
	}
	if texts < 1000 || nulls < 100 || len(different) < 25 {
		t.Errorf("compared %d values, %d of them different, and %d nulls: too few to prove anything", texts, len(different), nulls)
	}
	joined := 0
	for _, rule := range rules {
		if strings.Contains(rule.Expression, "concat(") {
			joined++
		}
	}
	t.Logf("%d expressions of %d tried, %d with concat, %d values and %d nulls", len(rules), tried, joined, texts, nulls)
}

// The rules after it work on a length as on a column of whole numbers, and a
// column of whole numbers can store it.
func TestALengthIsAWholeNumber(t *testing.T) {
	for dialect, uri := range map[string]string{"postgres": os.Getenv("BROKOLI_TEST_POSTGRES_URL"), "mysql": os.Getenv("BROKOLI_TEST_MYSQL_URL")} {
		t.Run(dialect, func(t *testing.T) {
			if uri == "" {
				t.Skip("no database")
			}
			const query = "SELECT 'a' AS code, 'one' AS note, 3 AS i UNION ALL SELECT 'a', 'three', 9007199254740993 UNION ALL SELECT 'b', NULL, 2 UNION ALL SELECT 'b', 'fourteen', NULL"
			d, _ := dbdialect.For(dialect)
			kinds, err := describeQueryColumns(t.Context(), uri, query, d)
			if err != nil {
				t.Fatal(err)
			}
			rules := []TransformRule{
				{Type: "add_column", Name: "size", Expression: "length(note)"},
				{Type: "add_column", Name: "same", Expression: "(i)"},
				{Type: "filter_rows", Condition: "size != 3"},
				{Type: "filter_rows", Condition: "same != 5"},
				{Type: "aggregate", GroupBy: []string{"code"}, AggFields: []AggField{
					{Column: "size", Function: "sum", Alias: "sizes"}, {Column: "size", Function: "max", Alias: "largest"}, {Column: "same", Function: "sum", Alias: "sum"},
				}},
			}
			plan, ok := planTransformRules(rules)
			if !ok {
				t.Fatal("no plan")
			}
			compiled, ok := compilePlanToSQL(plan, query, []string{"code", "note", "i"}, dialect, kinds)
			if !ok {
				t.Fatal("the rules do not compile")
			}
			inSQL, err := QueryDatabase(uri, "SELECT * FROM ("+compiled.Query+") AS x ORDER BY code")
			if err != nil {
				t.Fatal(err)
			}
			inGo, err := QueryDatabase(uri, query)
			if err != nil {
				t.Fatal(err)
			}
			if err := ApplyTransforms(rules, inGo); err != nil {
				t.Fatal(err)
			}
			if got, want := fmt.Sprint(inSQL.Rows), fmt.Sprint(inGo.Rows); got != want {
				t.Errorf("the database gave %s, the engine %s", got, want)
			}

			lengths, ok := compilePrefixToSQLTyped(rules[:2], query, []string{"code", "note", "i"}, dialect, kinds)
			if !ok {
				t.Fatal("the first rules do not compile")
			}
			types, err := queryColumnTypes(t.Context(), uri, lengths.Query, d)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range types[3:] {
				if !keepsValue(d, c.DatabaseTypeName(), "BIGINT") {
					t.Errorf("%s is a %s, which a BIGINT column does not take", c.Name(), c.DatabaseTypeName())
				}
			}
		})
	}
}
