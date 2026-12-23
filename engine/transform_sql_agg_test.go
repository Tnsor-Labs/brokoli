package engine

import (
	"context"
	"database/sql"
	"os"
	"reflect"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// Aggregates run both ways and are compared, like the row-wise rules. The Go
// implementation goes through float64 and treats a group with nothing
// convertible in it as zero rather than null, so the generated SQL has to do
// both; anything that cannot be shown to match is refused.
func TestTransformSQLAggregateDifferential(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	runAggregateDifferentialCorpus(t, uri, "postgres")
}

// The aggregate corpus has no per-backend divergences today: every
// expectation is shared, and a backend that needs an override gets it the
// way the prefix corpus grants one -- with the reason written down.
func runAggregateDifferentialCorpus(t *testing.T, uri, dialectName string) {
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
	srcCols := []string{"id", "name", "city", "amount", "note", "flag"}

	kinds, err := describeQueryColumns(context.Background(), uri, srcQuery, d)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		rules        []TransformRule
		wantCompiled bool
		why          string
	}{
		{
			name: "count by a text column",
			rules: []TransformRule{{Type: "aggregate", GroupBy: []string{"city"},
				AggFields: []AggField{{Function: "count", Column: "id"}}}},
			wantCompiled: true,
		},
		{
			name: "min and max over a numeric column",
			rules: []TransformRule{{Type: "aggregate", GroupBy: []string{"city"},
				AggFields: []AggField{{Function: "min", Column: "amount"}, {Function: "max", Column: "amount"}}}},
			wantCompiled: true,
		},
		{
			name: "aliases are honoured",
			rules: []TransformRule{{Type: "aggregate", GroupBy: []string{"city"},
				AggFields: []AggField{{Function: "count", Column: "id", Alias: "n"}}}},
			wantCompiled: true,
		},
		{
			name: "a filter before the aggregate",
			rules: []TransformRule{
				{Type: "filter_rows", Condition: "name != alice"},
				{Type: "aggregate", GroupBy: []string{"city"}, AggFields: []AggField{{Function: "count", Column: "id"}}},
			},
			wantCompiled: true,
		},
		{
			name: "grouping by a renamed text column",
			rules: []TransformRule{
				{Type: "rename_columns", Mapping: map[string]string{"city": "town"}},
				{Type: "aggregate", GroupBy: []string{"town"}, AggFields: []AggField{{Function: "count", Column: "id"}}},
			},
			wantCompiled: true,
		},
		{
			name: "sum and avg over an integer column",
			rules: []TransformRule{{Type: "aggregate", GroupBy: []string{"city"},
				AggFields: []AggField{{Function: "sum", Column: "id"}, {Function: "avg", Column: "id"}}}},
			wantCompiled: true,
		},
		{
			name: "sum over a decimal column is refused",
			rules: []TransformRule{{Type: "aggregate", GroupBy: []string{"city"},
				AggFields: []AggField{{Function: "sum", Column: "amount"}}}},
			wantCompiled: false,
			why: "the database adds decimals, the engine the float64 nearest to each, so the totals can " +
				"differ in the last bit",
		},
		{
			name: "avg over a decimal column is refused",
			rules: []TransformRule{{Type: "aggregate", GroupBy: []string{"city"},
				AggFields: []AggField{{Function: "avg", Column: "amount"}}}},
			wantCompiled: false,
			why:          "same as sum",
		},
		{
			name: "grouping by a numeric column is refused",
			rules: []TransformRule{{Type: "aggregate", GroupBy: []string{"amount"},
				AggFields: []AggField{{Function: "count", Column: "id"}}}},
			wantCompiled: false,
			why: "Go groups on the rendered value, so 10.50 and 10.5 are different groups where " +
				"SQL considers them one",
		},
		{
			name: "min over a text column is refused",
			rules: []TransformRule{{Type: "aggregate", GroupBy: []string{"city"},
				AggFields: []AggField{{Function: "min", Column: "name"}}}},
			wantCompiled: false,
			why:          "toAggFloat skips values that do not parse; a SQL cast would error on the first one",
		},
		{
			name: "a rule after the aggregate is refused",
			rules: []TransformRule{
				{Type: "aggregate", GroupBy: []string{"city"}, AggFields: []AggField{{Function: "count", Column: "id"}}},
				{Type: "drop_columns", Columns: []string{"count_id"}},
			},
			wantCompiled: false,
			why:          "it runs against grouped output, whose columns the prefix compiler has not typed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, ok := planTransformRules(tc.rules)
			if !ok {
				t.Fatalf("planTransformRules refused %v", tc.rules)
			}
			compiled, gotCompiled := compilePlanToSQL(plan, srcQuery, srcCols, dialectName, kinds)
			if gotCompiled != tc.wantCompiled {
				if tc.wantCompiled {
					t.Fatalf("compiler declined a case this test expects it to push down")
				}
				t.Fatalf("compiler pushed down a case that is not proven equivalent (%s)", tc.why)
			}
			if !tc.wantCompiled {
				t.Logf("not pushed down, by design: %s", tc.why)
				return
			}

			goDS, err := QueryDatabase(uri, srcQuery)
			if err != nil {
				t.Fatal(err)
			}
			if err := ApplyTransforms(tc.rules, goDS); err != nil {
				t.Fatalf("go executor: %v", err)
			}
			sqlDS, err := QueryDatabase(uri, compiled.Query)
			if err != nil {
				t.Fatalf("generated SQL failed: %v\n%s", err, compiled.Query)
			}

			if !reflect.DeepEqual(compiled.Columns, goDS.Columns) {
				t.Errorf("column order differs:\n  sql %v\n  go  %v", compiled.Columns, goDS.Columns)
			}
			got := normalize(compiled.Columns, sqlDS.Rows)
			want := normalize(goDS.Columns, goDS.Rows)
			if len(got) != len(want) {
				t.Fatalf("group count differs: sql %d, go %d\n%s\n sql=%v\n go =%v",
					len(got), len(want), compiled.Query, got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("group %d differs:\n  sql %s\n  go  %s\n\n%s", i, got[i], want[i], compiled.Query)
				}
			}
		})
	}
}

