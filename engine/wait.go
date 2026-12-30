package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
	"github.com/Tnsor-Labs/brokoli/store"
)

// Deferrable waits (#399): a wait node that has not started yet is the
// natural unit of deferral -- nothing has to suspend user code mid-flight,
// which was the hardest part of the prior art's design. When the condition
// is not met NOW, the run parks: its row goes to status "waiting", a
// ParkedWait lands in the store (restart-durable), and the run's
// concurrency slot frees. One leader-gated watcher polls every parked
// condition and wakes the run -- the SAME run, via the acceptedRun path --
// when its condition fires. Timeouts are part of the condition: "wait at
// most 6h, then fail naming what was waited for".

// waitPollDefault and waitTimeoutDefault are the condition's defaults.
const (
	waitPollDefault    = 30 * time.Second
	waitTimeoutDefault = 6 * time.Hour
)

// waitCondition is a wait node's declarative condition.
type waitCondition struct {
	// Type: file_exists | http | interval_elapsed | pipeline.
	Type string `json:"condition"`

	// file_exists: a local path or glob; met when it matches anything.
	Path string `json:"path,omitempty"`

	// http: met when GET returns ExpectStatus (default 200). The request
	// goes through the netguard-guarded client (ADR-022) -- a wait node
	// must not become an SSRF probe.
	URL          string `json:"url,omitempty"`
	ExpectStatus int    `json:"expect_status,omitempty"`

	// interval_elapsed: met when now >= the run's data_interval_end plus
	// Offset (ADR-028 pairing: "wait until the slice is really over").
	Offset string `json:"offset,omitempty"`

	// pipeline: met when the named pipeline's latest run succeeded --
	// today's dependency-gate shape, expressible as a wait.
	PipelineID string `json:"pipeline_id,omitempty"`

	// child_run: met when the run with ChildRunID reaches a terminal state
	// (ADR-050 phase 3). Not a wait node's own condition -- a `call` node
	// parks its run on this after starting its child, so the same watcher
	// that wakes a wait wakes a call when its child finishes.
	ChildRunID string `json:"child_run_id,omitempty"`

	// any and time: see waitsForAny and waitsForTime. Not conditions an
	// author can write either.
	Any []pendingWait `json:"any,omitempty"`
	At  time.Time     `json:"at,omitzero"`
	// Queue is set for waitsForTurn when the run then goes to a worker.
	Queue *turnQueue `json:"queue,omitempty"`
	// Message is what a step says it waits for.
	Message string `json:"message,omitempty"`

	PollInterval string `json:"poll_interval,omitempty"`
	Timeout      string `json:"timeout,omitempty"`
}

// forStep says that a step is among what is waited for (step_wait.go).
func (c waitCondition) forStep() bool {
	return c.Type == waitsForTime || slices.ContainsFunc(c.Any, func(w pendingWait) bool { return w.Condition.forStep() })
}

// asksAServer says that another server has to answer before it is known whether
// c is met, which can take as long as waitHTTPClient allows.
func (c waitCondition) asksAServer() bool {
	return c.Type == "http" || slices.ContainsFunc(c.Any, func(w pendingWait) bool { return w.Condition.asksAServer() })
}

// WaitParkError is how a wait node whose condition is not yet met leaves
// the runner: not a failure -- the signal to park. It carries everything
// the ParkedWait row needs.
type WaitParkError struct {
	NodeID    string
	Condition waitCondition
	Poll      time.Duration
	Deadline  time.Time
}

func (e *WaitParkError) Error() string {
	return fmt.Sprintf("wait node %s: condition %q not yet met; parking", e.NodeID, e.Condition.Type)
}

