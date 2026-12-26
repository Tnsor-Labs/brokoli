package engine

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// SQLite keeps the type of the value and not of the column, so bytes that are
// also text have to be written as bytes into a BLOB, and as text into a TEXT.
func TestSQLiteStoresBytesAsTheColumnSays(t *testing.T) {
	const rows = `INSERT INTO src VALUES (1, x'616263'), (2, x''), (3, x'00ff'), (4, NULL)`
	want := []string{"blob 616263", "blob ", "blob 00FF", "null "}
	for name, tc := range map[string]struct {
		column string // of the destination
		config map[string]any
		want   []string
	}{
		"append":    {"BLOB", map[string]any{"mode": "append"}, want},
		"upsert":    {"BLOB", map[string]any{"mode": "upsert", "key_columns": []any{"id"}}, want},
		"lowercase": {"blob", map[string]any{"mode": "append"}, want},
		"text":      {"TEXT", map[string]any{"mode": "append"}, []string{"text 616263", "text ", "blob 00FF", "null "}},
	} {
		for _, kind := range []string{"sink_db", "migrate"} {
			t.Run(kind+" "+name, func(t *testing.T) {
				uri := "sqlite://" + filepath.Join(t.TempDir(), "bytes.db")
				db := openFor(t, uri)
				if _, err := db.Exec(`CREATE TABLE src (id INTEGER PRIMARY KEY, v BLOB);` + rows +
					`; CREATE TABLE dst (id INTEGER PRIMARY KEY, v ` + tc.column + `)`); err != nil {
					t.Fatal(err)
				}
				const query = "SELECT id, v FROM src ORDER BY id"
				config := map[string]any{}
				var nodes []models.Node
				var edges []models.Edge
				if kind == "migrate" {
					config["source_uri"], config["source_query"], config["dest_uri"], config["dest_table"] = uri, query, uri, "dst"
				} else {
					config["uri"], config["table"] = uri, "dst"
					nodes = append(nodes, models.Node{ID: "src", Name: "Read", Type: models.NodeTypeSourceDB, Config: map[string]any{"uri": uri, "query": query}})
					edges = append(edges, models.Edge{From: "src", To: "dst"})
				}
				for k, v := range tc.config {
					config[k] = v
				}
				nodes = append(nodes, models.Node{ID: "dst", Name: "Write", Type: models.NodeType(kind), Config: config})
				p := &models.Pipeline{ID: "bytes", Name: "bytes", Enabled: true, Nodes: nodes, Edges: edges}
				st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "meta.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close() //nolint:errcheck
				if err := st.CreatePipeline(p); err != nil {
					t.Fatal(err)
				}
				eng := drainEngineOnCleanup(t, NewEngine(st))
				if run, err := eng.RunPipeline(p.ID); err != nil || run.Status != models.RunStatusSuccess {
					t.Fatalf("run = %+v, %v", run, err)
				}

				got, err := db.Query("SELECT typeof(v) || ' ' || coalesce(hex(v), '') FROM dst ORDER BY id")
				if err != nil {
					t.Fatal(err)
				}
				defer got.Close() //nolint:errcheck
				var stored []string
				for got.Next() {
					var s string
					if err := got.Scan(&s); err != nil {
						t.Fatal(err)
					}
					stored = append(stored, s)
				}
				if err := got.Err(); err != nil || !reflect.DeepEqual(stored, tc.want) {
					t.Errorf("stored %q, %v, want %q", stored, err, tc.want)
				}
			})
		}
	}
}
