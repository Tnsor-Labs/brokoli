package engine

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
	"github.com/Tnsor-Labs/brokoli/store"
)

// outputTask is a task with an output of every kind.
func outputTask() models.Node {
	task := portTask("split", nil, []string{"orders", "refunds"})
	outputs := task.Interface["outputs"].(map[string]any)
	outputs["orders"] = map[string]any{"value": map[string]any{"kind": "dataset", "row": map[string]any{
		"kind": "record", "fields": []any{map[string]any{"name": "id", "type": map[string]any{"kind": "int64"}, "required": true}},
	}}}
	outputs["count"] = map[string]any{"value": map[string]any{"kind": "scalar", "type": map[string]any{"kind": "int64"}}}
	outputs["report"] = map[string]any{"cardinality": "optional", "value": map[string]any{"kind": "artifact", "media_types": []any{"text/csv"}}}
	outputs["parts"] = map[string]any{"cardinality": "optional", "value": map[string]any{"kind": "collection", "items": map[string]any{"kind": "artifact"}}}
	return task
}

// A task that names its outputs returns a value for each, in every language.
// The parameter "how" says what it returns.
func TestATaskReturnsAValueForEachOutput(t *testing.T) {
	bundles := map[string]func(t *testing.T, e *taskTestEngine) string{
		"python": func(t *testing.T, e *taskTestEngine) string {
			skipIfNoPython3(t)
			return e.bundle(t, `def run(how):
    out = {"orders": [{"id": 1}, {"id": 2}], "refunds": [{"id": "r"}], "count": 3}
    if how == "all":
        out.update(report=b"a,b", parts={"x": b"first", "y": b"second"})
    elif how == "too few":
        del out["count"]
    elif how == "too many":
        out["other"] = 1
    elif how == "no dict":
        return [1]
    elif how == "no rows":
        out["refunds"] = 5
    elif how == "wrong rows":
        out["orders"] = [{"id": "one"}]
    return out
`)
		},
		"node": func(t *testing.T, e *taskTestEngine) string {
			skipIfNoNode(t)
			return e.nodeBundle(t, `export function run({ how }) {
  const out = { orders: [{ id: 1 }, { id: 2 }], refunds: [{ id: "r" }], count: 3, report: undefined };
  switch (how) {
    case "all": return { ...out, report: Buffer.from("a,b"), parts: { x: Buffer.from("first"), y: Buffer.from("second") } };
    case "too few": delete out.count; return out;
    case "too many": return { ...out, other: 1 };
    case "no dict": return [1];
    case "no rows": return { ...out, refunds: 5 };
    case "wrong rows": return { ...out, orders: [{ id: "one" }] };
  }
  return out;
}
`)
		},
		"java": func(t *testing.T, e *taskTestEngine) string {
			return e.jvmBundle(t, "FixtureTask", `import java.util.HashMap;
import java.util.List;
import java.util.Map;
public final class FixtureTask {
    public static Object run(Map<String, Object> args) {
        Map<String, Object> out = new HashMap<>(Map.of("orders", List.of(Map.of("id", 1), Map.of("id", 2)),
            "refunds", List.of(Map.of("id", "r")), "count", 3));
        switch (String.valueOf(args.get("how"))) {
            case "all":
                out.put("report", "a,b".getBytes());
                out.put("parts", new java.util.TreeMap<>(Map.of("x", "first".getBytes(), "y", "second".getBytes())));
                break;
            case "too few": out.remove("count"); break;
            case "too many": out.put("other", 1); break;
            case "no dict": return List.of(1);
            case "no rows": out.put("refunds", 5); break;
            case "wrong rows": out.put("orders", List.of(Map.of("id", "one"))); break;
        }
        return out;
    }
}
`)
		},
	}
	for runtime, bundle := range bundles {
		t.Run(runtime, func(t *testing.T) {
			e := newTaskEngine(t)
			digest := bundle(t, e)
			blobs := NewLocalDiskArtifactStore(t.TempDir()).Blobs()
			step := func(how string) (nodeExecutionResult, error) {
				return (&taskStep{db: e.s, orgID: taskOrg, runID: "run", nodeID: "split", digest: digest, blobs: blobs,
					nodeInterface: outputTask().Interface, runParams: map[string]string{"how": how}}).execute(t.Context())
			}
			out, err := step("all")
			if err != nil {
				t.Fatal(err)
			}
			for port, want := range map[string]string{
				"orders": "[map[id:1] map[id:2]]", "refunds": "[map[id:r]]", "count": "[map[count:3]]",
			} {
				if got := out.ports[port].output; got == nil || fmt.Sprint(got.Rows) != want {
					t.Errorf("output %s is %v, want %s", port, got, want)
				}
			}
			if out.output != nil || len(out.ports) != 5 {
				t.Errorf("the task has the outputs %q, and one result: %v", slices.Sorted(maps.Keys(out.ports)), out.output)
			}
			if report := out.ports["report"].output; len(report.Rows) != 1 || report.Rows[0]["media_type"] != "text/csv" || fmt.Sprint(report.Rows[0]["size_bytes"]) != "3" {
				t.Errorf("the file is %v", report.Rows)
			}
			if parts := out.ports["parts"].output; len(parts.Rows) != 2 || parts.Rows[0]["checksum"] == parts.Rows[1]["checksum"] || parts.Rows[0][ItemKeyColumn] != "x" {
				t.Errorf("the parts are %v", parts.Rows)
			}

			out, err = step("only what it must")
			if err != nil {
				t.Fatal(err)
			}
			if report := out.ports["report"].output; report == nil || len(report.Rows) != 0 {
				t.Errorf("an output that the task left out is %v, want no rows", report)
			}

			for how, want := range map[string]string{
				"too few":    `no value for its output .count.`,
				"too many":   `returned other, which is not an output that it declares .count, orders, parts, refunds, report.`,
				"no dict":    `declares the outputs count, orders, parts, refunds, report and returned .+; expected`,
				"no rows":    `output .refunds.: task declares a dataset output but returned`,
				"wrong rows": `output "orders": task output violates its declared contract`,
			} {
				if _, err := step(how); err == nil || !regexp.MustCompile(want).MatchString(err.Error()) {
					t.Errorf("%s: %v, want %s", how, err, want)
				}
			}
			if _, err := step("wrong rows"); !errors.Is(err, ErrTaskOutputContractViolation) {
				t.Errorf("a row that the contract refuses is no contract violation: %v", err)
			}
		})
	}
}

