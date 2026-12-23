package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/datacap"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
	"github.com/Tnsor-Labs/brokoli/pkg/tracing"
	"github.com/Tnsor-Labs/brokoli/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// ErrInvalidQueuedRun identifies a malformed or orphaned queue delivery that
// cannot become valid through retry.
var ErrInvalidQueuedRun = errors.New("invalid queued run")

// ErrParameterResolution wraps a taskinterface.ResolveParameters failure
// (ADR-032 section 3 rule 4) so callers -- notably the HTTP layer -- can
// distinguish "the submitted run parameters are invalid" (client error) from
// other runPipelineAsync failures via errors.Is.
var ErrParameterResolution = errors.New("run parameter resolution failed")

// Engine manages pipeline execution and event broadcasting.
type Engine struct {
	store         store.Store
	eventCh       chan models.Event
	mu            sync.RWMutex
	active        map[string]*Runner
	maxConcurrent int
	runSem        chan struct{}
	VarStore      VariableStore       // for resolving ${var.key}
	ConnResolver  *ConnectionResolver // for resolving conn_id → URI
	// SecretStores resolves secret:// references (ADR-041); nil when the
	// store has no secret stores. The API uses it to test a store.
	SecretStores *SecretStoreResolver
	Executors    []extensions.NodeExecutor       // enterprise: K8s, Docker, etc.
	Notifier     extensions.NotificationProvider // enterprise: Slack, PagerDuty, etc.
	JobQueue     extensions.JobQueue             // nil = run in-process (default)

	// Lineage emits run lifecycle events to an OpenLineage-compatible
	// catalogue, with the datasets the run reads and writes.
	//
	// Nil is normal and means no emission. The community default is a
	// no-op, so this is called unconditionally where it is set and the
	// cost on a deployment without a catalogue is one nil check.
	Lineage extensions.OpenLineageEmitter

	// InstanceJobQueue (ADR-017, worker protocol v2 — proposed) opts a
	// node's dynamic-expansion instances into remote dispatch: instead of
	// executing an item in-process, the Runner enqueues a WorkOrder-bearing
	// extensions.RunJob and waits for a remote worker to complete it (see
	// that ADR's 2026-08-12 wait-and-fetch design). Deliberately a separate
	// field from JobQueue, not a reuse of it — a deployment already running
	// distributed whole-pipeline dispatch via JobQueue must not silently
	// start attempting instance-level remote dispatch the moment this
	// ships. Nil by default (the case everywhere today): every expansion
	// instance executes locally exactly as before, unconditionally.
	InstanceJobQueue extensions.JobQueue

	// CancelBroadcaster broadcasts cancellation requests for runs executing
	// in OTHER engine instances (see extensions.RunCancelBroadcaster). Nil
	// by default: a single-process deployment cancels every run locally and
	// needs no transport. When set, the process must also subscribe its
	// transport to deliver received run IDs to CancelRelayedRun.
	CancelBroadcaster extensions.RunCancelBroadcaster

	// ArtifactStore persists durable node-output artifacts so ResumeRun can
	// restore a skipped node's real prior output (Tnsor-Labs/brokoli#8).
	// Defaults to a LocalDiskArtifactStore rooted at BROKOLI_ARTIFACT_DIR
	// (or ./brokoli-artifacts); assign a different implementation the same
	// way VarStore/ConnResolver are overridden after NewEngine.
	ArtifactStore ArtifactStore
	// NativeADBCWorker runs source_db queries for connections pinned to a
	// native ADBC driver, each in an isolated child process. Nil refuses
	// those connections with an error saying so.
	NativeADBCWorker NativeADBCRunner
	// WaitInPlace makes a wait node whose condition is not met yet keep
	// checking it in this process, every poll interval until it is met,
	// the run is cancelled or the wait times out, instead of parking the
	// run. Parking needs a store that can hold the parked run and a
	// watcher that wakes it where the run's earlier outputs can be
	// restored; a process that executes runs for another process's store
	// may have neither. The cost is that the run keeps its slot while it
	// waits.
	WaitInPlace bool
	// WakeHandoff, when set, is offered every run the parked-wait watcher
	// wakes, after the run is claimed (waiting to running) and before this
	// process would execute it. Returning true means the hook has taken
	// the run -- typically handed it to whatever executes it, after
	// ParkBeforeDispatch had parked it -- and it does not run here. False
	// means not the hook's run: it continues here as usual. An error fails
	// the run, which would otherwise be left running with nothing
	// executing it.
	WakeHandoff func(run *models.Run) (handled bool, err error)

	// CallAuthorizer, when set, decides whether a `call` node may start a
	// child run of another pipeline (ADR-050 phase 3). Nil -- the community
	// default -- allows every call. The EE sets it to enforce the called
	// pipeline's workspace permissions, the check that would run in an API
	// handler for a top-level run but has no request to run in for a call.
	CallAuthorizer CallAuthorizer

	// PipelineApplier saves the pipelines a generator returns (ADR-050
	// phase 4). The server sets it; nil in a process that cannot save
	// pipelines, where an apply_pipelines node fails and says so.
	PipelineApplier PipelineApplier
	// inputRuns holds each generator to one run at a time among those a
	// change to its input starts.
	inputRuns coalescer

	// DataCapIssuer mints the data-plane capabilities a remotely
	// dispatched task presents to fetch input too large to inline
	// (ADR-033 section 6). The server sets it from its own root secret;
	// nil means this deployment issues none, and a dispatch that would
	// need one is refused by name rather than silently truncated.
	DataCapIssuer *datacap.Issuer
	// SpillThresholdBytes is the estimated encoded size at or above which a
	// node's output is written to ArtifactStore instead of being held in
	// memory for the rest of the run (Tnsor-Labs/brokoli#38). Defaults to
	// DefaultSpillThresholdBytes, overridable via BROKOLI_SPILL_THRESHOLD_BYTES
	// or by assigning after NewEngine. A negative value disables spilling
	// and restores the previous always-in-memory behaviour exactly.
	SpillThresholdBytes int64
	// StreamThresholdBytes is the encoded size at or above which ADR-019's
	// reference-passing paths engage — a code node's output file becomes a
	// blob reference instead of materializing, which is what lets the next
	// stream-capable node process it in bounded memory. Deliberately a
	// SEPARATE, much lower knob than SpillThresholdBytes: spilling parks an
	// already-materialized output (the memory was already paid, disk I/O
	// only buys back the steady state), while streaming prevents the
	// memory from ever being paid — measured live, this workload's NDJSON
	// encodes ~5-6x smaller than its map-row in-memory form, so a dataset
	// far below the spill threshold's 64 MiB is still worth streaming.
	// Defaults to DefaultStreamThresholdBytes, overridable via
	// BROKOLI_STREAM_THRESHOLD_BYTES or by assigning after NewEngine. A
	// negative value disables reference-passing entirely (every node takes
	// its pre-ADR-019 batch path).
	StreamThresholdBytes int64
	// PaginationCheckpointStore persists mid-pagination progress for
	// source_api nodes so a retry or resume can continue a large paginated
	// fetch instead of restarting it (Tnsor-Labs/brokoli#41 M2). Defaults to
	// a LocalDiskPaginationCheckpointStore rooted at
	// BROKOLI_PAGINATION_CHECKPOINT_DIR (or ./brokoli-pagination-checkpoints);
	// overridden the same way ArtifactStore is.
	PaginationCheckpointStore PaginationCheckpointStore

	// InstanceID identifies this engine process as a claimant when it wires
	// node execution through store.ExecutionAttemptStore's claim/lease/
	// fencing contract (Tnsor-Labs/brokoli#90 M3). It is not a leader or
	// worker-pool identity — just a stable value to pass as ClaimAttempt's
	// claimedBy for every attempt this process's Runners claim, so a lease
	// left behind by a dead process is visibly attributable on inspection.
	// Generated once per NewEngine call; never persisted or read back.
	InstanceID string

	// shutdown is closed by Close. Background goroutines the engine starts
	// after this point are refused, and run dispatch returns
	// ErrEngineClosed. bg counts every goroutine whose lifetime the engine
	// owns — run executors and trigger-mode fan-out — so Close can wait
	// for them instead of leaving them writing into stores and directories
	// that are being torn down (Tnsor-Labs/brokoli#94).
	shutdown  chan struct{}
	closeOnce sync.Once
	bg        sync.WaitGroup

	RunsTotal     int64
	RunsSucceeded int64
	RunsFailed    int64
	// RunsCancelled counts runs that ended because they were cancelled.
	// They were counted in RunsFailed, so cancelling raised the failure
	// metric.
	RunsCancelled int64

	// Startup-recovery counters (Tnsor-Labs/brokoli#9), incremented by
	// RecoverNonTerminalRuns via atomic.AddInt64 exactly like RunsTotal/
	// RunsSucceeded/RunsFailed above, and surfaced by
	// api.PrometheusHandler the same way those already are — recovery does
	// not get its own metrics type, it extends this engine-level counter
	// set, which is what the Prometheus handler already reads directly.
	//
	// RunsRecovered counts runs recovery determined a definite outcome for
	// (success or failed) from the event log, whether or not it also had to
	// reclaim an expired attempt lease along the way; RunsRecoveryFailed
	// counts only the subset with no recoverable path at all, forced to
	// models.RunStatusFailed for lack of any way to tell what the live
	// process would have persisted; AttemptsReclaimed counts
	// execution_attempts rows whose expired lease was settled via
	// FailAttempt.
	RunsRecovered      int64
	RunsRecoveryFailed int64
	// RunsRecoveryRequeued counts interrupted runs recovery put back on the
	// job queue instead of failing, because nothing with a durable record
	// could have written outside Brokoli (Tnsor-Labs/brokoli#289). Worth
	// watching separately from RunsRecovered: a rising count is eviction
	// pressure rather than a fault, but a run cycling through it repeatedly
	// is a run that cannot finish.
	RunsRecoveryRequeued int64

	// RecoveryTransitionGracePeriod is how long recovery treats a run's
	// recent activity as possibly-still-live before declaring it orphaned.
	// NewEngine sets it to defaultRecoveryTransitionGracePeriod; zero means
	// no grace at all, which is what a test asserting the "genuinely
	// orphaned, fail now" path wants.
	//
	// A field rather than a package variable so one test's override cannot
	// be observed by another engine in the same process, which is both a
	// correctness property and what lets tests that touch it run in
	// parallel (Tnsor-Labs/brokoli#264, #329).
	RecoveryTransitionGracePeriod time.Duration

	// RecoveryMinRunAge is how long a run is left alone after it starts,
	// before recovery will consider adopting it at all.
	//
	// RecoveryTransitionGracePeriod above protects a run by its most
	// recent EVENT, which is no protection during the window between a
	// run starting and its first event becoming durable. An executor in
	// another process (a remote pool worker, say) can be several hundred
	// milliseconds into a node before the server sees anything at all,
	// and recovery would read that as "never started" and hand the run to
	// somebody else, running it twice. NewEngine sets it to
	// defaultRecoveryMinRunAge; zero disables the guard, which is what a
	// test asserting the "genuinely orphaned, act now" path wants.
	RecoveryMinRunAge time.Duration

	// ExternalRunClaim, when set, lets an embedder answer the one question
	// recovery cannot answer from core's own tables: is this run owned by
	// an executor this process cannot see? See ExternalRunClaimFunc. Nil
	// in OSS, where the only executors are this process and the job queue,
	// so behaviour is unchanged.
	ExternalRunClaim  ExternalRunClaimFunc
	AttemptsReclaimed int64

	// The counters below fill the remaining metrics gaps named by
	// Tnsor-Labs/brokoli#11: event append/replay (Tnsor-Labs/brokoli#6) and
	// node-attempt/queue-depth (Tnsor-Labs/brokoli#7). They extend the same
	// atomic.AddInt64-updated-int64-field pattern already used above by
	// RunsTotal/RunsSucceeded/RunsFailed and the recovery counters — see
	// api.PrometheusHandler, which reads all of these directly at scrape
	// time exactly like it already does for RunsRecovered etc.
	//
	// EventsAppended/EventsAppendFailed count calls to AppendEvent from
	// Engine.appendEvent and Runner.appendEvent (the run/node lifecycle
	// event log write path). EventsReplayed counts individual events
	// consumed by ProjectRun's replay/projection logic (currently only
	// invoked by startup recovery — see recoverRun in recovery.go).
	EventsAppended     int64
	EventsAppendFailed int64
	EventsReplayed     int64

	// AttemptsStarted/AttemptsSucceeded/AttemptsFailed/AttemptsRetried
	// count node-level execution attempts — the CreateNodeRun/UpdateNodeRun
	// lifecycle in Runner.executeNode — mirroring RunsTotal/RunsSucceeded/
	// RunsFailed above but at node-attempt granularity. Updated via the
	// *runnerMetrics pointers handed to each Runner (see runnerMetrics
	// below); nil-safe, so a Runner constructed without one (e.g. DryRun)
	// simply skips these increments.
	AttemptsStarted   int64
	AttemptsSucceeded int64
	AttemptsFailed    int64
	AttemptsRetried   int64

	// RunsQueueWaiting is a gauge: the number of RunPipeline/
	// RunPipelineAsync/ExecuteQueuedRun callers currently blocked acquiring
	// a concurrency slot from runSem — i.e. dispatch backlog depth, not
	// currently exposed anywhere (brokoli_active_runs only reports runs
	// that already acquired a slot and are executing). Incremented
	// immediately before, decremented immediately after, each `e.runSem <-
	// struct{}{}` send.
	RunsQueueWaiting int64
}

