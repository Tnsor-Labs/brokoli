package engine

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
	"github.com/Tnsor-Labs/brokoli/store"
)

// Each task turns the bytes it gets around, so what arrives was read as bytes
// in one language, written, and read again in the other.
func TestTasksWorkWithBytes(t *testing.T) {
	skipIfNoPython3(t)
	skipIfNoNode(t)
	const (
		makePy   = "def run():\n    return [{'v': bytes(range(256)), 'n': 1}, {'v': bytearray(b''), 'n': 2}, {'v': None, 'n': 3}]\n"
		makeNode = "export function run() {\n  return [{ v: Buffer.from([...Array(256).keys()]), n: 1 }, { v: new Uint8Array(0), n: 2 }, { v: null, n: 3 }];\n}\n"
		turnPy   = "def run(input):\n    return [{**r, 'v': r['v'] and r['v'][::-1]} for r in input]\n"
		turnNode = "export function run({ input }) {\n  return input.map((r) => ({ ...r, v: r.v && r.v.toReversed() }));\n}\n"
	)
	turned := []byte(everyByte())
	slices.Reverse(turned)
	want := []any{common.Binary(turned), common.Binary(""), nil}

	typed := map[string]any{"value": map[string]any{"kind": "dataset", "row": map[string]any{
		"kind": "record", "additional_fields": true,
		"fields": []any{map[string]any{"name": "v", "required": true, "type": map[string]any{"kind": "bytes", "nullable": true}}},
	}}}
	untyped := map[string]any{"value": map[string]any{"kind": "dataset"}}

	e := newTaskEngine(t)
	for name, digests := range map[string][2]string{
		"python to node": {e.bundle(t, makePy), e.nodeBundle(t, turnNode)},
		"node to python": {e.nodeBundle(t, makeNode), e.bundle(t, turnPy)},
	} {
		for types, port := range map[string]map[string]any{"declared": typed, "undeclared": untyped} {
			t.Run(name+"/"+types, func(t *testing.T) {
				node := func(id, digest string, inputs map[string]any) models.Node {
					return models.Node{ID: id, Type: models.NodeTypeTask, Name: id, Config: map[string]any{
						"task_bundle": map[string]any{"digest": digest, "format": taskbundlev2.Format},
					}, Interface: map[string]any{
						"contract": "brokoli.task-interface/v1", "inputs": inputs, "outputs": map[string]any{"result": port},
					}}
				}
				p := &models.Pipeline{
					ID: strings.NewReplacer(" ", "-", "/", "-").Replace(name + "-" + types), Name: "bytes", Enabled: true, OrgID: taskOrg,
					Nodes: []models.Node{node("make", digests[0], map[string]any{}), node("turn", digests[1], map[string]any{"input": port})},
					Edges: []models.Edge{{From: "make", To: "turn"}},
				}
				if err := e.s.CreatePipeline(p); err != nil {
					t.Fatal(err)
				}
				run, err := e.eng.RunPipeline(p.ID)
				if err != nil {
					t.Fatal(err)
				}
				ds, err := e.eng.ArtifactStore.ReadArtifact(run.ID, "turn", "")
				if err != nil {
					t.Fatal(err)
				}
				var got []any
				for _, row := range ds.Rows {
					got = append(got, row["v"])
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("got %#v", got)
				}
			})
		}
	}

	for name, digest := range map[string]string{
		"python": e.bundle(t, "def run():\n    return b'\\x00\\xff'\n"),
		"node":   e.nodeBundle(t, "export function run() {\n  return Buffer.from([0, 255]);\n}\n"),
	} {
		run, err := e.runPipelineWithOutputInterface(t, "one-"+name, digest, map[string]any{"kind": "bytes"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := e.firstTaskRow(t, run)["result"]; got != common.Binary("\x00\xff") {
			t.Errorf("%s: one value: %#v", name, got)
		}
	}
}

func TestATaskDeclaresBytesAsBytes(t *testing.T) {
	ds := &common.DataSet{Columns: []string{"v"}, Rows: []common.DataRow{{"v": common.Binary("abc")}}}
	port := func(kind string) taskinterface.PortValue {
		return datasetPortWithRow(t, `{"kind":"record","fields":[{"name":"v","required":true,"type":{"kind":"`+kind+`"}}]}`)
	}
	if err := stageTaskRows(t, port("bytes"), ds); err != nil {
		t.Errorf("bytes: %v", err)
	}
	if err := stageTaskRows(t, port("string"), ds); err == nil || !strings.Contains(err.Error(), "expected string, got bytes") {
		t.Errorf("string: %v", err)
	}
}

func TestTaskRowsKeepObjectsThatAreNoBytes(t *testing.T) {
	rows, err := decodeNDJSONRows(strings.NewReader(`{"v":{"$bptd":"bytes","value":"/w==","more":1},"w":{"$bptd":"decimal","value":"1"},"x":{"$brokoli:bytes":"/w=="}}`))
	if err != nil {
		t.Fatal(err)
	}
	for col, v := range rows[0] {
		if _, ok := v.(map[string]any); !ok {
			t.Errorf("%s is %#v", col, v)
		}
	}
	if _, err := decodeNDJSONRows(strings.NewReader(`{"v":{"$bptd":"bytes","value":"no base64"}}`)); err == nil || !strings.Contains(err.Error(), `line 1: column "v": illegal base64`) {
		t.Errorf("wrong base64: %v", err)
	}
}

// A task on another worker gets the same bytes, whether its rows are in the job
// or in the blob store.
func TestARemoteTaskGetsBytes(t *testing.T) {
	skipIfNoPython3(t)
	input := &common.DataSet{Columns: []string{"id", "v"}, Rows: []common.DataRow{
		{"id": int64(9007199254740993), "v": common.Binary(everyByte())}, {"id": int64(2), "v": nil},
	}}
	t.Run("in the job", func(t *testing.T) {
		s := newExpansionTestStore(t, "task-remote-bytes").(*store.SQLiteStore)
		digest := seedRemoteTaskBundle(t, s, "def run(input):\n    return [{**r, 'v': r['v'] and r['v'][::-1]} for r in input]\n")
		port := map[string]any{"value": map[string]any{"kind": "dataset"}}
		node := models.Node{ID: "task", Type: models.NodeTypeTask, Interface: map[string]any{
			"contract": "brokoli.task-interface/v1", "inputs": map[string]any{"input": port}, "outputs": map[string]any{"result": port},
		}}
		columns, rows, err := taskWorkOrderInput(t.Context(), node, inputInMemory(input))
		if err != nil {
			t.Fatal(err)
		}
		job, err := throughJSON(extensions.RunJob{WorkOrder: &extensions.InstanceWorkOrder{
			NodeType: string(node.Type), OrgID: taskRemoteOrg, NodeInterface: node.Interface, TimeoutSeconds: 30,
			Config:       map[string]any{"task_bundle": map[string]any{"digest": digest, "format": taskbundlev2.Format}},
			InputColumns: columns, InputRows: rows,
		}})
		if err != nil {
			t.Fatal(err)
		}
		ds, err := ExecuteTaskWorkOrderContext(t.Context(), s, "run", node.ID, job.WorkOrder)
		if err != nil {
			t.Fatal(err)
		}
		turned := []byte(everyByte())
		slices.Reverse(turned)
		want := []common.DataRow{{"id": int64(9007199254740993), "v": common.Binary(turned)}, {"id": int64(2), "v": nil}}
		if !reflect.DeepEqual(ds.Rows, want) {
			t.Errorf("got %#v", ds.Rows)
		}
	})
	t.Run("in the blob store", func(t *testing.T) {
		blobs := artifact.NewLocalDiskStore(t.TempDir())
		digest, _, err := spillTaskInput(t.Context(), blobs, "run", inputInMemory(input), inputAsRows)
		if err != nil {
			t.Fatal(err)
		}
		rc, err := blobs.Open(t.Context(), mustResolve(t, blobs, "run", digest))
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		rows, err := decodeNDJSONRows(rc)
		if err != nil || !reflect.DeepEqual(rows, input.Rows) {
			t.Errorf("got %#v, %v", rows, err)
		}
	})
}