// The next steps get the output that their edge names, in the run itself and
// in one that resumes it.
func TestEachEdgeTakesTheOutputItNames(t *testing.T) {
	skipIfNoPython3(t)
	for name, threshold := range map[string]int64{"in memory": -1, "stored": 1} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			task := portTask("split", nil, []string{"orders", "refunds", "unused"})
			code := func(id string) models.Node {
				return models.Node{ID: id, Name: id, Type: models.NodeTypeCode, Config: map[string]any{
					"script": "output_data = {'columns': ['saw'], 'rows': [{'saw': ','.join(r['id'] for r in rows)}]}"}}
			}
			both := models.Node{ID: "both", Name: "both", Type: models.NodeTypeUnion, Config: map[string]any{}}
			join := models.Node{ID: "join", Name: "join", Type: models.NodeTypeJoin, Config: map[string]any{"left_key": "id", "right_key": "of", "join_type": "inner"}}
			// The second of two outputs into a step that reads one.
			alone := code("alone")
			sink := models.Node{ID: "sink", Name: "sink", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": filepath.Join(dir, "out.csv"), "format": "csv"}}
			edges := []models.Edge{
				{From: "split", FromPort: "orders", To: "first"}, {From: "split", FromPort: "refunds", To: "second"},
				{From: "split", FromPort: "refunds", To: "both"}, {From: "split", FromPort: "orders", To: "both"},
				{From: "split", FromPort: "orders", To: "join"}, {From: "split", FromPort: "refunds", To: "join"},
				{From: "split", FromPort: "refunds", To: "sink"},
				{From: "split", FromPort: "orders", To: "alone"}, {From: "split", FromPort: "refunds", To: "alone"},
			}
			r := runnerForOneNode(t, task, "first", "second", "both", "join", "sink", "alone")
			st := r.store.(*store.SQLiteStore)
			task.Config = map[string]any{"task_bundle": map[string]any{"format": taskbundlev2.Format, "digest": (&taskTestEngine{s: st}).bundle(t, `
def run():
    return {"orders": [{"id": "o1"}, {"id": "o2"}], "refunds": [{"id": "r1", "of": "o2"}], "unused": []}
`)}}
			artifacts := NewLocalDiskArtifactStore(filepath.Join(dir, "artifacts"))
			check := func(t *testing.T, r *Runner) {
				r.orgID, r.pipe.OrgID, r.pipe.Edges, r.artifactStore = taskOrg, taskOrg, edges, artifacts
				r.spillThreshold, r.streamThreshold, r.profileWG = threshold, threshold, &sync.WaitGroup{}
				outputs := r.newOutputs()
				for _, node := range []models.Node{task, code("first"), code("second"), both, join, sink, alone} {
					if _, err := r.executeNode(node, outputs, slices.Repeat([]edgeResolution{edgeActive}, len(edges)), time.Now()); err != nil {
						t.Fatal(err)
					}
				}
				if _, stored := outputs.GetRef(outputKey("split", "orders")); stored != (threshold > 0) {
					t.Errorf("the rows are stored: %v", stored)
				}
				for step, want := range map[string]string{
					"first": "[map[saw:o1,o2]]", "second": "[map[saw:r1]]",
					"both": "[map[id:r1 of:o2] map[id:o1 of:<nil>] map[id:o2 of:<nil>]]",
				} {
					ds, _, err := outputs.Get(step)
					if err != nil {
						t.Fatal(err)
					}
					if got := fmt.Sprint(ds.Rows); got != want {
						t.Errorf("%s has %s, want %s", step, got, want)
					}
				}
				if ds, _, err := outputs.Get("join"); err != nil || len(ds.Rows) != 1 || ds.Rows[0]["id"] != "o2" {
					t.Errorf("the join has %v, %v", ds, err)
				}
				if got, err := os.ReadFile(filepath.Join(dir, "out.csv")); err != nil || !strings.Contains(string(got), "r1") || strings.Contains(string(got), "o1") {
					t.Errorf("the file has %q, %v", got, err)
				}
			}
			check(t, r)
			logs, err := st.GetLogs(r.run.ID)
			if err != nil {
				t.Fatal(err)
			}
			const warning = `the rows of "split", output "orders". It does not get the 1 rows of "split", output "refunds"`
			if !slices.ContainsFunc(logs, func(l models.LogEntry) bool { return l.NodeID == "alone" && strings.Contains(l.Message, warning) }) {
				t.Errorf("no warning that a step does not get the second output: %v", logs)
			}
			nodeRuns, err := st.ListNodeRunsByRun(r.run.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, nr := range nodeRuns {
				if nr.NodeID == "split" && nr.RowCount != 3 {
					t.Errorf("the task has %d rows, want those of all its outputs, 3", nr.RowCount)
				}
			}

			records, err := st.GetRunProvenance(r.run.ID)
			if err != nil {
				t.Fatal(err)
			}
			facts := map[string]string{}
			digests := map[string]string{}
			describe := func(facts []models.DatasetFact) string {
				var all []string
				for _, f := range facts {
					all = append(all, fmt.Sprintf("%s.%s %v %d", f.Node, f.Port, f.Columns, f.RowCount))
					if (f.Digest != "") != (threshold > 0) && f.RowCount > 0 {
						t.Errorf("the record of %+v has a digest: %v", f, f.Digest != "")
					}
					if known, ok := digests[f.Port]; ok && known != f.Digest {
						t.Errorf("the output %q has the digests %q and %q", f.Port, known, f.Digest)
					}
					digests[f.Port] = f.Digest
				}
				return strings.Join(all, ", ")
			}
			for _, record := range records {
				if record.NodeID == "split" {
					if record.Output != nil {
						t.Errorf("a step that names its outputs has the one output %+v", record.Output)
					}
					facts["split"] = describe(record.Outputs)
				} else {
					facts[record.NodeID] = describe(record.Inputs)
				}
			}
			for step, want := range map[string]string{
				"split":  ".orders [id] 2, .refunds [id of] 1, .unused [] 0",
				"second": "split.refunds [id of] 1",
				"join":   "split.orders [id] 2, split.refunds [id of] 1",
			} {
				if facts[step] != want {
					t.Errorf("%s was recorded with %s, want %s", step, facts[step], want)
				}
			}
			r.profileWG.Wait()
			var profile DataProfile
			if raw, _, _, err := st.GetNodeProfile(r.run.ID, "split"); err != nil || json.Unmarshal([]byte(raw), &profile) != nil {
				t.Fatal(err)
			}
			if len(profile.Columns) != 3 || profile.RowCount != 3 || profile.ColumnCount != 3 || profile.Columns[2].Name != "refunds.of" || profile.Columns[2].Output != "refunds" {
				t.Errorf("the profile is %+v", profile)
			}

			preview, err := st.GetNodePreview(r.run.ID, "split")
			if err != nil || preview.Output != "orders" || len(preview.Rows) != 2 || len(preview.More) != 2 {
				t.Fatalf("the page shows %+v, %v, want orders and two more", preview, err)
			}
			if more := preview.More[0]; more.Output != "refunds" || fmt.Sprint(more.Rows) != "[map[id:r1 of:o2]]" || *more.TotalRows != 1 {
				t.Errorf("the second output on the page is %+v", more)
			}
			if one, err := st.GetNodePreview(r.run.ID, "first"); err != nil || one.Output != "" || one.More != nil {
				t.Errorf("a step with one output shows %+v, %v", one, err)
			}

			again := runnerForOneNode(t, task, "first", "second", "both", "join", "sink", "alone")
			again.skipNodes, again.resumedFromRunID = map[string]bool{"split": true}, r.run.ID
			check(t, again)

			// The run that resumed has the outputs too, for one that resumes it.
			third := runnerForOneNode(t, task, "first", "second", "both", "join", "sink", "alone")
			third.skipNodes, third.resumedFromRunID = map[string]bool{"split": true}, again.run.ID
			check(t, third)

			// An output that a step needs and that is not there is an error. One
			// that no step reads is not.
			gone := runnerForOneNode(t, task, "first")
			gone.orgID, gone.artifactStore, gone.pipe.Edges = taskOrg, NewLocalDiskArtifactStore(t.TempDir()), edges[:1]
			gone.skipNodes, gone.resumedFromRunID = map[string]bool{"split": true}, r.run.ID
			if err := gone.artifactStore.WriteArtifact(r.run.ID, "split", artifactKey("refunds"), &common.DataSet{Columns: []string{"id"}}); err != nil {
				t.Fatal(err)
			}
			if _, err := gone.executeNode(task, gone.newOutputs(), []edgeResolution{edgeActive}, time.Now()); err == nil || !strings.Contains(err.Error(), "non-resumable") {
				t.Errorf("a resume without the output that the next step reads: %v", err)
			}
		})
	}
}

