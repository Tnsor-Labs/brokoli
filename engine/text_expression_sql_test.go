package engine

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

func TestAddColumnInTheDatabasePostgres(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	db, err := sql.Open("pgx", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runAddColumnDifferential(t, db, uri, "postgres", "NUMERIC", "(20, 'NaN', 'NaN', 3)")
}

func TestAddColumnInTheDatabaseMySQL(t *testing.T) {
	uri := mysqlTestURI(t)
	runAddColumnDifferential(t, openMySQLForTest(t, uri), uri, "mysql", "DECIMAL", "(20, NULL, 1, 3)")
}

// Random expressions over the numbers most likely to tell the two sides
// apart: the ends of a 64-bit integer, values that no double holds exactly,
// the largest and the smallest decimals, zeros to divide by and nulls. Every
// result has to be the same double, to the last bit.
func runAddColumnDifferential(t *testing.T, db *sql.DB, uri, dialect, decimal, extraRow string) {
	const table = "brokoli_expr_diff"
	most := strings.Repeat("9", 38)
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS " + table,
		"CREATE TABLE " + table + " (i BIGINT, big " + decimal + "(38, 0), tiny " + decimal + "(38, 30), s SMALLINT)",
		"INSERT INTO " + table + " VALUES " + extraRow + `,
			(9223372036854775807, ` + most + `, 0.` + strings.Repeat("0", 29) + `1, 32767),
			(-9223372036854775808, -` + most + `, -99999999.` + strings.Repeat("9", 30) + `, -32768),
			(9007199254740993, 9007199254740993, 0.1, 1),
			(0, 0, 0, 0), (1, 3, 0.3, -1), (NULL, NULL, NULL, NULL), (NULL, 7, -0.7, 10),
			(-123456789012345678, 100, 12.345, 7)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })

	random := rand.New(rand.NewPCG(1, 2))
	leaves := []string{"i", "big", "tiny", "s", "0", "1", "3", "0.1", "1e-7", "1e20", "123456789.125"}
	var expression func(depth int) string
	expression = func(depth int) string {
		if depth == 0 || random.IntN(5) == 0 {
			return leaves[random.IntN(len(leaves))]
		}
		op := []string{" + ", " - ", " * ", " / "}[random.IntN(4)]
		e := expression(depth-1) + op + expression(depth-1)
		return []string{"", "", "-", "abs", "ceil", "floor"}[random.IntN(6)] + "(" + e + ")"
	}

	query := "SELECT i, big, tiny, s FROM " + table
	columns := []string{"i", "big", "tiny", "s"}
	d, _ := dbdialect.For(dialect)
	kinds, err := describeQueryColumns(context.Background(), uri, query, d)
	if err != nil {
		t.Fatal(err)
	}
	var rules []TransformRule
	tried := 0
	for len(rules) < 300 {
		if tried++; tried > 3000 {
			t.Fatalf("only %d of %d expressions compiled", len(rules), tried)
		}
		rule := TransformRule{Type: "add_column", Name: fmt.Sprintf("r%d", len(rules)), Expression: "(" + expression(random.IntN(5)) + ")"}
		if _, ok := compilePrefixToSQLTyped([]TransformRule{rule}, query, columns, dialect, kinds); ok {
			rules = append(rules, rule)
		}
	}
	compiled, ok := compilePrefixToSQLTyped(rules, query, columns, dialect, kinds)
	if !ok {
		t.Fatal("the expressions compile one by one and not together")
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
	if len(inSQL.Rows) != len(inGo.Rows) {
		t.Fatalf("the database gave %d rows, the engine %d", len(inSQL.Rows), len(inGo.Rows))
	}
	numbers, nulls := 0, 0
	for i, want := range inGo.Rows {
		for _, rule := range rules {
			a, b := want[rule.Name], inSQL.Rows[i][rule.Name]
			if a == nil && b == nil {
				nulls++
				continue
			}
			x, isNumber := toAggFloat(a)
			y, alsoNumber := toAggFloat(b)
			if !isNumber || !alsoNumber || math.Float64bits(x) != math.Float64bits(y) {
				t.Errorf("%s\n  on %v %v %v %v: engine %v, database %v", rule.Expression,
					want["i"], want["big"], want["tiny"], want["s"], a, b)
			}
			numbers++
		}
	}
	if numbers < 1000 || nulls < 100 {
		t.Errorf("compared %d numbers and %d nulls, too few to prove anything", numbers, nulls)
	}
	t.Logf("%d expressions of %d tried, %d numbers and %d nulls", len(rules), tried, numbers, nulls)
}

func TestCompileTextExpressionRefuses(t *testing.T) {
	d, _ := dbdialect.For("postgres")
	cols := map[string]sqlColumnRef{
		"i": {Ident: `"i"`, Kind: kindInteger}, "f": {Ident: `"f"`, Kind: kindDouble},
		"n": {Ident: `"n"`, Kind: kindNumeric}, "d": {Ident: `"d"`, Kind: kindDecimal},
		"t": {Ident: `"t"`, Kind: kindText}, "b": {Ident: `"b"`},
	}
	names := []string{"i", "f", "n", "d", "t", "b"}
	for expr, want := range map[string]bool{
		"i * 2":                              true,
		"d / i":                              true,
		"-i":                                 true,
		"i * 1e200":                          true,
		"i * 1e200 * 1e80":                   true,
		"i * 1e290 * 1e9":                    false, // past the largest double
		"i / 1e290 / 1e9":                    false, // too close to zero
		"i * 1e-310":                         false,
		"f * 2":                              false, // f can be any double
		"n * 2":                              false,
		"t * 2":                              false,
		"b * 2":                              false,
		"i % 2":                              false,
		"i > 2":                              false,
		"i * null":                           false,
		"i":                                  false, // a word, not the column
		"(i)":                                false, // the column's own value, not a double
		"(d)":                                false,
		"(i + 1)":                            true,
		"abs(i)":                             true,
		"ceil(d) / 3":                        true,
		"i / floor(d)":                       true,
		"floor(f)":                           false,
		"abs(t)":                             false,
		"abs(i % 2)":                         false,
		"round(d)":                           false,
		"coalesce(i, 1)":                     false,
		"1e290 / floor(d)":                   true,  // not closer to zero than 1
		"1e200 * 1e99 * ceil(1e-90 * i) * i": false, // ceil can give 1
		"i * " + strings.Repeat("(i - ", 150) + "i" + strings.Repeat(")", 150): true,
		"i" + strings.Repeat(" - i", 1000):                                     false, // too long
	} {
		if _, got := compileTextExpression(expr, names, cols, d); got != want {
			t.Errorf("%.40s: compiled is %v, want %v", expr, got, want)
		}
	}
}
