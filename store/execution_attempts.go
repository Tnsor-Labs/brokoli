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

func (s sqlStore) CreateExecutionAttemptTx(tx *sql.Tx, a *models.ExecutionAttempt) error {
	return s.createAttempt(tx, a)
}

// createAttempt leaves an attempt that is already there as it is.
func (s sqlStore) createAttempt(db execer, a *models.ExecutionAttempt) error {
	now := time.Now().UTC()
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	}
	a.UpdatedAt = now
	status := a.Status
	if status == "" {
		status = models.AttemptStatusQueued
	}
	_, err := db.Exec(rewritePlaceholders(s.dialect, `INSERT INTO execution_attempts (`+attemptColumns+`)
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

func (s sqlStore) ClaimAttempt(runID, nodeID, instanceKey string, attempt int, claimedBy string, lease time.Duration) (int64, bool, error) {
	return s.claimAttempt(s.db, attemptKey{runID, nodeID, instanceKey, attempt}, claimedBy, lease)
}

// claimAttempt takes an attempt that has not ended and that nobody holds,
// and returns the generation it is held under.
func (s sqlStore) claimAttempt(db execQuerier, k attemptKey, claimedBy string, lease time.Duration) (generation int64, claimed bool, err error) {
	now := time.Now()
	err = db.QueryRow(rewritePlaceholders(s.dialect, `UPDATE execution_attempts
		SET status = ?, claimed_by = ?, lease_expires_at = ?, fencing_generation = fencing_generation + 1, updated_at = ?`+whereAttempt+`
			AND status NOT IN (?, ?) AND (status = ? OR lease_expires_at IS NULL OR lease_expires_at < ?)
		RETURNING fencing_generation`),
		string(models.AttemptStatusClaimed), claimedBy, s.at(now.Add(lease)), s.at(now),
		k.runID, k.nodeID, k.instanceKey, k.attempt,
		string(models.AttemptStatusCompleted), string(models.AttemptStatusFailed), string(models.AttemptStatusQueued), s.at(now)).
		Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, wrapStoreErr("ClaimAttempt", k.runID, err)
	}
	return generation, true, nil
}

func (s sqlStore) RenewLease(runID, nodeID, instanceKey string, attempt int, claimedBy string, generation int64, lease time.Duration) (bool, error) {
	now := time.Now()
	return s.won(s.db, "RenewLease", runID, `UPDATE execution_attempts SET lease_expires_at = ?, updated_at = ?`+whereAttempt+`
			AND claimed_by = ? AND fencing_generation = ? AND status IN (?, ?)`,
		s.at(now.Add(lease)), s.at(now), runID, nodeID, instanceKey, attempt,
		claimedBy, generation, string(models.AttemptStatusClaimed), string(models.AttemptStatusStarted))
}

func (s sqlStore) AckAttempt(runID, nodeID, instanceKey string, attempt int, claimedBy string, generation int64) error {
	return s.ackAttempt(s.db, attemptKey{runID, nodeID, instanceKey, attempt}, claimedBy, generation)
}

// ackAttempt records that the holder of a claim has started. To say so twice
// is no error.
func (s sqlStore) ackAttempt(db execQuerier, k attemptKey, claimedBy string, generation int64) error {
	done, err := s.won(db, "AckAttempt", k.runID, `UPDATE execution_attempts SET status = ?, updated_at = ?`+whereAttempt+`
			AND claimed_by = ? AND fencing_generation = ? AND status IN (?, ?)`,
		string(models.AttemptStatusStarted), s.at(time.Now()), k.runID, k.nodeID, k.instanceKey, k.attempt,
		claimedBy, generation, string(models.AttemptStatusClaimed), string(models.AttemptStatusStarted))
	if err != nil || done {
		return err
	}
	a, err := s.getAttempt(db, k)
	if err == nil {
		err = fmt.Errorf("fencing generation mismatch or attempt not claimed by %q (have generation %d, status %s)", claimedBy, a.FencingGeneration, a.Status)
	}
	return wrapStoreErr("AckAttempt", k.runID, err)
}

func (s sqlStore) CompleteAttempt(runID, nodeID, instanceKey string, attempt int, generation int64) error {
	return s.settleAttempt(s.db, attemptKey{runID, nodeID, instanceKey, attempt}, generation, models.AttemptStatusCompleted, "")
}

func (s sqlStore) FailAttempt(runID, nodeID, instanceKey string, attempt int, generation int64, errMsg string) error {
	return s.settleAttempt(s.db, attemptKey{runID, nodeID, instanceKey, attempt}, generation, models.AttemptStatusFailed, errMsg)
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

// StartInstanceAttempt implements InstanceAttemptStore.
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

func (s sqlStore) StartInstanceAttempt(ei *models.ExpansionInstance, a *models.ExecutionAttempt, claimedBy string, lease time.Duration) (generation int64, claimed bool, err error) {
	err = s.WithTx(func(tx *sql.Tx) error {
		if err := s.createExpansionInstance(tx, ei); err != nil {
			return err
		}
		if err := s.createAttempt(tx, a); err != nil {
			return err
		}
		k := attemptKey{a.RunID, a.NodeID, a.InstanceKey, a.Attempt}
		var err error
		generation, claimed, err = s.claimAttempt(tx, k, claimedBy, lease)
		if err != nil || !claimed { // the rows stay, for whoever holds the attempt
			return err
		}
		return s.ackAttempt(tx, k, claimedBy, generation)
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