// Whatever asks for the input of a step gets the output that the edge names.
func TestWhatIsKnownOfANamedOutput(t *testing.T) {
	task := portTask("split", nil, []string{"orders", "refunds", "unused"})
	step := models.Node{ID: "join", Name: "join", Type: models.NodeTypeJoin, Config: map[string]any{"left_key": "id", "right_key": "id", "join_type": "inner"}}
	r := runnerForOneNode(t, task, "join")
	r.artifactStore = NewLocalDiskArtifactStore(t.TempDir())
	r.pipe.Edges = []models.Edge{{From: "split", FromPort: "orders", To: "join"}, {From: "split", FromPort: "refunds", To: "join"}}
	active := []edgeResolution{edgeActive, edgeActive}
	rows := func(n int) *common.DataSet {
		ds := &common.DataSet{Columns: []string{"id"}}
		for i := range n {
			ds.Rows = append(ds.Rows, common.DataRow{"id": int64(i)})
		}
		return ds
	}
	outputs := r.newOutputs()
	ref, err := outputs.PutStream(func(emit func(*common.DataSet) error) error { return emit(rows(2)) }, func() []string { return []string{"id"} })
	if err != nil {
		t.Fatal(err)
	}
	outputs.PutRef(outputKey("split", "orders"), ref)
	outputs.putInline(outputKey("split", "refunds"), rows(3))

	if sides := r.joinSides(step, outputs, active); len(sides) != 2 || sides[0].ref != ref || len(sides[1].data.Rows) != 3 {
		t.Errorf("the join streams %+v, want the stored rows and those in memory", sides)
	}
	if facts := r.inputFacts(step, outputs, active); len(facts) != 2 || facts[0].RowCount != 2 || facts[0].Digest == "" || facts[1].RowCount != 3 {
		t.Errorf("the step was made from %+v, want 2 stored rows and 3 others", facts)
	}
	if fact := outputFact(nodeExecutionResult{output: rows(2)}, outputs, outputKey("split", "orders")); fact.Digest != ref.Checksum {
		t.Errorf("rows that were stored after the step returned them have the digest %q, want %q", fact.Digest, ref.Checksum)
	}
	if port := r.namedPort(models.Edge{From: "model", To: "join"}); port != "" {
		t.Errorf("a step with one output has the output %q in the record", port)
	}
	edges := r.pipe.Edges
	r.pipe.Edges = append(slices.Clone(edges), models.Edge{From: "split", FromPort: "orders", To: "join"})
	if facts := r.inputFacts(step, outputs, []edgeResolution{edgeActive, edgeActive, edgeActive}); len(facts) != 2 {
		t.Errorf("two edges from one output make %d inputs, want 2 in all", len(facts))
	}
	r.pipe.Edges = edges
	if format := r.singleStoredInputFormat(step, outputs, active); format != "" {
		t.Errorf("two inputs have the format %q", format)
	}
	if format := r.singleStoredInputFormat(step, outputs, []edgeResolution{edgeActive, edgeInactive}); format != ref.Format {
		t.Errorf("the one input has the format %q, want %q", format, ref.Format)
	}

	// A run that is woken reads back what the step had, one output at a time.
	r.skipNodes = map[string]bool{"split": true}
	for port, n := range map[string]int{"orders": 2, "refunds": 3} {
		if err := r.artifactStore.WriteArtifact(r.run.ID, "split", artifactKey(port), rows(n)); err != nil {
			t.Fatal(err)
		}
	}
	woken := r.newOutputs()
	woken.putInline(outputKey("split", "orders"), rows(1)) // it is there already
	if err := r.restoreInputs(step, woken, active); err != nil {
		t.Fatal(err)
	}
	for port, want := range map[string]int{"orders": 1, "refunds": 3} {
		if ds, _, err := woken.Get(outputKey("split", port)); err != nil || ds == nil || len(ds.Rows) != want {
			t.Errorf("the output %s is %v, %v, want %d rows", port, ds, err, want)
		}
	}
	// "unused" was not stored, and no step reads it.
	if _, err := r.reuseNode(task, r.newOutputs(), time.Now()); err != nil {
		t.Errorf("a resume without an output that no step reads: %v", err)
	}
}

