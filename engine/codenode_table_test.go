package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// The same step on rows and on a table, wherever its rows are and whichever way
// its Python runs.
func TestAScriptTakesATableAndReturnsOne(t *testing.T) {
	needPyarrow(t)
	const onRows = `
for r in rows:
    r["double"] = r["n"] * 2
output_data = {"columns": columns + ["double"], "rows": rows}
`
	const onTable = `
import pyarrow as pa, pyarrow.compute as pc
assert isinstance(rows, pa.Table) and columns == rows.column_names, (type(rows), columns)
%s`
	returns := map[string]string{
		"itself":    `output_data = rows.append_column("double", pc.multiply(rows["n"], 2))`,
		"in a dict": `output_data = {"rows": rows.append_column("double", pc.multiply(rows["n"], 2))}`,
		"polars": `
import polars as pl
output_data = pl.from_arrow(rows).with_columns(double=pl.col("n") * 2)`,
		"rows": `output_data = {"columns": columns + ["double"], "rows": [{**r, "double": r["n"] * 2} for r in rows.to_pylist()]}`,
		"emit": `
begin_emit(columns + ["double"])
for r in rows.to_pylist():
    emit({**r, "double": r["n"] * 2})`,
	}
	const count = 2500
	rows := make([]map[string]any, count)
	for i := range rows {
		rows[i] = map[string]any{"n": 1<<53 + 1 + i, "x": float64(i) / 4, "s": fmt.Sprintf("text é %d", i), "wider": 1}
		if i >= 2*streamBatchRows { // whole numbers for more than one batch
			rows[i]["wider"] = 0.5
		}
	}
	source, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "in.json")
	if err := os.WriteFile(path, source, 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(t *testing.T, threshold int64, config map[string]any) *common.DataSet {
		t.Helper()
		eng, s := newResumeTestEngine(t)
		eng.SpillThresholdBytes, eng.StreamThresholdBytes = threshold, threshold
		pipe := &models.Pipeline{ID: "p", Name: "p", Enabled: true,
			Nodes: []models.Node{{ID: "in", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": path}},
				{ID: "code", Type: models.NodeTypeCode, Config: config}},
			Edges: []models.Edge{{From: "in", To: "code"}}}
		if err := s.CreatePipeline(pipe); err != nil {
			t.Fatal(err)
		}
		run, _ := eng.RunPipeline(pipe.ID)
		if run.Status != models.RunStatusSuccess {
			t.Fatalf("the run failed: %s", run.Error)
		}
		ds, err := eng.ArtifactStore.ReadArtifact(run.ID, "code", "")
		if err != nil {
			t.Fatal(err)
		}
		return ds
	}
	want := run(t, -1, map[string]any{"script": onRows})
	if len(want.Rows) != count {
		t.Fatalf("%d rows", len(want.Rows))
	}
	for _, pool := range []string{"1", "0"} {
		for where, threshold := range map[string]int64{"in memory": -1, "in the store": 1} {
			for name, script := range returns {
				t.Run("pool="+pool+"/"+where+"/"+name, func(t *testing.T) {
					t.Setenv("BROKOLI_CODE_POOL", pool)
					got := run(t, threshold, map[string]any{"input_as": "table", "script": strings.Replace(onTable, "%s", script, 1)})
					if !reflect.DeepEqual(got.Columns, want.Columns) {
						t.Errorf("columns %v, want %v", got.Columns, want.Columns)
					}
					// As text: a script that returns rows writes 1.0, which is a
					// float64 when it is read, and a whole number elsewhere is an int64.
					if fmt.Sprint(got.Rows) != fmt.Sprint(want.Rows) {
						t.Errorf("other rows: %d, the first is %v and not %v", len(got.Rows), got.Rows[0], want.Rows[0])
					}
				})
			}
		}
	}
}

func TestAScriptsTableWithoutAFile(t *testing.T) {
	needPyarrow(t)
	table := map[string]any{"input_as": "table"}
	for _, pool := range []string{"1", "0"} {
		t.Run("pool="+pool, func(t *testing.T) {
			t.Setenv("BROKOLI_CODE_POOL", pool)
			for name, c := range map[string]struct {
				script string
				input  *common.DataSet
				config map[string]any
				want   *common.DataSet
			}{
				"no input": {"assert rows.num_rows == 0 and columns == []\nimport pyarrow as pa\noutput_data = pa.table({'a': [1]})", nil, table,
					&common.DataSet{Columns: []string{"a"}, Rows: []common.DataRow{{"a": int64(1)}}}},
				"no rows": {"assert columns == ['a', 'b'], columns", &common.DataSet{Columns: []string{"a", "b"}}, table,
					&common.DataSet{Columns: []string{"a", "b"}, Rows: []common.DataRow{}}},
				// No Arrow type of the engine holds a list, and the column of a
				// table does. Bytes stay bytes on that way too.
				"a list": {"assert columns == ['raw', 'l'] and rows['l'].to_pylist() == [[1, 2]] and rows['raw'].to_pylist() == [b'\\xff'], rows\noutput_data = rows.drop_columns(['l'])",
					&common.DataSet{Columns: []string{"raw", "l"}, Rows: []common.DataRow{{"l": []any{int64(1), int64(2)}, "raw": common.Binary("\xff")}}}, table,
					&common.DataSet{Columns: []string{"raw"}, Rows: []common.DataRow{{"raw": common.Binary("\xff")}}}},
				// Each of the two columns starts a new Arrow stream.
				"wider values later": {"import pyarrow as pa\nassert rows.schema.types == [pa.int64(), pa.float64()], rows.schema\noutput_data = rows.slice(rows.num_rows - 1)",
					&common.DataSet{Columns: []string{"late", "wider"}, Rows: slices.Concat(
						slices.Repeat([]common.DataRow{{"late": nil, "wider": int64(1)}}, streamBatchRows),
						slices.Repeat([]common.DataRow{{"late": nil, "wider": 0.5}}, streamBatchRows),
						[]common.DataRow{{"late": int64(7), "wider": 1.5}})}, table,
					&common.DataSet{Columns: []string{"late", "wider"}, Rows: []common.DataRow{{"late": int64(7), "wider": 1.5}}}},
				"a filtered frame": {"frame = rows.to_pandas()\noutput_data = frame[frame.a > 1]",
					&common.DataSet{Columns: []string{"a"}, Rows: []common.DataRow{{"a": int64(1)}, {"a": int64(2)}}}, table,
					&common.DataSet{Columns: []string{"a"}, Rows: []common.DataRow{{"a": int64(2)}}}},
				// A script on rows may still return a table.
				"from rows": {"import pyarrow as pa\noutput_data = pa.Table.from_pylist([{'a': r['a'] + 1} for r in rows])",
					&common.DataSet{Columns: []string{"a"}, Rows: []common.DataRow{{"a": int64(1)}}}, nil,
					&common.DataSet{Columns: []string{"a"}, Rows: []common.DataRow{{"a": int64(2)}}}},
			} {
				got, _, err := ExecuteCodeNode(c.script, c.input, c.config, nil, nil, 60)
				if err != nil {
					t.Errorf("%s: %v", name, err)
				} else if !reflect.DeepEqual(got, c.want) {
					t.Errorf("%s: got %v, want %v", name, got, c.want)
				}
			}
			for script, want := range map[string]string{
				"output_data = rows.append_column('l', [[[1]]])":                                        "column 'l' of the table is a list",
				"import pyarrow as pa\noutput_data = pa.table({'u': pa.array([2**64-1], pa.uint64())})": "column 'u' of the table is a uint64",
				"raise ValueError('mine')":                                                              "mine",
			} {
				_, _, err := ExecuteCodeNode(script, &common.DataSet{Columns: []string{"a"}, Rows: []common.DataRow{{"a": int64(1)}}}, table, nil, nil, 60)
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("%s: %v, want %q", script, err, want)
				}
			}
		})
	}
}

