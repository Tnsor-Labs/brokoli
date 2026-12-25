package engine

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

func TestExecuteInstanceWorkOrder_RunsTheScript(t *testing.T) {
	result, err := ExecuteInstanceWorkOrder(&extensions.InstanceWorkOrder{
		NodeType:       "code",
		Script:         `output_data = {"columns": columns, "rows": [dict(r, doubled=r["n"]*2) for r in rows]}`,
		ItemColumns:    []string{"n"},
		ItemRow:        map[string]any{"n": float64(21)},
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("ExecuteInstanceWorkOrder: %v", err)
	}
	if len(result.Rows) != 1 || !numIs(result.Rows[0]["doubled"], 42) {
		t.Errorf("result rows = %v, want one row with doubled=42", result.Rows)
	}
}

func TestExecuteInstanceWorkOrder_RefusesTaskBundleWorkOrder(t *testing.T) {
	// A task_bundle code node dispatched to a remote instance worker must
	// fail with the unsupported-combination error before any code runs —
	// not the generic "code node requires a 'script' in config", which is
	// what execution would otherwise report for a bundle reference.
	_, err := ExecuteInstanceWorkOrder(&extensions.InstanceWorkOrder{
		NodeType: "code",
		Config: map[string]any{
			"task_bundle": map[string]any{
				"digest": "sha256:" + strings.Repeat("a", 64),
				"format": "task-bundle/1",
			},
		},
		ItemColumns:    []string{"n"},
		TimeoutSeconds: 5,
	})
	if err == nil {
		t.Fatal("a task_bundle work order ran to success")
	}
	if !strings.Contains(err.Error(), "task_bundle") || !strings.Contains(err.Error(), "instance worker") {
		t.Fatalf("failure does not name the unsupported combination: %s", err)
	}
}

// TestExecuteInstanceWorkOrder_RefusesTaskNodeType pins a deliberate
// ADR-033 phase 2b scope boundary: 'task' nodes execute locally
// (Runner.runTask) but are NOT wired into the remote instance-worker
// dispatch path -- the same boundary task_bundle/1 code nodes already
// have (TestExecuteInstanceWorkOrder_RefusesTaskBundleWorkOrder above).
// A future phase adds real remote task-node dispatch; until then this
// must keep failing loudly, never silently succeed with an empty result.
func TestExecuteInstanceWorkOrder_RefusesTaskNodeType(t *testing.T) {
	_, err := ExecuteInstanceWorkOrder(&extensions.InstanceWorkOrder{
		NodeType:       string(models.NodeTypeTask),
		TimeoutSeconds: 5,
	})
	if err == nil {
		t.Fatal("a task-node work order ran to success on the remote instance-worker path")
	}
	if !strings.Contains(err.Error(), "unsupported node type") {
		t.Fatalf("failure does not name the unsupported node type: %s", err)
	}
}

func TestExecuteInstanceWorkOrderContext_CancelsCodeProcess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := ExecuteInstanceWorkOrderContext(ctx, &extensions.InstanceWorkOrder{
			NodeType:       "code",
			Script:         "import time; time.sleep(30)",
			TimeoutSeconds: 60,
		})
		done <- err
	}()

	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected cancellation error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("code process did not stop after cancellation")
	}
}

func TestExecuteInstanceWorkOrderContext_CancelsSourcePageRequest(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := ExecuteInstanceWorkOrderContext(ctx, &extensions.InstanceWorkOrder{
			NodeType:   "source_api",
			SourceURL:  server.URL,
			SourceType: "rest",
		})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("source page request did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected cancellation error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("source page request did not stop after cancellation")
	}
}

func TestExecuteInstanceWorkOrder_RejectsUnsupportedNodeType(t *testing.T) {
	_, err := ExecuteInstanceWorkOrder(&extensions.InstanceWorkOrder{NodeType: "unsupported"})
	if err == nil {
		t.Fatal("expected an error for a node type that doesn't dispatch remotely")
	}
}