// runnerMetrics carries pointers to the Engine-owned counters a Runner
// needs to update directly (Tnsor-Labs/brokoli#11's event-append and
// node-attempt metrics) without holding a reference to the whole Engine.
// Assigned at every NewRunner call site exactly like runner.artifactStore =
// e.ArtifactStore already is; nil-safe throughout (see incrMetric in
// runner.go) so a Runner built without one — DryRun, or a test constructing
// a Runner directly via NewRunner — simply skips these increments, the same
// way a nil artifactStore already skips artifact writes.
type runnerMetrics struct {
	attemptsStarted    *int64
	attemptsSucceeded  *int64
	attemptsFailed     *int64
	attemptsRetried    *int64
	eventsAppended     *int64
	eventsAppendFailed *int64
}

func (e *Engine) newRunnerMetrics() *runnerMetrics {
	return &runnerMetrics{
		attemptsStarted:    &e.AttemptsStarted,
		attemptsSucceeded:  &e.AttemptsSucceeded,
		attemptsFailed:     &e.AttemptsFailed,
		attemptsRetried:    &e.AttemptsRetried,
		eventsAppended:     &e.EventsAppended,
		eventsAppendFailed: &e.EventsAppendFailed,
	}
}

// The incr* methods below are safe to call on a nil *runnerMetrics receiver
// (a Runner built without one, e.g. DryRun, or a test constructing Runner
// directly) — each checks m != nil before touching any field, so call sites
// in runner.go never need their own nil check.
func (m *runnerMetrics) incrAttemptsStarted() {
	if m != nil {
		atomic.AddInt64(m.attemptsStarted, 1)
	}
}
func (m *runnerMetrics) incrAttemptsSucceeded() {
	if m != nil {
		atomic.AddInt64(m.attemptsSucceeded, 1)
	}
}
func (m *runnerMetrics) incrAttemptsFailed() {
	if m != nil {
		atomic.AddInt64(m.attemptsFailed, 1)
	}
}
func (m *runnerMetrics) incrAttemptsRetried() {
	if m != nil {
		atomic.AddInt64(m.attemptsRetried, 1)
	}
}
func (m *runnerMetrics) incrEventsAppended() {
	if m != nil {
		atomic.AddInt64(m.eventsAppended, 1)
	}
}
func (m *runnerMetrics) incrEventsAppendFailed() {
	if m != nil {
		atomic.AddInt64(m.eventsAppendFailed, 1)
	}
}

// NewEngine creates a new pipeline execution engine.
func NewEngine(s store.Store) *Engine {
	maxC := 4
	if v := os.Getenv("BROKOLI_MAX_CONCURRENT_RUNS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxC = n
		}
	}
	eventBuf := 512
	if v := os.Getenv("BROKOLI_EVENT_BUFFER"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			eventBuf = n
		}
	}
	artifactDir := os.Getenv("BROKOLI_ARTIFACT_DIR")
	if artifactDir == "" {
		artifactDir = "./brokoli-artifacts"
	}
	// Spill threshold: the estimated encoded size at or above which a node's
	// output is written to the artifact store instead of being held in
	// memory for the rest of the run (Tnsor-Labs/brokoli#38). Unset uses
	// DefaultSpillThresholdBytes; a negative value disables spilling, which
	// restores the previous always-in-memory behaviour exactly.
	spillThreshold := DefaultSpillThresholdBytes
	if v := os.Getenv("BROKOLI_SPILL_THRESHOLD_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			spillThreshold = n
		}
	}
	streamThreshold := DefaultStreamThresholdBytes
	if v := os.Getenv("BROKOLI_STREAM_THRESHOLD_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			streamThreshold = n
		}
	}

	checkpointDir := os.Getenv("BROKOLI_PAGINATION_CHECKPOINT_DIR")
	if checkpointDir == "" {
		checkpointDir = "./brokoli-pagination-checkpoints"
	}
	// These hold run data and pagination cursors. They often sit in the
	// working directory, which is a data directory by default, so mark
	// them off-limits to file nodes regardless of BROKOLI_DATA_DIRS.
	common.ProtectServerPath(artifactDir)
	common.ProtectServerPath(checkpointDir)
	return &Engine{
		store: s,
		// Always present, not only under serve: the connection-pool
		// budgets (#398) ride on the resolver, and a control that exists
		// only in one construction path is a control that silently does
		// not exist in the others. serve overrides this with the
		// secrets-chain-backed resolver; the pools object survives that
		// because serve builds its resolver through the same constructor.
		ConnResolver:                  NewConnectionResolver(s, nil),
		RecoveryTransitionGracePeriod: defaultRecoveryTransitionGracePeriod,
		RecoveryMinRunAge:             defaultRecoveryMinRunAge,
		shutdown:                      make(chan struct{}),
		eventCh:                       make(chan models.Event, eventBuf),
		active:                        make(map[string]*Runner),
		maxConcurrent:                 maxC,
		runSem:                        make(chan struct{}, maxC),
		ArtifactStore:                 NewLocalDiskArtifactStore(artifactDir),
		SpillThresholdBytes:           spillThreshold,
		StreamThresholdBytes:          streamThreshold,
		PaginationCheckpointStore:     NewLocalDiskPaginationCheckpointStore(checkpointDir),
		InstanceID:                    common.NewID(),
	}
}

// ErrEngineClosed is returned by run dispatch after Close has been called.
var ErrEngineClosed = errors.New("engine: closed")

// ErrPipelineIsDraft is returned when something tries to run a pipeline
// that is still a draft. A draft has not been through executable
// validation, so running it is not merely discouraged, it is not
// meaningfully possible (#107).
var ErrPipelineIsDraft = errors.New("pipeline is a draft and cannot run until it is published")

// closing reports whether Close has been called.
func (e *Engine) closing() bool {
	select {
	case <-e.shutdown:
		return true
	default:
		return false
	}
}

// goBG runs fn on a goroutine whose lifetime the engine owns. After Close
// it is a silent no-op: the work it carries — trigger-mode fan-out — is
// best-effort dispatch, and refusing it at shutdown is the point.
func (e *Engine) goBG(fn func()) {
	if e.closing() {
		return
	}
	e.bg.Go(func() {
		fn()
	})
}

// Close stops the engine: new run dispatch is refused with ErrEngineClosed,
// no new background work is started, and Close waits — bounded by ctx —
// for every goroutine the engine owns to finish. In-flight runs are allowed
// to complete rather than being killed; a caller that wants a hard ceiling
// expresses it through ctx.
//
// Before this existed, goroutines spawned after a run finished (trigger-mode
// dependency fan-out in particular) simply outlived everything: they wrote
// into stores that had been closed and directories that were being removed,
// which surfaced as "database is closed" logs in production shutdowns and
// as "TempDir RemoveAll: directory not empty" flakes in CI
// (Tnsor-Labs/brokoli#94).
//
// Close is idempotent and safe to call from multiple goroutines.
func (e *Engine) Close(ctx context.Context) error {
	e.closeOnce.Do(func() { close(e.shutdown) })
	done := make(chan struct{})
	go func() {
		e.bg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("engine: shutdown wait: %w", ctx.Err())
	}
}

