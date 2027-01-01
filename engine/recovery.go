package engine

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/tracing"
	"github.com/Tnsor-Labs/brokoli/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// recoveryBatchSize bounds how many non-terminal runs RecoverNonTerminalRuns
// loads into memory per store.Store.ListNonTerminalRuns page. Recovery runs
// once, at startup, off the request path, so batch size only trades memory
// for round-trips — this is a fixed default rather than a tunable, matching
// how e.g. maxParallel is a fixed constant in runner.go.
const recoveryBatchSize = 50

// recoveryTransitionGracePeriod guards a real gap in the liveLease check:
// claimsOf only sees non-terminal execution_attempts rows,
// so the instant between one node going terminal (success/failed) and the
// Runner claiming the next node's attempt has no lease at all — not because
// the run is orphaned, but because nothing has asked for one yet. Before
// #167 added a periodic reclaim sweep, RecoverNonTerminalRuns only ran once
// per process at startup, so this window was effectively never hit in
// practice (a fresh process's own startup pass doesn't race its own
// in-flight runs). A sweep ticking every reclaimSweepInterval hits it
// routinely under real concurrent load — confirmed live: a run whose
// compute_totals node had just finished successfully was marked failed
// ("aggregate_by_region never started") while the owning process was very
// much alive and claimed aggregate_by_region six seconds later, orphaning
// that node run forever (its own eventual Complete call fails its fencing
// check against the run recovery already closed out).
//
// Node-to-node transition overhead is milliseconds in the healthy case, but
// "healthy" assumes an uncontended pod — found live re-testing this ADR's
// own admission-control fixes together with elastic worker scaling
// (EE-ADR-008): under real multi-tenant CPU contention (several concurrent
// runs sharing one worker pod, exactly what admission control lets through
// and what autoscaling exists to absorb), a single node's own execution can
// legitimately take several times longer than uncontended — one run's
// gen_orders took 21.5s where a quiet pod sees single digits — pushing the
// gap between two nodes past the original 10s grace period and reproducing
// the identical false-reclaim race a second time. 10s was sized off the
// "milliseconds, not seconds" uncontended case; it was never going to be
// enough once the exact scenario admission control is meant to make safe
// (several jobs genuinely running concurrently on one pod) actually
// happened.
//
// Widened to match reclaimSweepInterval: treating any run with events
// younger than one full sweep interval as possibly still live costs true
// orphan detection at most one extra sweep cycle — the same negligible
// cost the original 10s already accepted, just measured against a bound
// that reflects real contested-pod behavior instead of an idealized quiet
// one. Only gates the "no recoverable path" branch in recoverRun: a
// definite success or an explicit failed-node outcome is unambiguous
// regardless of timing and does not need this check.
//
// defaultRecoveryTransitionGracePeriod is the value every Engine starts
// with. The effective value lives on the Engine
// (Engine.RecoveryTransitionGracePeriod) rather than in a package
// variable: tests need to override it to a near-zero value to assert the
// "genuinely orphaned, fail now" path without a multi-second sleep, and a
// package-level var made that override process-wide — so no test touching
// it could ever run in parallel with another, and one test's override
// could be observed by an unrelated one. Per-engine state has neither
// problem (Tnsor-Labs/brokoli#264, #329).
const defaultRecoveryTransitionGracePeriod = 20 * time.Second

// defaultRecoveryMinRunAge is how long Engine.RecoveryMinRunAge leaves a
// freshly started run alone.
//
// Derived, not chosen for roundness. Two quantities bound it. The leader
// re-runs this sweep every reclaimSweepInterval (20s), so a run must
// survive at least one full interval to be sure the sweep that sees it
// is not the one that caught it mid-start. And a run's first durable
// event can lag its actual start: measured at about 1.5s for a run
// executing on a remote worker that batches its event writes, against a
// server on the other side of the internet. 30s is one sweep interval
// plus an order of magnitude over that observed lag.
//
// The cost is paid by genuine crash recovery: a run whose process really
// died is left non-terminal for up to this long (plus the sweep cadence)
// before anyone adopts it. That is the right trade. Recovering a dead run
// slightly later is a delay; adopting a live one runs the pipeline twice,
// which duplicates whatever it writes and is not visible as a failure at
// all -- the run simply succeeds, twice.
const defaultRecoveryMinRunAge = 30 * time.Second

