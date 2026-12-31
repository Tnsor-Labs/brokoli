package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// CancelWaitingRun moves only a waiting run, so it and the watcher's wake
// (ClaimWaitingRun) cannot both win.
func testCancelWaitingRun(t *testing.T, s Store) {
	t.Helper()
	canceller, ok := s.(WaitingRunCanceller)
	if !ok {
		t.Fatal("store does not implement WaitingRunCanceller")
	}
	now := time.Now().UTC()
	pid := "p-cancel-waiting-" + now.Format("150405.000000000")
	if err := s.CreatePipeline(&models.Pipeline{ID: pid, Name: pid, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	mk := func(id string, status models.RunStatus) {
		if err := s.CreateRun(&models.Run{ID: id, PipelineID: pid, Status: status, StartedAt: &now}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateNodeRun(&models.NodeRun{ID: id + "-n", RunID: id, NodeID: "wait", Status: models.RunStatusWaiting, StartedAt: &now}); err != nil {
			t.Fatal(err)
		}
	}
	mk(pid+"-w", models.RunStatusWaiting)
	mk(pid+"-r", models.RunStatusRunning)

	if ok, err := canceller.CancelWaitingRun(pid+"-w", now); err != nil || !ok {
		t.Fatalf("cancel waiting run: %v %v", ok, err)
	}
	got, _ := s.GetRun(pid + "-w")
	if got.Status != models.RunStatusCancelled || got.FinishedAt == nil {
		t.Fatalf("waiting run after cancel = %s (finished %v)", got.Status, got.FinishedAt)
	}
	if step := got.NodeRuns[0]; step.Status != models.RunStatusCancelled || step.Error == "" {
		t.Errorf("the step it waited at is %s (%q)", step.Status, step.Error)
	}
	if claimed, _ := s.ClaimWaitingRun(pid + "-w"); claimed {
		t.Fatal("a cancelled run was woken")
	}
	if ok, err := canceller.CancelWaitingRun(pid+"-r", now); err != nil || ok {
		t.Fatalf("cancel of a running run through CancelWaitingRun = %v %v, want false", ok, err)
	}
	got, _ = s.GetRun(pid + "-r")
	if got.Status != models.RunStatusRunning || got.NodeRuns[0].Status != models.RunStatusWaiting {
		t.Fatalf("running run changed to %s, and its step to %s", got.Status, got.NodeRuns[0].Status)
	}
	got.Status, got.FinishedAt = models.RunStatusFailed, &now
	if err := s.UpdateRun(got); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.GetRun(pid + "-r"); got.NodeRuns[0].Status != models.RunStatusCancelled {
		t.Errorf("the step of a run that failed is %s", got.NodeRuns[0].Status)
	}
}

func TestSQLiteCancelWaitingRun(t *testing.T) {
	s, err := NewSQLiteStore(filepath.Join(t.TempDir(), "cw.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	testCancelWaitingRun(t, s)
}

func TestPostgresCancelWaitingRun(t *testing.T) {
	url := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	s, err := NewPostgresStore(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	testCancelWaitingRun(t, s)
}
