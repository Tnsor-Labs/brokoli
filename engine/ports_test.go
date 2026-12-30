package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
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

// portTask is a task with these ports, written "name" or "name:cardinality".
func portTask(id string, inputs, outputs []string) models.Node {
	ports := func(names []string) map[string]any {
		out := map[string]any{}
		for _, name := range names {
			name, cardinality, found := strings.Cut(name, ":")
			port := map[string]any{"value": map[string]any{"kind": "dataset"}}
			if found {
				port["cardinality"] = cardinality
			}
			out[name] = port
		}
		return out
	}
	return models.Node{ID: id, Name: id, Type: models.NodeTypeTask, Interface: map[string]any{
		"contract": "brokoli.task-interface/v1", "inputs": ports(inputs), "outputs": ports(outputs),
	}}
}

func TestPortProblems(t *testing.T) {
	split := portTask("split", nil, []string{"orders", "refunds"})
	report := portTask("report", []string{"orders", "refunds"}, []string{"result"})
	mapped := portTask("mapped", []string{"input"}, []string{"result"})
	mapped.Config = map[string]any{"map": map[string]any{}}
	file := models.Node{ID: "file", Name: "file", Type: models.NodeTypeSourceFile}
	sink := models.Node{ID: "sink", Name: "sink", Type: models.NodeTypeSinkFile}
	join := models.Node{ID: "join", Name: "join", Type: models.NodeTypeJoin}
	cond := models.Node{ID: "cond", Name: "cond", Type: models.NodeTypeCondition}
	edge := func(from, fromPort, to, toPort string) models.Edge {
		return models.Edge{From: from, FromPort: fromPort, To: to, ToPort: toPort}
	}

	for _, tc := range []struct {
		name  string
		nodes []models.Node
		edges []models.Edge
		want  []string // a part of each problem, in order
	}{
		{"every port has its edge", []models.Node{split, report},
			[]models.Edge{edge("split", "orders", "report", "orders"), edge("split", "refunds", "report", "refunds")}, nil},
		{"one output feeds two ports", []models.Node{split, report},
			[]models.Edge{edge("split", "orders", "report", "orders"), edge("split", "orders", "report", "refunds")}, nil},
		{"a step without ports has the default ones", []models.Node{file, portTask("t", []string{"orders"}, nil), split, sink},
			[]models.Edge{edge("file", "", "t", "orders"), edge("file", "result", "sink", "input"), edge("split", "refunds", "sink", "")}, nil},
		{"two outputs into a join", []models.Node{split, join},
			[]models.Edge{edge("split", "orders", "join", ""), edge("split", "refunds", "join", "")}, nil},
		{"a pipeline without ports", []models.Node{file, portTask("t", []string{"input"}, []string{"result"}), sink, cond},
			[]models.Edge{edge("file", "", "t", ""), edge("t", "", "cond", ""), edge("cond", "", "sink", "")}, nil},
		{"two edges without ports into a task, as before", []models.Node{file, portTask("t", []string{"input"}, nil)},
			[]models.Edge{edge("file", "", "t", ""), edge("file", "", "t", "")}, nil},
		{"two edges into a task, one with a port", []models.Node{file, portTask("t", []string{"input"}, nil)},
			[]models.Edge{edge("file", "", "t", ""), edge("file", "", "t", "input")}, []string{`"input" takes one edge, and 2 lead to it`}},
		{"unknown output", []models.Node{split, sink},
			[]models.Edge{edge("split", "metrics", "sink", "")}, []string{`"split" has no output port "metrics" (it has orders, refunds)`}},
		{"output not named", []models.Node{split, portTask("t", []string{"orders"}, nil)},
			[]models.Edge{edge("split", "", "t", "orders")}, []string{`no output port "result"`}},
		{"unknown input", []models.Node{file, portTask("t", []string{"orders:optional"}, nil)},
			[]models.Edge{edge("file", "", "t", "order")}, []string{`"t" has no input port "order" (it has orders)`}},
		{"unknown input of a step without ports", []models.Node{split, sink},
			[]models.Edge{edge("split", "orders", "sink", "rows")}, []string{`"sink" has no input port "rows" (it has input)`}},
		{"input not named", []models.Node{file, portTask("t", []string{"orders"}, nil)},
			[]models.Edge{edge("file", "", "t", "")}, []string{`no input port "input" (it has orders)`}},
		{"a required port without an edge", []models.Node{file, report},
			[]models.Edge{edge("file", "", "report", "orders")}, []string{`no edge leads to input port "refunds"`}},
		{"an optional port without an edge", []models.Node{file, portTask("t", []string{"orders", "refunds:optional", "more:many"}, nil)},
			[]models.Edge{edge("file", "", "t", "orders")}, nil},
		{"two edges into one port", []models.Node{file, portTask("t", []string{"orders"}, nil)},
			[]models.Edge{edge("file", "", "t", "orders"), edge("file", "", "t", "orders")}, []string{`"orders" takes one edge, and 2 lead to it`}},
		{"two edges into an optional port", []models.Node{file, portTask("t", []string{"orders:optional"}, nil)},
			[]models.Edge{edge("file", "", "t", "orders"), edge("file", "", "t", "orders")}, []string{`takes one edge`}},
		{"two edges into a port for many", []models.Node{file, portTask("t", []string{"orders:many"}, nil)},
			[]models.Edge{edge("file", "", "t", "orders"), edge("file", "", "t", "orders")}, []string{`2 lead to it. A union step before it makes one of them`}},
		{"mapped", []models.Node{file, mapped}, []models.Edge{edge("file", "result", "mapped", "input")}, []string{`"mapped" is mapped`}},
		{"from a condition", []models.Node{cond, sink}, []models.Edge{edge("cond", "result", "sink", "")}, []string{`"cond" is a condition`}},
		{"unknown step", []models.Node{file}, []models.Edge{edge("file", "a", "gone", "b")}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := portProblems(tc.nodes, tc.edges)
			if len(got) != len(tc.want) {
				t.Fatalf("problems %q, want %d", got, len(tc.want))
			}
			for i, want := range tc.want {
				if !strings.Contains(got[i], want) {
					t.Errorf("problem %q does not say %q", got[i], want)
				}
			}
		})
	}
}

