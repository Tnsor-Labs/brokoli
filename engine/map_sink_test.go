package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

const regionOrders = "region,day,id\nnorth,1,a\nsouth,1,b\nnorth,2,c\nsouth,2,d\nnorth,1,e\n"

// mapped is config with a `map` block over the source of a chain.
func mapped(config map[string]interface{}, block map[string]interface{}) map[string]interface{} {
	block["over"] = "src"
	config["map"] = block
	return config
}

func runMappedSinkPipeline(t *testing.T, f *sftpFixture, rows string, sink models.NodeType, config map[string]interface{}) (*models.Run, string) {
	t.Helper()
	allowLoopback(t)
	p := chain("p", fileNode("src", models.NodeTypeSourceFile, map[string]interface{}{"path": f.localFile(t, "orders.csv", rows)}), fileNode("out", sink, config))
	if ve := ValidatePipeline(p); ve.HasErrors() {
		t.Fatalf("refused: %v", ve)
	}
	return f.run(t, p)
}

// files is the name and content of every file below root.
func files(t *testing.T, root string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(root, p)
		got[rel] = string(b)
		return err
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return got
}

func TestAMappedSinkFileWritesAFilePerPartition(t *testing.T) {
	want := map[string]string{
		"region=north/1.csv": "region,day,id\nnorth,1,a\nnorth,1,e\n",
		"region=north/2.csv": "region,day,id\nnorth,2,c\n",
		"region=south/1.csv": "region,day,id\nsouth,1,b\n",
		"region=south/2.csv": "region,day,id\nsouth,2,d\n",
	}
	for name, tc := range map[string]struct{ remote, streamed bool }{
		"on this server": {}, "input by reference": {streamed: true}, "over sftp": {remote: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSFTPFixture(t, tc.streamed, nil)
			root := filepath.Join(f.dir, "out")
			config := map[string]interface{}{"path": root + "/region=${item.region}/${item.day}.csv"}
			if tc.remote {
				root = f.srv.Root
				config = map[string]interface{}{"conn_id": "partner", "path": "region=${item.region}/${item.day}.csv"}
			}
			run, logs := runMappedSinkPipeline(t, f, regionOrders, models.NodeTypeSinkFile,
				mapped(config, map[string]interface{}{"group_by": []interface{}{"region", "day"}}))
			if run.Status != models.RunStatusSuccess {
				t.Fatalf("run %s\n%s", run.Status, logs)
			}
			got := files(t, root)
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("files %q, want %q", got, want)
			}
			statuses := instanceStatuses(t, f.st, run.ID)
			if len(statuses) != 4 || statuses["key:north/1"] != models.RunStatusSuccess {
				t.Errorf("items %v", statuses)
			}
		})
	}
}

func TestWithoutGroupByEveryRowIsAnItem(t *testing.T) {
	f := newSFTPFixture(t, false, nil)
	run, logs := runMappedSinkPipeline(t, f, regionOrders, models.NodeTypeSinkFile,
		mapped(map[string]interface{}{"path": f.dir + "/out/${item.id}.json"}, map[string]interface{}{"key": "id"}))
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s\n%s", run.Status, logs)
	}
	if got := files(t, filepath.Join(f.dir, "out")); len(got) != 5 || !strings.Contains(got["c.json"], `"day": "2"`) {
		t.Errorf("files %q", got)
	}
}

func TestTwoItemsNeverWriteOneFile(t *testing.T) {
	f := newSFTPFixture(t, false, nil)
	run, logs := runMappedSinkPipeline(t, f, regionOrders, models.NodeTypeSinkFile,
		mapped(map[string]interface{}{"path": f.dir + "/out/${item.region}.csv"}, map[string]interface{}{"group_by": []interface{}{"region", "day"}}))
	if run.Status != models.RunStatusFailed || !strings.Contains(logs, "items 1 and 3 would both write") {
		t.Errorf("run %s\n%s", run.Status, logs)
	}
	if got := files(t, filepath.Join(f.dir, "out")); len(got) != 0 {
		t.Errorf("wrote %q before it refused", got)
	}
}

