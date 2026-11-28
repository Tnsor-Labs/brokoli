package store

import "database/sql"

// parent_run_id and parent_node_id link a child run to the `call` node that
// started it (ADR-050 phase 3, #969): the parent run and the node id. The
// index serves the parent's resume lookup (by run and node) and the cancel
// cascade (by run).
//
// This is SQLite migration 6 and Postgres migration 5. The baseline is
// frozen (see TestBaselineIsFrozen), so the columns arrive as their own step
// rather than being added to the baseline schema.
//
// Both steps are idempotent, as every migration must be (TestMigration-
// IsIdempotent): Postgres uses ADD COLUMN IF NOT EXISTS; SQLite has no such
// clause, so the step checks each column first and adds only what is missing.

func addRunParentLinkageSQLite(tx *sql.Tx) error {
	have, err := sqliteRunColumns(tx)
	if err != nil {
		return err
	}
	if !have["parent_run_id"] {
		if _, err := tx.Exec(`ALTER TABLE runs ADD COLUMN parent_run_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !have["parent_node_id"] {
		if _, err := tx.Exec(`ALTER TABLE runs ADD COLUMN parent_node_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`CREATE INDEX IF NOT EXISTS idx_runs_parent ON runs(parent_run_id, parent_node_id) WHERE parent_run_id != ''`)
	return err
}

// sqliteRunColumns returns the set of columns the runs table has.
func sqliteRunColumns(tx *sql.Tx) (map[string]bool, error) {
	rows, err := tx.Query("PRAGMA table_info(runs)")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var (
			cid        int
			name       string
			ctype      string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &defaultVal, &pk); err != nil {
			return nil, err
		}
		have[name] = true
	}
	return have, rows.Err()
}

func addRunParentLinkagePostgres(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE runs ADD COLUMN IF NOT EXISTS parent_run_id TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE runs ADD COLUMN IF NOT EXISTS parent_node_id TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	_, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_runs_parent ON runs(parent_run_id, parent_node_id) WHERE parent_run_id != ''`)
	return err
}
