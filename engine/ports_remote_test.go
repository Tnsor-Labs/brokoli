package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/store"
)

// The outputs of a task are the same whether it runs on a worker or here.
func TestAWorkerReturnsEachOutputOfATask(t *testing.T) {
	skipIfNoPython3(t)
	outputs := func(t *testing.T, remote bool) string {
		task := portTask("task", nil, []string{"rows", "same.columns", "none", "result", "file"})
		task.Interface["outputs"].(map[string]any)["file"] = map[string]any{"value": map[string]any{"kind": "artifact", "media_types": []any{"text/csv"}}}
		task.Interface["outputs"].(map[string]any)["left out"] = map[string]any{"cardinality": "optional", "value": map[string]any{"kind": "dataset"}}
		r := runnerForOneNode(t, task)
		st := r.store.(*store.SQLiteStore)
		task.Config = map[string]any{"task_bundle": map[string]any{"format": taskbundlev2.Format, "digest": (&taskTestEngine{s: st}).bundle(t, `
def run():
    return {
        "rows": [{"a.b": None, "id": 9007199254740993, "output": "x"}, {"a.b": 1.5, "id": 1, "output": "y"}],
        "same.columns": [{"id": "text"}],
        "none": [],
        "result": [{"id": True}],
        "file": b"a,b",
    }
`)}}
		r.orgID, r.pipe.OrgID, r.pipe.Edges = taskOrg, taskOrg, nil
		r.artifactStore, r.dataCapIssuer = NewLocalDiskArtifactStore(t.TempDir()), testIssuer(t)
		serveBlobs(t, r.artifactStore.(BlobStoreProvider).Blobs())
		var sent extensions.RunJob
		if remote {
			r.instanceJobQueue = &fakeInstanceJobQueue{attempts: st, artifacts: r.artifactStore,
				respond: func(job extensions.RunJob) ([]string, []common.DataRow, string) {
					sent = job
					ds, err := ExecuteTaskWorkOrderContext(context.Background(), st, job.RunID, job.NodeID, job.WorkOrder)
					if err != nil {
						return nil, nil, err.Error()
					}
					return ds.Columns, ds.Rows, ""
				}}
		}
		held := r.newOutputs()
		if _, err := r.executeNode(task, held, nil, time.Now()); err != nil {
			t.Fatal(err)
		}
		if remote && !slices.Contains(sent.RequiredCapabilities, models.FeatureTaskPortsV1) {
			t.Errorf("a worker that knows of one output only could take the job: %v", sent.RequiredCapabilities)
		}
		var all strings.Builder
		for _, port := range outputPortsOf(task) {
			ds, _, err := held.Get(outputKey("task", port))
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&all, "%s %q\n", port, ds.Columns)
			for _, row := range ds.Rows {
				for _, column := range ds.Columns {
					if column != "ref" && column != "uri" { // where a file is
						fmt.Fprintf(&all, "  %s=%v", column, row[column])
					}
				}
				all.WriteString("\n")
			}
		}
		return all.String()
	}
	here, there := outputs(t, false), outputs(t, true)
	if here != there {
		t.Errorf("here it returned\n%s\nand on a worker\n%s", here, there)
	}
	for _, want := range []string{"a.b=<nil>  id=9007199254740993  output=x", "id=text", "id=true", "left out []\n"} {
		if !strings.Contains(there, want) {
			t.Errorf("no %q in\n%s", want, there)
		}
	}
}

func TestOutputsThatAWorkerDidNotPack(t *testing.T) {
	task := portTask("task", nil, []string{"a", "b"})
	for want, ds := range map[string]*common.DataSet{
		`the column "id"`:     {Columns: []string{"id"}, Rows: []common.DataRow{{"id": 1}}},
		`the column "2.id"`:   {Columns: []string{"output", "2.id"}},
		"a row that is of no": {Columns: []string{"output", "0.id"}, Rows: []common.DataRow{{"0.id": 1}}},
	} {
		if _, err := unpackOutputs(task, ds); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v, want %q", ds.Columns, err, want)
		}
	}
	if _, err := packOutputs(task, nodeExecutionResult{ports: map[string]nodeExecutionResult{"a": {}, "b": {}}}); err == nil {
		t.Error("an output without its rows is packed as an empty one")
	}
	one, err := unpackOutputs(portTask("task", nil, []string{"result"}), &common.DataSet{Columns: []string{"output"}})
	if err != nil || one.ports != nil || len(one.output.Columns) != 1 {
		t.Errorf("the only result of a task: %+v, %v", one, err)
	}
}
