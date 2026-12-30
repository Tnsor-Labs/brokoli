package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/pkg/taskharness"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
)

// needPyarrow skips a test where the Python of the tests has no pyarrow. The CI
// sets BROKOLI_TEST_PYARROW, so there it fails.
func needPyarrow(t *testing.T) {
	t.Helper()
	skipIfNoPython3(t)
	if out, err := exec.Command("python3", "-c", "import pyarrow, polars, pandas").CombinedOutput(); err != nil {
		if os.Getenv("BROKOLI_TEST_PYARROW") != "" {
			t.Fatalf("BROKOLI_TEST_PYARROW is set: %v\n%s", err, out)
		}
		t.Skip("python3 has no pyarrow, polars and pandas")
	}
}

func readStagedTable(t *testing.T, input taskharness.InputFile) *common.DataSet {
	t.Helper()
	f, err := os.Open(input.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	reader := newArrowPartsReader(f, &artifact.DatasetRef{Format: artifact.FormatArrowParts})
	defer reader.Release()
	all := &common.DataSet{}
	for {
		batch, err := reader.Next()
		if err == io.EOF {
			return all
		}
		if err != nil {
			t.Fatal(err)
		}
		all.Rows = append(all.Rows, batch.Rows...)
	}
}

// storedArrow puts one Arrow stream in the store, as a database's driver does.
func storedArrow(t *testing.T, outputs *nodeOutputs, record arrow.RecordBatch) (*taskInput, []byte) {
	t.Helper()
	var content bytes.Buffer
	w := ipc.NewWriter(&content, ipc.WithSchema(record.Schema()))
	if err := errors.Join(w.Write(record), w.Close()); err != nil {
		t.Fatal(err)
	}
	blob, err := outputs.blobs.Put(t.Context(), "run", bytes.NewReader(content.Bytes()), artifact.PutOptions{MediaType: artifact.MediaTypeArrowIPC})
	if err != nil {
		t.Fatal(err)
	}
	ref := &artifact.DatasetRef{ArtifactRef: *blob, Format: artifact.FormatArrowIPC, RowCount: record.NumRows()}
	for _, field := range record.Schema().Fields() {
		ref.Columns = append(ref.Columns, field.Name)
	}
	return inputInStore(outputs, ref), content.Bytes()
}

func oneRecord(t *testing.T, kind arrow.DataType, fill func(array.Builder)) arrow.RecordBatch {
	t.Helper()
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrow.NewSchema([]arrow.Field{{Name: "c", Type: kind, Nullable: true}}, nil))
	defer b.Release()
	fill(b.Field(0))
	return b.NewRecordBatch()
}

// What is stored as Arrow is copied, unless a task would then see a type that
// it does not see when the same rows come from somewhere else.
func TestATableInTheStoreIsCopied(t *testing.T) {
	outputs := newNodeOutputs(newSQLArtifactTestStore(t).Blobs(), "run", 1)
	for name, c := range map[string]struct {
		record arrow.RecordBatch
		copied bool
		want   any
	}{
		"int32": {oneRecord(t, arrow.PrimitiveTypes.Int32, func(b array.Builder) { b.(*array.Int32Builder).Append(7) }), true, int64(7)},
		"timestamp": {oneRecord(t, &arrow.TimestampType{Unit: arrow.Second}, func(b array.Builder) { b.(*array.TimestampBuilder).Append(0) }),
			false, "1970-01-01T00:00:00Z"},
		// As in rows, where one past int64 is an error and not a number.
		"uint64": {oneRecord(t, arrow.PrimitiveTypes.Uint64, func(b array.Builder) { b.(*array.Uint64Builder).Append(8) }), false, int64(8)},
	} {
		for _, port := range []taskinterface.PortValue{{}, datasetPortWithRow(t, `{"kind":"record","fields":[{"name":"c","type":{"kind":"unknown"},"required":true}]}`)} {
			input, stored := storedArrow(t, outputs, c.record)
			staged, err := input.stageAs(t.Context(), inputAsTable, t.TempDir(), "input", port)
			if err != nil || staged.Codec != CodecArrowIPC || staged.As != inputAsTable {
				t.Fatalf("%s: staged %+v, %v", name, staged, err)
			}
			content, err := os.ReadFile(staged.Path)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(content, stored) != c.copied {
				t.Errorf("%s: the stored bytes were copied: %v", name, !c.copied)
			}
			if got := readStagedTable(t, staged).Rows; len(got) != 1 || got[0]["c"] != c.want {
				t.Errorf("%s: the table has %v, want %v", name, got, c.want)
			}
		}
	}
}