// SetMaxConcurrentRuns updates the concurrency limit.
func (e *Engine) SetMaxConcurrentRuns(n int) {
	if n < 1 {
		n = 1
	}
	e.mu.Lock()
	e.maxConcurrent = n
	e.runSem = make(chan struct{}, n)
	e.mu.Unlock()
}

// GetQueueInfo returns current active and queued run counts.
func (e *Engine) GetQueueInfo() (active int, maxConcurrent int) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return len(e.active), e.maxConcurrent
}

// Events returns the channel for real-time event streaming.
func (e *Engine) Events() <-chan models.Event {
	return e.eventCh
}

// CancelRun stops a running pipeline.
func (e *Engine) CancelRun(runID string) error {
	// Durable intent first, before any acting: the acting halves below can
	// all be lost (this process can die after the local ctx-cancel but
	// before the runner finalizes; a relay broadcast is fire-and-forget),
	// but this conditional row write cannot. The Runner re-checks the flag
	// at every wave boundary and recovery honors it when closing out a run
	// with no recoverable path, so a cancel that gets this far always
	// converges to cancelled. Returns false (nothing written) for terminal
	// or missing runs — the error paths below still report those.
	intentPersisted := false
	if requester, ok := e.store.(store.RunCancelRequester); ok {
		persisted, err := requester.RequestRunCancel(runID)
		if err != nil {
			return fmt.Errorf("persist cancel intent for run %s: %w", runID, err)
		}
		intentPersisted = persisted
	}

	// Cascade to the child runs this run's `call` nodes started (ADR-050
	// phase 3): cancelling a parent cancels its children. Each child gets the
	// same treatment -- its own durable intent and its own children -- so a
	// deep call tree converges to cancelled. Best-effort: a child that cannot
	// be cancelled (already terminal, or on an unreachable instance) does not
	// fail the parent's cancel.
	if cs, ok := e.store.(store.ChildRunStore); ok {
		if children, cerr := cs.ChildRunIDs(runID); cerr == nil {
			for _, childID := range children {
				if childID != runID {
					_ = e.CancelRun(childID)
				}
			}
		}
	}

	// Case 1: the run executes in this process — cancel its Runner directly.
	if e.cancelLocalRun(runID) {
		return nil
	}

	run, err := e.store.GetRun(runID)
	if err != nil {
		return fmt.Errorf("run %s not found or already completed", runID)
	}
	if isTerminalRunStatus(run.Status) {
		return fmt.Errorf("run %s not found or already completed", runID)
	}

	// Case 2: the run is still pending — queued but claimed by nobody.
	// Cancel it with a compare-and-swap against the pending status, the
	// mirror image of ClaimPendingRun's conditional claim: exactly one of
	// the two transitions wins, so a worker can never execute a run this
	// path cancelled. Losing the swap means a claim landed in between —
	// fall through to the running-elsewhere case.
	if run.Status == models.RunStatusPending {
		if canceller, ok := e.store.(store.PendingRunCanceller); ok {
			now := time.Now().UTC()
			cancelled, cErr := canceller.CancelPendingRun(runID, now)
			if cErr != nil {
				return fmt.Errorf("cancel pending run %s: %w", runID, cErr)
			}
			if cancelled {
				e.appendEvent(&models.RunEvent{
					RunID:     runID,
					EventType: models.RunEventCancelled,
					Payload: models.RunEventPayload{
						Status:     models.RunStatusCancelled,
						FinishedAt: &now,
						Error:      "cancelled by user",
					},
				})
				e.emitCancelledEvent(runID, run.PipelineID, "")
				return nil
			}
		}
	}

	// Case 2b: the run is parked at a wait node. Nothing executes it, so
	// neither a local cancel nor a broadcast reaches anything, and the
	// cancel-intent flag above is only honoured by a Runner. Cancel it with
	// a compare-and-swap against waiting, as the watcher's wake claims it;
	// losing means it woke in between and is now running.
	if run.Status == models.RunStatusWaiting {
		if canceller, ok := e.store.(store.WaitingRunCanceller); ok {
			now := time.Now().UTC()
			cancelled, cErr := canceller.CancelWaitingRun(runID, now)
			if cErr != nil {
				return fmt.Errorf("cancel waiting run %s: %w", runID, cErr)
			}
			if cancelled {
				_, _ = e.store.DeleteParkedWait(runID) // the park is moot; a stale row is ignored by the watcher anyway
				e.appendEvent(&models.RunEvent{
					RunID:     runID,
					EventType: models.RunEventCancelled,
					Payload: models.RunEventPayload{
						Status:     models.RunStatusCancelled,
						FinishedAt: &now,
						Error:      "cancelled by user",
					},
				})
				e.emitCancelledEvent(runID, run.PipelineID, "")
				return nil
			}
			// It woke: record the intent now that it is running, so its
			// Runner stops at the next wave boundary.
			if requester, ok := e.store.(store.RunCancelRequester); ok {
				if persisted, rErr := requester.RequestRunCancel(runID); rErr == nil && persisted {
					intentPersisted = true
				}
			}
			if e.cancelLocalRun(runID) {
				return nil
			}
		}
	}

	// Case 3: the run executes in another engine instance. Broadcast when
	// a broadcaster is configured; the owning instance's CancelRelayedRun
	// does the actual cancel (and, post-#203, finalizes the run as
	// cancelled on every exit path). Without a broadcaster this remains an
	// error — better a loud "could not cancel" than silently doing nothing.
	if e.CancelBroadcaster != nil {
		if bErr := e.CancelBroadcaster.BroadcastCancel(runID); bErr != nil {
			return fmt.Errorf("broadcast cancel for run %s: %w", runID, bErr)
		}
		return nil
	}
	// No broadcaster, but the durable intent is persisted: the owning
	// Runner picks it up at its next wave boundary, so the cancel succeeds
	// — with node-boundary latency instead of the broadcaster's immediacy.
	if intentPersisted {
		return nil
	}
	return fmt.Errorf("run %s not found or already completed", runID)
}

// CancelRelayedRun delivers a broadcast cancellation request (see
// extensions.RunCancelBroadcaster): it cancels runID if that run is
// executing in this process and quietly ignores it otherwise — every
// instance receives every broadcast, and only the owner acts.
func (e *Engine) CancelRelayedRun(runID string) {
	e.cancelLocalRun(runID)
}

// cancelLocalRun cancels runID if its Runner lives in this process's
// active map, returning whether it did. The status write here converges
// with the Runner's own finalizeCancelled write — both record cancelled,
// whichever lands last.
func (e *Engine) cancelLocalRun(runID string) bool {
	e.mu.RLock()
	runner, ok := e.active[runID]
	e.mu.RUnlock()
	if !ok {
		return false
	}
	// A Runner stays in the active map for a moment after Execute returns:
	// the caller hears the result before the goroutine's deferred
	// unregister runs. A run that has parked or finished in that window has
	// nothing left to cancel here, so leave it to the store-side cases. A
	// missing row is still cancelled: the Runner registers before it
	// creates the run.
	run, err := e.store.GetRun(runID)
	if err == nil && (run.Status == models.RunStatusWaiting || isTerminalRunStatus(run.Status)) {
		return false
	}
	runner.Cancel()
	// Update run status
	run, err = e.store.GetRun(runID)
	if err == nil && run.Status == models.RunStatusRunning {
		now := time.Now()
		run.Status = models.RunStatusCancelled
		run.FinishedAt = &now
		e.store.UpdateRun(run)
		e.appendEvent(&models.RunEvent{
			RunID:     runID,
			EventType: models.RunEventCancelled,
			Payload: models.RunEventPayload{
				Status:     models.RunStatusCancelled,
				FinishedAt: run.FinishedAt,
				Error:      "cancelled by user",
			},
		})
	}
	e.emitCancelledEvent(runID, runner.pipe.ID, runner.pipe.Name)
	return true
}

// emitCancelledEvent pushes the user-facing cancellation event. An empty
// name is resolved best-effort from the store — the ID is always present,
// and consumers already tolerate an empty name (deleted pipelines).
func (e *Engine) emitCancelledEvent(runID, pipelineID, name string) {
	// The organization rides on every run event: consumers scope by it, and
	// one without it reads as nobody's run.
	orgID := ""
	if pipe, err := e.store.GetPipeline(pipelineID); err == nil && pipe != nil {
		orgID = pipe.OrgID
		if name == "" {
			name = pipe.Name
		}
	}
	e.eventCh <- models.Event{
		Type:         models.EventRunFailed,
		RunID:        runID,
		PipelineID:   pipelineID,
		PipelineName: name,
		OrgID:        orgID,
		Status:       models.RunStatusCancelled,
		Error:        "cancelled by user",
	}
}

// resolveRunPipelineVersion returns the store.PipelineVersion number that
// represents pipe's current live definition, auto-saving a snapshot if none
// exists yet — e.g. a pipeline that was created but never edited since (the
// UI's Update handler is what normally calls SavePipelineVersion), or one
// seeded outside that path (CLI, git-sync, a pre-existing database from
// before this field existed). This guarantees every run created after this
// point can record a concrete PipelineVersion that GetPipelineVersion can
// resolve later, even after further edits — the core fix for
// Tnsor-Labs/brokoli#8: a run (and especially a resumed run) executing the
// live pipeline definition instead of a pinned snapshot of what it started
// with. ListPipelineVersions orders by version DESC, so the first result is
// always the current maximum regardless of how many versions exist.
func resolveRunPipelineVersion(s store.Store, pipe *models.Pipeline) (int, error) {
	versions, err := s.ListPipelineVersions(pipe.ID)
	if err != nil {
		return 0, fmt.Errorf("list pipeline versions: %w", err)
	}
	if len(versions) > 0 {
		return versions[0].Version, nil
	}
	snapshot, err := json.Marshal(pipe)
	if err != nil {
		return 0, fmt.Errorf("snapshot pipeline: %w", err)
	}
	v, err := s.SavePipelineVersion(pipe.ID, string(snapshot), "auto-snapshot at first run")
	if err != nil {
		return 0, fmt.Errorf("save initial pipeline version: %w", err)
	}
	return v, nil
}

