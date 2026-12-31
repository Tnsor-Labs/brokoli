package engine

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A resumed run needs outputs of the run before it that are gone: they were
// purged, or were on the disk of a worker that is.

// lostRun runs source -> keep -> flaky, with a sink that is done after the
// source, and returns the failed run. keep is a node of the given type.
type lostRun struct {
	eng         *Engine
	run         *models.Run
	flaky, sink *controllableExecutor
	csv         string
}

func newLostRun(t *testing.T, keep models.Node) *lostRun {
	t.Helper()
	eng, s := newResumeTestEngine(t)
	r := &lostRun{eng: eng, csv: writeCSV(t, t.TempDir(), "in.csv", "id,name\n1,first\n")}
	r.flaky = &controllableExecutor{nodeType: "flaky", onCall: failOnce(nil)}
	r.sink = &controllableExecutor{nodeType: "sink_test", onCall: func(_ int, in *common.DataSet) (*common.DataSet, error) { return in, nil }}
	eng.Executors = []extensions.NodeExecutor{r.flaky, r.sink}
	keep.ID, keep.Name = "keep", "Keep"
	pipeline := &models.Pipeline{
		ID: "p-lost", Name: "Lost", Enabled: true,
		Nodes: []models.Node{
			{ID: "source", Type: models.NodeTypeSourceFile, Name: "Source", Config: map[string]any{"path": r.csv, "format": "csv"}},
			keep,
			{ID: "sink", Type: "sink_test", Name: "Sink"},
			{ID: "flaky", Type: "flaky", Name: "Flaky"},
		},
		Edges: []models.Edge{{From: "source", To: "keep"}, {From: "source", To: "sink"}, {From: "keep", To: "flaky"}},
	}
	if err := s.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}
	r.run, _ = eng.RunPipeline(pipeline.ID)
	if r.run == nil || r.run.Status != models.RunStatusFailed || r.sink.callCount() != 1 {
		t.Fatalf("the first run is %+v, and its sink wrote %d times", r.run, r.sink.callCount())
	}
	return r
}

func (r *lostRun) lose(t *testing.T) {
	t.Helper()
	if err := r.eng.ArtifactStore.DeleteRunArtifacts(r.run.ID); err != nil {
		t.Fatal(err)
	}
}

var renames = models.Node{Type: models.NodeTypeTransform, Config: map[string]any{
	"rules": []any{map[string]any{"type": "rename_columns", "mapping": map[string]any{"name": "label"}}}}}

