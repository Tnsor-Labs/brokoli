package engine

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// failedForResume is a server whose queue is queue, and a run that failed at
// its last node, which writes below a path that is a file.
func failedForResume(t *testing.T, queue *recordingJobQueue) (eng *Engine, s *store.SQLiteStore, failed *models.Run) {
	t.Helper()
	eng, s = newResumeTestEngine(t)
	dir := t.TempDir()
	src := writeCSV(t, dir, "in.csv", "id\n1\n2\n")
	pipe := &models.Pipeline{ID: "p", Name: "P", Enabled: true,
		Nodes: []models.Node{
			{ID: "src", Type: models.NodeTypeSourceFile, Name: "Src", Config: map[string]any{"path": src, "format": "csv"}},
			{ID: "ok", Type: models.NodeTypeTransform, Name: "OK", Config: map[string]any{
				"rules": []any{map[string]any{"type": "rename_columns", "mapping": map[string]any{"id": "key"}}}}},
			{ID: "bad", Type: models.NodeTypeSinkFile, Name: "Bad", Config: map[string]any{"path": filepath.Join(src, "out.csv"), "format": "csv"}},
		},
		Edges: []models.Edge{{From: "src", To: "ok"}, {From: "ok", To: "bad"}}}
	if err := s.CreatePipeline(pipe); err != nil {
		t.Fatal(err)
	}
	failed, err := eng.RunPipeline(pipe.ID, map[string]string{"day": "monday"})
	if err == nil || failed == nil || failed.Status != models.RunStatusFailed {
		t.Fatalf("the first run should fail: %+v, %v", failed, err)
	}
	eng.JobQueue = queue
	return eng, s, failed
}

// executedNodes are the nodes that ran, as opposed to those whose output was
// taken from the earlier run.
func executedNodes(t *testing.T, s store.Store, runID string) []string {
	t.Helper()
	run, err := s.GetRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	var ran []string
	for _, nr := range run.NodeRuns {
		if nr.Status != models.RunStatusSkipped {
			ran = append(ran, nr.NodeID)
		}
	}
	slices.Sort(ran)
	return slices.Compact(ran)
}

// With a queue, a worker executes a resumed run, and runs only what the resume
// is for.
func TestAResumedRunGoesToAWorker(t *testing.T) {
	for _, c := range []struct {
		name, fromNode string
		want           []string
	}{
		{"from the failure", "", []string{"bad"}},
		{"from a node", "ok", []string{"bad", "ok"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			queue := &recordingJobQueue{}
			server, s, failed := failedForResume(t, queue)

			id, err := server.ResumeRun(failed.ID, ResumeOptions{FromNode: c.fromNode,
				RequestedBy: &models.RunAttribution{Kind: models.RunTriggerKindUser, UserName: "Ana"}})
			if err != nil {
				t.Fatal(err)
			}
			if len(queue.jobs) != 1 || server.isActive(id) {
				t.Fatalf("%d jobs queued, active in the server: %v", len(queue.jobs), server.isActive(id))
			}
			job := queue.jobs[0]
			if job.ID != id || job.RunID != id || job.PipelineID != "p" || job.Kind != ResumedRunJob || job.Params["day"] != "monday" {
				t.Errorf("job %+v", job)
			}
			run, err := s.GetRun(id)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status != models.RunStatusPending || run.ResumedFromRunID != failed.ID || run.PipelineVersion != failed.PipelineVersion {
				t.Errorf("recorded as %+v", run)
			}
			if by, err := s.GetRunAttribution([]string{id}); err != nil || by[id].Kind != models.RunTriggerKindRetry || by[id].UserName != "Ana" {
				t.Errorf("asked for by %+v, %v", by[id], err)
			}

			// An edit after the failed run does not reach a resumed one.
			pipe, err := s.GetPipeline("p")
			if err != nil {
				t.Fatal(err)
			}
			pipe.Nodes = pipe.Nodes[:1]
			pipe.Edges = nil
			if err := s.UpdatePipeline(pipe); err != nil {
				t.Fatal(err)
			}

			worker := drainEngineOnCleanup(t, NewEngine(s))
			worker.ArtifactStore = server.ArtifactStore
			done, err := worker.ExecuteQueuedRun(job.RunID, job.PipelineID, job.Params)
			if err == nil || done == nil || done.Status != models.RunStatusFailed {
				t.Fatalf("the last node still cannot work: %+v, %v", done, err)
			}
			if ran := executedNodes(t, s, id); !slices.Equal(ran, c.want) {
				t.Errorf("ran %v, want %v", ran, c.want)
			}
		})
	}
}

// A host that places runs itself may not have anybody on the queue for them.
func TestAHostSaysWhetherAResumedRunIsQueued(t *testing.T) {
	queue := &recordingJobQueue{}
	eng, _, failed := failedForResume(t, queue)
	eng.StartRun = func(string, RunOptions) error { return nil }

	if _, err := resumeAndWait(t, eng, failed.ID, ""); err == nil {
		t.Error("the resumed run should have run here, and failed again")
	}
	if len(queue.jobs) != 0 {
		t.Fatalf("queued without being told to: %+v", queue.jobs)
	}

	eng.PlaceResumed = func(pipe *models.Pipeline) ResumePlace {
		if pipe.ID == "p" {
			return ResumeOnQueue
		}
		return ResumeHere
	}
	if _, err := eng.ResumeRun(failed.ID, ResumeOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(queue.jobs) != 1 {
		t.Errorf("%d jobs queued, want 1", len(queue.jobs))
	}
}

// A resumed run whose job was lost is put on the queue as a resumed run.
func TestALostResumedRunIsQueuedAgainAsOne(t *testing.T) {
	queue := &recordingJobQueue{}
	eng, _, failed := failedForResume(t, queue)
	id, err := eng.ResumeRun(failed.ID, ResumeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	queue.jobs = nil
	time.Sleep(2 * time.Millisecond)
	if n, err := eng.redispatchPendingOnce(time.Millisecond); err != nil || n != 1 {
		t.Fatalf("queued %d again, %v", n, err)
	}
	if job := queue.jobs[0]; job.RunID != id || job.Kind != ResumedRunJob {
		t.Errorf("job %+v", job)
	}
}
