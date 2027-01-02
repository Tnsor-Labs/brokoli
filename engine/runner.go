package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/datacap"
	"github.com/Tnsor-Labs/brokoli/pkg/tracing"
	"github.com/Tnsor-Labs/brokoli/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Runner executes a single pipeline run.
type Runner struct {
	store        store.Store
	eventCh      chan<- models.Event
	varStore     VariableStore       // for ${var.key} resolution
	connResolver *ConnectionResolver // for conn_id → URI
	ctx          context.Context
	cancel       context.CancelFunc

	// referenceConfigs holds each node's config as it was before connection
	// resolution wrote credentials into it (node ID → config). Work sent to
	// another machine carries this one, and that machine resolves the
	// connection itself, so credentials never travel in a work order (#753).
	referenceConfigs sync.Map

	// cancelMu guards cancel/preCancelled so Cancel is durable across the
	// window before Execute creates r.ctx. Without it, a Cancel that lands
	// while the runner is registered in Engine.active but not yet executing
	// (RunPipeline's pre-goroutine registration; ExecuteQueuedRun waiting on
	// the concurrency semaphore, which under saturation can be minutes) hit
	// a nil r.cancel and was silently lost — the run then executed to
	// completion as if never cancelled.
	cancelMu     sync.Mutex
	preCancelled bool
	run          *models.Run
	pipe         *models.Pipeline
	// instancesUsed is the running total of mapped instances this run has
	// discovered across every node and every level of group nesting, charged
	// against the run-wide budget (ADR-050 phase 2c). Atomic because nested
	// groups fan out inside parallel item goroutines, so fanOut charges it
	// from several goroutines at once.
	instancesUsed atomic.Int64
	// reused are the nodes that are not executed, with whose output stands
	// in for theirs.
	reused map[string]ReusedNode
	// decided are the decisions of condition nodes that only run again for
	// their output: the nodes after them ran, or not, because of these.
	decided map[string]bool
	// recorded has the nodes a woken run has records of, from before it
	// parked. What they say stands: a node that is skipped now, because it
	// had succeeded or its branch is inactive, needs no other.
	recorded      map[string]bool
	dryRun        bool
	dryRunMaxRows int
	// dryRunResults is written through recordDryRun, under dryRunMu:
	// nodes run at once.
	dryRunResults map[string]*DryRunNodeResult
	dryRunMu      sync.Mutex
	// logs batches the log lines nodes write concurrently (logBatcher).
	logs   logBatcher
	params map[string]string // legacy untyped runtime params (ADR-032 section 3)
	// parameters is the resolved, typed run-parameter snapshot (ADR-032
	// rollout step 4, issue #439): validated and defaulted by
	// taskinterface.ResolveParameters against Pipeline.Parameters before
	// this run was created. Nil when the pipeline declares no typed
	// parameters.
	parameters map[string]any
	// dataCapIssuer mints the data-plane capabilities a remotely
	// dispatched task presents to fetch its input (ADR-033 section 6).
	// Nil on a server that issues none, which is a named refusal at
	// dispatch rather than a silent fallback.
	dataCapIssuer *datacap.Issuer
	varCtx        *VariableContext
	preRunID      string // pre-generated run ID (for registration before Execute)
	trigger       string // what created this run ("scheduled", "" = manual)
	// triggeredBy is the provenance record (#241): what started this run
	// and, when a person did, who. Nil means not recorded.
	triggeredBy *models.RunAttribution
	// parentRunID/parentNodeID link a child run to the `call` node that
	// started it (ADR-050 phase 3). Empty for a run not started by a call.
	parentRunID   string
	parentNodeID  string
	intervalStart *time.Time // ADR-028 data interval, stamped by the dispatcher
	intervalEnd   *time.Time
	acceptedRun   *models.Run                     // queued run already persisted and atomically claimed
	orgID         string                          // tenant isolation for WebSocket events
	alertRaised   bool                            // guards raiseFailureAlert against double-firing
	traceID       string                          // distributed tracing correlation ID
	executors     []extensions.NodeExecutor       // enterprise: external executors (K8s, Docker)
	notifier      extensions.NotificationProvider // enterprise: Slack, PagerDuty, etc.
	// instanceID is that of the Runner's Engine. It holds the claims of the
	// attempts that this Runner starts.
	instanceID string

	// instanceJobQueue is this Runner's Engine's InstanceJobQueue (ADR-017),
	// nil by default — see that field's doc comment. Non-nil opts dynamic-
	// expansion instances into remote dispatch instead of local execution.
	instanceJobQueue extensions.JobQueue
	unitJobQueue     extensions.JobQueue // Engine.UnitJobQueue

	// secretsID replaces the run's id in secretsKey, for a runner that does
	// a part of a run.
	secretsID  string
	redactions *redactionSet // see holdSecrets
	// requiredCapabilities is copied onto every physical WorkOrder emitted by
	// this run so Nodus can place it only on compatible workers.
	requiredCapabilities []string

	// expansionResults caches a dynamic-expansion item's successful output
	// across that same expansion node's own retry attempts within this run
	// (Tnsor-Labs/brokoli#90 M3, ADR-015 §6's "retry without rerunning
	// successful siblings" guarantee) — keyed nodeID -> instanceKey. Scoped
	// to this Runner's lifetime (one run): it survives a node-level retry
	// within the same process, not a process crash, since the actual item
	// output isn't durably persisted anywhere per-instance today (only
	// models.ExpansionInstance's status/row-count metadata is) — true
	// crash-survivable per-item retry needs durable per-instance output
	// storage, deferred to #90 M3's larger per-instance dispatch work, same
	// as #143's paginated-source case.
	//
	// unitPlans keeps how a source's read was divided, for the same retries:
	// the results above belong to the units of one plan, and the source may
	// have changed by the next.
	unitPlans          sync.Map // item scope + node ID -> *extensions.UnitPlan
	expansionResultsMu sync.RWMutex
	filesRead          sync.Map // node ID -> *models.FileRead (file_archive.go)
	expansionResults   map[string]map[string]*common.DataSet

	// pipelineVersion pins a freshly created run (acceptedRun == nil) to the
	// store.PipelineVersion snapshot it was resolved against — see
	// Engine.resolveRunPipelineVersion and models.Run.PipelineVersion.
	// Ignored when acceptedRun != nil; that run's PipelineVersion was
	// already set (and persisted) when it was accepted.
	pipelineVersion int

	// resumedFromRunID is set by Engine.ResumeRun to the run ID being
	// resumed. It serves two purposes: it becomes models.Run.ResumedFromRunID
	// on the new run (lineage), and it is the run ID Runner reads durable
	// artifacts from when restoring a skipped node's output — a skipped
	// node's artifact was written under the ORIGINAL run's ID, not this new
	// run's ID. Empty for a run that is not a resume.
	resumedFromRunID string

	// artifactStore persists/restores durable node-output artifacts. See
	// ArtifactStore and Runner.restoreSkippedNodeOutput. Nil disables both
	// writing artifacts on node success and restoring them on resume (any
	// resume attempt against a nil artifactStore that needs to restore a
	// node with downstream consumers fails loudly rather than silently
	// substituting empty data).
	artifactStore    ArtifactStore
	nativeADBCWorker NativeADBCRunner

	// waitInPlace: see Engine.WaitInPlace. waitingSince: see waitDeadline.
	waitInPlace  bool
	waitingSince sync.Map // item scope and node ID -> time.Time
	failedCalls  sync.Map // the child runs that a `call` has failed with

	// What a woken run goes on with: the attempts that parked, by node, and
	// the items of its mapped nodes (group_park.go). parkedItems has the
	// records of the items that parked in this runner.
	parkedAttempts map[string]models.NodeRun
	earlierItems   func() (map[instanceRef]*models.ExpansionInstance, error)
	parkedItems    sync.Map // instanceRef -> *models.ExpansionInstance
	itemProgress   sync.Map // item scope -> *itemProgress
	stepWaits      stepWaits

	// callStarter starts the child run a `call` node needs (ADR-050 phase 3).
	// The Engine sets it in configureRunner; nil in a process that cannot
	// start runs, where a call node fails rather than silently doing nothing.
	callStarter CallStarter

	// pipelineApplier saves the pipelines an apply_pipelines node is given;
	// nil where that is not possible. generatorInputs is the fingerprint of
	// what those pipelines were made from, by the node's ID.
	pipelineApplier PipelineApplier
	generatorInputs sync.Map

	// spillThreshold is the estimated encoded size at or above which a
	// node's output is written to the artifact store instead of being held
	// in memory for the rest of the run (Tnsor-Labs/brokoli#38). Zero uses
	// DefaultSpillThresholdBytes; negative disables spilling.
	spillThreshold int64
	// streamThreshold is the ADR-019 reference-passing engagement size —
	// see Engine.StreamThresholdBytes.
	streamThreshold int64

	// checkpointStore persists/restores mid-pagination progress for
	// source_api nodes using execution().checkpoint_every. See
	// PaginationCheckpointStore and runSourceAPI. Nil
	// disables checkpointing entirely — a node with checkpoint_every set
	// against a nil checkpointStore just runs the full paginated fetch
	// every attempt, exactly like before issue #41 M2 existed.
	checkpointStore PaginationCheckpointStore

	// parentCtx, when set, is the context Execute derives r.ctx from instead
	// of context.Background() — used to propagate an OpenTelemetry trace
	// context into the run so a run claimed via Engine.ExecuteQueuedRun
	// stays in the same trace as the claim span that preceded it
	// (Tnsor-Labs/brokoli#11). Nil for runs that start their own trace (the
	// common RunPipeline/RunPipelineAsync in-process case).
	parentCtx context.Context

	// metrics carries pointers to Engine's node-attempt/event-append
	// counters (Tnsor-Labs/brokoli#11). Nil-safe throughout — see
	// incrMetric — so a Runner without one (DryRun, or a test constructing
	// Runner directly) simply skips these increments.
	metrics *runnerMetrics

	// profileWG lets a test wait for saveNodeProfile's background goroutine
	// to finish before asserting on the store. Nil in production — the
	// profile write is intentionally fire-and-forget off the run's own
	// critical path, with nothing in production waiting on it.
	profileWG *sync.WaitGroup

	// lineageGaps announces a missing lineage profile or provenance record
	// once per run instead of once per node. Zero value ready; see
	// lineage_gap.go for why a gap has to be visible on the run at all.
	lineageGaps lineageGaps

	// onStart and onEnd tell the engine that the run began and that Execute
	// is done with it, whatever its status then is. Nil for a preview.
	onStart, onEnd func(*models.Pipeline, *models.Run)
}

