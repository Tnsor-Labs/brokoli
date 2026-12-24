package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/datacap"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"github.com/Tnsor-Labs/brokoli/pkg/secrets"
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
	skipNodes     map[string]bool
	// conditionResults restores durable IR 2.1 decisions for condition
	// nodes skipped during resume.
	conditionResults map[string]bool
	// artifactSourceRunIDs resolves each resumed node to the ancestor run
	// that durably owns its output.
	artifactSourceRunIDs map[string]string
	dryRun               bool
	dryRunMaxRows        int
	// dryRunResults is written through recordDryRun, under dryRunMu:
	// the nodes of a wave run at once.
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
	// instanceID is this Runner's Engine's InstanceID (Tnsor-Labs/brokoli#90
	// M3) — the claimedBy identity passed to store.ExecutionAttemptStore's
	// ClaimAttempt/AckAttempt when the node dispatch loop wires through it.
	instanceID string

	// instanceJobQueue is this Runner's Engine's InstanceJobQueue (ADR-017),
	// nil by default — see that field's doc comment. Non-nil opts dynamic-
	// expansion instances into remote dispatch instead of local execution.
	instanceJobQueue extensions.JobQueue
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

	// waitInPlace and waitDeadlines: see Engine.WaitInPlace. The deadline
	// is kept per node so a retried wait keeps the deadline its first
	// attempt set instead of starting the clock again.
	waitInPlace   bool
	waitDeadlines sync.Map // node ID -> time.Time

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
	// PaginationCheckpointStore and runSourceAPI in node_handlers.go. Nil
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

type edgeResolution uint8

const (
	edgeUnresolved edgeResolution = iota
	edgeInactive
	edgeActive
)

type nodeScheduleState uint8

const (
	nodePending nodeScheduleState = iota
	nodeQueued
	nodeExecuted
	nodeSkipped
)

type nodeExecutionResult struct {
	output    *common.DataSet
	condition *bool
	// outputRef is the ADR-019 Milestone 1 alternative to output: the
	// node's result already in the blob store, never materialized. At
	// most one of output/outputRef is set; every consumer of output in
	// executeNode's success path has a ref-aware branch.
	outputRef *artifact.DatasetRef
	// outputTable is ADR-023's TableRef: the node's rows are still in their
	// database and were never read out. At most one of output/outputRef/
	// outputTable is set.
	outputTable *TableRef
	// pushedRowCount is the row count the server reported for a segment that
	// executed in the database, which is the only count source such a
	// segment has.
	pushedRowCount int64
	// pushedAbsorbed names the nodes whose work a pushed-down segment
	// already performed, so each can be credited with the segment's count.
	pushedAbsorbed []string
	// inputRead is the input of a node that was offered a table reference
	// and could not use it, once its rows had been read.
	inputRead *common.DataSet
	// outputSchema is what this node could say about its output columns'
	// real types (#363). Nil is the normal answer -- most nodes cannot
	// say, and a consumer that gets nothing infers, as it always did.
	outputSchema columnSchema
}

