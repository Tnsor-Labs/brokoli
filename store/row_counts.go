package store

import (
	"database/sql"
	"math"
)

// Row counts were made 32-bit columns on PostgreSQL. Changing the type of
// such a column rewrites its table under a lock, and fails the prepared
// queries of a server of the version before that is still running (#1223).
// So a count that does not fit goes to a second column, called as the first
// with _64 behind it, and the first then holds the largest number it can.
// The second one counts only then: a server of the version before writes the
// first alone, and leaves what was in the second.

// addRowCounts64Postgres is a migration.
func addRowCounts64Postgres(tx *sql.Tx) error {
	_, err := tx.Exec(`
		ALTER TABLE node_runs ADD COLUMN IF NOT EXISTS row_count_64 BIGINT;
		ALTER TABLE expansion_instances ADD COLUMN IF NOT EXISTS row_count_64 BIGINT;
		ALTER TABLE physical_instances ADD COLUMN IF NOT EXISTS row_count_64 BIGINT;
		ALTER TABLE node_previews ADD COLUMN IF NOT EXISTS total_rows_64 BIGINT`)
	return err
}

// addRowCounts64SQLite is the same migration for SQLite. Its integers have
// 64 bits, and it has the columns so that both databases have one schema.
func addRowCounts64SQLite(tx *sql.Tx) error {
	for _, c := range [][2]string{
		{"node_runs", "row_count_64"}, {"expansion_instances", "row_count_64"},
		{"physical_instances", "row_count_64"}, {"node_previews", "total_rows_64"},
	} {
		if err := addSQLiteColumn(tx, c[0], c[1], "INTEGER"); err != nil {
			return err
		}
	}
	return nil
}

// count32 is what the first column holds of a count, and count64 the second.
func count32[T int | int64](n T) T { return min(n, math.MaxInt32) }

func count64[T int | int64](n T) sql.NullInt64 {
	return sql.NullInt64{Int64: int64(n), Valid: n > math.MaxInt32}
}

// dbCount64 reads the second column into a count that has just been read
// from the first.
type dbCount64 struct{ to *int }

func (d dbCount64) Scan(v any) error {
	var n sql.NullInt64
	err := n.Scan(v)
	if err == nil && n.Valid && *d.to == math.MaxInt32 {
		*d.to = int(n.Int64)
	}
	return err
}