// NewRunner creates a runner for the given pipeline.
func NewRunner(s store.Store, eventCh chan<- models.Event, pipe *models.Pipeline, vs VariableStore, cr *ConnectionResolver, execs []extensions.NodeExecutor, notifier extensions.NotificationProvider, instanceID string, instanceJobQueue extensions.JobQueue, requiredCapabilities ...[]string) *Runner {
	r := &Runner{
		varStore:         vs,
		connResolver:     cr,
		executors:        execs,
		notifier:         notifier,
		store:            s,
		eventCh:          eventCh,
		pipe:             pipe,
		instanceID:       instanceID,
		instanceJobQueue: instanceJobQueue,
	}
	if len(requiredCapabilities) > 0 {
		r.requiredCapabilities = append([]string(nil), requiredCapabilities[0]...)
	}
	return r
}

// Cancel stops a running pipeline. Safe to call at any point in the
// runner's lifecycle: before Execute has created the run context, the
// cancellation is remembered and applied the moment the context exists.
func (r *Runner) Cancel() {
	r.cancelMu.Lock()
	r.preCancelled = true
	cancel := r.cancel
	r.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Execute runs the pipeline end-to-end.
func (r *Runner) Execute() (run *models.Run, err error) {
	base := context.Background()
	if r.parentCtx != nil {
		// Propagates the trace context from whatever preceded this Execute
		// call (e.g. Engine.ExecuteQueuedRun's claim span) so the whole run
		// lifecycle — claim through completion — is one OpenTelemetry trace
		// (Tnsor-Labs/brokoli#11) instead of an isolated one starting here.
		base = r.parentCtx
	}
	// Warm code workers are shared only within one workspace (codeexec.WithTenant).
	if r.orgID != "" || r.workspaceID() != "" {
		base = codeexec.WithTenant(base, r.orgID+"/"+r.workspaceID())
	}
	spanCtx, span := tracing.Tracer().Start(base, "brokoli.run.execute",
		trace.WithAttributes(attribute.String("pipeline_id", r.pipe.ID)))
	// Also covers a run that returns without a final status (a wait node
	// parking it): its lines are stored before Execute returns.
	defer r.flushLogs()
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		} else {
			span.SetStatus(codes.Ok, "")
		}
		span.End()
	}()

	r.cancelMu.Lock()
	r.ctx, r.cancel = context.WithCancel(spanCtx)
	if r.preCancelled {
		// A Cancel arrived before the run context existed (see Cancel).
		// Cancelling the fresh context up front routes the whole execution
		// through the standard cancellation exits: the pre-node ctx checks
		// fire immediately and the run finalizes as cancelled.
		r.cancel()
	}
	r.cancelMu.Unlock()
	defer r.cancel()
	// Reclaim the run's transient blob scratch once it is terminal
	// (Tnsor-Labs/brokoli#215) — see TransientBlobJanitor. Registered
	// before the run row exists, so the helper no-ops if Execute bails
	// early, and it skips non-terminal exits: an unsettled outcome (e.g.
	// a persist failure mid-finalize) keeps its state for recovery.
	defer r.reclaimTransientBlobs()

	now := time.Now().UTC()
	switch {
	case r.acceptedRun != nil:
		r.run = r.acceptedRun
		r.traceID = r.run.TraceID
		r.parameters = r.run.Parameters
		if r.run.StartedAt != nil {
			now = *r.run.StartedAt
		}
	case r.run != nil:
		// startRun already recorded it (the asynchronous path, before it
		// answered with the run's id).
		if r.run.StartedAt != nil {
			now = *r.run.StartedAt
		}
	default:
		if err := r.startRun(now); err != nil {
			return nil, err
		}
	}
	// Persist the physical plan as-decided for this run (ADR-015, #90 M2),
	// once the run row exists so the FK parent is present. Best-effort and
	// optional-capability: a store that doesn't implement PhysicalPlanStore
	// (e.g. a hand-written one that hasn't opted in yet) simply skips it,
	// and a save failure must never fail the run — the plan is for audit
	// and recovery, not execution.
	r.savePhysicalPlan()
	// Persist the run's physical instances once execution finishes, by
	// every exit path (success, failure, cancellation). Best-effort and
	// optional-capability, like the plan save: the durable per-instance
	// record (ADR-015 point 3, #90 M3) that GET /runs/{id}/instances
	// reads authoritatively and that dispatch will later lease against.
	defer r.savePhysicalInstances()
	// The credentials this run resolved are forgotten when it ends, by
	// every exit path. Registered after savePhysicalInstances, so it runs
	// before it; nothing after the run records text through the set.
	defer r.holdSecrets()()
	span.SetAttributes(attribute.String("run_id", r.run.ID), attribute.String("trace_id", r.traceID))
	common.SLog().Info("run started",
		common.RunAttr(r.run.ID), common.PipelineAttr(r.pipe.ID), common.TraceAttr(r.traceID))

	r.emit(models.Event{Type: models.EventRunStarted, RunID: r.run.ID, PipelineID: r.pipe.ID})
	if r.onStart != nil {
		r.onStart(r.pipe, r.run)
	}
	if r.onEnd != nil {
		defer func() { r.onEnd(r.pipe, r.run) }()
	}
	if r.parkedAttempts == nil {
		r.fireHook("on_start", nil) // a woken run started before it parked
	}

	r.resolveVariablesWith(r.params, now)

	// The watcher sees a cancel that is asked for while nodes run;
	// runNodes sees one before it starts more.
	defer r.startCancelIntentWatcher()()

	// Large outputs are written to the artifact store and read back when a
	// node needs them, not held for the whole run (Tnsor-Labs/brokoli#38).
	if err = r.runAgainWhatIsLost(); err == nil {
		err = r.runNodes(r.newOutputs())
	}
	switch parked, isParked := errors.AsType[*WaitParkError](err); {
	case r.ctx.Err() != nil:
		return r.run, r.finalizeCancelled()
	case isParked:
		return r.run, r.parkRun(parked)
	case err != nil:
		return r.run, r.failRun(err)
	default:
		return r.run, r.succeedRun()
	}
}

