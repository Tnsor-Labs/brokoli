package store

import "database/sql"

// plugin_connector_state holds the incremental-sync cursor a plugin source
// node returned on its last successful run, so the next run of the same
// (pipeline, node, stream) resumes instead of reading the source from the
// start. The cursor is the plugin's opaque MsgState value, stored as JSON.
//
// config_hash is a fingerprint of the node's config at the time the cursor
// was stored. A run whose config hash differs ignores the stored cursor and
// reads from the start, so a config change that could invalidate the cursor
// (a different connection, filter, or stream shape) is safe by default: the
// worst case is a full re-read, never a wrong resume.
//
// Keyed by (pipeline, node, stream) so it outlives any one run, and a node
// that reads more than one stream keeps a cursor per stream.
//
// SQLite migration 8, Postgres migration 7. The baseline is frozen (see
// TestBaselineIsFrozen), so the table arrives as its own step rather than
// being added to the baseline schema. The column types differ per dialect,
// so each store has its own statement.

const sqlitePluginConnectorState = `CREATE TABLE IF NOT EXISTS plugin_connector_state (
	pipeline_id TEXT NOT NULL,
	node_id TEXT NOT NULL,
	stream TEXT NOT NULL,
	state TEXT NOT NULL,
	config_hash TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (pipeline_id, node_id, stream))`

const postgresPluginConnectorState = `CREATE TABLE IF NOT EXISTS plugin_connector_state (
	pipeline_id TEXT NOT NULL,
	node_id TEXT NOT NULL,
	stream TEXT NOT NULL,
	state TEXT NOT NULL,
	config_hash TEXT NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (pipeline_id, node_id, stream))`

func addPluginConnectorStateSQLite(tx *sql.Tx) error {
	_, err := tx.Exec(sqlitePluginConnectorState)
	return err
}

func addPluginConnectorStatePostgres(tx *sql.Tx) error {
	_, err := tx.Exec(postgresPluginConnectorState)
	return err
}