// The engine holds a batch at a time, so a script that returns one large batch
// must not make it hold all of them.
func TestAReturnedTableHasSmallBatches(t *testing.T) {
	needPyarrow(t)
	res, err := executeCodeNodeStreamed(t.Context(), "import pyarrow as pa\noutput_data = pa.table({'n': range(25_000)})", nil, codeInput{}, nil, nil, nil, 60, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(res.outputPath)
	f, err := os.Open(res.outputPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	batches, err := NewArrowBatchReader(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer batches.Release()
	next := int64(0)
	for {
		batch, err := batches.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(batch.Rows) > 10_000 {
			t.Errorf("a batch of %d rows", len(batch.Rows))
		}
		for _, row := range batch.Rows {
			if row["n"] != next {
				t.Fatalf("row %d is %v", next, row)
			}
			next++
		}
	}
	if next != 25_000 {
		t.Errorf("%d rows", next)
	}
	for _, n := range []int{3, 10_001} {
		if ds, err := res.head(n); err != nil || len(ds.Rows) != n {
			t.Errorf("the first %d rows are %d, %v", n, len(ds.Rows), err)
		}
	}
}

func TestAPreviewOfAScriptOnATable(t *testing.T) {
	needPyarrow(t)
	path := filepath.Join(t.TempDir(), "in.csv")
	if err := os.WriteFile(path, []byte("a\n1\n2\n3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	eng, _ := newResumeTestEngine(t)
	results, err := eng.DryRun(&models.Pipeline{ID: "p", Name: "p",
		Nodes: []models.Node{{ID: "in", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": path}},
			{ID: "code", Type: models.NodeTypeCode, Config: map[string]any{"input_as": "table", "script": "import pyarrow as pa\noutput_data = pa.concat_tables([rows] * 10)"}}},
		Edges: []models.Edge{{From: "in", To: "code"}}}, 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		if r.Status != "success" || r.NodeID == "code" && len(r.Rows) != 2 {
			t.Errorf("%+v", r)
		}
	}
}

func TestWhichScriptsCanTakeATable(t *testing.T) {
	for name, c := range map[string]struct {
		config map[string]any
		want   string
	}{
		"python":     {map[string]any{"script": "pass", "input_as": "table"}, ""},
		"typescript": {map[string]any{"script": "1", "language": "typescript", "input_as": "table"}, "only a Python script can have"},
		"bundle":     {map[string]any{"task_bundle": map[string]any{"digest": "sha256:" + strings.Repeat("a", 64), "format": "task-bundle/v1"}, "input_as": "table"}, "it has no pyarrow"},
		"misspelt":   {map[string]any{"script": "pass", "input_as": "tables"}, `has to be "rows" or "table"`},
	} {
		err := ValidatePipeline(&models.Pipeline{Name: "p", Nodes: []models.Node{{ID: "c", Name: "Code", Type: models.NodeTypeCode, Config: c.config}}})
		if err.HasErrors() != (c.want != "") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// The file is what user code wrote. One that the store would have written is
// kept as it is, and any other goes through rows.
func TestATableOfUserCodeInTheStore(t *testing.T) {
	stream := func(record arrow.RecordBatch) []byte {
		var content bytes.Buffer
		w := ipc.NewWriter(&content, ipc.WithSchema(record.Schema()))
		if err := errors.Join(w.Write(record), w.Close()); err != nil {
			t.Fatal(err)
		}
		return content.Bytes()
	}
	text := stream(oneRecord(t, arrow.BinaryTypes.String, func(b array.Builder) { b.(*array.StringBuilder).AppendValues([]string{"one", "two"}, nil) }))
	time := stream(oneRecord(t, &arrow.TimestampType{Unit: arrow.Second}, func(b array.Builder) { b.(*array.TimestampBuilder).Append(0) }))
	offsets := []byte{0, 0, 0, 0, 3, 0, 0, 0, 6, 0, 0, 0}
	if bytes.Count(text, offsets) != 1 {
		t.Fatal("the offsets of the text are not where this test looks for them")
	}
	outside := bytes.Replace(text, offsets, []byte{0, 0, 0, 0, 3, 0, 0, 0, 0xff, 0xff, 0, 0}, 1)
	backwards := bytes.Replace(text, offsets, []byte{0, 0, 0, 0, 9, 0, 0, 0, 6, 0, 0, 0}, 1)
	number := datasetPortWithRow(t, `{"kind":"record","fields":[{"name":"c","type":{"kind":"int","bits":64},"required":true}]}`)

	for name, c := range map[string]struct {
		content []byte
		number  bool
		copied  bool
		want    []common.DataRow
		fails   string
	}{
		"text":        {content: text, copied: true, want: []common.DataRow{{"c": "one"}, {"c": "two"}}},
		"a time":      {content: time, want: []common.DataRow{{"c": "1970-01-01T00:00:00Z"}}},
		"outside":     {content: outside, fails: "offsets out of bounds"},
		"backwards":   {content: backwards, fails: "batch after row 0"},
		"checked":     {content: backwards, number: true, fails: "batch after row 0"},
		"cut off":     {content: text[:len(text)/2], fails: "arrow"},
		"refused":     {content: text, number: true, fails: "contract"},
		"not a table": {content: []byte(`{"a":1}`), fails: "not a readable arrow ipc stream"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			outputs := newNodeOutputs(artifact.NewLocalDiskStore(dir), "run", 1)
			var contract *rowContract
			if c.number {
				contract = newRowContract(number, -1, "output", "result", errors.New("contract"))
			}
			ref, err := storeTable(outputs, bytes.NewReader(c.content), contract)
			if c.fails != "" {
				if err == nil || !strings.Contains(err.Error(), c.fails) {
					t.Fatalf("%v, want %q", err, c.fails)
				}
				if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
					if err == nil && !entry.IsDir() {
						t.Errorf("%s is left in the store", path)
					}
					return err
				}); err != nil {
					t.Error(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			blob, err := outputs.blobs.Open(t.Context(), &ref.ArtifactRef)
			if err != nil {
				t.Fatal(err)
			}
			defer blob.Close()
			if content, err := io.ReadAll(blob); err != nil || bytes.Equal(content, c.content) != c.copied {
				t.Errorf("copied: %v, %v", !c.copied, err)
			}
			if got := readBack(t, outputs, ref); !reflect.DeepEqual(got, c.want) || ref.RowCount != int64(len(c.want)) {
				t.Errorf("%d rows: %v, want %v", ref.RowCount, got, c.want)
			}
		})
	}

	t.Setenv("BROKOLI_STREAM_CODEC", "ndjson")
	if ref, err := storeTable(streamOutputs(t), bytes.NewReader(text), nil); err != nil || ref.Format != artifact.FormatNDJSON {
		t.Errorf("where only NDJSON is stored: %+v, %v", ref, err)
	}
	t.Setenv("BROKOLI_STREAM_CODEC", "")

	// A store that fails ends the copy, with its own reason.
	outputs := newNodeOutputs(&failingStore{}, "run", 1)
	if _, err := storeTable(outputs, bytes.NewReader(text), nil); err == nil || !strings.Contains(err.Error(), "no space left on device") {
		t.Errorf("a full disk: %v", err)
	}
}