func (r *Runner) succeedRun() error {
	finishTime := time.Now().UTC()
	// Before the run is marked successful, so the next one does not find the
	// files still there.
	r.archiveFiles(r.ctx)
	r.flushLogs()
	r.run.Status = models.RunStatusSuccess
	r.run.FinishedAt = &finishTime
	// Recovery writes why it put a run back on the queue into run.Error (see
	// recovery_requeue.go). That is about the execution that was
	// interrupted, not this one; the run.recovery_requeued event keeps it.
	r.run.Error = ""
	crashAt(crashPointBeforeRunTerminalPersist, "")
	if err := r.storeState(stateEvent(r.run, models.RunEventTerminal)); err != nil {
		return fmt.Errorf("persist successful run: %w", err)
	}
	crashAt(crashPointAfterRunTerminalPersist, "")
	commitConnectorState(r.store, r.run)
	r.emit(models.Event{Type: models.EventRunCompleted, RunID: r.run.ID, PipelineID: r.pipe.ID, Status: models.RunStatusSuccess})
	r.fireHook("on_success", nil)
	r.sendNotification("run.completed", "info", fmt.Sprintf("Pipeline \"%s\" completed", r.pipe.Name), "Run finished successfully")
	NotifyPipelineEvent(r.pipe, r.run, "run.completed", "")
	common.SLog().Info("run finished", common.RunAttr(r.run.ID), common.PipelineAttr(r.pipe.ID),
		"status", models.RunStatusSuccess)
	return nil
}