// nodeRowCount is what a completed node reports as its row count.
//
// Order matters. A terminal node — every sink — produces no dataset, so
// deriving the count from the output alone reported 0 rows for the one
// node an operator most wants a number from: "how many rows did we
// actually load?", answered by the run summary as zero, for every sink,
// always. What a sink consumed is what it wrote, so the input is the
// fallback.
//
// inputRef is checked before input because a streamed node has both: the
// reference it actually read, and the empty placeholder executeNode
// substitutes so non-source handlers never see a nil input. Checking
// input first matched that placeholder and reported 0 rows for every
// streamed sink.
func nodeRowCount(output *common.DataSet, outputRef *artifact.DatasetRef, input *common.DataSet, inputRef *artifact.DatasetRef) int {
	switch {
	case output != nil:
		// A migrate node's output is a one-row SUMMARY, not the rows it
		// moved: reporting len(Rows)=1 told the monitor a sync of 5,000 rows
		// moved one. The summary carries the true count in migrated_rows.
		if n, ok := migratedRowsFromSummary(output); ok {
			return n
		}
		return len(output.Rows)
	case outputRef != nil:
		return int(outputRef.RowCount)
	case inputRef != nil:
		return int(inputRef.RowCount)
	case input != nil:
		return len(input.Rows)
	}
	return 0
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
	defer dropRunSecretState(r.run.ID)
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
	r.fireHook("on_start", nil)

	r.varCtx = runVariableContext(r.pipe, r.run, r.params, r.varStore, now)
	r.varCtx.onSecret = func(value string) { addRunSecret(r.run.ID, value) }

	// Build the runtime graph. Edges resolve active or inactive; data
	// emptiness never stands in for control flow.
	incoming := make(map[string][]int)
	outgoing := make(map[string][]int)
	unresolvedInputs := make(map[string]int)
	activeInputs := make(map[string]int)
	nodeStates := make(map[string]nodeScheduleState)
	for _, n := range r.pipe.Nodes {
		nodeStates[n.ID] = nodePending
	}
	for i, e := range r.pipe.Edges {
		incoming[e.To] = append(incoming[e.To], i)
		outgoing[e.From] = append(outgoing[e.From], i)
		unresolvedInputs[e.To]++
	}
	edgeStates := make([]edgeResolution, len(r.pipe.Edges))
	routingEnabled := models.IRVersionAtLeast(r.pipe.IRVersion, models.ConditionalEdgesIRVersion)

	// Outputs map (thread-safe)
	// Node results for the rest of the run. Large outputs are written to
	// the artifact store and read back on demand rather than held for the
	// whole run — see nodeOutputs and Tnsor-Labs/brokoli#38.
	outputs := r.newOutputs()

	maxParallel := defaultMaxParallelNodes(r)
	sem := make(chan struct{}, maxParallel)

	var runErr error
	terminalNodes := 0

	resolveEdge := func(edgeIndex int, active bool) error {
		if edgeIndex < 0 || edgeIndex >= len(edgeStates) {
			return fmt.Errorf("scheduler resolved invalid edge index %d", edgeIndex)
		}
		if edgeStates[edgeIndex] != edgeUnresolved {
			return fmt.Errorf("scheduler resolved edge %d more than once", edgeIndex)
		}
		edge := r.pipe.Edges[edgeIndex]
		if active {
			edgeStates[edgeIndex] = edgeActive
			activeInputs[edge.To]++
		} else {
			edgeStates[edgeIndex] = edgeInactive
		}
		unresolvedInputs[edge.To]--
		if unresolvedInputs[edge.To] < 0 {
			return fmt.Errorf("scheduler input count underflow for node %s", edge.To)
		}
		return nil
	}

	// Watch the durable cancel flag while nodes execute — see
	// startCancelIntentWatcher for why the wave-boundary check below is
	// not enough on its own.
	stopIntentWatcher := r.startCancelIntentWatcher()
	defer stopIntentWatcher()

	for terminalNodes < len(r.pipe.Nodes) {
		// Durable cancel intent (store.RunCancelRequester): a cancel whose
		// delivery was lost — relay message dropped, or requested while no
		// process owned the run — still lands here, at the next wave
		// boundary. One cheap primary-key read per wave; a read failure is
		// ignored (the relay and local paths remain the fast, primary
		// mechanisms — this is the convergence backstop).
		if r.run != nil && r.cancelRequested(r.run.ID) {
			r.Cancel()
		}

		// Check if cancelled
		if r.ctx.Err() != nil {
			runErr = ErrRunCancelled
			break
		}

		// Resolve skip chains before each execution wave. A node runs only
		// after every incoming edge resolves and at least one is active.
		var ready []models.Node
		for {
			madeProgress := false
			for _, node := range r.pipe.Nodes {
				if nodeStates[node.ID] != nodePending {
					continue
				}
				inputCount := len(incoming[node.ID])
				if inputCount == 0 || (unresolvedInputs[node.ID] == 0 && activeInputs[node.ID] > 0) {
					if node.Type == models.NodeTypeJoin && inputCount > 0 && activeInputs[node.ID] != inputCount {
						runErr = fmt.Errorf("join node %s (%s) has an inactive required input: %d of %d inputs active", node.Name, node.ID, activeInputs[node.ID], inputCount)
						break
					}
					nodeStates[node.ID] = nodeQueued
					ready = append(ready, node)
					madeProgress = true
					continue
				}
				if inputCount > 0 && unresolvedInputs[node.ID] == 0 {
					readyAt := time.Now().UTC()
					if err := r.persistSkippedNode(node, readyAt); err != nil {
						runErr = err
						break
					}
					nodeStates[node.ID] = nodeSkipped
					terminalNodes++
					for _, edgeIndex := range outgoing[node.ID] {
						if err := resolveEdge(edgeIndex, false); err != nil {
							runErr = err
							break
						}
					}
					if runErr != nil {
						break
					}
					madeProgress = true
				}
			}
			if runErr != nil || !madeProgress {
				break
			}
		}
		if runErr != nil {
			if r.ctx.Err() != nil {
				break
			}
			return r.run, r.failRun(runErr)
		}
		if len(ready) == 0 {
			var unresolved []string
			for _, node := range r.pipe.Nodes {
				if nodeStates[node.ID] == nodePending || nodeStates[node.ID] == nodeQueued {
					unresolved = append(unresolved, fmt.Sprintf("%s(unresolved=%d,active=%d)", node.ID, unresolvedInputs[node.ID], activeInputs[node.ID]))
				}
			}
			runErr = fmt.Errorf("scheduler stalled with unresolved nodes: %s", strings.Join(unresolved, ", "))
			return r.run, r.failRun(runErr)
		}

		// Execute ready nodes in parallel
		var wg sync.WaitGroup
		type completedNode struct {
			node      models.Node
			condition *bool
			err       error
		}
		completedCh := make(chan completedNode, len(ready))
		readyAt := time.Now().UTC() // all nodes in this wave became ready at this moment

		for _, node := range ready {
			wg.Add(1)
			sem <- struct{}{} // acquire semaphore
			go func(n models.Node) {
				defer wg.Done()
				defer func() { <-sem }() // release semaphore
				var decision *bool
				var nodeErr error
				defer func() {
					if rec := recover(); rec != nil {
						r.log(n.ID, models.LogLevelError, "PANIC in node %s: %v", n.Name, rec)
						nodeErr = fmt.Errorf("node %s panicked: %v", n.Name, rec)
					}
					completedCh <- completedNode{node: n, condition: decision, err: nodeErr}
				}()

				// Check cancellation before starting node
				if r.ctx.Err() != nil {
					nodeErr = ErrRunCancelled
					return
				}

				decision, nodeErr = r.executeNode(n, outputs, edgeStates, readyAt)
			}(node)
		}

		wg.Wait()
		close(completedCh)

		var completed []completedNode
		for result := range completedCh {
			completed = append(completed, result)
			if result.err != nil && runErr == nil {
				runErr = result.err
				break
			}
		}
		if runErr != nil {
			if park, ok := errors.AsType[*WaitParkError](runErr); ok {
				return r.run, r.parkRun(park)
			}
			return r.run, r.failRun(runErr)
		}

		// Release outgoing edges only after the whole wave succeeds.
		for _, result := range completed {
			nodeStates[result.node.ID] = nodeExecuted
			terminalNodes++
			for _, edgeIndex := range outgoing[result.node.ID] {
				edge := r.pipe.Edges[edgeIndex]
				active := true
				if routingEnabled && edge.Condition != nil {
					if result.node.Type != models.NodeTypeCondition {
						runErr = fmt.Errorf("conditional edge %s -> %s originates from non-condition node", edge.From, edge.To)
						break
					}
					if result.condition == nil {
						runErr = fmt.Errorf("condition node %s (%s) completed without a routing decision", result.node.Name, result.node.ID)
						break
					}
					active = *edge.Condition == *result.condition
				}
				if err := resolveEdge(edgeIndex, active); err != nil {
					runErr = err
					break
				}
			}
			if runErr != nil {
				break
			}
		}
		if runErr != nil {
			return r.run, r.failRun(runErr)
		}
	}

	finishTime := time.Now().UTC()

	// Check if already cancelled (by CancelRun)
	if r.ctx.Err() != nil {
		return r.run, r.finalizeCancelled()
	}

	// The loop leaves with an error only once the run is cancelled, which
	// returned above; every failure returns through failRun inside it.
	// This keeps that true should a later change add an exit: a failure
	// has one way out, so what a failed run does is decided in one place.
	if runErr != nil {
		if park, ok := errors.AsType[*WaitParkError](runErr); ok {
			return r.run, r.parkRun(park)
		}
		return r.run, r.failRun(runErr)
	}

	// Before the run is marked successful, so the next one does not find the
	// files still there.
	r.archiveFiles(r.ctx)
	r.flushLogs()
	r.run.Status = models.RunStatusSuccess
	r.run.FinishedAt = &finishTime
	// A run put back on the queue by recovery carries that explanation in
	// run.Error (see recovery_requeue.go). It describes the execution that
	// was interrupted, not this one, so leaving it here makes a successful
	// run render with a recovery error against it -- which is how a healthy
	// re-queued run came to look broken in the run view. The audit trail is
	// not lost: the run.recovery_requeued event keeps it, timestamped, and
	// a run that fails still records its own error below.
	r.run.Error = ""
	crashAt(crashPointBeforeRunTerminalPersist, "")
	if err := r.store.UpdateRun(r.run); err != nil {
		return r.run, fmt.Errorf("persist successful run: %w", err)
	}
	r.appendEvent(models.RunEvent{
		RunID:     r.run.ID,
		EventType: models.RunEventTerminal,
		Payload: models.RunEventPayload{
			Status:     models.RunStatusSuccess,
			FinishedAt: r.run.FinishedAt,
		},
	})
	crashAt(crashPointAfterRunTerminalPersist, "")
	commitConnectorState(r.store, r.run)
	r.emit(models.Event{Type: models.EventRunCompleted, RunID: r.run.ID, PipelineID: r.pipe.ID, Status: models.RunStatusSuccess})
	r.fireHook("on_success", nil)
	r.sendNotification("run.completed", "info", fmt.Sprintf("Pipeline \"%s\" completed", r.pipe.Name), "Run finished successfully")
	NotifyPipelineEvent(r.pipe, r.run, "run.completed", "")
	common.SLog().Info("run finished", common.RunAttr(r.run.ID), common.PipelineAttr(r.pipe.ID),
		"status", models.RunStatusSuccess)
	return r.run, nil
}

