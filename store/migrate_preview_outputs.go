package store

import "database/sql"

// addPreviewOutputsPostgres gives a stored preview the name of its output and
// the previews of the step's other outputs. Only a step that names its outputs
// has them.
func addPreviewOutputsPostgres(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE node_previews
		ADD COLUMN IF NOT EXISTS output_name TEXT NOT NULL DEFAULT '',
		ADD COLUMN IF NOT EXISTS more_outputs JSONB NOT NULL DEFAULT '[]'`)
	return err
}

func addPreviewOutputsSQLite(tx *sql.Tx) error {
	if err := addSQLiteColumn(tx, "node_previews", "output_name", `TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	return addSQLiteColumn(tx, "node_previews", "more_outputs", `TEXT NOT NULL DEFAULT '[]'`)
}