// executeNode runs one node to its end: it reuses, retries and records it,
// and hands its output on. The decision is a condition node's, for its edges.
func (r *Runner) executeNode(node models.Node, outputs *nodeOutputs, edgeStates []edgeResolution, readyAt time.Time) (*bool, error) {
	if _, ok := r.reused[node.ID]; ok {
		return r.reuseNode(node, outputs, readyAt)
	}
	prepared, err := r.prepareNode(node)
	if err != nil {
		return nil, err
	}
	node = prepared.Node
	r.referenceConfigs.Store(node.ID, prepared.reference)
	// A step that waits had its input in its first call.
	goesOn := r.stepWaits.has(node.ID)
	in := &nodeInputs{edges: edgeStates}
	if !goesOn {
		if in, err = r.resolveInputs(node, outputs, edgeStates); err != nil {
			return nil, err
		}
	}
	policy := r.attemptPolicyOf(node)
	r.emit(models.Event{Type: models.EventNodeStarted, RunID: r.run.ID, NodeID: node.ID})

	for number := r.parkedAttempts[node.ID].Attempt; ; number++ {
		attempt, err := r.beginAttempt(prepared, number, readyAt)
		if err != nil {
			return nil, err
		}
		result, cause := attempt.execute(in, outputs, policy.timeout)
		if cause == nil {
			if decision, ok := r.decided[node.ID]; ok {
				result.condition = &decision
			}
			if goesOn {
				// For the record of what the node was made from.
				if err := r.restoreInputs(node, outputs, edgeStates); err != nil {
					attempt.log(models.LogLevelWarning, nil, "Could not read the input again: %v", err)
				}
			}
			if err := attempt.succeed(result, in, outputs); err != nil {
				return nil, err
			}
			return result.condition, nil
		}

		if parked, ok := errors.AsType[*WaitParkError](cause); ok {
			if err := attempt.park(parked); err != nil {
				return nil, err
			}
			return nil, cause
		}

		if err := attempt.fail(cause); err != nil {
			return nil, err
		}
		attempt.log(models.LogLevelWarning,
			map[string]string{"error": cause.Error(), "duration_ms": fmt.Sprint(attempt.record.DurationMs)},
			"Attempt %d/%d failed: %v", number+1, policy.retries+1, cause)
		if number >= policy.retries || !attempt.mayRetry(cause) {
			return nil, r.nodeFailed(node, number+1, policy, cause)
		}
		if err := r.waitForRetry(node, number+1, policy, cause); err != nil {
			return nil, err
		}
		if goesOn {
			goesOn = false
			if err := r.restoreInputs(node, outputs, edgeStates); err != nil {
				return nil, err
			}
			if in, err = r.resolveInputs(node, outputs, edgeStates); err != nil {
				return nil, err
			}
		}
	}
}

