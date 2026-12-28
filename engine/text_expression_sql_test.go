package engine

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/rand/v2"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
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
	oneOf := func(s ...string) string { return s[random.IntN(len(s))] }
	var expression, condition func(depth int) string
	condition = func(depth int) string {
		if depth > 0 && random.IntN(3) == 0 {
			switch c := condition(depth - 1); random.IntN(3) {
			case 0:
				return "not (" + c + ")"
			case 1:
				return "(" + c + ") and (" + condition(depth-1) + ")"
			default:
				return "(" + c + ") or (" + condition(depth-1) + ")"
			}
		}
		if random.IntN(6) == 0 {
			return expression(depth) + oneOf(" = null", " != null")
		}
		return expression(depth) + oneOf(" = ", " == ", " != ", " <> ", " < ", " <= ", " > ", " >= ") + expression(depth)
	}
	expression = func(depth int) string {
		if depth == 0 || random.IntN(5) == 0 {
			return oneOf(leaves...)
		}
		switch random.IntN(12) {
		case 2:
			if dialect == "postgres" {
				return "round(" + expression(depth-1) + oneOf("", ", 2", ", 15", ", 7 - 3") + ")"
			}
		case 0:
			return "if(" + condition(depth-1) + ", " + expression(depth-1) + oneOf("", ", null", ", "+expression(depth-1)) + ")"
		case 1:
			return "coalesce(" + expression(depth-1) + ", " + expression(depth-1) + oneOf("", ", null", ", 0") + ")"
		}
		op := oneOf(" + ", " - ", " * ", " / ", " % ")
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
	// A column computed from another one, which can be a NaN itself.
	rules := []TransformRule{
		{Type: "add_column", Name: "own", Expression: "coalesce(tiny, i)"},
		{Type: "add_column", Name: "own_product", Expression: "own * 3"},
		{Type: "add_column", Name: "own_order", Expression: "if(own < 0.2, 1, 2)"},
		// Whole numbers past what a double and a 64-bit integer hold.
		{Type: "add_column", Name: "rest", Expression: "i % 10"},
		{Type: "add_column", Name: "rest_of_it", Expression: "-i % (s - 32767)"},
		{Type: "add_column", Name: "rest_by_large", Expression: "(i * 3 + s) % 9007199254740993"},
		{Type: "add_column", Name: "rest_of_small", Expression: "s % (i * 4096)"},
		{Type: "add_column", Name: "rest_of_floor", Expression: "floor(s / 3) % 2"},
		{Type: "add_column", Name: "rest_of_rest", Expression: "i % 1e17 % 7"},
	}
	if dialect == "postgres" {
		// Halves, what is just below one, and the digits past a double's.
		for i, e := range []string{"s + 0.5", "s - 0.5", "s * 0.49999999999999994", "s * 1.005", "s * 2.675", "s * 0.285", "s * 1.115", "s * 4503599627370497.5", "own * 1.005", "s * -0.3"} {
			for j, places := range []string{"", ", 1", ", 2", ", 3", ", 14"} {
				rules = append(rules, TransformRule{Type: "add_column", Name: fmt.Sprintf("round_%d_%d", i, j), Expression: "round(" + e + places + ")"})
			}
		}
	}
	first := len(rules)
	tried := 0
	for len(rules) < first+300 {
		if tried++; tried > 3000 {
			t.Fatalf("only %d of %d expressions compiled", len(rules), tried)
		}
		rule := TransformRule{Type: "add_column", Name: fmt.Sprintf("r%d", len(rules)), Expression: "(" + expression(random.IntN(5)) + ")"}
		if _, err := parseTextExpression(rule.Expression, columns); err != nil {
			continue // without a column it is a text: "(1)"
		}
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
			x, isNumber := toFloat(a)
			y, alsoNumber := toFloat(b)
			same := math.Float64bits(x) == math.Float64bits(y) || math.IsNaN(x) && math.IsNaN(y)
			if !isNumber || !alsoNumber || !same {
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
	scope := sqlScope{Dialect: d, cols: cols, require: func(string) {}}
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
		"i % 2":                              true,
		"i * i % 2":                          false, // past what PostgreSQL divides exactly
		"i % 2.5":                            false,
		"d % 2":                              false,
		"f % 2":                              false,
		"i % (2 % i)":                        true,
		"1e290 * (i % 1e290)":                false, // past the largest double
		"i * null":                           false,
		"i":                                  true, // a word, not the column
		"(i + 1)":                            true,
		"abs(i)":                             true,
		"ceil(d) / 3":                        true,
		"i / floor(d)":                       true,
		"floor(f)":                           false,
		"abs(t)":                             false,
		"abs(i % 2)":                         true,
		"round(d)":                           true,
		"round(i / 3, 2)":                    true,
		"round(d, 3 - 1)":                    true,
		"round(d, -2)":                       false,
		"round(d, '2')":                      true,
		"round(d, i)":                        false,
		"round(d, coalesce(i, 2))":           false,
		"round(d, 1.5)":                      false, // always null
		"round(d, 16)":                       false,
		"round(d, null)":                     false,
		"round(f)":                           false,
		"round(t, 2)":                        false,
		"round(i * 1e275, 10)":               false, // past the largest double on the way
		"1e255 / round(d, 2) * i":            true,  // a rounded number is at least 0.01
		"1e255 / round(d, 15) * i":           false,
		"round(1e-200 * i) * 1e299 * 100":    false, // and can be larger than what it was
		"1e290 / floor(d)":                   true,  // not closer to zero than 1
		"1e200 * 1e99 * ceil(1e-90 * i) * i": false, // ceil can give 1
		"i * " + strings.Repeat("(i - ", 150) + "i" + strings.Repeat(")", 150): true,
		"i" + strings.Repeat(" - i", 1000):                                     false, // too long
		"(i)":                                                                  true,
		"(f)":                                                                  false,
		"if(i > 2, d, i)":                                                      true,
		"if(i > 2, null, 1)":                                                   true,
		"if(i > 2 and not d = i, 1)":                                           true,
		"if(d = null or true, 1)":                                              true,
		"coalesce(d, 0) * i":                                                   true,
		"if(i > 2, null)":                                                      false, // null has no type
		"coalesce(null, null)":                                                 true,  // and so is this
		"i > 2":                                                                false, // a boolean
		"(i > 2) + 1":                                                          false,
		"if(i, 1)":                                                             false,
		"if(b, 1)":                                                             false,
		"if(i > f, 1)":                                                         false,
		"if(f = null, 1)":                                                      false,
		"if(t = 'a', 1)":                                                       true,
		"if('a' != t, 1)":                                                      true,
		"if(i = 'a', 1)":                                                       true,
		"if(t = '10', 1)":                                                      false, // '10.0' equals it in the engine
		"if(t = '1e999', 1)":                                                   false,
		"if(t = 'NaN', 1)":                                                     false,
		"if(t = 10, 1)":                                                        false,
		"if(t = i, 1)":                                                         false,
		"if(t = t, 1)":                                                         false,
		"if(t < 'a', 1)":                                                       false, // the engine has 10 before '!'
		"if(b = 'a', 1)":                                                       false,
		"if(t != null, 1)":                                                     true,
		"if(b != null, 1)":                                                     false,
		"if(if(i > 2, 'a', 'b') = t, 1)":                                       true,
		"if(if(i > 2, 'a', '1') = t, 1)":                                       false,
		"coalesce(t, 'none')":                                                  true,
		"coalesce(i, 'none')":                                                  false, // numbers and text in one column
		"concat(t, '-', i, d, 5)":                                              true,
		"concat(t, f)":                                                         false,
		"concat(t, n)":                                                         false,
		"concat(t, i * 2)":                                                     false,
		"concat(t, null)":                                                      false,
		"concat(t, b)":                                                         false,
		"t + '-' + i":                                                          true,
		"t + ' ' + i":                                                          true,
		"t + d + 5":                                                            true,
		"t + f":                                                                false,
		"t + b":                                                                false,
		"t" + strings.Repeat(" + t", 600):                                      false, // too long
		"if(i * 2 = null, 1)":                                                  true,
		"shop-a":                                                               true,
		"C:\\\\temp":                                                           false,
		"trim(t) + 'x'":                                                        true,
		"trim(i)":                                                              true,
		"upper(t)":                                                             false,
		"length(t)":                                                            true,
		"length(trim(t)) * 2":                                                  true,
		"length(i)":                                                            true,
		"length(f)":                                                            false,
		"length(b)":                                                            false,
		"length(upper(t))":                                                     false,
		"length(null)":                                                         true, // a text: it has no column
		"length(null + t)":                                                     false,
		"concat(t, length(t))":                                                 true,
		"coalesce(length(t), 'none')":                                          false,
		"concat(t, 'a\\b')":                                                    false,
		"concat(t" + strings.Repeat(", t", 600) + ")": false, // too long
		"if(not t, 1)":                    false,
		"if(i > 2 or t, 1)":               false,
		"if(i > 2, 'a', 'b')":             true,
		"if(i > 2, 1, t)":                 false,
		"coalesce(t, 1)":                  false,
		"if(i > 2, i, 1e290) * 1e20":      false, // past the largest double
		"1 / if(i > 2, i, 1e-280) * 1e20": false,
		"if(null = i, 1)":                 true,
	} {
		if _, got := compileTextExpression(expr, names, scope); got != want {
			t.Errorf("%.40s: compiled is %v, want %v", expr, got, want)
		}
	}
}

// A database that is not UTF-8 can read these characters as others.
func TestTextWithOtherLettersAsksTheConnection(t *testing.T) {
	d, _ := dbdialect.For("postgres")
	cols := map[string]sqlColumnRef{"t": {Ident: `"t"`, Kind: kindText}}
	for expr, want := range map[string]string{
		"trim(t)": trimmedSpace(), "concat(t, 'é')": "é", "if(t = 'é', 1)": "é", "t + é": "é", "concat(t, 'e')": "", "length(t)": "é",
	} {
		var asked []string
		_, ok := compileTextExpression(expr, []string{"t"}, sqlScope{Dialect: d, cols: cols, require: func(q string) { asked = append(asked, q) }})
		if !ok || (len(asked) > 0) != (want != "") || want != "" && !strings.Contains(asked[0], want) {
			t.Errorf("%s: compiled is %v, and asks %q", expr, ok, asked)
		}
	}
}

// The engine has a value that an expression only passes on in the column's own
// type, "2.50" and not 2.5, so a filter on it stays with the engine.
func TestAFilterOnAPassedOnValueIsNotCompiled(t *testing.T) {
	kinds := map[string]sqlColumnKind{"d": kindDecimal, "i": kindInteger, "t": kindText}
	for expr, want := range map[string]bool{"(d)": false, "coalesce(d, 0)": false, "if(d > 1, d, 0)": false, "d * 1": true, "coalesce(i, 0)": false, "(i)": true, "coalesce(length(t), 0)": false, "length(t)": true} {
		_, got := compilePrefixToSQLTyped([]TransformRule{
			{Type: "add_column", Name: "x", Expression: expr}, {Type: "filter_rows", Condition: "x > 2"},
		}, "SELECT d, i, t FROM t", []string{"d", "i", "t"}, "postgres", kinds)
		if got != want {
			t.Errorf("%s: compiled is %v, want %v", expr, got, want)
		}
	}
}

// With this setting PostgreSQL writes a double with 15 digits, and a number
// rounded from that text can be another one.
func TestRoundRunsInTheEngineWhenDoublesAreCut(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	at, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	options := at.RawQuery
	transform := models.Node{ID: "clean", Type: models.NodeTypeTransform, Config: map[string]any{"rules": []any{
		map[string]any{"type": "add_column", "name": "r", "expression": "if(round(i / 3, 2) > 1, 1, 2)"},
	}}}
	r := &Runner{ctx: context.Background(), pipe: &models.Pipeline{
		Nodes: []models.Node{transform, {ID: "save", Type: models.NodeTypeSinkDB}},
		Edges: []models.Edge{{From: "clean", To: "save"}},
	}}
	for setting, want := range map[string]bool{"": true, "&extra_float_digits=3": true, "&extra_float_digits=0": false} {
		at.RawQuery = options + setting
		_, got := r.composeTransformOntoTableRef(transform, &TableRef{
			ConnURI: at.String(), Query: "SELECT 5::bigint AS i", Columns: []string{"i"}, Dialect: "postgres",
		})
		if got != want {
			t.Errorf("with %q it is pushed down: %v, want %v", setting, got, want)
		}
	}
}