// sum and avg over a float column are refused because the database's float
// addition is not associative, and that refusal should rest on a measurement
// rather than on the general principle. The engine's own sum has no order:
// see TestAnExactSumHasNoOrder.
//
// The measurement is not "the two disagree today" -- with a plain sequential
// scan they agree, because the database happens to aggregate in the order the
// engine reads. It is that the answer depends on an order the database is free
// to choose: the same four values summed in a different order give a different
// result, and not in the last bits.
//
// A parallel aggregate, an index scan, or a merge join upstream is enough to
// change that order. Pushing sum down would make the result depend on the
// query plan, which is not a property anyone should have to reason about.
func TestADatabaseFloatSumIsOrderSensitive(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	db, err := sql.Open("pgx", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, s := range []string{
		`DROP TABLE IF EXISTS brokoli_sum_order`,
		`CREATE TABLE brokoli_sum_order (v float8)`,
		`INSERT INTO brokoli_sum_order VALUES (1e16), (1.0), (-1e16), (1.0)`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _, _ = db.Exec(`DROP TABLE IF EXISTS brokoli_sum_order`) })

	var asStored, reordered float64
	if err := db.QueryRow(`SELECT SUM(v) FROM brokoli_sum_order`).Scan(&asStored); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT SUM(v) FROM (SELECT v FROM brokoli_sum_order ORDER BY v) t`).Scan(&reordered); err != nil {
		t.Fatal(err)
	}

	if asStored == reordered {
		t.Fatalf("summation is no longer order-sensitive on this server (%v both ways), "+
			"so the refusal of sum in compileAggregateToSQL needs revisiting", asStored)
	}
	t.Logf("same four values, two orders: %v and %v", asStored, reordered)
}

// Integers past 2^53 have no float64 of their own. Both sides add them
// exactly and round the total once, so they agree.
func TestSumOfLargeIntegersMatchesTheDatabase(t *testing.T) {
	for dialect, env := range map[string]string{"postgres": "BROKOLI_TEST_POSTGRES_URL", "mysql": "BROKOLI_TEST_MYSQL_URL"} {
		t.Run(dialect, func(t *testing.T) {
			uri := os.Getenv(env)
			if uri == "" {
				t.Skipf("%s not set", env)
			}
			driver, dsn, err := DetectDriver(uri)
			if err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open(driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close() //nolint:errcheck
			const table = "brokoli_big_sums"
			t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
			for _, stmt := range []string{
				"DROP TABLE IF EXISTS " + table,
				"CREATE TABLE " + table + " (grp varchar(10), v bigint)",
				"INSERT INTO " + table + ` VALUES
					('odd', 9007199254740993), ('odd', 9007199254740993), ('odd', 1),
					('huge', 9223372036854775807), ('huge', 9223372036854775807), ('huge', -5),
					('cancel', 9223372036854775807), ('cancel', -9223372036854775807), ('cancel', 3),
					('null', NULL)`,
			} {
				if _, err := db.Exec(stmt); err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			query := "SELECT grp, v FROM " + table
			d, _ := dbdialect.For(dialect)
			kinds, err := describeQueryColumns(context.Background(), uri, query, d)
			if err != nil {
				t.Fatal(err)
			}
			rules := []TransformRule{{Type: "aggregate", GroupBy: []string{"grp"},
				AggFields: []AggField{{Function: "sum", Column: "v"}, {Function: "avg", Column: "v"}}}}
			plan, _ := planTransformRules(rules)
			compiled, ok := compilePlanToSQL(plan, query, []string{"grp", "v"}, dialect, kinds)
			if !ok {
				t.Fatal("a sum over a bigint did not compile")
			}
			inGo, err := QueryDatabase(uri, query)
			if err != nil {
				t.Fatal(err)
			}
			if err := ApplyTransforms(rules, inGo); err != nil {
				t.Fatal(err)
			}
			inSQL, err := QueryDatabase(uri, compiled.Query)
			if err != nil {
				t.Fatalf("%v\n%s", err, compiled.Query)
			}
			numbers := func(rows []common.DataRow) map[any][2]float64 {
				out := map[any][2]float64{}
				for _, r := range rows {
					sum, _ := toAggFloat(r["sum_v"])
					avg, _ := toAggFloat(r["avg_v"])
					out[r["grp"]] = [2]float64{sum, avg}
				}
				return out
			}
			got, want := numbers(inSQL.Rows), numbers(inGo.Rows)
			if !reflect.DeepEqual(got, want) || len(want) != 4 || want["cancel"][0] != 3 {
				t.Errorf("database %v, engine %v", got, want)
			}
		})
	}
}
