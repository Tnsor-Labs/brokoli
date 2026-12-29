package engine

import (
	"database/sql"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

type typeCopy struct {
	from, to string
	values   []string
	inSQL    bool   // the database makes the copy
	expr     string // what to store instead of v
}

func TestCopiesBetweenTypesPostgres(t *testing.T) {
	at := []string{"'2020-07-02 03:04:05.5+02'"}
	runTypeCopies(t, "pgx", os.Getenv("BROKOLI_TEST_POSTGRES_URL"), "v::text || '|'", []typeCopy{
		{"char(6)", "char(6)", []string{"'x'", "'12'"}, true, ""},
		{"char(6)", "text", []string{"'x'", "'12'"}, false, ""},
		{"text", "char(6)", []string{"'x '", "''"}, false, ""},
		{"text", "varchar(9)", []string{"'x '", "'12'"}, true, ""},
		{"bigint", "text", []string{"9007199254740993"}, true, ""},
		{"bigint", "numeric", []string{"9007199254740993"}, true, ""},
		{"bigint", "double precision", []string{"9007199254740993"}, true, ""},
		{"numeric(12,2)", "text", []string{"2.50", "'NaN'"}, true, ""},
		{"numeric(12,2)", "numeric(9,1)", []string{"2.55", "-2.45"}, true, ""},
		{"numeric(12,2)", "double precision", []string{"0.10", "'NaN'"}, true, ""},
		{"numeric(12,2)", "bigint", []string{"3.00", "-12.00"}, false, ""},
		{"real", "numeric", []string{"16777216", "0.1"}, false, ""},
		{"double precision", "numeric", []string{"0.1", "0.30000000000000004", "2.675", "1.005", "-2.5", "'-0'", "123456789012345.68", "9007199254740993", "1e-7", "1.7976931348623157e308", "5e-324"}, true, ""},
		{"double precision", "numeric(30,2)", []string{"0.1", "0.30000000000000004", "2.675", "1.005", "-2.5", "'-0'", "123456789012345.68", "9007199254740993", "1e-7"}, true, ""},
		{from: "numeric(12,2)", to: "numeric(12,2)", values: []string{"0.10", "99.99", "1234567.89", "-0.35", "NULL"}, inSQL: true, expr: "round(v * 3 * (1 - 0.15), 2)"},
		{from: "numeric(12,2)", to: "numeric(12,2)", values: []string{"0.10", "99.99", "1234567.89", "-0.35", "NULL"}, inSQL: true, expr: "v * 1.0005"},
		{"double precision", "real", []string{"0.1"}, false, ""},
		{"double precision", "text", []string{"1e20"}, false, ""},
		{"double precision", "bigint", []string{"3"}, false, ""},
		{"real", "real", []string{"16777216", "0.1"}, true, ""},
		{"timestamptz", "timestamptz", at, true, ""},
		{"timestamptz", "timestamp", at, false, ""},
		{"timestamptz", "text", at, false, ""},
		{"inet", "text", []string{"'10.0.0.1'"}, false, ""},
	})
}

func TestCopiesBetweenTypesMySQL(t *testing.T) {
	runTypeCopies(t, "mysql", os.Getenv("BROKOLI_TEST_MYSQL_URL"), "HEX(v)", []typeCopy{
		{"char(9)", "varchar(9)", []string{"'x '", "'12'"}, true, ""},
		{"bigint", "text", []string{"9007199254740993"}, true, ""},
		{"bigint", "double", []string{"9007199254740993"}, true, ""},
		{"decimal(12,2)", "text", []string{"2.50"}, true, ""},
		{"decimal(12,2)", "decimal(9,1)", []string{"2.55", "-2.45"}, true, ""},
		{"decimal(12,2)", "double", []string{"0.10"}, true, ""},
		{"float", "double", []string{"0.1"}, false, ""},
		{"double", "decimal(12,2)", []string{"2.675"}, false, ""},
		{"float", "text", []string{"1e20"}, false, ""},
		{"date", "date", []string{"'2020-01-02'"}, true, ""},
		{"date", "decimal(12,2)", []string{"'2020-01-02'"}, false, ""},
		{"decimal(12,2)", "bigint", []string{"3.00"}, false, ""},
		{"bit(8)", "varchar(9)", []string{"b'101'"}, false, ""},
	})
}

// runTypeCopies makes each copy as the planner chooses and in the engine, and
// compares what the database holds.
func runTypeCopies(t *testing.T, driver, uri, shown string, copies []typeCopy) {
	t.Helper()
	if uri == "" {
		t.Skip("no test database")
	}
	_, dsn, err := DetectDriver(uri)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(statement string) {
		t.Helper()
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	for _, c := range copies {
		t.Run(strings.TrimSpace(c.from+" to "+c.to+" "+c.expr), func(t *testing.T) {
			t.Cleanup(func() { exec("DROP TABLE IF EXISTS brokoli_type_from, brokoli_type_to") })
			exec("DROP TABLE IF EXISTS brokoli_type_from")
			exec("CREATE TABLE brokoli_type_from (v " + c.from + ")")
			for _, v := range c.values {
				exec("INSERT INTO brokoli_type_from VALUES (" + v + ")")
			}
			stored := func(plane string) (values []string, inSQL bool) {
				t.Setenv("BROKOLI_DATA_PLANE", plane)
				exec("DROP TABLE IF EXISTS brokoli_type_to")
				exec("CREATE TABLE brokoli_type_to (v " + c.to + ")")
				eng, st := newExecCtxTestEngine(t)
				p := &models.Pipeline{ID: "type-copy", Name: "Copy", Enabled: true,
					Nodes: []models.Node{
						{ID: "src", Type: models.NodeTypeSourceDB, Name: "From", Config: map[string]any{"uri": uri, "query": "SELECT v FROM brokoli_type_from"}},
						{ID: "dst", Type: models.NodeTypeSinkDB, Name: "To", Config: map[string]any{"uri": uri, "table": "brokoli_type_to", "mode": "append"}},
					},
					Edges: []models.Edge{{From: "src", To: "dst"}}}
				if c.expr != "" {
					p.Nodes = append(p.Nodes, models.Node{ID: "sum", Type: models.NodeTypeTransform, Name: "Sum", Config: map[string]any{"rules": []any{
						map[string]any{"type": "add_column", "name": "r", "expression": c.expr},
						map[string]any{"type": "drop_columns", "columns": []any{"v"}},
						map[string]any{"type": "rename_columns", "mapping": map[string]any{"r": "v"}},
					}}})
					p.Edges = []models.Edge{{From: "src", To: "sum"}, {From: "sum", To: "dst"}}
				}
				if err := st.CreatePipeline(p); err != nil {
					t.Fatal(err)
				}
				run, err := eng.RunPipeline(p.ID)
				if err != nil || run.Status != models.RunStatusSuccess {
					t.Fatalf("run: %v, %v", run, err)
				}
				logs, err := st.GetLogs(run.ID)
				if err != nil {
					t.Fatal(err)
				}
				rows, err := db.Query("SELECT COALESCE(" + shown + ", 'null') FROM brokoli_type_to ORDER BY 1")
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				for rows.Next() {
					var v string
					if err := rows.Scan(&v); err != nil {
						t.Fatal(err)
					}
					values = append(values, v)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				return values, slices.ContainsFunc(logs, func(l models.LogEntry) bool {
					return strings.Contains(l.Message, "the engine moved no rows")
				})
			}
			chosen, inSQL := stored("")
			engine, _ := stored("interpreted")
			if inSQL != c.inSQL {
				t.Errorf("copied in the database: %v, want %v", inSQL, c.inSQL)
			}
			if len(engine) != len(c.values) || !slices.Equal(chosen, engine) {
				t.Errorf("stored %q, and %q through the engine", chosen, engine)
			}
		})
	}
}

// The server leaves out the spaces at the end of a char(n) when it compares
// it, and Go does not.
func TestARuleOnAPaddedColumnIsNotCompiled(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	d, _ := dbdialect.For("postgres")
	kinds, err := describeQueryColumns(t.Context(), uri, "SELECT 'x'::char(6) AS f", d)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []TransformRule{
		{Type: "filter_rows", Condition: "f = x"},
		{Type: "filter_rows", Condition: "f > a"},
		{Type: "apply_function", Column: "f", Function: "trim"},
	} {
		if _, ok := compilePrefixToSQLTyped([]TransformRule{rule}, "SELECT f FROM t", []string{"f"}, "postgres", kinds); ok {
			t.Errorf("%s %s%s was compiled", rule.Type, rule.Condition, rule.Function)
		}
	}
}

func TestAFractionIsNotRoundedIntoAWholeNumber(t *testing.T) {
	for value, want := range map[string]string{
		"3.00": "3", "-12.0": "-12", "0.00": "0", "7": "7",
		"2.55": "2.55", "3.": "3.", ".00": ".00", "3.0.0": "3.0.0", "x.0": "x",
	} {
		if got := string(appendCopyWhole(nil, value)); got != want {
			t.Errorf("%q is written as %q, want %q", value, got, want)
		}
	}
}

func TestBitsStayInTheDatabase(t *testing.T) {
	d, _ := dbdialect.For("mysql")
	for to, want := range map[string]bool{"INT": true, "BIT": true, "VARCHAR": false, "DOUBLE": false} {
		if got := keepsValue(d, "BIT", to); got != want {
			t.Errorf("a BIT into a %s in the database: %v, want %v", to, got, want)
		}
	}
}
