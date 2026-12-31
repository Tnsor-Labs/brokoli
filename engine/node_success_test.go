package engine

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// watchedArtifacts calls before with the run of every artifact it is to write.
type watchedArtifacts struct {
	ArtifactStore
	before func(runID string)
}

func (a watchedArtifacts) WriteArtifact(runID, nodeID, instanceKey string, ds *common.DataSet) error {
	a.before(runID)
	return a.ArtifactStore.WriteArtifact(runID, nodeID, instanceKey, ds)
}

// leaseWatcher counts how often a claim was renewed.
type leaseWatcher struct {
	*faultInjectingStore
	renewed chan struct{}
}

func (s leaseWatcher) RenewLease(runID, nodeID, instanceKey string, attempt int, holder string, generation int64, lease time.Duration) (bool, error) {
	select {
	case s.renewed <- struct{}{}:
		time.Sleep(20 * time.Millisecond) // so that the last one is under way when the node is done
	default:
	}
	return s.faultInjectingStore.RenewLease(runID, nodeID, instanceKey, attempt, holder, generation, lease)
}

// A node is done when its output can be read. A crash while the output is
// stored leaves a node that runs, and its claim is held until then.
func TestAnOutputIsStoredBeforeItsNodeIsDone(t *testing.T) {
	old := attemptRenewInterval
	attemptRenewInterval = 5 * time.Millisecond
	t.Cleanup(func() { attemptRenewInterval = old })

	_, fault, real, pipelineID := newFaultTestEngine(t)
	watcher := leaseWatcher{fault, make(chan struct{})}
	pipe, err := real.GetPipeline(pipelineID)
	if err != nil {
		t.Fatal(err)
	}
	pipe.Nodes = append(pipe.Nodes, models.Node{ID: "next", Name: "Next", Type: models.NodeTypeTransform, Config: map[string]any{
		"rules": []any{map[string]any{"type": "drop_columns", "columns": []any{"name"}}},
	}})
	pipe.Edges = []models.Edge{{From: "source", To: "next"}}
	if err := real.UpdatePipeline(pipe); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(watcher)
	t.Cleanup(func() { _ = eng.Close(context.Background()) })
	written := 0
	eng.ArtifactStore = watchedArtifacts{NewLocalDiskArtifactStore(t.TempDir()), func(runID string) {
		written++
		records, err := real.ListNodeRunsByRun(runID)
		if err != nil || len(records) != written || records[written-1].Status != models.RunStatusRunning {
			t.Errorf("the node was %+v when its output was stored, error %v", records, err)
		}
		for range 2 { // the first may have been under way when the work ended
			select {
			case <-watcher.renewed:
			case <-time.After(10 * time.Second):
				t.Error("the claim is not renewed while the output is stored")
				return
			}
		}
	}}
	run, err := eng.RunPipeline(pipelineID)
	if err != nil || run.Status != models.RunStatusSuccess || written != 2 {
		t.Fatalf("run %+v, error %v, %d outputs stored", run, err, written)
	}
	// The first claim is let go of when its node is done, and not when the run is.
	logs, err := real.GetLogs(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range logs {
		if strings.Contains(line.Message, "Failed to renew") {
			t.Errorf("a claim was renewed after its node was done: %s", line.Message)
		}
	}
}

// A node whose output cannot be read back failed: nodes after it have no input.
func TestANodeWhoseOutputIsLostFailed(t *testing.T) {
	_, _, real, pipelineID := newFaultTestEngine(t)
	pipe, err := real.GetPipeline(pipelineID)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(real, nil, pipe, nil, nil, nil, nil, "", nil)
	r.ctx = t.Context()
	r.run = &models.Run{ID: common.NewID(), PipelineID: pipelineID, Status: models.RunStatusRunning}
	if err := real.CreateRun(r.run); err != nil {
		t.Fatal(err)
	}
	node, err := r.prepareNode(pipe.Nodes[0])
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := r.beginAttempt(node, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	lost := &artifact.DatasetRef{ArtifactRef: artifact.ArtifactRef{URI: "blob://lost", SizeBytes: 100}, Format: artifact.FormatArrowIPC, Columns: []string{"id"}, RowCount: 1}
	err = attempt.succeed(nodeExecutionResult{outputRef: lost}, &nodeInputs{}, streamOutputs(t))
	if err == nil || !strings.Contains(err.Error(), "persist node preview for Source") {
		t.Errorf("error %v", err)
	}
	records, err := real.ListNodeRunsByRun(r.run.ID)
	if err != nil || len(records) != 1 || records[0].Status != models.RunStatusFailed {
		t.Errorf("records %+v, error %v, want one that failed", records, err)
	}
}

// A node whose preview cannot be stored is not done, and says so.
func TestANodeWithoutItsPreviewFailed(t *testing.T) {
	eng, fault, real, pipelineID := newFaultTestEngine(t)
	fault.failSaveNodePreview = true
	run, err := eng.RunPipeline(pipelineID)
	if !errors.Is(err, errInjected) {
		t.Fatalf("error %v, want the injected one", err)
	}
	records, err := real.ListNodeRunsByRun(run.ID)
	if err != nil || len(records) != 1 || records[0].Status != models.RunStatusFailed || records[0].Error == "" {
		t.Errorf("records %+v, error %v, want one that failed", records, err)
	}
	for _, event := range eventsOf(t, real, run.ID) {
		if event == models.AttemptCompleted {
			t.Error("the history says that the node completed")
		}
	}
}

// brokenProvenance fails with a real statement, after which PostgreSQL takes no
// other in the same transaction.
type brokenProvenance struct{ store.Store }

func (brokenProvenance) SaveNodeProvenanceTx(tx *sql.Tx, _ *models.NodeProvenance) error {
	_, err := tx.Exec(`INSERT INTO no_such_table (a) VALUES (1)`)
	return err
}

// The provenance is stored with the success, but does not decide about it.
func TestASuccessIsStoredWithoutItsProvenance(t *testing.T) {
	_, _, real, pipelineID := newFaultTestEngine(t)
	pipe, err := real.GetPipeline(pipelineID)
	if err != nil {
		t.Fatal(err)
	}
	run, err := NewRunner(brokenProvenance{real}, nil, pipe, nil, nil, nil, nil, "", nil).Execute()
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run %+v, error %v", run, err)
	}
	if preview, err := real.GetNodePreview(run.ID, "source"); err != nil || len(preview.Rows) != 1 {
		t.Errorf("preview %+v, error %v", preview, err)
	}
	seen := map[models.RunEventType]int{}
	for _, event := range eventsOf(t, real, run.ID) {
		seen[event]++
	}
	if seen[models.AttemptCompleted] != 1 || seen[models.RunEventLineageIncomplete] != 1 {
		t.Errorf("events %v, want one completion and one gap", seen)
	}
}

func eventsOf(t *testing.T, s store.Store, runID string) []models.RunEventType {
	t.Helper()
	events, err := s.ListEventsByRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []models.RunEventType
	for _, event := range events {
		kinds = append(kinds, event.EventType)
	}
	return kinds
}