// nodeFailed announces a node that is not tried again.
func (r *Runner) nodeFailed(node models.Node, attempts int, policy attemptPolicy, cause error) error {
	r.logWithTrace(node.ID, models.LogLevelError, "", policy.retries, nil,
		"Node %s failed after %d attempt(s): %v", node.Name, attempts, cause)
	r.emit(models.Event{Type: models.EventNodeFailed, RunID: r.run.ID, NodeID: node.ID, Error: cause.Error()})
	common.SLog().Error("node failed",
		common.RunAttr(r.run.ID), common.NodeAttr(node.ID), "attempts", attempts, "error", r.masked(cause))
	// A node stopped by a cancel did not fail on its own, and a cancelled
	// run calls no failure hook at all.
	if r.ctx.Err() == nil {
		r.fireHook("on_node_failure", map[string]string{
			"node_id": node.ID, "node": node.Name, "error": r.redact(cause.Error()),
		})
	}
	return fmt.Errorf("node %s (%s) failed: %w", node.Name, node.ID, cause)
}

// renewAttemptLease keeps the short claim on an attempt until ctx is done
// (Tnsor-Labs/brokoli#90 M3). The interval is well below the length of the
// claim, so one renewal that comes late does not cost it, and one that fails
// is tried again: the database may be back. When a renewal is refused, somebody
// else took the attempt over, which only a recovery that found this process
// dead does. That is logged and not more: the end of the attempt is then
// refused in the same way.
func (r *Runner) renewAttemptLease(ctx context.Context, attemptStore store.ExecutionAttemptStore, nodeID, instanceKey string, attempt int, fencingGen int64) {
	ticker := time.NewTicker(attemptRenewInterval)
	defer ticker.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ok, err := attemptStore.RenewLease(r.run.ID, nodeID, instanceKey, attempt, r.instanceID, fencingGen, store.DefaultLeaseDuration)
			if err == nil && !ok {
				r.log(nodeID, models.LogLevelWarning, "Attempt %d is no longer claimed by this process: recovery has ended it", attempt)
				return
			}
			if err != nil && !failing {
				r.log(nodeID, models.LogLevelWarning, "Failed to renew the claim on attempt %d, trying again: %v", attempt, err)
			}
			failing = err != nil
		}
	}
}

