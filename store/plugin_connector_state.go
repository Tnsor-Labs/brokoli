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
func (s *SQLiteStore) GetConnectorState(pipelineID, nodeID, stream string) (state, configHash string, ok bool, err error) {
	err = s.db.QueryRow(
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
func (s *SQLiteStore) StageConnectorState(runID, pipelineID, nodeID, stream, state, configHash string) error {
	_, err := s.db.Exec(
		`INSERT INTO plugin_connector_state_pending (pipeline_id, node_id, stream, run_id, state, config_hash)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT (pipeline_id, node_id, stream)
		 DO UPDATE SET run_id = EXCLUDED.run_id, state = EXCLUDED.state, config_hash = EXCLUDED.config_hash`,
		pipelineID, nodeID, stream, runID, state, configHash,
	)
	return err
}

// CommitConnectorState applies the cursors a run put aside, now that it has
// succeeded.
func (s *SQLiteStore) CommitConnectorState(runID string) error {
	return s.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			`INSERT INTO plugin_connector_state (pipeline_id, node_id, stream, state, config_hash, updated_at)
			 SELECT pipeline_id, node_id, stream, state, config_hash, ?
			 FROM plugin_connector_state_pending WHERE run_id = ?
			 ON CONFLICT (pipeline_id, node_id, stream)
			 DO UPDATE SET state = EXCLUDED.state, config_hash = EXCLUDED.config_hash, updated_at = EXCLUDED.updated_at`,
			formatTime(time.Now().UTC()), runID,
		); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM plugin_connector_state_pending WHERE run_id = ?`, runID)
		return err
	})
}

// DeleteConnectorState forgets a stream's cursor, so the next run reads the
// source from the start again, also when a run in progress holds one aside.
// It is not an error to delete a cursor that is not there.
func (s *SQLiteStore) DeleteConnectorState(pipelineID, nodeID, stream string) error {
	return s.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM plugin_connector_state_pending WHERE pipeline_id = ? AND node_id = ? AND stream = ?`, pipelineID, nodeID, stream); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM plugin_connector_state WHERE pipeline_id = ? AND node_id = ? AND stream = ?`, pipelineID, nodeID, stream)
		return err
	})
}

// GetConnectorState returns the stored cursor JSON and the config hash it
// was stored under for (pipeline, node, stream), and whether one exists.
func (s *PostgresStore) GetConnectorState(pipelineID, nodeID, stream string) (state, configHash string, ok bool, err error) {
	err = s.db.QueryRow(
		`SELECT state, config_hash FROM plugin_connector_state WHERE pipeline_id = $1 AND node_id = $2 AND stream = $3`,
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
func (s *PostgresStore) StageConnectorState(runID, pipelineID, nodeID, stream, state, configHash string) error {
	_, err := s.db.Exec(
		`INSERT INTO plugin_connector_state_pending (pipeline_id, node_id, stream, run_id, state, config_hash)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT (pipeline_id, node_id, stream)
		 DO UPDATE SET run_id = EXCLUDED.run_id, state = EXCLUDED.state, config_hash = EXCLUDED.config_hash`,
		pipelineID, nodeID, stream, runID, state, configHash,
	)
	return err
}

// CommitConnectorState applies the cursors a run put aside, now that it has
// succeeded.
func (s *PostgresStore) CommitConnectorState(runID string) error {
	return s.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			`INSERT INTO plugin_connector_state (pipeline_id, node_id, stream, state, config_hash, updated_at)
			 SELECT pipeline_id, node_id, stream, state, config_hash, NOW()
			 FROM plugin_connector_state_pending WHERE run_id = $1
			 ON CONFLICT (pipeline_id, node_id, stream)
			 DO UPDATE SET state = EXCLUDED.state, config_hash = EXCLUDED.config_hash, updated_at = EXCLUDED.updated_at`,
			runID,
		); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM plugin_connector_state_pending WHERE run_id = $1`, runID)
		return err
	})
}

// DeleteConnectorState forgets a stream's cursor, so the next run reads the
// source from the start again, also when a run in progress holds one aside.
// It is not an error to delete a cursor that is not there.
func (s *PostgresStore) DeleteConnectorState(pipelineID, nodeID, stream string) error {
	return s.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM plugin_connector_state_pending WHERE pipeline_id = $1 AND node_id = $2 AND stream = $3`, pipelineID, nodeID, stream); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM plugin_connector_state WHERE pipeline_id = $1 AND node_id = $2 AND stream = $3`, pipelineID, nodeID, stream)
		return err
	})
}