func TestATableFromRows(t *testing.T) {
	rows := make([]common.DataRow, 2*streamBatchRows+1)
	for i := range rows {
		rows[i] = common.DataRow{"n": int64(i), "late": nil}
	}
	rows[streamBatchRows]["n"] = 0.5 // whole numbers until the second batch
	rows[len(rows)-1]["late"] = "x"
	ds := &common.DataSet{Columns: []string{"n", "late"}, Rows: rows}
	staged, err := inputInMemory(ds).stageAs(t.Context(), inputAsTable, t.TempDir(), "input", taskinterface.PortValue{})
	if err != nil || staged.Codec != CodecArrowIPC {
		t.Fatalf("staged %+v, %v", staged, err)
	}
	if got := readStagedTable(t, staged).Rows; !reflect.DeepEqual(got, rows) {
		t.Errorf("%d rows came back as %d, or with other values", len(rows), len(got))
	}

	// Whatever the store has it as, the task gets the same.
	outputs := newNodeOutputs(newSQLArtifactTestStore(t).Blobs(), "run", 1)
	ref, err := outputs.spill(ds, "")
	if err != nil {
		t.Fatal(err)
	}
	staged, err = inputInStore(outputs, ref).stageAs(t.Context(), inputAsTable, t.TempDir(), "input", taskinterface.PortValue{})
	if err != nil {
		t.Fatal(err)
	}
	if got := readStagedTable(t, staged).Rows; !reflect.DeepEqual(got, rows) {
		t.Errorf("stored as %s, %d rows came back as %d, or with other values", ref.Format, len(rows), len(got))
	}

	// Batches of another size than the ones that are written, of a format or
	// with a type that is not copied.
	for i, row := range rows {
		row["at"] = time.Unix(int64(i), 0).UTC().Format(time.RFC3339)
	}
	ds.Columns = append(ds.Columns, "at")
	for _, format := range []string{artifact.FormatNDJSON, artifact.FormatArrowIPC} {
		var content bytes.Buffer
		if format == artifact.FormatNDJSON {
			_, err = encodeNDJSON(&content, ds)
		} else {
			err = arrowWithTimes(&content, rows, 700)
		}
		if err != nil {
			t.Fatal(err)
		}
		blob, err := outputs.blobs.Put(t.Context(), "run", &content, artifact.PutOptions{})
		if err != nil {
			t.Fatal(err)
		}
		stored := inputInStore(outputs, &artifact.DatasetRef{ArtifactRef: *blob, Format: format, Columns: ds.Columns, RowCount: int64(len(rows))})
		staged, err := stored.stageAs(t.Context(), inputAsTable, t.TempDir(), "input", taskinterface.PortValue{})
		if err != nil {
			t.Fatal(err)
		}
		if got := readStagedTable(t, staged).Rows; !reflect.DeepEqual(got, rows) {
			t.Errorf("stored as %s, %d rows came back as %d, or with other values", format, len(rows), len(got))
		}
	}

	// No Arrow type holds a list, at the start or later.
	for _, at := range []int{0, len(rows) - 1} {
		rows[at]["late"] = []any{int64(1)}
		staged, err = inputInMemory(ds).stageAs(t.Context(), inputAsTable, t.TempDir(), "input", taskinterface.PortValue{})
		if err != nil || staged.Codec != CodecNDJSON || staged.As != inputAsTable {
			t.Fatalf("a list in row %d: staged %+v, %v", at, staged, err)
		}
		f, err := os.Open(staged.Path)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodeNDJSONRows(f)
		_ = f.Close()
		if err != nil || len(got) != len(rows) {
			t.Errorf("a list in row %d: %d of %d rows, %v", at, len(got), len(rows), err)
		}
		rows[at]["late"] = nil
	}
}

