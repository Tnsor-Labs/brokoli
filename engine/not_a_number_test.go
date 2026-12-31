package engine

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// JSON has no number for a NaN, and rows are written as JSON in several places.
// The position matters: the first 50 rows are in the preview of a node.
func TestANaNGoesWhereverRowsGo(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	db, err := sql.Open("pgx", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("BROKOLI_DATA_PLANE", "interpreted")
	node := func(id string, typ models.NodeType, config map[string]any) models.Node {
		return models.Node{ID: id, Type: typ, Name: id, Config: config}
	}
	sort := node("sort", models.NodeTypeTransform, map[string]any{"rules": []any{map[string]any{"type": "sort", "columns": []any{"i"}}}})
	code := node("code", models.NodeTypeCode, map[string]any{"script": "output_data = {'columns': columns, 'rows': rows}"})
	table := node("save", models.NodeTypeSinkDB, map[string]any{"uri": uri, "table": "brokoli_nan", "mode": "append"})
	for _, value := range []string{"NaN", "-Infinity"} {
		for _, at := range []int{1, 100} {
			for name, nodes := range map[string][]models.Node{
				"a table": {table}, "a sort": {sort, table}, "a code node": {code, table},
				"a JSON file": {node("file", models.NodeTypeSinkFile, map[string]any{"format": "json"})}, "a sort and a JSON file": {sort, node("file", models.NodeTypeSinkFile, map[string]any{"format": "json"})},
			} {
				t.Run(fmt.Sprintf("%s in row %d to %s", value, at, name), func(t *testing.T) {
					for _, statement := range []string{"DROP TABLE IF EXISTS brokoli_nan", "CREATE TABLE brokoli_nan (i bigint, v double precision)"} {
						if _, err := db.Exec(statement); err != nil {
							t.Fatal(err)
						}
					}
					t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS brokoli_nan") })
					all := append([]models.Node{node("from", models.NodeTypeSourceDB, map[string]any{"uri": uri, "query": fmt.Sprintf(
						"SELECT i::bigint AS i, CASE WHEN i = %d THEN '%s'::float8 ELSE i + 0.5 END AS v FROM generate_series(1, 120) i", at, value)})}, nodes...)
					path := filepath.Join(t.TempDir(), "out.json")
					last := all[len(all)-1]
					if last.Type == models.NodeTypeSinkFile {
						last.Config["path"] = path
					}
					eng, st := newExecCtxTestEngine(t)
					p := &models.Pipeline{ID: "nan", Name: "NaN", Enabled: true, Nodes: all}
					for i := range nodes {
						p.Edges = append(p.Edges, models.Edge{From: all[i].ID, To: all[i+1].ID})
					}
					if err := st.CreatePipeline(p); err != nil {
						t.Fatal(err)
					}
					if run, err := eng.RunPipeline(p.ID); err != nil || run.Status != models.RunStatusSuccess {
						t.Fatalf("run: %+v, %v", run, err)
					}
					if last.Type == models.NodeTypeSinkFile {
						raw, err := os.ReadFile(path)
						want := strings.Replace(value, "Infinity", "Inf", 1)
						var rows []map[string]any
						if err != nil || json.Unmarshal(raw, &rows) != nil || len(rows) != 120 {
							t.Fatalf("%v, the file has %.200s", err, raw)
						}
						for _, row := range rows {
							if row["i"] == float64(at) && row["v"] != want {
								t.Errorf("the file has %v", row)
							}
						}
						return
					}
					var stored string
					if err := db.QueryRow("SELECT v::text FROM brokoli_nan WHERE i = $1", at).Scan(&stored); err != nil || stored != value {
						t.Errorf("stored %q, %v", stored, err)
					}
				})
			}
		}
	}
}

func TestAProfileLeavesANaNOut(t *testing.T) {
	rows := func(values ...any) *common.DataSet {
		ds := &common.DataSet{Columns: []string{"v"}}
		for _, v := range values {
			ds.Rows = append(ds.Rows, common.DataRow{"v": v})
		}
		return ds
	}
	largest := strconv.FormatFloat(math.MaxFloat64, 'f', -1, 64)
	for name, c := range map[string]struct {
		ds       *common.DataSet
		min, max string
		mean     float64
	}{
		"some":        {rows(math.NaN(), 1.0, math.Inf(1), 3.0, "NaN", math.Inf(-1)), "1", "3", 2},
		"all":         {rows(math.NaN(), math.Inf(1)), "", "", 0},
		"the largest": {rows(math.MaxFloat64, math.MaxFloat64), largest, largest, 0},
	} {
		profile := ProfileDataSet(c.ds)
		got := profile.Columns[0]
		if !got.IsNumeric || got.MinVal != c.min || got.MaxVal != c.max || got.MeanVal != c.mean {
			t.Errorf("%s: %+v", name, got)
		}
		if _, err := json.Marshal(profile); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A NaN in memory is a float64, and one that was stored as JSON is its text. A
// transform must not tell them apart.
func TestATransformTreatsAStoredNaNAsTheNumber(t *testing.T) {
	rules := []TransformRule{
		{Type: "sort", Columns: []string{"v"}, Ascending: true},
		{Type: "deduplicate", Columns: []string{"v"}},
	}
	for _, f := range []string{"sum", "avg", "min", "max", "count"} {
		rules = append(rules, TransformRule{Type: "aggregate", GroupBy: []string{"g"}, AggFields: []AggField{{Column: "v", Function: f, Alias: "o"}}})
	}
	for _, c := range []string{"v > 2", "v < 2", "v != 2.5", "v = 2.5"} {
		rules = append(rules, TransformRule{Type: "filter_rows", Condition: c})
	}
	for _, e := range []string{"v * 2", "if(v > 2, 1, 0)", "concat(v, 'x')", "round(v)"} {
		rules = append(rules, TransformRule{Type: "add_column", Name: "o", Expression: e})
	}
	for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		for at := range 5 {
			rows := func() *common.DataSet {
				ds := &common.DataSet{Columns: []string{"g", "v"}}
				for i := range 5 {
					v := float64(i*3%5) + 0.5
					if i == at {
						v = value
					}
					ds.Rows = append(ds.Rows, common.DataRow{"g": "g", "v": v})
				}
				return ds
			}
			for _, rule := range rules {
				var stored bytes.Buffer
				if _, err := encodeNDJSON(&stored, rows()); err != nil {
					t.Fatal(err)
				}
				got, err := newKeptBytesReader(&stored, []string{"g", "v"}).all()
				if err != nil {
					t.Fatal(err)
				}
				want := rows()
				if err := errors.Join(ApplyTransforms([]TransformRule{rule}, got), ApplyTransforms([]TransformRule{rule}, want)); err != nil {
					t.Fatalf("%+v: %v", rule, err)
				}
				if fmt.Sprint(got.Rows) != fmt.Sprint(want.Rows) {
					t.Errorf("%v in row %d, %+v: stored %v, in memory %v", value, at, rule, got.Rows, want.Rows)
				}
			}
		}
	}
}

func TestANaNInEveryOtherPlaceRowsAreWritten(t *testing.T) {
	row := common.DataRow{"v": math.NaN(), "list": []any{int64(1), math.Inf(-1)}}
	ds := &common.DataSet{Columns: []string{"v", "list"}, Rows: []common.DataRow{row}}

	t.Run("a stream", func(t *testing.T) {
		var out bytes.Buffer
		e := newNDJSONStreamEncoder(&out)
		if n, err := e.WriteBatch(ds); n != 1 || err != nil || e.Close(false) != nil || out.String() != `{"v":"NaN","list":[1,"-Inf"]}`+"\n" {
			t.Errorf("%d, %v: %s", n, err, out.String())
		}
	})
	t.Run("the size of a dataset", func(t *testing.T) {
		if estimateEncodedSize(ds) == 0 {
			t.Error("the dataset has no size, so it is never stored outside memory")
		}
	})
	t.Run("the spool of a join", func(t *testing.T) {
		spool, err := newRowSpool(t.TempDir(), ds.Columns)
		if err != nil {
			t.Fatal(err)
		}
		if err := spool.write(joinInput{row: row}); err != nil {
			t.Fatal(err)
		}
		rows, err := spool.rewind()
		if err != nil {
			t.Fatal(err)
		}
		got, err := rows.next()
		if v, isFloat := got.row["v"].(float64); err != nil || !isFloat || !math.IsNaN(v) || fmt.Sprint(got.row["list"]) != "[1 -Inf]" {
			t.Errorf("%v, %v", got.row, err)
		}
	})
	t.Run("a statement", func(t *testing.T) {
		d := getDialect("postgres")
		if got := d.formatValue(math.Inf(1)) + d.formatValue(math.NaN()) + d.formatValue(1e300); got != "'+Inf''NaN'1e+300" {
			t.Error(got)
		}
	})
	for _, pool := range []string{"0", "1"} {
		t.Run("a script, with the pool at "+pool, func(t *testing.T) {
			t.Setenv("BROKOLI_CODE_POOL", pool)
			got, stderr, err := ExecuteCodeNode("output_data = {'columns': ['v'], 'rows': [{'v': r['v'], 'w': float(r['v'])} for r in rows]}", ds, nil, nil, nil, 30)
			if err != nil || fmt.Sprint(got.Rows) != "[map[v:NaN w:NaN]]" {
				t.Errorf("%v, %v %s", got, err, stderr)
			}
		})
	}
	t.Run("a list as text", func(t *testing.T) {
		if got := valueText(row["list"]); got != `[1,"-Inf"]` {
			t.Error(got)
		}
	})
}

func TestADryRunAndARejectedRowCanHaveANaN(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	db := openFor(t, uri)
	drop := "DROP TABLE IF EXISTS brokoli_nan_to, brokoli_nan_to_rejects"
	mustExec(t, db, drop)
	t.Cleanup(func() { mustExec(t, db, drop) })
	mustExec(t, db, "CREATE TABLE brokoli_nan_to (id BIGINT PRIMARY KEY, v DOUBLE PRECISION CHECK (v <> 'NaN'))")
	const query = "SELECT * FROM (VALUES (1::bigint, 1.5::float8), (2, 'NaN'), (3, 'Infinity')) AS rows (id, v)"

	run, _ := runSQLRecordPipeline(t, []models.Node{{ID: "m", Name: "Copy", Type: models.NodeTypeMigrate, Config: map[string]any{
		"source_uri": uri, "source_query": query, "dest_uri": uri, "dest_table": "brokoli_nan_to",
		"mode": "upsert", "key_columns": []any{"id"}, "route_rejects": true,
	}}}, nil)
	if run.Status != models.RunStatusSuccess {
		t.Fatal(run.Error)
	}
	if got := scalar(t, db, "SELECT brk_row FROM brokoli_nan_to_rejects"); got != `{"id":2,"v":"NaN"}` {
		t.Errorf("the rejected row is kept as %v", got)
	}

	if got := scalar(t, db, "SELECT string_agg(v::text, ' ' ORDER BY id) FROM brokoli_nan_to"); got != "1.5 Infinity" {
		t.Errorf("the other rows are %v", got)
	}

	eng, _ := newExecCtxTestEngine(t)
	results, err := eng.DryRun(&models.Pipeline{ID: "dry", Name: "dry", Nodes: []models.Node{
		{ID: "read", Name: "read", Type: models.NodeTypeSourceDB, Config: map[string]any{"uri": uri, "query": query}},
	}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := json.Marshal(results["read"].Rows); err != nil || string(out) != `[{"id":1,"v":1.5},{"id":2,"v":"NaN"},{"id":3,"v":"+Inf"}]` {
		t.Errorf("the dry run answers %s, %v", out, err)
	}
}

// A task declares a number as float64, which is finite by its contract. An
// input that declares no types gets the text, as a script does.
func TestATaskWithANaNInItsInput(t *testing.T) {
	skipIfNoPython3(t)
	skipIfNoNode(t)
	ds := &common.DataSet{Columns: []string{"v", "list"}, Rows: []common.DataRow{
		{"v": 1.5, "list": nil},
		{"v": math.NaN(), "list": []any{int64(1), math.Inf(-1)}},
		{"v": math.Inf(1), "list": nil},
	}}
	e := newTaskEngine(t)
	digests := map[string]string{
		"python": e.bundle(t, "def run(input):\n    return [{**r, 'w': float(r['v'])  > 1} for r in input]\n"),
		"node":   e.nodeBundle(t, "export function run({ input }) {\n  return input.map((r) => ({ ...r, w: Number(r.v.toString().replace('Inf', 'Infinity')) > 1 }));\n}\n"),
	}
	port := func(row map[string]any) map[string]any {
		return map[string]any{
			"contract": "brokoli.task-interface/v1",
			"inputs":   map[string]any{"input": map[string]any{"value": map[string]any{"kind": "dataset", "row": row}}},
			"outputs":  map[string]any{"result": map[string]any{"value": map[string]any{"kind": "dataset"}}},
		}
	}
	run := func(digest string, row map[string]any) (*common.DataSet, error) {
		step := &taskStep{db: e.s, orgID: taskOrg, runID: "run", nodeID: "task-" + digest[7:15], digest: digest,
			nodeInterface: port(row), inputs: onInput(inputInMemory(ds)), timeoutSec: 60}
		result, err := step.execute(t.Context())
		return result.output, err
	}
	for name, digest := range digests {
		got, err := run(digest, map[string]any{"kind": "unknown"})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var values []any
		for _, row := range got.Rows {
			values = append(values, row["v"], row["list"], row["w"])
		}
		if text := fmt.Sprint(values); text != "[1.5 <nil> true NaN [1 -Inf] false +Inf <nil> true]" {
			t.Errorf("%s: %s", name, text)
		}
		_, err = run(digest, map[string]any{"kind": "record", "additional_fields": true, "fields": []any{
			map[string]any{"name": "v", "required": true, "type": map[string]any{"kind": "float64"}},
		}})
		if !errors.Is(err, ErrTaskInputContractViolation) || !strings.Contains(err.Error(), "NaN is not a finite number") {
			t.Errorf("%s, declared: %v", name, err)
		}
	}

	t.Run("on a worker", func(t *testing.T) {
		var staged bytes.Buffer
		if err := inputInMemory(ds).encode(t.Context(), &staged, nil); err != nil {
			t.Fatal(err)
		}
		byReference, err := decodeNDJSONRows(&staged)
		if err != nil {
			t.Fatal(err)
		}
		order := &extensions.InstanceWorkOrder{ItemRow: common.WireRow(ds.Rows[1])}
		task := models.Node{Type: models.NodeTypeTask, Interface: port(map[string]any{"kind": "unknown"})}
		if err := (&Runner{}).addInputs(t.Context(), order, task, onInput(inputInMemory(ds)), 0); err != nil {
			t.Fatal(err)
		}
		sent, err := json.Marshal(extensions.RunJob{WorkOrder: order})
		if err != nil {
			t.Fatal(err)
		}
		var job extensions.RunJob
		if err := json.Unmarshal(sent, &job); err != nil {
			t.Fatal(err)
		}
		const want = "[map[list:<nil> v:1.5] map[list:[1 -Inf] v:NaN] map[list:<nil> v:+Inf]]"
		if a, b := fmt.Sprint(byReference), fmt.Sprint(job.WorkOrder.InputRows); a != want || b != want || fmt.Sprint(job.WorkOrder.ItemRow) != "map[list:[1 -Inf] v:NaN]" {
			t.Errorf("by reference %s, in the order %s, an item %v", a, b, job.WorkOrder.ItemRow)
		}
	})
}
