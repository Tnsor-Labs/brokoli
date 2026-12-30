package store

import "database/sql"

// addRunTurns is SQLite migration 14 and Postgres migration 13: whether the
// runs of a pipeline may overlap, and which run another one stood behind.
// Which runs of a pipeline have not ended is answered from
// idx_runs_pipeline_status.
var runTurnColumns = []struct{ table, column string }{
	{"pipelines", "overlap"},
	{"runs", "blocked_by_run_id"},
}

func addRunTurnsPostgres(tx *sql.Tx) error {
	for _, c := range runTurnColumns {
		if _, err := tx.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN IF NOT EXISTS ` + c.column + ` TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

func addRunTurnsSQLite(tx *sql.Tx) error {
	for _, c := range runTurnColumns {
		var have bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM pragma_table_info(?) WHERE name = ?)`, c.table, c.column).Scan(&have); err != nil {
			return err
		}
		if have {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.column + ` TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}
