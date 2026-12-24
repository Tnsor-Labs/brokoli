package cmd

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// A worker process takes a resumed run from the queue, and does not repeat
// what the earlier run did.
func TestAWorkerExecutesAResumedRun(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	dir := t.TempDir()
	s, err := storetest.NewSQLiteStore(filepath.Join(dir, "brokoli.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	queue, err := openFileQueue(filepath.Join(dir, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer queue.Close()

	input := filepath.Join(dir, "names.csv")
	if err := os.WriteFile(input, []byte("name\na\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	first, out := filepath.Join(dir, "first"), filepath.Join(dir, "out")
	now := time.Now().UTC()
	pipeline := &models.Pipeline{
		ID: "resumed", Name: "Resumed", Enabled: true, CreatedAt: now, UpdatedAt: now,
		Nodes: []models.Node{
			{ID: "names", Type: models.NodeTypeSourceFile, Name: "Names", Config: map[string]any{"path": input, "format": "csv"}},
			{ID: "work", Type: models.NodeTypeCode, Name: "Work", Config: map[string]any{
				"script": "with open('" + first + "', 'a') as f:\n    f.write('ran\\n')\noutput_data = {'columns': ['n'], 'rows': [{'n': 7}]}"}},
			{ID: "write", Type: models.NodeTypeSinkFile, Name: "Write", Config: map[string]any{
				"path": filepath.Join(out, "n.csv"), "format": "csv"}},
		},
		Edges: []models.Edge{{From: "names", To: "work"}, {From: "work", To: "write"}},
	}
	if err := s.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}
	server := engine.NewEngine(s)
	t.Cleanup(func() { _ = server.Close(context.Background()) })
	if server.ArtifactStore, err = engine.NewSQLArtifactStore(s.RawDB().(*sql.DB), "sqlite", ""); err != nil {
		t.Fatal(err)
	}

	// The first run cannot write below a file.
	if err := os.WriteFile(out, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	failed, err := server.RunPipeline(pipeline.ID)
	if err == nil || failed == nil || failed.Status != models.RunStatusFailed {
		t.Fatalf("the first run should fail: %+v, %v", failed, err)
	}
	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}

	server.JobQueue = queue
	worker := startWorker(t, dir, freePort(t))
	id, err := server.ResumeRun(failed.ID, engine.ResumeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var run *models.Run
	waitFor(t, "the resumed run to end", func() bool {
		run, err = s.GetRun(id)
		return err == nil && run.FinishedAt != nil
	})
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("the resumed run ended %s: %s", run.Status, run.Error)
	}
	if text, _ := os.ReadFile(filepath.Join(out, "n.csv")); !strings.Contains(string(text), "7") {
		t.Errorf("wrote %q", text)
	}
	if text, _ := os.ReadFile(first); string(text) != "ran\n" {
		t.Errorf("the node that had succeeded ran again: %q", text)
	}
	waitFor(t, "the job to be settled", func() bool { return queue.Len() == 0 })
	if jobs := settledJobs(t, queue); len(jobs) != 1 || jobs[0].deliveries != 1 || jobs[0].settledBy != worker.cmd.Process.Pid {
		t.Errorf("jobs %+v, worker %d", jobs, worker.cmd.Process.Pid)
	}
}
