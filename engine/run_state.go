package engine

import (
	"context"
	"database/sql"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// stateEvent is the event that says a run is now in the state it has.
func stateEvent(run *models.Run, eventType models.RunEventType) models.RunEvent {
	return models.RunEvent{
		RunID: run.ID, EventType: eventType,
		Payload: models.RunEventPayload{Status: run.Status, FinishedAt: run.FinishedAt, Error: run.Error},
	}
}

// parkedEvent is stateEvent for a run that waits at a node.
func parkedEvent(run *models.Run, at *WaitParkError) models.RunEvent {
	event := stateEvent(run, models.RunEventParked)
	event.NodeID, event.Payload.Error = at.NodeID, "waiting on "+at.Condition.Type
	return event
}

// storeWithEvent makes a change to the store and appends the event about it:
// both or neither. Recovery reads what happened from the events, so a state
// without its event could be taken for another one.
func storeWithEvent(s store.Store, event *models.RunEvent, change func(*sql.Tx) error) error {
	return s.WithTx(func(tx *sql.Tx) error {
		if err := change(tx); err != nil {
			return err
		}
		return s.AppendEventTx(tx, event)
	})
}

// storeWithEvent is storeWithEvent for an event of this run, without secrets.
func (r *Runner) storeWithEvent(event models.RunEvent, change func(*sql.Tx) error) error {
	event.Payload.Error = r.redact(event.Payload.Error)
	err := r.whenReachable(func() error { return storeWithEvent(r.store, &event, change) })
	if err == nil {
		r.metrics.incrEventsAppended()
	}
	return err
}

// storeState stores the state of the run with the event about it.
func (r *Runner) storeState(event models.RunEvent) error {
	return r.storeWithEvent(event, func(tx *sql.Tx) error { return r.store.UpdateRunTx(tx, r.run) })
}

// storeWithEvent and storeState are those of a Runner, for a run that none has.
func (e *Engine) storeWithEvent(event *models.RunEvent, change func(*sql.Tx) error) error {
	err := storeWithEvent(e.store, event, change)
	if err == nil {
		atomic.AddInt64(&e.EventsAppended, 1)
	}
	return err
}

func (e *Engine) storeState(run *models.Run, event models.RunEvent) error {
	return e.storeWithEvent(&event, func(tx *sql.Tx) error { return e.store.UpdateRunTx(tx, run) })
}

// How long a run waits for its database, and how often it tries. Variables so
// that a test can shrink them.
var (
	storeOutageLimit = 15 * time.Minute
	storeRetryEvery  = time.Second
)

// whenReachable has do use the store, and again for as long as the database is
// away: work that is done is not lost because its end cannot be stored at that
// moment. Recovery leaves a run alone meanwhile, see confirmOwnerless. do must
// be safe to repeat after it failed. It ends with ctx.
func whenReachable(ctx context.Context, who slog.Attr, do func() error) error {
	err := do()
	if !store.Unreachable(err) {
		return err
	}
	common.SLog().Warn("the database does not answer; waiting for it", who, "error", err)
	for start := time.Now(); store.Unreachable(err) && time.Since(start) < storeOutageLimit; err = do() {
		select {
		case <-ctx.Done():
			return err
		case <-time.After(storeRetryEvery):
		}
	}
	return err
}

// withTx is WithTx of the store, when the database is there.
func (r *Runner) withTx(do func(*sql.Tx) error) error {
	return r.whenReachable(func() error { return r.store.WithTx(do) })
}

// whenReachable does not end with the run: that it was cancelled is stored too.
func (r *Runner) whenReachable(do func() error) error {
	return whenReachable(context.Background(), common.RunAttr(r.run.ID), do)
}

func (e *Engine) getRunWhenReachable(runID string) (run *models.Run, err error) {
	err = whenReachable(context.Background(), common.RunAttr(runID), func() error { run, err = e.store.GetRun(runID); return err })
	return run, err
}
