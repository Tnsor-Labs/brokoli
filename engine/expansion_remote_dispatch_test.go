package engine

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// fakeInstanceJobQueue simulates a remote worker for
// dispatchWorkOrder tests: Enqueue starts a goroutine that,
// after a short delay, settles the job's execution attempt exactly the way
// a real worker plus the enterprise instance-result endpoint would (write
// the result through ArtifactStore, then CompleteAttempt/FailAttempt using
// the fencing generation the job already carries) — proving the
// dispatcher's own wait-and-fetch logic is correct without needing a real
// worker or the enterprise repo to exist.
type fakeInstanceJobQueue struct {
	attempts  store.ExecutionAttemptStore
	artifacts ArtifactStore
	delay     time.Duration
	// respond is called with the enqueued job on the simulated worker's
	// goroutine; return failWith non-empty to simulate a failed instance
	// instead of a successful one. Nil respond means "never respond" —
	// simulating a worker that never reports back, for the timeout test.
	respond func(job extensions.RunJob) (columns []string, rows []common.DataRow, failWith string)
}

// throughJSON is what a queue between two processes does to a job.
func throughJSON(job extensions.RunJob) (sent extensions.RunJob, err error) {
	data, err := json.Marshal(job)
	if err != nil {
		return sent, err
	}
	return sent, json.Unmarshal(data, &sent)
}

func (f *fakeInstanceJobQueue) Enqueue(job extensions.RunJob) error {
	if f.respond == nil {
		return nil // simulated worker never reports back
	}
	job, err := throughJSON(job)
	if err != nil {
		return err
	}
	go func() {
		time.Sleep(f.delay)
		cols, rows, failWith := f.respond(job)
		if failWith != "" {
			_ = f.attempts.FailAttempt(job.RunID, job.NodeID, job.InstanceKey, job.Attempt, job.FencingGeneration, failWith)
			return
		}
		_ = f.artifacts.WriteArtifact(job.RunID, job.NodeID, job.InstanceKey, &common.DataSet{Columns: cols, Rows: rows})
		_ = f.attempts.CompleteAttempt(job.RunID, job.NodeID, job.InstanceKey, job.Attempt, job.FencingGeneration)
	}()
	return nil
}
func (f *fakeInstanceJobQueue) Dequeue() (extensions.RunJob, error) {
	return extensions.RunJob{}, extensions.ErrQueueClosed
}
func (f *fakeInstanceJobQueue) Ack(jobID string) error             { return nil }
func (f *fakeInstanceJobQueue) Fail(jobID string, err error) error { return nil }
func (f *fakeInstanceJobQueue) Len() int                           { return 0 }
func (f *fakeInstanceJobQueue) Close() error                       { return nil }

// remoteDispatchTestPipeline is a one-item expansion pipeline — the
// smallest shape that exercises dispatchWorkOrder without
// the local-vs-remote branch mattering for anything other than execution
// itself.
func remoteDispatchTestPipeline(id string) *models.Pipeline {
	now := time.Now().UTC()
	return &models.Pipeline{
		ID: id, Name: id, Enabled: true, CreatedAt: now, UpdatedAt: now,
		Nodes: []models.Node{
			{ID: "files", Type: models.NodeTypeSourceFile, Name: "Files", Config: map[string]any{"path": "", "format": "csv"}},
			{
				ID: "parse", Type: models.NodeTypeCode, Name: "Parse",
				Config: map[string]any{
					"script":    `output_data = {"columns": columns, "rows": rows}`,
					"expansion": map[string]any{"over": map[string]any{"file": "files"}},
					"timeout":   float64(5),
				},
			},
		},
		Edges: []models.Edge{{From: "files", To: "parse"}},
	}
}

