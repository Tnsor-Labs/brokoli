package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync/atomic"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// ErrParameterResolution wraps a taskinterface.ResolveParameters failure
// (ADR-032 section 3 rule 4) so callers -- notably the HTTP layer -- can
// distinguish "the submitted run parameters are invalid" (client error) from
// other runPipelineAsync failures via errors.Is.
var ErrParameterResolution = errors.New("run parameter resolution failed")

// ErrPipelineIsDraft is returned when something tries to run a pipeline
// that is still a draft. A draft has not been through executable
// validation, so running it is not merely discouraged, it is not
// meaningfully possible (#107).
var ErrPipelineIsDraft = errors.New("pipeline is a draft and cannot run until it is published")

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
	v, err := SaveVersion(s, pipe, "auto-snapshot at first run")
	if err != nil {
		return 0, fmt.Errorf("save initial pipeline version: %w", err)
	}
	return v, nil
}

// SaveVersion stores pipe as its next version, without its webhook token: a
// version is a definition, and a rollback must not bring back an old token.
func SaveVersion(s store.Store, pipe *models.Pipeline, message string) (int, error) {
	snapshot, err := json.Marshal(pipe.WithoutWebhookToken())
	if err != nil {
		return 0, fmt.Errorf("snapshot pipeline: %w", err)
	}
	return s.SavePipelineVersion(pipe.ID, string(snapshot), message)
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
	// Whose pipeline it is, is what is true now. The snapshot says it as of
	// when it was made, or not at all if that was before tenants existed, and
	// connections and variables are looked up by it.
	live, err := e.store.GetPipeline(pipelineID)
	if err != nil {
		return nil, fmt.Errorf("get pipeline: %w", err)
	}
	pipe.OrgID, pipe.WorkspaceID = live.OrgID, live.WorkspaceID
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
	TypedParams map[string]any
	// RunID is the ID the run is created with, instead of a generated
	// one: for a process executing a run another process already created
	// and refers to by that ID, and for a run that must be created once.
	RunID string
	// ParentRunID and ParentNodeID link a child run to the `call` node that
	// started it (ADR-050 phase 3). Both empty for a run not started by a
	// call. Stamped on the run at creation so the parent can resume by
	// looking its child up, and cancelling the parent cancels it.
	ParentRunID  string
	ParentNodeID string
	// Resume makes this run go on from an earlier one. The pipeline is then
	// the version which that run executed.
	Resume *ResumePlan
	// OrgID is the organization that asks. The run is of its pipeline's
	// organization, and of this one only if the pipeline has none, as one from
	// before there were organizations.
	OrgID string
}

// runID is the ID of the run to create.
func (o *RunOptions) runID() string {
	if o.RunID != "" {
		return o.RunID
	}
	return common.NewID()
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
	runner.onStart, runner.onEnd = e.reportRunStart, e.reportRunEnd
	return runner
}

func (e *Engine) configureRunner(r *Runner) *Runner {
	r.nativeADBCWorker = e.NativeADBCWorker
	r.waitInPlace = e.WaitInPlace
	r.unitJobQueue = e.UnitJobQueue
	r.callStarter = e
	r.pipelineApplier = e.PipelineApplier
	return r
}

