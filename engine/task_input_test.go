package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
)

// serveBlobs is the part of a server that gives a worker its input, and takes
// the files that it returns.
func serveBlobs(t *testing.T, blobs artifact.Store) {
	t.Helper()
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		runID, _, _ := strings.Cut(strings.SplitN(req.URL.Path, "/runs/", 2)[1], "/")
		if req.Method == http.MethodPost {
			ref, err := blobs.Put(req.Context(), runID, req.Body, artifact.PutOptions{MediaType: req.Header.Get("Content-Type")})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"object_id": ref.URI, "checksum": ref.Checksum, "size_bytes": ref.SizeBytes, "media_type": ref.MediaType})
			return
		}
		ref, err := blobs.(artifact.DigestResolver).ResolveDigest(runID, path.Base(req.URL.Path))
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		rc, err := blobs.Open(req.Context(), ref)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer rc.Close()
		_, _ = io.Copy(w, rc)
	}))
	t.Cleanup(plane.Close)
	t.Setenv("BROKOLI_SERVER_URL", plane.URL)
}

// A task gets the same rows from memory, from the store a batch at a time, and
// on a worker that fetches them, as a list or as a table. A row that its
// contract refuses stops it in each case before it has started.
func TestATaskGetsTheSameRowsWhereverTheyAre(t *testing.T) {
	skipIfNoPython3(t)
	const rows = maxInlineTaskInputRows + 2000
	dir := t.TempDir()
	source, started := filepath.Join(dir, "in.json"), filepath.Join(dir, "started")
	var content strings.Builder
	for i := range rows {
		city := fmt.Sprintf(`"<city %d>"`, i%7)
		if i == maxFullValidationRows+1 {
			city = "null" // which the contract refuses, in a row that is not checked
		}
		fmt.Fprintf(&content, `,{"id":%d,"city":%s}`, int64(9007199254740993)+int64(i), city)
	}
	if err := os.WriteFile(source, []byte("["+content.String()[1:]+"]"), 0o600); err != nil {
		t.Fatal(err)
	}
	const task = `
import hashlib, json
def run(input):
    open(%q, "w").close()
    if type(input).__name__ == "Table":
        input = input.select(["id", "city"]).to_pylist()
    elif %q == "table":
        raise TypeError("not a table: %%s" %% type(input))
    text = json.dumps(input, sort_keys=True)
    return [{"rows": len(input), "last": input[-1]["id"], "digest": hashlib.sha256(text.encode()).hexdigest()}]
`
	field := func(name, kind string) map[string]any {
		return map[string]any{"name": name, "required": true, "type": map[string]any{"kind": kind}}
	}
	run := func(t *testing.T, where, as, cityType string) (*models.Run, []common.DataRow) {
		t.Helper()
		e := newTaskEngine(t)
		e.eng.StreamThresholdBytes = 1
		if where == "in memory" {
			e.eng.StreamThresholdBytes = 0
		}
		e.eng.SpillThresholdBytes = 1
		retries := 0.0
		if where == "on a worker" {
			retries = 1
			blobs := e.eng.ArtifactStore.(BlobStoreProvider).Blobs()
			serveBlobs(t, blobs)
			e.eng.DataCapIssuer = testIssuer(t)
			e.eng.InstanceJobQueue = &fakeInstanceJobQueue{attempts: e.s, artifacts: e.eng.ArtifactStore,
				respond: func(job extensions.RunJob) ([]string, []common.DataRow, string) {
					if job.WorkOrder.InputRef == "" || len(job.WorkOrder.InputRows) > 0 {
						t.Errorf("the order holds %d rows, reference %q", len(job.WorkOrder.InputRows), job.WorkOrder.InputRef)
					}
					want, needs := "", as == inputAsTable
					if needs {
						want = artifact.FormatArrowIPC
					}
					if job.WorkOrder.InputFormat != want {
						t.Errorf("the input is stored as %q, want %q", job.WorkOrder.InputFormat, want)
					}
					if slices.Contains(job.RequiredCapabilities, models.FeatureTaskTables) != needs {
						t.Errorf("the job needs %q", job.RequiredCapabilities)
					}
					if job.WorkOrder.CapabilityAttempt != job.Attempt {
						t.Errorf("attempt %d may read the input as attempt %d", job.Attempt, job.WorkOrder.CapabilityAttempt)
					}
					if job.Attempt == 0 {
						return nil, nil, "try again"
					}
					ds, err := ExecuteTaskWorkOrderContext(context.Background(), e.s, job.RunID, job.NodeID, job.WorkOrder)
					if err != nil {
						return nil, nil, err.Error()
					}
					return ds.Columns, ds.Rows, ""
				}}
		}
		pipe := &models.Pipeline{ID: "large", Name: "large", Enabled: true, OrgID: taskOrg,
			Nodes: []models.Node{
				{ID: "src", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": source}},
				{ID: "task", Type: models.NodeTypeTask, Config: map[string]any{
					"max_retries": retries, "retry_delay": 1.0, "input_as": as,
					"task_bundle": map[string]any{"digest": e.bundle(t, fmt.Sprintf(task, started, as)), "format": taskbundlev2.Format},
				}, Interface: map[string]any{
					"contract": "brokoli.task-interface/v1",
					"inputs": map[string]any{"input": map[string]any{"value": map[string]any{"kind": "dataset",
						"row": map[string]any{"kind": "record", "fields": []any{field("id", "int64"), field("city", cityType)}}}}},
					"outputs": map[string]any{"result": map[string]any{"value": map[string]any{"kind": "dataset"}}},
				}},
			},
			Edges: []models.Edge{{From: "src", To: "task"}},
		}
		if err := e.s.CreatePipeline(pipe); err != nil {
			t.Fatal(err)
		}
		run, _ := e.eng.RunPipeline(pipe.ID)
		if run.Status != models.RunStatusSuccess {
			return run, nil
		}
		ds, err := e.eng.ArtifactStore.ReadArtifact(run.ID, "task", "")
		if err != nil {
			t.Fatal(err)
		}
		return run, ds.Rows
	}

	var inMemory []common.DataRow
	for _, c := range [][2]string{
		{"in memory", "rows"}, {"in the store", "rows"}, {"on a worker", "rows"},
		{"in memory", "table"}, {"in the store", "table"}, {"on a worker", "table"},
	} {
		where, as := c[0], c[1]
		t.Run(where+" as "+as, func(t *testing.T) {
			if as == "table" {
				needPyarrow(t)
			}
			finished, got := run(t, where, as, "string")
			if finished.Status != models.RunStatusSuccess {
				t.Fatalf("the run failed: %s", finished.Error)
			}
			if inMemory == nil {
				inMemory = got
			}
			if len(got) != 1 || toF64(got[0]["rows"]) != rows || got[0]["last"] != int64(9007199254740993+rows-1) || !reflect.DeepEqual(got, inMemory) {
				t.Errorf("the task saw %v, and in memory %v", got, inMemory)
			}
			if err := os.Remove(started); err != nil {
				t.Fatal(err)
			}
			finished, _ = run(t, where, as, "int64")
			if !strings.Contains(finished.Error, ErrTaskInputContractViolation.Error()) || !strings.Contains(finished.Error, "$[0]") {
				t.Errorf("rows that the contract refuses: %s, %q", finished.Status, finished.Error)
			}
			if _, err := os.Stat(started); err == nil {
				t.Error("the task started all the same")
			}
		})
	}
}

// The rows of an input in the store share their memory from one batch to the
// next, so whoever keeps them must have rows of its own. An input with no rows
// is an empty file, and one that is given up is no input at all.
func TestAnInputInTheStore(t *testing.T) {
	outputs := newNodeOutputs(newSQLArtifactTestStore(t).Blobs(), "run", 1)
	put := func(n int) *taskInput {
		rows := make([]common.DataRow, n)
		for i := range rows {
			rows[i] = common.DataRow{"id": int64(i)}
		}
		ref, err := outputs.spill(&common.DataSet{Columns: []string{"id"}, Rows: rows}, "")
		if err != nil {
			t.Fatal(err)
		}
		return inputInStore(outputs, ref)
	}
	large := put(20_000)
	ds, err := large.collect(t.Context())
	if err != nil || len(ds.Rows) != 20_000 {
		t.Fatalf("collected %d rows, %v", len(ds.Rows), err)
	}
	for i, row := range ds.Rows {
		if row["id"] != int64(i) {
			t.Fatalf("row %d is %v", i, row)
		}
	}
	for name, input := range map[string]*taskInput{
		"in the store": put(0), "in memory": inputInMemory(&common.DataSet{Columns: []string{"id"}}),
	} {
		path, err := input.stage(t.Context(), t.TempDir(), "input", taskinterface.PortValue{})
		if content, readErr := os.ReadFile(path); err != nil || readErr != nil || len(content) != 0 {
			t.Errorf("no rows, %s: staged %q, %v, %v", name, content, err, readErr)
		}
	}
	if path, err := (*taskInput)(nil).stage(t.Context(), t.TempDir(), "input", taskinterface.PortValue{}); path != "" || err != nil {
		t.Errorf("no input: staged %q, %v", path, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if path, err := large.stage(ctx, t.TempDir(), "input", taskinterface.PortValue{}); path != "" || !errors.Is(err, context.Canceled) {
		t.Errorf("given up: staged %q, %v", path, err)
	}
}

// Up to maxFullValidationRows, every row is checked.
func TestEveryRowOfASmallInputIsChecked(t *testing.T) {
	port := datasetPortWithRow(t, `{"kind":"record","fields":[{"name":"id","type":{"kind":"int64"},"required":true}]}`)
	rows := make([]common.DataRow, maxFullValidationRows)
	for i := range rows {
		rows[i] = common.DataRow{"id": int64(i)}
	}
	rows[len(rows)-1] = common.DataRow{"id": "none"}
	if err := stageTaskRows(t, port, &common.DataSet{Rows: rows}); !errors.Is(err, ErrTaskInputContractViolation) {
		t.Errorf("the last of %d rows is wrong: %v", len(rows), err)
	}
}

func TestReadingRowsOfATask(t *testing.T) {
	most := maxTaskDatasetRows
	maxTaskDatasetRows = 2
	defer func() { maxTaskDatasetRows = most }()
	if rows, err := decodeNDJSONRows(strings.NewReader("{}\n{}\n")); err != nil || len(rows) != 2 {
		t.Errorf("as many rows as allowed: %v, %v", rows, err)
	}
	if _, err := decodeNDJSONRows(strings.NewReader("{}\n{}\n{}\n")); err == nil {
		t.Error("one row too many was read")
	}
	broken := errors.New("broken")
	if _, err := decodeNDJSONRows(io.MultiReader(strings.NewReader("{}\n"), iotest.ErrReader(broken))); !errors.Is(err, broken) {
		t.Errorf("a file that cannot be read to its end: %v", err)
	}
}

// A store that refuses an input does not leave its reader waiting for ever.
func TestAnInputThatTheStoreRefuses(t *testing.T) {
	ended := make(chan struct{})
	input := &taskInput{count: -1, rows: func(context.Context) iter.Seq2[common.DataRow, error] {
		return func(yield func(common.DataRow, error) bool) {
			defer close(ended)
			for range 100_000 {
				if !yield(common.DataRow{"id": int64(1)}, nil) {
					return
				}
			}
		}
	}}
	if _, _, err := spillTaskInput(t.Context(), fullStore{}, "run", input, inputAsRows); !errors.Is(err, errFullDisk) {
		t.Errorf("the store refused, and the error is %v", err)
	}
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Error("the input is still being read")
	}
}

// A step that finds nothing new is normal, and the task after it gets an input
// without rows. It was called without its input, which failed the run. Only a
// task that no step feeds is called without one.
func TestATaskGetsAnInputWithoutRows(t *testing.T) {
	const python = `def run(input=None):
    return [{"rows": -1 if input is None else len(input)}]
`
	bundles := map[string]func(t *testing.T, e *taskTestEngine) string{
		"python": func(t *testing.T, e *taskTestEngine) string { skipIfNoPython3(t); return e.bundle(t, python) },
		"node": func(t *testing.T, e *taskTestEngine) string {
			skipIfNoNode(t)
			return e.nodeBundle(t, "export function run({ input }) { return [{ rows: input === undefined ? -1 : input.length }]; }\n")
		},
		"java": func(t *testing.T, e *taskTestEngine) string {
			return e.jvmBundle(t, "FixtureTask", `import java.util.Map;
public final class FixtureTask {
    public static Object run(Map<String, Object> args) {
        return java.util.List.of(Map.of("rows", args.containsKey("input") ? ((java.util.List<?>) args.get("input")).size() : -1));
    }
}
`)
		},
	}
	for runtime, bundle := range bundles {
		for _, where := range []string{"here", "here in memory", "on a worker"} {
			for name, tc := range map[string]struct {
				content string // of the file that the other step reads
				to      string // where that step leads
				want    int
			}{
				"a row":   {"id\n1\n", "task", 1},
				"no rows": {"id\n", "task", 0},
				"no step": {"id\n1\n", "both", -1},
				"an item": {"id\n1\n", "group", 1},
			} {
				t.Run(runtime+"/"+where+"/"+name, func(t *testing.T) {
					e := newTaskEngine(t)
					task := models.Node{ID: "task", Type: models.NodeTypeTask, Name: "Task", Config: map[string]any{
						"task_bundle": map[string]any{"digest": bundle(t, e), "format": taskbundlev2.Format},
					}, Interface: map[string]any{
						"contract": "brokoli.task-interface/v1",
						"inputs":   map[string]any{"input": map[string]any{"value": map[string]any{"kind": "dataset"}, "cardinality": "optional"}},
						"outputs":  map[string]any{"result": map[string]any{"value": map[string]any{"kind": "dataset"}}},
					}}
					result := "task"
					path := filepath.Join(t.TempDir(), "in.csv")
					if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
						t.Fatal(err)
					}
					p := &models.Pipeline{ID: "p", Name: "p", Enabled: true, OrgID: taskOrg, Nodes: []models.Node{
						{ID: "src", Type: models.NodeTypeSourceFile, Name: "Src", Config: map[string]any{"path": path, "format": "csv"}},
						task,
					}, Edges: []models.Edge{{From: "src", To: tc.to}}}
					if tc.to == "group" {
						if where != "here" {
							t.Skip("a group runs where its run does")
						}
						p.IRVersion = models.IRGroupsVersion
						p.Nodes[1] = models.Node{ID: "group", Type: models.NodeTypeGroup, Name: "Group", Collect: models.CollectUnion,
							Config: map[string]any{"map": map[string]any{"over": "src"}}, Nodes: []models.Node{task}}
						result = "group"
					}
					if where == "here in memory" {
						e.eng.StreamThresholdBytes = -1
					}
					if tc.to == "both" {
						p.Nodes = append(p.Nodes, models.Node{ID: "both", Type: models.NodeTypeUnion, Name: "Both"})
						p.Edges = append(p.Edges, models.Edge{From: "task", To: "both"})
					}
					if err := e.s.CreatePipeline(p); err != nil {
						t.Fatal(err)
					}
					if where == "on a worker" {
						e.eng.InstanceJobQueue = &fakeInstanceJobQueue{attempts: e.s, artifacts: e.eng.ArtifactStore,
							respond: func(job extensions.RunJob) ([]string, []common.DataRow, string) {
								sent, err := json.Marshal(job.WorkOrder)
								var order extensions.InstanceWorkOrder
								if err = errors.Join(err, json.Unmarshal(sent, &order)); err != nil {
									return nil, nil, err.Error()
								}
								ds, err := ExecuteTaskWorkOrderContext(context.Background(), e.s, job.RunID, job.NodeID, &order)
								if err != nil {
									return nil, nil, err.Error()
								}
								return ds.Columns, ds.Rows, ""
							}}
					}
					run, err := e.eng.RunPipeline(p.ID)
					if err != nil {
						t.Fatal(err)
					}
					ds, err := e.eng.ArtifactStore.ReadArtifact(run.ID, result, "")
					if err != nil || len(ds.Rows) != 1 || fmt.Sprint(ds.Rows[0]["rows"]) != fmt.Sprint(tc.want) {
						t.Errorf("the task counted %+v, %v; want %d", ds, err, tc.want)
					}
				})
			}
		}
	}
}