// parseWaitCondition reads a wait node's (variable-resolved) config.
func parseWaitCondition(node models.Node) (waitCondition, time.Duration, time.Duration, error) {
	raw, err := json.Marshal(node.Config)
	if err != nil {
		return waitCondition{}, 0, 0, err
	}
	var c waitCondition
	if err := json.Unmarshal(raw, &c); err != nil {
		return waitCondition{}, 0, 0, fmt.Errorf("wait config: %w", err)
	}
	poll, timeout := waitPollDefault, waitTimeoutDefault
	if c.PollInterval != "" {
		d, err := time.ParseDuration(c.PollInterval)
		if err != nil || d <= 0 {
			return c, 0, 0, fmt.Errorf("wait poll_interval %q is not a positive duration", c.PollInterval)
		}
		poll = d
	}
	if c.Timeout != "" {
		d, err := time.ParseDuration(c.Timeout)
		if err != nil || d <= 0 {
			return c, 0, 0, fmt.Errorf("wait timeout %q is not a positive duration", c.Timeout)
		}
		timeout = d
	}
	switch c.Type {
	case "file_exists":
		if c.Path == "" {
			return c, 0, 0, fmt.Errorf("wait condition file_exists needs a path")
		}
	case "http":
		if c.URL == "" {
			return c, 0, 0, fmt.Errorf("wait condition http needs a url")
		}
	case "interval_elapsed":
		if c.Offset != "" {
			if _, err := time.ParseDuration(c.Offset); err != nil {
				return c, 0, 0, fmt.Errorf("wait offset %q is not a duration", c.Offset)
			}
		}
	case "pipeline":
		if c.PipelineID == "" {
			return c, 0, 0, fmt.Errorf("wait condition pipeline needs a pipeline_id")
		}
	case "":
		return c, 0, 0, fmt.Errorf("wait node needs a condition (file_exists, http, interval_elapsed, pipeline)")
	default:
		return c, 0, 0, fmt.Errorf("unknown wait condition %q (known: file_exists, http, interval_elapsed, pipeline)", c.Type)
	}
	return c, poll, timeout, nil
}

// waitHTTPClient builds the guarded client wait conditions probe with --
// netguard.Outbound() honors the deployment's policy env, exactly like
// the notify handler's client. A var so tests can substitute a client
// that reaches their loopback fixtures, which netguard rightly blocks.
var waitHTTPClient = func() *http.Client {
	return netguard.Outbound().Client(15 * time.Second)
}

