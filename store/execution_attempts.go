package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// Who runs each attempt of a node, or of one of its items, and until when;
// see ExecutionAttemptStore. A claim raises the attempt's generation, and
// every later change names the generation it was claimed under, so a process
// that lost its claim cannot change the attempt any more.

// attemptKey names one attempt.
type attemptKey struct {
	runID, nodeID, instanceKey string
	attempt                    int
}

const (
	attemptColumns = `run_id, node_id, instance_key, attempt, status, claimed_by, lease_expires_at, fencing_generation, idempotency_key, error, created_at, updated_at`
	whereAttempt   = ` WHERE run_id = ? AND node_id = ? AND instance_key = ? AND attempt = ?`
)

func scanExecutionAttempt(row scanner) (*models.ExecutionAttempt, error) {
	var a models.ExecutionAttempt
	err := row.Scan(&a.RunID, &a.NodeID, &a.InstanceKey, &a.Attempt, &a.Status, &a.ClaimedBy, dbTimePtr{&a.LeaseExpiresAt},
		&a.FencingGeneration, &a.IdempotencyKey, &a.Error, dbTime{&a.CreatedAt}, dbTime{&a.UpdatedAt})
	return &a, err
}

// CreateExecutionAttemptTx leaves an attempt that is already there as it is.
func (s sqlStore) CreateExecutionAttemptTx(tx *sql.Tx, a *models.ExecutionAttempt) error {
	now := time.Now().UTC()
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	}
	a.UpdatedAt = now
	status := a.Status
	if status == "" {
		status = models.AttemptStatusQueued
	}
	_, err := tx.Exec(rewritePlaceholders(s.dialect, `INSERT INTO execution_attempts (`+attemptColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (run_id, node_id, instance_key, attempt) DO NOTHING`),
		a.RunID, a.NodeID, a.InstanceKey, a.Attempt, string(status), a.ClaimedBy, s.atOrNull(a.LeaseExpiresAt),
		a.FencingGeneration, a.IdempotencyKey, a.Error, s.at(a.CreatedAt), s.at(a.UpdatedAt))
	return wrapStoreErr("CreateExecutionAttempt", a.RunID, err)
}

func (s sqlStore) GetExecutionAttempt(runID, nodeID, instanceKey string, attempt int) (*models.ExecutionAttempt, error) {
	a, err := s.getAttempt(s.db, attemptKey{runID, nodeID, instanceKey, attempt})
	if err != nil {
		return nil, wrapStoreErr("GetExecutionAttempt", runID, err)
	}
	return a, nil
}

func (s sqlStore) getAttempt(db execQuerier, k attemptKey) (*models.ExecutionAttempt, error) {
	return scanExecutionAttempt(db.QueryRow(rewritePlaceholders(s.dialect, `SELECT `+attemptColumns+` FROM execution_attempts`+whereAttempt),
		k.runID, k.nodeID, k.instanceKey, k.attempt))
}

// ListExecutionAttemptsByRun returns every attempt of a run: recovery looks
// at the lease of each (#9).
func (s sqlStore) ListExecutionAttemptsByRun(runID string) ([]models.ExecutionAttempt, error) {
	attempts, err := collect(s, scanExecutionAttempt,
		`SELECT `+attemptColumns+` FROM execution_attempts WHERE run_id = ? ORDER BY node_id, instance_key, attempt`, runID)
	return attempts, wrapStoreErr("ListExecutionAttemptsByRun", runID, err)
}

// claimable is an attempt that has not ended and that nobody holds.
const claimable = `execution_attempts.status NOT IN (?, ?) AND (execution_attempts.status = ? OR execution_attempts.lease_expires_at IS NULL OR execution_attempts.lease_expires_at < ?)`

func (s sqlStore) claimableAt(now time.Time) []any {
	return []any{string(models.AttemptStatusCompleted), string(models.AttemptStatusFailed), string(models.AttemptStatusQueued), s.at(now)}
}

func (s sqlStore) ClaimAttempt(runID, nodeID, instanceKey string, attempt int, claimedBy string, lease time.Duration) (int64, bool, error) {
	now := time.Now()
	args := append([]any{string(models.AttemptStatusClaimed), claimedBy, s.at(now.Add(lease)), s.at(now), runID, nodeID, instanceKey, attempt}, s.claimableAt(now)...)
	return claimedGeneration("ClaimAttempt", runID, s.queryRow(`UPDATE execution_attempts
		SET status = ?, claimed_by = ?, lease_expires_at = ?, fencing_generation = fencing_generation + 1, updated_at = ?`+whereAttempt+`
			AND `+claimable+` RETURNING fencing_generation`, args...))
}

// claimedGeneration reads the generation an attempt is held under now. No row
// means that it has ended or that somebody holds it.
func claimedGeneration(op, runID string, row scanner) (generation int64, claimed bool, err error) {
	switch err := row.Scan(&generation); {
	case errors.Is(err, sql.ErrNoRows):
		return 0, false, nil
	case err != nil:
		return 0, false, wrapStoreErr(op, runID, err)
	}
	return generation, true, nil
}

func (s sqlStore) StartAttemptTx(tx *sql.Tx, a *models.ExecutionAttempt, claimedBy string, lease time.Duration) (generation int64, claimed bool, err error) {
	now := time.Now()
	args := append([]any{a.RunID, a.NodeID, a.InstanceKey, a.Attempt, string(models.AttemptStatusStarted), claimedBy, s.at(now.Add(lease)),
		a.IdempotencyKey, s.at(now), s.at(now)}, s.claimableAt(now)...)
	return claimedGeneration("StartAttempt", a.RunID, tx.QueryRow(rewritePlaceholders(s.dialect, `INSERT INTO execution_attempts (`+attemptColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, '', ?, ?)
		ON CONFLICT (run_id, node_id, instance_key, attempt) DO UPDATE
			SET status = excluded.status, claimed_by = excluded.claimed_by, lease_expires_at = excluded.lease_expires_at,
				fencing_generation = execution_attempts.fencing_generation + 1, updated_at = excluded.updated_at
			WHERE `+claimable+` RETURNING fencing_generation`), args...))
}

