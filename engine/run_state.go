package engine

import (
	"database/sql"
	"sync/atomic"

	"github.com/Tnsor-Labs/brokoli/models"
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
	err := storeWithEvent(r.store, &event, change)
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
