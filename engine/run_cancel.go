package engine

import (
	"errors"
	"fmt"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// CancelRun stops a running pipeline.
func (e *Engine) CancelRun(runID string) error {
	// Durable intent first, before any acting: the acting halves below can
	// all be lost (this process can die after the local ctx-cancel but
	// before the runner finalizes; a relay broadcast is fire-and-forget),
	// but this conditional row write cannot. The Runner re-checks the flag
	// before it starts a node, and recovery honors it when closing out a run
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
	if run.Status == models.RunStatusCancelled && intentPersisted {
		return nil // its Runner saw the intent and stopped before this looked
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
				e.cancelledWithoutRunner(run, now)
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
		if intentPersisted && e.wakeToStop(runID) {
			return nil
		}
		if canceller, ok := e.store.(store.WaitingRunCanceller); ok {
			now := time.Now().UTC()
			cancelled, cErr := canceller.CancelWaitingRun(runID, now)
			if cErr != nil {
				return fmt.Errorf("cancel waiting run %s: %w", runID, cErr)
			}
			if cancelled {
				_, _ = e.store.DeleteParkedWait(runID) // the park is moot; a stale row is ignored by the watcher anyway
				e.cancelledWithoutRunner(run, now)
				return nil
			}
			// It woke: record the intent now that it is running, so its
			// Runner starts no more nodes.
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
	// Runner picks it up before its next node, so the cancel succeeds
	// — with node-boundary latency instead of the broadcaster's immediacy.
	if intentPersisted {
		return nil
	}
	return fmt.Errorf("run %s not found or already completed", runID)
}

// cancelledWithoutRunner tells of a run that was cancelled while no Runner had
// it, and does what its Runner would have done at the end.
func (e *Engine) cancelledWithoutRunner(run *models.Run, at time.Time) {
	e.appendEvent(&models.RunEvent{
		RunID:     run.ID,
		EventType: models.RunEventCancelled,
		Payload: models.RunEventPayload{
			Status:     models.RunStatusCancelled,
			FinishedAt: &at,
			Error:      "cancelled by user",
		},
	})
	e.emitCancelledEvent(run.ID, run.PipelineID, "")
	run.Status = models.RunStatusCancelled
	e.endedWithoutRunner(run)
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
		event := stateEvent(run, models.RunEventCancelled)
		event.Payload.Error = "cancelled by user"
		if err := e.storeState(run, event); err != nil { // its Runner stores it too
			common.SLog().Warn("store the cancel of a run", common.RunAttr(runID), "error", err)
		}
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

// ErrRunCancelled is the error a run returns when it was cancelled. Its
// text is the one a cancelled run has always reported.
var ErrRunCancelled = errors.New("pipeline cancelled")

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
// runNodes looks at the flag before it starts a node, which is not enough
// while one node runs for a long time: a message that was lost then left a
// cancelled run going to its end. With this a run converges within
// cancelIntentPollInterval, whatever happens to the message.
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

// finalizeCancelled persists the run as cancelled and emits the cancellation
// event, hook, and log line. It returns the "pipeline cancelled" error the
// caller should propagate as Execute's error.
func (r *Runner) finalizeCancelled() error {
	r.endStepWaits(extensions.StopCancelled)
	r.flushLogs()
	finishTime := time.Now().UTC()
	r.run.Status = models.RunStatusCancelled
	r.run.FinishedAt = &finishTime
	// A cancellation is a terminal outcome with a reason, and it is the
	// projection's value for this run too (RunEventCancelled sets
	// run.Error from this payload).
	r.run.Error = "cancelled"
	if err := r.storeState(stateEvent(r.run, models.RunEventCancelled)); err != nil {
		return fmt.Errorf("persist cancelled run: %w", err)
	}
	r.emit(models.Event{Type: models.EventRunFailed, RunID: r.run.ID, PipelineID: r.pipe.ID, Status: models.RunStatusCancelled, Error: "cancelled"})
	// No on_failure: a cancel is someone's decision, not a failure, and a
	// hook that pages on failure would page for every cancel. It called
	// on_failure with "cancelled by user" until it was decided otherwise.
	common.SLog().Info("run finished", common.RunAttr(r.run.ID), common.PipelineAttr(r.pipe.ID),
		"status", models.RunStatusCancelled)
	return ErrRunCancelled
}