// What the process of a task says about its outputs is checked again, since a
// task may write the document itself.
func TestTheOutputsThatATaskClaims(t *testing.T) {
	a := &taskAttempt{nodeInterface: outputTask().Interface}
	number := taskOutputPort{Kind: "scalar", Value: int64(3)}
	dir := t.TempDir()
	content := `{"id":"one"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "rows"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	wrong := taskOutputPort{Kind: "dataset", Path: "rows", Codec: CodecNDJSON, SizeBytes: int64(len(content)), Checksum: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(content)))}
	const badRows = "rows of another type"
	for name, tc := range map[string]struct {
		claimed map[string]taskOutputPort
		want    string
	}{
		"one is missing":           {map[string]taskOutputPort{}, `no value for its output "count"`},
		"one is not declared":      {map[string]taskOutputPort{"count": number, "other": number}, `returned the output "other", which it does not declare`},
		"the one result of others": {map[string]taskOutputPort{"result": number}, `returned the output "result", which it does not declare`},
		badRows:                    {map[string]taskOutputPort{"count": number, "orders": wrong, "refunds": wrong}, `output "orders"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := a.results(t.Context(), tc.claimed, dir)
			if !errors.Is(err, ErrTaskOutputContractViolation) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want %s", err, tc.want)
			}
			failure, reported := errors.AsType[*taskinterface.ValidationFailure](err)
			if reported != (name == badRows) || reported && failure.Name != "orders" {
				t.Errorf("the report is about %+v", failure)
			}
		})
	}
}