// resolvePipelineForRun returns the pipeline definition a run should
// execute against. When version is a real, previously recorded
// PipelineVersion, this returns the exact snapshot pinned at run-creation
// time — immune to edits made to the live pipeline afterward, which is what
// makes ResumeRun safe to call after the pipeline has since changed.
//
// version <= 0 means no snapshot was ever recorded for this run — a run
// created before models.Run.PipelineVersion existed. Falling back to the
// live pipeline reproduces the previous (pre-#8) behavior for those legacy
// rows instead of failing them outright.
func (e *Engine) resolvePipelineForRun(pipelineID string, version int) (*models.Pipeline, error) {
	if version <= 0 {
		log.Printf("run for pipeline %s has no recorded pipeline_version; resolving the live pipeline definition instead (legacy run predating Tnsor-Labs/brokoli#8)", pipelineID)
		return e.store.GetPipeline(pipelineID)
	}
	snapshot, err := e.store.GetPipelineVersion(pipelineID, version)
	if err != nil {
		return nil, fmt.Errorf("get pipeline version %d for %s: %w", version, pipelineID, err)
	}
	var pipe models.Pipeline
	if err := json.Unmarshal([]byte(snapshot), &pipe); err != nil {
		return nil, fmt.Errorf("decode pipeline version %d snapshot for %s: %w", version, pipelineID, err)
	}
	return &pipe, nil
}

// RunPipeline triggers execution of a pipeline by ID with optional params.
// RunOptions carries what RunPipeline's variadic params cannot: who
// created the run and, for scheduled dispatch, the data interval it covers
// (ADR-028).
type RunOptions struct {
	Params  map[string]string
	Trigger string
	// DataIntervalStart/End stamp the half-open interval [start, end) on
	// the run. Both or neither; the scheduler is the only stamper today.
	DataIntervalStart *time.Time
	DataIntervalEnd   *time.Time
	// TriggeredBy records what started the run and, when a person did,
	// who (#241). Nil means not recorded, which is what every caller that
	// has not been taught to fill it in produces -- honest, and different
	// from claiming nobody started it.
	//
	// Separate from Trigger above, which cannot be widened: the partial
	// unique index guarding scheduled dispatch keys on its values.
	TriggeredBy *models.RunAttribution
	// TypedParams is the ADR-032 typed run-parameter submission,
	// validated against the pipeline's declarations. Nil for a pipeline
	// that declares none.
	TypedParams map[string]interface{}
	// RunID is the ID the run is created with, instead of a generated
	// one, for a process executing a run another process already
	// created and refers to by that ID. RunPipelineOpts only; the run
	// can then be cancelled here by that ID.
	RunID string
	// ParentRunID and ParentNodeID link a child run to the `call` node that
	// started it (ADR-050 phase 3). Both empty for a run not started by a
	// call. Stamped on the run at creation so the parent can resume by
	// looking its child up, and cancelling the parent cancels it.
	ParentRunID  string
	ParentNodeID string
}

func (e *Engine) RunPipeline(pipelineID string, params ...map[string]string) (*models.Run, error) {
	opts := RunOptions{}
	if len(params) > 0 && params[0] != nil {
		opts.Params = params[0]
	}
	return e.RunPipelineOpts(pipelineID, opts)
}

// newRunRunner builds the Runner for a run and gives it everything the
// engine provides to every run. Each way a run starts (RunPipelineOpts,
// the async path, a worker's ExecuteQueuedRun, a resume, a wake) used to
// build its own Runner and copy these fields by hand, and the copies
// drifted: dataCapIssuer reached two of the five, so a scheduled,
// resumed or woken run whose task node needed a data capability was
// refused with "this server issues no data capabilities", and a woken
// run also lost NativeADBCWorker and WaitInPlace. Engine-wide settings
// belong here and nowhere else (TestRunnersAreBuiltInOnePlace).
func (e *Engine) newRunRunner(pipe *models.Pipeline, requiredCapabilities ...[]string) *Runner {
	runner := e.configureRunner(NewRunner(e.store, e.eventCh, pipe, e.VarStore, e.ConnResolver, e.Executors, e.Notifier, e.InstanceID, e.InstanceJobQueue, requiredCapabilities...))
	runner.artifactStore = e.ArtifactStore
	runner.spillThreshold = e.SpillThresholdBytes
	runner.streamThreshold = e.StreamThresholdBytes
	runner.checkpointStore = e.PaginationCheckpointStore
	runner.metrics = e.newRunnerMetrics()
	runner.dataCapIssuer = e.DataCapIssuer
	return runner
}

// ErrRunCancelled is the error a run returns when it was cancelled. Its
// text is the one a cancelled run has always reported.
var ErrRunCancelled = errors.New("pipeline cancelled")

// countRunOutcome adds a finished run to the engine's counters. Every
// path that executes a run counts through here, so a cancelled run is
// counted as cancelled everywhere rather than failed on some paths.
func (e *Engine) countRunOutcome(err error) {
	switch {
	case errors.Is(err, ErrRunCancelled):
		atomic.AddInt64(&e.RunsCancelled, 1)
	case err != nil:
		atomic.AddInt64(&e.RunsFailed, 1)
	default:
		atomic.AddInt64(&e.RunsSucceeded, 1)
	}
}

func (e *Engine) configureRunner(r *Runner) *Runner {
	r.nativeADBCWorker = e.NativeADBCWorker
	r.waitInPlace = e.WaitInPlace
	r.callStarter = e
	r.pipelineApplier = e.PipelineApplier
	return r
}

// RunPipelineOpts is RunPipeline with the run's provenance attached.
func (e *Engine) RunPipelineOpts(pipelineID string, opts RunOptions) (*models.Run, error) {
	if e.closing() {
		return nil, ErrEngineClosed
	}
	pipe, err := e.store.GetPipeline(pipelineID)
	if err != nil {
		return nil, fmt.Errorf("get pipeline: %w", err)
	}

	// A draft skips executable validation when it is saved, so it has to
	// be unable to run at all: otherwise the flag would advertise a
	// safety property it does not hold (#107).
	//
	// The refusal lives here rather than at each caller because every
	// RunPipeline* variant funnels through this function. A guard per
	// caller is a guard the next caller forgets.
	if pipe.Draft {
		return nil, ErrPipelineIsDraft
	}

	// Validate before running
	if ve := ValidatePipeline(pipe, e.Executors...); ve.HasErrors() {
		return nil, ve
	}

	// ADR-032: resolve typed parameters on the sync path too (webhook and
	// other RunPipelineOpts callers). Same short-circuit as runPipelineAsync:
	// a pipeline that declares none never pays for or is affected by this.
	var resolvedParams map[string]interface{}
	if len(pipe.Parameters) > 0 {
		resolvedParams, err = taskinterface.ResolveParameters(pipe.Parameters, opts.TypedParams)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrParameterResolution, err)
		}
	}

	pipelineVersion, err := resolveRunPipelineVersion(e.store, pipe)
	if err != nil {
		return nil, fmt.Errorf("resolve pipeline version: %w", err)
	}

	// Check cross-pipeline dependencies; persist a blocked run if unsatisfied.
	if ok, _, reason := CheckDependencies(e.store, pipe, time.Now().UTC()); !ok {
		now := time.Now().UTC()
		blocked := &models.Run{
			ID:                common.NewID(),
			PipelineID:        pipe.ID,
			Status:            models.RunStatusBlocked,
			Error:             reason,
			StartedAt:         &now,
			FinishedAt:        &now,
			PipelineVersion:   pipelineVersion,
			OrgID:             pipe.OrgID,
			ParentRunID:       opts.ParentRunID,
			ParentNodeID:      opts.ParentNodeID,
			Params:            opts.Params,
			Parameters:        resolvedParams,
			Trigger:           opts.Trigger,
			DataIntervalStart: opts.DataIntervalStart,
			DataIntervalEnd:   opts.DataIntervalEnd,
		}
		if err := e.store.CreateRun(blocked); err != nil {
			return nil, fmt.Errorf("create blocked run: %w", err)
		}
		// A blocked run is still a run somebody asked for, and it is the
		// one most likely to prompt "who triggered this and why did it
		// not go?".
		recordRunAttribution(e.store, blocked.ID, opts.TriggeredBy)
		e.appendEvent(&models.RunEvent{
			RunID:     blocked.ID,
			EventType: models.RunEventCreated,
			Payload: models.RunEventPayload{
				Status:          models.RunStatusBlocked,
				PipelineID:      blocked.PipelineID,
				StartedAt:       blocked.StartedAt,
				FinishedAt:      blocked.FinishedAt,
				Error:           blocked.Error,
				Params:          blocked.Params,
				PipelineVersion: blocked.PipelineVersion,
			},
		})
		return blocked, nil
	}

	runner := e.newRunRunner(pipe)
	runner.orgID = pipe.OrgID
	runner.pipelineVersion = pipelineVersion
	runner.params = opts.Params
	runner.parameters = resolvedParams
	runner.trigger = opts.Trigger
	runner.triggeredBy = opts.TriggeredBy
	runner.parentRunID = opts.ParentRunID
	runner.parentNodeID = opts.ParentNodeID
	runner.intervalStart = opts.DataIntervalStart
	runner.intervalEnd = opts.DataIntervalEnd

	// Acquire concurrency slot (blocks if at max)
	atomic.AddInt64(&e.RunsQueueWaiting, 1)
	e.runSem <- struct{}{}
	atomic.AddInt64(&e.RunsQueueWaiting, -1)

	atomic.AddInt64(&e.RunsTotal, 1)

	// Pre-generate run ID so we can register the runner for cancellation
	runID := common.NewID()
	if opts.RunID != "" {
		runID = opts.RunID
	}
	runner.preRunID = runID
	e.mu.Lock()
	e.active[runID] = runner
	e.mu.Unlock()

	resultCh := make(chan runResult, 1)
	e.bg.Go(func() {
		defer func() { <-e.runSem }()
		defer func() {
			e.mu.Lock()
			delete(e.active, runID)
			e.mu.Unlock()
		}()
		// The catalogue hears about the run before it runs, so a run that
		// never finishes is still visible as one that started. Reporting
		// only on completion makes a hung pipeline indistinguishable from
		// one nobody triggered.
		startedAt := time.Now()
		e.emitLineageStart(pipe, runID)

		run, err := runner.Execute()
		e.countRunOutcome(err)
		if err != nil {
			e.emitLineageFail(pipe, runID, err.Error())
		} else {
			e.emitLineageComplete(pipe, runID, time.Since(startedAt).Milliseconds())
		}
		// Signal the caller first so the RunPipeline return latency does not include
		// downstream trigger-mode fan-out. Fire dependents asynchronously — they'll
		// re-enter RunPipeline through their own goroutines.
		resultCh <- runResult{run: run, err: err}
		e.startDependents(run)
	})

	// Wait briefly for the run to be created so we can return its ID
	result := <-resultCh
	return result.run, result.err
}

