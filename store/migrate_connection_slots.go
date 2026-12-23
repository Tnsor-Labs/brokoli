package store

import "database/sql"

// connection_slots holds one row per node execution using a connection that
// has max_concurrent set, so the limit covers every server on this database.
//
// A row counts until its lease ends. A process that dies stops renewing, and
// its slots free themselves. The time is in milliseconds, from the
// database's own clock on Postgres: servers whose clocks disagree must still
// agree on which leases have ended.
const connectionSlots = `CREATE TABLE IF NOT EXISTS connection_slots (
	pool TEXT NOT NULL,
	holder TEXT NOT NULL,
	lease_expires_ms BIGINT NOT NULL,
	PRIMARY KEY (pool, holder))`

func addConnectionSlots(tx *sql.Tx) error {
	_, err := tx.Exec(connectionSlots)
	return err
}