// executeNode runs one node to its end: it reuses, retries and records it,
// and hands its output on. The decision is a condition node's, for its edges.
func (r *Runner) executeNode(node models.Node, outputs *nodeOutputs, edgeStates []edgeResolution, readyAt time.Time) (*bool, error) {
	if r.skipNodes[node.ID] {
		return r.reuseNode(node, outputs, readyAt)
	}
	prepared, err := r.prepareNode(node)
	if err != nil {
		return nil, err
	}
	node = prepared.Node
	r.referenceConfigs.Store(node.ID, prepared.reference)
	in, err := r.resolveInputs(node, outputs, edgeStates)
	if err != nil {
		return nil, err
	}
	policy := r.attemptPolicyOf(node)
	r.emit(models.Event{Type: models.EventNodeStarted, RunID: r.run.ID, NodeID: node.ID})

	for number := 0; ; number++ {
		attempt, err := r.beginAttempt(prepared, number, readyAt)
		if err != nil {
			return nil, err
		}
		result, cause := attempt.execute(in, outputs, policy.timeout)
		if cause == nil {
			if err := attempt.succeed(result, in, outputs); err != nil {
				return nil, err
			}
			return result.condition, nil
		}

		var parked *WaitParkError
		if errors.As(cause, &parked) && !r.dryRun {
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
	}
}

// nodeFailed announces a node that is not tried again.
func (r *Runner) nodeFailed(node models.Node, attempts int, policy attemptPolicy, cause error) error {
	r.logWithTrace(node.ID, models.LogLevelError, "", policy.retries, nil,
		"Node %s failed after %d attempt(s): %v", node.Name, attempts, cause)
	r.emit(models.Event{Type: models.EventNodeFailed, RunID: r.run.ID, NodeID: node.ID, Error: cause.Error()})
	common.SLog().Error("node failed",
		common.RunAttr(r.run.ID), common.NodeAttr(node.ID), "attempts", attempts, "error", cause)
	// A node stopped by a cancel did not fail on its own, and a cancelled
	// run calls no failure hook at all.
	if r.ctx.Err() == nil {
		r.fireHook("on_node_failure", map[string]string{
			"node_id": node.ID, "node": node.Name, "error": r.redact(cause.Error()),
		})
	}
	return fmt.Errorf("node %s (%s) failed: %w", node.Name, node.ID, cause)
}

// reuseNode stands in for a node that succeeded in the run being resumed.
// Its output is restored for the nodes after it, never left out: they would
// run against an empty dataset (Tnsor-Labs/brokoli#8).
func (r *Runner) reuseNode(node models.Node, outputs *nodeOutputs, readyAt time.Time) (*bool, error) {
	ds, restored, err := r.restoreSkippedNodeOutput(node)
	if err != nil {
		return nil, err
	}
	artifactRunID := ""
	if restored {
		artifactRunID = r.run.ID
		if err := outputs.Put(node.ID, ds); err != nil {
			r.log(node.ID, models.LogLevelWarning, "Could not spill restored output, keeping it in memory: %v", err)
		}
		// Carry the artifact into this run so a resume-of-a-resume can
		// restore from its immediate parent without losing lineage.
		if r.artifactStore != nil {
			if err := r.writeOutputArtifact(node.ID, ds, outputs); err != nil {
				return nil, fmt.Errorf("carry resumed artifact for node %s: %w", node.Name, err)
			}
		}
		rows := 0
		if ds != nil {
			rows = len(ds.Rows)
		}
		r.log(node.ID, models.LogLevelInfo, "Resumed node %s (already succeeded) — restored %d row(s) from durable artifact", node.Name, rows)
	} else {
		r.log(node.ID, models.LogLevelInfo, "Skipping node %s (already succeeded, no downstream consumers of its output)", node.Name)
	}
	var decision *bool
	if selected, ok := r.conditionResults[node.ID]; ok {
		decision = &selected
	}
	if err := r.persistSkippedOutcome(node, readyAt, true, decision, artifactRunID); err != nil {
		return nil, err
	}
	return decision, nil
}

// saveNodeProfile makes runtime schema and profile evidence available to
// lineage consumers. Profiling is intentionally bounded to a sample so a
// large successful node cannot turn observability into a second full scan,
// and runs off the node's own execution path — it is best-effort
// observability, not a correctness dependency of the run, and must not add
// profiling CPU or a synchronous DB write to every successful node's
// latency (and, since downstream nodes wait on this call's caller
// returning, to the pipeline's own wall-clock time).
func (r *Runner) saveNodeProfile(nodeID string, output *common.DataSet, outputRef *artifact.DatasetRef) {
	profiles, ok := r.store.(store.NodeProfileStore)
	if !ok || r.dryRun {
		return
	}
	if r.profileWG != nil {
		r.profileWG.Add(1)
	}
	go func() {
		if r.profileWG != nil {
			defer r.profileWG.Done()
		}
		defer func() {
			if rec := recover(); rec != nil {
				r.log(nodeID, models.LogLevelError, "PANIC while saving node profile for %s: %v", nodeID, rec)
			}
		}()

		var profile *DataProfile
		if output != nil {
			sample := *output
			if len(sample.Rows) > 10000 {
				sample.Rows = sample.Rows[:10000]
			}
			profile = ProfileDataSet(&sample)
			profile.RowCount = len(output.Rows)
		} else if outputRef != nil {
			profile = &DataProfile{RowCount: int(outputRef.RowCount), ColumnCount: len(outputRef.Columns)}
			for _, column := range outputRef.Columns {
				profile.Columns = append(profile.Columns, ColumnProfile{Name: column, Type: "unknown"})
			}
		}
		if profile == nil {
			return
		}
		schema := ExtractSchema(profile)
		profileJSON, profileErr := json.Marshal(profile)
		schemaJSON, schemaErr := json.Marshal(schema)
		if profileErr != nil || schemaErr != nil {
			return
		}
		if err := profiles.SaveNodeProfile(r.run.ID, nodeID, string(profileJSON), string(schemaJSON), "[]"); err != nil {
			r.noteLineageGap(lineageProfile, nodeID, err)
		}
	}()
}

// renewAttemptLease keeps a node attempt's short execution-attempt lease
// alive for as long as it is genuinely still executing (Tnsor-Labs/brokoli#90
// M3), renewing on store.DefaultRenewInterval — well below
// store.DefaultLeaseDuration, so one missed tick under load doesn't cost
// the lease — until ctx is done (the attempt finished or timed out, see
// claimCtx/attemptCancel in executeNode). A renewal failure means the
// fencing generation was already reclaimed by someone else (only possible
// today via startup recovery deciding this process looked dead); it is
// logged and this goroutine simply stops — the attempt's own
// Complete/FailAttempt call after runNodeLogic returns will then correctly
// fail its own fencing check and get logged the same non-fatal way, rather
// than this goroutine trying to fail the run out-of-band.
func (r *Runner) renewAttemptLease(ctx context.Context, attemptStore store.ExecutionAttemptStore, nodeID, instanceKey string, attempt int, fencingGen int64) {
	ticker := time.NewTicker(store.DefaultRenewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ok, err := attemptStore.RenewLease(r.run.ID, nodeID, instanceKey, attempt, r.instanceID, fencingGen, store.DefaultLeaseDuration)
			if err != nil || !ok {
				r.log(nodeID, models.LogLevelWarning, "Failed to renew execution attempt lease for attempt %d (ok=%v): %v — a startup recovery pass may have reclaimed it", attempt, ok, err)
				return
			}
		}
	}
}

