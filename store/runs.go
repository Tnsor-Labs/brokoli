package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// runColumns is what scanRun reads, in its order. The parameters of a run
// are not in it: only GetRun returns them.
const runColumns = `id, pipeline_id, status, started_at, finished_at, trace_id, error, params, pipeline_version, resumed_from_run_id, org_id, cancel_requested, trigger_type, data_interval_start, data_interval_end, blocked_by_run_id`

func scanRun(row scanner) (*models.Run, error) { return scanRunAnd(row) }

// scanRunAnd is scanRun for a query with more columns after runColumns.
func scanRunAnd(row scanner, more ...any) (*models.Run, error) {
	var r models.Run
	var params []byte
	if err := row.Scan(append([]any{&r.ID, &r.PipelineID, &r.Status, dbTimePtr{&r.StartedAt}, dbTimePtr{&r.FinishedAt}, &r.TraceID, &r.Error,
		&params, &r.PipelineVersion, &r.ResumedFromRunID, &r.OrgID, &r.CancelRequested, &r.Trigger,
		dbTimePtr{&r.DataIntervalStart}, dbTimePtr{&r.DataIntervalEnd}, &r.BlockedByRunID}, more...)...); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(params, &r.Params); err != nil {
		return nil, fmt.Errorf("decode run params: %w", err)
	}
	return &r, nil
}

func (s sqlStore) CreateRun(r *models.Run) error { return s.createRun(s.db, r) }

// CreateRunTx creates a run in a transaction, so that it is stored together
// with its first events and its place in the queue (#7).
func (s sqlStore) CreateRunTx(tx *sql.Tx, r *models.Run) error { return s.createRun(tx, r) }