// startDependents starts what depends on a finished run, in the background.
// Every path that finishes a run calls it.
func (e *Engine) startDependents(finished *models.Run) {
	if finished != nil {
		e.goBG(func() { e.fireTriggerModeDependents(finished) })
	}
}

// fireTriggerModeDependents scans for pipelines that list the finished run's pipeline
// as a trigger-mode dependency and fires them when upstream reaches a terminal state.
//
// Tenant isolation: only pipelines in the same org as the finished run are considered.
// This is the last line of defense if save-time validation is bypassed. Traversal uses
// the lightweight dep adjacency query so we never load nodes/edges JSON blobs.
func (e *Engine) fireTriggerModeDependents(finished *models.Run) {
	if e.closing() {
		return
	}
	if finished == nil || finished.PipelineID == "" {
		return
	}
	// Only fire on terminal states.
	switch finished.Status {
	case models.RunStatusSuccess, models.RunStatusFailed, models.RunStatusCancelled:
	default:
		return
	}
	upstream, err := e.store.GetPipeline(finished.PipelineID)
	if err != nil || upstream == nil {
		log.Printf("trigger-mode: cannot resolve upstream %s: %v", finished.PipelineID, err)
		return
	}
	summaries, err := e.store.ListPipelineDepsByOrg(upstream.OrgID)
	if err != nil {
		log.Printf("trigger-mode: list deps for org %s: %v", upstream.OrgID, err)
		return
	}
	if finished.Status == models.RunStatusSuccess {
		e.fireInputWatchers(finished, upstream, summaries)
	}
	for i := range summaries {
		sum := &summaries[i]
		if !hasTriggerOn(sum, finished.PipelineID, finished.Status) {
			continue
		}
		pid := sum.ID
		e.goBG(func() {
			// #241: a dependency fan-out is its own kind. Nobody pressed
			// anything and no schedule fired; an upstream pipeline
			// finishing is what started this.
			if _, err := e.RunPipelineOpts(pid, RunOptions{
				TriggeredBy: &models.RunAttribution{Kind: models.RunTriggerKindDependency},
			}); err != nil {
				// A refusal at shutdown is the mechanism working, not a
				// failed fire worth a log line per dependent. A draft
				// dependent is the same: someone is still building it,
				// and logging a failure on every upstream run would be
				// noise that trains people to ignore this line.
				if errors.Is(err, ErrEngineClosed) || errors.Is(err, ErrPipelineIsDraft) {
					return
				}
				log.Printf("trigger-mode: fire failed for %s: %v", pid, err)
			}
		})
	}
}

// hasTriggerOn reports whether any trigger-mode rule on the summary depends on
// upstreamID and is satisfied by status. A trigger rule carries a state
// (defaulting to "succeeded") just as a gate rule does, so it must fire only on
// a terminal status that satisfies it -- a state: "succeeded" trigger does not
// fire after the upstream fails. This is the same matchesState check gate mode
// applies (engine/dependencies.go).
func hasTriggerOn(sum *models.PipelineDepSummary, upstreamID string, status models.RunStatus) bool {
	for _, rule := range sum.EffectiveDependencies() {
		if rule.PipelineID == upstreamID && rule.Mode == models.DepModeTrigger && matchesState(status, rule.State) {
			return true
		}
	}
	return false
}

// RunPipelineAsync triggers execution and returns the run ID immediately.
// The pipeline runs in a background goroutine. Use WebSocket events or polling to track status.
// If a JobQueue is configured, the run is enqueued for distributed execution instead.
func (e *Engine) RunPipelineAsync(pipelineID string, params ...map[string]string) (string, error) {
	return e.runPipelineAsync(true, pipelineID, nil, nil, params...)
}

// RunPipelineAsyncWithParameters is RunPipelineAsync plus a typed run
// parameter submission (ADR-032 rollout step 4, issue #439), validated
// against the pipeline's declared Parameters and resolved (defaults
// applied, unknowns/missing-required rejected) before any run is
// created. typedParams may be nil; a pipeline that declares no typed
// Parameters ignores it entirely. Kept as a separate method rather than
// widening the existing variadic params signature -- adding a second,
// differently-typed variadic parameter isn't expressible in Go, and a
// positional non-variadic parameter would break every existing caller
// of the four RunPipelineAsync* methods.
func (e *Engine) RunPipelineAsyncWithParameters(pipelineID string, legacyParams map[string]string, typedParams map[string]interface{}) (string, error) {
	return e.runPipelineAsync(true, pipelineID, nil, typedParams, legacyParams)
}

// RunPipelineAsyncWithCapabilities starts a queued run whose workers must
// advertise every requested capability. It is used by Enterprise Nodus when
// a whole-pipeline fallback still needs placement constraints.
func (e *Engine) RunPipelineAsyncWithCapabilities(pipelineID string, requiredCapabilities []string, params ...map[string]string) (string, error) {
	return e.runPipelineAsync(true, pipelineID, requiredCapabilities, nil, params...)
}

// RunPipelineAsyncLocal starts a background run in this process even when a
// pipeline-level JobQueue is configured. Enterprise WorkPool orchestration
// uses this mode so the control-plane engine can dispatch physical WorkOrders
// to the pool instead of handing the entire pipeline to one worker.
// It returns before the run row exists; to attribute the run, use
// RunPipelineAsyncLocalOpts instead of writing attribution afterwards.
func (e *Engine) RunPipelineAsyncLocal(pipelineID string, params ...map[string]string) (string, error) {
	return e.runPipelineAsync(false, pipelineID, nil, nil, params...)
}

// RunPipelineAsyncLocalWithCapabilities starts a control-plane run whose
// physical WorkOrders must be placed on workers advertising every requested
// capability.
// It returns before the run row exists; to attribute the run, use
// RunPipelineAsyncLocalOpts instead of writing attribution afterwards.
func (e *Engine) RunPipelineAsyncLocalWithCapabilities(pipelineID string, requiredCapabilities []string, params ...map[string]string) (string, error) {
	return e.runPipelineAsync(false, pipelineID, requiredCapabilities, nil, params...)
}

// RunPipelineAsyncLocalOpts is the in-process path with the run's
// provenance attached, and the only correct way to attribute a run started
// there.
//
// The in-process path returns the run's ID BEFORE the run row exists: the
// runner creates its own row inside Execute, on a goroutine started just
// before the return. Anything keyed on the returned ID and written straight
// away -- attribution, provenance, a tag -- races that goroutine. With
// run_attribution's foreign key the write loses the race and is rejected;
// before the key, it wrote an orphan row that the run later caught up with,
// which worked by accident rather than by design.
//
// RunOptions.TriggeredBy reaches the runner, which records attribution
// after its own CreateRun. That ordering is guaranteed; a caller's
// after-the-fact write is not.
func (e *Engine) RunPipelineAsyncLocalOpts(pipelineID string, requiredCapabilities []string, opts RunOptions) (string, error) {
	return e.runPipelineAsyncOpts(false, pipelineID, requiredCapabilities, opts)
}

// RunPipelineAsyncOpts is RunPipelineAsyncWithParameters plus the run's
// provenance (#241).
//
// A new method rather than another parameter on the existing four: the
// comment on RunPipelineAsyncWithParameters explains why this family
// grows by addition, and every existing caller keeps working with no
// attribution, which is the honest result for a caller that does not
// know who is asking.
func (e *Engine) RunPipelineAsyncOpts(pipelineID string, opts RunOptions) (string, error) {
	return e.runPipelineAsyncOpts(true, pipelineID, nil, opts)
}

func (e *Engine) runPipelineAsync(useJobQueue bool, pipelineID string, requiredCapabilities []string, typedParams map[string]interface{}, params ...map[string]string) (string, error) {
	opts := RunOptions{TypedParams: typedParams}
	if len(params) > 0 && params[0] != nil {
		opts.Params = params[0]
	}
	return e.runPipelineAsyncOpts(useJobQueue, pipelineID, requiredCapabilities, opts)
}

