package engine

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// However a run was started, what depends on its pipeline starts once when it
// finishes.
func TestEveryFinishedRunStartsItsDependents(t *testing.T) {
	poll := map[string]any{"poll_interval": "1ms"}
	for name, finish := range map[string]func(t *testing.T, e *Engine, gate string){
		"a direct run": func(t *testing.T, e *Engine, gate string) {
			openGate(t, gate)
			if _, err := e.RunPipeline("up"); err != nil {
				t.Fatal(err)
			}
		},
		"a run from the API": func(t *testing.T, e *Engine, gate string) {
			openGate(t, gate)
			if _, err := e.RunPipelineAsync("up"); err != nil {
				t.Fatal(err)
			}
		},
		"a run woken after a wait": func(t *testing.T, e *Engine, gate string) {
			run := park(t, e)
			openGate(t, gate)
			if _, err := e.WakeParkedRun(run.ID); err != nil {
				t.Fatal(err)
			}
		},
		"a wait that timed out": func(t *testing.T, e *Engine, _ string) {
			run := park(t, e)
			e.TimeoutParkedRun(models.ParkedWait{RunID: run.ID, PipelineID: "up", NodeID: "gate"}, time.Now().UTC())
		},
		"a retry": func(t *testing.T, e *Engine, gate string) {
			openGate(t, gate)
			now := time.Now().UTC()
			failed := &models.Run{ID: common.NewID(), PipelineID: "up", Status: models.RunStatusFailed, StartedAt: &now, FinishedAt: &now}
			if err := e.store.CreateRun(failed); err != nil {
				t.Fatal(err)
			}
			if _, err := resumeAndWait(t, e, failed.ID, ""); err != nil {
				t.Fatal(err)
			}
		},
		"a cancel while it waits": func(t *testing.T, e *Engine, _ string) {
			if err := e.CancelRun(park(t, e).ID); err != nil {
				t.Fatal(err)
			}
		},
		"a cancel before a worker takes it": func(t *testing.T, e *Engine, _ string) {
			if err := e.CancelRun(unfinished(t, e, models.RunStatusPending).ID); err != nil {
				t.Fatal(err)
			}
		},
		"a worker that refuses it": func(t *testing.T, e *Engine, _ string) {
			run := unfinished(t, e, models.RunStatusPending)
			up, err := e.store.GetPipeline("up")
			if err != nil {
				t.Fatal(err)
			}
			up.Draft = true
			if err := e.store.UpdatePipeline(up); err != nil {
				t.Fatal(err)
			}
			if _, err := e.ExecuteQueuedRun(run.ID, "up", nil); !errors.Is(err, ErrPipelineIsDraft) {
				t.Fatal(err)
			}
		},
		"recovery that finds its end": func(t *testing.T, e *Engine, _ string) {
			if _, err := e.finalizeRecoveredRun(unfinished(t, e, models.RunStatusRunning), models.RunStatusSuccess, ""); err != nil {
				t.Fatal(err)
			}
		},
		"recovery that gives it up": func(t *testing.T, e *Engine, _ string) {
			if _, err := e.markRecoveryFailed(unfinished(t, e, models.RunStatusRunning), "lost"); err != nil {
				t.Fatal(err)
			}
		},
		"recovery of a run being cancelled": func(t *testing.T, e *Engine, _ string) {
			run := unfinished(t, e, models.RunStatusRunning)
			run.CancelRequested = true
			if _, err := e.markRecoveryFailed(run, "lost"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, e, dir := waitTestEngine(t)
			gate := filepath.Join(dir, "ready.flag")
			mkWaitPipeline(t, s, dir, "up", gate, poll)
			down := &models.Pipeline{
				ID: "down", Name: "down", Enabled: true,
				Nodes: []models.Node{
					{ID: "in", Type: models.NodeTypeSourceFile, Name: "In", Config: map[string]any{"path": filepath.Join(dir, "none.csv"), "format": "csv"}},
				},
				DependencyRules: []models.DependencyRule{{PipelineID: "up", Mode: models.DepModeTrigger, State: models.DepStateCompleted}},
			}
			if err := s.CreatePipeline(down); err != nil {
				t.Fatal(err)
			}
			finish(t, e, gate)
			e.bg.Wait()
			runs, err := s.ListRunsByPipeline("down", 10)
			if err != nil || len(runs) != 1 {
				t.Errorf("the dependent ran %d times, want 1 (%v)", len(runs), err)
			}
		})
	}
}

// unfinished is a run of "up" that nothing executes.
func unfinished(t *testing.T, e *Engine, status models.RunStatus) *models.Run {
	t.Helper()
	now := time.Now().UTC()
	run := &models.Run{ID: common.NewID(), PipelineID: "up", Status: status, StartedAt: &now}
	if err := e.store.CreateRun(run); err != nil {
		t.Fatal(err)
	}
	return run
}

func openGate(t *testing.T, gate string) {
	t.Helper()
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func park(t *testing.T, e *Engine) *models.Run {
	t.Helper()
	run, err := e.RunPipeline("up")
	if err != nil || run.Status != models.RunStatusWaiting {
		t.Fatalf("the run did not park: %+v, %v", run, err)
	}
	return run
}