func (r *Runner) persistSkippedNode(node models.Node, readyAt time.Time) error {
	r.log(node.ID, models.LogLevelInfo, "Skipping node %s: all incoming edges are inactive", node.Name)
	return r.persistSkippedOutcome(node, readyAt, false, nil, "")
}

func (r *Runner) persistSkippedOutcome(node models.Node, readyAt time.Time, reused bool, conditionResult *bool, artifactRunID string) error {
	if r.recorded[node.ID] {
		return nil
	}
	if r.dryRun {
		r.recordDryRun(&DryRunNodeResult{NodeID: node.ID, Name: node.Name, Status: string(models.RunStatusSkipped)})
		return nil
	}

	nr := &models.NodeRun{
		ID:      common.NewID(),
		RunID:   r.run.ID,
		NodeID:  node.ID,
		Status:  models.RunStatusSkipped,
		Attempt: 0,
		ReadyAt: &readyAt,
		TraceID: r.traceID,
	}
	attempt := 0
	event := models.RunEvent{
		RunID:     r.run.ID,
		NodeID:    node.ID,
		Attempt:   &attempt,
		EventType: models.AttemptSkipped,
		Payload: models.RunEventPayload{
			Status:          models.RunStatusSkipped,
			NodeRunID:       nr.ID,
			ReadyAt:         nr.ReadyAt,
			TraceID:         nr.TraceID,
			ConditionResult: conditionResult,
			Reused:          reused,
			ArtifactRunID:   artifactRunID,
		},
	}
	if err := r.withTx(func(tx *sql.Tx) error {
		if err := r.store.CreateNodeRunTx(tx, nr); err != nil {
			return err
		}
		return r.store.AppendEventTx(tx, &event)
	}); err != nil {
		return fmt.Errorf("persist skipped node %s: %w", node.Name, err)
	}
	r.metrics.incrEventsAppended()
	r.emit(models.Event{Type: models.EventNodeCompleted, RunID: r.run.ID, NodeID: node.ID, Status: models.RunStatusSkipped})
	return nil
}

// nodeAttemptIdempotencyKey derives a stable identifier for one (run, node,
// attempt) unit of dispatchable work, for external NodeExecutors that need
// to recognize a redispatch of the same attempt rather than starting a new
// one — e.g. a Kubernetes executor naming its Job deterministically so a
// crash-and-redispatch doesn't create a duplicate Job. It mirrors the
// (run_id, node_id, attempt) identity models.ExecutionAttempt will use once
// node-level claim/lease (Tnsor-Labs/brokoli#7) is wired into this loop;
// until then, the retry loop's own attempt counter below is the actual
// source of truth for "which attempt is this", so it's what we derive from.
func nodeAttemptIdempotencyKey(runID, nodeID string, attempt int) string {
	return fmt.Sprintf("%s:%s:%d", runID, nodeID, attempt)
}

// checkNodeTypeGate reports whether the org's plan allows this node type.
//
// It applies to every node type regardless of which mechanism executes it: a
// NodeExecutor can claim any node type string, and the streamed and
// materialising paths are two more ways to reach a node, so the check belongs
// at the dispatch point rather than inside one of the things being dispatched
// to.
func (r *Runner) checkNodeTypeGate(node models.Node) error {
	if extensions.NodeTypeGateFunc == nil {
		return nil
	}
	if msg := extensions.NodeTypeGateFunc(r.pipe.OrgID, string(node.Type)); msg != "" {
		return fmt.Errorf("%s", msg)
	}
	return nil
}

// externalExecutorSinkTypes are the node types whose built-in handlers
// return no dataset: each writes outward and hands the runner (nil, nil).
// migrate is deliberately absent, since runMigrate returns a summary
// dataset that downstream nodes can read.
var externalExecutorSinkTypes = map[models.NodeType]bool{
	models.NodeTypeSinkFile: true,
	models.NodeTypeSinkDB:   true,
	models.NodeTypeSinkAPI:  true,
	models.NodeTypeNotify:   true,
}

// externalExecutorMustReturnData reports whether an external executor
// handling this node has to hand back a dataset.
//
// A sink legitimately returns nothing. Everything else the engine would
// have produced rows for must come back with rows, because the
// alternative is a node that reports success while the next node reads
// an empty dataset, which is the shape of a wrong answer rather than a
// failure.
//
// A node carrying an explicit sink capability is exempt regardless of its
// type, matching nodeCannotWriteExternally in recovery_requeue.go: a
// declared capability is a stronger statement of intent than the type
// name, and an SDK can tag a `code` node as a sink.
func externalExecutorMustReturnData(n models.Node) bool {
	if slices.Contains(n.Capabilities, models.CapabilitySink) {
		return false
	}
	return !externalExecutorSinkTypes[n.Type]
}

