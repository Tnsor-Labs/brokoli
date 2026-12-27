package engine

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// A resumed run is started like any other: the caller gets its id while it
// runs, and can cancel it.
func TestResumeRunDoesNotWaitAndCanBeCancelled(t *testing.T) {
	s, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(s)
	t.Cleanup(func() { _ = eng.Close(context.Background()); s.Close() })
	pipe := &models.Pipeline{ID: "slow", Name: "Slow", Enabled: true,
		Nodes: []models.Node{{ID: "code", Type: models.NodeTypeCode, Name: "Code", Config: map[string]any{
			"language": "python", "script": "import time\ntime.sleep(60)\noutput_data = {'columns': [], 'rows': []}"}}}}
	if err := s.CreatePipeline(pipe); err != nil {
		t.Fatal(err)
	}
	failed := &models.Run{ID: "failed", PipelineID: pipe.ID, Status: models.RunStatusFailed,
		Params: map[string]string{"day": "monday"}, Parameters: map[string]any{"region": "north"}}
	if err := s.CreateRun(failed); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	id, err := eng.ResumeRun(failed.ID, ResumeOptions{RequestedBy: &models.RunAttribution{Kind: models.RunTriggerKindUser, UserID: "u1", UserName: "Ana"}})
	if err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); waited > 20*time.Second {
		t.Errorf("the caller waited %s", waited)
	}
	run, err := s.GetRun(id)
	if err != nil {
		t.Fatal(err)
	}
	if run.ResumedFromRunID != failed.ID || run.Params["day"] != "monday" || run.Parameters["region"] != "north" {
		t.Errorf("the run lost what the first one was started with: %+v", run)
	}
	if by, err := s.GetRunAttribution([]string{id}); err != nil || by[id].Kind != models.RunTriggerKindRetry || by[id].UserName != "Ana" {
		t.Errorf("asked for by %+v, %v", by[id], err)
	}
	if n := eng.slots.InUse(); n != 1 {
		t.Errorf("%d runs count against the limit, want 1", n)
	}
	if active, _ := eng.GetQueueInfo(); active != 1 {
		t.Errorf("%d runs are active, want 1", active)
	}

	// Cancelling stops the step that is running, not only the ones after it.
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if nodes, err := s.ListNodeRunsByRun(id); err != nil || time.Now().After(deadline) {
			t.Fatalf("the step did not start: %v", err)
		} else if len(nodes) == 1 && nodes[0].Status == models.RunStatusRunning {
			break
		}
	}
	if err := eng.CancelRun(id); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); eng.isActive(id) || eng.slots.InUse() > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the cancelled run goes on, or still counts against the limit")
		}
	}
	if run, err = s.GetRun(id); err != nil || run.Status != models.RunStatusCancelled {
		t.Errorf("status %v, %v", run.Status, err)
	}
}