func (e *Engine) runPipelineAsyncOpts(useJobQueue bool, pipelineID string, requiredCapabilities []string, opts RunOptions) (string, error) {
	typedParams := opts.TypedParams
	runParams := opts.Params
	if e.closing() {
		return "", ErrEngineClosed
	}
	pipe, err := e.store.GetPipeline(pipelineID)
	if err != nil {
		return "", fmt.Errorf("get pipeline: %w", err)
	}

	// See RunPipelineOpts: a draft skips validation on save, so it must
	// not run. This path does its own load and its own validation rather
	// than going through RunPipelineOpts, so it needs its own guard.
	if pipe.Draft {
		return "", ErrPipelineIsDraft
	}

	// Validate before running
	if ve := ValidatePipeline(pipe, e.Executors...); ve.HasErrors() {
		return "", ve
	}
	if useJobQueue {
		capabilities, err := e.ConnResolver.PipelineRequiredCapabilities(pipe)
		if err != nil {
			return "", fmt.Errorf("pipeline worker requirements: %w", err)
		}
		requiredCapabilities = appendUniqueCapabilities(requiredCapabilities, capabilities)
	}

	// ADR-032 rollout step 4 (#439): validate and resolve typed run
	// parameters against the pipeline's declarations before any run is
	// created (ADR-032 section 3 rule 4). len(pipe.Parameters) == 0 skips
	// this entirely -- a pipeline that declares no typed parameters never
	// pays for or is affected by this check, and resolvedParams stays nil.
	var resolvedParams map[string]interface{}
	if len(pipe.Parameters) > 0 {
		resolvedParams, err = taskinterface.ResolveParameters(pipe.Parameters, typedParams)
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrParameterResolution, err)
		}
	}

	pipelineVersion, err := resolveRunPipelineVersion(e.store, pipe)
	if err != nil {
		return "", fmt.Errorf("resolve pipeline version: %w", err)
	}

	// Check cross-pipeline dependencies; persist a blocked run if unsatisfied.
	if ok, _, reason := CheckDependencies(e.store, pipe, time.Now().UTC()); !ok {
		now := time.Now().UTC()
		blocked := &models.Run{
			ID:              common.NewID(),
			PipelineID:      pipe.ID,
			Status:          models.RunStatusBlocked,
			Parameters:      resolvedParams,
			Error:           reason,
			StartedAt:       &now,
			FinishedAt:      &now,
			PipelineVersion: pipelineVersion,
			OrgID:           pipe.OrgID,
			ParentRunID:     opts.ParentRunID,
			ParentNodeID:    opts.ParentNodeID,
		}
		if runParams != nil {
			blocked.Params = runParams
		}
		if err := e.store.CreateRun(blocked); err != nil {
			return "", fmt.Errorf("create blocked run: %w", err)
		}
		recordRunAttribution(e.store, blocked.ID, opts.TriggeredBy)
		e.appendEvent(&models.RunEvent{
			RunID:     blocked.ID,
			EventType: models.RunEventCreated,
			Payload: models.RunEventPayload{
				Status:          models.RunStatusBlocked,
				PipelineID:      blocked.PipelineID,
				StartedAt:       blocked.StartedAt,
				FinishedAt:      blocked.FinishedAt,
				Error:           blocked.Error,
				Params:          blocked.Params,
				PipelineVersion: blocked.PipelineVersion,
			},
		})
		return blocked.ID, nil
	}

	runID := common.NewID()

	// If job queue is available, enqueue for distributed execution
	if useJobQueue && e.JobQueue != nil {
		accepted := &models.Run{
			ID:              runID,
			PipelineID:      pipelineID,
			Status:          models.RunStatusPending,
			PipelineVersion: pipelineVersion,
			OrgID:           pipe.OrgID,
			ParentRunID:     opts.ParentRunID,
			ParentNodeID:    opts.ParentNodeID,
			Parameters:      resolvedParams,
		}
		if runParams != nil {
			accepted.Params = runParams
		}
		createdEvent := &models.RunEvent{
			RunID:     accepted.ID,
			EventType: models.RunEventCreated,
			Payload: models.RunEventPayload{
				Status:          models.RunStatusPending,
				PipelineID:      accepted.PipelineID,
				Params:          accepted.Params,
				PipelineVersion: accepted.PipelineVersion,
			},
		}
		// The durable dispatch-intent/outbox record (Tnsor-Labs/brokoli#7).
		// NodeID/Attempt stay at their zero values — this is a pipeline-level
		// outbox row, not a per-node one; see models.ExecutionAttempt's doc
		// comment. IdempotencyKey is the run ID itself: already a globally
		// unique, stable identity for this dispatch.
		outboxAttempt := &models.ExecutionAttempt{
			RunID:          accepted.ID,
			Status:         models.AttemptStatusQueued,
			IdempotencyKey: accepted.ID,
		}

		// Outbox pattern: the pending-run row, its run.created event, and its
		// durable execution-attempt record commit in one transaction.
		// Previously CreateRun and JobQueue.Enqueue below were two
		// independent, non-transactional calls — a crash between them left a
		// `pending` run in the store with nothing ever enqueued to execute
		// it, and no durable trace that dispatch was ever intended. Wrapping
		// the DB-side writes in one transaction closes that specific gap:
		// JobQueue.Enqueue can still fail (handled below) or the process can
		// still die before or during that call, but by the time this
		// transaction commits, a durable execution_attempts row already
		// exists recording the dispatch intent, making the run reconcilable
		// on restart (Tnsor-Labs/brokoli#9) instead of silently orphaned.
		if err := e.store.WithTx(func(tx *sql.Tx) error {
			if err := e.store.CreateRunTx(tx, accepted); err != nil {
				return fmt.Errorf("create pending run: %w", err)
			}
			if err := e.store.AppendEventTx(tx, createdEvent); err != nil {
				return fmt.Errorf("append run created event: %w", err)
			}
			if attemptStore, ok := e.store.(store.ExecutionAttemptStore); ok {
				if err := attemptStore.CreateExecutionAttemptTx(tx, outboxAttempt); err != nil {
					return fmt.Errorf("create execution attempt outbox record: %w", err)
				}
			}
			return nil
		}); err != nil {
			return "", err
		}
		// Outside the transaction on purpose. The run and its outbox
		// record must commit together for #7's reconcilability; a
		// provenance row is not part of that guarantee, and failing the
		// dispatch because it could not be written would trade an outage
		// for a reporting gap.
		recordRunAttribution(e.store, accepted.ID, opts.TriggeredBy)

		job := extensions.RunJob{
			ID:             runID,
			PipelineID:     pipelineID,
			RunID:          runID,
			OrgID:          pipe.OrgID,
			EnqueuedAt:     time.Now().UTC(),
			IdempotencyKey: runID,
		}
		if runParams != nil {
			job.Params = runParams
		}
		job.RequiredCapabilities = append([]string(nil), requiredCapabilities...)
		if err := e.JobQueue.Enqueue(job); err != nil {
			now := time.Now().UTC()
			accepted.Status = models.RunStatusFailed
			accepted.Error = "queue publication failed: " + err.Error()
			accepted.FinishedAt = &now
			if updateErr := e.store.UpdateRun(accepted); updateErr != nil {
				return "", fmt.Errorf("enqueue job: %v; mark run failed: %w", err, updateErr)
			}
			e.appendEvent(&models.RunEvent{
				RunID:     accepted.ID,
				EventType: models.RunEventTerminal,
				Payload: models.RunEventPayload{
					Status:     models.RunStatusFailed,
					FinishedAt: accepted.FinishedAt,
					Error:      accepted.Error,
				},
			})
			return "", fmt.Errorf("enqueue job: %w", err)
		}
		e.appendEvent(&models.RunEvent{
			RunID:     accepted.ID,
			EventType: models.RunEventQueued,
			Payload: models.RunEventPayload{
				Status: models.RunStatusPending,
			},
		})
		return runID, nil
	}

	// Default: run in-process (current behavior)
	runner := e.newRunRunner(pipe, requiredCapabilities)
	runner.orgID = pipe.OrgID
	runner.pipelineVersion = pipelineVersion
	if runParams != nil {
		runner.params = runParams
	}
	runner.parameters = resolvedParams
	// #241: the async path creates its run inside the runner, so the
	// provenance has to reach it the same way the trigger does.
	runner.triggeredBy = opts.TriggeredBy
	runner.parentRunID = opts.ParentRunID
	runner.parentNodeID = opts.ParentNodeID

	runner.preRunID = runID
	e.mu.Lock()
	e.active[runID] = runner
	e.mu.Unlock()

	// Acquire concurrency slot
	atomic.AddInt64(&e.RunsQueueWaiting, 1)
	e.runSem <- struct{}{}
	atomic.AddInt64(&e.RunsQueueWaiting, -1)

	// The run is recorded before the id is handed out: the caller answers
	// with it at once (202), and a client that asks for the run right away
	// must find it, not a 404 while the goroutine has yet to write it.
	if err := runner.startRun(time.Now().UTC()); err != nil {
		<-e.runSem
		e.mu.Lock()
		delete(e.active, runID)
		e.mu.Unlock()
		return "", err
	}
	atomic.AddInt64(&e.RunsTotal, 1)

	e.bg.Go(func() {
		defer func() { <-e.runSem }()
		defer func() {
			e.mu.Lock()
			delete(e.active, runID)
			e.mu.Unlock()
		}()
		run, err := runner.Execute()
		e.countRunOutcome(err)
		e.startDependents(run)
	})

	return runID, nil
}

func appendUniqueCapabilities(base, additional []string) []string {
	seen := make(map[string]struct{}, len(base)+len(additional))
	result := make([]string, 0, len(base)+len(additional))
	for _, capability := range append(base, additional...) {
		if capability == "" {
			continue
		}
		if _, ok := seen[capability]; ok {
			continue
		}
		seen[capability] = struct{}{}
		result = append(result, capability)
	}
	return result
}