// waitConditionMet evaluates one condition once. run supplies the
// interval for interval_elapsed; st answers pipeline conditions.
func waitConditionMet(ctx context.Context, st waitStore, run *models.Run, c waitCondition) (bool, error) {
	switch c.Type {
	case "file_exists":
		// Held to the data directories every file node is, or a wait
		// would probe paths anywhere on the worker's filesystem.
		if err := common.PathAllowed(c.Path); err != nil {
			return false, fmt.Errorf("wait file_exists: %w", err)
		}
		matches, err := filepath.Glob(c.Path)
		if err != nil {
			return false, fmt.Errorf("wait glob %q: %w", c.Path, err)
		}
		return len(matches) > 0, nil
	case "http":
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL, nil)
		if err != nil {
			return false, err
		}
		resp, err := waitHTTPClient().Do(req)
		if err != nil {
			// Unreachable is "not yet", not an error: the whole point of
			// waiting on an endpoint is that it is not answering yet.
			return false, nil
		}
		defer resp.Body.Close()
		want := c.ExpectStatus
		if want == 0 {
			want = http.StatusOK
		}
		return resp.StatusCode == want, nil
	case "interval_elapsed":
		if run == nil || run.DataIntervalEnd == nil {
			return false, fmt.Errorf("wait interval_elapsed needs a run with a data interval (ADR-028); this run has none")
		}
		var off time.Duration
		if c.Offset != "" {
			off, _ = time.ParseDuration(c.Offset)
		}
		return !time.Now().UTC().Before(run.DataIntervalEnd.Add(off)), nil
	case "pipeline":
		// Only a pipeline in the waiting run's own organization. Answered
		// as "not found" either way, so a wait cannot be used to learn
		// whether another organization's pipeline exists or how its last
		// run ended.
		if checker, ok := st.(PipelineWaitChecker); ok {
			met, found, err := checker.PipelineWaitMet(c.PipelineID)
			if err != nil {
				return false, fmt.Errorf("wait pipeline %q: %w", c.PipelineID, err)
			}
			if !found {
				return false, fmt.Errorf("wait pipeline %q: pipeline not found", c.PipelineID)
			}
			return met, nil
		}
		target, err := waitedPipeline(st, run, c.PipelineID)
		if errors.Is(err, store.ErrUnsupported) {
			// A store that cannot look pipelines up says nothing about
			// whether this one exists, so saying so leaks nothing; calling
			// it "not found" sent the author to check an ID that was fine.
			return false, fmt.Errorf("wait %w: this process cannot check a pipeline condition", err)
		}
		if err != nil {
			return false, fmt.Errorf("wait %w", err)
		}
		latest, err := st.GetLatestRunsByPipelineIDs([]string{target.ID})
		if err != nil {
			return false, fmt.Errorf("wait pipeline %q: %w", c.PipelineID, err)
		}
		last := latest[target.ID]
		return last != nil && last.Status == models.RunStatusSuccess, nil
	case "child_run":
		// A `call` node's park (ADR-050 phase 3): met once the child run is
		// in a terminal state, whatever it is -- the call node, on waking,
		// reads the child's outcome and decides success or failure. A child
		// not yet visible reads as not-yet, never an error, so a replication
		// lag parks a little longer rather than failing the parent; the park
		// timeout is the backstop.
		child, err := st.GetRun(c.ChildRunID)
		if err != nil || child == nil {
			return false, nil
		}
		return isTerminalRunStatus(child.Status), nil
	case waitsForTime:
		return !time.Now().Before(c.At), nil
	case waitsForTurn:
		turns, ok := st.(store.RunTurnStore)
		if !ok {
			return false, errors.New("this store does not keep the turns of runs")
		}
		ahead, err := turns.RunAhead(run.PipelineID, run.ID)
		return err == nil && ahead == "", err
	case waitsForAny:
		return anyWaitIsOver(ctx, st, run, c.Any)
	default:
		return false, fmt.Errorf("unknown wait condition %q", c.Type)
	}
}

// waitedPipeline is the pipeline a wait of this run names. A wait only looks,
// so any pipeline of the run's organization will do.
func waitedPipeline(st pipelineFinder, run *models.Run, ref string) (*models.Pipeline, error) {
	if run == nil {
		return nil, fmt.Errorf("pipeline %q: %w", ref, errPipelineNotFound)
	}
	caller, err := st.GetPipeline(run.PipelineID)
	if err != nil {
		return nil, fmt.Errorf("pipeline %q: find the workspace of the waiting run: %w", ref, err)
	}
	scope := tenancy.OrgOnly(orgOrDefault(caller.OrgID), caller.WorkspaceID, tenancy.ActorPerson)
	return findPipeline(st, caller, ref, scope.Sees)
}

// waitStore is the sliver of store.Store wait evaluation needs.
type waitStore interface {
	pipelineFinder
	GetLatestRunsByPipelineIDs(ids []string) (map[string]*models.Run, error)
	GetRun(id string) (*models.Run, error)
}

// runWait is the wait node's handler: evaluate once; met passes the input
// through untouched (a wait is a gate, not a transform), unmet parks, or
// with Engine.WaitInPlace keeps checking in this process.
func (r *Runner) runWait(ctx context.Context, node models.Node, input *common.DataSet) (*common.DataSet, error) {
	cond, poll, timeout, err := parseWaitCondition(node)
	if err != nil {
		return nil, err
	}
	deadline := r.waitDeadline(ctx, node, timeout)
	met, err := waitConditionMet(ctx, r.store, r.run, cond)
	if err != nil {
		return nil, err
	}
	if met {
		return input, nil
	}
	if r.waitInPlace {
		return r.waitInPlaceUntilMet(ctx, node, cond, poll, deadline, input)
	}
	return nil, r.park(ctx, node, cond, poll, timeout)
}