func TestPipeline_ExpandRemoteDispatch_Succeeds(t *testing.T) {
	realStore := newExpansionTestStore(t, "expand-remote-ok")
	real := realStore.(*store.SQLiteStore)

	dir := t.TempDir()
	filesCSV := writeCSV(t, dir, "files.csv", "path\na.csv\n")
	pipeline := remoteDispatchTestPipeline("expand-remote-ok-pipeline")
	pipeline.Nodes[0].Config["path"] = filesCSV
	pipeline.Nodes[1].Config["timeout"] = 3600.0
	if err := real.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}

	eng := drainEngineOnCleanup(t, NewEngine(real))
	eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(dir, "artifacts"))
	eng.InstanceJobQueue = &fakeInstanceJobQueue{
		attempts: real, artifacts: eng.ArtifactStore, delay: 50 * time.Millisecond,
		respond: func(job extensions.RunJob) ([]string, []common.DataRow, string) {
			if job.WorkOrder == nil {
				t.Errorf("enqueued job has no WorkOrder — remote dispatch must populate it")
			} else if job.WorkOrder.NodeType != "code" {
				t.Errorf("WorkOrder.NodeType = %q, want code", job.WorkOrder.NodeType)
			}
			// The lease is short and renewed. One for the whole hour would keep
			// the item from being taken over if this server died.
			if a, err := real.GetExecutionAttempt(job.RunID, job.NodeID, job.InstanceKey, job.Attempt); err != nil || time.Until(*a.LeaseExpiresAt) > store.DefaultLeaseDuration {
				t.Errorf("lease of %+v, %v", a, err)
			}
			return []string{"path", "from"}, []common.DataRow{{"path": "a.csv", "from": "remote-worker"}}, ""
		},
	}

	run, err := eng.RunPipeline(pipeline.ID)
	if err != nil {
		t.Fatalf("RunPipeline: %v", err)
	}
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run status = %s, want success", run.Status)
	}

	attempt, err := real.GetExecutionAttempt(run.ID, "parse", "idx:0", 0)
	if err != nil {
		t.Fatalf("GetExecutionAttempt: %v", err)
	}
	if attempt.Status != models.AttemptStatusCompleted {
		t.Errorf("attempt status = %s, want completed", attempt.Status)
	}
	if attempt.ClaimedBy == "" {
		t.Error("attempt claimed_by is empty, want the dispatching engine's instance ID")
	}

	ds, err := eng.ArtifactStore.ReadArtifact(run.ID, "parse", "idx:0")
	if err != nil {
		t.Fatalf("ReadArtifact: %v", err)
	}
	if len(ds.Rows) != 1 || ds.Rows[0]["from"] != "remote-worker" {
		t.Errorf("artifact rows = %v, want one row from=remote-worker (the fake worker's own result)", ds.Rows)
	}
}

func TestPipeline_ExpandRemoteDispatchCarriesRequiredCapabilities(t *testing.T) {
	realStore := newExpansionTestStore(t, "expand-remote-capabilities")
	real := realStore.(*store.SQLiteStore)
	dir := t.TempDir()
	pipeline := remoteDispatchTestPipeline("expand-remote-capabilities-pipeline")
	pipeline.Nodes[0].Config["path"] = writeCSV(t, dir, "files.csv", "path\na.csv\n")
	if err := real.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}

	eng := drainEngineOnCleanup(t, NewEngine(real))
	eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(dir, "artifacts"))
	eng.InstanceJobQueue = &fakeInstanceJobQueue{
		attempts: real, artifacts: eng.ArtifactStore, delay: 10 * time.Millisecond,
		respond: func(job extensions.RunJob) ([]string, []common.DataRow, string) {
			if len(job.RequiredCapabilities) != 2 || job.RequiredCapabilities[0] != "gpu" || job.RequiredCapabilities[1] != "linux" {
				t.Errorf("required capabilities = %v, want [gpu linux]", job.RequiredCapabilities)
			}
			return []string{"path"}, []common.DataRow{{"path": "a.csv"}}, ""
		},
	}

	runID, err := eng.RunPipelineAsyncLocalWithCapabilities(pipeline.ID, []string{"gpu", "linux"})
	if err != nil {
		t.Fatalf("RunPipelineAsyncLocalWithCapabilities: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		run, getErr := real.GetRun(runID)
		if getErr == nil && run.Status == models.RunStatusSuccess {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	run, err := real.GetRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	t.Fatalf("run status = %s, want success", run.Status)
}

func TestPipeline_ExpandRemoteDispatch_WorkerFailureFailsTheRun(t *testing.T) {
	realStore := newExpansionTestStore(t, "expand-remote-fail")
	real := realStore.(*store.SQLiteStore)

	dir := t.TempDir()
	filesCSV := writeCSV(t, dir, "files.csv", "path\na.csv\n")
	pipeline := remoteDispatchTestPipeline("expand-remote-fail-pipeline")
	pipeline.Nodes[0].Config["path"] = filesCSV
	if err := real.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}

	eng := drainEngineOnCleanup(t, NewEngine(real))
	eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(dir, "artifacts"))
	eng.InstanceJobQueue = &fakeInstanceJobQueue{
		attempts: real, artifacts: eng.ArtifactStore, delay: 50 * time.Millisecond,
		respond: func(job extensions.RunJob) ([]string, []common.DataRow, string) {
			return nil, nil, "simulated worker script failure"
		},
	}

	run, err := eng.RunPipeline(pipeline.ID)
	if err == nil {
		t.Fatal("expected RunPipeline to fail when the remote worker reports failure")
	}
	if run == nil || run.Status != models.RunStatusFailed {
		t.Fatalf("expected a failed run, got %+v", run)
	}

	attempt, aerr := real.GetExecutionAttempt(run.ID, "parse", "idx:0", 0)
	if aerr != nil {
		t.Fatalf("GetExecutionAttempt: %v", aerr)
	}
	if attempt.Status != models.AttemptStatusFailed || attempt.Error != "simulated worker script failure" {
		t.Errorf("attempt = %+v, want status=failed error=\"simulated worker script failure\"", attempt)
	}
}

