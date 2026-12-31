package engine

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/ipc"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
)

// The step after a task gets the same rows whether the server held them or
// stored them a batch at a time, and only the first has a limit.
func TestATasksOutputIsTheSameWherever(t *testing.T) {
	skipIfNoPython3(t)
	most := maxTaskDatasetRows
	defer func() { maxTaskDatasetRows = most }()
	source := `
def run(input=None):
    assert input == %s
    out = [{"id": 9007199254740993 + i, "city": "city %%d" %% (i %% 7), "amount": i / 4} for i in range(%d)]
    out[%d]["late"] = "a column of its own"
    out[7]["city"] = None
    return out
`
	run := func(t *testing.T, streamThreshold int64, input string) (failure, file string) {
		t.Helper()
		out, in := filepath.Join(t.TempDir(), "out.csv"), filepath.Join(t.TempDir(), "in.json")
		bundle := fmt.Sprintf(source, cmp.Or(input, "None"), 2*streamBatchRows+500, streamBatchRows+5)
		e := newTaskEngine(t)
		e.eng.StreamThresholdBytes = streamThreshold
		pipe := &models.Pipeline{ID: "large", Name: "large", Enabled: true, OrgID: taskOrg, Nodes: []models.Node{
			{ID: "task", Type: models.NodeTypeTask, Config: map[string]any{
				"max_retries": 0.0,
				"task_bundle": map[string]any{"digest": e.bundle(t, bundle), "format": taskbundlev2.Format},
			}, Interface: map[string]any{
				"contract": "brokoli.task-interface/v1", "inputs": map[string]any{},
				"outputs": map[string]any{"result": map[string]any{"value": map[string]any{"kind": "dataset"}}},
			}},
			{ID: "file", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": out, "format": "csv"}},
		}, Edges: []models.Edge{{From: "task", To: "file"}}}
		if input != "" {
			if err := os.WriteFile(in, []byte(input), 0o600); err != nil {
				t.Fatal(err)
			}
			pipe.Nodes[0].Interface["inputs"] = map[string]any{"input": map[string]any{"value": map[string]any{"kind": "dataset"}}}
			pipe.Nodes = append(pipe.Nodes, models.Node{ID: "in", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": in}})
			pipe.Edges = append(pipe.Edges, models.Edge{From: "in", To: "task"})
		}
		if err := e.s.CreatePipeline(pipe); err != nil {
			t.Fatal(err)
		}
		finished, _ := e.eng.RunPipeline(pipe.ID)
		if finished.Status != models.RunStatusSuccess {
			return finished.Error, ""
		}
		content, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		return "", string(content)
	}

	failure, held := run(t, 0, "")
	if lines := strings.Count(held, "\n"); lines != 2*streamBatchRows+501 || !strings.HasPrefix(held, "id,city,amount,late\n9007199254740993,city 0,0,\n") {
		t.Fatalf("held in memory: %d lines, %.80q, %s", lines, held, failure)
	}
	maxTaskDatasetRows = streamBatchRows
	if failure, _ := run(t, 0, ""); !strings.Contains(failure, "over this server's cap") {
		t.Errorf("more rows than may be held: %q", failure)
	}
	for _, input := range []string{"", `[{"id": 1}]`} {
		if failure, stored := run(t, 100, input); stored != held {
			t.Errorf("stored, with the input %q, the rows are not the same: %d bytes and not %d, %s", input, len(stored), len(held), failure)
		}
	}
}

// A dataset that is stored is checked as one that is held in memory, and one
// that is refused leaves no reference.
func TestStoringWhatATaskWrote(t *testing.T) {
	port := datasetPortWithRow(t, `{"kind":"record","fields":[{"name":"n","type":{"kind":"int64"},"required":true}]}`)
	contract := newRowContract(port, -1, taskinterface.DirectionOutput, "result", ErrTaskOutputContractViolation)
	written := func(rows, bad int) *stagedDataset {
		var b strings.Builder
		for i := range rows {
			if i == bad {
				b.WriteString(`{"n":"bad"}` + "\n")
			} else {
				fmt.Fprintf(&b, `{"n":%d}`+"\n", i)
			}
		}
		dir, size, sum := stageBytes(t, "result.ndjson", []byte(b.String()))
		return &stagedDataset{dir, "result.ndjson", CodecNDJSON, size, sum}
	}
	outputs := streamOutputs(t)

	for _, rows := range []int{0, 1, streamBatchRows, streamBatchRows + 1, 5000} {
		staged := written(rows, -1)
		held, err := staged.inMemory()
		if err != nil {
			t.Fatal(err)
		}
		ref, err := staged.store(outputs, contract)
		if err != nil {
			t.Fatal(err)
		}
		if got := readBack(t, outputs, ref); int(ref.RowCount) != rows || len(got) != rows || rows > 0 && !reflect.DeepEqual(got, held.Rows) || !reflect.DeepEqual(ref.Columns, held.Columns) {
			t.Errorf("%d rows: stored %d with columns %v, held %d with %v", rows, ref.RowCount, ref.Columns, len(held.Rows), held.Columns)
		}
	}

	// Every row of the first thousand is checked, and every tenth after them.
	for bad, refused := range map[int]bool{999: true, 1001: false, 1010: true} {
		staged := written(5000, bad)
		if ref, err := staged.store(outputs, contract); errors.Is(err, ErrTaskOutputContractViolation) != refused || (ref == nil) != refused {
			t.Errorf("row %d is wrong: %v, %v", bad, ref, err)
		} else if failure, ok := errors.AsType[*taskinterface.ValidationFailure](err); ok != refused || refused && failure.Mode != taskinterface.ModeSample {
			t.Errorf("row %d is wrong: the report says %+v", bad, failure)
		}
		held, err := staged.inMemory()
		if err != nil {
			t.Fatal(err)
		}
		known := newRowContract(port, int64(len(held.Rows)), taskinterface.DirectionOutput, "result", ErrTaskOutputContractViolation)
		if err := known.checkAll(held.Rows); errors.Is(err, ErrTaskOutputContractViolation) != refused {
			t.Errorf("row %d is wrong, in memory: %v", bad, err)
		}
	}
	changed := written(5000, -1)
	changed.checksum = "sha256:" + strings.Repeat("0", 64)
	if ref, err := changed.store(outputs, nil); ref != nil || err == nil || !strings.Contains(err.Error(), "integrity") {
		t.Errorf("not what the task said it wrote: %v, %v", ref, err)
	}
	var none *common.DataSet
	if ds, err := changed.inMemory(); ds != none || err == nil {
		t.Errorf("not what the task said it wrote, in memory: %v, %v", ds, err)
	}
}

// A run that succeeds says so when it checked only a sample of the rows.
func TestTheLogSaysWhichRowsWereChecked(t *testing.T) {
	skipIfNoPython3(t)
	typed := map[string]any{"value": map[string]any{"kind": "dataset", "row": map[string]any{
		"kind": "record", "fields": []any{map[string]any{"name": "n", "type": map[string]any{"kind": "int64"}, "required": true}},
	}}}
	untyped := map[string]any{"value": map[string]any{"kind": "dataset"}}
	run := func(t *testing.T, rows int, stored bool, out map[string]any) []string {
		t.Helper()
		e := newTaskEngine(t)
		if stored {
			e.eng.StreamThresholdBytes = 100
		}
		path := filepath.Join(t.TempDir(), "in.json")
		objects := make([]string, rows)
		for i := range objects {
			objects[i] = fmt.Sprintf(`{"n":%d}`, i)
		}
		if err := os.WriteFile(path, []byte("["+strings.Join(objects, ",")+"]"), 0o600); err != nil {
			t.Fatal(err)
		}
		pipe := &models.Pipeline{ID: "sample", Name: "sample", Enabled: true, OrgID: taskOrg, Nodes: []models.Node{
			{ID: "in", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": path}},
			{ID: "task", Type: models.NodeTypeTask, Config: map[string]any{
				"max_retries": 0.0,
				"task_bundle": map[string]any{"digest": e.bundle(t, "def run(input):\n    return input\n"), "format": taskbundlev2.Format},
			}, Interface: map[string]any{
				"contract": "brokoli.task-interface/v1",
				"inputs":   map[string]any{"input": typed}, "outputs": map[string]any{"result": out},
			}},
		}, Edges: []models.Edge{{From: "in", To: "task"}}}
		if err := e.s.CreatePipeline(pipe); err != nil {
			t.Fatal(err)
		}
		finished, _ := e.eng.RunPipeline(pipe.ID)
		if finished.Status != models.RunStatusSuccess {
			t.Fatalf("the run failed: %s", finished.Error)
		}
		logs, err := e.s.GetLogs(finished.ID)
		if err != nil {
			t.Fatal(err)
		}
		var said []string
		for _, line := range logs {
			if line.Message == "" || strings.HasPrefix(line.Message, "checked ") {
				said = append(said, line.NodeID+": "+line.Message)
			}
		}
		return said
	}
	const how = " against its type: the first 1000, and every 10th after them"
	both := []string{
		`task: checked 1051 of the 1505 rows of the input "input"` + how,
		`task: checked 1051 of the 1505 rows of the output "result"` + how,
	}
	for _, stored := range []bool{false, true} {
		if said := run(t, 1505, stored, typed); !slices.Equal(said, both) {
			t.Errorf("stored %v: %q", stored, said)
		}
		if said := run(t, 1000, stored, typed); said != nil {
			t.Errorf("stored %v: every row was checked, and the log says %q", stored, said)
		}
		if said := run(t, 1505, stored, untyped); !slices.Equal(said, both[:1]) {
			t.Errorf("stored %v, with a type for the input only: %q", stored, said)
		}
	}
}

// The order is that of the text, whatever the keys and the values are: a key
// that is read in two ways would be a column that is missing.
func TestTheColumnsOfOddRows(t *testing.T) {
	for line, want := range map[string][]string{
		`{"z":{"y":1,"x":[{"w":2}]},"a":"}","m":null}`:             {"z", "a", "m"},
		`{"b\"c":1,"\u00e9":2,"a\/b":3,"":4}`:                      {`b"c`, "é", "a/b", ""},
		`{"b":1,"a":2,"b":3}`:                                      {"b", "a"},
		"{\"z\xff\":1,\"\\ud800\":2,\"a\":3}":                      {"z\ufffd", "\ufffd", "a"},
		` { "b" : 1 , "a" : {"$bptd":"decimal","value":"1.50"} } `: {"b", "a"},
		`{}`: {},
	} {
		if err := ndjsonTaskBatches(strings.NewReader(line+"\n"), func(ds *common.DataSet) error {
			if !slices.Equal(ds.Columns, want) || len(ds.Rows[0]) != len(want) {
				t.Errorf("%s has the columns %q, want %q, in %v", line, ds.Columns, want, ds.Rows)
			}
			return nil
		}); err != nil {
			t.Errorf("%s: %v", line, err)
		}
	}
}

// A batch keeps its columns while later rows bring others, and a file has a
// batch for its columns when it has no rows.
func TestTheColumnsOfATasksBatches(t *testing.T) {
	var b strings.Builder
	for range streamBatchRows {
		b.WriteString(`{"m":1,"n":1,"o":1}` + "\n")
	}
	b.WriteString(`{"a":1,"m":2}` + "\n")
	var columns [][]string
	if err := ndjsonTaskBatches(strings.NewReader(b.String()), func(ds *common.DataSet) error {
		columns = append(columns, ds.Columns)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if want := [][]string{{"m", "n", "o"}, {"m", "n", "o", "a"}}; !reflect.DeepEqual(columns, want) {
		t.Errorf("the batches have the columns %v, want %v", columns, want)
	}

	var table bytes.Buffer
	schema := arrow.NewSchema([]arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64}, {Name: "city", Type: arrow.BinaryTypes.String}}, nil)
	if err := ipc.NewWriter(&table, ipc.WithSchema(schema)).Close(); err != nil {
		t.Fatal(err)
	}
	empty := table.Bytes()
	for name, content := range map[string][]byte{
		"an empty table":                empty,
		"with something behind its end": append(slices.Clone(empty), make([]byte, 1<<20)...),
	} {
		dir, size, sum := stageBytes(t, "result.arrow", content)
		staged := &stagedDataset{dir, "result.arrow", CodecArrowIPC, size, sum}
		outputs := streamOutputs(t)
		ref, err := staged.store(outputs, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		held, err := staged.inMemory()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if want := []string{"id", "city"}; !reflect.DeepEqual(ref.Columns, want) || !reflect.DeepEqual(held.Columns, want) {
			t.Errorf("%s: stored with columns %v, held with %v", name, ref.Columns, held.Columns)
		}
	}
}

// What is too large for memory is stored, however large an output has to be
// before this server streams it.
func TestAnOutputThatMemoryMayNotHold(t *testing.T) {
	blank := strings.Repeat(" ", 1023) + "\n"
	dir, size, sum := stageBytes(t, "result.ndjson", []byte(`{"n":1}`+"\n"+strings.Repeat(blank, maxTaskDatasetBytes/len(blank))))
	outputs := streamOutputs(t)
	outputs.streamThreshold = math.MaxInt64
	attempt := &taskAttempt{outputs: outputs}
	got, err := attempt.datasetOutput("result", &stagedDataset{dir, "result.ndjson", CodecNDJSON, size, sum}, taskinterface.PortValue{})
	if err != nil || got.outputRef == nil || got.outputRef.RowCount != 1 {
		t.Errorf("a file of %d bytes: %+v, %v", size, got.outputRef, err)
	}
}
