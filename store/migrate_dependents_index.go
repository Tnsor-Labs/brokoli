package store

import "database/sql"

// dependentPipelines selects the pipelines that wait for another one. Both
// databases use a partial index only for a query that repeats its condition, so
// a change here needs a new index;
// TestTheDependentsAreReadFromTheirIndex fails without one.
const dependentPipelines = `(depends_on NOT IN ('[]','null') OR dependency_rules NOT IN ('[]','null'))`

// addDependentsIndex is SQLite migration 16 and Postgres migration 15. Every
// run that ends asks which pipelines it starts, and read all of them for it.
func addDependentsIndex(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_pipelines_dependents ON pipelines (id) WHERE ` +
		`(depends_on NOT IN ('[]','null') OR dependency_rules NOT IN ('[]','null'))`)
	return err
}