// The types that an edge compares are those of the ports it names.
func TestEdgeAssignability_ComparesTheNamedPorts(t *testing.T) {
	typed := func(kind string) map[string]any {
		return map[string]any{"value": map[string]any{"kind": "scalar", "type": map[string]any{"kind": kind}}}
	}
	from := models.Node{ID: "a", Type: models.NodeTypeTask, Interface: map[string]any{"outputs": map[string]any{"count": typed("int64"), "label": typed("string")}}}
	to := models.Node{ID: "b", Type: models.NodeTypeTask, Interface: map[string]any{"inputs": map[string]any{"n": typed("int64")}}}
	for port, wantError := range map[string]bool{"count": false, "label": true} {
		ve := &ValidationError{}
		validateEdgeAssignability(models.Edge{From: "a", FromPort: port, To: "b", ToPort: "n"}, from, to, ve)
		if ve.HasErrors() != wantError {
			t.Errorf("%s into n: error %v, want one: %v", port, ve.Errors, wantError)
		}
	}
}

// The inner edges of a group had their port names ignored, and the default
// ports took their place.
func TestMappedGroupRefusesPorts(t *testing.T) {
	group := models.Node{ID: "g", Name: "g", Type: models.NodeTypeGroup, Collect: models.CollectUnion,
		Config: map[string]any{"map": map[string]any{"over": "items"}},
		Nodes: []models.Node{
			{ID: "a", Name: "a", Type: models.NodeTypeCode, Config: map[string]any{"script": "x = 1"}},
			{ID: "b", Name: "b", Type: models.NodeTypeCode, Config: map[string]any{"script": "x = 1"}},
		},
		Edges: []models.Edge{{From: "a", To: "b"}},
	}
	if errs := mappedGroupErrors(group); len(errs) != 0 {
		t.Fatalf("a group without ports: %v", errs)
	}
	for _, e := range []models.Edge{{From: "a", To: "b", FromPort: "metrics"}, {From: "a", To: "b", ToPort: "orders"}} {
		group.Edges = []models.Edge{e}
		if errs := mappedGroupErrors(group); len(errs) != 1 || !strings.Contains(errs[0], "names ports") {
			t.Errorf("%+v: %v", e, errs)
		}
	}
}