func TestAnItemValueStaysInItsPartOfThePath(t *testing.T) {
	for _, tc := range []struct{ pattern, value, want string }{
		{"out/${item.v}.csv", "a b+é", "out/a b+é.csv"},
		{"out/${item.v}.csv", "..", "out/...csv"},
		{"out/${item.v}/x.csv", "..", ""},
		{"out/${item.v}/x.csv", ".", ""},
		{"out/.${item.v}/x.csv", ".", ""},
		{"out/${item.v}.csv", "a/b", ""},
		{"out/${item.v}.csv", `a\b`, ""},
		{"out/${item.v}.csv", "a\x00", ""},
		{"out/${item.v}.csv", "a\nb", ""},
		{"out/${item.v}.csv", "", ""},
		{"out/${item.other}.csv", "a", ""},
	} {
		got, err := bindItemPath(tc.pattern, common.DataRow{"v": tc.value})
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%s with %q: %q (%v), want %q", tc.pattern, tc.value, got, err, tc.want)
		}
	}
}

func TestPartitions(t *testing.T) {
	cfg := &expansionConfig{GroupBy: []string{"a", "b"}}
	row := func(a, b interface{}) common.DataRow { return common.DataRow{"a": a, "b": b, "n": 1} }
	items, parts, err := partitionRows(cfg, &common.DataSet{Columns: []string{"a", "b", "n"}, Rows: []common.DataRow{
		row("x/y", "z"), row("x", "y/z"), row(int64(7), "z"), row(float64(7), "z"), row("x/y", "z"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	var sizes []int
	for _, p := range parts {
		sizes = append(sizes, len(p.Rows))
	}
	if !slices.Equal(sizes, []int{2, 1, 2}) || len(items) != 3 || len(items[0]) != 2 {
		t.Errorf("sizes %v, items %v", sizes, items)
	}
	if _, _, err := partitionRows(cfg, &common.DataSet{Rows: []common.DataRow{row("x", "y"), row("x", nil)}}); err == nil ||
		!strings.Contains(err.Error(), `row 2 has no value in column "b"`) {
		t.Errorf("a row in no partition: %v", err)
	}
}

func TestAMappedSinkDBUpsertsEachPartition(t *testing.T) {
	newTable := func(t *testing.T, f *sftpFixture) (*sql.DB, map[string]interface{}) {
		db := filepath.Join(f.dir, "shop.db")
		conn, err := sql.Open("sqlite", db)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if _, err := conn.Exec("CREATE TABLE orders (region TEXT, day TEXT, id TEXT PRIMARY KEY CHECK (id <> 'd')); INSERT INTO orders VALUES ('old', '0', 'a')"); err != nil {
			t.Fatal(err)
		}
		return conn, map[string]interface{}{"uri": "sqlite://" + db, "table": "orders", "mode": "upsert", "key_columns": []interface{}{"id"}}
	}
	ids := func(t *testing.T, conn *sql.DB) string {
		var got string
		if err := conn.QueryRow("SELECT group_concat(region || ':' || id, ' ') FROM (SELECT * FROM orders ORDER BY id)").Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	// The database refuses id d, which is in the south.
	f := newSFTPFixture(t, false, nil)
	conn, config := newTable(t, f)
	run, logs := runMappedSinkPipeline(t, f, regionOrders, models.NodeTypeSinkDB,
		mapped(config, map[string]interface{}{"group_by": "region", "on_item_failure": "skip", "max_parallel": float64(1)}))
	if run.Status != models.RunStatusSuccess || !strings.Contains(logs, "1 of 2 item(s) failed") || !strings.Contains(logs, "1 of 2 item(s) written") {
		t.Fatalf("run %s\n%s", run.Status, logs)
	}
	if got := ids(t, conn); got != "north:a north:c north:e" {
		t.Errorf("rows %s", got)
	}

	f = newSFTPFixture(t, false, nil)
	conn, config = newTable(t, f)
	run, logs = runMappedSinkPipeline(t, f, "region,day,id\nnorth,1,a\nsouth,1,a\n", models.NodeTypeSinkDB,
		mapped(config, map[string]interface{}{"group_by": "region"}))
	if run.Status != models.RunStatusFailed || !strings.Contains(logs, "both write the row with id = a") {
		t.Errorf("run %s\n%s", run.Status, logs)
	}
	if got := ids(t, conn); got != "old:a" {
		t.Errorf("rows %s written before it refused", got)
	}
}

func TestARetryWritesOnlyTheItemsThatFailed(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Region string
			Orders []map[string]string
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		mu.Lock()
		defer mu.Unlock()
		key := r.URL.EscapedPath() + " " + r.Header.Get("X-Region")
		calls[key]++
		for _, o := range body.Orders {
			if o["region"] != body.Region {
				t.Errorf("%s got an order of %s", body.Region, o["region"])
			}
		}
		if body.Region == "south" && calls[key] == 1 {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	f := newSFTPFixture(t, false, nil)
	run, logs := runMappedSinkPipeline(t, f, "region,id\nn/th,a\nsouth,b\nn/th,c\n", models.NodeTypeSinkAPI, mapped(map[string]interface{}{
		"url": srv.URL + "/${item.region}/orders", "headers": map[string]interface{}{"X-Region": "${item.region}"},
		"body_template": map[string]interface{}{"region": "${item.region}", "orders": "{{rows}}"},
		"max_retries":   float64(1), "retry_delay": float64(1),
	}, map[string]interface{}{"group_by": "region", "on_item_failure": "continue"}))
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s\n%s", run.Status, logs)
	}
	if want := map[string]int{"/n%2Fth/orders n/th": 1, "/south/orders south": 2}; fmt.Sprint(calls) != fmt.Sprint(want) {
		t.Errorf("requests %v, want %v", calls, want)
	}
}

func TestValidationOfAMappedSink(t *testing.T) {
	block := func(kv ...interface{}) map[string]interface{} {
		b := map[string]interface{}{"over": "src"}
		for i := 0; i < len(kv); i += 2 {
			b[kv[i].(string)] = kv[i+1]
		}
		return b
	}
	upsert := func(kv ...interface{}) map[string]interface{} {
		c := map[string]interface{}{"conn_id": "c", "table": "t", "mode": "upsert", "key_columns": []interface{}{"id"}, "map": block("group_by", "region")}
		for i := 0; i < len(kv); i += 2 {
			c[kv[i].(string)] = kv[i+1]
		}
		return c
	}
	for _, tc := range []struct {
		name   string
		typ    models.NodeType
		config map[string]interface{}
		want   string
	}{
		{"file", models.NodeTypeSinkFile, map[string]interface{}{"path": "/data/${item.region}.csv", "map": block("group_by", "region")}, ""},
		{"file, one path", models.NodeTypeSinkFile, map[string]interface{}{"path": "/data/a.csv", "map": block()}, "each would write over the last"},
		{"file, elsewhere", models.NodeTypeSinkFile, map[string]interface{}{"path": "/data/${item.region}.sql", "table": "${item.region}", "map": block()}, "${item...} in 'table'"},
		{"file, no map", models.NodeTypeSinkFile, map[string]interface{}{"path": "/data/${item.region}.csv"}, "only available in a node with a 'map' block"},
		{"key and group_by", models.NodeTypeSinkFile, map[string]interface{}{"path": "/data/${item.a}.csv", "map": block("key", "a", "group_by", "a")}, "cannot both be set"},
		{"group_by twice", models.NodeTypeSinkFile, map[string]interface{}{"path": "/data/${item.a}.csv", "map": block("group_by", []interface{}{"a", "a"})}, "each once"},
		{"group_by nothing", models.NodeTypeSinkFile, map[string]interface{}{"path": "/data/${item.a}.csv", "map": block("group_by", []interface{}{})}, "a column name or a list of them"},
		{"over two", models.NodeTypeSinkFile, map[string]interface{}{"path": "/data/${item.a}.csv", "map": map[string]interface{}{"over": map[string]interface{}{"a": "src", "b": "src"}}}, "maps over one upstream node"},
		{"db", models.NodeTypeSinkDB, upsert(), ""},
		{"db append", models.NodeTypeSinkDB, upsert("mode", "append"), `needs "mode": "upsert"`},
		{"db default mode", models.NodeTypeSinkDB, upsert("mode", nil), `needs "mode": "upsert"`},
		{"db create", models.NodeTypeSinkDB, upsert("create_table", true), "'create_table' cannot be used with 'map'"},
		{"db truncate", models.NodeTypeSinkDB, upsert("truncate", true), "'truncate' cannot be used with 'map'"},
		{"db table", models.NodeTypeSinkDB, upsert("table", "orders_${item.region}"), "a table name cannot come from data"},
		{"api", models.NodeTypeSinkAPI, map[string]interface{}{"url": "https://a.example/${item.region}", "map": block()}, ""},
		{"api host", models.NodeTypeSinkAPI, map[string]interface{}{"url": "https://${item.region}.example/", "map": block()}, "cannot choose the scheme, host or port"},
		{"api text body", models.NodeTypeSinkAPI, map[string]interface{}{"url": "https://a.example/", "body_template": "${item.region}", "map": block()}, "'body_template' is text"},
		{"code", models.NodeTypeCode, map[string]interface{}{"script": "pass", "map": block("group_by", "region")}, "'map.group_by' is for sinks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := fileNode("out", tc.typ, tc.config)
			var brief ValidationError
			validateNodeConfig(node, &brief)
			var detailed NodeValidationResult
			validateNodeConfigDetailed(node, &detailed)
			for _, got := range []string{strings.Join(brief.Errors, "; "), strings.Join(detailed.Errors, "; ")} {
				if tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
					t.Errorf("%q, want %q", got, tc.want)
				}
			}
		})
	}
}

func TestDistinctItemKeys(t *testing.T) {
	part := func(ids ...string) *common.DataSet {
		ds := &common.DataSet{Columns: []string{"region", "id"}}
		for _, id := range ids {
			ds.Rows = append(ds.Rows, common.DataRow{"region": "r", "id": id})
		}
		return ds
	}
	// Twice within one item is for dedup_policy to settle, as in any upsert.
	if err := distinctItemKeys([]string{"region"}, []string{"id"}, []*common.DataSet{part("a", "a"), part("b")}); err != nil {
		t.Error(err)
	}
	clash := []*common.DataSet{part("a"), part("b", "a")}
	if err := distinctItemKeys([]string{"region"}, []string{"id"}, clash); err == nil || !strings.Contains(err.Error(), "items 1 and 2") {
		t.Errorf("one row in two items: %v", err)
	}
	if err := distinctItemKeys(nil, []string{"id"}, clash); err == nil {
		t.Error("one row in two items, without group_by")
	}
}

func TestAMappedSinkRefusesSQLText(t *testing.T) {
	f := newSFTPFixture(t, false, nil)
	run, logs := runMappedSinkPipeline(t, f, "sql_output\nDELETE FROM orders\n", models.NodeTypeSinkDB, mapped(map[string]interface{}{
		"uri": "sqlite://" + filepath.Join(f.dir, "x.db"), "table": "t", "mode": "upsert", "key_columns": []interface{}{"id"}}, map[string]interface{}{}))
	if run.Status != models.RunStatusFailed || !strings.Contains(logs, "has no partitions to map over") {
		t.Errorf("run %s\n%s", run.Status, logs)
	}
}

func TestAPartitionKeyHasALimit(t *testing.T) {
	cfg := &expansionConfig{GroupBy: []string{"a"}}
	if _, err := instanceKeys(models.Node{}, cfg, []common.DataRow{{"a": strings.Repeat("x", maxKeyLength+1)}}); err == nil ||
		!strings.Contains(err.Error(), "map.group_by") {
		t.Errorf("%v", err)
	}
}