// ExternalRunClaimFunc reports whether runID is currently held by an
// executor the calling process cannot see.
//
// The contract is deliberately narrow. Returning true means "a live owner
// exists, do not touch this run": recovery defers and tries again on the
// next sweep. Returning false means "no live owner is known", which is
// not the same as "definitely nobody" -- it puts the run back in the
// hands of recovery's other checks rather than asserting it is dead.
//
// Core has no such executors: an OSS deployment runs work in this process
// or through the job queue, both of which recovery can already see, so
// the hook is nil and nothing changes. Enterprise sets it to consult its
// work-pool job table and the owning worker's heartbeat, which is the
// only durable record that a run dispatched to somebody else's machine is
// still alive.
//
// Implementations must not block: this runs once per non-terminal run on
// every sweep.
type ExternalRunClaimFunc func(runID string) bool

// recoveryOutcome classifies what RecoverNonTerminalRuns did with one
// non-terminal run, for RecoverySummary's counters.
type recoveryOutcome int

const (
	// recoveryOutcomeDeferred means the run was left exactly as found: an
	// execution attempt belonging to it still holds a live, unexpired
	// lease, so another process may still be actively executing it, and
	// recovery must not steal that work (issue #9's explicit requirement).
	recoveryOutcomeDeferred recoveryOutcome = iota
	// recoveryOutcomeReconciled means recovery determined the run's true
	// outcome from its event log (success or failure, matching what the
	// live process would have persisted) and finalized it.
	recoveryOutcomeReconciled
	// recoveryOutcomeRequeued means the run was interrupted before
	// anything could have been written outside Brokoli, so it went back on
	// the job queue rather than being failed (Tnsor-Labs/brokoli#289).
	recoveryOutcomeRequeued
	// recoveryOutcomeFailed means the run had no recoverable path — its
	// event log is incomplete or ambiguous — so recovery forced it to
	// failed with a specific reason rather than leaving it stuck.
	recoveryOutcomeFailed
)

// RecoverySummary aggregates the outcome of one RecoverNonTerminalRuns pass,
// both for the startup log line (operator diagnostics required by issue #9)
// and for tests.
type RecoverySummary struct {
	RunsScanned       int // total non-terminal runs examined
	RunsReconciled    int // resolved to a terminal state matching what the live runner would have persisted
	RunsFailed        int // forced to failed: no recoverable path existed
	RunsRequeued      int // put back on the queue: interrupted before anything could have been written
	RunsDeferred      int // left non-terminal: a live-looking lease means another process may still own the work
	AttemptsReclaimed int // execution_attempts rows whose expired lease was settled to failed
}

