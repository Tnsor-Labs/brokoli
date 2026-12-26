package engine

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// The MySQL driver gives each BIGINT UNSIGNED as a uint64, also a small one.
func TestAnUnsignedNumberIsANumber(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_MYSQL_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_MYSQL_URL not set")
	}
	_, dsn, err := DetectDriver(uri)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	exec := func(statement string) {
		t.Helper()
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	exec("DROP TABLE IF EXISTS brokoli_unsigned, brokoli_unsigned_copy")
	t.Cleanup(func() { exec("DROP TABLE IF EXISTS brokoli_unsigned, brokoli_unsigned_copy") })
	exec("CREATE TABLE brokoli_unsigned (id BIGINT UNSIGNED, n BIGINT UNSIGNED)")
	exec("INSERT INTO brokoli_unsigned VALUES (5, 5), (18446744073709551615, 500), (9223372036854775808, 50)")
	source := models.Node{ID: "src", Type: models.NodeTypeSourceDB, Name: "From",
		Config: map[string]any{"uri": uri, "query": "SELECT id, n FROM brokoli_unsigned"}}
	run := func(t *testing.T, nodes ...models.Node) *models.Run {
		t.Helper()
		eng, st := newExecCtxTestEngine(t)
		p := &models.Pipeline{ID: "unsigned", Name: "Unsigned", Enabled: true, Nodes: append([]models.Node{source}, nodes...)}
		for i := range nodes {
			p.Edges = append(p.Edges, models.Edge{From: p.Nodes[i].ID, To: nodes[i].ID})
		}
		if err := st.CreatePipeline(p); err != nil {
			t.Fatal(err)
		}
		r, err := eng.RunPipeline(p.ID)
		if r == nil {
			t.Fatal(err)
		}
		return r
	}

	t.Run("a check sees its value", func(t *testing.T) {
		for limit, want := range map[float64]models.RunStatus{100: models.RunStatusFailed, 500: models.RunStatusSuccess} {
			r := run(t, models.Node{ID: "q", Type: models.NodeTypeQualityCheck, Name: "Check", Config: map[string]any{
				"rules": []any{map[string]any{"column": "n", "rule": "max", "params": map[string]any{"max": limit}, "on_failure": "block"}}}})
			if r.Status != want {
				t.Errorf("at most %v: the run is %s (%s), want %s", limit, r.Status, r.Error, want)
			}
		}
	})

	// The code node makes the rows leave the process and come back as JSON.
	same := models.Node{ID: "code", Type: models.NodeTypeCode, Name: "Same", Config: map[string]any{"script": "output_data = {'columns': columns, 'rows': rows}"}}
	for _, typ := range []string{"BIGINT UNSIGNED", "VARCHAR(30)", "DECIMAL(20,0)"} {
		t.Run("a "+typ+" gets every digit", func(t *testing.T) {
			exec("DROP TABLE IF EXISTS brokoli_unsigned_copy")
			exec("CREATE TABLE brokoli_unsigned_copy (id " + typ + ", n INT)")
			if r := run(t, same, models.Node{ID: "dst", Type: models.NodeTypeSinkDB, Name: "To",
				Config: map[string]any{"uri": uri, "table": "brokoli_unsigned_copy", "mode": "append"}}); r.Status != models.RunStatusSuccess {
				t.Fatalf("run: %s", r.Error)
			}
			var got string
			if err := db.QueryRow("SELECT GROUP_CONCAT(id ORDER BY n) FROM brokoli_unsigned_copy").Scan(&got); err != nil {
				t.Fatal(err)
			}
			if want := "5,9223372036854775808,18446744073709551615"; got != want {
				t.Errorf("stored %s, want %s", got, want)
			}
		})
	}
	for _, format := range []string{"csv", "json"} {
		t.Run("a "+format+" file gets every digit", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "out."+format)
			if r := run(t, same, models.Node{ID: "dst", Type: models.NodeTypeSinkFile, Name: "To",
				Config: map[string]any{"path": path, "format": format}}); r.Status != models.RunStatusSuccess {
				t.Fatalf("run: %s", r.Error)
			}
			if text, err := os.ReadFile(path); err != nil || !strings.Contains(string(text), "18446744073709551615") {
				t.Errorf("%v, the file has %s", err, text)
			}
		})
	}
}

// The ClickHouse driver has a Go type for each size of a whole number.
func TestEveryClickHouseIntegerIsAdded(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_CLICKHOUSE_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_CLICKHOUSE_URL not set")
	}
	sum := []TransformRule{{Type: "aggregate", GroupBy: []string{"g"}, AggFields: []AggField{{Function: "sum", Column: "n", Alias: "sum"}}}}
	for _, typ := range []string{"UInt8", "Int8", "UInt16", "Int16", "UInt32", "Int32", "UInt64", "Int64"} {
		ds, err := QueryDatabase(uri, "SELECT CAST(number * 50 AS "+typ+") AS n, 'a' AS g FROM numbers(1, 2)")
		if err != nil {
			t.Fatal(err)
		}
		if err := ApplyTransforms(sum, ds); err != nil {
			t.Fatal(err)
		}
		if got := ds.Rows[0]["sum"]; got != 150.0 {
			t.Errorf("the sum of 50 and 100 as %s is %v (%T)", typ, got, got)
		}
	}
}

func TestEveryRuleReadsAnUnsignedNumber(t *testing.T) {
	const big = uint64(1<<64 - 1)
	for name, read := range map[string]func(any) (float64, bool){
		"condition and aggregate": toFloat, "filter": expressionFloat,
		"profile": func(v any) (float64, bool) { f, err := toFloat64(v); return f, err == nil },
	} {
		for _, v := range []uint64{5, big} {
			if f, ok := read(v); !ok || f != float64(v) {
				t.Errorf("%s reads %d as %v, %v", name, v, f, ok)
			}
		}
	}
	for _, v := range []any{big, "18446744073709551615"} {
		var sum exactSum
		for _, x := range []any{v, v, int64(-1)} {
			if !sum.add(x) {
				t.Fatalf("%v was not added", x)
			}
		}
		sum.addFloat(-2 * 0x1p64)
		if got := sum.float(); got != -3 {
			t.Errorf("the sum of %T is off by %v, want -3", v, got)
		}
	}
	row := common.WireRow{"id": big}
	raw, err := row.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var back common.WireRow
	if err := back.UnmarshalJSON(raw); err != nil || back["id"] != big {
		t.Errorf("a row sent to a worker has %v (%T), %v", back["id"], back["id"], err)
	}
}