// reclaimTransientBlobs deletes the run's blob scratch namespace when the
// run is terminal and the artifact store declares the namespace transient
// (TransientBlobJanitor). Best-effort: a failure here costs disk, never
// correctness, so it logs and moves on.
func (r *Runner) reclaimTransientBlobs() {
	if r.run == nil || r.artifactStore == nil {
		return
	}
	if !isTerminalRunStatus(r.run.Status) {
		return
	}
	janitor, ok := r.artifactStore.(TransientBlobJanitor)
	if !ok {
		return
	}
	if err := janitor.DeleteTransientBlobs(r.run.ID); err != nil {
		common.SLog().Warn("transient blob reclaim failed",
			common.RunAttr(r.run.ID), "error", err)
	}
}

func (r *Runner) failRun(err error) error {
	// Cancellation wins over failure, no matter which exit path noticed the
	// node error first. When CancelRun fires while a node is in flight, the
	// node fails with "pipeline cancelled" and the run exits through
	// here — without this guard the run would be persisted as FAILED (plus
	// DLQ entry, failure alert, and critical notification) whenever this
	// goroutine won the UpdateRun race against CancelRun's own cancelled
	// write. r.ctx is only ever cancelled by Runner.Cancel (it has no
	// deadline: parentCtx is a span context over context.Background()), so
	// ctx.Err() != nil here means exactly "the user cancelled this run".
	if r.ctx.Err() != nil {
		return r.finalizeCancelled()
	}
	r.endStepWaits(extensions.StopFailed)
	r.flushLogs()
	finishTime := time.Now().UTC()
	r.run.Status = models.RunStatusFailed
	r.run.FinishedAt = &finishTime
	// The run carries why, so a reader of it does not have to go to the
	// event log.
	// Everything below leaves the run as text -- the run row, events,
	// alerts, notifications, the DLQ -- so it is the redacted message.
	msg := r.redact(err.Error())
	r.run.Error = msg
	if persistErr := r.storeState(stateEvent(r.run, models.RunEventTerminal)); persistErr != nil {
		return fmt.Errorf("run failed: %v; persist failed run: %w", msg, persistErr)
	}
	r.emit(models.Event{Type: models.EventRunFailed, RunID: r.run.ID, PipelineID: r.pipe.ID, Error: msg})
	r.raiseFailureAlert(errors.New(msg))
	// The URL is the pipeline author's, outside Brokoli: it gets the redacted message.
	r.fireHook("on_failure", map[string]string{"error": msg})
	r.sendNotification("run.failed", "critical", fmt.Sprintf("Pipeline \"%s\" failed", r.pipe.Name), msg)
	NotifyPipelineEvent(r.pipe, r.run, "run.failed", msg)
	common.SLog().Warn("run finished", common.RunAttr(r.run.ID), common.PipelineAttr(r.pipe.ID),
		"status", models.RunStatusFailed, "error", msg)
	// Add to dead letter queue
	if r.store != nil {
		if dlqErr := r.store.AddToDLQ(r.pipe.ID, r.run.ID, msg); dlqErr != nil {
			return fmt.Errorf("run failed: %v; persist dlq entry: %w", msg, dlqErr)
		}
	}
	// The error goes back to whoever started the run -- the API caller,
	// a webhook's sender holding only its token, the OpenLineage
	// endpoint -- so it reads as the redacted message too. It still
	// unwraps to err, so errors.Is and errors.As see what happened.
	return &redactedRunError{msg: msg, err: err}
}

// raiseFailureAlert records a durable, readable alert for a failed run.
// Distinct from sendNotification just below: that pushes outbound to Slack
// and is lost if nobody is watching, this persists so the failure can be
// read back later from the alerts inbox.
//
// Best-effort by design — a storage failure here must never turn a failed
// run into a *differently* failed run, so it is logged and swallowed,
// matching how appendEvent and AppendLog treat their own write failures.
// There are two mutually exclusive terminal-failure paths — the DAG loop's
// runErr branch and failRun's early exit — and both raise an alert. The
// guard makes a second call a no-op so a future refactor that lets both run
// can't produce a duplicate inbox entry for one failure.
func (r *Runner) raiseFailureAlert(runErr error) {
	if r.alertRaised {
		return
	}
	r.alertRaised = true

	alert := &models.Alert{
		ID:           common.NewID(),
		OrgID:        r.orgID,
		Kind:         models.AlertKindRunFailure,
		Severity:     models.AlertSeverityCritical,
		Title:        fmt.Sprintf("Pipeline %q failed", r.pipe.Name),
		Body:         runErr.Error(),
		PipelineID:   r.pipe.ID,
		PipelineName: r.pipe.Name,
		RunID:        r.run.ID,
		CreatedAt:    time.Now().UTC(),
	}
	if err := r.store.CreateAlert(alert); err != nil {
		common.SLog().Warn("create failure alert", common.RunAttr(r.run.ID),
			common.PipelineAttr(r.pipe.ID), "error", err)
	}
}