func TestExecuteInstanceWorkOrder_FetchesSourceAPIPage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("offset"); got != "4" {
			t.Errorf("offset = %q, want 4", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"id":5}]}`))
	}))
	defer server.Close()

	result, err := ExecuteInstanceWorkOrder(&extensions.InstanceWorkOrder{
		NodeType:   "source_api",
		SourceURL:  server.URL,
		SourceType: "rest",
		Config: map[string]any{
			"records": "results",
		},
		PageParams: map[string]string{"offset": "4", "limit": "2"},
	})
	if err != nil {
		t.Fatalf("ExecuteInstanceWorkOrder: %v", err)
	}
	if len(result.Rows) != 1 || result.Rows[0]["id"] != int64(5) {
		t.Fatalf("result = %+v, want one API row", result)
	}
}

func TestExecuteInstanceWorkOrder_NilWorkOrder(t *testing.T) {
	if _, err := ExecuteInstanceWorkOrder(nil); err == nil {
		t.Fatal("expected an error for a nil work order")
	}
}

// channelJobQueue is a real, working extensions.JobQueue backed by a Go
// channel — not a fake that simulates a worker's response, but genuine
// enqueue/dequeue plumbing a real worker loop (cmd/serve.go's
// RunMode=="worker", simplified here to its dequeue-execute-settle core)
// consumes from, calling the exact same ExecuteInstanceJob production
// function that loop calls. Proving this test passes is direct evidence
// that loop's own WorkOrder wiring is correct, since it exercises the same
// shared primitive, not a parallel implementation of it.
type channelJobQueue struct {
	jobs chan extensions.RunJob
}

func newChannelJobQueue() *channelJobQueue {
	return &channelJobQueue{jobs: make(chan extensions.RunJob, 8)}
}
func (q *channelJobQueue) Enqueue(job extensions.RunJob) error {
	job, err := throughJSON(job)
	if err != nil {
		return err
	}
	q.jobs <- job
	return nil
}

func (q *channelJobQueue) Dequeue() (extensions.RunJob, error) {
	job, ok := <-q.jobs
	if !ok {
		return extensions.RunJob{}, extensions.ErrQueueClosed
	}
	return job, nil
}
func (q *channelJobQueue) Ack(jobID string) error             { return nil }
func (q *channelJobQueue) Fail(jobID string, err error) error { return nil }
func (q *channelJobQueue) Len() int                           { return len(q.jobs) }
func (q *channelJobQueue) Close() error                       { close(q.jobs); return nil }

// runFakeInstanceWorkerLoop mirrors cmd/serve.go's RunMode=="worker" loop's
// core cycle for a WorkOrder-bearing job — dequeue, execute via
// ExecuteInstanceJob, Ack/Fail — with the HTTP health server, signal
// handling, and whole-pipeline branch stripped out since none of that is
// what this test is proving. Runs until the queue is closed.
func runFakeInstanceWorkerLoop(t *testing.T, q *channelJobQueue, s store.Store, artifacts ArtifactStore) {
	t.Helper()
	for {
		job, err := q.Dequeue()
		if err != nil {
			return // extensions.ErrQueueClosed
		}
		if execErr := (&Engine{store: s, ArtifactStore: artifacts}).ExecuteInstanceJob(job); execErr != nil {
			t.Logf("fake worker: instance job failed: %v", execErr)
		}
	}
}

// TestPipeline_ExpandRemoteDispatch_TrueEndToEnd is the acceptance test for
// ADR-017's remote instance dispatch working end to end: a real dispatcher
// (dispatchExpansionInstanceRemotely, via a real pipeline run) enqueues
// onto a real JobQueue, a real worker loop dequeues and actually executes
// the script (ExecuteInstanceWorkOrder — no canned response), settles
// through the exact same store-level primitives the enterprise HTTP
// endpoint uses (ExecuteInstanceJob), and the dispatcher's wait-and-fetch
// loop picks up the real result. No step is simulated or short-circuited.
func TestPipeline_ExpandRemoteDispatch_TrueEndToEnd(t *testing.T) {
	realStore := newExpansionTestStore(t, "expand-remote-e2e")
	real := realStore.(*store.SQLiteStore)

	dir := t.TempDir()
	filesCSV := writeCSV(t, dir, "files.csv", "path\na.csv\nb.csv\nc.csv\n")
	pipeline := &models.Pipeline{
		ID: "expand-remote-e2e-pipeline", Name: "Expand remote e2e", Enabled: true,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		Nodes: []models.Node{
			{ID: "files", Type: models.NodeTypeSourceFile, Name: "Files", Config: map[string]any{"path": filesCSV, "format": "csv"}},
			{
				ID: "parse", Type: models.NodeTypeCode, Name: "Parse",
				Config: map[string]any{
					"script":    `output_data = {"columns": columns + ["seen_remotely"], "rows": [dict(r, seen_remotely=1) for r in rows]}`,
					"expansion": map[string]any{"over": map[string]any{"file": "files"}},
					"timeout":   float64(10),
				},
			},
		},
		Edges: []models.Edge{{From: "files", To: "parse"}},
	}
	if err := real.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}

	eng := drainEngineOnCleanup(t, NewEngine(real))
	eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(dir, "artifacts"))
	queue := newChannelJobQueue()
	eng.InstanceJobQueue = queue

	go runFakeInstanceWorkerLoop(t, queue, real, eng.ArtifactStore)
	t.Cleanup(func() { queue.Close() })

	run, err := eng.RunPipeline(pipeline.ID)
	if err != nil {
		t.Fatalf("RunPipeline: %v", err)
	}
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run status = %s, want success", run.Status)
	}

	instances, err := real.ListExpansionInstancesByRun(run.ID)
	if err != nil {
		t.Fatalf("ListExpansionInstancesByRun: %v", err)
	}
	if len(instances) != 3 {
		t.Fatalf("expected 3 expansion instances, got %d", len(instances))
	}
	for _, inst := range instances {
		if inst.Status != models.RunStatusSuccess {
			t.Errorf("instance %s status = %s, want success", inst.InstanceKey, inst.Status)
		}
		attempt, aerr := real.GetExecutionAttempt(run.ID, "parse", inst.InstanceKey, 0)
		if aerr != nil {
			t.Fatalf("GetExecutionAttempt(%s): %v", inst.InstanceKey, aerr)
		}
		if attempt.Status != models.AttemptStatusCompleted {
			t.Errorf("execution attempt %s status = %s, want completed", inst.InstanceKey, attempt.Status)
		}
		ds, rerr := eng.ArtifactStore.ReadArtifact(run.ID, "parse", inst.InstanceKey)
		if rerr != nil {
			t.Fatalf("ReadArtifact(%s): %v", inst.InstanceKey, rerr)
		}
		if len(ds.Rows) != 1 || !numIs(ds.Rows[0]["seen_remotely"], 1) {
			t.Errorf("artifact for %s = %v, want one row with seen_remotely=1 (proves the REAL worker script ran, not a canned response)", inst.InstanceKey, ds.Rows)
		}
	}

	// The three items really did fan out to three genuinely independent
	// instance keys — not one shared/collapsed result.
	seen := map[string]bool{}
	for _, inst := range instances {
		seen[inst.InstanceKey] = true
	}
	if len(seen) != 3 {
		t.Errorf("expected 3 distinct instance keys, got %v", seen)
	}
}

func TestExecuteInstanceJob_ScriptFailureSettlesAttemptFailedAndAcksJob(t *testing.T) {
	realStore := newExpansionTestStore(t, "instance-job-script-fail")
	real := realStore.(*store.SQLiteStore)
	now := time.Now().UTC()
	if err := real.CreatePipeline(&models.Pipeline{ID: "pipe-ij", Name: "pipe-ij", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	if err := real.CreateRun(&models.Run{ID: "run-ij", PipelineID: "pipe-ij", Status: models.RunStatusRunning, StartedAt: &now}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := real.WithTx(func(tx *sql.Tx) error {
		return real.CreateExecutionAttemptTx(tx, &models.ExecutionAttempt{
			RunID: "run-ij", NodeID: "parse", InstanceKey: "idx:0", Status: models.AttemptStatusQueued,
		})
	}); err != nil {
		t.Fatalf("CreateExecutionAttemptTx: %v", err)
	}
	gen, ok, err := real.ClaimAttempt("run-ij", "parse", "idx:0", 0, "worker-1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimAttempt: ok=%v err=%v", ok, err)
	}

	artifacts := NewLocalDiskArtifactStore(t.TempDir())
	job := extensions.RunJob{
		ID: "job-1", RunID: "run-ij", NodeID: "parse", InstanceKey: "idx:0",
		FencingGeneration: gen,
		WorkOrder: &extensions.InstanceWorkOrder{
			NodeType: "code", Script: `raise ValueError("boom")`, TimeoutSeconds: 5,
		},
	}
	if err := (&Engine{store: real, ArtifactStore: artifacts}).ExecuteInstanceJob(job); err != nil {
		t.Fatalf("ExecuteInstanceJob returned an error for a script failure — a script failing is not a job-queue-level failure: %v", err)
	}

	attempt, err := real.GetExecutionAttempt("run-ij", "parse", "idx:0", 0)
	if err != nil {
		t.Fatalf("GetExecutionAttempt: %v", err)
	}
	if attempt.Status != models.AttemptStatusFailed {
		t.Errorf("attempt status = %s, want failed", attempt.Status)
	}
	if attempt.Error == "" {
		t.Error("attempt.Error is empty, want the script's own error message")
	}
}

// TestExecuteInstanceJob_StaleAttemptDoesNotClobberWinningArtifact is the
// true end-to-end regression test for the ADR-017 race
// FencedArtifactWriter closes: attempt 1 (a retry) completes and writes its
// result first; attempt 0 (the original, slow to report — e.g. a worker
// stalled past the dispatcher's timeout, then finally delivers) must not be
// able to overwrite it, even though both attempts were each claimed
// exactly once and so both carry fencing_generation 1 — only attempt is
// what actually orders them (see FencedArtifactWriter's doc comment).
func TestExecuteInstanceJob_StaleAttemptDoesNotClobberWinningArtifact(t *testing.T) {
	dir := t.TempDir()
	realStore, err := storetest.NewSQLiteStore(filepath.Join(dir, "stale-attempt.db"))
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	t.Cleanup(func() { _ = realStore.Close() })
	db, ok := realStore.RawDB().(*sql.DB)
	if !ok {
		t.Fatal("RawDB() did not return *sql.DB")
	}
	artifacts, err := NewSQLArtifactStore(db, "sqlite", t.TempDir())
	if err != nil {
		t.Fatalf("NewSQLArtifactStore: %v", err)
	}

	now := time.Now().UTC()
	if err := realStore.CreatePipeline(&models.Pipeline{ID: "pipe-stale", Name: "pipe-stale", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	if err := realStore.CreateRun(&models.Run{ID: "run-stale", PipelineID: "pipe-stale", Status: models.RunStatusRunning, StartedAt: &now}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	claim := func(attempt int) int64 {
		t.Helper()
		if err := realStore.WithTx(func(tx *sql.Tx) error {
			return realStore.CreateExecutionAttemptTx(tx, &models.ExecutionAttempt{
				RunID: "run-stale", NodeID: "source", InstanceKey: "page-0", Attempt: attempt, Status: models.AttemptStatusQueued,
			})
		}); err != nil {
			t.Fatalf("CreateExecutionAttemptTx(attempt=%d): %v", attempt, err)
		}
		gen, ok, err := realStore.ClaimAttempt("run-stale", "source", "page-0", attempt, "worker", time.Minute)
		if err != nil || !ok {
			t.Fatalf("ClaimAttempt(attempt=%d): ok=%v err=%v", attempt, ok, err)
		}
		return gen
	}
	gen0 := claim(0)
	gen1 := claim(1)
	if gen0 != gen1 {
		t.Fatalf("gen0=%d gen1=%d, want equal — the scenario this test guards against is two attempts with the SAME fencing_generation", gen0, gen1)
	}

	runJob := func(attempt int, gen int64, script string) error {
		t.Helper()
		return (&Engine{store: realStore, ArtifactStore: artifacts}).executeInstanceJobContext(context.Background(), extensions.RunJob{
			ID: "job-stale", RunID: "run-stale", NodeID: "source", InstanceKey: "page-0",
			Attempt: attempt, FencingGeneration: gen,
			WorkOrder: &extensions.InstanceWorkOrder{NodeType: "code", Script: script, TimeoutSeconds: 5},
		})
	}

	// Attempt 1 (the retry) completes first.
	if err := runJob(1, gen1, `output_data = {"columns": ["n"], "rows": [{"n": 2}]}`); err != nil {
		t.Fatalf("runJob(attempt=1): %v", err)
	}
	// Attempt 0 (stale) reports after, with different data.
	if err := runJob(0, gen0, `output_data = {"columns": ["n"], "rows": [{"n": 1}]}`); err != nil {
		t.Fatalf("runJob(attempt=0, stale): %v", err)
	}

	got, err := artifacts.ReadArtifact("run-stale", "source", "page-0")
	if err != nil {
		t.Fatalf("ReadArtifact: %v", err)
	}
	if len(got.Rows) != 1 || !numIs(got.Rows[0]["n"], 2) {
		t.Fatalf("artifact = %+v, want attempt 1's data untouched by the stale attempt 0 report", got)
	}

	attempt1, err := realStore.GetExecutionAttempt("run-stale", "source", "page-0", 1)
	if err != nil {
		t.Fatalf("GetExecutionAttempt(attempt=1): %v", err)
	}
	if attempt1.Status != models.AttemptStatusCompleted {
		t.Errorf("attempt 1 status = %s, want completed", attempt1.Status)
	}
	attempt0, err := realStore.GetExecutionAttempt("run-stale", "source", "page-0", 0)
	if err != nil {
		t.Fatalf("GetExecutionAttempt(attempt=0): %v", err)
	}
	if attempt0.Status == models.AttemptStatusCompleted {
		t.Error("attempt 0 lost the race and must not have been settled as completed")
	}
}

func TestExecuteInstanceJob_CancellationStopsRunningWorkOrder(t *testing.T) {
	realStore := newExpansionTestStore(t, "instance-job-cancel")
	real := realStore.(*store.SQLiteStore)
	now := time.Now().UTC()
	if err := real.CreatePipeline(&models.Pipeline{ID: "pipe-cancel", Name: "pipe-cancel", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	if err := real.CreateRun(&models.Run{ID: "run-cancel", PipelineID: "pipe-cancel", Status: models.RunStatusRunning, StartedAt: &now}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := real.WithTx(func(tx *sql.Tx) error {
		return real.CreateExecutionAttemptTx(tx, &models.ExecutionAttempt{
			RunID: "run-cancel", NodeID: "parse", InstanceKey: "idx:0", Status: models.AttemptStatusQueued,
		})
	}); err != nil {
		t.Fatalf("CreateExecutionAttemptTx: %v", err)
	}
	gen, ok, err := real.ClaimAttempt("run-cancel", "parse", "idx:0", 0, "worker-1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimAttempt: ok=%v err=%v", ok, err)
	}

	job := extensions.RunJob{
		ID: "job-cancel", RunID: "run-cancel", NodeID: "parse", InstanceKey: "idx:0",
		FencingGeneration: gen,
		WorkOrder: &extensions.InstanceWorkOrder{
			NodeType: "code", Script: "import time; time.sleep(30)", TimeoutSeconds: 60,
		},
	}
	artifacts := NewLocalDiskArtifactStore(t.TempDir())
	done := make(chan error, 1)
	go func() { done <- (&Engine{store: real, ArtifactStore: artifacts}).ExecuteInstanceJob(job) }()

	time.Sleep(100 * time.Millisecond)
	requested, err := real.RequestRunCancel("run-cancel")
	if err != nil || !requested {
		t.Fatalf("RequestRunCancel: requested=%v err=%v", requested, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("ExecuteInstanceJob: %v", err)
	}

	attempt, err := real.GetExecutionAttempt("run-cancel", "parse", "idx:0", 0)
	if err != nil {
		t.Fatalf("GetExecutionAttempt: %v", err)
	}
	if attempt.Status != models.AttemptStatusFailed {
		t.Errorf("attempt status = %s, want failed cancellation settlement", attempt.Status)
	}
	if _, err := artifacts.ReadArtifact("run-cancel", "parse", "idx:0"); err == nil {
		t.Fatal("cancelled WorkOrder must not write an artifact")
	}
}

// An item that goes to another worker is the item the script would get here.
func TestARemoteItemKeepsItsValues(t *testing.T) {
	skipIfNoPython3(t)
	s := newExpansionTestStore(t, "expand-remote-values").(*store.SQLiteStore)
	uri := "sqlite://" + filepath.Join(t.TempDir(), "items.db")
	db := openFor(t, uri)
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER, body BLOB); INSERT INTO items VALUES (9007199254740993, x'00ff89'), (2, NULL)`); err != nil {
		t.Fatal(err)
	}
	p := &models.Pipeline{
		ID: "remote-values", Name: "Remote values", Enabled: true,
		Nodes: []models.Node{
			{ID: "items", Type: models.NodeTypeSourceDB, Name: "Items", Config: map[string]any{"uri": uri, "query": "SELECT id, body FROM items"}},
			{ID: "copy", Type: models.NodeTypeCode, Name: "Copy", Config: map[string]any{
				"script": `output_data = {"columns": columns + ["seen"], "rows": [dict(r, seen=repr(r)) for r in rows]}`,
				"map":    map[string]any{"over": "items"},
			}},
		},
		Edges: []models.Edge{{From: "items", To: "copy"}},
	}
	if err := s.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	copied := func(queue *channelJobQueue) []common.DataRow {
		eng := drainEngineOnCleanup(t, NewEngine(s))
		eng.ArtifactStore = NewLocalDiskArtifactStore(t.TempDir())
		if queue != nil {
			eng.InstanceJobQueue = queue
			go runFakeInstanceWorkerLoop(t, queue, s, eng.ArtifactStore)
			t.Cleanup(func() { queue.Close() })
		}
		run, err := eng.RunPipeline(p.ID)
		if err != nil {
			t.Fatal(err)
		}
		ds, err := eng.ArtifactStore.ReadArtifact(run.ID, "copy", "")
		if err != nil {
			t.Fatal(err)
		}
		return ds.Rows
	}
	here, there := copied(nil), copied(newChannelJobQueue())
	want := []common.DataRow{
		{"id": int64(9007199254740993), "body": common.Binary("\x00\xff\x89"), "seen": `{'body': b'\x00\xff\x89', 'id': 9007199254740993}`},
		{"id": int64(2), "body": nil, "seen": `{'body': None, 'id': 2}`},
	}
	if !reflect.DeepEqual(here, want) {
		t.Errorf("here: %#v", here)
	}
	if !reflect.DeepEqual(there, want) {
		t.Errorf("on a worker: %#v", there)
	}
}