// RecoverNonTerminalRuns pages through every run left in a non-terminal
// status (pending/running) by store.Store.ListNonTerminalRuns, rebuilds
// each run's true state from its durable event log (ProjectRun) rather
// than trusting the runs/node_runs snapshot rows directly — those are
// exactly what can go stale when the process that owned a run is killed —
// and reconciles it. See recoverRun for the per-run decision tree.
//
// Call this once at startup, after store.NewStore/engine.NewEngine are
// constructed and before engine.Scheduler.Start or any worker loop begins
// accepting new work (see cmd/serve.go) — recovering a run concurrently
// with new dispatch could race a freshly created run into being observed
// mid-creation and misdiagnosed as orphaned.
//
// It is safe to call repeatedly (idempotent): once a run is reconciled to a
// terminal status, ListNonTerminalRuns no longer returns it on the next
// call, so re-running recovery after a second restart only examines
// whatever is still genuinely non-terminal (freshly created runs, or runs
// recovery previously and correctly deferred because a lease still looked
// live at the time).
func (e *Engine) RecoverNonTerminalRuns() (summary *RecoverySummary, err error) {
	summary = &RecoverySummary{}
	attemptStore, _ := e.store.(store.ExecutionAttemptStore)

	_, span := tracing.Tracer().Start(context.Background(), "brokoli.recovery")
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		} else {
			span.SetStatus(codes.Ok, "")
		}
		span.End()
	}()

	afterID := ""
	for {
		runs, hasNext, listErr := e.store.ListNonTerminalRuns(afterID, recoveryBatchSize)
		if listErr != nil {
			e.forgetOwnerless(listErr)
			err = fmt.Errorf("list non-terminal runs: %w", listErr)
			return summary, err
		}
		if len(runs) == 0 {
			break
		}
		for i := range runs {
			run := &runs[i]
			summary.RunsScanned++
			outcome, reclaimed, runErr := e.recoverRun(run, attemptStore)
			summary.AttemptsReclaimed += reclaimed
			if reclaimed > 0 {
				atomic.AddInt64(&e.AttemptsReclaimed, int64(reclaimed))
			}
			if runErr != nil {
				e.forgetOwnerless(runErr)
				common.SLog().Warn("recovery: run reconciliation error", common.RunAttr(run.ID), "error", runErr)
			}
			switch outcome {
			case recoveryOutcomeReconciled:
				summary.RunsReconciled++
			case recoveryOutcomeRequeued:
				summary.RunsRequeued++
			case recoveryOutcomeFailed:
				summary.RunsFailed++
			case recoveryOutcomeDeferred:
				summary.RunsDeferred++
			}
			afterID = run.ID
		}
		if !hasNext {
			break
		}
	}

	span.SetAttributes(
		attribute.Int("runs_scanned", summary.RunsScanned),
		attribute.Int("runs_reconciled", summary.RunsReconciled),
		attribute.Int("runs_failed", summary.RunsFailed),
		attribute.Int("runs_deferred", summary.RunsDeferred),
		attribute.Int("attempts_reclaimed", summary.AttemptsReclaimed),
	)
	// Info when there's something to report; Debug for an empty pass — this
	// function is called once at startup (always worth an Info line, even
	// with nothing found) and, as of the scheduler leader's periodic
	// reclaim sweep, roughly every reclaimSweepInterval thereafter. An
	// empty steady-state pass logging at Info every 20s would bury the
	// startup line's own signal in noise; RunsScanned > 0 is exactly the
	// cases an operator needs to see regardless of which caller this is.
	logArgs := []any{
		"runs_scanned", summary.RunsScanned, "runs_reconciled", summary.RunsReconciled,
		"runs_failed", summary.RunsFailed, "runs_deferred", summary.RunsDeferred,
		"attempts_reclaimed", summary.AttemptsReclaimed,
	}
	if summary.RunsScanned > 0 {
		common.SLog().Info("recovery: pass complete", logArgs...)
	} else {
		common.SLog().Debug("recovery: pass complete", logArgs...)
	}
	return summary, nil
}

// recoverRun examines one non-terminal run and decides its fate. Returns
// the outcome and how many expired execution-attempt leases it reclaimed
// along the way (reclaiming happens independently of the run-level
// decision — even a deferred run may have had other, already-expired
// attempts settled).
func (e *Engine) recoverRun(run *models.Run, attemptStore store.ExecutionAttemptStore) (outcome recoveryOutcome, reclaimed int, err error) {
	_, span := tracing.Tracer().Start(context.Background(), "brokoli.recovery.run",
		trace.WithAttributes(attribute.String("run_id", run.ID)))
	defer func() {
		span.SetAttributes(attribute.Int("outcome", int(outcome)))
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		} else {
			span.SetStatus(codes.Ok, "")
		}
		span.End()
	}()

	// Before the recovery_started event on purpose. A run that is simply
	// young, or owned elsewhere, is not being recovered; appending
	// bookkeeping for it every sweep would write a steady drip of recovery
	// events onto perfectly healthy runs.
	if reason := e.mayStillRun(run); reason != "" {
		e.hasOwner(run.ID)
		return deferRecovery(run, reason), 0, nil
	}
	var expired []models.ExecutionAttempt
	if attemptStore != nil {
		var live bool
		if live, expired, err = claimsOf(attemptStore, run.ID); err != nil {
			return recoveryOutcomeDeferred, 0, fmt.Errorf("list execution attempts: %w", err)
		}
		if live {
			e.hasOwner(run.ID)
			return deferRecovery(run, "live lease held, may still be owned by another process"), 0, nil
		}
	}
	if !e.confirmOwnerless(run) {
		return deferRecovery(run, "no owner is known, which the next pass has to confirm"), 0, nil
	}
	e.appendEvent(&models.RunEvent{RunID: run.ID, EventType: models.RunEventRecoveryStarted})
	reclaimed = reclaimAttempts(attemptStore, expired)
	outcome, err = e.recoverFromEvents(run)
	return outcome, reclaimed, err
}

// ownerlessFor is how long a run has no owner before recovery ends it. It is
// several times the interval of the renewals, and shorter than that of the
// passes, so that the next one acts.
const ownerlessFor = store.DefaultLeaseDuration

