package store

import (
	"database/sql"
	"errors"
	"time"
)

// Plugin connector state: the incremental-sync cursor a source plugin
// returned on its last successful run, with a fingerprint of the config it
// was read under. See migrate_plugin_connector_state.go for the table.

// GetConnectorState returns the stored cursor JSON and the config hash it
// was stored under for (pipeline, node, stream), and whether one exists.
func (s sqlStore) GetConnectorState(pipelineID, nodeID, stream string) (state, configHash string, ok bool, err error) {
	err = s.queryRow(
		`SELECT state, config_hash FROM plugin_connector_state WHERE pipeline_id = ? AND node_id = ? AND stream = ?`,
		pipelineID, nodeID, stream,
	).Scan(&state, &configHash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return state, configHash, true, nil
}

// StageConnectorState keeps a cursor aside until CommitConnectorState is
// called for its run.
func (s sqlStore) StageConnectorState(runID, pipelineID, nodeID, stream, state, configHash string) error {
	_, err := s.exec(
		`INSERT INTO plugin_connector_state_pending (pipeline_id, node_id, stream, run_id, state, config_hash)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT (pipeline_id, node_id, stream)
		 DO UPDATE SET run_id = EXCLUDED.run_id, state = EXCLUDED.state, config_hash = EXCLUDED.config_hash`,
		pipelineID, nodeID, stream, runID, state, configHash,
	)
	return err
}

// ofRunAndThoseItResumed selects the pending cursors of a run and of the runs
// it goes on from, whose sources it reuses. UNION ends a loop in that chain.
const ofRunAndThoseItResumed = `WHERE run_id IN (
	WITH RECURSIVE lineage (id) AS (
		SELECT CAST(? AS TEXT)
		UNION
		SELECT runs.resumed_from_run_id FROM runs JOIN lineage ON runs.id = lineage.id
		WHERE runs.resumed_from_run_id <> ''
	) SELECT id FROM lineage)`

// CommitConnectorState applies the cursors that a run, and the runs it was
// resumed from, put aside, now that it has succeeded.
func (s sqlStore) CommitConnectorState(runID string) error {
	return s.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			rewritePlaceholders(s.dialect, `INSERT INTO plugin_connector_state (pipeline_id, node_id, stream, state, config_hash, updated_at)
			 SELECT pipeline_id, node_id, stream, state, config_hash, ?
			 FROM plugin_connector_state_pending `+ofRunAndThoseItResumed+`
			 ON CONFLICT (pipeline_id, node_id, stream)
			 DO UPDATE SET state = EXCLUDED.state, config_hash = EXCLUDED.config_hash, updated_at = EXCLUDED.updated_at`),
			s.at(time.Now()), runID,
		); err != nil {
			return err
		}
		_, err := tx.Exec(rewritePlaceholders(s.dialect, `DELETE FROM plugin_connector_state_pending `+ofRunAndThoseItResumed), runID)
		return err
	})
}

// DeleteConnectorState forgets a stream's cursor, so the next run reads the
// source from the start again, also when a run in progress holds one aside.
// It is not an error to delete a cursor that is not there.
func (s sqlStore) DeleteConnectorState(pipelineID, nodeID, stream string) error {
	return s.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(rewritePlaceholders(s.dialect, `DELETE FROM plugin_connector_state_pending WHERE pipeline_id = ? AND node_id = ? AND stream = ?`), pipelineID, nodeID, stream); err != nil {
			return err
		}
		_, err := tx.Exec(rewritePlaceholders(s.dialect, `DELETE FROM plugin_connector_state WHERE pipeline_id = ? AND node_id = ? AND stream = ?`), pipelineID, nodeID, stream)
		return err
	})
}