func (s sqlStore) RenewLease(runID, nodeID, instanceKey string, attempt int, claimedBy string, generation int64, lease time.Duration) (bool, error) {
	now := time.Now()
	return s.won(s.db, "RenewLease", runID, `UPDATE execution_attempts SET lease_expires_at = ?, updated_at = ?`+whereAttempt+`
			AND claimed_by = ? AND fencing_generation = ? AND status IN (?, ?)`,
		s.at(now.Add(lease)), s.at(now), runID, nodeID, instanceKey, attempt,
		claimedBy, generation, string(models.AttemptStatusClaimed), string(models.AttemptStatusStarted))
}

func (s sqlStore) CompleteAttempt(runID, nodeID, instanceKey string, attempt int, generation int64) error {
	return s.settleAttempt(s.db, attemptKey{runID, nodeID, instanceKey, attempt}, generation, models.AttemptStatusCompleted, "")
}

func (s sqlStore) FailAttempt(runID, nodeID, instanceKey string, attempt int, generation int64, errMsg string) error {
	return s.settleAttempt(s.db, attemptKey{runID, nodeID, instanceKey, attempt}, generation, models.AttemptStatusFailed, errMsg)
}

func (s sqlStore) SettleAttemptTx(tx *sql.Tx, runID, nodeID, instanceKey string, attempt int, generation int64, to models.AttemptStatus, errMsg string) error {
	return s.settleAttempt(tx, attemptKey{runID, nodeID, instanceKey, attempt}, generation, to, errMsg)
}

// settleAttempt ends an attempt. A result can be delivered twice, so to end
// it again in the same way is no error; to end it in another way, or under
// another generation, is one.
func (s sqlStore) settleAttempt(db execQuerier, k attemptKey, generation int64, to models.AttemptStatus, errMsg string) error {
	done, err := s.won(db, "SettleAttempt", k.runID, `UPDATE execution_attempts SET status = ?, error = ?, updated_at = ?`+whereAttempt+`
			AND fencing_generation = ? AND status NOT IN (?, ?)`,
		string(to), errMsg, s.at(time.Now()), k.runID, k.nodeID, k.instanceKey, k.attempt,
		generation, string(models.AttemptStatusCompleted), string(models.AttemptStatusFailed))
	if err != nil || done {
		return err
	}
	a, err := s.getAttempt(db, k)
	if err == nil && a.Status == to {
		return nil
	}
	if err == nil {
		err = fmt.Errorf("fencing generation mismatch settling attempt to %s (have generation %d, status %s)", to, a.FencingGeneration, a.Status)
	}
	return wrapStoreErr("SettleAttempt", k.runID, err)
}

func (s sqlStore) ReopenAttempts(runID string) error {
	now := time.Now()
	// The next claim raises the generation as well, but until then the holder
	// of the old one could still end the attempt.
	_, err := s.db.Exec(rewritePlaceholders(s.dialect, `UPDATE execution_attempts
		SET status = ?, claimed_by = '', lease_expires_at = NULL, fencing_generation = fencing_generation + 1, error = '', updated_at = ?
		WHERE run_id = ? AND node_id <> '' AND (status IN (?, ?) OR lease_expires_at < ?)`),
		string(models.AttemptStatusQueued), s.at(now), runID,
		string(models.AttemptStatusCompleted), string(models.AttemptStatusFailed), s.at(now))
	return wrapStoreErr("ReopenAttempts", runID, err)
}

// StartInstanceAttempt implements InstanceAttemptStore.
func (s sqlStore) StartInstanceAttempt(ei *models.ExpansionInstance, a *models.ExecutionAttempt, claimedBy string, lease time.Duration) (generation int64, claimed bool, err error) {
	err = s.WithTx(func(tx *sql.Tx) error {
		if err := s.createExpansionInstance(tx, ei); err != nil {
			return err
		}
		var err error
		generation, claimed, err = s.StartAttemptTx(tx, a, claimedBy, lease)
		return err // without a claim the row stays, for whoever holds the attempt
	})
	if err != nil {
		return 0, false, err
	}
	return generation, claimed, nil
}

// SettleInstanceAttempt implements InstanceAttemptStore. A settle that its
// generation refuses is no SQL error: the transaction goes on, and the
// instance is updated.
func (s sqlStore) SettleInstanceAttempt(ei *models.ExpansionInstance, instanceKey string, generation int64) (instanceErr, attemptErr error) {
	err := s.WithTx(func(tx *sql.Tx) error {
		instanceErr = s.updateExpansionInstance(tx, ei)
		to, errMsg := models.AttemptStatusCompleted, ""
		if ei.Status != models.RunStatusSuccess {
			to, errMsg = models.AttemptStatusFailed, ei.Error
		}
		attemptErr = s.settleAttempt(tx, attemptKey{ei.RunID, ei.NodeID, instanceKey, ei.NodeAttempt}, generation, to, errMsg)
		return nil
	})
	if err != nil {
		return err, err
	}
	return instanceErr, attemptErr
}
