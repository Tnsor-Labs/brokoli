package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/tracing"
	"github.com/Tnsor-Labs/brokoli/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// ErrInvalidQueuedRun identifies a malformed or orphaned queue delivery that
// cannot become valid through retry.
var ErrInvalidQueuedRun = errors.New("invalid queued run")

// ExecuteQueuedRun executes a previously accepted run using its durable ID.
// Only the delivery that atomically transitions pending to running executes;
// duplicate deliveries return the existing run without repeating side effects.
func (e *Engine) ExecuteQueuedRun(runID, pipelineID string, params map[string]string) (*models.Run, error) {
	if e.closing() {
		return nil, ErrEngineClosed
	}
	// A job that fails goes back to the queue at once, and after a few times it
	// is given up. So this waits for a database that is away.
	accepted, err := e.getRunWhenReachable(runID)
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

	runner, err := e.queuedRunner(accepted)
	if err != nil {
		return e.failAcceptedRun(accepted, err)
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
	e.appendEvent(claimedEvent(accepted))

	_, executeErr := e.executeAccepted(claimCtx, runner, accepted)
	persisted, err := e.getRunWhenReachable(runID)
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

// claimedEvent says that a run that was recorded earlier has now started.
func claimedEvent(run *models.Run) *models.RunEvent {
	return &models.RunEvent{
		RunID:     run.ID,
		EventType: models.RunEventClaimed,
		Payload: models.RunEventPayload{
			Status:    models.RunStatusRunning,
			StartedAt: run.StartedAt,
			TraceID:   run.TraceID,
			Params:    run.Params,
		},
	}
}

// executeAccepted executes a run that was recorded earlier and is now
// running, with the runner of queuedRunner.
func (e *Engine) executeAccepted(ctx context.Context, runner *Runner, accepted *models.Run) (*models.Run, error) {
	runID := accepted.ID
	runner.params = accepted.Params
	runner.acceptedRun = accepted
	// Without this a WORKER's runner has no issuer, so a task input over
	// the inline row cap is refused ("this server issues no data
	// capabilities") instead of staged by reference -- in exactly the
	// deployment where remote dispatch, and therefore that whole path,
	// is the only thing that runs. runPipelineAsync sets it too; the two
	// constructors must agree, which is what
	// TestRunnerConstructorsPropagateTheSameEngineFields pins.
	runner.parentCtx = ctx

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

	defer e.takeSlot(runner.pipe)()
	atomic.AddInt64(&e.RunsTotal, 1)

	run, err := runner.Execute()
	e.countRunOutcome(err)
	return run, err
}

// queuedRunner is the runner of a run that came from the queue.
func (e *Engine) queuedRunner(accepted *models.Run) (*Runner, error) {
	if accepted.ResumedFromRunID != "" {
		return e.queuedResumeRunner(accepted)
	}
	pipe, err := e.store.GetPipeline(accepted.PipelineID)
	if err != nil {
		return nil, fmt.Errorf("get pipeline: %w", err)
	}
	// A pipeline can be turned back into a draft only by an admin editing
	// the row directly, but a run already sitting on the queue would
	// otherwise execute it. Fail the run rather than run unvalidated
	// work.
	if pipe.Draft {
		return nil, ErrPipelineIsDraft
	}
	// The version the run was accepted with: the pipeline may have changed
	// while the run waited.
	if pipe, err = e.resolvePipelineForRun(accepted.PipelineID, accepted.PipelineVersion); err != nil {
		return nil, err
	}
	if ve := ValidatePipeline(pipe, e.Executors...); ve.HasErrors() {
		return nil, ve
	}
	runner := e.newRunRunner(pipe)
	runner.orgID = pipe.OrgID
	return runner, nil
}

func (e *Engine) failAcceptedRun(run *models.Run, cause error) (*models.Run, error) {
	now := time.Now().UTC()
	run.Status = models.RunStatusFailed
	run.Error = cause.Error()
	run.FinishedAt = &now
	if err := e.storeState(run, stateEvent(run, models.RunEventTerminal)); err != nil {
		return nil, fmt.Errorf("%v; persist failed run: %w", cause, err)
	}
	e.endedWithoutRunner(run)
	return run, cause
}

func isTerminalRunStatus(status models.RunStatus) bool {
	switch status {
	case models.RunStatusSuccess, models.RunStatusFailed, models.RunStatusCancelled, models.RunStatusBlocked:
		return true
	default:
		return false
	}
}