// waitInPlaceUntilMet is the wait for a process that cannot park
// (Engine.WaitInPlace): check every poll interval until the condition is
// met, the run is cancelled or the deadline passes. It ends the way a
// parked wait does -- the same evaluation, a failed check treated as "not
// yet" the way the watcher treats it, and the same timeout message -- so
// where a run executes does not change what a wait means.
func (r *Runner) waitInPlaceUntilMet(ctx context.Context, node models.Node, cond waitCondition, poll time.Duration, deadline time.Time, input *common.DataSet) (*common.DataSet, error) {
	r.log(node.ID, models.LogLevelInfo,
		"Waiting in place: condition %q not met; checking every %s until %s (this run keeps its slot while it waits)",
		cond.Type, poll, deadline.Format(time.RFC3339))
	lastCheckErr := ""
	for {
		sleep := poll
		if left := time.Until(deadline); left < sleep {
			sleep = left
		}
		if sleep > 0 {
			timer := time.NewTimer(sleep)
			select {
			case <-ctx.Done():
				// The run was cancelled or the attempt ended; the runner
				// reports which. Returning is what matters: this loop
				// must not outlive the attempt it belongs to.
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		met, err := waitConditionMet(ctx, r.store, r.run, cond)
		// A check that keeps failing the same way is logged once, not
		// once per poll for the hours a wait can last.
		if err != nil && err.Error() != lastCheckErr {
			r.log(node.ID, models.LogLevelWarning, "Wait condition check failed; treating as not met: %v", err)
		}
		lastCheckErr = ""
		if err != nil {
			lastCheckErr = err.Error()
		}
		if met {
			r.log(node.ID, models.LogLevelInfo, "Wait condition %q met", cond.Type)
			return input, nil
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("wait node %s timed out: condition %s not met by %s",
				node.ID, cond.Type, deadline.Format(time.RFC3339))
		}
	}
}

// PipelineWaitChecker is optionally implemented by a store that cannot
// look pipelines up itself but can answer a pipeline wait for the run it
// serves, such as one that executes runs for another process's store.
// found is false for a pipeline that does not exist and for one in
// another organization; a wait must not be able to tell the two apart.
type PipelineWaitChecker interface {
	PipelineWaitMet(pipelineID string) (met, found bool, err error)
}

// record is what the watcher needs to wake a run that parks for p.
func (p *WaitParkError) record(runID, pipelineID string) (*models.ParkedWait, error) {
	cond, err := json.Marshal(p.Condition)
	if err != nil {
		return nil, fmt.Errorf("marshal condition: %w", err)
	}
	now := time.Now().UTC()
	return &models.ParkedWait{
		RunID:        runID,
		PipelineID:   pipelineID,
		NodeID:       p.NodeID,
		Condition:    string(cond),
		PollInterval: p.Poll.Milliseconds(),
		NextPollAt:   now.Add(p.Poll),
		ExpiresAt:    p.Deadline,
		CreatedAt:    now,
	}, nil
}

// parkRun finalizes a run as parked (#399): the record that wakes it first,
// then the status. A crash between the two leaves a running run, which
// recovery owns. No failure hooks, no failure alerts: parked is not failed.
// Execute returns nil after this; the run's slot frees when the runner's
// goroutine does.
func (r *Runner) parkRun(p *WaitParkError) error {
	if err := r.saveStepWaits(); err != nil {
		return r.failRun(fmt.Errorf("park run: %w", err))
	}
	parked, err := p.record(r.run.ID, r.pipe.ID)
	if err == nil {
		err = r.store.CreateParkedWait(parked)
	}
	if err != nil {
		// Without the record nothing would wake the run.
		return r.failRun(fmt.Errorf("park run at wait node %s: %w", p.NodeID, err))
	}
	r.run.Status = models.RunStatusWaiting
	r.run.Error = ""
	if err := r.store.UpdateRun(r.run); err != nil {
		return fmt.Errorf("persist waiting run: %w", err)
	}
	r.appendEvent(models.RunEvent{
		RunID:     r.run.ID,
		NodeID:    p.NodeID,
		EventType: models.RunEventParked,
		Payload: models.RunEventPayload{
			Status: models.RunStatusWaiting,
			Error:  "waiting on " + p.Condition.Type,
		},
	})
	r.emit(models.Event{Type: models.EventRunWaiting, RunID: r.run.ID, PipelineID: r.pipe.ID, Status: models.RunStatusWaiting})
	common.SLog().Info("run parked on wait node",
		common.RunAttr(r.run.ID), common.PipelineAttr(r.pipe.ID),
		"node", p.NodeID, "condition", p.Condition.Type,
		"poll", p.Poll.String(), "deadline", p.Deadline.Format(time.RFC3339))
	return nil
}

// WakeParkedRun continues a parked run -- the SAME run row, not a resume
// lineage child. The claim is the conditional waiting->running flip
// (store.ClaimWaitingRun), so two watchers cannot both wake it. The run
// takes a fresh concurrency slot -- while parked it held none, which is
// the entire point of a deferrable wait.
func (e *Engine) WakeParkedRun(runID string) (*models.Run, error) {
	if e.closing() {
		return nil, ErrEngineClosed
	}
	run, err := e.store.GetRun(runID)
	if err != nil {
		return nil, fmt.Errorf("get parked run: %w", err)
	}
	if run.Status == models.RunStatusWaiting && run.BlockedByRunID != "" {
		return e.startWaiting(run)
	}
	claimed, err := e.store.ClaimWaitingRun(runID)
	if err != nil {
		return nil, fmt.Errorf("claim parked run: %w", err)
	}
	if !claimed {
		// Someone else woke it, or it left waiting some other way; both
		// are the no-op case, not an error.
		return run, nil
	}
	// Only now: a server that stops before the claim leaves the run to the
	// next one. A record that stays here is replaced when the run waits again.
	if _, err := e.store.DeleteParkedWait(runID); err != nil {
		common.SLog().Warn("delete the record of a woken run", common.RunAttr(runID), "error", err)
	}
	run.Status = models.RunStatusRunning
	run.Error = ""
	e.appendEvent(&models.RunEvent{
		RunID:     runID,
		EventType: models.RunEventWoken,
		Payload:   models.RunEventPayload{Status: models.RunStatusRunning},
	})

	if handled, err := e.handOff(run); err != nil || handled {
		return run, err
	}

	pipe, err := e.resolvePipelineForRun(run.PipelineID, run.PipelineVersion)
	if err != nil {
		return nil, fmt.Errorf("resolve pipeline for wake: %w", err)
	}
	full, err := e.store.GetRun(runID) // with NodeRuns, for the outcome scan
	if err != nil {
		return nil, err
	}
	full.Status = models.RunStatusRunning
	succeeded, conditionResults, artifactSourceRunIDs, err := e.reusableOutcomes(pipe, full)
	if err != nil {
		return nil, fmt.Errorf("wake: %w", err)
	}

	runner := e.newRunRunner(pipe)
	runner.orgID = pipe.OrgID
	runner.params = full.Params
	runner.acceptedRun = full
	runner.onStart = nil // it started before it parked
	runner.skipNodes = succeeded
	runner.recorded = make(map[string]bool, len(full.NodeRuns))
	for _, nr := range full.NodeRuns {
		runner.recorded[nr.NodeID] = true
		if since, known := runner.waitingSince.Load(nr.NodeID); nr.StartedAt != nil && (!known || nr.StartedAt.Before(since.(time.Time))) {
			runner.waitingSince.Store(nr.NodeID, *nr.StartedAt)
		}
	}
	runner.parkedAttempts = make(map[string]models.NodeRun)
	for id, nr := range latestNodeOutcome(full.NodeRuns) {
		if nr.Status == models.RunStatusWaiting {
			runner.parkedAttempts[id] = nr
		}
	}
	runner.earlierItems = sync.OnceValues(itemsOf(e.store, runID))
	if err := runner.loadStepWaits(runID); err != nil {
		return e.failAcceptedRun(full, err)
	}
	runner.conditionResults = conditionResults
	runner.artifactSourceRunIDs = artifactSourceRunIDs
	runner.pipelineVersion = full.PipelineVersion
	runner.intervalStart = full.DataIntervalStart
	runner.intervalEnd = full.DataIntervalEnd

	e.mu.Lock()
	e.active[runID] = runner
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.active, runID)
		e.mu.Unlock()
	}()

	defer e.takeSlot(pipe)()

	common.SLog().Info("parked run woken", common.RunAttr(runID), common.PipelineAttr(pipe.ID))
	finished, err := runner.Execute()
	e.startDependents(finished)
	return finished, err
}

