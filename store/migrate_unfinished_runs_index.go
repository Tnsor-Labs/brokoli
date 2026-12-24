package store

import "database/sql"

// unfinishedRunsIndex holds only the runs that nonTerminalRunStatusFilter
// selects, so it stays as small as what is running now. Recovery looks for
// them every 20 seconds, and with no index on the status it read the whole
// run history each time: 130 ms with 300,000 finished runs.
//
// Its condition is written out because a migration that has run cannot
// follow the constant. Both databases use a partial index only for a query
// that repeats its condition, so a change to the filter needs a new index;
// TestTheRecoverySweepReadsOnlyUnfinishedRuns fails without one.
const unfinishedRunsIndex = `CREATE INDEX IF NOT EXISTS idx_runs_unfinished ON runs (id)
	WHERE status NOT IN ('success','failed','cancelled','blocked','waiting')`

// addUnfinishedRunsIndex is SQLite migration 12 and Postgres migration 11.
func addUnfinishedRunsIndex(tx *sql.Tx) error {
	_, err := tx.Exec(unfinishedRunsIndex)
	return err
}
