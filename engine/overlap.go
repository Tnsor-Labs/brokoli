package engine

// Whether the runs of a pipeline may overlap (models.Pipeline.Overlap).
//
// It is decided where a run is recorded, in the transaction that records it,
// so that of two runs that start at once one sees the other. A run that may
// not start yet is either recorded as blocked, and that was it, or it waits
// for its turn: it is stored like a run that is parked at a wait node, and
// holds no slot. The scheduler starts it when the runs before it have ended.
//
// Every run that has not ended counts, also one that is parked at a node or
// has yet to be taken from the queue.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// waitsForTurn is the condition of a run that waits for the runs before it.
// Not one that an author can write.
const waitsForTurn = "turn"

// turnPoll is how often the watcher looks whether a run's turn has come. The
// end of a run makes it look at once (nextTurn), so this is only for an end
// that nobody heard of.
const turnPoll = 30 * time.Second

// turnPollLater is turnPoll for a run that is not the next one. A pipeline can
// have thousands of them, and the watcher looks after the waits of everybody.
const turnPollLater = 10 * time.Minute

// noDeadline is the end of a wait that has none.
var noDeadline = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// ValidateOverlap refuses a value that Pipeline.Overlap cannot have.
func ValidateOverlap(overlap string) error {
	switch overlap {
	case "", models.OverlapAllow, models.OverlapSkip, models.OverlapWait:
		return nil
	}
	return fmt.Errorf("overlap %q is not one of %s, %s and %s", overlap, models.OverlapAllow, models.OverlapSkip, models.OverlapWait)
}

// takesTurns says that a run of pipe, called from the run parentRunID if that
// is not empty, may have to stand behind another run. A pipeline that calls
// itself is not held up by the run that waits for it.
func (e *Engine) takesTurns(pipe *models.Pipeline, parentRunID string) (bool, error) {
	if pipe.Overlap != models.OverlapSkip && pipe.Overlap != models.OverlapWait {
		return false, nil
	}
	if _, ok := e.store.(store.RunTurnStore); !ok {
		return false, nil
	}
	if parentRunID == "" {
		return true, nil
	}
	parent, err := e.store.GetRun(parentRunID)
	if err != nil {
		return false, fmt.Errorf("read the run that calls %s: %w", pipe.ID, err)
	}
	return !e.withCallers(parent)[pipe.ID], nil
}

// neverSkipped says that run stands for work that nothing else would do: a
// slice of time somebody asked for, a step of another run, or a resumed run.
func neverSkipped(pipe *models.Pipeline, run *models.Run) bool {
	return run.ParentRunID != "" || run.ResumedFromRunID != "" ||
		run.Trigger == models.RunTriggerBackfill || run.Trigger == models.RunTriggerScheduled && pipe.Catchup
}

// holdBackTx looks for a run that run, which is not recorded yet, has to stand
// behind. If there is one it records run as blocked or waiting, with events,
// and returns true. queue is not nil for a run that goes to a worker.
func (e *Engine) holdBackTx(tx *sql.Tx, pipe *models.Pipeline, run *models.Run, queue *turnQueue, events ...*models.RunEvent) (held bool, err error) {
	turns := e.store.(store.RunTurnStore)
	ahead, err := turns.RunAheadTx(tx, pipe.ID, run.ID)
	if err != nil || ahead == "" {
		return false, err
	}

	now := time.Now().UTC()
	run.BlockedByRunID, run.TraceID = ahead, ""
	if pipe.Overlap == models.OverlapSkip && !neverSkipped(pipe, run) {
		run.Status, run.StartedAt, run.FinishedAt = models.RunStatusBlocked, &now, &now
		run.Error = fmt.Sprintf("skipped: run %s of this pipeline had not ended", ahead)
	} else {
		// Until its turn comes it is a run that nobody has taken yet, which is
		// also what recovery is to make of its events.
		run.Status, run.StartedAt = models.RunStatusPending, nil
	}
	events = append([]*models.RunEvent{createdEvent(run)}, events...)
	if run.Status == models.RunStatusPending {
		run.Status = models.RunStatusWaiting
		events = append(events, &models.RunEvent{RunID: run.ID, EventType: models.RunEventParked, Payload: models.RunEventPayload{
			Status: models.RunStatusWaiting, Error: "waiting for run " + ahead + " to end", BlockedByRunID: ahead,
		}})
	}

	if err := e.store.CreateRunTx(tx, run); err != nil {
		return false, fmt.Errorf("create run: %w", err)
	}
	for _, event := range events {
		if err := e.store.AppendEventTx(tx, event); err != nil {
			return false, fmt.Errorf("append %s event: %w", event.EventType, err)
		}
	}
	if run.Status == models.RunStatusWaiting {
		park := &WaitParkError{Condition: waitCondition{Type: waitsForTurn, Queue: queue}, Poll: turnPoll, Deadline: noDeadline}
		parked, err := park.record(run.ID, pipe.ID)
		if err != nil {
			return false, err
		}
		if err := turns.CreateParkedWaitTx(tx, parked); err != nil {
			return false, err
		}
	}
	return true, nil
}

// heldBack finishes what holdBackTx started, once that is stored.
func (e *Engine) heldBack(pipe *models.Pipeline, run *models.Run, triggeredBy *models.RunAttribution) {
	recordRunAttribution(e.store, run.ID, triggeredBy)
	common.SLog().Info("run held back", common.RunAttr(run.ID), common.PipelineAttr(pipe.ID),
		"overlap", pipe.Overlap, "status", run.Status, "behind", run.BlockedByRunID)
	if run.Status == models.RunStatusWaiting {
		e.emitDispatchEvent(pipe, models.Event{Type: models.EventRunWaiting, RunID: run.ID, Status: models.RunStatusWaiting})
	}
}

