package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/taskruntime"
)

// The physical plan of a run and its instances (ADR-015), and the execution
// record each of its nodes is pinned to (ADR-033 section 4).

func (s sqlStore) SaveRunPlan(runID, planJSON string) error {
	_, err := s.exec(`INSERT INTO run_physical_plans (run_id, plan, created_at) VALUES (?, ?, ?)
		ON CONFLICT (run_id) DO UPDATE SET plan = excluded.plan`, runID, planJSON, s.at(time.Now()))
	return wrapStoreErr("SaveRunPlan", runID, err)
}

func (s sqlStore) GetRunPlan(runID string) (string, error) {
	var plan string
	err := s.queryRow(`SELECT plan FROM run_physical_plans WHERE run_id = ?`, runID).Scan(&plan)
	return plan, wrapStoreErr("GetRunPlan", runID, err)
}

func (s sqlStore) SavePhysicalInstances(runID string, instances []models.PhysicalInstance) error {
	if len(instances) == 0 {
		return nil
	}
	statement := rewritePlaceholders(s.dialect, `INSERT INTO physical_instances
		(run_id, instance_key, logical_node_id, kind, idx, status, row_count, row_count_64, started_at, duration_ms, error, attempt)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (run_id, instance_key) DO UPDATE SET
			logical_node_id = excluded.logical_node_id, kind = excluded.kind, idx = excluded.idx,
			status = excluded.status, row_count = excluded.row_count, row_count_64 = excluded.row_count_64, started_at = excluded.started_at,
			duration_ms = excluded.duration_ms, error = excluded.error, attempt = excluded.attempt`)
	return s.WithTx(func(tx *sql.Tx) error {
		insert, err := tx.Prepare(statement)
		if err != nil {
			return err
		}
		defer insert.Close() //nolint:errcheck // the transaction's end closes it too
		for _, in := range instances {
			if _, err := insert.Exec(runID, in.InstanceKey, in.LogicalNodeID, string(in.Kind), in.Index, string(in.Status),
				count32(in.RowCount), count64(in.RowCount), s.atOrNull(in.StartedAt), in.DurationMs, in.Error, in.Attempt); err != nil {
				return wrapStoreErr("SavePhysicalInstances", in.InstanceKey, err)
			}
		}
		return nil
	})
}

func (s sqlStore) ListPhysicalInstances(runID string) ([]models.PhysicalInstance, error) {
	instances, err := collect(s, func(row scanner) (*models.PhysicalInstance, error) {
		var in models.PhysicalInstance
		err := row.Scan(&in.LogicalNodeID, &in.Kind, &in.InstanceKey, &in.Index, &in.Status,
			&in.RowCount, dbCount64{&in.RowCount}, dbTimePtr{&in.StartedAt}, &in.DurationMs, &in.Error, &in.Attempt)
		return &in, err
	}, `SELECT logical_node_id, kind, instance_key, idx, status, row_count, row_count_64, started_at, duration_ms, error, attempt
		FROM physical_instances WHERE run_id = ? ORDER BY logical_node_id, idx`, runID)
	return instances, wrapStoreErr("ListPhysicalInstances", runID, err)
}

// PutResolvedExecutionRecord pins the record of a node, the first time only,
// and reports whether it was pinned now. The same record again is no error;
// a different one is ErrResolvedExecutionRecordConflict.
func (s sqlStore) PutResolvedExecutionRecord(runID, nodeID string, record *taskruntime.ResolvedExecutionRecord) (bool, error) {
	raw, err := json.Marshal(record)
	if err != nil {
		return false, fmt.Errorf("marshal resolved execution record: %w", err)
	}
	result, err := s.exec(`INSERT INTO resolved_execution_records (run_id, node_id, record_json, created_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (run_id, node_id) DO NOTHING`, runID, nodeID, string(raw), s.at(time.Now()))
	if err != nil {
		return false, wrapStoreErr("PutResolvedExecutionRecord", nodeID, err)
	}
	if n, err := result.RowsAffected(); err == nil && n > 0 {
		return true, nil
	}
	existing, err := s.GetResolvedExecutionRecord(runID, nodeID)
	if err != nil {
		return false, err
	}
	if !reflect.DeepEqual(existing, record) {
		return false, ErrResolvedExecutionRecordConflict
	}
	return false, nil
}

func (s sqlStore) GetResolvedExecutionRecord(runID, nodeID string) (*taskruntime.ResolvedExecutionRecord, error) {
	var raw []byte
	err := s.queryRow(`SELECT record_json FROM resolved_execution_records WHERE run_id = ? AND node_id = ?`, runID, nodeID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrResolvedExecutionRecordNotFound
	}
	if err != nil {
		return nil, wrapStoreErr("GetResolvedExecutionRecord", nodeID, err)
	}
	var record taskruntime.ResolvedExecutionRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, fmt.Errorf("unmarshal resolved execution record for node %s: %w", nodeID, err)
	}
	return &record, nil
}
