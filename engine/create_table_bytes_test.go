package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// createBackends are the databases there are to create a table in.
func createBackends(t *testing.T) map[string]string {
	backends := map[string]string{"sqlite": "sqlite://" + filepath.Join(t.TempDir(), "created.db")}
	for _, name := range []string{"postgres", "mysql", "clickhouse", "sqlserver"} {
		if uri := os.Getenv("BROKOLI_TEST_" + strings.ToUpper(name) + "_URL"); uri != "" {
			backends[name] = uri
		}
	}
	return backends
}

// runCreate runs a sink_db or a migrate of query that creates table. The run
// may have failed.
func runCreate(t *testing.T, kind, from, query, to, table string, extra map[string]any) *models.Run {
	t.Helper()
	config := map[string]any{"create_table": true, "chunk_size": 2}
	p := &models.Pipeline{ID: "create", Name: "create", Enabled: true}
	if kind == "migrate" {
		config["source_uri"], config["source_query"], config["dest_uri"], config["dest_table"] = from, query, to, table
	} else {
		config["uri"], config["table"] = to, table
		p.Nodes = append(p.Nodes, models.Node{ID: "read", Name: "Read", Type: models.NodeTypeSourceDB, Config: map[string]any{"uri": from, "query": query}})
		p.Edges = append(p.Edges, models.Edge{From: "read", To: "write"})
	}
	for k, v := range extra {
		config[k] = v
	}
	p.Nodes = append(p.Nodes, models.Node{ID: "write", Name: "Write", Type: models.NodeType(kind), Config: config})
	eng, st := newExecCtxTestEngine(t)
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	run, err := eng.RunPipeline(p.ID)
	if run == nil {
		t.Fatal(err)
	}
	return run
}

// A table that a write creates has a column of bytes for a column of bytes,
// whichever way the rows then go into it.
func TestCreatedTableHoldsBytes(t *testing.T) {
	source := "sqlite://" + filepath.Join(t.TempDir(), "source.db")
	src := openFor(t, source)
	if _, err := src.Exec("CREATE TABLE src (id INTEGER PRIMARY KEY, k BLOB, v BLOB)"); err != nil {
		t.Fatal(err)
	}
	// The first are text too, so that a table made for them alone would not do.
	values := append(textBytes[:len(textBytes):len(textBytes)], binaryBytes...)
	want := map[int64]any{-1: nil}
	if _, err := src.Exec("INSERT INTO src VALUES (-1, x'6b', NULL)"); err != nil {
		t.Fatal(err)
	}
	for i, v := range values {
		if _, err := src.Exec("INSERT INTO src VALUES (?, ?, ?)", i, []byte(fmt.Sprintf("\xff%d", i)), []byte(v)); err != nil {
			t.Fatal(err)
		}
		want[int64(i)] = v
	}

	for name, uri := range createBackends(t) {
		for _, kind := range []string{"sink_db", "migrate"} {
			for _, bulk := range []string{"true", "false"} {
				for mode, keys := range map[string][]any{"append": nil, "upsert": {"id"}, "upsert on bytes": {"k"}} {
					mode, _, _ := strings.Cut(mode, " ")
					if mode == ModeUpsert && (name == "clickhouse" || name == "sqlserver") {
						continue // refused there
					}
					t.Run(fmt.Sprintf("%s/%s/bulk=%s/%s%v", name, kind, bulk, mode, keys), func(t *testing.T) {
						t.Setenv("BROKOLI_SINK_COPY", bulk)
						db := openFor(t, uri)
						drop := func() { _, _ = db.Exec("DROP TABLE IF EXISTS created_bytes") }
						drop()
						t.Cleanup(drop)
						config := map[string]any{"mode": mode}
						if keys != nil {
							config["key_columns"] = keys
						}
						for range 2 { // the second finds the table there
							run := runCreate(t, kind, source, "SELECT id, k, v FROM src ORDER BY id", uri, "created_bytes", config)
							if run.Status != models.RunStatusSuccess {
								t.Fatalf("the run failed: %s", run.Error)
							}
						}

						ds, err := QueryDatabase(uri, "SELECT id, v FROM created_bytes")
						if err != nil {
							t.Fatal(err)
						}
						if n := map[string]int{ModeAppend: 2, ModeUpsert: 1}[mode] * len(want); len(ds.Rows) != n {
							t.Errorf("the table has %d rows, want %d", len(ds.Rows), n)
						}
						got := map[int64]any{}
						for _, row := range ds.Rows {
							v := row["v"]
							if b, ok := v.(common.Binary); ok {
								v = string(b)
							} else if v != nil && name != "clickhouse" { // a String is its type for bytes
								t.Errorf("%q was read as %T, so the column is not one of bytes", v, v)
							}
							id, ok := row["id"].(int64)
							if !ok {
								t.Fatalf("id is a %T", row["id"])
							}
							got[id] = v
						}
						if name == "clickhouse" && got[-1] == "" { // it creates columns without NULL
							got[-1] = nil
						}
						if !reflect.DeepEqual(got, want) {
							t.Errorf("stored %#v\nwant   %#v", got, want)
						}
					})
				}
			}
		}
	}
}