// startInTurn records the run of a runner whose pipeline takes turns, before
// the run waits for a slot. It returns true if the run does not start now. For
// a pipeline without turns it does nothing, and the runner records the run.
func (e *Engine) startInTurn(r *Runner, events ...*models.RunEvent) (held bool, err error) {
	takes, err := e.takesTurns(r.pipe, r.parentRunID)
	if err != nil || !takes {
		return false, err
	}
	run := r.newRun(time.Now().UTC())
	if held, err = e.recordInTurn(r.pipe, run, r.triggeredBy, events...); err != nil {
		return false, err
	}
	r.run = run
	if !held {
		r.recordStart()
	}
	return held, nil
}

// turnQueue says that a run goes to the queue when its turn has come.
type turnQueue struct {
	Capabilities []string `json:"capabilities,omitempty"`
}

// startWaiting starts a run that waited for its turn, unless another run is
// still before it.
func (e *Engine) startWaiting(waiting *models.Run) (*models.Run, error) {
	turns, ok := e.store.(store.RunTurnStore)
	reader, reads := e.store.(store.ParkedWaitReader)
	if !ok || !reads {
		return nil, errors.New("this store does not keep the turns of runs")
	}
	if waiting.CancelRequested {
		return waiting, e.CancelRun(waiting.ID)
	}
	parked, err := reader.GetParkedWait(waiting.ID)
	if err != nil {
		return nil, err
	}
	if parked == nil {
		return waiting, nil // another process has just started it
	}
	var cond waitCondition
	if err := json.Unmarshal([]byte(parked.Condition), &cond); err != nil {
		return nil, fmt.Errorf("read what run %s waits for: %w", waiting.ID, err)
	}

	started := *waiting
	run := &started
	if cond.Queue != nil && e.JobQueue != nil {
		pipe, err := e.store.GetPipeline(run.PipelineID)
		if err != nil {
			return nil, fmt.Errorf("get pipeline: %w", err)
		}
		run.Status = models.RunStatusPending
		took, err := e.takeTurn(turns, run, func(tx *sql.Tx) error { return e.recordDispatchTx(tx, run.ID) })
		if err != nil || !took {
			return waiting, err
		}
		return run, e.publish(run, pipe, cond.Queue.Capabilities)
	}

	now := time.Now().UTC()
	run.Status, run.StartedAt, run.TraceID = models.RunStatusRunning, &now, common.NewID()
	took, err := e.takeTurn(turns, run, func(tx *sql.Tx) error { return e.store.AppendEventTx(tx, claimedEvent(run)) })
	if err != nil || !took {
		return waiting, err
	}
	if handled, err := e.handOff(run); err != nil || handled {
		return run, err
	}
	runner, err := e.queuedRunner(run)
	if err != nil {
		return e.failAcceptedRun(run, err)
	}
	finished, err := e.executeAccepted(context.Background(), runner, run)
	e.startDependents(finished)
	return finished, err
}

// takeTurn ends the wait of run together with what also has to be stored.
func (e *Engine) takeTurn(turns store.RunTurnStore, run *models.Run, also func(*sql.Tx) error) (took bool, err error) {
	err = e.store.WithTx(func(tx *sql.Tx) error {
		if took, err = turns.TakeTurnTx(tx, run); err != nil || !took {
			return err
		}
		return also(tx)
	})
	if err != nil {
		return false, fmt.Errorf("start run %s, whose turn has come: %w", run.ID, err)
	}
	if took {
		run.BlockedByRunID = ""
		common.SLog().Info("a run's turn has come", common.RunAttr(run.ID), common.PipelineAttr(run.PipelineID))
	}
	return took, nil
}

// lookAgainAfter is when to look again at a wait that is not over.
func (e *Engine) lookAgainAfter(run *models.Run, cond waitCondition, poll time.Duration) time.Duration {
	if cond.Type != waitsForTurn {
		return poll
	}
	turns, ok := e.store.(store.RunTurnStore)
	if !ok {
		return poll
	}
	if next, err := turns.NextInTurn(run.PipelineID); err == nil && next != run.ID {
		return turnPollLater
	}
	return poll
}

// nextTurn makes the watcher look at the run of a pipeline that is next.
func (e *Engine) nextTurn(pipelineID string) {
	turns, ok := e.store.(store.RunTurnStore)
	if !ok {
		return
	}
	next, err := turns.NextInTurn(pipelineID)
	if err == nil && next != "" {
		err = e.store.BumpParkedWait(next, time.Now().UTC())
	}
	if err != nil {
		log.Printf("overlap: wake the next run of %s: %v", pipelineID, err)
	}
}

// afterItsTurn waits until a run that waits for its turn has had it, and
// returns the run as it is then: ended, or parked at a node.
func (e *Engine) afterItsTurn(run *models.Run) (*models.Run, error) {
	for !isTerminalRunStatus(run.Status) && (run.Status != models.RunStatusWaiting || run.BlockedByRunID != "") {
		if e.closing() {
			return run, ErrEngineClosed
		}
		time.Sleep(waitWatchInterval)
		var err error
		if run, err = e.store.GetRun(run.ID); err != nil {
			return nil, err
		}
	}
	return run, nil
}