// confirmOwnerless reports whether an earlier pass already found that nobody
// runs run. One look is not enough: when the database was away, nobody could
// renew a claim, and so all of them have run out when it is back. A process
// that is alive renews them in a moment.
func (e *Engine) confirmOwnerless(run *models.Run) bool {
	if e.RecoveryMinRunAge <= 0 || run.StartedAt == nil {
		return true // nobody has begun it, so nothing is ended
	}
	e.ownerless.Lock()
	defer e.ownerless.Unlock()
	if since, seen := e.ownerless.since[run.ID]; seen {
		return time.Since(since) >= ownerlessFor
	}
	if e.ownerless.since == nil {
		e.ownerless.since = make(map[string]time.Time)
	}
	maps.DeleteFunc(e.ownerless.since, func(_ string, since time.Time) bool { return time.Since(since) > time.Hour }) // of runs that ended
	e.ownerless.since[run.ID] = time.Now()
	return false
}

// forgetOwnerless has every run looked at twice again, if err means that the
// database is away: what was seen before says nothing about the time after.
func (e *Engine) forgetOwnerless(err error) {
	if !store.Unreachable(err) {
		return
	}
	e.ownerless.Lock()
	defer e.ownerless.Unlock()
	clear(e.ownerless.since)
}

func (e *Engine) hasOwner(runID string) {
	e.ownerless.Lock()
	defer e.ownerless.Unlock()
	delete(e.ownerless.since, runID)
}

func deferRecovery(run *models.Run, reason string, args ...any) recoveryOutcome {
	common.SLog().Info("recovery: deferring run: "+reason, append([]any{common.RunAttr(run.ID)}, args...)...)
	return recoveryOutcomeDeferred
}

// mayStillRun returns why a run may have a live owner, or nothing if no sign of
// one is known without looking at its attempts.
func (e *Engine) mayStillRun(run *models.Run) string {
	// A live Runner can have no node-level lease during the transition from
	// one completed node to the next queued node. The Engine.active registry
	// is authoritative for runners owned by this process, so never let the
	// reclaim sweep classify that lease-free interval as an orphan.
	e.mu.RLock()
	_, locallyActive := e.active[run.ID]
	e.mu.RUnlock()
	if locallyActive {
		return "active runner owns it locally"
	}

	// Too young to judge. run.StartedAt is the only timestamp core records
	// for the run itself, and it is set by whoever claimed the run --
	// including a remote worker, whose CreateRun carries it. A nil
	// StartedAt means nobody has claimed it yet (a pending run waiting on
	// the queue): there is no in-flight execution to protect, and
	// deferring on a timestamp that may never arrive would leave the run
	// non-terminal forever, so the age guard does not apply and the checks
	// below still do.
	if run.StartedAt != nil && e.RecoveryMinRunAge > 0 {
		if age := time.Since(*run.StartedAt); age < e.RecoveryMinRunAge {
			return fmt.Sprintf("started %s ago, too recently to tell a live execution from an orphan (min %s)",
				age.Round(time.Millisecond), e.RecoveryMinRunAge)
		}
	}
	if e.externalClaimHeld(run.ID) {
		return "an external owner holds a live claim"
	}
	return ""
}

