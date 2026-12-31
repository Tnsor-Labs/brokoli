package engine

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// A host that places runs itself resumes one on a worker that cannot see the
// earlier run: what it has to know comes with the options.
func TestAHostPlacesAResumedRun(t *testing.T) {
	r := newLostRun(t, renames)
	server := r.eng
	pipe, err := server.store.GetPipeline("p-lost")
	if err != nil {
		t.Fatal(err)
	}
	// What is resumed is the version that ran, and nothing is asked of a run
	// that was let through once.
	edited := *pipe
	edited.Nodes, edited.Edges = pipe.Nodes[:1], nil
	if err := server.store.UpdatePipeline(&edited); err != nil {
		t.Fatal(err)
	}
	definition, err := json.Marshal(&edited)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := server.store.SavePipelineVersion(pipe.ID, string(definition), "edited"); err != nil || v <= r.run.PipelineVersion {
		t.Fatalf("the edit is version %d (%v), want a new one", v, err)
	}

	var accepted *models.Run
	var sent []byte
	var toSend *models.Pipeline
	server.StartRun = func(id string, opts RunOptions) (err error) {
		if toSend, err = server.PipelineFor(id, opts); err != nil {
			return err
		}
		if accepted, err = server.AcceptRun(id, opts); err != nil {
			return err
		}
		sent, err = json.Marshal(opts.Resume)
		return err
	}
	server.PlaceResumed = func(*models.Pipeline) ResumePlace { return ResumeByHost }
	id, err := server.ResumeRun(r.run.ID, ResumeOptions{FromNode: "keep"})
	if err != nil {
		t.Fatal(err)
	}
	if accepted == nil || accepted.ID != id || accepted.Status != models.RunStatusPending || accepted.ResumedFromRunID != r.run.ID || accepted.PipelineVersion != r.run.PipelineVersion {
		t.Fatalf("accepted %+v, want run %s pending, going on from %s with its version", accepted, id, r.run.ID)
	}
	if len(toSend.Nodes) != len(pipe.Nodes) {
		t.Errorf("the host is to send a pipeline of %d nodes, want the %d that ran", len(toSend.Nodes), len(pipe.Nodes))
	}
	events, err := server.store.ListEventsByRun(id)
	if err != nil || !slices.ContainsFunc(events, func(e models.RunEvent) bool {
		return e.EventType == models.RunEventResumedFromNode && e.NodeID == "keep"
	}) {
		t.Errorf("the run does not say where it started: %+v (%v)", events, err)
	}
	if by, err := server.store.(*store.SQLiteStore).GetRunAttribution([]string{id}); err != nil || by[id].Kind != models.RunTriggerKindRetry {
		t.Errorf("the run is not recorded as a retry: %+v (%v)", by, err)
	}
	if n := r.flaky.callCount(); n != 1 {
		t.Fatalf("a step ran on the server")
	}

	worker, s := newResumeTestEngine(t)
	worker.Executors = []extensions.NodeExecutor{r.flaky, r.sink}
	if err := s.CreatePipeline(pipe); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveRunPipelineVersion(s, pipe); err != nil {
		t.Fatal(err)
	}
	var plan ResumePlan
	if err := json.Unmarshal(sent, &plan); err != nil {
		t.Fatal(err)
	}
	run, err := worker.RunPipelineOpts(pipe.ID, RunOptions{RunID: id, Params: accepted.Params, Resume: &plan})
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("the worker's run: %+v, %v", run, err)
	}
	// The worker does not have the output of the source, so it reads it again.
	if ran := executedNodes(t, s, id); !slices.Equal(ran, []string{"flaky", "keep", "source"}) {
		t.Errorf("the worker ran %v", ran)
	}
	if n := r.sink.callCount(); n != 1 {
		t.Errorf("the finished sink wrote %d times, want once", n)
	}
}

// A resumed run is let through as the run before it was: with its typed
// parameters, and not held by a dependency that has failed since. It does wait
// for its turn.
func TestAHostAcceptsAResumedRun(t *testing.T) {
	eng, s := newResumeTestEngine(t)
	now := time.Now().UTC()
	old := &models.Pipeline{ID: "p", Name: "P", Enabled: true, CreatedAt: now, UpdatedAt: now,
		Parameters:      map[string]any{"region": map[string]any{"type": map[string]any{"kind": "string"}, "required": true}},
		DependencyRules: []models.DependencyRule{{PipelineID: "never-ran", State: "succeeded"}},
		Overlap:         models.OverlapWait,
		Nodes:           []models.Node{{ID: "src", Type: models.NodeTypeSourceFile, Name: "Src", Config: map[string]any{"path": "in.csv", "format": "csv"}}}}
	for _, p := range []*models.Pipeline{old, {ID: "never-ran", Name: "N", CreatedAt: now, UpdatedAt: now}} {
		if err := s.CreatePipeline(p); err != nil {
			t.Fatal(err)
		}
	}
	for id, status := range map[string]models.RunStatus{"failed": models.RunStatusFailed, "going-on": models.RunStatusRunning} {
		if err := s.CreateRun(&models.Run{ID: id, PipelineID: "p", Status: status, StartedAt: &now, Parameters: map[string]any{"region": "eu"}}); err != nil {
			t.Fatal(err)
		}
	}
	var got RunOptions
	var accepted *models.Run
	eng.StartRun = func(id string, opts RunOptions) (err error) {
		got = opts
		accepted, err = eng.AcceptRun(id, opts)
		return err
	}
	eng.PlaceResumed = func(*models.Pipeline) ResumePlace { return ResumeByHost }
	resume := func(want models.RunStatus) {
		t.Helper()
		if _, err := eng.ResumeRun("failed", ResumeOptions{FromNode: "src"}); err != nil {
			t.Fatal(err)
		}
		if accepted.Status != want || got.TypedParams["region"] != "eu" || accepted.Parameters["region"] != "eu" {
			t.Errorf("the run is %s with %v (sent %v), want %s with the region", accepted.Status, accepted.Parameters, got.TypedParams, want)
		}
		events, err := s.ListEventsByRun(accepted.ID)
		if err != nil || !slices.ContainsFunc(events, func(e models.RunEvent) bool { return e.EventType == models.RunEventResumedFromNode }) {
			t.Errorf("the run does not say where it started: %v (%v)", events, err)
		}
	}
	resume(models.RunStatusWaiting)
	if err := s.UpdateRun(&models.Run{ID: "going-on", PipelineID: "p", Status: models.RunStatusSuccess, StartedAt: &now, FinishedAt: &now}); err != nil {
		t.Fatal(err)
	}
	if err := eng.CancelRun(accepted.ID); err != nil {
		t.Fatal(err)
	}
	resume(models.RunStatusPending)
}

// Workers of the queue that do not know generators do not get a resumed one.
func TestAResumedGeneratorStaysHereIfTheQueueRefusesIt(t *testing.T) {
	eng, _ := newResumeTestEngine(t)
	eng.JobQueue = &recordingJobQueue{}
	generator := &models.Pipeline{Nodes: []models.Node{{ID: "g", Type: models.NodeTypeApplyPipelines}}}
	for name, c := range map[string]struct {
		pipe *models.Pipeline
		want ResumePlace
	}{"a generator": {generator, ResumeHere}, "any other": {&models.Pipeline{}, ResumeOnQueue}} {
		if got := eng.resumePlace(c.pipe); got != c.want {
			t.Errorf("%s goes to %v, want %v", name, got, c.want)
		}
	}
}
