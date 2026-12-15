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

// SetConnectorState stores (or replaces) the cursor and config hash for
// (pipeline, node, stream).
func (s *SQLiteStore) SetConnectorState(pipelineID, nodeID, stream, state, configHash string) error {
	_, err := s.db.Exec(
		`INSERT INTO plugin_connector_state (pipeline_id, node_id, stream, state, config_hash, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(pipeline_id, node_id, stream)
		 DO UPDATE SET state = excluded.state, config_hash = excluded.config_hash, updated_at = excluded.updated_at`,
		pipelineID, nodeID, stream, state, configHash, formatTime(time.Now().UTC()),
	)
	return err
}

// DeleteConnectorState forgets a stream's cursor, so the next run reads the
// source from the start again. It is not an error to delete a cursor that is
// not there.
func (s *SQLiteStore) DeleteConnectorState(pipelineID, nodeID, stream string) error {
	_, err := s.db.Exec(
		`DELETE FROM plugin_connector_state WHERE pipeline_id = ? AND node_id = ? AND stream = ?`,
		pipelineID, nodeID, stream,
	)
	return err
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

// SetConnectorState stores (or replaces) the cursor and config hash for
// (pipeline, node, stream).
func (s *PostgresStore) SetConnectorState(pipelineID, nodeID, stream, state, configHash string) error {
	_, err := s.db.Exec(
		`INSERT INTO plugin_connector_state (pipeline_id, node_id, stream, state, config_hash, updated_at)
		 VALUES ($1, $2, $3, $4, $5, NOW())
		 ON CONFLICT (pipeline_id, node_id, stream)
		 DO UPDATE SET state = EXCLUDED.state, config_hash = EXCLUDED.config_hash, updated_at = NOW()`,
		pipelineID, nodeID, stream, state, configHash,
	)
	return err
}

// DeleteConnectorState forgets a stream's cursor, so the next run reads the
// source from the start again. It is not an error to delete a cursor that is
// not there.
func (s *PostgresStore) DeleteConnectorState(pipelineID, nodeID, stream string) error {
	_, err := s.db.Exec(
		`DELETE FROM plugin_connector_state WHERE pipeline_id = $1 AND node_id = $2 AND stream = $3`,
		pipelineID, nodeID, stream,
	)
	return err
}
