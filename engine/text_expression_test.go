package engine

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

func addColumnOf(t *testing.T, expr string, row common.DataRow) any {
	t.Helper()
	ds := &common.DataSet{Rows: []common.DataRow{row}}
	for name := range row {
		ds.Columns = append(ds.Columns, name)
	}
	if err := ApplyTransforms([]TransformRule{{Type: "add_column", Name: "out", Expression: expr}}, ds); err != nil {
		t.Fatalf("%s: %v", expr, err)
	}
	return ds.Rows[0]["out"]
}

func TestAddColumnComputes(t *testing.T) {
	for expr, want := range map[string]any{
		// Precedence, parentheses, signs.
		"a + b * c":             14.0,
		"(a + b) * c":           20.0,
		"a - b - c":             -5.0,
		"c / a / a":             1.0,
		"-a + c":                2.0,
		"a * -b":                -6.0,
		"b % a":                 1.0,
		"2 * (a + 1.5e1)":       34.0,
		"unit-price * 2 + unit": 27.0, // the longest column name wins
		"net price*a":           8.0,
		"price * a":             21.0, // a decimal arrives as text
		"(price + price)":       21.0,
		"1 + 2 * 3":             7.0,
		"big * 2 - big":         9007199254740992.0,
		// No number, no text in its place.
		"a / zero + 1": nil,
		"a % zero":     nil,
		"a * name + 1": nil,
		"a * none + 1": nil,
		"-none":        nil,
		"1e308 * 10":   nil,
		// Comparisons and conditions.
		"a < b":                             true,
		"a >= b":                            false,
		"price == 10.5":                     true,
		"name = 'Ana'":                      true,
		"name <> 'Ana'":                     false,
		"a = none":                          nil,
		"none = null":                       true,
		"a != null":                         true,
		"day < later":                       true,
		"not a > b":                         true,
		"a > b or yes":                      true,
		"a < b and not yes":                 false,
		"a > b and none = 1":                false, // settled without the null
		"a < b and none = 1":                nil,
		"if(a < b, 'low', 'high')":          "low",
		"if(none > 1, 'x')":                 nil,
		"IF(a = 1, 1, if(a = 2, 'two', 0))": "two",
		// Text.
		"upper(name) + ' (' + a + ')'":          "ANA (2)",
		"name + ' + ' + a":                      "Ana + 2",
		"concat(name, '-', a)":                  "Ana-2",
		"concat(name, none)":                    nil,
		"if(a = 2, 'n', 'm') + name":            "nAna",
		"coalesce(none, name)":                  "Ana",
		"coalesce(none, a) * 2":                 4.0,
		"length(trim('  olá ')) + length(name)": 6.0,
		"lower(name)":                           "ana",
		// Numbers.
		"round(price / 4, 2)":   2.63,
		"round(1.005 * one, 2)": 1.01,
		"round(-2.5 * one)":     -3.0,
		"round(a * 617, -2)":    1200.0,
		"abs(a - b * c)":        10.0,
		"floor(price)":          10.0,
		"ceil(price)":           11.0,
	} {
		row := common.DataRow{
			"a": int64(2), "b": 3.0, "c": 4, "price": "10.50", "unit-price": 12.0, "unit": 3, "net price": 4,
			"zero": 0, "one": 1, "name": "Ana", "none": nil, "yes": true, "big": int64(1) << 53,
			"day": time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), "later": time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC),
		}
		if got := addColumnOf(t, expr, row); got != want {
			t.Errorf("%s = %#v, want %#v", expr, got, want)
		}
	}
}

// What is not a computation over the columns stays text, as it always was.
func TestAddColumnKeepsText(t *testing.T) {
	for expr, want := range map[string]any{
		"manual_import":      "manual_import",
		"a":                  "a",
		"'quoted'":           "quoted",
		"a-z":                "a-z",
		"not-started":        "not-started",
		"-5":                 "-5",
		"(pending)":          "(pending)",
		"10.0.0.1":           "10.0.0.1",
		"v1.2-rc":            "v1.2-rc",
		"see (a, missing)":   "see (a, missing)",
		"a * missing":        "a * missing",
		"a *":                "a *",
		"(a * 2":             "(a * 2",
		"upper(a, started)":  "upper(a, started)",
		"a * 'text'":         "a * 'text'",
		"a < null":           "a < null",
		"name + ' ' + a":     "Ana 2",
		"a + a":              "22",
		"round(a, 1, 2) * 1": "round(a, 1, 2) * 1",
	} {
		row := common.DataRow{"a": int64(2), "started": 1, "name": "Ana"}
		if got := addColumnOf(t, expr, row); got != want {
			t.Errorf("%q = %#v, want %#v", expr, got, want)
		}
	}
}

func TestAnExpressionNestedTooDeeplyIsRefused(t *testing.T) {
	deep := strings.Repeat("(", 100_000) + "a" + strings.Repeat(")", 100_000)
	if _, err := parseTextExpression(deep, []string{"a"}); err == nil || !strings.Contains(err.Error(), "too deeply") {
		t.Fatalf("err = %.80v", err)
	}
}

func TestLineageOfAComputedColumn(t *testing.T) {
	origin := map[string][]ColumnRef{}
	for _, c := range []string{"a", "b", "unit-price", "unit", "price"} {
		origin[c] = []ColumnRef{{Node: "src", Column: c}}
	}
	for expr, want := range map[string][]string{
		"if(a>b, unit-price*2, 0)": {"a", "b", "unit-price"},
		"upper(a) + ' price '":     {"a"},
		"a + ' ' + b":              {"a", "b"},
	} {
		var got []string
		for _, ref := range resolveExpressionColumns(expr, origin) {
			got = append(got, ref.Column)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s reads %v, want %v", expr, got, want)
		}
	}
}

func FuzzTextExpression(f *testing.F) {
	for _, seed := range []string{"a + b * (c - 1)", "if(a = null, 'x', upper(b))", "-a--b", "round(a,2)%3", "'", "a <> b and not c"} {
		f.Add(seed)
	}
	row := common.DataRow{"a": 1.5, "b": "text", "c": nil}
	f.Fuzz(func(t *testing.T, src string) {
		if expr, err := parseTextExpression(src, []string{"a", "b", "c"}); err == nil {
			expr.eval(row)
		}
	})
}

func BenchmarkAddColumn(b *testing.B) {
	ds := &common.DataSet{Columns: []string{"qty", "price"}}
	for i := range 100_000 {
		ds.Rows = append(ds.Rows, common.DataRow{"qty": float64(i), "price": 2.5})
	}
	b.ReportAllocs()
	for b.Loop() {
		ds.Columns = ds.Columns[:2]
		if err := addColumn(TransformRule{Name: "total", Expression: "qty * price"}, ds); err != nil {
			b.Fatal(err)
		}
	}
}

func TestAddColumnReadsWholeWords(t *testing.T) {
	row := func() common.DataRow { return common.DataRow{"a": true, "b": true, "n": 3.0} }
	for expression, want := range map[string]any{
		"not not a":      true,
		"(--n)":          3.0,
		"(a and b)":      true,
		"(aand b)":       "(aand b)",
		"(n > 2and b)":   "(n > 2and b)",
		"(n > 2 and b)":  true,
		"concat(n, nil)": "concat(n, nil)",
	} {
		if got := addColumnOf(t, expression, row()); got != want {
			t.Errorf("%s gives %#v, want %#v", expression, got, want)
		}
	}
	// A column can have a keyword's name.
	if got := addColumnOf(t, "not * 2", common.DataRow{"not": 4.0}); got != 8.0 {
		t.Errorf("a column named not gives %#v", got)
	}
}
