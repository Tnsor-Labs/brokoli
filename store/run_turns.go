package store

import (
	"database/sql"
	"errors"

	"github.com/Tnsor-Labs/brokoli/models"
)

// The runs of a pipeline whose runs may not overlap take turns. A run that
// waits for its turn has the status waiting, the run it stood behind in
// blocked_by_run_id, and a record in parked_waits that wakes it.

// RunTurnStore is an optional store capability (type-assert). Without it the
// runs of a pipeline start whatever its overlap setting is, which is right for
// a store that only serves runs somebody else has already let through.
type RunTurnStore interface {
	// RunAheadTx is the run of the pipeline that has not ended and that a new
	// run with the ID runID stands behind, or "". Until tx ends, no other
	// transaction gets an answer for this pipeline, so of two runs that start
	// at once the second one sees the first.
	RunAheadTx(tx *sql.Tx, pipelineID, runID string) (string, error)
	// RunAhead is the run that a run waiting for its turn stands behind, or
	// "" when its turn has come: runs that came later and wait as well do
	// not count.
	RunAhead(pipelineID, runID string) (string, error)
	// TakeTurnTx gives a waiting run the status, start and trace ID that run
	// has and ends its wait, unless its turn has not come or it no longer
	// waits.
	TakeTurnTx(tx *sql.Tx, run *models.Run) (bool, error)
	// NextInTurn is the run of a pipeline that waits for its turn and gets it
	// first, or "".
	NextInTurn(pipelineID string) (string, error)
	// CreateParkedWaitTx is CreateParkedWait in a transaction.
	CreateParkedWaitTx(tx *sql.Tx, w *models.ParkedWait) error
}

const (
	unfinishedRunsOf = `SELECT id FROM runs WHERE pipeline_id = ? AND id <> ? AND status IN ('pending','running','waiting')`
	oldestOnly       = ` ORDER BY id LIMIT 1`
	runsBefore       = unfinishedRunsOf + ` AND NOT (status = 'waiting' AND blocked_by_run_id <> '' AND id > ?)` + oldestOnly
)

// lockRuns makes this transaction the only one that decides about the turns
// of a pipeline. SQLite has one writer, and a transaction that starts by
// writing is it from there on.
func (s sqlStore) lockRuns(tx *sql.Tx, pipelineID string) error {
	statement := `UPDATE pipelines SET overlap = overlap WHERE id = ?`
	if s.dialect == "postgres" {
		statement = `SELECT 1 FROM pipelines WHERE id = ? FOR NO KEY UPDATE`
	}
	_, err := tx.Exec(rewritePlaceholders(s.dialect, statement), pipelineID)
	return err
}

func (s sqlStore) RunAheadTx(tx *sql.Tx, pipelineID, runID string) (string, error) {
	if err := s.lockRuns(tx, pipelineID); err != nil {
		return "", wrapStoreErr("RunAheadTx", pipelineID, err)
	}
	ahead, err := s.oneID(tx, unfinishedRunsOf+oldestOnly, pipelineID, runID)
	return ahead, wrapStoreErr("RunAheadTx", pipelineID, err)
}

func (s sqlStore) RunAhead(pipelineID, runID string) (string, error) {
	ahead, err := s.oneID(s.db, runsBefore, pipelineID, runID, runID)
	return ahead, wrapStoreErr("RunAhead", runID, err)
}

func (s sqlStore) TakeTurnTx(tx *sql.Tx, run *models.Run) (bool, error) {
	if err := s.lockRuns(tx, run.PipelineID); err != nil {
		return false, wrapStoreErr("TakeTurnTx", run.ID, err)
	}
	ahead, err := s.oneID(tx, runsBefore, run.PipelineID, run.ID, run.ID)
	if err != nil || ahead != "" {
		return false, wrapStoreErr("TakeTurnTx", run.ID, err)
	}
	took, err := s.won(tx, "TakeTurnTx", run.ID, `UPDATE runs SET status = ?, started_at = ?, trace_id = ?, blocked_by_run_id = '' WHERE id = ? AND status = 'waiting'`,
		string(run.Status), s.atOrNull(run.StartedAt), run.TraceID, run.ID)
	if err != nil || !took {
		return false, err
	}
	_, err = tx.Exec(rewritePlaceholders(s.dialect, `DELETE FROM parked_waits WHERE run_id = ?`), run.ID)
	return err == nil, wrapStoreErr("TakeTurnTx", run.ID, err)
}

func (s sqlStore) NextInTurn(pipelineID string) (string, error) {
	next, err := s.oneID(s.db, `SELECT id FROM runs WHERE pipeline_id = ? AND status = 'waiting' AND blocked_by_run_id <> ''`+oldestOnly, pipelineID)
	return next, wrapStoreErr("NextInTurn", pipelineID, err)
}

// oneID reads a query for at most one ID.
func (s sqlStore) oneID(db execQuerier, query string, args ...any) (id string, err error) {
	err = db.QueryRow(rewritePlaceholders(s.dialect, query), args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}
