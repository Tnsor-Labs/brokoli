package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// faultInjectingStore wraps a real *store.SQLiteStore and lets a test force
// specific writes to fail. Its purpose is to prove two things: first, that
// the engine/runner.go fixes (Tnsor-Labs/brokoli#7) actually surface a
// store failure as a hard failed run, rather than silently continuing as if
// the write had succeeded (the previous, buggy behavior for CreateNodeRun,
// UpdateNodeRun, SaveNodePreview, and AddToDLQ); and second, that
// RunPipelineAsync's dispatch outbox write (CreateRunTx, AppendEventTx, and
// CreateExecutionAttemptTx, all inside one WithTx) is genuinely
// transactional, so a failure partway through rolls back everything instead
// of leaving a partially-written run.
//
// It embeds the concrete *store.SQLiteStore (not the store.Store interface)
// so every method — including store.ExecutionAttemptStore's, which are not
// part of store.Store — is promoted and available to type assertions the
// same way engine.go's `e.store.(store.ExecutionAttemptStore)` expects of a
// real store. Unset failure fields simply delegate to the real store.
type faultInjectingStore struct {
	*store.SQLiteStore
	failCreateNodeRun            bool
	failUpdateNodeRun            bool
	failSaveNodePreview          bool
	failAddToDLQ                 bool
	failAppendEventTx            bool
	failAppendEventType          models.RunEventType
	failAppendEventNode          string // empty means every node
	failCreateExecutionAttemptTx bool
}

var errInjected = errors.New("injected store failure")

func (f *faultInjectingStore) CreateNodeRun(nr *models.NodeRun) error {
	if f.failCreateNodeRun {
		return errInjected
	}
	return f.SQLiteStore.CreateNodeRun(nr)
}

// CreateNodeRunTx also honors failCreateNodeRun: since Tnsor-Labs/brokoli#90
// M3 wired node-level attempts through store.ExecutionAttemptStore, the
// runner now persists NodeRun via this Tx variant (alongside
// CreateExecutionAttemptTx) whenever the store supports it — which
// faultInjectingStore, embedding a real *store.SQLiteStore, always does.
// Without this override failCreateNodeRun would silently stop firing.
func (f *faultInjectingStore) CreateNodeRunTx(tx *sql.Tx, nr *models.NodeRun) error {
	if f.failCreateNodeRun {
		return errInjected
	}
	return f.SQLiteStore.CreateNodeRunTx(tx, nr)
}

func (f *faultInjectingStore) UpdateNodeRun(nr *models.NodeRun) error {
	if f.failUpdateNodeRun {
		return errInjected
	}
	return f.SQLiteStore.UpdateNodeRun(nr)
}

func (f *faultInjectingStore) UpdateNodeRunTx(tx *sql.Tx, nr *models.NodeRun) error {
	if f.failUpdateNodeRun {
		return errInjected
	}
	return f.SQLiteStore.UpdateNodeRunTx(tx, nr)
}

func (f *faultInjectingStore) SaveNodePreviewTx(tx *sql.Tx, runID, nodeID string, preview store.NodePreview) error {
	if f.failSaveNodePreview {
		return errInjected
	}
	return f.SQLiteStore.SaveNodePreviewTx(tx, runID, nodeID, preview)
}

func (f *faultInjectingStore) AddToDLQ(pipelineID, runID, nodeID, nodeName, errMsg, payload string) error {
	if f.failAddToDLQ {
		return errInjected
	}
	return f.SQLiteStore.AddToDLQ(pipelineID, runID, nodeID, nodeName, errMsg, payload)
}

func (f *faultInjectingStore) AppendEventTx(tx *sql.Tx, e *models.RunEvent) error {
	if f.failAppendEventTx || (f.failAppendEventType == e.EventType && (f.failAppendEventNode == "" || f.failAppendEventNode == e.NodeID)) {
		return errInjected
	}
	return f.SQLiteStore.AppendEventTx(tx, e)
}