// TestPipeline_ExpandRemoteDispatch_CancellationSettlesAsFailed exercises
// dispatchWorkOrder's waitCtx.Done() branch via
// cancellation rather than its own timeoutSec+remoteInstanceDispatchMargin
// deadline elapsing. Both share one code path (the select's <-waitCtx.Done()
// case), but the pure-timeout half of that path is not reachable through
// RunPipeline today: an expansion item's own timeoutSec and the enclosing
// node's outer per-attempt timeout (engine/runner.go's executeNode,
// node.Config["timeout"]) read the SAME config field, and the outer one
// carries no margin — so it always elapses strictly before this function's
// own (timeoutSec + remoteInstanceDispatchMargin) deadline could, and
// executeNode's own timeout fires the node's failure first. That coupling
// predates this change and is out of scope to fix here; cancellation is
// the genuinely reachable trigger for this branch, and proves the same
// fencing-checked settlement behavior the pure-timeout case would.
func TestPipeline_ExpandRemoteDispatch_CancellationSettlesAsFailed(t *testing.T) {
	realStore := newExpansionTestStore(t, "expand-remote-cancel")
	real := realStore.(*store.SQLiteStore)

	dir := t.TempDir()
	filesCSV := writeCSV(t, dir, "files.csv", "path\na.csv\n")
	pipeline := remoteDispatchTestPipeline("expand-remote-cancel-pipeline")
	pipeline.Nodes[0].Config["path"] = filesCSV
	if err := real.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}

	eng := drainEngineOnCleanup(t, NewEngine(real))
	eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(dir, "artifacts"))
	eng.InstanceJobQueue = &fakeInstanceJobQueue{respond: nil} // never responds

	type outcome struct {
		run *models.Run
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		run, err := eng.RunPipeline(pipeline.ID)
		done <- outcome{run, err}
	}()

	// Poll for the run row to exist, then cancel it — RunPipeline only
	// registers the run as active (what CancelRun looks up) after it
	// starts, so there is no run ID to cancel until then.
	var runID string
	deadline := time.Now().Add(5 * time.Second)
	for runID == "" && time.Now().Before(deadline) {
		runs, err := real.ListRunsByPipeline(pipeline.ID, 1)
		if err == nil && len(runs) == 1 {
			runID = runs[0].ID
		}
		time.Sleep(20 * time.Millisecond)
	}
	if runID == "" {
		t.Fatal("run never appeared to cancel")
	}
	// Poll for the instance's own attempt to reach Started (claimed and
	// acked — see runMappedItem) rather than guessing at a fixed
	// sleep: cancelling before dispatchWorkOrder has even
	// claimed the attempt means this function's own cancellation handling
	// is never reached at all (some earlier point in the call stack notices
	// r.ctx first instead), leaving the attempt claimed-but-never-settled —
	// a real race this test hit under load before this fix, not a
	// pre-existing/unrelated flake.
	attemptDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(attemptDeadline) {
		attempt, err := real.GetExecutionAttempt(runID, "parse", "idx:0", 0)
		if err == nil && attempt.Status == models.AttemptStatusStarted {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := eng.CancelRun(runID); err != nil {
		t.Fatalf("CancelRun: %v", err)
	}

	select {
	case out := <-done:
		if out.err == nil {
			t.Fatal("expected RunPipeline to fail when cancelled while waiting for a remote instance")
		}
		// CancelRun's own status write and the run's own failure path
		// (triggered by the same cancellation, via this function's
		// "pipeline cancelled" error) race independently of anything this
		// test is exercising — pre-existing, unrelated engine plumbing.
		// Either terminal outcome proves what matters here: the run does
		// not hang, and (checked below) the instance's attempt gets
		// settled rather than left dangling.
		if out.run == nil || (out.run.Status != models.RunStatusCancelled && out.run.Status != models.RunStatusFailed) {
			t.Fatalf("expected a cancelled or failed run, got %+v", out.run)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunPipeline did not return after cancellation")
	}

	// executeNode's own outer select (engine/runner.go) races its
	// attemptCtx.Done() case against the goroutine actually running
	// runNodeLogic — pre-existing behavior, not something this change
	// alters. On cancellation that outer select can return "pipeline
	// cancelled" for the node before the inner goroutine (still inside
	// dispatchWorkOrder) reaches its own waitCtx.Done()
	// case and calls FailAttempt — so settlement here is eventually
	// consistent with the run's own reported failure, not synchronous
	// with it. Poll instead of asserting immediately, and do so before
	// t.Cleanup closes the store out from under that still-running
	// goroutine.
	settleDeadline := time.Now().Add(5 * time.Second)
	var attempt *models.ExecutionAttempt
	for time.Now().Before(settleDeadline) {
		a, aerr := real.GetExecutionAttempt(runID, "parse", "idx:0", 0)
		if aerr != nil {
			t.Fatalf("GetExecutionAttempt: %v", aerr)
		}
		attempt = a
		if attempt.Status == models.AttemptStatusFailed || attempt.Status == models.AttemptStatusCompleted {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if attempt.Status != models.AttemptStatusFailed {
		t.Errorf("attempt status = %s, want failed (settled by the dispatcher's own cancellation handling)", attempt.Status)
	}
}

// TestPipeline_ExpandRemoteDispatch_InstancesDispatchConcurrently proves
// runCodeExpansion's remote-dispatch branch actually fans out concurrently
// instead of the sequential-per-item behavior this replaced (found live in
// a real Kubernetes deployment: 30 items × ~1.5s of real work each, 6 idle
// worker pods, zero timestamp overlap between any two instances — worker
// count bought nothing). 8 items, each simulated worker taking 300ms to
// respond: fully sequential would take >=2.4s; concurrent (bounded by
// maxConcurrentRemoteExpansionDispatch, comfortably above 8) should take
// close to one item's own delay, not eight of them stacked.
func TestPipeline_ExpandRemoteDispatch_InstancesDispatchConcurrently(t *testing.T) {
	realStore := newExpansionTestStore(t, "expand-remote-concurrent")
	real := realStore.(*store.SQLiteStore)

	dir := t.TempDir()
	const itemCount = 8
	var csv strings.Builder
	csv.WriteString("path\n")
	for i := range itemCount {
		csv.WriteString(fmt.Sprintf("f%d.csv\n", i))
	}
	filesCSV := writeCSV(t, dir, "files.csv", csv.String())
	pipeline := remoteDispatchTestPipeline("expand-remote-concurrent-pipeline")
	pipeline.Nodes[0].Config["path"] = filesCSV
	if err := real.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}

	eng := drainEngineOnCleanup(t, NewEngine(real))
	eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(dir, "artifacts"))
	const perItemDelay = 300 * time.Millisecond
	var mu sync.Mutex
	var maxInFlight, inFlight int
	// delay is 0 on the queue itself — the simulated per-item work
	// (including its "worker taking time" sleep) all happens inside
	// respond, so the in-flight counter below spans the FULL simulated
	// remote-execution window, not just the near-instant work after it.
	eng.InstanceJobQueue = &fakeInstanceJobQueue{
		attempts: real, artifacts: eng.ArtifactStore, delay: 0,
		respond: func(job extensions.RunJob) ([]string, []common.DataRow, string) {
			mu.Lock()
			inFlight++
			if inFlight > maxInFlight {
				maxInFlight = inFlight
			}
			mu.Unlock()
			time.Sleep(perItemDelay)
			mu.Lock()
			inFlight--
			mu.Unlock()
			return job.WorkOrder.ItemColumns, []common.DataRow{common.DataRow(job.WorkOrder.ItemRow)}, ""
		},
	}

	start := time.Now()
	run, err := eng.RunPipeline(pipeline.ID)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("RunPipeline: %v", err)
	}
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run status = %s, want success", run.Status)
	}

	// respond's own delay simulation runs on a goroutine per Enqueue call,
	// racing the dispatcher's own poll loop reading inFlight concurrently
	// with other Enqueue goroutines mutating it — mu protects exactly that.
	mu.Lock()
	observedMaxInFlight := maxInFlight
	mu.Unlock()
	// maxInFlight is the direct evidence: if dispatch were sequential it
	// could never exceed 1, whatever the machine's speed.
	if observedMaxInFlight < 2 {
		t.Errorf("max concurrent in-flight instances = %d, want >1 — dispatch is still sequential", observedMaxInFlight)
	}

	// Wall clock is a backstop, not the proof, and it needs real slack:
	// the measurement spans the whole run — store writes, the
	// dispatcher's poll loop, engine setup — not just the simulated item
	// delays. This failed in CI at 2.74s against a 2.4s bound while
	// reporting all 8 items concurrently in flight, i.e. the thing it
	// exists to catch was working and a loaded runner tripped it anyway.
	// A genuine regression to sequential dispatch would take at least
	// the full serial time on top of that overhead, so compare against
	// double the serial bound and let maxInFlight carry the real
	// assertion.
	if elapsed >= 2*itemCount*perItemDelay {
		t.Errorf("elapsed = %s, want well under %s (%d items x %s, doubled for fixed overhead) — dispatch does not appear concurrent",
			elapsed, 2*itemCount*perItemDelay, itemCount, perItemDelay)
	}
	t.Logf("%d items, %s each, ran in %s (max %d concurrent)", itemCount, perItemDelay, elapsed, observedMaxInFlight)
}