// recoverFromEvents decides the fate of a run that nobody runs any more, by
// what its event log says was done.
func (e *Engine) recoverFromEvents(run *models.Run) (recoveryOutcome, error) {
	events, err := e.store.ListEventsByRun(run.ID)
	if err != nil {
		return recoveryOutcomeDeferred, fmt.Errorf("list events: %w", err)
	}
	projected := ProjectRun(run.ID, events)
	atomic.AddInt64(&e.EventsReplayed, int64(len(events)))

	if isTerminalRunStatus(projected.Status) {
		return e.resyncEndedRun(projected)
	}
	if projected.Status == models.RunStatusPending {
		// A pending run was never claimed — no Runner ever started it, so
		// there is no process-local execution state to have lost, and no
		// node ever failed or ran. This is not an orphaned run; it is
		// legitimately still awaiting a worker to dequeue and claim it
		// (Engine.ExecuteQueuedRun's ClaimPendingRun CAS). Redelivering
		// that dispatch is the job queue's responsibility, not recovery's
		// — treating "no node has started yet" as "no recoverable path"
		// would wrongly fail every queued-but-not-yet-claimed run on every
		// restart. Leave it exactly as found.
		return deferRecovery(run, "never claimed, awaiting job-queue redelivery"), nil
	}

	pipe, err := e.resolvePipelineForRun(run.PipelineID, run.PipelineVersion)
	if err != nil {
		return e.markRecoveryFailed(run, fmt.Sprintf("cannot resolve pipeline definition (version %d): %v", run.PipelineVersion, err))
	}

	latest := latestNodeOutcome(projected.NodeRuns)
	at := whereRunStopped(pipe, latest)
	switch {
	case at.done():
		e.warnFilesNotMoved(run, pipe)
		return e.finalizeRecoveredRun(run, models.RunStatusSuccess, "")
	case len(at.inProgress) == 0 && at.failed != nil:
		// A definite node failure explains why other nodes never started
		// (Runner.runNodes starts none after the first error) — that's the normal, expected shape of a
		// fail-fast abort, not ambiguity, so a never-started downstream
		// node does not block resolving this as the same failed outcome
		// Runner.failRun would have persisted.
		return e.finalizeRecoveredRun(run, models.RunStatusFailed, at.failed.Error)
	}

	if lastActivity, ok := lastGenuineActivity(events); ok {
		if since := time.Since(lastActivity); since < e.RecoveryTransitionGracePeriod {
			return deferRecovery(run, "last activity too recent to rule out a live in-process node transition",
				"since_last_event", since), nil
		}
	}

	// #289: an interrupted run that provably wrote nothing goes back on
	// the queue instead of being failed. Checked before the interrupted
	// node runs are closed, because a re-queued run's history should
	// not carry a node closed as failed on a run that is about to
	// execute again.
	if requeued, err := e.tryRequeueInterruptedRun(run, pipe, latest, events, at); err != nil {
		return recoveryOutcomeDeferred, err
	} else if requeued {
		return recoveryOutcomeRequeued, nil
	}
	reason := at.interruption()
	for i := range at.inProgress {
		e.closeDanglingNodeRun(&at.inProgress[i], reason)
	}
	return e.markRecoveryFailed(run, reason)
}

// resyncEndedRun writes the end the event log has of a run to its row.
//
// Defensive: current write paths always persist the runs/node_runs
// snapshot before appending the corresponding terminal event, so
// this should not be reachable today — but issue #9 is explicit
// that recovery must rebuild from the event log rather than trust
// that invariant blindly, since it's exactly what can go stale in
// the crash case this whole feature targets. It does not append another
// RunEventTerminal, since that logically already exists.
func (e *Engine) resyncEndedRun(projected *models.Run) (recoveryOutcome, error) {
	if err := e.store.UpdateRun(projected); err != nil {
		return recoveryOutcomeDeferred, fmt.Errorf("sync stale snapshot to already-terminal projection: %w", err)
	}
	e.appendEvent(&models.RunEvent{RunID: projected.ID, EventType: models.RunEventRecoveryCompleted})
	atomic.AddInt64(&e.RunsRecovered, 1)
	common.SLog().Info("recovery: run snapshot was stale — resynced from event log",
		common.RunAttr(projected.ID), "status", projected.Status)
	return recoveryOutcomeReconciled, nil
}

// runStop is how far the nodes of a run came, each in the order of the pipeline.
type runStop struct {
	failed *models.NodeRun // the first that failed
	// inProgress is every node whose attempt had begun and not ended. Its side
	// effect may or may not have completed — there is no way to tell from the
	// durable record alone, so this can never be folded into "success" or
	// "failed", also not if another node failed outright.
	inProgress   []models.NodeRun
	neverStarted []string // without any record
}

func whereRunStopped(pipe *models.Pipeline, latest map[string]models.NodeRun) runStop {
	var at runStop
	for _, n := range pipe.Nodes {
		nr, ok := latest[n.ID]
		switch {
		case !ok:
			at.neverStarted = append(at.neverStarted, n.ID)
		case nr.Status == models.RunStatusSuccess || nr.Status == models.RunStatusSkipped:
		case nr.Status == models.RunStatusFailed:
			if at.failed == nil {
				at.failed = &nr
			}
		default:
			at.inProgress = append(at.inProgress, nr)
		}
	}
	return at
}

func (at runStop) done() bool {
	return at.failed == nil && len(at.inProgress) == 0 && len(at.neverStarted) == 0
}