func (f *faultInjectingStore) CreateExecutionAttemptTx(tx *sql.Tx, a *models.ExecutionAttempt) error {
	if f.failCreateExecutionAttemptTx {
		return errInjected
	}
	return f.SQLiteStore.CreateExecutionAttemptTx(tx, a)
}

// newFaultTestEngine returns an Engine backed by a fault-injecting store
// wrapping a real SQLite store, plus the real store (for post-hoc
// assertions) and a single-source-node pipeline ID that succeeds when no
// fault is injected.
func newFaultTestEngine(t *testing.T) (*Engine, *faultInjectingStore, *store.SQLiteStore, string) {
	t.Helper()
	dir := t.TempDir()
	real, err := storetest.NewSQLiteStore(filepath.Join(dir, "fault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = real.Close() })

	csvPath := filepath.Join(dir, "input.csv")
	if err := os.WriteFile(csvPath, []byte("id,name\n1,brokoli\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	pipeline := &models.Pipeline{
		ID:   "fault-pipeline",
		Name: "Fault pipeline",
		Nodes: []models.Node{{
			ID:     "source",
			Type:   models.NodeTypeSourceFile,
			Name:   "Source",
			Config: map[string]any{"path": csvPath, "format": "csv"},
		}},
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	if err := real.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}

	fault := &faultInjectingStore{SQLiteStore: real}
	eng := NewEngine(fault)
	// Registered after the store's cleanup so it runs before it (LIFO):
	// the engine's background goroutines — trigger-mode dependency fan-out
	// in particular — must drain before the store closes underneath them
	// and before t.TempDir's RemoveAll. This is the same "test half of
	// Tnsor-Labs/brokoli#94" newResumeTestEngine already applies; its
	// absence HERE was a real CI flake: the fan-out goroutine's in-flight
	// SQLite connection recreated WAL files mid-RemoveAll, failing
	// teardown with "TempDir RemoveAll cleanup: directory not empty"
	// (seen on two separate PRs, always preceded by the goroutine's own
	// "trigger-mode: ... sql: database is closed" log line).
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := eng.Close(ctx); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	return eng, fault, real, pipeline.ID
}

// The record of a step, its claim and its event are stored together. What a
// crash leaves is then the state before or after, and nothing in between.
func TestAStepItsClaimAndItsEventAreStoredTogether(t *testing.T) {
	for event, want := range map[models.RunEventType]struct {
		record  models.RunStatus     // empty for none
		attempt models.AttemptStatus // empty for none
	}{
		models.AttemptStarted:   {"", ""},
		models.AttemptCompleted: {models.RunStatusFailed, models.AttemptStatusFailed}, // which is stored after the success was not
		models.AttemptFailed:    {models.RunStatusRunning, models.AttemptStatusStarted},
	} {
		t.Run(string(event), func(t *testing.T) {
			eng, fault, real, pipelineID := newFaultTestEngine(t)
			if event == models.AttemptFailed {
				pipeline, err := real.GetPipeline(pipelineID)
				if err != nil {
					t.Fatal(err)
				}
				pipeline.Nodes[0].Config["path"] = filepath.Join(t.TempDir(), "missing.csv")
				if err := real.UpdatePipeline(pipeline); err != nil {
					t.Fatal(err)
				}
			}
			fault.failAppendEventType = event
			run, err := eng.RunPipeline(pipelineID)
			if !errors.Is(err, errInjected) || run == nil {
				t.Fatalf("run %+v, error %v, want the injected one", run, err)
			}
			records, err := real.ListNodeRunsByRun(run.ID)
			if err != nil {
				t.Fatal(err)
			}
			var record models.RunStatus
			if len(records) > 0 {
				record = records[0].Status
			}
			attempts, err := real.ListExecutionAttemptsByRun(run.ID)
			if err != nil {
				t.Fatal(err)
			}
			var attempt models.AttemptStatus
			for _, a := range attempts {
				if a.NodeID == "source" {
					attempt = a.Status
				}
			}
			if record != want.record || attempt != want.attempt {
				t.Errorf("the record is %q and the attempt %q, want %q and %q", record, attempt, want.record, want.attempt)
			}
		})
	}
}

// The same goes for a run and the event about its state, whoever stores them.
func TestARunAndItsEventAreStoredTogether(t *testing.T) {
	missingFile := func(t *testing.T, real *store.SQLiteStore, id string) {
		pipeline, err := real.GetPipeline(id)
		if err != nil {
			t.Fatal(err)
		}
		pipeline.Nodes[0].Config["path"] = filepath.Join(t.TempDir(), "missing.csv")
		if err := real.UpdatePipeline(pipeline); err != nil {
			t.Fatal(err)
		}
	}
	unmetDependency := func(t *testing.T, real *store.SQLiteStore, id string) {
		pipeline, err := real.GetPipeline(id)
		if err != nil {
			t.Fatal(err)
		}
		pipeline.DependencyRules = []models.DependencyRule{{PipelineID: "none", Mode: models.DepModeGate}}
		if err := real.UpdatePipeline(pipeline); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		event  models.RunEventType
		before func(*testing.T, *store.SQLiteStore, string)
		want   []models.RunStatus
	}{
		"start":   {models.RunEventCreated, nil, nil},
		"blocked": {models.RunEventCreated, unmetDependency, nil},
		"success": {models.RunEventTerminal, nil, []models.RunStatus{models.RunStatusRunning}},
		"failure": {models.RunEventTerminal, missingFile, []models.RunStatus{models.RunStatusRunning}},
	} {
		t.Run(name, func(t *testing.T) {
			eng, fault, real, id := newFaultTestEngine(t)
			if c.before != nil {
				c.before(t, real, id)
			}
			fault.failAppendEventType = c.event
			if _, err := eng.RunPipeline(id); !errors.Is(err, errInjected) {
				t.Fatalf("error %v, want the injected one", err)
			}
			runs, err := real.ListRunsByPipeline(id, 10)
			if err != nil {
				t.Fatal(err)
			}
			var got []models.RunStatus
			for _, run := range runs {
				got = append(got, run.Status)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("stored %v, want %v", got, c.want)
			}
		})
	}

	// A run that the engine itself puts in another state.
	wait := &WaitParkError{NodeID: "source", Condition: waitCondition{Type: "time"}, Deadline: noDeadline}
	for name, c := range map[string]struct {
		event  models.RunEventType
		nodeID string
		want   models.RunStatus
		reason string // that the event gives
		do     func(*Engine, *models.Run, *models.Pipeline) error
	}{
		"not accepted": {models.RunEventTerminal, "", models.RunStatusFailed, "no", func(e *Engine, r *models.Run, _ *models.Pipeline) error {
			_, err := e.failAcceptedRun(r, errors.New("no"))
			return err
		}},
		"parked": {models.RunEventParked, "source", models.RunStatusWaiting, "waiting on time", func(e *Engine, r *models.Run, p *models.Pipeline) error {
			return e.parkBeforeDispatch(r, p, wait)
		}},
		"cancelled": {models.RunEventCancelled, "", models.RunStatusCancelled, "cancelled by user", func(e *Engine, r *models.Run, p *models.Pipeline) error {
			e.active[r.ID] = &Runner{pipe: p}
			defer delete(e.active, r.ID)
			e.cancelLocalRun(r.ID)
			return nil // its Runner stores the state too, so an error is only logged
		}},
		"recovered": {models.RunEventTerminal, "", models.RunStatusSuccess, "", func(e *Engine, r *models.Run, _ *models.Pipeline) error {
			_, err := e.finalizeRecoveredRun(r, models.RunStatusSuccess, "")
			return err
		}},
		"not recovered": {models.RunEventRecoveryFailed, "", models.RunStatusFailed, "recovery: test", func(e *Engine, r *models.Run, _ *models.Pipeline) error {
			_, err := e.markRecoveryFailed(r, "test")
			return err
		}},
		"cancelled in recovery": {models.RunEventCancelled, "", models.RunStatusCancelled, "recovery: cancellation was requested before the owning process died (test)", func(e *Engine, r *models.Run, _ *models.Pipeline) error {
			r.CancelRequested = true
			_, err := e.markRecoveryFailed(r, "test")
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			eng, fault, real, id := newFaultTestEngine(t)
			pipeline, err := real.GetPipeline(id)
			if err != nil {
				t.Fatal(err)
			}
			for _, fails := range []bool{true, false} {
				now := time.Now().UTC()
				run := &models.Run{ID: fmt.Sprintf("run-%v", fails), PipelineID: id, Status: models.RunStatusRunning, StartedAt: &now}
				if err := real.CreateRun(run); err != nil {
					t.Fatal(err)
				}
				fault.failAppendEventType = ""
				want := c.want
				if fails {
					fault.failAppendEventType, want = c.event, models.RunStatusRunning
				}
				if err := c.do(eng, run, pipeline); name != "cancelled" && fails != errors.Is(err, errInjected) {
					t.Fatalf("event fails: %v: error %v", fails, err)
				}
				got, err := real.GetRun(run.ID)
				if err != nil {
					t.Fatal(err)
				}
				if got.Status != want {
					t.Errorf("event fails: %v: stored as %s, want %s", fails, got.Status, want)
				}
				events, err := real.ListEventsByRun(run.ID)
				if err != nil {
					t.Fatal(err)
				}
				if told := slices.ContainsFunc(events, func(e models.RunEvent) bool {
					return e.EventType == c.event && e.NodeID == c.nodeID && e.Payload.Status == c.want && e.Payload.Error == c.reason
				}); told == fails {
					t.Errorf("event fails: %v: the events are %+v", fails, events)
				}
			}
		})
	}
}

func TestRunnerSurfacesCreateNodeRunFailure(t *testing.T) {
	eng, fault, real, pipelineID := newFaultTestEngine(t)
	fault.failCreateNodeRun = true

	run, err := eng.RunPipeline(pipelineID)
	if err == nil {
		t.Fatal("RunPipeline returned nil error despite injected CreateNodeRun failure — the store error was silently swallowed")
	}
	if !strings.Contains(err.Error(), "persist node attempt") || !errors.Is(err, errInjected) {
		t.Fatalf("error = %v, want it to wrap the injected CreateNodeRun failure with a \"persist node attempt\" message", err)
	}
	if run == nil || run.Status != models.RunStatusFailed {
		t.Fatalf("run = %+v, want status failed", run)
	}
	nodeRuns, listErr := real.ListNodeRunsByRun(run.ID)
	if listErr != nil {
		t.Fatal(listErr)
	}
	// No durable attempt record could be written, so no external side effect
	// (runNodeLogic) should have been considered dispatched — proven here by
	// there being no node_runs row at all, not a row claiming some status.
	if len(nodeRuns) != 0 {
		t.Fatalf("node_runs = %d, want 0 (CreateNodeRun never persisted, so no attempt should be considered dispatched)", len(nodeRuns))
	}
}

func TestRunnerSurfacesUpdateNodeRunFailureOnSuccessPath(t *testing.T) {
	eng, fault, real, pipelineID := newFaultTestEngine(t)
	fault.failUpdateNodeRun = true

	run, err := eng.RunPipeline(pipelineID)
	if err == nil {
		t.Fatal("RunPipeline returned nil error despite injected UpdateNodeRun failure — the store error was silently swallowed")
	}
	if !strings.Contains(err.Error(), "persist successful node attempt") || !errors.Is(err, errInjected) {
		t.Fatalf("error = %v, want it to wrap the injected UpdateNodeRun failure with a \"persist successful node attempt\" message", err)
	}
	if run == nil || run.Status != models.RunStatusFailed {
		t.Fatalf("run = %+v, want status failed", run)
	}
	nodeRuns, listErr := real.ListNodeRunsByRun(run.ID)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(nodeRuns) != 1 {
		t.Fatalf("node_runs = %d, want 1 (CreateNodeRun succeeded before the injected UpdateNodeRun failure)", len(nodeRuns))
	}
	// The node's actual work succeeded in-memory, but that success could
	// never be durably recorded. Before this fix, the error was discarded
	// and the run proceeded as if nothing happened — the row would be
	// silently left in a stale "running" state while the run itself moved
	// on. It must never read back as "success" here.
	if nodeRuns[0].Status == models.RunStatusSuccess {
		t.Fatal("node run status = success, but persistence of that success was injected to fail — this is exactly the silent-data-loss bug being fixed")
	}
}

func TestRunnerSurfacesSaveNodePreviewFailure(t *testing.T) {
	eng, fault, _, pipelineID := newFaultTestEngine(t)
	fault.failSaveNodePreview = true

	run, err := eng.RunPipeline(pipelineID)
	if err == nil {
		t.Fatal("RunPipeline returned nil error despite injected SaveNodePreview failure — the store error was silently swallowed")
	}
	if !strings.Contains(err.Error(), "persist node preview") || !errors.Is(err, errInjected) {
		t.Fatalf("error = %v, want it to wrap the injected SaveNodePreview failure with a \"persist node preview\" message", err)
	}
	if run == nil || run.Status != models.RunStatusFailed {
		t.Fatalf("run = %+v, want status failed", run)
	}
}

func TestRunnerSurfacesAddToDLQFailureAlongsideOriginalRunError(t *testing.T) {
	dir := t.TempDir()
	real, err := storetest.NewSQLiteStore(filepath.Join(dir, "dlq-fault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer real.Close()

	pipeline := &models.Pipeline{
		ID:   "dlq-fault-pipeline",
		Name: "DLQ fault pipeline",
		Nodes: []models.Node{{
			ID:     "source",
			Type:   models.NodeTypeSourceFile,
			Name:   "Source",
			Config: map[string]any{"path": filepath.Join(dir, "does-not-exist.csv"), "format": "csv"},
		}},
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	if err := real.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}

	// This node fails for a genuine reason (missing input file) — not an
	// injected store fault — so failRun's real-error path runs, and only
	// the DLQ write on top of it is injected to fail.
	fault := &faultInjectingStore{SQLiteStore: real, failAddToDLQ: true}
	eng := NewEngine(fault)
	// Same background-goroutine drain as newFaultTestEngine — see the
	// comment there.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := eng.Close(ctx); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})

	run, err := eng.RunPipeline(pipeline.ID)
	if err == nil {
		t.Fatal("RunPipeline returned nil error despite the node genuinely failing")
	}
	if !strings.Contains(err.Error(), "persist dlq entry") || !errors.Is(err, errInjected) {
		t.Fatalf("error = %v, want it to also wrap the injected AddToDLQ failure with a \"persist dlq entry\" message", err)
	}
	if !strings.Contains(err.Error(), "run failed") {
		t.Fatalf("error = %v, want the original node/run failure cause preserved alongside the DLQ failure, not replaced by it", err)
	}
	if run == nil || run.Status != models.RunStatusFailed {
		t.Fatalf("run = %+v, want status failed", run)
	}
	// The run's own terminal state was still durably persisted (UpdateRun
	// succeeded) even though the DLQ write failed — only the DLQ failure
	// is what additionally surfaces.
	persisted, getErr := real.GetRun(run.ID)
	if getErr != nil {
		t.Fatal(getErr)
	}
	if persisted.Status != models.RunStatusFailed {
		t.Fatalf("persisted run status = %s, want failed", persisted.Status)
	}
}