// A worker gets the table that a task on this server would. It is copied there,
// and what the store has is copied here.
func TestATableForAWorker(t *testing.T) {
	outputs := newNodeOutputs(newSQLArtifactTestStore(t).Blobs(), "run", 1)
	plain, copied := storedArrow(t, outputs, oneRecord(t, arrow.PrimitiveTypes.Int32, func(b array.Builder) { b.(*array.Int32Builder).Append(7) }))
	times, _ := storedArrow(t, outputs, oneRecord(t, &arrow.TimestampType{Unit: arrow.Second}, func(b array.Builder) { b.(*array.TimestampBuilder).Append(0) }))
	rows := func(values ...any) *taskInput {
		ds := &common.DataSet{Columns: []string{"c", "a"}}
		for _, v := range values {
			ds.Rows = append(ds.Rows, common.DataRow{"c": v, "a": "x"})
		}
		return inputInMemory(ds)
	}
	wider := rows(append(slices.Repeat([]any{int64(1)}, streamBatchRows), 0.5)...)
	noNulls := datasetPortWithRow(t, `{"kind":"record","fields":[{"name":"c","type":{"kind":"unknown"},"required":true}],"additional_fields":true}`)
	// fetched is what a worker has of an input, and stored what it fetches.
	fetched := func(t *testing.T, blobs artifact.Store, digest, format string, columns []string) (input *taskInput, stored *[]byte, fetches *int) {
		t.Helper()
		stored, fetches = new([]byte), new(int)
		plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			*fetches++
			rc, err := blobs.Open(r.Context(), mustResolve(t, blobs, "run", digest))
			if err != nil {
				t.Error(err)
				return
			}
			defer rc.Close()
			if *stored, err = io.ReadAll(rc); err != nil {
				t.Error(err)
			}
			_, _ = w.Write(*stored)
		}))
		t.Cleanup(plane.Close)
		input, err := inputByReference(&extensions.InstanceWorkOrder{ControlPlaneURL: plane.URL},
			extensions.WorkOrderInput{Ref: digest, Format: format, Capability: "c", Columns: columns}, "run", "task")
		if err != nil {
			t.Fatal(err)
		}
		return input, stored, fetches
	}
	for name, c := range map[string]struct {
		input  *taskInput
		format string
	}{
		"copied":         {plain, artifact.FormatArrowIPC},
		"with a time":    {times, artifact.FormatArrowIPC},
		"in memory":      {rows(int64(1), int64(2)), artifact.FormatArrowIPC},
		"wider later on": {wider, artifact.FormatArrowParts},
		"with a list":    {rows([]any{int64(1)}), ""},
		"without rows":   {rows(), artifact.FormatArrowIPC},
	} {
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			blobs := artifact.NewLocalDiskStore(t.TempDir())
			counter := &putCounter{Store: blobs}
			digest, format, err := spillTaskInput(t.Context(), counter, "run", c.input, inputAsTable)
			if err != nil || format != c.format {
				t.Fatalf("stored as %q, %v, want %q", format, err, c.format)
			}
			if left, _ := os.ReadDir(tmp); len(left) > 0 || counter.puts != 1 {
				t.Errorf("%v is left behind, and %d files are in the store", left, counter.puts)
			}
			there, stored, fetches := fetched(t, blobs, digest, format, c.input.columns)
			if format == "" {
				return // NDJSON, which the harness makes a table of
			}
			for _, port := range []taskinterface.PortValue{{}, noNulls} {
				*fetches = 0
				var files [2][]byte
				for i, input := range []*taskInput{c.input, there} {
					staged, err := input.stageAs(t.Context(), inputAsTable, t.TempDir(), "input", port)
					if err != nil {
						t.Fatal(err)
					}
					if files[i], err = os.ReadFile(staged.Path); err != nil {
						t.Fatal(err)
					}
				}
				if *fetches != 1 {
					t.Errorf("the worker fetched it %d times", *fetches)
				}
				if !bytes.Equal(files[0], files[1]) || !bytes.Equal(files[0], *stored) {
					t.Errorf("the table is %d bytes here, %d in the store and %d on the worker, or has other values", len(files[0]), len(*stored), len(files[1]))
				}
			}
			if name == "copied" && !bytes.Equal(*stored, copied) {
				t.Error("what the store has was not copied")
			}
		})
	}

	// The rows after a column has become wider are checked too.
	blobs := artifact.NewLocalDiskStore(t.TempDir())
	bad := rows(slices.Concat(slices.Repeat([]any{int64(1)}, streamBatchRows), []any{0.5}, slices.Repeat([]any{nil}, 100))...)
	digest, format, err := spillTaskInput(t.Context(), blobs, "run", bad, inputAsTable)
	if err != nil || format != artifact.FormatArrowParts {
		t.Fatalf("stored as %q, %v", format, err)
	}
	there, _, _ := fetched(t, blobs, digest, format, bad.columns)
	if _, err := there.stageAs(t.Context(), inputAsTable, t.TempDir(), "input", noNulls); !errors.Is(err, ErrTaskInputContractViolation) {
		t.Errorf("a null that the contract refuses: %v", err)
	}

	if _, _, err := spillTaskInput(t.Context(), fullStore{}, "run", rows(int64(1)), inputAsTable); !errors.Is(err, errFullDisk) {
		t.Errorf("the store refused, and the error is %v", err)
	}
}

