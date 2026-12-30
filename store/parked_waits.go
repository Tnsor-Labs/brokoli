package store

import (
	"database/sql"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// The runs that wait for a condition, and when to look at it again (#399).

const parkedWaitColumns = `run_id, pipeline_id, node_id, condition, poll_interval_ms, next_poll_at, expires_at, created_at`

// CreateParkedWait replaces the record that a crash may have left behind.
func (s sqlStore) CreateParkedWait(w *models.ParkedWait) error { return s.createParkedWait(s.db, w) }

func (s sqlStore) CreateParkedWaitTx(tx *sql.Tx, w *models.ParkedWait) error {
	return s.createParkedWait(tx, w)
}

func (s sqlStore) createParkedWait(db execer, w *models.ParkedWait) error {
	_, err := db.Exec(rewritePlaceholders(s.dialect, `INSERT INTO parked_waits (`+parkedWaitColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (run_id) DO UPDATE SET pipeline_id = excluded.pipeline_id, node_id = excluded.node_id,
			condition = excluded.condition, poll_interval_ms = excluded.poll_interval_ms,
			next_poll_at = excluded.next_poll_at, expires_at = excluded.expires_at, created_at = excluded.created_at`),
		w.RunID, w.PipelineID, w.NodeID, w.Condition, w.PollInterval, s.at(w.NextPollAt), s.at(w.ExpiresAt), s.at(w.CreatedAt))
	return wrapStoreErr("CreateParkedWait", w.RunID, err)
}

func (s sqlStore) DeleteParkedWait(runID string) (bool, error) {
	return s.won(s.db, "DeleteParkedWait", runID, `DELETE FROM parked_waits WHERE run_id = ?`, runID)
}

func (s sqlStore) BumpParkedWait(runID string, nextPollAt time.Time) error {
	_, err := s.exec(`UPDATE parked_waits SET next_poll_at = ? WHERE run_id = ?`, s.at(nextPollAt), runID)
	return wrapStoreErr("BumpParkedWait", runID, err)
}

func (s sqlStore) CountParkedWaits() (int, error) {
	return s.count(`SELECT COUNT(*) FROM parked_waits`)
}

func scanParkedWait(row scanner) (*models.ParkedWait, error) {
	var w models.ParkedWait
	return &w, row.Scan(&w.RunID, &w.PipelineID, &w.NodeID, &w.Condition, &w.PollInterval,
		dbTime{&w.NextPollAt}, dbTime{&w.ExpiresAt}, dbTime{&w.CreatedAt})
}

// GetParkedWait returns what a run waits for, or nil if it does not wait.
func (s sqlStore) GetParkedWait(runID string) (*models.ParkedWait, error) {
	waits, err := collect(s, scanParkedWait, `SELECT `+parkedWaitColumns+` FROM parked_waits WHERE run_id = ?`, runID)
	if err != nil || len(waits) == 0 {
		return nil, wrapStoreErr("GetParkedWait", runID, err)
	}
	return &waits[0], nil
}

func (s sqlStore) ListDueParkedWaits(now time.Time, limit int) ([]models.ParkedWait, error) {
	return collect(s, scanParkedWait, `SELECT `+parkedWaitColumns+` FROM parked_waits WHERE next_poll_at <= ? OR expires_at <= ? ORDER BY next_poll_at LIMIT ?`,
		s.at(now), s.at(now), limit)
}