func (r *Runner) persistSkippedNode(node models.Node, readyAt time.Time) error {
	r.log(node.ID, models.LogLevelInfo, "Skipping node %s: all incoming edges are inactive", node.Name)
	return r.persistSkippedOutcome(node, readyAt, false, nil, "")
}

// recordDryRun keeps a node's preview result.
func (r *Runner) recordDryRun(res *DryRunNodeResult) {
	r.dryRunMu.Lock()
	defer r.dryRunMu.Unlock()
	if r.dryRunResults == nil {
		r.dryRunResults = make(map[string]*DryRunNodeResult)
	}
	r.dryRunResults[res.NodeID] = res
}

func (r *Runner) persistSkippedOutcome(node models.Node, readyAt time.Time, reused bool, conditionResult *bool, artifactRunID string) error {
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
	if err := r.store.WithTx(func(tx *sql.Tx) error {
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

// restoreSkippedNodeOutput recovers the durable output artifact for a node
// being skipped during resume (Tnsor-Labs/brokoli#8). It never falls back to
// synthesizing empty data for a node that matters to the rest of the DAG:
//
//   - restored=true: ds is the node's real prior output, read from the
//     source run's artifact store — restore it into the outputs map.
//   - restored=false, err=nil: no artifact exists, but nothing in the
//     CURRENT pipeline reads this node's output (no outgoing edges), so an
//     absent artifact cannot produce wrong data further along the DAG. This
//     is the normal case for a sink node, or for a non-resumable node type
//     (see nonResumableNodeTypes) with no downstream consumers.
//   - err != nil: this node's output is unavailable AND at least one node
//     downstream of it depends on that data. Resuming would otherwise feed
//     that downstream node an empty/synthesized dataset exactly like the
//     bug this fixes — fail the whole resume attempt loudly instead,
//     naming the node, rather than proceed with corrupted data.
func (r *Runner) restoreSkippedNodeOutput(node models.Node) (ds *common.DataSet, restored bool, err error) {
	hasDownstream := false
	for _, edge := range r.pipe.Edges {
		if edge.From == node.ID {
			hasDownstream = true
			break
		}
	}

	sourceRunID := r.artifactSourceRunIDs[node.ID]
	if sourceRunID == "" {
		sourceRunID = r.resumedFromRunID
	}
	if sourceRunID == "" {
		// Not a resume (skipNodes set some other way, e.g. a future
		// caller) — fall back to this run's own ID so ReadArtifact still
		// has a well-defined key to look up, even though nothing will have
		// been written under it for a node that hasn't executed yet.
		sourceRunID = r.run.ID
	}

	if r.artifactStore == nil {
		if hasDownstream {
			return nil, false, fmt.Errorf("cannot resume: node %s (%s) has downstream consumers but no artifact store is configured to restore its output", node.Name, node.ID)
		}
		return nil, false, nil
	}

	ds, readErr := r.artifactStore.ReadArtifact(sourceRunID, node.ID, "")
	if readErr != nil {
		if !hasDownstream {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("resume: node %s (%s) is non-resumable — no durable output artifact from run %s (%v); refusing to feed downstream nodes an empty or synthesized dataset", node.Name, node.ID, sourceRunID, readErr)
	}
	return ds, true, nil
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

func outputExecutionResult(output *common.DataSet, err error) (nodeExecutionResult, error) {
	return nodeExecutionResult{output: output}, err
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

// execFencingGen is the fencing generation the caller already claimed
// this node's own whole-node execution attempt (run, node.ID, "",
// attempt) under, before calling here -- 0 and unused by every case
// except NodeTypeTask, which reuses that same already-held attempt for
// its own remote dispatch (ADR-033) rather than claiming a second,
// competing one at the same key: a task node's one instance IS the
// whole node, unlike an expansion item's own distinct "idx:N" key.
func (r *Runner) runNodeLogic(node models.Node, input *common.DataSet, inputSchema columnSchema, allInputs []*common.DataSet, allInputSchemas []columnSchema, edgeInputsByFrom map[string]*common.DataSet, attempt int, idempotencyKey string, ctx context.Context, execFencingGen int64) (nodeExecutionResult, error) {
	// A disabled node type is refused here as well as at validation: this
	// runs on the worker, whose operator may disable what the server that
	// dispatched the run did not.
	if err := nodeTypeDisabledError(node.Type); err != nil {
		return nodeExecutionResult{}, err
	}
	// Refused here as well as at validation: a pipeline stored before the
	// check, or by another route, must not run its node once over the
	// whole input as if the block were not there.
	if err := mapUnsupportedError(node); err != nil {
		return nodeExecutionResult{}, err
	}
	if r.dryRun {
		node = previewNode(node, r.dryRunMaxRows)
	}
	// A mapped source runs once per item, ahead of the preview paths
	// below, which read the node once.
	if node.Type == models.NodeTypeSourceDB && nodeIsMapped(node) {
		return r.runMappedSourceDB(ctx, node, edgeInputsByFrom, attempt)
	}
	if node.Type == models.NodeTypeSourceAPI && nodeIsMapped(node) {
		return r.runMappedSourceAPI(ctx, node, edgeInputsByFrom, attempt)
	}
	if node.Type == models.NodeTypeTask && nodeIsMapped(node) {
		return outputExecutionResult(r.runMappedTask(ctx, node, edgeInputsByFrom, attempt))
	}
	if mappableSinks[node.Type] && nodeIsMapped(node) {
		return nodeExecutionResult{}, r.runMappedSink(ctx, node, inputSchema, edgeInputsByFrom, attempt)
	}
	// A group runs its subgraph once per item (ADR-050 phase 2). It is
	// always mapped in this version; runMappedGroup validates its shape.
	if node.Type == models.NodeTypeGroup {
		return outputExecutionResult(r.runMappedGroup(ctx, node, edgeInputsByFrom, attempt))
	}
	// Branch selection is control-plane behavior owned by the Go engine.
	// External executors return data only and cannot replace this decision.
	if node.Type == models.NodeTypeCondition {
		output, selected, err := r.runCondition(node, input)
		if err != nil {
			return nodeExecutionResult{}, err
		}
		if !models.IRVersionAtLeast(r.pipe.IRVersion, models.ConditionalEdgesIRVersion) && !selected {
			output = &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}
		}
		return nodeExecutionResult{output: output, condition: &selected}, nil
	}

	for _, exec := range r.executors {
		if exec != nil && exec.CanHandle(string(node.Type)) {
			return outputExecutionResult(r.runOnExecutor(ctx, node, input, exec, attempt, idempotencyKey))
		}
	}
	if !IsBuiltInNodeType(node.Type) {
		return nodeExecutionResult{}, fmt.Errorf("unsupported node type %q", node.Type)
	}

	// A preview's sources stop once they have the rows it keeps
	// (preview_sources.go).
	if r.dryRun {
		switch node.Type {
		case models.NodeTypeSourceFile:
			if ds, ok, err := r.previewSourceFile(ctx, node); ok {
				return outputExecutionResult(ds, err)
			}
		case models.NodeTypeSourceDB:
			if res, ok, err := r.previewSourceDB(ctx, node, attempt); ok {
				return res, err
			}
		case models.NodeTypeCode:
			if res, ok, err := r.previewCode(ctx, node, input); ok {
				return res, err
			}
		}
	}

	switch node.Type {
	case models.NodeTypeSourceFile:
		return outputExecutionResult(r.runSourceFile(ctx, node))
	case models.NodeTypeSourceAPI:
		return outputExecutionResult(r.runSourceAPI(ctx, node))
	case models.NodeTypeSourceDB:
		// Returns a full result: a source that can report its column
		// types hands them downstream alongside the rows (#363).
		return r.runSourceDB(ctx, node, attempt)
	case models.NodeTypeTransform:
		return r.runTransform(node, input, inputSchema)
	case models.NodeTypeProject:
		return r.runNativeOperator(node, input, inputSchema, "project")
	case models.NodeTypeAggregate:
		return r.runNativeOperator(node, input, inputSchema, "aggregate")
	case models.NodeTypeFilter:
		return r.runNativeOperator(node, input, inputSchema, "filter")
	case models.NodeTypeQualityCheck:
		return outputExecutionResult(r.runQualityCheck(node, input))
	case models.NodeTypeContractGate:
		return outputExecutionResult(r.runContractGate(node, input))
	case models.NodeTypeCode:
		// Dynamic node expansion (#31): a `code` node carrying an
		// `expansion` config block (brokoli-sdk's _TaskWrapper.expand())
		// fans out into one execution per item instead of running once —
		// see engine/expansion.go's top-of-file doc comment for the full
		// architectural resolution.
		if nodeHasExpansion(node) {
			output, err := r.runCodeExpansion(ctx, node, edgeInputsByFrom, attempt)
			if err != nil {
				return nodeExecutionResult{}, err
			}
			schema, err := declaredOutputSchema(node.Config)
			if err != nil {
				return nodeExecutionResult{}, err
			}
			return nodeExecutionResult{output: output, outputSchema: schema}, nil
		}
		output, err := r.runCode(ctx, node, input)
		if err != nil {
			return nodeExecutionResult{}, err
		}
		schema, err := declaredOutputSchema(node.Config)
		if err != nil {
			return nodeExecutionResult{}, err
		}
		return nodeExecutionResult{output: output, outputSchema: schema}, nil
	case models.NodeTypeTask:
		// ADR-033 rollout phase 2c: local or remote task-runtime/v1
		// dispatch -- see engine/task.go's own doc comment.
		return outputExecutionResult(r.runTask(ctx, node, input, attempt, execFencingGen))
	case models.NodeTypeJoin:
		return r.runJoin(node, allInputs, allInputSchemas)
	case models.NodeTypeSQLGenerate:
		return outputExecutionResult(r.runSQLGenerate(node, input))
	case models.NodeTypeSinkFile:
		return outputExecutionResult(r.runSinkFile(ctx, node, input))
	case models.NodeTypeSinkDB:
		return outputExecutionResult(r.runSinkDB(ctx, node, input, inputSchema, attempt))
	case models.NodeTypeSinkAPI:
		return outputExecutionResult(r.runSinkAPI(ctx, node, input))
	case models.NodeTypeMigrate:
		return outputExecutionResult(r.runMigrate(ctx, node, attempt))
	case models.NodeTypeDBT:
		// dbt can hand downstream a reference rather than rows (#353
		// Phase 3), so it returns a full result rather than a dataset.
		return r.runDBT(ctx, node)
	case models.NodeTypeNotify:
		return outputExecutionResult(r.runNotify(ctx, node, input))
	case models.NodeTypeBash:
		return outputExecutionResult(r.runBash(ctx, node, input))
	case models.NodeTypeWait:
		return outputExecutionResult(r.runWait(ctx, node, input))
	case models.NodeTypeCall:
		return outputExecutionResult(r.runCall(ctx, node))
	case models.NodeTypeApplyPipelines:
		return outputExecutionResult(r.runApplyPipelines(ctx, node, input))
	case models.NodeTypeUnion:
		return outputExecutionResult(r.runUnion(node, allInputs))
	case models.NodeTypeDatasetMap:
		return outputExecutionResult(r.runDatasetMap(node, input))
	case models.NodeTypeDatasetFilter:
		return outputExecutionResult(r.runDatasetFilter(node, input))
	default:
		return nodeExecutionResult{}, fmt.Errorf("built-in node type %q has no runtime handler", node.Type)
	}
}

// cancelIntentPollInterval is how often the watcher below re-reads the
// run's durable cancel flag while nodes execute. A var so tests can
// shrink it; 5s keeps a cancelled run's worst-case convergence in
// single-digit seconds at the cost of one primary-key read per interval
// per in-flight run.
var cancelIntentPollInterval = 5 * time.Second

// startCancelIntentWatcher polls the run's durable cancel_requested flag
// WHILE nodes execute, cancelling the run context the moment it appears.
// Returns a stop func for the caller to defer.
//
// This is the mid-node half of the durable-intent design. The wave-
// boundary check catches a lost cancel between nodes, but a single-node
// pipeline mid-execution has no boundary — found live when a Redis
// restart killed every pod's relay subscription (see brokoli-ee's relay
// resilience fix): cancels returned 200, intent was durably recorded,
// and a 45-second single-node run still completed because nothing looked
// at the flag until the run was already over. With the watcher, ANY run
// converges within cancelIntentPollInterval of the intent landing, no
// matter what the relay transport is doing and no matter the pipeline's
// shape — the relay becomes a latency optimization, not a correctness
// dependency.
func (r *Runner) startCancelIntentWatcher() func() {
	if r.run == nil || r.store == nil {
		return func() {}
	}
	runID := r.run.ID
	done := make(chan struct{})
	// Read the interval before spawning: the goroutine can outlive its
	// Execute call by a scheduling beat, and tests override the package
	// var between sequential runs — an async read would race that write.
	interval := cancelIntentPollInterval
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-r.ctx.Done():
				return
			case <-ticker.C:
				if r.cancelRequested(runID) {
					r.Cancel()
					return
				}
			}
		}
	}()
	return func() { close(done) }
}

// cancelRequested reads runID's durable cancel flag. A store that can read
// the flag alone does (store.RunCancelRequestReader); GetRun also loads
// every node run. A read failure counts as no request: this is the
// backstop, not the primary cancel path.
func (r *Runner) cancelRequested(runID string) bool {
	if cr, ok := r.store.(store.RunCancelRequestReader); ok {
		requested, err := cr.RunCancelRequested(runID)
		return err == nil && requested
	}
	stored, err := r.store.GetRun(runID)
	return err == nil && stored.CancelRequested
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

// finalizeCancelled persists the run as cancelled and emits the cancellation
// event, hook, and log line. It returns the "pipeline cancelled" error the
// caller should propagate as Execute's error.
func (r *Runner) finalizeCancelled() error {
	r.flushLogs()
	finishTime := time.Now().UTC()
	r.run.Status = models.RunStatusCancelled
	r.run.FinishedAt = &finishTime
	// A cancellation is a terminal outcome with a reason, and it is the
	// projection's value for this run too (RunEventCancelled sets
	// run.Error from this payload).
	r.run.Error = "cancelled"
	if err := r.store.UpdateRun(r.run); err != nil {
		return fmt.Errorf("persist cancelled run: %w", err)
	}
	r.appendEvent(models.RunEvent{
		RunID:     r.run.ID,
		EventType: models.RunEventCancelled,
		Payload: models.RunEventPayload{
			Status:     models.RunStatusCancelled,
			FinishedAt: r.run.FinishedAt,
			Error:      r.run.Error,
		},
	})
	r.emit(models.Event{Type: models.EventRunFailed, RunID: r.run.ID, PipelineID: r.pipe.ID, Status: models.RunStatusCancelled, Error: "cancelled"})
	// No on_failure: a cancel is someone's decision, not a failure, and a
	// hook that pages on failure would page for every cancel. It called
	// on_failure with "cancelled by user" until it was decided otherwise.
	common.SLog().Info("run finished", common.RunAttr(r.run.ID), common.PipelineAttr(r.pipe.ID),
		"status", models.RunStatusCancelled)
	return ErrRunCancelled
}

func (r *Runner) failRun(err error) error {
	// Cancellation wins over failure, no matter which exit path noticed the
	// node error first. When CancelRun fires while a node is in flight, the
	// node fails with "pipeline cancelled" and the wave loop exits through
	// here — without this guard the run would be persisted as FAILED (plus
	// DLQ entry, failure alert, and critical notification) whenever this
	// goroutine won the UpdateRun race against CancelRun's own cancelled
	// write. r.ctx is only ever cancelled by Runner.Cancel (it has no
	// deadline: parentCtx is a span context over context.Background()), so
	// ctx.Err() != nil here means exactly "the user cancelled this run".
	if r.ctx.Err() != nil {
		return r.finalizeCancelled()
	}
	r.flushLogs()
	finishTime := time.Now().UTC()
	r.run.Status = models.RunStatusFailed
	r.run.FinishedAt = &finishTime
	// Same reason as the wave-loop exit above: the run carries why, so a
	// reader of the run does not have to go to the event log for it.
	// Everything below leaves the run as text -- the run row, events,
	// alerts, notifications, the DLQ -- so it is the redacted message.
	msg := r.redact(err.Error())
	r.run.Error = msg
	if persistErr := r.store.UpdateRun(r.run); persistErr != nil {
		return fmt.Errorf("run failed: %v; persist failed run: %w", msg, persistErr)
	}
	r.appendEvent(models.RunEvent{
		RunID:     r.run.ID,
		EventType: models.RunEventTerminal,
		Payload: models.RunEventPayload{
			Status:     models.RunStatusFailed,
			FinishedAt: r.run.FinishedAt,
			Error:      r.run.Error,
		},
	})
	r.emit(models.Event{Type: models.EventRunFailed, RunID: r.run.ID, PipelineID: r.pipe.ID, Error: msg})
	r.raiseFailureAlert(errors.New(msg))
	// on_failure was fired only from a block after the wave loop that no
	// failure reached, so a failed run never called it. The URL is the
	// pipeline author's, outside Brokoli: it gets the redacted message.
	r.fireHook("on_failure", map[string]string{"error": msg})
	r.sendNotification("run.failed", "critical", fmt.Sprintf("Pipeline \"%s\" failed", r.pipe.Name), msg)
	NotifyPipelineEvent(r.pipe, r.run, "run.failed", msg)
	common.SLog().Warn("run finished", common.RunAttr(r.run.ID), common.PipelineAttr(r.pipe.ID),
		"status", models.RunStatusFailed, "error", msg)
	// Add to dead letter queue
	if r.store != nil {
		if dlqErr := r.store.AddToDLQ(r.pipe.ID, r.run.ID, "", "", msg, ""); dlqErr != nil {
			return fmt.Errorf("run failed: %v; persist dlq entry: %w", msg, dlqErr)
		}
	}
	// The error goes back to whoever started the run -- the API caller,
	// a webhook's sender holding only its token, the OpenLineage
	// endpoint -- so it reads as the redacted message too. It still
	// unwraps to err, so errors.Is and errors.As see what happened.
	return &redactedRunError{msg: msg, err: err}
}

// redactedRunError is a failed run's error as it leaves the runner: the
// message its run row records, wrapping the original for errors.Is/As.
type redactedRunError struct {
	msg string
	err error
}

func (e *redactedRunError) Error() string { return e.msg }
func (e *redactedRunError) Unwrap() error { return e.err }

func (r *Runner) emit(e models.Event) {
	e.Timestamp = time.Now().UTC()
	e.Message = r.redact(e.Message)
	e.Error = r.redact(e.Error)
	e.OrgID = r.orgID // tenant isolation
	// Stamp the pipeline's name at emit time so downstream consumers never
	// have to resolve an ID back to a name. That resolution is impossible
	// once a pipeline is deleted — the row is gone, but its historical runs
	// remain and should still say what they ran (Tnsor-Labs/brokoli#75).
	// r.pipe is nil for Runners built without a pipeline (DryRun, and tests
	// that construct a Runner directly), and emit is reached from the
	// logging path in those cases — so this must stay nil-safe.
	if e.PipelineName == "" && r.pipe != nil {
		e.PipelineName = r.pipe.Name
	}
	select {
	case r.eventCh <- e:
	default:
	}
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

// appendEvent persists a run/node-attempt lifecycle event to the durable
// run_events log, dual-written alongside the CreateRun/UpdateRun/
// CreateNodeRun/UpdateNodeRun calls above. Like AppendLog just below,
// failures are logged rather than propagated — making this write
// transactionally required (e.g. via an outbox) is tracked separately
// (Tnsor-Labs/brokoli#7).
func (r *Runner) appendEvent(ev models.RunEvent) {
	ev.Payload.Error = r.redact(ev.Payload.Error)
	if err := r.store.AppendEvent(&ev); err != nil {
		r.metrics.incrEventsAppendFailed()
		r.log(ev.NodeID, models.LogLevelWarning, "append run event %s: %v", ev.EventType, err)
		return
	}
	r.metrics.incrEventsAppended()
}

func (r *Runner) log(nodeID string, level models.LogLevel, format string, args ...any) {
	r.logWithTrace(nodeID, level, "", 0, nil, format, args...)
}

// flushLogs waits until every log line written so far is stored, so a
// reader who sees the run's final status also sees all of its lines.
func (r *Runner) flushLogs() { r.logs.flush() }

func (r *Runner) logWithTrace(nodeID string, level models.LogLevel, spanID string, attempt int, metadata map[string]string, format string, args ...any) {
	if r.store == nil || r.run == nil {
		return
	}
	msg := r.redact(fmt.Sprintf(format, args...))
	// AppendLog is called from ~70 sites across engine/*.go for routine
	// informational logging (source/transform/sink node bodies, retries,
	// hooks, etc.). Unlike CreateNodeRun/UpdateNodeRun/SaveNodePreview/
	// AddToDLQ above — each a single call site guarding a specific
	// durability-critical transition — making every one of those ~70 sites
	// check and propagate a log-write failure would mean a transient log
	// persistence error aborts an otherwise-successful pipeline node, a much
	// larger behavior change than this fix warrants. Surface the failure
	// loudly via the process log instead of silently discarding it (the
	// previous behavior) without changing this function's signature or
	// making log persistence load-bearing for node success.
	entry := &models.LogEntry{
		RunID:     r.run.ID,
		NodeID:    nodeID,
		Level:     level,
		Message:   msg,
		Timestamp: time.Now().UTC(),
		TraceID:   r.traceID,
		SpanID:    spanID,
		Attempt:   attempt,
		Metadata:  metadata,
	}
	if batcher, ok := r.store.(store.LogBatchAppender); ok {
		// Stored in the background (logBatcher); flushLogs before the run
		// records its final status.
		r.logs.append(batcher, entry)
	} else if err := r.store.AppendLog(entry); err != nil {
		common.SLog().Warn("append log entry failed",
			common.RunAttr(r.run.ID), common.NodeAttr(nodeID), "error", err)
	}
	r.emit(models.Event{
		Type:    models.EventLog,
		RunID:   r.run.ID,
		NodeID:  nodeID,
		Level:   level,
		Message: msg,
	})
}

// topoSort performs Kahn's algorithm for topological ordering.
// savePhysicalPlan computes and persists the run's physical plan, best
// effort. Skips silently if the store doesn't implement the optional
// PhysicalPlanStore capability, if planning fails (the executable
// validator already rejects unplannable graphs at save time), or if the
// write fails — none of which should abort a run.
func (r *Runner) savePhysicalPlan() {
	pp, ok := r.store.(store.PhysicalPlanStore)
	if !ok {
		return
	}
	plan, err := PlanPipeline(r.pipe, r.executors...)
	if err != nil {
		return
	}
	planJSON, err := json.Marshal(plan)
	if err != nil {
		return
	}
	if err := pp.SaveRunPlan(r.run.ID, string(planJSON)); err != nil {
		r.log("", models.LogLevelWarning, "could not persist physical plan: %v", err)
	}
}

// savePhysicalInstances persists the run's physical instances, best
// effort. Runs at Execute exit (deferred), by which point node_runs and
// any expansion_instances are written, so the projection is complete.
// Skips silently if the store lacks the optional capability or the run
// row never got created.
func (r *Runner) savePhysicalInstances() {
	pi, ok := r.store.(store.PhysicalInstanceStore)
	if !ok || r.run == nil {
		return
	}
	instances, err := ProjectRunInstances(r.store, r.run.ID)
	if err != nil || len(instances) == 0 {
		return
	}
	if err := pi.SavePhysicalInstances(r.run.ID, instances); err != nil {
		r.log("", models.LogLevelWarning, "could not persist physical instances: %v", err)
	}
}

func topoSort(nodes []models.Node, edges []models.Edge) ([]models.Node, error) {
	nodeMap := make(map[string]models.Node)
	inDegree := make(map[string]int)
	adj := make(map[string][]string)

	for _, n := range nodes {
		nodeMap[n.ID] = n
		inDegree[n.ID] = 0
	}

	for _, e := range edges {
		adj[e.From] = append(adj[e.From], e.To)
		inDegree[e.To]++
	}

	var queue []string
	for _, n := range nodes {
		if inDegree[n.ID] == 0 {
			queue = append(queue, n.ID)
		}
	}

	var sorted []models.Node
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		sorted = append(sorted, nodeMap[id])

		for _, next := range adj[id] {
			inDegree[next]--
			if inDegree[next] == 0 {
				queue = append(queue, next)
			}
		}
	}

	if len(sorted) != len(nodes) {
		return nil, fmt.Errorf("cycle detected in pipeline graph")
	}

	return sorted, nil
}

// ── Lifecycle Hooks ─────────────────────────────────────────

func (r *Runner) fireHook(hookName string, extra map[string]string) {
	if r.pipe.Hooks == nil {
		return
	}
	hook, ok := r.pipe.Hooks[hookName]
	if !ok || !hook.Enabled || hook.URL == "" {
		return
	}

	payload := map[string]any{
		"event":       hookName,
		"pipeline_id": r.pipe.ID,
		"pipeline":    r.pipe.Name,
		"run_id":      r.run.ID,
		"timestamp":   time.Now().UTC().Format(time.RFC3339),
	}
	for k, v := range extra {
		payload[k] = v
	}

	data, _ := json.Marshal(payload)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "POST", hook.URL, strings.NewReader(string(data)))
	if err != nil {
		r.log("", models.LogLevelWarning, "Hook %s: failed to create request: %v", hookName, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")

	// hook.URL is arbitrary pipeline-editor-supplied config
	// (models.Pipeline.Hooks), so it must use the operator-configured
	// outbound policy. There was no SSRF protection here previously.
	client := netguard.Outbound().Client(10 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		r.log("", models.LogLevelWarning, "Hook %s: request failed: %v", hookName, err)
		return
	}
	resp.Body.Close()
	r.log("", models.LogLevelInfo, "Hook %s fired: HTTP %d", hookName, resp.StatusCode)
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

// workspaceID is the workspace this run's pipeline belongs to, "" for a
// runner built without a pipeline. Connections resolve only within it.
// credScope is the secrets scope a node's references resolve in: its
// pipeline's workspace, this run, and the node (ADR-041 section 5).
func (r *Runner) credScope(nodeID string) secrets.Scope {
	scope := secrets.Scope{WorkspaceID: r.workspaceID(), NodeID: nodeID}
	if r.run != nil {
		scope.RunID = r.run.ID
	}
	return scope
}

// redact masks this run's resolved credentials in msg (run_redaction.go).
func (r *Runner) redact(msg string) string {
	if r.run == nil {
		return msg
	}
	return redactRun(r.run.ID, msg)
}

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
	runID := r.preRunID
	if runID == "" {
		runID = common.NewID()
	}
	r.traceID = common.NewID()
	r.run = &models.Run{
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
	crashAt(crashPointBeforeRunCreate, "")
	if err := r.store.CreateRun(r.run); err != nil {
		return fmt.Errorf("create run: %w", err)
	}
	recordRunAttribution(r.store, r.run.ID, r.triggeredBy)
	r.appendEvent(models.RunEvent{
		RunID:     r.run.ID,
		EventType: models.RunEventCreated,
		Payload: models.RunEventPayload{
			Status:           models.RunStatusRunning,
			PipelineID:       r.run.PipelineID,
			StartedAt:        r.run.StartedAt,
			TraceID:          r.run.TraceID,
			Params:           r.run.Params,
			PipelineVersion:  r.run.PipelineVersion,
			ResumedFromRunID: r.run.ResumedFromRunID,
		},
	})
	crashAt(crashPointAfterRunCreate, "")
	return nil
}
