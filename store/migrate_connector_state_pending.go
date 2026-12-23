package store

import "database/sql"

// plugin_connector_state_pending holds a cursor from when a source finishes
// until its run succeeds, which is when it moves to plugin_connector_state.
// It is a table and not memory because a run can outlive the process: parked
// on a wait, recovered after a crash, or resumed as another run.
//
// One row per stream: a later run's cursor replaces one whose run has not
// succeeded. So resuming an old run cannot move back what later runs have
// moved on, and runs that never succeed leave nothing to clean up.
const pluginConnectorStatePending = `CREATE TABLE IF NOT EXISTS plugin_connector_state_pending (
	pipeline_id TEXT NOT NULL,
	node_id TEXT NOT NULL,
	stream TEXT NOT NULL,
	run_id TEXT NOT NULL,
	state TEXT NOT NULL,
	config_hash TEXT NOT NULL,
	PRIMARY KEY (pipeline_id, node_id, stream))`

func addPluginConnectorStatePending(tx *sql.Tx) error {
	_, err := tx.Exec(pluginConnectorStatePending)
	return err
}
