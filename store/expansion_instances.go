package store

import (
	"github.com/Tnsor-Labs/brokoli/models"
)

// What each item of a node that runs once per item did (#31); see
// ExpansionInstanceStore.

const expansionInstanceColumns = `id, run_id, node_id, node_attempt, instance_index, instance_key, status, row_count, row_count_64, started_at, duration_ms, error`

func (s sqlStore) CreateExpansionInstance(ei *models.ExpansionInstance) error {
	return s.createExpansionInstance(s.db, ei)
}

func (s sqlStore) createExpansionInstance(db execer, ei *models.ExpansionInstance) error {
	_, err := db.Exec(rewritePlaceholders(s.dialect, `INSERT INTO expansion_instances (`+expansionInstanceColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET node_attempt = excluded.node_attempt, status = excluded.status, error = excluded.error`),
		ei.ID, ei.RunID, ei.NodeID, ei.NodeAttempt, ei.InstanceIndex, ei.InstanceKey,
		string(ei.Status), count32(ei.RowCount), count64(ei.RowCount), s.atOrNull(ei.StartedAt), ei.DurationMs, ei.Error)
	return wrapStoreErr("CreateExpansionInstance", ei.RunID, err)
}

func (s sqlStore) UpdateExpansionInstance(ei *models.ExpansionInstance) error {
	return s.updateExpansionInstance(s.db, ei)
}

func (s sqlStore) updateExpansionInstance(db execer, ei *models.ExpansionInstance) error {
	result, err := db.Exec(rewritePlaceholders(s.dialect,
		`UPDATE expansion_instances SET status = ?, row_count = ?, row_count_64 = ?, started_at = ?, duration_ms = ?, error = ? WHERE id = ?`),
		string(ei.Status), count32(ei.RowCount), count64(ei.RowCount), s.atOrNull(ei.StartedAt), ei.DurationMs, ei.Error, ei.ID)
	if err != nil {
		return wrapStoreErr("UpdateExpansionInstance", ei.RunID, err)
	}
	return wrapStoreErr("UpdateExpansionInstance", ei.RunID, checkRowsAffected(result, "expansion_instance", ei.ID))
}

func (s sqlStore) ListExpansionInstancesByRun(runID string) ([]models.ExpansionInstance, error) {
	instances, err := collect(s, func(row scanner) (*models.ExpansionInstance, error) {
		var ei models.ExpansionInstance
		return &ei, row.Scan(&ei.ID, &ei.RunID, &ei.NodeID, &ei.NodeAttempt, &ei.InstanceIndex, &ei.InstanceKey,
			&ei.Status, &ei.RowCount, dbCount64{&ei.RowCount}, dbTimePtr{&ei.StartedAt}, &ei.DurationMs, &ei.Error)
	}, `SELECT `+expansionInstanceColumns+` FROM expansion_instances WHERE run_id = ? ORDER BY node_id, node_attempt, instance_index`, runID)
	return instances, wrapStoreErr("ListExpansionInstancesByRun", runID, err)
}