// interruption says why a run that is neither done nor failed cannot go on.
func (at runStop) interruption() string {
	var where string
	if len(at.inProgress) > 0 {
		where = at.inProgress[0].NodeID + " (attempt in progress when the process died)"
	} else {
		where = at.neverStarted[0] + " never started"
	}
	return fmt.Sprintf("run was interrupted mid-execution and cannot be safely resumed from process-local state (%s)", where)
}

// externalClaimHeld asks Engine.ExternalRunClaim whether somebody else is
// executing this run, and survives a hook that misbehaves.
//
// A panicking hook is treated as a held claim, not as "unclaimed". The
// two failure modes are not symmetric: declining to recover a run leaves
// it non-terminal and says so in the log on every sweep, which is loud
// and reversible, while assuming nobody owns it hands a live run to a
// second executor and duplicates whatever it writes, silently. So a
// broken hook costs recovery, never correctness.
func (e *Engine) externalClaimHeld(runID string) (held bool) {
	fn := e.ExternalRunClaim
	if fn == nil {
		return false
	}
	defer func() {
		if r := recover(); r != nil {
			common.SLog().Warn("recovery: external claim check panicked; treating the run as claimed and deferring",
				common.RunAttr(runID), "panic", fmt.Sprint(r))
			held = true
		}
	}()
	return fn(runID)
}

// lastGenuineActivity returns the CreatedAt of the most recent event that
// reflects actual execution progress, skipping recovery's own bookkeeping
// events. recoverRun unconditionally appends RunEventRecoveryStarted at the
// top of every call, before this check ever runs — including on a pass that
// only ends up deferring — so without this filter, that just-appended event
// would always be the newest one, making every run that ever reaches the
// grace-period check look "active" on every single sweep pass forever, and
// a genuinely orphaned run would never be reclaimed. Found live: 4 runs a
// dead worker had left mid-flight sat "running" with since_last_event under
// 5ms on every 20s sweep tick for minutes straight.
func lastGenuineActivity(events []models.RunEvent) (time.Time, bool) {
	for _, event := range slices.Backward(events) {
		switch event.EventType {
		case models.RunEventRecoveryStarted, models.RunEventRecoveryCompleted, models.RunEventRecoveryFailed:
			continue
		default:
			return event.CreatedAt, true
		}
	}
	return time.Time{}, false
}

// claimsOf returns the attempts of a run whose claim has expired. live says
// that there is one whose claim has not: then somebody runs it, and nothing of
// the run is touched. An attempt that nobody has claimed is no sign of a
// crash; the job queue delivers it.
func claimsOf(attempts store.ExecutionAttemptStore, runID string) (live bool, expired []models.ExecutionAttempt, err error) {
	all, err := attempts.ListExecutionAttemptsByRun(runID)
	if err != nil {
		return false, nil, err
	}
	now := time.Now().UTC()
	for _, a := range all {
		switch {
		case isTerminalAttemptStatus(a.Status) || a.LeaseExpiresAt == nil:
		case a.LeaseExpiresAt.After(now):
			return true, nil, nil
		default:
			expired = append(expired, a)
		}
	}
	return false, expired, nil
}

// reclaimAttempts ends attempts whose claim has expired and returns how many.
// The store refuses one that was claimed again in the meantime.
func reclaimAttempts(attempts store.ExecutionAttemptStore, expired []models.ExecutionAttempt) (reclaimed int) {
	for _, a := range expired {
		if err := attempts.FailAttempt(a.RunID, a.NodeID, a.InstanceKey, a.Attempt, a.FencingGeneration, "recovery: lease expired, reclaiming"); err != nil {
			common.SLog().Warn("recovery: reclaim expired lease failed",
				common.RunAttr(a.RunID), common.NodeAttr(a.NodeID), common.AttemptAttr(a.Attempt), "error", err)
			continue
		}
		reclaimed++
	}
	return reclaimed
}