// defaultMaxParallelNodes decides how many of a run's nodes may execute
// at once.
//
// This used to be the constant 4, which is not a production number: with
// six independent extracts, two of them sat waiting for a slot for
// seconds while the database they were querying was idle. Extract and
// load nodes are overwhelmingly I/O-bound, so the useful ceiling is set
// by how much data the run can hold at once, not by core count.
//
// The default therefore scales with the CPUs the process was given and
// is then clamped by the memory budget, using the same reasoning as the
// spill threshold: a node holds at most that much dataset in memory
// before it spills to the artifact store, so the budget divided by the
// threshold is how many nodes can be resident together. A worker sized
// for real work lands at the cap; a deliberately tiny pod lands low
// instead of being told it can run four.
//
// BROKOLI_MAX_PARALLEL_NODES overrides all of it.
func defaultMaxParallelNodes(r *Runner) int {
	if v := os.Getenv("BROKOLI_MAX_PARALLEL_NODES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
		if r != nil {
			r.log("", models.LogLevelWarning, "ignoring BROKOLI_MAX_PARALLEL_NODES=%q: expected a positive integer", v)
		}
	}

	n := min(max(4*runtime.GOMAXPROCS(0), minMaxParallelNodes), maxMaxParallelNodes)

	// Memory clamp. debug.SetMemoryLimit(-1) reports the live limit
	// without changing it — cmd sets it from the container's cgroup at
	// startup, so this picks up the real budget rather than re-reading
	// cgroup files from here.
	if limit := debug.SetMemoryLimit(-1); limit > 0 && limit < math.MaxInt64 {
		perNode := int64(DefaultSpillThresholdBytes)
		if r != nil && r.spillThreshold > 0 {
			perNode = r.spillThreshold
		}
		if perNode > 0 {
			if byMemory := int(limit / perNode); byMemory < n {
				n = byMemory
			}
		}
	}
	if n < 1 {
		n = 1
	}
	return n
}

const (
	// minMaxParallelNodes keeps a small machine from serialising a run
	// that is mostly waiting on network I/O.
	minMaxParallelNodes = 8
	// maxMaxParallelNodes bounds the fan-out so one run cannot open an
	// unbounded number of database connections at once.
	maxMaxParallelNodes = 64
)

func (r *Runner) workspaceID() string {
	if r.pipe == nil {
		return ""
	}
	return r.pipe.WorkspaceID
}

// startRun records a new run as running, with its provenance and its
// created event. Execute calls it for a run nobody recorded yet; the
// asynchronous path calls it before answering, so the id it hands out
// names a run that exists (a client asking for it at once gets it, not a
// 404).
func (r *Runner) startRun(now time.Time) error {
	r.run = r.newRun(now)
	crashAt(crashPointBeforeRunCreate, "")
	created := *createdEvent(r.run)
	if err := r.storeWithEvent(created, func(tx *sql.Tx) error { return r.store.CreateRunTx(tx, r.run) }); err != nil {
		return fmt.Errorf("create run: %w", err)
	}
	recordRunAttribution(r.store, r.run.ID, r.triggeredBy)
	crashAt(crashPointAfterRunCreate, "")
	return nil
}

// newRun is the run of this runner, starting now.
func (r *Runner) newRun(now time.Time) *models.Run {
	runID := r.preRunID
	if runID == "" {
		runID = common.NewID()
	}
	r.traceID = common.NewID()
	return &models.Run{
		ID:                runID,
		PipelineID:        r.pipe.ID,
		Status:            models.RunStatusRunning,
		Params:            r.params,
		Parameters:        r.parameters,
		StartedAt:         &now,
		TraceID:           r.traceID,
		PipelineVersion:   r.pipelineVersion,
		ResumedFromRunID:  r.resumedFromRunID,
		OrgID:             r.orgID,
		Trigger:           r.trigger,
		TriggeredBy:       r.triggeredBy,
		ParentRunID:       r.parentRunID,
		ParentNodeID:      r.parentNodeID,
		DataIntervalStart: r.intervalStart,
		DataIntervalEnd:   r.intervalEnd,
	}
}

// recordStart tells what started the run that has just been recorded.
func (r *Runner) recordStart() {
	recordRunAttribution(r.store, r.run.ID, r.triggeredBy)
	r.appendEvent(*createdEvent(r.run))
}
