package engine

// Tests for mapping a task node (ADR-050 phase 1, #967): the bundle runs
// once per item with that item as its one-row input, locally and on
// remote workers, each item its own instance.

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
	"github.com/Tnsor-Labs/brokoli/store"
)

// mappedTaskSource doubles each item's n and says how many rows it saw,
// so a test can tell the task got exactly its one item.
const mappedTaskSource = "def run(input):\n    rows = list(input)\n    return [{'id': r['id'], 'doubled': int(r['n']) * 2, 'seen': len(rows)} for r in rows]\n"

func mappedTaskInterface() map[string]any {
	dataset := map[string]any{"value": map[string]any{"kind": "dataset"}}
	return map[string]any{"contract": "brokoli.task-interface/v1",
		"inputs": map[string]any{"input": dataset}, "outputs": map[string]any{"result": dataset}}
}

func mappedTaskPipeline(t *testing.T, id, orgID, csvPath, digest string, block map[string]any) *models.Pipeline {
	t.Helper()
	return &models.Pipeline{
		ID: id, Name: id, Enabled: true, OrgID: orgID,
		Nodes: []models.Node{
			{ID: "items", Type: models.NodeTypeSourceFile, Name: "Items", Config: map[string]any{"path": csvPath, "format": "csv"}},
			{ID: "task", Type: models.NodeTypeTask, Name: "Task", Config: map[string]any{
				"task_bundle": map[string]any{"digest": digest, "format": taskbundlev2.Format},
				"map":         block,
			}, Interface: mappedTaskInterface()},
		},
		Edges:     []models.Edge{{From: "items", To: "task"}},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
}

func doubledByID(t *testing.T, ds *common.DataSet) string {
	t.Helper()
	var got []string
	for _, r := range ds.Rows {
		if toF64(r["seen"]) != 1 {
			t.Fatalf("an item's task saw %v rows, want exactly its own one: %v", r["seen"], r)
		}
		got = append(got, fmt.Sprintf("%s=%v", r["id"], toF64(r["doubled"])))
	}
	sort.Strings(got)
	return strings.Join(got, ",")
}

func TestMappedTaskRunsTheBundleOncePerItemLocally(t *testing.T) {
	skipIfNoPython3(t)
	e := newTaskEngine(t)
	digest := e.bundle(t, mappedTaskSource)
	csv := writeCSV(t, t.TempDir(), "items.csv", "id,n\na,1\nb,2\nc,3\n")
	p := mappedTaskPipeline(t, "map-task-local", taskOrg, csv, digest, map[string]any{"over": "items", "key": "id"})
	if ve := ValidatePipeline(p); ve.HasErrors() {
		t.Fatalf("refused: %v", ve.Error())
	}
	if err := e.s.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	run, err := e.eng.RunPipeline(p.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run = %+v, err = %v", run, err)
	}
	ds, err := e.eng.ArtifactStore.ReadArtifact(run.ID, "task", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := doubledByID(t, ds); got != "a=2,b=4,c=6" {
		t.Fatalf("output = %s", got)
	}
	got := instanceStatuses(t, e.s, run.ID)
	if len(got) != 3 || got["key:a"] != models.RunStatusSuccess || got["key:c"] != models.RunStatusSuccess {
		t.Fatalf("instances = %v", got)
	}
}

// A task that runs once per item gives one value or one file for each, and a
// task that takes one used the first and left out the others without a word.
func TestATaskThatTakesOneValueRefusesOneForEachItem(t *testing.T) {
	skipIfNoPython3(t)
	scalar := map[string]any{"kind": "scalar", "type": map[string]any{"kind": "int64"}}
	file := map[string]any{"kind": "artifact"}
	const readsOne = "def run(input):\n    rows = input.to_pylist() if hasattr(input, 'to_pylist') else input\n    return [{'saw': str(list(rows[0].values())[0])}]\n"
	for name, tc := range map[string]struct {
		value  map[string]any // what one item gives, and what the next task takes
		source string
		one    string
	}{
		"a value": {scalar, "def run(input):\n    return int(list(input)[0]['n'])\n", "value"},
		"a file":  {file, "def run(input):\n    return list(input)[0]['n'].encode()\n", "file"},
	} {
		for _, items := range []string{"a,1\n", "a,1\nb,2\n"} {
			for _, where := range []string{"here", "here as a table", "on a worker"} {
				t.Run(fmt.Sprintf("%s/%d/%s", name, strings.Count(items, "\n"), where), func(t *testing.T) {
					switch {
					case where == "here as a table":
						needPyarrow(t)
					case where == "on a worker" && tc.one == "file":
						t.Skip("this worker stores no files")
					}
					e := newTaskEngine(t)
					if where == "on a worker" {
						e.useWorker()
					}
					csv := writeCSV(t, t.TempDir(), "items.csv", "id,n\n"+items)
					p := mappedTaskPipeline(t, "one-from-many", taskOrg, csv, e.bundle(t, tc.source), map[string]any{"over": "items", "key": "id"})
					p.Nodes[1].Interface["outputs"] = map[string]any{"result": map[string]any{"value": tc.value}}
					last := models.Node{ID: "last", Type: models.NodeTypeTask, Name: "Last", Interface: mappedTaskInterface(), Config: map[string]any{
						"task_bundle": map[string]any{"digest": e.bundle(t, readsOne), "format": taskbundlev2.Format},
					}}
					last.Interface["inputs"] = map[string]any{"input": map[string]any{"value": tc.value}}
					if where == "here as a table" {
						last.Config["input_as"] = inputAsTable
					}
					p.Nodes = append(p.Nodes, last)
					p.Edges = append(p.Edges, models.Edge{From: "task", To: "last"})
					if ve := ValidatePipeline(p); ve.HasErrors() {
						t.Fatalf("refused: %v", ve.Error())
					}
					if err := e.s.CreatePipeline(p); err != nil {
						t.Fatal(err)
					}
					run, err := e.eng.RunPipeline(p.ID)
					if items == "a,1\n" {
						if err != nil {
							t.Fatalf("one item: %v", err)
						}
						ds, err := e.eng.ArtifactStore.ReadArtifact(run.ID, "last", "")
						if err != nil {
							t.Fatal(err)
						}
						if saw := ds.Rows[0]["saw"]; tc.one == "value" && saw != "1" {
							t.Errorf("one item: the task saw %v, want 1", saw)
						}
						return
					}
					want := fmt.Sprintf(`input "input" takes one %s and got several`, tc.one)
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Errorf("err = %v, want %s", err, want)
					}
				})
			}
		}
	}
}

// One item's failure is that item's, under the node's policy: skip leaves
// it out of the output and records it failed.
func TestMappedTaskSkipsAFailingItem(t *testing.T) {
	skipIfNoPython3(t)
	e := newTaskEngine(t)
	digest := e.bundle(t, mappedTaskSource)
	csv := writeCSV(t, t.TempDir(), "items.csv", "id,n\na,1\nbad,oops\nc,3\n")
	p := mappedTaskPipeline(t, "map-task-skip", taskOrg, csv, digest, map[string]any{"over": "items", "key": "id", "on_item_failure": "skip"})
	if err := e.s.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	run, err := e.eng.RunPipeline(p.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run = %+v, err = %v", run, err)
	}
	ds, err := e.eng.ArtifactStore.ReadArtifact(run.ID, "task", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := doubledByID(t, ds); got != "a=2,c=6" {
		t.Fatalf("output = %s", got)
	}
	if got := instanceStatuses(t, e.s, run.ID); got["key:bad"] != models.RunStatusFailed {
		t.Fatalf("instances = %v", got)
	}
}

// With remote workers each item is its own job, under its own instance
// key and attempt, run by the real worker-side executor.
func TestMappedTaskDispatchesEachItemRemotely(t *testing.T) {
	skipIfNoPython3(t)
	realStore := newExpansionTestStore(t, "map-task-remote")
	real := realStore.(*store.SQLiteStore)
	digest := seedRemoteTaskBundle(t, real, mappedTaskSource)
	csv := writeCSV(t, t.TempDir(), "items.csv", "id,n\na,1\nb,2\nc,3\n")
	p := mappedTaskPipeline(t, "map-task-remote-pipeline", taskRemoteOrg, csv, digest, map[string]any{"over": "items", "key": "id"})
	if err := real.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	eng := drainEngineOnCleanup(t, NewEngine(real))
	eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(t.TempDir(), "artifacts"))
	var mu sync.Mutex
	var keys []string
	eng.InstanceJobQueue = &fakeInstanceJobQueue{
		attempts: real, artifacts: eng.ArtifactStore, delay: 10 * time.Millisecond,
		respond: func(job extensions.RunJob) ([]string, []common.DataRow, string) {
			mu.Lock()
			keys = append(keys, job.InstanceKey)
			mu.Unlock()
			if _, leaked := job.WorkOrder.Config["map"]; leaked {
				t.Errorf("the item's work order carries the node's map block")
			}
			ds, err := ExecuteTaskWorkOrderContext(context.Background(), real, job.RunID, job.NodeID, job.WorkOrder)
			if err != nil {
				return nil, nil, err.Error()
			}
			return ds.Columns, ds.Rows, ""
		},
	}
	run, err := eng.RunPipeline(p.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run = %+v, err = %v", run, err)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "key:a,key:b,key:c" {
		t.Fatalf("dispatched instance keys = %v, want one job per item", keys)
	}
	for _, k := range keys {
		a, err := real.GetExecutionAttempt(run.ID, "task", k, 0)
		if err != nil || a.Status != models.AttemptStatusCompleted {
			t.Fatalf("attempt for %s = %+v, err = %v", k, a, err)
		}
	}
	ds, err := eng.ArtifactStore.ReadArtifact(run.ID, "task", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := doubledByID(t, ds); got != "a=2,b=4,c=6" {
		t.Fatalf("output = %s", got)
	}
}

func TestMappedTaskValidation(t *testing.T) {
	node := func(iface map[string]any) models.Node {
		return models.Node{ID: "task", Name: "Task", Type: models.NodeTypeTask, Interface: iface, Config: map[string]any{
			"task_bundle": map[string]any{"digest": "sha256:" + strings.Repeat("a", 64), "format": taskbundlev2.Format},
			"map":         map[string]any{"over": "items"},
		}}
	}
	if errs := mappedTaskErrors(node(mappedTaskInterface())); len(errs) != 0 {
		t.Fatalf("a dataset-in, dataset-out task refused: %v", errs)
	}
	noInput := map[string]any{"contract": "brokoli.task-interface/v1", "inputs": map[string]any{},
		"outputs": map[string]any{"result": map[string]any{"value": map[string]any{"kind": "dataset"}}}}
	if errs := strings.Join(mappedTaskErrors(node(noInput)), ""); !strings.Contains(errs, "declares no input port") {
		t.Fatalf("no input: %q", errs)
	}
	for _, value := range []map[string]any{artifactValue, artifactCollectionValue} {
		if errs := mappedTaskErrors(node(mappedTaskInterfaceReturning(value))); len(errs) != 0 {
			t.Errorf("a task returning %v refused: %v", value, errs)
		}
	}
}

var (
	artifactValue           = map[string]any{"kind": "artifact"}
	artifactCollectionValue = map[string]any{"kind": "collection", "items": artifactValue,
		"ordered": true, "item_key": map[string]any{"kind": "string"}}
)

func mappedTaskInterfaceReturning(value map[string]any) map[string]any {
	iface := mappedTaskInterface()
	iface["outputs"] = map[string]any{"result": map[string]any{"value": value}}
	return iface
}

// A mapped task may return files. The node's output has a reference to each,
// and says which item it came from, which the reference itself does not.
func TestMappedTaskStoresTheFilesOfEveryItem(t *testing.T) {
	skipIfNoPython3(t)
	for name, c := range map[string]struct {
		source string
		value  map[string]any
		block  map[string]any
		want   string
	}{
		"one file per item": {
			"def run(input):\n    return ('report ' + list(input)[0]['id']).encode()\n",
			artifactValue, map[string]any{"over": "items", "key": "id"},
			"a: report a|b: report b",
		},
		"no key column": {
			"def run(input):\n    return ('report ' + list(input)[0]['id']).encode()\n",
			artifactValue, map[string]any{"over": "items"},
			"0: report a|1: report b",
		},
		"several files per item": {
			"def run(input):\n    i = list(input)[0]['id']\n    return {'csv': ('csv ' + i).encode(), 'pdf': ('pdf ' + i).encode()}\n",
			artifactCollectionValue, map[string]any{"over": "items", "key": "id"},
			"a/csv: csv a|a/pdf: pdf a|b/csv: csv b|b/pdf: pdf b",
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTaskEngine(t)
			csv := writeCSV(t, t.TempDir(), "items.csv", "id,n\na,1\nb,2\n")
			p := mappedTaskPipeline(t, "map-task-files", taskOrg, csv, e.bundle(t, c.source), c.block)
			p.Nodes[1].Interface = mappedTaskInterfaceReturning(c.value)
			if ve := ValidatePipeline(p); ve.HasErrors() {
				t.Fatalf("refused: %v", ve.Error())
			}
			if err := e.s.CreatePipeline(p); err != nil {
				t.Fatal(err)
			}
			run, err := e.eng.RunPipeline(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			ds, err := e.eng.ArtifactStore.ReadArtifact(run.ID, "task", "")
			if err != nil {
				t.Fatal(err)
			}
			blobs := e.eng.ArtifactStore.(BlobStoreProvider).Blobs()
			var got []string
			for _, row := range ds.Rows {
				label := fmt.Sprint(row[MapKeyColumn])
				if k, ok := row[ItemKeyColumn]; ok {
					label += fmt.Sprintf("/%v", k)
				}
				rc, err := blobs.Open(context.Background(), &artifact.ArtifactRef{URI: row["uri"].(string), Checksum: row["checksum"].(string)})
				if err != nil {
					t.Fatal(err)
				}
				content, err := io.ReadAll(rc)
				if closeErr := rc.Close(); err != nil || closeErr != nil {
					t.Fatal(err, closeErr)
				}
				got = append(got, label+": "+string(content))
			}
			sort.Strings(got)
			if s := strings.Join(got, "|"); s != c.want || ds.Columns[0] != MapKeyColumn {
				t.Fatalf("files = %s (columns %v), want %s", s, ds.Columns, c.want)
			}
		})
	}
}

// Only an input is refused: a task that runs once per item gives several values
// through the same port.
func TestOneValueIsAskedOfAnInputOnly(t *testing.T) {
	one := taskinterface.PortValue{Kind: taskinterface.ValueScalar}
	if newRowContract(one, 2, taskinterface.DirectionInput, "input", ErrTaskInputContractViolation) == nil {
		t.Error("an input for one value is not checked")
	}
	if newRowContract(one, 2, taskinterface.DirectionOutput, "result", ErrTaskInputContractViolation) != nil {
		t.Error("an output for one value refuses one for each item")
	}
}