// finalizeRecoveredRun persists a definite outcome recovery derived from
// the event log — the run's terminal event and status are exactly what
// Runner.Execute would itself have appended had it survived to finish, so
// this uses the ordinary RunEventTerminal type (paired with an informational
// RunEventRecoveryCompleted marking that recovery, not the live runner, is
// what produced it) rather than RunEventRecoveryFailed.
func (e *Engine) finalizeRecoveredRun(run *models.Run, status models.RunStatus, errMsg string) (recoveryOutcome, error) {
	now := time.Now().UTC()
	run.Status = status
	run.FinishedAt = &now
	run.Error = errMsg
	if err := e.storeState(run, stateEvent(run, models.RunEventTerminal)); err != nil {
		return recoveryOutcomeDeferred, fmt.Errorf("persist recovered run: %w", err)
	}
	e.appendEvent(&models.RunEvent{RunID: run.ID, EventType: models.RunEventRecoveryCompleted})
	atomic.AddInt64(&e.RunsRecovered, 1)
	if status == models.RunStatusFailed {
		atomic.AddInt64(&e.RunsFailed, 1)
	} else {
		atomic.AddInt64(&e.RunsSucceeded, 1)
		commitConnectorState(e.store, run)
	}
	common.SLog().Info("recovery: run reconciled from event log", common.RunAttr(run.ID), "status", status)
	e.endedWithoutRunner(run)
	return recoveryOutcomeReconciled, nil
}

// markRecoveryFailed forces a non-terminal run to failed because it has no
// recoverable path — its event log cannot confirm what the live process
// would have persisted. Unlike finalizeRecoveredRun, this is recorded with
// the dedicated RunEventRecoveryFailed event type (Tnsor-Labs/brokoli#9),
// distinguishing "recovery invented this outcome because it had no choice"
// from "recovery discovered exactly what the live process would have
// persisted" in the audit trail.
func (e *Engine) markRecoveryFailed(run *models.Run, reason string) (recoveryOutcome, error) {
	// A run with durable cancel intent (models.Run.CancelRequested) whose
	// event log has no recoverable path is the crash-during-cancel case:
	// the user asked for cancellation, the owning process died before
	// finalizing, and recovery is now inventing the outcome. Honor the
	// recorded intent — close it out as cancelled, not failed, so a
	// cancel is never rewritten into a failure by the recovery path the
	// same way #203 stopped the live path from doing it. Runs whose log
	// PROVES a terminal outcome never reach here (finalizeRecoveredRun
	// reconciles those): work that genuinely completed before the crash
	// stays completed even if a cancel arrived too late.
	if run.CancelRequested {
		now := time.Now().UTC()
		errMsg := "recovery: cancellation was requested before the owning process died (" + reason + ")"
		run.Status = models.RunStatusCancelled
		run.FinishedAt = &now
		run.Error = errMsg
		if err := e.storeState(run, stateEvent(run, models.RunEventCancelled)); err != nil {
			return recoveryOutcomeDeferred, fmt.Errorf("persist recovery-cancelled run: %w", err)
		}
		e.appendEvent(&models.RunEvent{RunID: run.ID, EventType: models.RunEventRecoveryCompleted})
		atomic.AddInt64(&e.RunsRecovered, 1)
		common.SLog().Info("recovery: run closed out as cancelled per durable cancel intent", common.RunAttr(run.ID), "reason", reason)
		e.endedWithoutRunner(run)
		return recoveryOutcomeReconciled, nil
	}

	now := time.Now().UTC()
	errMsg := "recovery: " + reason
	run.Status = models.RunStatusFailed
	run.FinishedAt = &now
	run.Error = errMsg
	if err := e.storeState(run, stateEvent(run, models.RunEventRecoveryFailed)); err != nil {
		return recoveryOutcomeDeferred, fmt.Errorf("persist recovery-failed run: %w", err)
	}
	atomic.AddInt64(&e.RunsRecoveryFailed, 1)
	atomic.AddInt64(&e.RunsFailed, 1)
	common.SLog().Error("recovery: run has no recoverable path — marked failed", common.RunAttr(run.ID), "reason", reason)
	e.reportRecoveryFailure(run, errMsg)
	e.endedWithoutRunner(run)
	return recoveryOutcomeFailed, nil
}

