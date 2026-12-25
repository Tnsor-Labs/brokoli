package store

import (
	"database/sql"

	"github.com/Tnsor-Labs/brokoli/models"
)

// nodeRunColumns is what scanNodeRun reads, in its order.
const nodeRunColumns = `id, run_id, node_id, status, row_count, row_count_64, started_at, duration_ms, error, attempt, ready_at, queue_ms, rows_per_sec, trace_id, span_id`

func scanNodeRun(row scanner) (*models.NodeRun, error) {
	var nr models.NodeRun
	err := row.Scan(&nr.ID, &nr.RunID, &nr.NodeID, &nr.Status, &nr.RowCount, dbCount64{&nr.RowCount}, dbTimePtr{&nr.StartedAt}, &nr.DurationMs, &nr.Error,
		&nr.Attempt, dbTimePtr{&nr.ReadyAt}, &nr.QueueMs, &nr.RowsPerSec, &nr.TraceID, &nr.SpanID)
	return &nr, err
}

func (s sqlStore) createNodeRun(db execer, nr *models.NodeRun) error {
	_, err := db.Exec(rewritePlaceholders(s.dialect, `INSERT INTO node_runs (`+nodeRunColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		nr.ID, nr.RunID, nr.NodeID, string(nr.Status), count32(nr.RowCount), count64(nr.RowCount), s.atOrNull(nr.StartedAt), nr.DurationMs, nr.Error,
		nr.Attempt, s.atOrNull(nr.ReadyAt), nr.QueueMs, nr.RowsPerSec, nr.TraceID, nr.SpanID)
	return err
}

func (s sqlStore) updateNodeRun(db execer, nr *models.NodeRun) error {
	result, err := db.Exec(rewritePlaceholders(s.dialect, `UPDATE node_runs SET status = ?, row_count = ?, row_count_64 = ?, started_at = ?, duration_ms = ?,
		error = ?, attempt = ?, ready_at = ?, queue_ms = ?, rows_per_sec = ?, trace_id = ?, span_id = ? WHERE id = ?`),
		string(nr.Status), count32(nr.RowCount), count64(nr.RowCount), s.atOrNull(nr.StartedAt), nr.DurationMs,
		nr.Error, nr.Attempt, s.atOrNull(nr.ReadyAt), nr.QueueMs, nr.RowsPerSec, nr.TraceID, nr.SpanID, nr.ID)
	if err != nil {
		return err
	}
	return checkRowsAffected(result, "node_run", nr.ID)
}

func (s sqlStore) CreateNodeRun(nr *models.NodeRun) error { return s.createNodeRun(s.db, nr) }

func (s sqlStore) CreateNodeRunTx(tx *sql.Tx, nr *models.NodeRun) error {
	return s.createNodeRun(tx, nr)
}

func (s sqlStore) UpdateNodeRun(nr *models.NodeRun) error { return s.updateNodeRun(s.db, nr) }

func (s sqlStore) UpdateNodeRunTx(tx *sql.Tx, nr *models.NodeRun) error {
	return s.updateNodeRun(tx, nr)
}

// ListNodeRunsByRun returns every attempt of every node of a run, in the
// order they were made: ids sort by time.
func (s sqlStore) ListNodeRunsByRun(runID string) ([]models.NodeRun, error) {
	return collect(s, scanNodeRun, `SELECT `+nodeRunColumns+` FROM node_runs WHERE run_id = ? ORDER BY id`, runID)
}

// GridNodeRuns returns the last attempt of every node of each run, by run,
// in one query: the cells of the grid view (#400).
func (s sqlStore) GridNodeRuns(runIDs []string) (map[string][]models.NodeRun, error) {
	out := make(map[string][]models.NodeRun, len(runIDs))
	if len(runIDs) == 0 {
		return out, nil
	}
	marks, args := inList(runIDs)
	err := s.each(func(row scanner) error {
		nr, err := scanNodeRun(row)
		if err == nil {
			out[nr.RunID] = append(out[nr.RunID], *nr)
		}
		return err
	}, `SELECT `+nodeRunColumns+` FROM (
			SELECT `+nodeRunColumns+`, ROW_NUMBER() OVER (PARTITION BY run_id, node_id ORDER BY attempt DESC, id DESC) AS place
			FROM node_runs WHERE run_id IN `+marks+`) latest
		WHERE place = 1 ORDER BY id`, args...)
	return out, err
}