// arrowWithTimes writes the rows as one stream, with the column at as a time.
func arrowWithTimes(w io.Writer, rows []common.DataRow, size int) error {
	schema := arrow.NewSchema([]arrow.Field{
		{Name: "n", Type: arrow.PrimitiveTypes.Float64, Nullable: true},
		{Name: "late", Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: "at", Type: &arrow.TimestampType{Unit: arrow.Second}, Nullable: true},
	}, nil)
	out := ipc.NewWriter(w, ipc.WithSchema(schema))
	b := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer b.Release()
	for i, row := range rows {
		switch n := row["n"].(type) {
		case int64:
			b.Field(0).(*array.Float64Builder).Append(float64(n))
		case float64:
			b.Field(0).(*array.Float64Builder).Append(n)
		}
		if late, ok := row["late"].(string); ok {
			b.Field(1).(*array.StringBuilder).Append(late)
		} else {
			b.Field(1).AppendNull()
		}
		b.Field(2).(*array.TimestampBuilder).Append(arrow.Timestamp(i))
		if i%size == size-1 || i == len(rows)-1 {
			if err := out.Write(b.NewRecordBatch()); err != nil {
				return err
			}
		}
	}
	return out.Close()
}

func TestATableThatIsNoInputOrRefused(t *testing.T) {
	empty := inputInMemory(&common.DataSet{Columns: []string{"a", "b"}})
	staged, err := empty.stageAs(t.Context(), inputAsTable, t.TempDir(), "input", taskinterface.PortValue{})
	if err != nil || staged.Path == "" {
		t.Fatalf("without rows: staged %+v, %v", staged, err)
	}
	f, err := os.Open(staged.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	reader, err := NewArrowBatchReader(f, nil)
	if err != nil || !reflect.DeepEqual(reader.Columns(), []string{"a", "b"}) {
		t.Errorf("a table without rows has the columns %v, %v", reader.Columns(), err)
	}
	if staged, err := (*taskInput)(nil).stageAs(t.Context(), inputAsTable, t.TempDir(), "input", taskinterface.PortValue{}); staged != (taskharness.InputFile{}) || err != nil {
		t.Errorf("no input: staged %+v, %v", staged, err)
	}

	port := datasetPortWithRow(t, `{"kind":"record","fields":[{"name":"c","type":{"kind":"string"},"required":true}]}`)
	outputs := newNodeOutputs(newSQLArtifactTestStore(t).Blobs(), "run", 1)
	number := oneRecord(t, arrow.PrimitiveTypes.Int64, func(b array.Builder) { b.(*array.Int64Builder).Append(1) })
	stored, _ := storedArrow(t, outputs, number)
	for name, input := range map[string]*taskInput{"copied": stored, "encoded": inputInMemory(&common.DataSet{Columns: []string{"c"}, Rows: []common.DataRow{{"c": int64(1)}}})} {
		if _, err := input.stageAs(t.Context(), inputAsTable, t.TempDir(), "input", port); !errors.Is(err, ErrTaskInputContractViolation) {
			t.Errorf("%s: a row that the contract refuses: %v", name, err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := input.stageAs(ctx, inputAsTable, t.TempDir(), "input", taskinterface.PortValue{}); name == "copied" && !errors.Is(err, context.Canceled) {
			t.Errorf("%s: given up: %v", name, err)
		}
	}
}

func TestWhatATaskTakesItsInputAs(t *testing.T) {
	for value, want := range map[any]string{nil: "rows", "": "rows", "rows": "rows", "table": "table", "frame": "", 1: ""} {
		got, err := taskInputAs(map[string]any{"input_as": value})
		if got != want || (err != nil) != (want == "") {
			t.Errorf("input_as %v is %q, %v", value, got, err)
		}
	}
	node := models.Node{ID: "t", Name: "Score", Type: models.NodeTypeTask, Config: map[string]any{
		"input_as": "frame", "task_bundle": map[string]any{"digest": "sha256:" + strings.Repeat("a", 64), "format": taskbundlev2.Format}}}
	if err := ValidatePipeline(&models.Pipeline{Name: "p", Nodes: []models.Node{node}}); err == nil || !strings.Contains(err.Error(), `input_as is frame, and has to be "rows" or "table"`) {
		t.Errorf("a pipeline with it: %v", err)
	}
	for runtime, ok := range map[string]bool{taskbundlev2.RuntimePython: true, taskbundlev2.RuntimeNode: false, taskbundlev2.RuntimeJVM: false} {
		if err := requireTables(&taskbundlev2.Payload{Runtime: runtime}); (err == nil) != ok {
			t.Errorf("a table for %s: %v", runtime, err)
		}
	}
}

// A task may return a table of any library that has the Arrow stream interface.
func TestATaskReturnsATable(t *testing.T) {
	needPyarrow(t)
	const table = `
import datetime, decimal, pyarrow as pa, polars as pl
def run():
    return %s
`
	for name, c := range map[string]struct {
		value string
		want  []common.DataRow
		fails string
	}{
		"pyarrow": {value: `pa.table({"id": [9007199254740993, None], "x": [0.5, 2.0], "d": [datetime.date(2026, 1, 2)] * 2, "m": [decimal.Decimal("1.50")] * 2})`,
			want: []common.DataRow{{"id": int64(9007199254740993), "x": 0.5, "d": "2026-01-02", "m": "1.50"}, {"id": nil, "x": int64(2), "d": "2026-01-02", "m": "1.50"}}},
		"polars": {value: `pl.DataFrame({"s": ["a", "b"], "c": pl.Series(["u", "v"], dtype=pl.Categorical)})`,
			want: []common.DataRow{{"s": "a", "c": "u"}, {"s": "b", "c": "v"}}},
		"no rows": {value: `pa.table({"id": pa.array([], pa.int64())})`},
		"NaN":     {value: `pa.table({"x": [1.0, float("nan")]})`, fails: "column 'x' of the table has a value that is NaN"},
		"a list":  {value: `pa.table({"l": [[1]]})`, fails: "column 'l' of the table is a list"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTaskEngine(t)
			pipe := &models.Pipeline{ID: "p", Name: "p", Enabled: true, OrgID: taskOrg, Nodes: []models.Node{{ID: "task", Type: models.NodeTypeTask,
				Config: map[string]any{"task_bundle": map[string]any{"digest": e.bundle(t, strings.Replace(table, "%s", c.value, 1)), "format": taskbundlev2.Format}},
				Interface: map[string]any{"contract": "brokoli.task-interface/v1",
					"outputs": map[string]any{"result": map[string]any{"value": map[string]any{"kind": "dataset"}}}}}}}
			if err := e.s.CreatePipeline(pipe); err != nil {
				t.Fatal(err)
			}
			run, _ := e.eng.RunPipeline(pipe.ID)
			if c.fails != "" {
				if run.Status != models.RunStatusFailed || !strings.Contains(run.Error, c.fails) {
					t.Fatalf("%s: %s", run.Status, run.Error)
				}
				return
			}
			if run.Status != models.RunStatusSuccess {
				t.Fatalf("the run failed: %s", run.Error)
			}
			ds, err := e.eng.ArtifactStore.ReadArtifact(run.ID, "task", "")
			if err != nil {
				t.Fatal(err)
			}
			if len(ds.Rows) != len(c.want) || len(c.want) > 0 && !reflect.DeepEqual(ds.Rows, c.want) {
				t.Errorf("the next step gets %v, want %v", ds.Rows, c.want)
			}
		})
	}
}

// A process that the task left behind may still write to its output.
func TestATaskOutputThatGrowsIsReadToTheSizeThatWasChecked(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.ndjson")
	content := []byte("{\"n\":1}\n")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	staged := stagedDataset{dir: dir, path: "out.ndjson", codec: CodecNDJSON, size: int64(len(content)), checksum: fmt.Sprintf("sha256:%x", sha256.Sum256(content))}
	f, err := staged.open(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.WriteFile(path, bytes.Repeat(content, 2), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(f); err != nil || !bytes.Equal(got, content) {
		t.Errorf("read %q, %v", got, err)
	}
}