// reportRecoveryFailure tells people about a run recovery failed, as
// Runner.failRun does for any other failed run: a dead-letter entry, a
// critical alert, and the failure notifications. Recovery set the run to
// failed and said so only in a metric and a log line, so an operator
// watching the dead-letter queue or the alerts never saw these runs
// (#1013). The run is terminal now and recovery never revisits it, so this
// happens once. A failure here is logged: the run's status is already
// saved, and that is what matters most.
func (e *Engine) reportRecoveryFailure(run *models.Run, errMsg string) {
	pipe, err := e.store.GetPipeline(run.PipelineID)
	if err != nil {
		common.SLog().Warn("recovery: failed run's pipeline could not be read; no dead-letter entry or alert", common.RunAttr(run.ID), "error", err)
		return
	}
	if err := e.store.AddToDLQ(pipe.ID, run.ID, errMsg); err != nil {
		common.SLog().Warn("recovery: add failed run to the dead-letter queue", common.RunAttr(run.ID), "error", err)
	}
	orgID := run.OrgID
	if orgID == "" {
		orgID = pipe.OrgID
	}
	if err := e.store.CreateAlert(&models.Alert{
		ID:           common.NewID(),
		OrgID:        orgID,
		Kind:         models.AlertKindRunFailure,
		Severity:     models.AlertSeverityCritical,
		Title:        fmt.Sprintf("Pipeline %q failed", pipe.Name),
		Body:         errMsg,
		PipelineID:   pipe.ID,
		PipelineName: pipe.Name,
		RunID:        run.ID,
		CreatedAt:    time.Now().UTC(),
	}); err != nil {
		common.SLog().Warn("recovery: create failure alert", common.RunAttr(run.ID), "error", err)
	}
	if e.Notifier != nil && e.Notifier.Enabled() {
		if err := e.Notifier.Send(extensions.Notification{
			Event:      "run.failed",
			Severity:   "critical",
			Title:      fmt.Sprintf("Pipeline \"%s\" failed", pipe.Name),
			Message:    errMsg,
			PipelineID: pipe.ID,
			Pipeline:   pipe.Name,
			RunID:      run.ID,
			Extra:      map[string]string{"schedule": pipe.Schedule},
		}); err != nil {
			common.SLog().Warn("recovery: failure notification", common.RunAttr(run.ID), "error", err)
		}
	}
	NotifyPipelineEvent(pipe, run, "run.failed", errMsg)
}

// closeDanglingNodeRun settles a NodeRun that was in progress when its run was
// interrupted, so it does not sit at status "running" forever on
// a run whose own top-level status is now terminal. markRecoveryFailed only
// ever touched the run row and appended a run-level event — the node's own
// snapshot row (and its event history, which ProjectRun rebuilds state
// from) was left exactly as the dead process last wrote it. Found live:
// runs correctly marked failed by recovery still showed a node stuck at
// "running" in the API/UI indefinitely. Mirrors the normal AttemptFailed
// path in runner.go's executeNode, so a future ProjectRun replay of this
// run sees a consistent, fully-terminal history rather than rediscovering
// the same ambiguity. Best-effort: a failure here is logged, not fatal —
// the run's own terminal status (set right after by markRecoveryFailed)
// is what actually matters for "is this run done."
func (e *Engine) closeDanglingNodeRun(nr *models.NodeRun, reason string) {
	e.closeNodeRecord(nr, reason)
	attempt := nr.Attempt
	e.appendEvent(&models.RunEvent{
		RunID:     nr.RunID,
		NodeID:    nr.NodeID,
		Attempt:   &attempt,
		EventType: models.AttemptFailed,
		Payload: models.RunEventPayload{
			Status:     models.RunStatusFailed,
			NodeRunID:  nr.ID,
			DurationMs: nr.DurationMs,
			Error:      reason,
		},
	})
}

func (e *Engine) closeNodeRecord(nr *models.NodeRun, reason string) {
	nr.Status = models.RunStatusFailed
	nr.Error = reason
	if err := e.store.UpdateNodeRun(nr); err != nil {
		common.SLog().Warn("recovery: failed to close dangling node run", common.RunAttr(nr.RunID), common.NodeAttr(nr.NodeID), "error", err)
	}
}

// latestNodeOutcome returns the record that says how each node ended: that of
// its last attempt. A node that waited has a second record of that attempt in
// the store, from after the run was woken, and it replaces the waiting one in
// whatever order the two come: a database is free to choose it.
func latestNodeOutcome(nodeRuns []models.NodeRun) map[string]models.NodeRun {
	latest := make(map[string]models.NodeRun, len(nodeRuns))
	for _, nr := range nodeRuns {
		seen, ok := latest[nr.NodeID]
		if !ok || nr.Attempt > seen.Attempt || nr.Attempt == seen.Attempt && seen.Status == models.RunStatusWaiting {
			latest[nr.NodeID] = nr
		}
	}
	return latest
}

func isTerminalAttemptStatus(s models.AttemptStatus) bool {
	return s == models.AttemptStatusCompleted || s == models.AttemptStatusFailed
}