func (s sqlStore) createRun(db execer, r *models.Run) error {
	params, err := json.Marshal(r.Params)
	if err != nil {
		return wrapStoreErr("CreateRun", r.ID, fmt.Errorf("marshal params: %w", err))
	}
	parameters, err := json.Marshal(r.Parameters)
	if err != nil {
		return wrapStoreErr("CreateRun", r.ID, fmt.Errorf("marshal parameters: %w", err))
	}
	_, err = db.Exec(rewritePlaceholders(s.dialect, `INSERT INTO runs (`+runColumns+`, parameters, parent_run_id, parent_node_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		r.ID, r.PipelineID, string(r.Status), s.atOrNull(r.StartedAt), s.atOrNull(r.FinishedAt), r.TraceID, r.Error,
		string(params), r.PipelineVersion, r.ResumedFromRunID, r.OrgID, r.CancelRequested, r.Trigger,
		s.atOrNull(r.DataIntervalStart), s.atOrNull(r.DataIntervalEnd), r.BlockedByRunID, string(parameters), r.ParentRunID, r.ParentNodeID)
	if isScheduledIntervalConflict(err) {
		return ErrDuplicateScheduledRun
	}
	return wrapStoreErr("CreateRun", r.ID, err)
}

func (s sqlStore) UpdateRun(r *models.Run) error {
	return s.WithTx(func(tx *sql.Tx) error { return s.UpdateRunTx(tx, r) })
}

// UpdateRunTx updates a run in a transaction, so that it is stored together
// with the event about it.
func (s sqlStore) UpdateRunTx(tx *sql.Tx, r *models.Run) error {
	params, err := json.Marshal(r.Params)
	if err != nil {
		return wrapStoreErr("UpdateRun", r.ID, fmt.Errorf("marshal params: %w", err))
	}
	result, err := tx.Exec(rewritePlaceholders(s.dialect,
		`UPDATE runs SET status = ?, started_at = ?, finished_at = ?, trace_id = ?, error = ?, params = ? WHERE id = ?`),
		string(r.Status), s.atOrNull(r.StartedAt), s.atOrNull(r.FinishedAt), r.TraceID, r.Error, string(params), r.ID)
	if err == nil {
		err = checkRowsAffected(result, "run", r.ID)
	}
	if err == nil {
		err = s.endWaitingSteps(tx, r.ID, r.Status)
	}
	return wrapStoreErr("UpdateRun", r.ID, err)
}

// endWaitingSteps closes the records of the steps, and of the items of mapped
// steps, that a run which is over was waiting at. Nothing runs them any more,
// so nothing else would.
func (s sqlStore) endWaitingSteps(db execer, runID string, ended models.RunStatus) error {
	if ended != models.RunStatusFailed && ended != models.RunStatusCancelled {
		return nil
	}
	for _, table := range []string{"node_runs", "expansion_instances"} {
		if _, err := db.Exec(rewritePlaceholders(s.dialect, `UPDATE `+table+` SET status = ?, error = ? WHERE run_id = ? AND status = ?`),
			string(models.RunStatusCancelled), "the run ended while this waited", runID, string(models.RunStatusWaiting)); err != nil {
			return fmt.Errorf("close what the run waited at: %w", err)
		}
	}
	return nil
}

// GetRun returns a run with its parameters and node runs.
func (s sqlStore) GetRun(id string) (*models.Run, error) {
	var parameters []byte
	r, err := scanRunAnd(s.queryRow(`SELECT `+runColumns+`, parameters FROM runs WHERE id = ?`, id), &parameters)
	if err != nil {
		return nil, wrapStoreErr("GetRun", id, err)
	}
	if len(parameters) > 0 && string(parameters) != "{}" {
		if err := json.Unmarshal(parameters, &r.Parameters); err != nil {
			return nil, wrapStoreErr("GetRun", id, fmt.Errorf("decode parameters: %w", err))
		}
	}
	r.NodeRuns, err = s.ListNodeRunsByRun(id)
	if err != nil {
		return nil, wrapStoreErr("GetRun", id, err)
	}
	return r, nil
}

// newestRunsFirst puts the runs that have not started before those that have.
const newestRunsFirst = `started_at DESC NULLS FIRST, id DESC`

func (s sqlStore) ListRunsByPipeline(pipelineID string, limit int) ([]models.Run, error) {
	return collect(s, scanRun, `SELECT `+runColumns+` FROM runs WHERE pipeline_id = ? ORDER BY `+newestRunsFirst+` LIMIT ?`, pipelineID, limit)
}

func (s sqlStore) ListRunsByPipelineCursor(pipelineID, afterID string, limit int) ([]models.Run, bool, error) {
	where, args := `pipeline_id = ?`, []any{pipelineID}
	if afterID != "" {
		where, args = where+` AND id < ?`, append(args, afterID)
	}
	return s.pageOfRuns(where+` ORDER BY id DESC`, args, limit)
}

// ListNonTerminalRuns pages through the runs that have not ended, oldest
// first; see Store.ListNonTerminalRuns.
func (s sqlStore) ListNonTerminalRuns(afterID string, limit int) ([]models.Run, bool, error) {
	where, args := nonTerminalRunStatusFilter, []any(nil)
	if afterID != "" {
		where, args = where+` AND id > ?`, append(args, afterID)
	}
	runs, more, err := s.pageOfRuns(where+` ORDER BY id`, args, limit)
	return runs, more, wrapStoreErr("ListNonTerminalRuns", afterID, err)
}

// pageOfRuns reads one run more than asked for: when it is there, so is
// another page.
func (s sqlStore) pageOfRuns(where string, args []any, limit int) (runs []models.Run, more bool, err error) {
	runs, err = collect(s, scanRun, `SELECT `+runColumns+` FROM runs WHERE `+where+` LIMIT ?`, append(args, limit+1)...)
	if len(runs) > limit {
		return runs[:limit], true, err
	}
	return runs, false, err
}

func (s sqlStore) ListRunsByPipelinePaged(pipelineID string, limit, offset int) ([]models.Run, int, error) {
	total, err := s.CountRunsByPipeline(pipelineID)
	if err != nil {
		return nil, 0, err
	}
	runs, err := collect(s, scanRun, `SELECT `+runColumns+` FROM runs WHERE pipeline_id = ? ORDER BY id DESC LIMIT ? OFFSET ?`,
		pipelineID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	return runs, total, nil
}

// ChildRun returns the run a `call` node started, or nil when there is none
// yet (ADR-050 phase 3). It has what the node needs to go on: the id, the
// status and the finish.
func (s sqlStore) ChildRun(parentRunID, parentNodeID string) (*models.Run, error) {
	run := models.Run{ParentRunID: parentRunID, ParentNodeID: parentNodeID}
	err := s.queryRow(`SELECT id, status, finished_at FROM runs WHERE parent_run_id = ? AND parent_node_id = ? ORDER BY id DESC LIMIT 1`,
		parentRunID, parentNodeID).Scan(&run.ID, &run.Status, dbTimePtr{&run.FinishedAt})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, wrapStoreErr("ChildRun", parentRunID, err)
	}
	return &run, nil
}

// ChildRunIDs returns the runs that a run's `call` nodes started, which are
// cancelled with it.
func (s sqlStore) ChildRunIDs(parentRunID string) ([]string, error) {
	ids, err := s.ids(`SELECT id FROM runs WHERE parent_run_id = ?`, parentRunID)
	return ids, wrapStoreErr("ChildRunIDs", parentRunID, err)
}

func (s sqlStore) RunCancelRequested(runID string) (requested bool, err error) {
	err = s.queryRow(`SELECT cancel_requested FROM runs WHERE id = ?`, runID).Scan(&requested)
	return requested, wrapStoreErr("RunCancelRequested", runID, err)
}

func (s sqlStore) ClaimPendingRun(runID, pipelineID string, startedAt time.Time, traceID string) (bool, error) {
	return s.won(s.db, "ClaimPendingRun", runID, `UPDATE runs SET status = ?, started_at = ?, trace_id = ? WHERE id = ? AND pipeline_id = ? AND status = ?`,
		string(models.RunStatusRunning), s.at(startedAt), traceID, runID, pipelineID, string(models.RunStatusPending))
}

func (s sqlStore) ClaimWaitingRun(runID string) (bool, error) {
	return s.won(s.db, "ClaimWaitingRun", runID, `UPDATE runs SET status = ? WHERE id = ? AND status = ?`,
		string(models.RunStatusRunning), runID, string(models.RunStatusWaiting))
}

func (s sqlStore) RequestRunCancel(runID string) (bool, error) {
	return s.won(s.db, "RequestRunCancel", runID, `UPDATE runs SET cancel_requested = ? WHERE id = ? AND status IN (?, ?, ?)`,
		true, runID, string(models.RunStatusPending), string(models.RunStatusRunning), string(models.RunStatusWaiting))
}

func (s sqlStore) CancelPendingRun(runID string, finishedAt time.Time) (bool, error) {
	return s.endRun("CancelPendingRun", runID, models.RunStatusPending, models.RunStatusCancelled, finishedAt, "cancelled by user")
}

func (s sqlStore) CancelWaitingRun(runID string, finishedAt time.Time) (bool, error) {
	return s.endRun("CancelWaitingRun", runID, models.RunStatusWaiting, models.RunStatusCancelled, finishedAt, "cancelled by user")
}

func (s sqlStore) FailWaitingRun(runID string, finishedAt time.Time, errMsg string) (bool, error) {
	return s.endRun("FailWaitingRun", runID, models.RunStatusWaiting, models.RunStatusFailed, finishedAt, errMsg)
}

func (s sqlStore) endRun(op, runID string, from, to models.RunStatus, finishedAt time.Time, errMsg string) (bool, error) {
	won, err := s.won(s.db, op, runID, `UPDATE runs SET status = ?, finished_at = ?, error = ? WHERE id = ? AND status = ?`,
		string(to), s.at(finishedAt), errMsg, runID, string(from))
	if !won || err != nil {
		return won, err
	}
	return true, wrapStoreErr(op, runID, s.endWaitingSteps(s.db, runID, to))
}