// handOff gives a run that has just been woken to WakeHandoff. A run that it
// cannot take has failed.
func (e *Engine) handOff(run *models.Run) (handled bool, err error) {
	if e.WakeHandoff == nil {
		return false, nil
	}
	handled, err = e.WakeHandoff(run)
	if err != nil {
		_, err = e.failAcceptedRun(run, fmt.Errorf("hand off woken run: %w", err))
		return false, err
	}
	if handled {
		common.SLog().Info("parked run woken and handed off", common.RunAttr(run.ID))
	}
	return handled, nil
}

// TimeoutParkedRun fails a parked run whose wait expired, naming the
// condition -- timeouts are part of the condition, not an afterthought.
// Conditional on status waiting, so it cannot clobber a run that woke in
// the same instant.
func (e *Engine) TimeoutParkedRun(w models.ParkedWait, now time.Time) {
	var cond waitCondition
	condName := "unparseable condition"
	if err := json.Unmarshal([]byte(w.Condition), &cond); err == nil && cond.Type != "" {
		condName = "condition " + cond.Type
	}
	msg := fmt.Sprintf("wait node %s timed out: %s not met by %s",
		w.NodeID, condName, w.ExpiresAt.Format(time.RFC3339))
	failed, err := e.store.FailWaitingRun(w.RunID, now, msg)
	if err != nil {
		common.SLog().Error("timeout parked run", common.RunAttr(w.RunID), "error", err)
		return
	}
	if !failed {
		return // it woke first, and may wait again under a new record
	}
	_, _ = e.store.DeleteParkedWait(w.RunID)
	e.appendEvent(&models.RunEvent{
		RunID:     w.RunID,
		NodeID:    w.NodeID,
		EventType: models.RunEventTerminal,
		Payload:   models.RunEventPayload{Status: models.RunStatusFailed, FinishedAt: &now, Error: msg},
	})
	timedOut := models.Event{Type: models.EventRunFailed, RunID: w.RunID, PipelineID: w.PipelineID, Status: models.RunStatusFailed, Error: msg}
	if pipe, err := e.store.GetPipeline(w.PipelineID); err == nil && pipe != nil {
		timedOut.OrgID, timedOut.PipelineName = pipe.OrgID, pipe.Name
	}
	e.eventCh <- timedOut
	e.endedWithoutRunner(&models.Run{ID: w.RunID, PipelineID: w.PipelineID, Status: models.RunStatusFailed})
	common.SLog().Warn("parked run timed out", common.RunAttr(w.RunID), "node", w.NodeID, "error", msg)
}