// Of a pipeline whose ports are right, the server says only that it cannot
// route them yet.
func TestValidate_SoundPortsHaveOneProblem(t *testing.T) {
	orders := portTask("orders", []string{"rows"}, []string{"result"})
	orders.Config = map[string]any{"task_bundle": map[string]any{}}
	p := &models.Pipeline{
		Name: "ports", IRVersion: models.CurrentIRVersion,
		Nodes: []models.Node{{ID: "src", Type: models.NodeTypeSourceFile, Name: "Source", Config: map[string]any{"path": "x.csv"}}, orders},
	}
	problems := func(toPort string) (about []string) {
		p.Edges = []models.Edge{{From: "src", To: "orders", ToPort: toPort}}
		for _, msg := range ValidatePipeline(p).Errors {
			if strings.Contains(msg, "src -> orders") || strings.Contains(msg, "incoming") {
				about = append(about, msg)
			}
		}
		return about
	}
	if got := problems("rows"); len(got) != 1 || !strings.Contains(got[0], models.FeatureTaskPortsV1) {
		t.Errorf("sound ports: %q", got)
	}
	if got := problems("row"); len(got) != 2 {
		t.Errorf("an unknown port: %q, want it and the missing feature", got)
	}
}

// Each input port of a task is an argument of its name, in every language.
func TestATaskGetsEachInputUnderItsPort(t *testing.T) {
	bundles := map[string]func(t *testing.T, e *taskTestEngine) string{
		"python": func(t *testing.T, e *taskTestEngine) string {
			skipIfNoPython3(t)
			return e.bundle(t, `def run(orders, refunds, more="none", **others):
    return [{"orders": len(orders), "refunds": refunds[0]["id"], "more": more, "others": len(others)}]
`)
		},
		"node": func(t *testing.T, e *taskTestEngine) string {
			skipIfNoNode(t)
			return e.nodeBundle(t, `export function run({ orders, refunds, more = "none", ...others }) {
  return [{ orders: orders.length, refunds: refunds[0].id, more, others: Object.keys(others).length }];
}
`)
		},
		"java": func(t *testing.T, e *taskTestEngine) string {
			return e.jvmBundle(t, "FixtureTask", `import java.util.List;
import java.util.Map;
public final class FixtureTask {
    public static Object run(Map<String, Object> args) {
        List<?> orders = (List<?>) args.get("orders");
        Object refund = ((Map<?, ?>) ((List<?>) args.get("refunds")).get(0)).get("id");
        return List.of(Map.of("orders", orders.size(), "refunds", refund,
            "more", args.getOrDefault("more", "none"), "others", args.size() - 2));
    }
}
`)
		},
	}
	rows := func(ids ...string) *taskInput {
		ds := &common.DataSet{Columns: []string{"id"}}
		for _, id := range ids {
			ds.Rows = append(ds.Rows, common.DataRow{"id": id})
		}
		return inputInMemory(ds)
	}
	step := func(t *testing.T, e *taskTestEngine, digest string, inputs map[string]*taskInput) (nodeExecutionResult, error) {
		task := portTask("task", []string{"orders", "refunds", "more:optional"}, []string{"result"})
		task.Interface["inputs"].(map[string]any)["refunds"] = map[string]any{"value": map[string]any{"kind": "dataset", "row": map[string]any{
			"kind": "record", "fields": []any{map[string]any{"name": "id", "type": map[string]any{"kind": "string"}, "required": true}},
		}}}
		return (&taskStep{db: e.s, orgID: taskOrg, runID: "run", nodeID: task.ID, digest: digest,
			nodeInterface: task.Interface, inputs: inputs}).execute(t.Context())
	}
	for runtime, bundle := range bundles {
		t.Run(runtime, func(t *testing.T) {
			e := newTaskEngine(t)
			digest := bundle(t, e)
			out, err := step(t, e, digest, map[string]*taskInput{
				"orders": rows("a", "b"), "refunds": rows("c"), "more": nil, "undeclared": rows("d"),
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprint(out.output.Rows); got != "[map[more:none orders:2 others:0 refunds:c]]" {
				t.Errorf("the task saw %s", got)
			}
			_, err = step(t, e, digest, map[string]*taskInput{"orders": rows("a"), "refunds": inputInMemory(&common.DataSet{
				Columns: []string{"id"}, Rows: []common.DataRow{{"id": int64(1)}},
			})})
			if !errors.Is(err, ErrTaskInputContractViolation) || !strings.Contains(err.Error(), `"refunds"`) {
				t.Errorf("a row that the contract of a port refuses: %v", err)
			}
		})
	}
}

// The rows of each edge reach the port that it names, wherever they are.
func TestEachEdgeBringsItsRowsToItsPort(t *testing.T) {
	skipIfNoPython3(t)
	file := filepath.Join(t.TempDir(), "in.db")
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec("CREATE TABLE t AS SELECT 'left in the database' AS id"); err != nil {
		t.Fatal(err)
	}
	const (
		on  = edgeActive
		off = edgeInactive
	)
	for _, tc := range []struct {
		name   string
		states []edgeResolution // of the edges to: left, stored, orders, again
		ports  []string
		want   string
	}{
		{"every edge", []edgeResolution{on, on, on, on}, nil, "again=in memory left=left in the database orders=in memory stored=stored"},
		{"the step before an optional port was skipped", []edgeResolution{on, on, on, off}, []string{"again:optional"}, "again=nothing left=left in the database orders=in memory stored=stored"},
		{"the step before a required port was skipped", []edgeResolution{on, off, on, on}, nil, `requires its input "stored"`},
	} {
		for _, threshold := range []int64{0, -1} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, threshold), func(t *testing.T) {
				ports := []string{"left", "stored", "orders", "again"}
				if tc.ports != nil {
					ports = append(ports[:3:3], tc.ports...)
				}
				task := portTask("task", ports, []string{"result"})
				r := runnerForOneNode(t, task, "a file")
				r.orgID, r.streamThreshold = taskOrg, threshold
				r.artifactStore = NewLocalDiskArtifactStore(t.TempDir())
				r.pipe.Edges = []models.Edge{{From: "model", To: "task", ToPort: "left"}, {From: "stored", To: "task", ToPort: "stored"},
					{From: "a file", To: "task", ToPort: "orders"}, {From: "a file", To: "task", ToPort: "again"}}
				task.Config = map[string]any{"task_bundle": map[string]any{"format": taskbundlev2.Format, "digest": (&taskTestEngine{s: r.store.(*store.SQLiteStore)}).bundle(t, `
def run(again=[{"id": "nothing"}], **ports):
    ports["again"] = again
    return [{"saw": " ".join(name + "=" + rows[0]["id"] for name, rows in sorted(ports.items()))}]
`)}}
				outputs := r.newOutputs()
				outputs.PutTable("model", &TableRef{ConnURI: "sqlite://" + file, Query: "SELECT id FROM t", Columns: []string{"id"}, Dialect: "sqlite", Absorbed: []string{"model"}})
				ref, err := outputs.PutStream(func(emit func(*common.DataSet) error) error {
					return emit(&common.DataSet{Columns: []string{"id"}, Rows: []common.DataRow{{"id": "stored"}}})
				}, func() []string { return []string{"id"} })
				if err != nil {
					t.Fatal(err)
				}
				outputs.PutRef("stored", ref)
				outputs.putInline("a file", &common.DataSet{Columns: []string{"id"}, Rows: []common.DataRow{{"id": "in memory"}}})

				if in, err := r.resolveInputs(task, outputs, tc.states); err == nil && in.streamed != (threshold == 0) {
					t.Errorf("the rows go a batch at a time: %v", in.streamed)
				}
				_, err = r.executeNode(task, outputs, tc.states, time.Now())
				got := fmt.Sprint(err)
				if err == nil {
					ds, _, err := outputs.Get("task")
					if err != nil {
						t.Fatal(err)
					}
					got = fmt.Sprint(ds.Rows[0]["saw"])
				}
				if !strings.Contains(got, tc.want) {
					t.Errorf("got %s, want %s", got, tc.want)
				}
			})
		}
	}
}

