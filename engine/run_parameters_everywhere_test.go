package engine

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

// A step gets the parameters its run was started with, wherever the run is
// executed and however often it is picked up again.
func TestDeclaredParametersReachEveryWayToRun(t *testing.T) {
	for name, finish := range map[string]func(t *testing.T, server, worker *Engine, queue *recordingJobQueue, gate string) *models.Run{
		"from the queue": func(t *testing.T, server, worker *Engine, queue *recordingJobQueue, gate string) *models.Run {
			openGate(t, gate)
			server.JobQueue = queue
			if _, err := server.RunPipelineAsyncWithParameters("p", nil, map[string]any{"region": "eu"}); err != nil {
				t.Fatal(err)
			}
			job := queue.jobs[0]
			run, err := worker.ExecuteQueuedRun(job.RunID, job.PipelineID, job.Params)
			if err != nil {
				t.Fatal(err)
			}
			return run
		},
		"after a wait": func(t *testing.T, server, _ *Engine, _ *recordingJobQueue, gate string) *models.Run {
			run, err := server.RunPipelineOpts("p", RunOptions{TypedParams: map[string]any{"region": "eu"}})
			if err != nil {
				t.Fatal(err)
			}
			if run.Status != models.RunStatusWaiting {
				t.Fatalf("the run is %s, want waiting", run.Status)
			}
			openGate(t, gate)
			if run, err = server.WakeParkedRun(run.ID); err != nil {
				t.Fatal(err)
			}
			return run
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, server, dir := waitTestEngine(t)
			worker := drainEngineOnCleanup(t, NewEngine(s))
			gate, out := filepath.Join(dir, "gate"), filepath.Join(dir, "out.csv")
			pipe := &models.Pipeline{ID: "p", Name: "p", Enabled: true,
				Parameters: map[string]any{"region": map[string]any{"type": map[string]any{"kind": "string"}, "required": false, "default": "us"}},
				Nodes: []models.Node{
					{ID: "gate", Name: "gate", Type: models.NodeTypeWait, Config: map[string]any{"condition": "file_exists", "path": gate, "poll_interval": "1ms"}},
					{ID: "step", Name: "step", Type: models.NodeTypeCode, Config: map[string]any{"script": `output_data = {"columns": ["region"], "rows": [{"region": parameters.get("region")}]}`}},
					{ID: "out", Name: "out", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": out, "format": "csv"}},
				},
				Edges: []models.Edge{{From: "gate", To: "step"}, {From: "step", To: "out"}},
			}
			if err := s.CreatePipeline(pipe); err != nil {
				t.Fatal(err)
			}
			if run := finish(t, server, worker, &recordingJobQueue{}, gate); run.Status != models.RunStatusSuccess {
				t.Fatalf("the run ended %s: %s", run.Status, run.Error)
			}
			if got, err := os.ReadFile(out); err != nil || string(got) != "region\neu\n" {
				t.Errorf("the step saw %q, %v, want eu", got, err)
			}
		})
	}
}
