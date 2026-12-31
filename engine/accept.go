package engine

// Accepting a run: every run that is started, by whomever and wherever it will
// execute, is let through and recorded by what is in this file and in
// overlap.go. Whose run it is comes from the pipeline and not from the caller,
// so a run cannot end up in another tenant than its pipeline.

import (
	"cmp"
	"database/sql"
	"fmt"
	"maps"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
)

// AcceptRun records a run of a pipeline without executing it. It is for a host
// that places runs itself, and does all that the engine does before a run of
// its own: a draft, an invalid pipeline and parameters it does not declare are
// refused, and then no run exists.
//
// The status of the run says what to do with it. A pending one may go now. A
// blocked one does not run, because of a dependency or because it may not
// overlap another run. A waiting one has its turn later: the scheduler wakes it
// then and offers it to WakeHandoff.
func (e *Engine) AcceptRun(pipelineID string, opts RunOptions) (*models.Run, error) {
	ready, err := e.loadRunnable(pipelineID, opts)
	if err != nil {
		return nil, err
	}
	pipe, run := ready.pipe, ready.runner(e, opts).newRun(time.Now().UTC())
	if blocked, err := e.blockedByDependency(pipe, run, opts.TriggeredBy); err != nil || blocked {
		return run, err
	}
	run.Status, run.TraceID = models.RunStatusPending, "" // whoever executes it has a trace
	takes, err := e.takesTurns(pipe, run.ParentRunID)
	if err != nil {
		return nil, err
	}
	if takes {
		if held, err := e.recordInTurn(pipe, run, opts.TriggeredBy, opts.Resume.events(run.ID)...); err != nil || held {
			return run, err
		}
	} else if err := e.store.CreateRun(run); err != nil {
		return nil, fmt.Errorf("create run: %w", err)
	}
	recordRunAttribution(e.store, run.ID, opts.TriggeredBy)
	for _, event := range opts.Resume.events(run.ID) {
		e.appendEvent(event)
	}
	return run, nil
}

// PipelineFor is the pipeline that AcceptRun would accept a run of, for a host
// that has to send it somewhere. It is refused for the same reasons.
func (e *Engine) PipelineFor(pipelineID string, opts RunOptions) (*models.Pipeline, error) {
	ready, err := e.loadRunnable(pipelineID, opts)
	if err != nil {
		return nil, err
	}
	return ready.pipe, nil
}

// recordInTurn records a run of a pipeline whose runs take turns. Until it is
// recorded no other run sees it. It returns true if the run does not start now;
// events are recorded with it then, and are the caller's otherwise.
func (e *Engine) recordInTurn(pipe *models.Pipeline, run *models.Run, by *models.RunAttribution, events ...*models.RunEvent) (held bool, err error) {
	err = e.store.WithTx(func(tx *sql.Tx) error {
		if held, err = e.holdBackTx(tx, pipe, run, nil, events...); err != nil || held {
			return err
		}
		return e.store.CreateRunTx(tx, run)
	})
	if err != nil {
		return false, fmt.Errorf("create run: %w", err)
	}
	if held {
		e.heldBack(pipe, run, by)
	}
	return held, nil
}

// blockedByDependency records run as blocked if a dependency of its pipeline
// is not satisfied. It is still a run somebody asked for, and the one most
// likely to prompt "who triggered this and why did it not go?". A resumed run
// is not blocked: the run it goes on from was let through.
func (e *Engine) blockedByDependency(pipe *models.Pipeline, run *models.Run, by *models.RunAttribution) (bool, error) {
	if run.ResumedFromRunID != "" {
		return false, nil
	}
	now := time.Now().UTC()
	ok, _, reason := CheckDependencies(e.store, pipe, now)
	if ok {
		return false, nil
	}
	run.Status, run.Error, run.TraceID = models.RunStatusBlocked, reason, ""
	run.StartedAt, run.FinishedAt = &now, &now
	if err := e.storeWithEvent(createdEvent(run), func(tx *sql.Tx) error { return e.store.CreateRunTx(tx, run) }); err != nil {
		return false, fmt.Errorf("create blocked run: %w", err)
	}
	recordRunAttribution(e.store, run.ID, by)
	return true, nil
}

// createdEvent is the first event of a run that has just been recorded.
func createdEvent(run *models.Run) *models.RunEvent {
	return &models.RunEvent{RunID: run.ID, EventType: models.RunEventCreated, Payload: models.RunEventPayload{
		Status:           run.Status,
		PipelineID:       run.PipelineID,
		StartedAt:        run.StartedAt,
		FinishedAt:       run.FinishedAt,
		TraceID:          run.TraceID,
		Error:            run.Error,
		Params:           run.Params,
		PipelineVersion:  run.PipelineVersion,
		ResumedFromRunID: run.ResumedFromRunID,
		BlockedByRunID:   run.BlockedByRunID,
	}}
}

// runnable is a pipeline that may run, with what a run of it records.
type runnable struct {
	pipe       *models.Pipeline
	version    int
	parameters map[string]any
}

// loadRunnable refuses a draft, which skips validation when it is saved and
// would otherwise run as it is (#107), a pipeline that is not valid, and
// parameters that are not those it declares. No run is recorded for them.
func (e *Engine) loadRunnable(pipelineID string, opts RunOptions) (*runnable, error) {
	if plan := opts.Resume; plan != nil {
		// It was let through when the earlier run started.
		pipe, err := e.resolvePipelineForRun(pipelineID, plan.PipelineVersion)
		return &runnable{pipe: pipe, version: plan.PipelineVersion, parameters: opts.TypedParams}, err
	}
	pipe, err := e.store.GetPipeline(pipelineID)
	if err != nil {
		return nil, fmt.Errorf("get pipeline: %w", err)
	}
	if pipe.Draft {
		return nil, ErrPipelineIsDraft
	}
	if ve := ValidatePipeline(pipe, e.Executors...); ve.HasErrors() {
		return nil, ve
	}
	r := &runnable{pipe: pipe}
	// ADR-032 section 3 rule 4. A pipeline that declares no parameters is not
	// affected by those it is given.
	if len(pipe.Parameters) > 0 {
		if r.parameters, err = taskinterface.ResolveParameters(pipe.Parameters, opts.TypedParams); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrParameterResolution, err)
		}
	}
	if r.version, err = resolveRunPipelineVersion(e.store, pipe); err != nil {
		return nil, fmt.Errorf("resolve pipeline version: %w", err)
	}
	return r, nil
}

// runner is the runner of a new run that opts asks for.
func (p *runnable) runner(e *Engine, opts RunOptions, requiredCapabilities ...[]string) *Runner {
	r := e.newRunRunner(p.pipe, requiredCapabilities...)
	r.preRunID = opts.runID()
	r.orgID = cmp.Or(p.pipe.OrgID, opts.OrgID)
	r.pipelineVersion = p.version
	r.params = opts.Params
	r.parameters = p.parameters
	r.trigger = opts.Trigger
	r.triggeredBy = opts.TriggeredBy
	r.parentRunID = opts.ParentRunID
	r.parentNodeID = opts.ParentNodeID
	r.intervalStart = opts.DataIntervalStart
	r.intervalEnd = opts.DataIntervalEnd
	if plan := opts.Resume; plan != nil {
		r.resumedFromRunID, r.reused = plan.FromRunID, maps.Clone(plan.Reused)
	}
	return r
}
