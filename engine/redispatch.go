package engine

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// Pending-run redispatch sweep (Tnsor-Labs/brokoli#216).
//
// RunPipelineAsync's outbox transaction guarantees that by the time a run
// is accepted, a durable execution_attempts record exists proving dispatch
// was intended — "making the run reconcilable on restart", as its comment
// promises. This sweep is the consumer that promise was waiting for: until
// it existed, nothing ever read the outbox after the fact, so a dispatch
// lost AFTER a successful enqueue — a Redis restart wiping a non-persistent
// queue (live-verified: 5 queued runs stranded pending forever), or a
// message dropped for any other reason — had no recovery path. Startup
// recovery deliberately leaves pending runs alone ("redelivery is the job
// queue's responsibility"), which is correct for a healthy queue and
// meaningless for a wiped one.
//
// The sweep is safe to run on every instance concurrently, without leader
// gating, because every step is idempotent: JobQueue.Enqueue is idempotent
// by job ID (re-enqueuing an identical job must not create another pending
// delivery — the interface contract), and even a genuinely duplicate
// delivery is settled harmlessly by ExecuteQueuedRun's ClaimPendingRun
// compare-and-swap. The grace window keeps the sweep from churning on
// runs that are simply waiting their turn in a healthy backlog — where
// re-enqueueing would be a dedup no-op anyway.
const (
	DefaultPendingRedispatchInterval = 60 * time.Second
	DefaultPendingRedispatchGrace    = 2 * time.Minute
)

// StartPendingRedispatchSweep launches the background sweep. Call it after
// JobQueue is wired; it is a no-op on engines without a queue (in-process
// mode runs everything directly and has no dispatch to lose).
func (e *Engine) StartPendingRedispatchSweep(interval, grace time.Duration) {
	if e.JobQueue == nil {
		return
	}
	e.sweeping.Store(true)
	e.goBG(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-e.shutdown:
				return
			case <-ticker.C:
				n, err := e.redispatchPendingOnce(grace)
				if err != nil {
					common.SLog().Warn("pending-run redispatch sweep failed", "error", err)
					continue
				}
				if n > 0 {
					common.SLog().Info("pending-run redispatch sweep re-enqueued lost dispatches", "count", n)
				}
			}
		}
	})
}

// sweepWillPublish reports whether the sweep puts a run of pipe that the queue
// did not take on the queue later, for the same workers: it knows only what the
// pipeline requires of them, and not what a caller asked for besides.
func (e *Engine) sweepWillPublish(pipe *models.Pipeline, capabilities []string) bool {
	if _, recorded := e.store.(store.ExecutionAttemptStore); !recorded || !e.sweeping.Load() {
		return false
	}
	required, err := e.ConnResolver.PipelineRequiredCapabilities(pipe)
	return err == nil && !slices.ContainsFunc(capabilities, func(c string) bool { return !slices.Contains(required, c) })
}

// redispatchPendingOnce re-enqueues every pending run whose committed
// outbox intent is older than grace, returning how many it enqueued.
func (e *Engine) redispatchPendingOnce(grace time.Duration) (int, error) {
	attemptStore, ok := e.store.(store.ExecutionAttemptStore)
	if !ok {
		// Without an outbox there is no durable proof a pending run was
		// ever dispatched (versus e.g. mid-creation), so nothing safe to do.
		return 0, nil
	}
	redispatched := 0
	afterID := ""
	for {
		runs, hasNext, err := e.store.ListNonTerminalRuns(afterID, recoveryBatchSize)
		if err != nil {
			return redispatched, err
		}
		for i := range runs {
			run := &runs[i]
			if run.Status != models.RunStatusPending {
				continue
			}
			// The pipeline-level outbox row: node_id and instance_key
			// empty, attempt 0 — exactly what RunPipelineAsync commits.
			attempt, aErr := attemptStore.GetExecutionAttempt(run.ID, "", "", 0)
			if aErr != nil || attempt == nil {
				// No dispatch intent on record (in-process run mid-create,
				// or a pre-outbox row): not this sweep's to touch.
				continue
			}
			if attempt.Status != models.AttemptStatusQueued {
				continue
			}
			if time.Since(attempt.CreatedAt) < grace {
				continue
			}
			pipe, pErr := e.queuedPipeline(run)
			if pErr != nil {
				common.SLog().Warn("pending-run redispatch cannot read the pipeline",
					common.RunAttr(run.ID), "error", pErr)
				continue
			}
			enqErr := e.enqueueAgain(run, pipe)
			if errors.Is(enqErr, extensions.ErrJobConflict) {
				// The queue knows this run already, which is normal in a long
				// backlog: the job made here differs in its time at least.
				common.SLog().Debug("pending run is known to the queue", common.RunAttr(run.ID))
				continue
			}
			if enqErr != nil {
				common.SLog().Warn("pending-run redispatch enqueue failed",
					common.RunAttr(run.ID), "error", enqErr)
				continue
			}
			redispatched++
		}
		if !hasNext || len(runs) == 0 {
			break
		}
		afterID = runs[len(runs)-1].ID
	}
	return redispatched, nil
}

// queuedPipeline is the pipeline that a worker will execute for run: the
// version that a resumed run goes on with, or else the current one.
func (e *Engine) queuedPipeline(run *models.Run) (*models.Pipeline, error) {
	if run.ResumedFromRunID != "" {
		return e.resolvePipelineForRun(run.PipelineID, run.PipelineVersion)
	}
	return e.store.GetPipeline(run.PipelineID)
}

// enqueueAgain puts a run back on the queue, for a worker that can run it.
func (e *Engine) enqueueAgain(run *models.Run, pipe *models.Pipeline) error {
	capabilities, err := e.ConnResolver.PipelineRequiredCapabilities(pipe)
	if err != nil {
		return fmt.Errorf("pipeline worker requirements: %w", err)
	}
	return e.JobQueue.Enqueue(pipelineRunJob(run, pipe, capabilities))
}

// pipelineRunJob is the queue's job for a pipeline run, given only to a
// worker that has capabilities.
func pipelineRunJob(run *models.Run, pipe *models.Pipeline, capabilities []string) extensions.RunJob {
	job := extensions.RunJob{
		ID:                   run.ID,
		PipelineID:           run.PipelineID,
		RunID:                run.ID,
		OrgID:                run.OrgID,
		Tenant:               tenantOf(pipe),
		EnqueuedAt:           time.Now().UTC(),
		IdempotencyKey:       run.ID,
		RequiredCapabilities: capabilities,
	}
	if run.ResumedFromRunID != "" {
		job.Kind = ResumedRunJob
	}
	if len(run.Params) > 0 {
		job.Params = run.Params
	}
	return job
}

// ResumedRunJob is the kind of job that is a resumed run. A worker executes it
// with ExecuteQueuedRun, like a run without a kind. The kind keeps it from a
// worker of an older version, which would run every node again and with that
// repeat the writes that had succeeded; that worker returns a job whose kind it
// does not know to the queue.
const ResumedRunJob = "resumed-run"
