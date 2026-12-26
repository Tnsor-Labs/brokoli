package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// RunEventScanner reads the run event log across runs, oldest first. It
// is what turns run events into agent trigger deliveries (ADR-047): the
// scheduler's leader reads from a cursor and matches what it finds.
//
// It is an optional capability (type-assert), not part of Store, so a
// store that does not keep the log in SQL does not have to provide it.
type RunEventScanner interface {
	// ScanRunEvents returns events of the given types whose id is above
	// afterID, or that were recorded at or after since, ordered by id, at
	// most limit of them. The second condition re-reads a recent margin:
	// on Postgres an id is drawn before its transaction commits, so a
	// slow transaction can commit an id below one already read.
	ScanRunEvents(afterID int64, since time.Time, types []models.RunEventType, limit int) ([]models.RunEvent, error)
}

var (
	_ RunEventScanner = (*SQLiteStore)(nil)
	_ RunEventScanner = (*PostgresStore)(nil)
)

// runEventColumns is what scanRunEvent reads, in its order.
const runEventColumns = `id, run_id, node_id, attempt, event_type, payload, created_at, schema_version`

func scanRunEvent(row scanner) (*models.RunEvent, error) {
	var ev models.RunEvent
	var nodeID sql.NullString
	var payload []byte
	if err := row.Scan(&ev.ID, &ev.RunID, &nodeID, &ev.Attempt, &ev.EventType, &payload, dbTime{&ev.CreatedAt}, &ev.SchemaVersion); err != nil {
		return nil, err
	}
	ev.NodeID = nodeID.String
	if err := json.Unmarshal(payload, &ev.Payload); err != nil {
		return nil, fmt.Errorf("decode event payload: %w", err)
	}
	return &ev, nil
}

// AppendEvent stores an event, and sets its id, time and schema version.
func (s sqlStore) AppendEvent(e *models.RunEvent) error { return s.appendEvent(s.db, e) }

// AppendEventTx is AppendEvent in a transaction, together with the change
// that the event is about.
func (s sqlStore) AppendEventTx(tx *sql.Tx, e *models.RunEvent) error { return s.appendEvent(tx, e) }

func (s sqlStore) appendEvent(db execQuerier, e *models.RunEvent) error {
	payload, err := json.Marshal(e.Payload)
	if err != nil {
		return wrapStoreErr("AppendEvent", e.RunID, fmt.Errorf("marshal payload: %w", err))
	}
	version := e.SchemaVersion
	if version == 0 {
		version = 1
	}
	e.CreatedAt = time.Now().UTC()
	err = db.QueryRow(rewritePlaceholders(s.dialect, `INSERT INTO run_events (run_id, node_id, attempt, event_type, payload, created_at, schema_version)
		VALUES (?, ?, ?, ?, ?, ?, ?) RETURNING id`),
		e.RunID, sql.NullString{String: e.NodeID, Valid: e.NodeID != ""}, e.Attempt, string(e.EventType), jsonText(payload), s.at(e.CreatedAt), version).
		Scan(&e.ID)
	if err != nil {
		return wrapStoreErr("AppendEvent", e.RunID, err)
	}
	e.SchemaVersion = version
	return nil
}

func (s sqlStore) ListEventsByRun(runID string) ([]models.RunEvent, error) {
	events, err := collect(s, scanRunEvent, `SELECT `+runEventColumns+` FROM run_events WHERE run_id = ? ORDER BY id`, runID)
	return events, wrapStoreErr("ListEventsByRun", runID, err)
}

// ScanRunEvents implements RunEventScanner.
func (s sqlStore) ScanRunEvents(afterID int64, since time.Time, types []models.RunEventType, limit int) ([]models.RunEvent, error) {
	if len(types) == 0 {
		return nil, nil
	}
	marks, names := inList(types)
	args := append([]any{afterID, s.at(since)}, names...)
	events, err := collect(s, scanRunEvent, `SELECT `+runEventColumns+` FROM run_events
		WHERE (id > ? OR created_at >= ?) AND event_type IN `+marks+` ORDER BY id LIMIT ?`, append(args, limit)...)
	return events, wrapStoreErr("ScanRunEvents", "", err)
}
