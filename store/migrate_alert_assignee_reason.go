package store

import "database/sql"

// addAlertAssigneeReason* are SQLite migration 17 and Postgres migration 16:
// why an alert was its assignee's from the start (AlertAssigner).
func addAlertAssigneeReasonSQLite(tx *sql.Tx) error {
	return addSQLiteColumn(tx, "alerts", "assignee_reason", "TEXT NOT NULL DEFAULT ''")
}

func addAlertAssigneeReasonPostgres(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE alerts ADD COLUMN IF NOT EXISTS assignee_reason TEXT NOT NULL DEFAULT ''`)
	return err
}