// A whole pipeline: a task splits its rows, each kind goes its own way, and
// another task reads two inputs by name.
func TestAPipelineWithNamedPorts(t *testing.T) {
	skipIfNoPython3(t)
	e := newTaskEngine(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "in.csv"), []byte("id,kind\n1,order\n2,refund\n3,order\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	task := func(id string, inputs, outputs []string, code string) models.Node {
		n := portTask(id, inputs, outputs)
		n.Config = map[string]any{"task_bundle": map[string]any{"format": taskbundlev2.Format, "digest": e.bundle(t, code)}}
		return n
	}
	p := &models.Pipeline{ID: "ports", Name: "ports", OrgID: taskOrg, Enabled: true, IRVersion: models.TaskInterfaceIRVersion,
		Nodes: []models.Node{
			{ID: "in", Name: "in", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": filepath.Join(dir, "in.csv"), "format": "csv"}},
			task("split", []string{"rows"}, []string{"orders", "refunds"}, `
def run(rows):
    return {kind + "s": [r for r in rows if r["kind"] == kind] for kind in ("order", "refund")}
`),
			task("report", []string{"paid", "returned"}, []string{"result"}, `
def run(paid, returned):
    return [{"paid": len(paid), "returned": len(returned)}]
`),
			{ID: "refunds", Name: "refunds", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": filepath.Join(dir, "refunds.csv"), "format": "csv"}},
			{ID: "out", Name: "out", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": filepath.Join(dir, "out.csv"), "format": "csv"}},
		},
		Edges: []models.Edge{
			{From: "in", To: "split", ToPort: "rows"}, {From: "split", FromPort: "refunds", To: "refunds"},
			{From: "split", FromPort: "refunds", To: "report", ToPort: "returned"}, {From: "split", FromPort: "orders", To: "report", ToPort: "paid"},
			{From: "report", To: "out"},
		}}
	if ve := ValidatePipeline(p); ve.HasErrors() {
		t.Fatal(ve)
	}
	if err := e.s.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	run, err := e.eng.RunPipeline(p.ID)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("%+v, %v", run, err)
	}
	for file, want := range map[string]string{"refunds.csv": "id,kind\n2,refund\n", "out.csv": "paid,returned\n2,1\n"} {
		if got, err := os.ReadFile(filepath.Join(dir, file)); err != nil || string(got) != want {
			t.Errorf("%s has %q, %v, want %q", file, got, err, want)
		}
	}
}