// ExecuteQueuedRun executes a previously accepted run using its durable ID.
// Only the delivery that atomically transitions pending to running executes;
// duplicate deliveries return the existing run without repeating side effects.
func (e *Engine) ExecuteQueuedRun(runID, pipelineID string, params map[string]string) (*models.Run, error) {
	if e.closing() {
		return nil, ErrEngineClosed
	}
	accepted, err := e.store.GetRun(runID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: accepted run %s does not exist", ErrInvalidQueuedRun, runID)
		}
		return nil, fmt.Errorf("get accepted run: %w", err)
	}
	if accepted.PipelineID != pipelineID {
		return nil, fmt.Errorf("%w: run %s belongs to pipeline %s, not %s", ErrInvalidQueuedRun, runID, accepted.PipelineID, pipelineID)
	}
	if isTerminalRunStatus(accepted.Status) {
		return accepted, nil
	}
	if accepted.Status != models.RunStatusPending {
		return nil, fmt.Errorf("run %s is already %s", runID, accepted.Status)
	}

	pipe, err := e.store.GetPipeline(pipelineID)
	if err != nil {
		return e.failAcceptedRun(accepted, fmt.Errorf("get pipeline: %w", err))
	}
	// A pipeline can be turned back into a draft only by an admin editing
	// the row directly, but a run already sitting on the queue would
	// otherwise execute it. Fail the run rather than run unvalidated
	// work.
	if pipe.Draft {
		return e.failAcceptedRun(accepted, ErrPipelineIsDraft)
	}
	if ve := ValidatePipeline(pipe, e.Executors...); ve.HasErrors() {
		return e.failAcceptedRun(accepted, ve)
	}

	claimer, ok := e.store.(store.PendingRunClaimer)
	if !ok {
		return nil, fmt.Errorf("store does not support atomic queued-run claims")
	}
	startedAt := time.Now().UTC()
	traceID := common.NewID()

	// claimCtx carries the OpenTelemetry trace context for this run from
	// the claim attempt onward (Tnsor-Labs/brokoli#11): handed to the
	// Runner below as parentCtx so the run's execution span is a child of
	// (i.e. the same trace as) this claim span, rather than starting an
	// unrelated new trace once execution begins. claimSpan itself ends
	// here — only its trace/span-context metadata is propagated forward,
	// which remains valid for creating child spans even after End().
	claimCtx, claimSpan := tracing.Tracer().Start(context.Background(), "brokoli.run.claim",
		trace.WithAttributes(
			attribute.String("run_id", runID),
			attribute.String("pipeline_id", pipelineID),
		))
	claimed, err := claimer.ClaimPendingRun(runID, pipelineID, startedAt, traceID)
	if err != nil {
		claimSpan.RecordError(err)
		claimSpan.SetStatus(codes.Error, err.Error())
		claimSpan.End()
		return nil, fmt.Errorf("claim pending run: %w", err)
	}
	claimSpan.SetAttributes(attribute.Bool("claimed", claimed))
	if !claimed {
		claimSpan.End()
		existing, getErr := e.store.GetRun(runID)
		if getErr != nil {
			return nil, fmt.Errorf("get concurrently claimed run: %w", getErr)
		}
		if isTerminalRunStatus(existing.Status) {
			return existing, nil
		}
		return nil, fmt.Errorf("run %s was concurrently claimed", runID)
	}
	claimSpan.SetStatus(codes.Ok, "")
	claimSpan.End()
	common.SLog().Info("run claimed", common.RunAttr(runID), common.PipelineAttr(pipelineID), common.TraceAttr(traceID))

	accepted.Status = models.RunStatusRunning
	accepted.StartedAt = &startedAt
	accepted.TraceID = traceID
	accepted.Params = params
	e.appendEvent(&models.RunEvent{
		RunID:     runID,
		EventType: models.RunEventClaimed,
		Payload: models.RunEventPayload{
			Status:    models.RunStatusRunning,
			StartedAt: &startedAt,
			TraceID:   traceID,
			Params:    params,
		},
	})
	runner := e.newRunRunner(pipe)
	runner.orgID = pipe.OrgID
	runner.params = params
	runner.acceptedRun = accepted
	// Without this a WORKER's runner has no issuer, so a task input over
	// the inline row cap is refused ("this server issues no data
	// capabilities") instead of staged by reference -- in exactly the
	// deployment where remote dispatch, and therefore that whole path,
	// is the only thing that runs. runPipelineAsync sets it too; the two
	// constructors must agree, which is what
	// TestRunnerConstructorsPropagateTheSameEngineFields pins.
	runner.parentCtx = claimCtx

	// Register the runner as active BEFORE waiting for a concurrency slot,
	// not after. The run's status is already "running" from the claim
	// above, so a cancel (local or relayed) arriving during the semaphore
	// wait must be able to find the runner — under saturation that wait
	// can last minutes, and before this ordering a relayed cancel in that
	// window found nothing in e.active, was dropped, and the run later
	// executed to completion. Runner.Cancel is durable across the
	// pre-Execute window, so a cancel landing here is remembered and the
	// run finalizes as cancelled the moment it gets its slot.
	e.mu.Lock()
	e.active[runID] = runner
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.active, runID)
		e.mu.Unlock()
	}()

	atomic.AddInt64(&e.RunsQueueWaiting, 1)
	e.runSem <- struct{}{}
	atomic.AddInt64(&e.RunsQueueWaiting, -1)
	defer func() { <-e.runSem }()
	atomic.AddInt64(&e.RunsTotal, 1)

	_, executeErr := runner.Execute()
	e.countRunOutcome(executeErr)
	persisted, err := e.store.GetRun(runID)
	if err != nil {
		return nil, fmt.Errorf("verify terminal run state: %w", err)
	}
	if !isTerminalRunStatus(persisted.Status) {
		if executeErr != nil {
			return nil, fmt.Errorf("execute run: %v; durable status is %s", executeErr, persisted.Status)
		}
		return nil, fmt.Errorf("run execution returned without durable terminal state: %s", persisted.Status)
	}
	e.startDependents(persisted)
	return persisted, executeErr
}

func (e *Engine) failAcceptedRun(run *models.Run, cause error) (*models.Run, error) {
	now := time.Now().UTC()
	run.Status = models.RunStatusFailed
	run.Error = cause.Error()
	run.FinishedAt = &now
	if err := e.store.UpdateRun(run); err != nil {
		return nil, fmt.Errorf("%v; persist failed run: %w", cause, err)
	}
	e.appendEvent(&models.RunEvent{
		RunID:     run.ID,
		EventType: models.RunEventTerminal,
		Payload: models.RunEventPayload{
			Status:     models.RunStatusFailed,
			FinishedAt: run.FinishedAt,
			Error:      run.Error,
		},
	})
	return run, cause
}

// appendEvent persists a run/node-attempt lifecycle event. Failures are
// logged, not propagated — the events table is a dual-written, advisory
// projection source alongside runs/node_runs for this PR; making event
// persistence transactionally required is tracked as follow-up work
// (Tnsor-Labs/brokoli#7).
func (e *Engine) appendEvent(ev *models.RunEvent) {
	if err := e.store.AppendEvent(ev); err != nil {
		atomic.AddInt64(&e.EventsAppendFailed, 1)
		common.SLog().Warn("append run event failed",
			common.RunAttr(ev.RunID), common.NodeAttr(ev.NodeID),
			"event_type", ev.EventType, "error", err)
		return
	}
	atomic.AddInt64(&e.EventsAppended, 1)
}

func isTerminalRunStatus(status models.RunStatus) bool {
	switch status {
	case models.RunStatusSuccess, models.RunStatusFailed, models.RunStatusCancelled, models.RunStatusBlocked:
		return true
	default:
		return false
	}
}

// DryRun executes a pipeline with only the first N rows and returns node previews.
// Does not persist a real run — useful for editor preview.
func (e *Engine) DryRun(p *models.Pipeline, maxRows int) (map[string]*DryRunNodeResult, error) {
	// A preview (preview.go): it leaves no run behind and writes nothing
	// outside Brokoli. It used to execute the pipeline as a run, sinks
	// and hooks included, so previewing a pipeline overwrote its outputs
	// with the preview's rows.
	pv, err := e.PreviewPipeline(context.Background(), p, maxRows)
	if err != nil {
		return nil, err
	}
	results := make(map[string]*DryRunNodeResult, len(pv.Nodes))
	for _, n := range pv.Nodes {
		results[n.NodeID] = &DryRunNodeResult{NodeID: n.NodeID, Name: n.Name, Status: n.Status,
			Columns: n.Columns, Rows: n.Rows, Error: n.Error, Reason: n.Reason}
	}
	// Return partial previews alongside the execution error.
	if pv.Error != "" {
		return results, errors.New(pv.Error)
	}
	return results, nil
}

// DryRunNodeResult contains the preview data for one node.
type DryRunNodeResult struct {
	NodeID  string                   `json:"node_id"`
	Name    string                   `json:"name"`
	Status  string                   `json:"status"`
	Columns []string                 `json:"columns"`
	Rows    []map[string]interface{} `json:"rows"`
	Error   string                   `json:"error,omitempty"`
	// Reason says why the preview did not run the node (status "held" or
	// "not_run").
	Reason string `json:"reason,omitempty"`
}

// reusableOutcomes walks a run's lineage (ResumedFromRunID chain) and
// answers which nodes already have a durable, reusable outcome: succeeded
// (skippable), the condition decisions they durably made, and which run's
// artifact store holds each node's real output. Shared by ResumeRun and
// WakeParkedRun (#399) -- a woken run continues exactly the way a resume
// does, minus the new run row.
func (e *Engine) reusableOutcomes(pipe *models.Pipeline, oldRun *models.Run) (map[string]bool, map[string]bool, map[string]string, error) {
	// Find which nodes succeeded — they can be skipped. IR 2.1 condition
	// decisions are restored from durable completion events so resume cannot
	// select a different branch after variables or run metadata change.
	succeeded := make(map[string]bool)
	conditionResults := make(map[string]bool)
	artifactSourceRunIDs := make(map[string]string)
	conditionNodes := make(map[string]bool)
	unresolvedNodes := make(map[string]bool)
	for _, node := range pipe.Nodes {
		unresolvedNodes[node.ID] = true
		if node.Type == models.NodeTypeCondition {
			conditionNodes[node.ID] = true
		}
	}
	lineageRun := oldRun
	seenRuns := make(map[string]bool)
	for lineageRun != nil && len(unresolvedNodes) > 0 {
		if seenRuns[lineageRun.ID] {
			return nil, nil, nil, fmt.Errorf("cannot resume: cycle in run lineage at %s", lineageRun.ID)
		}
		seenRuns[lineageRun.ID] = true
		latest := latestNodeOutcome(lineageRun.NodeRuns)
		events, eventErr := e.store.ListEventsByRun(lineageRun.ID)
		if eventErr != nil {
			return nil, nil, nil, fmt.Errorf("load reusable node outcomes from run %s: %w", lineageRun.ID, eventErr)
		}
		type reuseEvent struct {
			reused        bool
			condition     *bool
			artifactRunID string
		}
		reuseEvents := make(map[string]reuseEvent)
		for _, event := range events {
			if event.Attempt == nil {
				continue
			}
			nr, ok := latest[event.NodeID]
			if !ok || nr.Attempt != *event.Attempt {
				continue
			}
			metadata := reuseEvents[event.NodeID]
			if event.EventType == models.AttemptSkipped && event.Payload.Reused {
				metadata.reused = true
				metadata.artifactRunID = event.Payload.ArtifactRunID
			}
			if (event.EventType == models.AttemptCompleted || event.EventType == models.AttemptSkipped) && event.Payload.ConditionResult != nil {
				selected := *event.Payload.ConditionResult
				metadata.condition = &selected
			}
			reuseEvents[event.NodeID] = metadata
		}

		for nodeID := range unresolvedNodes {
			nr, ok := latest[nodeID]
			if !ok {
				continue // carrying may have failed; inspect the ancestor
			}
			metadata := reuseEvents[nodeID]
			reusable := nr.Status == models.RunStatusSuccess || (nr.Status == models.RunStatusSkipped && metadata.reused)
			if reusable {
				if conditionNodes[nodeID] && models.IRVersionAtLeast(pipe.IRVersion, models.ConditionalEdgesIRVersion) {
					if metadata.condition == nil {
						return nil, nil, nil, fmt.Errorf("cannot resume: condition node %s has no durable routing decision", nodeID)
					}
					conditionResults[nodeID] = *metadata.condition
				}
				succeeded[nodeID] = true
				if metadata.reused {
					artifactSourceRunIDs[nodeID] = metadata.artifactRunID
				} else {
					artifactSourceRunIDs[nodeID] = lineageRun.ID
				}
			}
			// Any recorded non-reusable outcome belongs to this run and must
			// execute again; do not search past it for an older success.
			delete(unresolvedNodes, nodeID)
		}

		if lineageRun.ResumedFromRunID == "" {
			break
		}
		ancestor, ancestorErr := e.store.GetRun(lineageRun.ResumedFromRunID)
		if ancestorErr != nil {
			return nil, nil, nil, fmt.Errorf("load ancestor run %s: %w", lineageRun.ResumedFromRunID, ancestorErr)
		}
		lineageRun = ancestor
	}

	return succeeded, conditionResults, artifactSourceRunIDs, nil
}

