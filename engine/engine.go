package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/datacap"
	"github.com/Tnsor-Labs/brokoli/pkg/fairqueue"
	"github.com/Tnsor-Labs/brokoli/store"
)

// Engine manages pipeline execution and event broadcasting.
type Engine struct {
	store         store.Store
	eventCh       chan models.Event
	mu            sync.RWMutex
	active        map[string]*Runner
	maxConcurrent int
	slots         *fairqueue.Slots    // for the runs of this process
	VarStore      VariableStore       // for resolving ${var.key}
	ConnResolver  *ConnectionResolver // for resolving conn_id → URI
	// SecretStores resolves secret:// references (ADR-041); nil when the
	// store has no secret stores. The API uses it to test a store.
	SecretStores *SecretStoreResolver
	Executors    []extensions.NodeExecutor       // enterprise: K8s, Docker, etc.
	Notifier     extensions.NotificationProvider // enterprise: Slack, PagerDuty, etc.
	JobQueue     extensions.JobQueue             // nil = run in-process (default)

	// StartRun starts the runs this engine decides on by itself, those of
	// a finished run's dependents, for a host that has its own way to
	// place a run. The run must be created with opts.RunID. Nil uses
	// JobQueue, or runs in process without one.
	StartRun func(pipelineID string, opts RunOptions) error
	// PlaceResumed says, for a host that sets StartRun, where a resumed run of
	// pipe goes. Without it one stays in this process.
	PlaceResumed func(pipe *models.Pipeline) ResumePlace
	// NoFanOut is set on an engine that executes another server's runs:
	// that server calls StartDependents when it hears of the end of one.
	NoFanOut bool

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

	// UnitJobQueue sends the units of a source that is read in units
	// (extensions.UnitReader) to other workers. Set it only to a queue whose
	// workers have executors of their own and advertise
	// extensions.UnitDispatcher.Capabilities: a unit that no worker can take
	// waits until its node times out. Nil reads them where the run is.
	UnitJobQueue extensions.JobQueue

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

	// PipelineApplier saves the pipelines a generator returns (ADR-050
	// phase 4). The server sets it, and a worker that can send them to its
	// server; nil in a process that cannot save pipelines, where an
	// apply_pipelines node fails and says so.
	PipelineApplier PipelineApplier
	// AppliesForWorkers is set where the server takes generators' results
	// from the workers it hands runs to (ApplyForWorker). Without it, a
	// generator that would go to a worker does not start.
	AppliesForWorkers bool
	// Generators finds the generators that a finished run's outputs may
	// start. Nil starts none.
	Generators GeneratorLister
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
	shutdown chan struct{}
	// sweeping says that StartPendingRedispatchSweep runs here.
	sweeping  atomic.Bool
	closeOnce sync.Once
	bg        sync.WaitGroup
	lineage   *lineageQueue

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
	// test asserting the "genuinely orphaned, act now" path wants. Zero also
	// disables the second look of confirmOwnerless.
	RecoveryMinRunAge time.Duration

	// ownerless is when recovery first saw that a run has no owner.
	ownerless struct {
		sync.Mutex
		since map[string]time.Time
	}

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
	// a concurrency slot, i.e. dispatch backlog depth (brokoli_active_runs
	// only reports runs that already have one). See takeSlot.
	RunsQueueWaiting int64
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
		lineage:                       newLineageQueue(),
		eventCh:                       make(chan models.Event, eventBuf),
		active:                        make(map[string]*Runner),
		maxConcurrent:                 maxC,
		slots:                         fairqueue.NewSlots(maxC, fairqueue.TenantLimit()),
		ArtifactStore:                 NewLocalDiskArtifactStore(artifactDir),
		SpillThresholdBytes:           spillThreshold,
		StreamThresholdBytes:          streamThreshold,
		PaginationCheckpointStore:     NewLocalDiskPaginationCheckpointStore(checkpointDir),
		InstanceID:                    common.NewID(),
	}
}

// ErrEngineClosed is returned by run dispatch after Close has been called.
var ErrEngineClosed = errors.New("engine: closed")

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
	e.mu.Unlock()
	e.slots.Resize(n)
}

// takeSlot waits until pipe may run one more time in this process, in its
// tenant's turn, and returns what gives the slot back.
func (e *Engine) takeSlot(pipe *models.Pipeline) (release func()) {
	atomic.AddInt64(&e.RunsQueueWaiting, 1)
	defer atomic.AddInt64(&e.RunsQueueWaiting, -1)
	return e.slots.Acquire(tenantOf(pipe))
}

// tenantOf returns for whom the runs of pipe take turns with others (ADR-052):
// its organization, or its workspace on a server without organizations.
func tenantOf(pipe *models.Pipeline) string { return cmp.Or(pipe.OrgID, pipe.WorkspaceID) }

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

// appendEvent is Runner.appendEvent for a run that no runner has.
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