// The poll interval exists to bound user-facing latency after a worker
// finishes (see its own doc comment), and a fixed tick spent that budget
// on every instance whether or not a result had landed. Backing off from
// a short first check keeps the ceiling for genuinely slow instances
// while making a fast one fast.
func TestRemoteInstancePollBacksOffFromAShortFirstCheck(t *testing.T) {
	if remoteInstanceInitialPollInterval >= remoteInstanceStatusPollInterval {
		t.Fatalf("initial interval %v must start below the ceiling %v, or there is no back-off",
			remoteInstanceInitialPollInterval, remoteInstanceStatusPollInterval)
	}

	// The doubling reaches the ceiling rather than overshooting it or
	// stalling below it -- the steady-state cadence must be exactly the
	// interval the ceiling was chosen for.
	interval := remoteInstanceInitialPollInterval
	for i := 0; i < 64 && interval < remoteInstanceStatusPollInterval; i++ {
		interval *= 2
		if interval > remoteInstanceStatusPollInterval {
			interval = remoteInstanceStatusPollInterval
		}
	}
	if interval != remoteInstanceStatusPollInterval {
		t.Errorf("back-off settled at %v, want the ceiling %v", interval, remoteInstanceStatusPollInterval)
	}
}

// The latency this removes, measured rather than asserted in prose: a
// worker that settles almost immediately must be noticed in well under
// the old fixed tick.
func TestRemoteInstanceDispatchNoticesAFastWorkerQuickly(t *testing.T) {
	realStore := newExpansionTestStore(t, "fast-notice")
	real := realStore.(*store.SQLiteStore)

	dir := t.TempDir()
	filesCSV := writeCSV(t, dir, "files.csv", "path\na.csv\n")
	pipeline := remoteDispatchTestPipeline("fast-notice-pipeline")
	pipeline.Nodes[0].Config["path"] = filesCSV
	if err := real.CreatePipeline(pipeline); err != nil {
		t.Fatal(err)
	}

	eng := drainEngineOnCleanup(t, NewEngine(real))
	eng.ArtifactStore = NewLocalDiskArtifactStore(filepath.Join(dir, "artifacts"))
	eng.InstanceJobQueue = &fakeInstanceJobQueue{
		attempts: real, artifacts: eng.ArtifactStore, delay: time.Millisecond,
		respond: func(job extensions.RunJob) ([]string, []common.DataRow, string) {
			return []string{"path", "from"}, []common.DataRow{{"path": "a.csv", "from": "remote-worker"}}, ""
		},
	}

	// With a fixed tick every run takes at least one full interval. A busy
	// machine makes some runs that slow too, but not all of them, so the
	// fastest of a few tells the two apart.
	fastest := time.Duration(math.MaxInt64)
	for range 5 {
		start := time.Now()
		if _, err := eng.RunPipeline(pipeline.ID); err != nil {
			t.Fatalf("RunPipeline: %v", err)
		}
		fastest = min(fastest, time.Since(start))
		if fastest < remoteInstanceStatusPollInterval {
			return
		}
	}
	t.Errorf("a worker settling in ~1ms took %v to be noticed at best; the old fixed %v floor appears to still apply",
		fastest, remoteInstanceStatusPollInterval)
}