// ResumeRun re-runs a failed run from the first failed node.
//
// Two correctness properties matter here, both fixed by Tnsor-Labs/brokoli#8:
//
//  1. It resumes the DAG the original run actually executed, not whatever
//     the live pipeline looks like now — resolved via
//     resolvePipelineForRun(oldRun.PipelineID, oldRun.PipelineVersion)
//     instead of e.store.GetPipeline, which always returns the current,
//     possibly-since-edited row.
//  2. Skipped nodes (those that already succeeded) get their REAL prior
//     output restored from the durable artifact store — see
//     Runner.restoreSkippedNodeOutput — instead of the previous behavior,
//     where a skipped node's entry in the in-memory outputs map was simply
//     never populated and its downstream consumer silently received an
//     empty dataset.
//
// The new run records its lineage back to oldRun via
// models.Run.ResumedFromRunID, and pins itself to the SAME PipelineVersion
// oldRun used — a resume-of-a-resume stays pinned to the original DAG
// snapshot, not whatever version happened to be live if oldRun itself had
// no recorded version.
func (e *Engine) ResumeRun(runID string) (*models.Run, error) {
	return e.resumeRun(runID, "")
}

// ResumeRunFromNode re-runs an earlier run from a node the operator chose,
// re-executing that node and every node downstream of it while reusing
// everything the earlier run already produced upstream of it.
//
// This is the "clear a task and it runs again, and so do its children"
// shape, in this project's model rather than Airflow's. ADR-028 records
// that re-doing a slice "must append a new attempt at that slice", and
// rejects Airflow's clear-and-mutate outright because mutating history
// contradicts the execution-attempt store's append-only choice. So this
// appends a NEW run and leaves the run it came from exactly as it was:
// lineage via models.Run.ResumedFromRunID, the same pointer an ordinary
// resume sets, plus a durable models.RunEventResumedFromNode event on the
// new run naming the node that was chosen.
//
// Unlike ResumeRun this accepts a run that SUCCEEDED. Re-running one
// branch after fixing the query behind it is the ordinary reason to reach
// for this, and refusing it would leave the operator editing the pipeline
// and re-running the whole thing. resumeFromNodeStatusError says what is
// refused and why.
func (e *Engine) ResumeRunFromNode(runID, nodeID string) (*models.Run, error) {
	if nodeID == "" {
		return nil, fmt.Errorf("resume from node: a node id is required")
	}
	return e.resumeRun(runID, nodeID)
}

// resumeFromNodeStatusError refuses by name the run statuses a node-scoped
// resume cannot act on, rather than returning a bare boolean the caller
// has to translate.
//
// Terminal runs are accepted: success, failed and cancelled all left a
// settled set of node outcomes behind, which is the whole input to
// reusableOutcomes. The rest are refused for two distinct reasons, and the
// messages keep them distinct: a live run has outcomes still in flight, so
// reusing them would race whatever is still writing them, while a blocked
// or skipped run never executed a node at all and so has nothing to resume
// from.
func resumeFromNodeStatusError(status models.RunStatus) error {
	switch status {
	case models.RunStatusSuccess, models.RunStatusFailed, models.RunStatusCancelled:
		return nil
	case models.RunStatusRunning, models.RunStatusPending, models.RunStatusWaiting:
		return fmt.Errorf("cannot resume from a node while the run is still %s: let it finish or cancel it first, so the outcomes this resume reuses are settled", status)
	case models.RunStatusBlocked, models.RunStatusSkipped:
		return fmt.Errorf("cannot resume from a node in a %s run: it never executed a node, so there is no earlier outcome to resume from", status)
	default:
		return fmt.Errorf("cannot resume from a node in a run with status %s", status)
	}
}

// descendantsInclusive returns the chosen node together with every node
// reachable from it by following edge direction.
//
// Edges whose endpoints are not both in the node set are skipped, the same
// way topoWaves builds its adjacency, so a dangling edge left by an edit
// cannot pull in a node that is not there.
//
// seen doubles as the visited set and the result, which is what makes this
// terminate on a cyclic graph and what makes a diamond correct: a node
// reachable by two paths is enqueued once, not twice. Validate refuses
// cycles at persistence, so the visited set is defence in depth rather
// than a case expected to arise.
func descendantsInclusive(pipe *models.Pipeline, start string) map[string]bool {
	known := make(map[string]bool, len(pipe.Nodes))
	for _, n := range pipe.Nodes {
		known[n.ID] = true
	}
	adj := make(map[string][]string)
	for _, edge := range pipe.Edges {
		if !known[edge.From] || !known[edge.To] {
			continue
		}
		adj[edge.From] = append(adj[edge.From], edge.To)
	}

	seen := map[string]bool{start: true}
	queue := []string{start}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, next := range adj[current] {
			if seen[next] {
				continue
			}
			seen[next] = true
			queue = append(queue, next)
		}
	}
	return seen
}

// dropReusedOutcomes removes every node in reRun from the three maps
// reusableOutcomes produced, so those nodes execute again instead of being
// restored from the earlier run.
//
// Clearing all three together is the contract, and it is worth saying why
// it is a contract rather than three independent lines.
//
// Only succeeded is load-bearing against today's call graph. Both of the
// other maps are proper subsets of it, because reusableOutcomes writes
// them only inside the same branch that sets succeeded[nodeID], and
// Runner.executeNode reads both only inside its skipNodes branch, which a
// node dropped from succeeded no longer enters. An entry left behind is
// therefore unreachable rather than dangerous, and mutation testing
// confirms exactly that: removing either delete alone changes no
// end-to-end behaviour.
//
// They are cleared regardless, and tested here directly, for two reasons.
// A map still keyed by a node that is about to re-execute is a trap for
// the next reader. And the safety currently rests on where one read
// happens to sit, which is not a property this function should depend on:
// engine/wait.go already populates the same two maps on a Runner by the
// same route, so the invariant has more than one place to be broken from.
func dropReusedOutcomes(reRun map[string]bool, succeeded, conditionResults map[string]bool, artifactSourceRunIDs map[string]string) {
	for id := range reRun {
		delete(succeeded, id)
		delete(conditionResults, id)
		delete(artifactSourceRunIDs, id)
	}
}

// resumeRun is the shared body of ResumeRun and ResumeRunFromNode. An
// empty fromNodeID is the plain resume, whose behaviour is unchanged.
func (e *Engine) resumeRun(runID, fromNodeID string) (*models.Run, error) {
	if e.closing() {
		return nil, ErrEngineClosed
	}
	oldRun, err := e.store.GetRun(runID)
	if err != nil {
		return nil, fmt.Errorf("get run: %w", err)
	}
	if fromNodeID == "" {
		if oldRun.Status != models.RunStatusFailed {
			return nil, fmt.Errorf("can only resume failed runs (current: %s)", oldRun.Status)
		}
	} else if err := resumeFromNodeStatusError(oldRun.Status); err != nil {
		return nil, err
	}

	pipe, err := e.resolvePipelineForRun(oldRun.PipelineID, oldRun.PipelineVersion)
	if err != nil {
		return nil, fmt.Errorf("resolve pipeline definition for resume: %w", err)
	}

	// Prefer the exact version oldRun was pinned to. For a legacy run with
	// no recorded version (resolvePipelineForRun fell back to the live
	// pipeline above), pin the NEW resumed run to a freshly resolved
	// version instead of propagating the same "unknown" state forward —
	// this progressively closes the gap so a resume-of-this-resume is
	// pinned even though oldRun itself wasn't.
	newRunVersion := oldRun.PipelineVersion
	if newRunVersion <= 0 {
		if v, verr := resolveRunPipelineVersion(e.store, pipe); verr == nil {
			newRunVersion = v
		}
	}

	// The chosen node must exist in the DAG this run actually executed,
	// not in the live pipeline, which may have been edited since.
	var reRun map[string]bool
	if fromNodeID != "" {
		known := false
		for _, n := range pipe.Nodes {
			if n.ID == fromNodeID {
				known = true
				break
			}
		}
		if !known {
			return nil, fmt.Errorf("cannot resume from node %q: the pipeline version this run executed (version %d) has no such node", fromNodeID, oldRun.PipelineVersion)
		}
		reRun = descendantsInclusive(pipe, fromNodeID)
	}

	succeeded, conditionResults, artifactSourceRunIDs, err := e.reusableOutcomes(pipe, oldRun)
	if err != nil {
		return nil, err
	}

	// Drop the chosen node and its descendants from everything the resume
	// would otherwise reuse, so they execute again.
	//
	dropReusedOutcomes(reRun, succeeded, conditionResults, artifactSourceRunIDs)

	runner := e.newRunRunner(pipe)
	runner.orgID = pipe.OrgID
	runner.skipNodes = succeeded
	runner.conditionResults = conditionResults
	runner.artifactSourceRunIDs = artifactSourceRunIDs
	runner.params = oldRun.Params
	runner.resumedFromRunID = oldRun.ID
	// #241: a resume is a retry of an existing run. The person who asked
	// for it is not known here -- ResumeRun takes only a run id -- so the
	// kind is recorded without a name rather than inheriting the original
	// run's, which would credit the resume to whoever started the run
	// that failed.
	runner.triggeredBy = &models.RunAttribution{Kind: models.RunTriggerKindRetry}
	// ADR-028: a resume processes the slice the failed run was
	// responsible for, so the original's data interval carries over. The
	// TRIGGER deliberately does not -- a resumed run with trigger
	// "scheduled" would collide with the original on the scheduled-
	// dispatch unique index, and ResumedFromRunID already records the
	// provenance a resume has.
	runner.intervalStart = oldRun.DataIntervalStart
	runner.intervalEnd = oldRun.DataIntervalEnd
	runner.pipelineVersion = newRunVersion

	run, err := runner.Execute()
	e.startDependents(run)
	// Record the choice on the new run even when it went on to fail: the
	// question "why did this run start here" is asked most often about a
	// run that did not work out.
	if run != nil && fromNodeID != "" {
		e.appendEvent(&models.RunEvent{
			RunID:     run.ID,
			NodeID:    fromNodeID,
			EventType: models.RunEventResumedFromNode,
		})
	}
	return run, err
}

type runResult struct {
	run *models.Run
	err error
}