// A worker gets the input of each port too: the rows with the job as long as
// all of them fit, and a reference for the rest.
func TestAWorkerGetsEachInputOfATask(t *testing.T) {
	skipIfNoPython3(t)
	for name, tc := range map[string]struct {
		rows  map[string]int // by port
		refs  []string       // the ports whose rows are too many
		want  string
		named bool
	}{
		"several":                               {map[string]int{"a": 6000, "b": 6000, "c": 3}, []string{"b"}, "a=6000 b=6000 c=3", true},
		"only one of them has a step before it": {map[string]int{"b": 2}, nil, "b=2", true},
		"one that the task does not declare":    {map[string]int{"b": 2, "undeclared": 2}, nil, "b=2", true},
		"the one that every worker knows":       {map[string]int{"input": 2}, nil, "input=2", false},
	} {
		t.Run(name, func(t *testing.T) {
			var ports []string
			var edges []models.Edge
			for _, port := range slices.Sorted(maps.Keys(tc.rows)) {
				if port != "undeclared" {
					ports = append(ports, port)
				}
				edges = append(edges, models.Edge{From: "from " + port, To: "task", ToPort: port})
			}
			task := portTask("task", append(ports, "unfed:optional"), []string{"result"})
			r := runnerForOneNode(t, task)
			st := r.store.(*store.SQLiteStore)
			task.Config = map[string]any{"task_bundle": map[string]any{"format": taskbundlev2.Format, "digest": (&taskTestEngine{s: st}).bundle(t, `
def run(**ports):
    return [{"saw": " ".join(name + "=" + str(len(rows)) for name, rows in sorted(ports.items()))}]
`)}}
			r.orgID, r.pipe.OrgID, r.pipe.Edges = taskOrg, taskOrg, edges
			r.artifactStore, r.dataCapIssuer = NewLocalDiskArtifactStore(t.TempDir()), testIssuer(t)
			serveBlobs(t, r.artifactStore.(BlobStoreProvider).Blobs())
			var sent extensions.RunJob
			r.instanceJobQueue = &fakeInstanceJobQueue{attempts: st, artifacts: r.artifactStore,
				respond: func(job extensions.RunJob) ([]string, []common.DataRow, string) {
					sent = job
					ds, err := ExecuteTaskWorkOrderContext(context.Background(), st, job.RunID, job.NodeID, job.WorkOrder)
					if err != nil {
						return nil, nil, err.Error()
					}
					return ds.Columns, ds.Rows, ""
				}}
			outputs := r.newOutputs()
			for port, n := range tc.rows {
				outputs.putInline("from "+port, bigInput(n))
			}
			if _, err := r.executeNode(task, outputs, slices.Repeat([]edgeResolution{edgeActive}, len(edges)), time.Now()); err != nil {
				t.Fatal(err)
			}
			ds, _, err := outputs.Get("task")
			if err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprint(ds.Rows[0]["saw"]); got != tc.want {
				t.Errorf("the task saw %s, want %s", got, tc.want)
			}
			if got := slices.Contains(sent.RequiredCapabilities, models.FeatureTaskPortsV1); got != tc.named {
				t.Errorf("the job needs %q", sent.RequiredCapabilities)
			}
			if order := sent.WorkOrder; (order.InputPorts != nil) != tc.named || order.HasInput == tc.named {
				t.Errorf("the order has the ports %v, and an input: %v", slices.Collect(maps.Keys(order.InputPorts)), order.HasInput)
			}
			if _, there := sent.WorkOrder.InputPorts["undeclared"]; there {
				t.Error("the order has an input that the task does not declare")
			}
			var refs []string
			for port, in := range sent.WorkOrder.InputPorts {
				if in.Ref != "" {
					refs = append(refs, port)
				}
			}
			if !slices.Equal(refs, tc.refs) {
				t.Errorf("the rows of %q are stored for the worker, want those of %q", refs, tc.refs)
			}
		})
	}
}