// RunPipelineOpts is RunPipeline with the run's provenance attached.
func (e *Engine) RunPipelineOpts(pipelineID string, opts RunOptions) (*models.Run, error) {
	if e.closing() {
		return nil, ErrEngineClosed
	}
	ready, err := e.loadRunnable(pipelineID, opts)
	if err != nil {
		return nil, err
	}
	pipe, runner := ready.pipe, ready.runner(e, opts)
	// Registered under this ID, so that the run can be cancelled.
	runID := runner.preRunID
	run := runner.newRun(time.Now().UTC())
	if blocked, err := e.blockedByDependency(pipe, run, opts.TriggeredBy); err != nil {
		return nil, err
	} else if blocked {
		return run, nil
	}
	if held, err := e.startInTurn(runner); err != nil || held {
		return runner.run, err
	}
	e.mu.Lock()
	e.active[runID] = runner
	e.mu.Unlock()

	release := e.takeSlot(pipe)
	atomic.AddInt64(&e.RunsTotal, 1)

	resultCh := make(chan runResult, 1)
	e.bg.Go(func() {
		defer release()
		defer func() {
			e.mu.Lock()
			delete(e.active, runID)
			e.mu.Unlock()
		}()
		run, err := runner.Execute()
		e.countRunOutcome(err)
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
func (e *Engine) RunPipelineAsyncWithParameters(pipelineID string, legacyParams map[string]string, typedParams map[string]any) (string, error) {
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

func (e *Engine) runPipelineAsync(useJobQueue bool, pipelineID string, requiredCapabilities []string, typedParams map[string]any, params ...map[string]string) (string, error) {
	opts := RunOptions{TypedParams: typedParams}
	if len(params) > 0 && params[0] != nil {
		opts.Params = params[0]
	}
	return e.runPipelineAsyncOpts(useJobQueue, pipelineID, requiredCapabilities, opts)
}

func (e *Engine) runPipelineAsyncOpts(useJobQueue bool, pipelineID string, requiredCapabilities []string, opts RunOptions) (string, error) {
	if e.closing() {
		return "", ErrEngineClosed
	}
	ready, err := e.loadRunnable(pipelineID, opts)
	if err != nil {
		return "", err
	}
	return e.startAsync(ready, useJobQueue, requiredCapabilities, opts)
}

func (e *Engine) startAsync(ready *runnable, useJobQueue bool, requiredCapabilities []string, opts RunOptions) (string, error) {
	pipe := ready.pipe
	if useJobQueue {
		if IsGenerator(pipe) && e.generatorsRefused() {
			return "", ErrGeneratorsNotOnWorkers
		}
		capabilities, err := e.ConnResolver.PipelineRequiredCapabilities(pipe)
		if err != nil {
			return "", fmt.Errorf("pipeline worker requirements: %w", err)
		}
		requiredCapabilities = appendUniqueCapabilities(requiredCapabilities, capabilities)
	}

	runner := ready.runner(e, opts, requiredCapabilities)
	run := runner.newRun(time.Now().UTC())
	if blocked, err := e.blockedByDependency(pipe, run, opts.TriggeredBy); err != nil || blocked {
		return run.ID, err
	}
	if useJobQueue && e.JobQueue != nil {
		run.Status, run.StartedAt, run.TraceID = models.RunStatusPending, nil, ""
		return e.enqueueRun(pipe, run, requiredCapabilities, opts.TriggeredBy, opts.Resume.events(run.ID)...)
	}
	return e.startInProcess(runner, run.ID, opts.Resume.events(run.ID)...)
}

// enqueueRun records a pending run of pipe and gives it to the queue, for a
// worker that has capabilities. events are recorded together with it.
func (e *Engine) enqueueRun(pipe *models.Pipeline, accepted *models.Run, capabilities []string, triggeredBy *models.RunAttribution, events ...*models.RunEvent) (string, error) {
	takesTurns, err := e.takesTurns(pipe, accepted.ParentRunID)
	if err != nil {
		return "", err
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
	held := false
	if err := e.store.WithTx(func(tx *sql.Tx) (err error) {
		if takesTurns {
			if held, err = e.holdBackTx(tx, pipe, accepted, &turnQueue{Capabilities: capabilities}, events...); err != nil || held {
				return err
			}
		}
		if err := e.store.CreateRunTx(tx, accepted); err != nil {
			return fmt.Errorf("create pending run: %w", err)
		}
		for _, event := range append([]*models.RunEvent{createdEvent(accepted)}, events...) {
			if err := e.store.AppendEventTx(tx, event); err != nil {
				return fmt.Errorf("append %s event: %w", event.EventType, err)
			}
		}
		return e.recordDispatchTx(tx, accepted.ID)
	}); err != nil {
		return "", err
	}
	if held {
		e.heldBack(pipe, accepted, triggeredBy)
		return accepted.ID, nil
	}
	// Outside the transaction on purpose. The run and its outbox
	// record must commit together for #7's reconcilability; a
	// provenance row is not part of that guarantee, and failing the
	// dispatch because it could not be written would trade an outage
	// for a reporting gap.
	recordRunAttribution(e.store, accepted.ID, triggeredBy)
	if err := e.publish(accepted, pipe, capabilities); err != nil {
		return "", err
	}
	return accepted.ID, nil
}

// recordDispatchTx writes the durable dispatch-intent/outbox record
// (Tnsor-Labs/brokoli#7) of a run. NodeID/Attempt stay at their zero values:
// this is a pipeline-level outbox row, not a per-node one; see
// models.ExecutionAttempt's doc comment. IdempotencyKey is the run ID itself:
// already a globally unique, stable identity for this dispatch.
func (e *Engine) recordDispatchTx(tx *sql.Tx, runID string) error {
	attempts, ok := e.store.(store.ExecutionAttemptStore)
	if !ok {
		return nil
	}
	err := attempts.CreateExecutionAttemptTx(tx, &models.ExecutionAttempt{
		RunID:          runID,
		Status:         models.AttemptStatusQueued,
		IdempotencyKey: runID,
	})
	if err != nil {
		return fmt.Errorf("create execution attempt outbox record: %w", err)
	}
	return nil
}

// publish gives a pending run to the queue. If the queue does not take it, the
// run stays pending for the redispatch sweep, or else it has failed.
func (e *Engine) publish(accepted *models.Run, pipe *models.Pipeline, capabilities []string) error {
	job := pipelineRunJob(accepted, pipe, slices.Clone(capabilities))
	if err := e.JobQueue.Enqueue(job); err != nil {
		if e.sweepWillPublish(pipe, capabilities) {
			common.SLog().Warn("the queue did not take a run; it stays pending and is queued again",
				common.RunAttr(accepted.ID), "error", err)
			return nil
		}
		now := time.Now().UTC()
		accepted.Status = models.RunStatusFailed
		accepted.Error = "queue publication failed: " + err.Error()
		accepted.FinishedAt = &now
		if updateErr := e.storeState(accepted, stateEvent(accepted, models.RunEventTerminal)); updateErr != nil {
			return fmt.Errorf("enqueue job: %v; mark run failed: %w", err, updateErr)
		}
		return fmt.Errorf("enqueue job: %w", err)
	}
	e.appendEvent(&models.RunEvent{
		RunID:     accepted.ID,
		EventType: models.RunEventQueued,
		Payload: models.RunEventPayload{
			Status: models.RunStatusPending,
		},
	})
	return nil
}

// startInProcess records the run under runID, executes it in the background
// and returns: every run this process starts for somebody who does not wait
// can be cancelled, counts against the limit of concurrent runs, and starts
// its dependents when it ends. events are recorded with it.
func (e *Engine) startInProcess(runner *Runner, runID string, events ...*models.RunEvent) (string, error) {
	runner.preRunID = runID
	switch held, err := e.startInTurn(runner, events...); {
	case err != nil:
		return "", err
	case held:
		return runID, nil
	}
	e.mu.Lock()
	e.active[runID] = runner
	e.mu.Unlock()

	release := e.takeSlot(runner.pipe)

	// The run is recorded before the id is handed out: the caller answers
	// with it at once (202), and a client that asks for the run right away
	// must find it, not a 404 while the goroutine has yet to write it.
	if runner.run == nil {
		if err := runner.startRun(time.Now().UTC()); err != nil {
			release()
			e.mu.Lock()
			delete(e.active, runID)
			e.mu.Unlock()
			return "", err
		}
	}
	for _, event := range events {
		e.appendEvent(event)
	}
	atomic.AddInt64(&e.RunsTotal, 1)

	e.bg.Go(func() {
		defer release()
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

type runResult struct {
	run *models.Run
	err error
}