// The types of a created table come from all the rows that a migrate moves,
// and not from the first chunk of them.
func TestMigrateCreatesTheTableForEveryChunk(t *testing.T) {
	source := "sqlite://" + filepath.Join(t.TempDir(), "source.db")
	if _, err := openFor(t, source).Exec("CREATE TABLE src (id INTEGER PRIMARY KEY, v); INSERT INTO src VALUES (1, 5), (2, 6), (3, 'abc')"); err != nil {
		t.Fatal(err)
	}
	for name, uri := range createBackends(t) {
		t.Run(name, func(t *testing.T) {
			t.Setenv("BROKOLI_SINK_COPY", "false")
			db := openFor(t, uri)
			drop := func() { _, _ = db.Exec("DROP TABLE IF EXISTS created_chunks") }
			drop()
			t.Cleanup(drop)
			run := runCreate(t, "migrate", source, "SELECT id, v FROM src ORDER BY id", uri, "created_chunks", map[string]any{"mode": "append"})
			if run.Status != models.RunStatusSuccess {
				t.Fatalf("the run failed: %s", run.Error)
			}
			ds, err := QueryDatabase(uri, "SELECT v FROM created_chunks ORDER BY id")
			if err != nil {
				t.Fatal(err)
			}
			if len(ds.Rows) != 3 || fmt.Sprintf("%v %v", ds.Rows[0]["v"], ds.Rows[2]["v"]) != "5 abc" {
				t.Errorf("stored %v", ds.Rows)
			}
		})
	}
}

// Without rows there is nothing to infer a type from, so the table is left to
// the first run that has some.
func TestMigrateWithoutRowsCreatesNoTableOfGuesses(t *testing.T) {
	source := "sqlite://" + filepath.Join(t.TempDir(), "source.db")
	if _, err := openFor(t, source).Exec("CREATE TABLE src (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	for name, uri := range createBackends(t) {
		for _, mode := range []string{"append", "overwrite"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				db := openFor(t, uri)
				_, _ = db.Exec("DROP TABLE IF EXISTS created_empty")
				run := runCreate(t, "migrate", source, "SELECT id FROM src", uri, "created_empty", map[string]any{"mode": mode})
				if run.Status != models.RunStatusSuccess {
					t.Fatalf("the run failed: %s", run.Error)
				}
				if _, err := db.Exec("DROP TABLE created_empty"); err == nil {
					t.Error("the run created a table, whose types can only be a guess")
				}
			})
		}
	}
}

// table_engine also counts where the types are inferred from the values.
func TestMigrateCreatesTheTableWithItsEngine(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_CLICKHOUSE_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_CLICKHOUSE_URL not set")
	}
	source := "sqlite://" + filepath.Join(t.TempDir(), "source.db")
	if _, err := openFor(t, source).Exec("CREATE TABLE src (id INTEGER PRIMARY KEY); INSERT INTO src VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	for _, bulk := range []string{"true", "false"} {
		t.Setenv("BROKOLI_SINK_COPY", bulk)
		db := openFor(t, uri)
		_, _ = db.Exec("DROP TABLE IF EXISTS created_engine")
		run := runCreate(t, "migrate", source, "SELECT id FROM src", uri, "created_engine",
			map[string]any{"mode": "append", "table_engine": "ReplacingMergeTree ORDER BY id"})
		if run.Status != models.RunStatusSuccess {
			t.Fatalf("the run failed: %s", run.Error)
		}
		var engine string
		if err := db.QueryRow("SELECT engine FROM system.tables WHERE database = currentDatabase() AND name = 'created_engine'").Scan(&engine); err != nil {
			t.Fatal(err)
		}
		if engine != "ReplacingMergeTree" {
			t.Errorf("with bulk=%s the engine is %s", bulk, engine)
		}
		_, _ = db.Exec("DROP TABLE created_engine")
	}
}