// A step that names its outputs has no output of another name, and is refused
// where there is only room for one result.
func TestATaskThatNamesItsOutputs(t *testing.T) {
	split := portTask("split", nil, []string{"orders", "refunds"})
	sink := models.Node{ID: "sink", Name: "sink", Type: models.NodeTypeSinkFile}
	if got := portProblems([]models.Node{split, sink}, []models.Edge{{From: "split", To: "sink"}}); len(got) != 1 || !strings.Contains(got[0], `no output port "result" (it has orders, refunds)`) {
		t.Errorf("an edge that names no output: %q", got)
	}
	mapped := split
	mapped.Config = map[string]any{"map": map[string]any{}}
	if got := portProblems([]models.Node{mapped}, nil); len(got) != 1 || !strings.Contains(got[0], "is mapped, and a mapped step has one result") {
		t.Errorf("mapped: %q", got)
	}
	for _, tc := range []struct {
		outputs []string
		want    bool
	}{{[]string{"orders"}, true}, {[]string{"result", "orders"}, true}, {[]string{"result"}, false}, {nil, false}} {
		p := &models.Pipeline{Name: "p", IRVersion: models.CurrentIRVersion, Nodes: []models.Node{portTask("t", nil, tc.outputs)}}
		if got := strings.Contains(strings.Join(ValidatePipeline(p).Errors, "\n"), "names its outputs"); got != tc.want {
			t.Errorf("the outputs %q are refused: %v, want %v", tc.outputs, got, tc.want)
		}
	}
	res := nodeExecutionResult{ports: map[string]nodeExecutionResult{"b": {}, "a": {}}}
	if _, err := res.onlyOutput(); err == nil || !strings.Contains(err.Error(), "outputs a, b") {
		t.Errorf("several outputs as one: %v", err)
	}
}