func TestAResumedRunMakesALostOutputAgain(t *testing.T) {
	r := newLostRun(t, renames)
	r.lose(t)
	if err := os.WriteFile(r.csv, []byte("id,name\n1,first\n2,second\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run, err := resumeAndWait(t, r.eng, r.run.ID, "")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got := r.flaky.inputs[len(r.flaky.inputs)-1]; got == nil || len(got.Rows) != 2 || got.Rows[1]["label"] != "second" {
		t.Errorf("the node that failed gets %+v, want both rows, renamed", got)
	}
	if n := r.sink.callCount(); n != 1 {
		t.Errorf("the finished sink wrote %d times, want once", n)
	}
	status := map[string]models.RunStatus{}
	for _, nr := range run.NodeRuns {
		status[nr.NodeID] = nr.Status
	}
	for id, want := range map[string]models.RunStatus{"source": "success", "keep": "success", "flaky": "success", "sink": "skipped"} {
		if status[id] != want {
			t.Errorf("%s is %q in the resumed run, want %q", id, status[id], want)
		}
	}
}

// Only what is needed is made again.
func TestAResumedRunReusesWhatIsThere(t *testing.T) {
	r := newLostRun(t, renames)
	store := r.eng.ArtifactStore.(*LocalDiskArtifactStore)
	if err := os.Remove(store.manifestPath(r.run.ID, "source", "")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(r.csv); err != nil { // reading it again would fail
		t.Fatal(err)
	}
	if _, err := resumeAndWait(t, r.eng, r.run.ID, ""); err != nil {
		t.Fatalf("the output of the source is lost, but nothing needs it: %v", err)
	}
}

// A script may have written something, so it does not run a second time unless
// somebody asks for it, and nothing before it does either.
func TestAResumedRunDoesNotRepeatWhatMayHaveWritten(t *testing.T) {
	wrote := filepath.Join(t.TempDir(), "wrote")
	r := newLostRun(t, models.Node{Type: models.NodeTypeCode, Config: map[string]any{"language": "python",
		"script": "open(" + `"` + wrote + `"` + ", 'a').write('x')\noutput_data = {'columns': columns, 'rows': rows}"}})
	r.lose(t)
	run, err := resumeAndWait(t, r.eng, r.run.ID, "")
	if err == nil || !strings.Contains(err.Error(), "Keep (keep)") || !strings.Contains(err.Error(), "resume from this node") {
		t.Fatalf("resume: %v, want an error that names the step and says what to do", err)
	}
	if len(run.NodeRuns) != 0 || r.flaky.callCount() != 1 {
		t.Errorf("the run started %+v before it failed", run.NodeRuns)
	}
	if _, err := resumeAndWait(t, r.eng, r.run.ID, "keep"); err != nil {
		t.Fatalf("resume from the step: %v", err)
	}
	if got, err := os.ReadFile(wrote); err != nil || string(got) != "xx" {
		t.Errorf("the script ran %q (%v), want twice: at first and when it was asked for", got, err)
	}
}

// A condition that runs again for its output keeps its decision: the nodes of
// the branch it took are done.
func TestAConditionKeepsItsDecision(t *testing.T) {
	eng, s := newResumeTestEngine(t)
	csv := writeCSV(t, t.TempDir(), "in.csv", "id\n1\n")
	flaky := &controllableExecutor{nodeType: "flaky", onCall: failOnce(nil)}
	other := &controllableExecutor{nodeType: "other", onCall: func(_ int, in *common.DataSet) (*common.DataSet, error) { return in, nil }}
	eng.Executors = []extensions.NodeExecutor{flaky, other}
	pipeline := &models.Pipeline{
		ID: "p-decided", Name: "Decided", Enabled: true, IRVersion: models.ConditionalEdgesIRVersion,
		Nodes: []models.Node{
			{ID: "source", Type: models.NodeTypeSourceFile, Name: "Source", Config: map[string]any{"path": csv, "format": "csv"}},
			{ID: "gate", Type: models.NodeTypeCondition, Name: "Gate", Config: map[string]any{"expression": "row_count == 1"}},
			{ID: "flaky", Type: "flaky", Name: "Flaky"},
			{ID: "other", Type: "other", Name: "Other"},
		},
		Edges: []models.Edge{{From: "source", To: "gate"}, {From: "gate", To: "flaky", Condition: new(true)}, {From: "gate", To: "other", Condition: new(false)}},
	}
	if err := s.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}
	first, _ := eng.RunPipeline(pipeline.ID)
	if first == nil || first.Status != models.RunStatusFailed || flaky.callCount() != 1 {
		t.Fatalf("the first run is %+v", first)
	}
	if err := eng.ArtifactStore.DeleteRunArtifacts(first.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(csv, []byte("id\n1\n2\n"), 0o600); err != nil { // it would decide otherwise now
		t.Fatal(err)
	}
	if _, err := resumeAndWait(t, eng, first.ID, ""); err != nil {
		t.Fatal(err)
	}
	if flaky.callCount() != 2 || other.callCount() != 0 {
		t.Errorf("the branch it took ran %d times and the other %d, want 2 and 0", flaky.callCount(), other.callCount())
	}
}

func TestAStoreSaysWhatItHas(t *testing.T) {
	eng, s := newResumeTestEngine(t)
	db, err := NewSQLArtifactStore(s.RawDB().(*sql.DB), "sqlite", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, store := range map[string]ArtifactStore{"disk": eng.ArtifactStore, "database": db, "neither": struct{ ArtifactStore }{db}} {
		if err := store.WriteArtifact("run", "node", "port:a", &common.DataSet{Columns: []string{"id"}, Rows: []common.DataRow{{"id": 1}}}); err != nil {
			t.Fatal(err)
		}
		if !hasArtifact(store, "run", "node", "port:a") {
			t.Errorf("%s: an artifact that is there is not found", name)
		}
		for _, key := range [][3]string{{"other", "node", "port:a"}, {"run", "other", "port:a"}, {"run", "node", ""}} {
			if hasArtifact(store, key[0], key[1], key[2]) {
				t.Errorf("%s: it has %v, which nobody wrote", name, key)
			}
		}
	}
	s.Close()
	if !hasArtifact(db, "run", "other", "") {
		t.Error("a database that does not answer is taken for one without the artifact")
	}
}
