package store

import (
	"database/sql"
	"time"
)

// ConnectionSlotStore is an optional store capability (type-assert): count
// who is using a connection across every server that shares the store.
// Without it, a connection's max_concurrent holds per process.
type ConnectionSlotStore interface {
	// ClaimConnectionSlot gives holder a slot in pool unless limit others
	// hold one. inUse is how many hold one afterwards, holder included.
	// The slot is free again after lease unless it is renewed.
	ClaimConnectionSlot(pool, holder string, limit int, lease time.Duration) (claimed bool, inUse int, err error)
	// RenewConnectionSlot extends holder's slot. A slot whose lease ended
	// is taken back, even over the limit: the holder is still using the
	// connection, and a count that leaves it out would let in one more.
	RenewConnectionSlot(pool, holder string, lease time.Duration) error
	// ReleaseConnectionSlot frees holder's slot. One that is already gone
	// is not an error.
	ReleaseConnectionSlot(pool, holder string) error
}

var (
	_ ConnectionSlotStore = (*SQLiteStore)(nil)
	_ ConnectionSlotStore = (*PostgresStore)(nil)
)

// ClaimConnectionSlot drops the pool's ended leases, counts what is left and
// adds holder if there is room. No other claim on the pool runs meanwhile:
// the transaction starts with a write, and SQLite has one writer at a time.
// On PostgreSQL it takes a lock on the pool's name first. Without it two
// servers could both count one free slot and both take it.
func (s sqlStore) ClaimConnectionSlot(pool, holder string, limit int, lease time.Duration) (claimed bool, inUse int, err error) {
	err = s.WithTx(func(tx *sql.Tx) error {
		if s.dialect == "postgres" {
			if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('connection_slots/' || $1, 0))`, pool); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(rewritePlaceholders(s.dialect, `DELETE FROM connection_slots WHERE pool = ? AND lease_expires_ms <= `+s.nowMillis()), pool); err != nil {
			return err
		}
		if err := tx.QueryRow(rewritePlaceholders(s.dialect, `SELECT COUNT(*) FROM connection_slots WHERE pool = ?`), pool).Scan(&inUse); err != nil {
			return err
		}
		if inUse >= limit {
			return nil
		}
		if err := s.holdSlot(tx, pool, holder, lease); err != nil {
			return err
		}
		claimed, inUse = true, inUse+1
		return nil
	})
	if err != nil {
		return false, 0, err
	}
	return claimed, inUse, nil
}

func (s sqlStore) RenewConnectionSlot(pool, holder string, lease time.Duration) error {
	return s.holdSlot(s.db, pool, holder, lease)
}

func (s sqlStore) ReleaseConnectionSlot(pool, holder string) error {
	_, err := s.exec(`DELETE FROM connection_slots WHERE pool = ? AND holder = ?`, pool, holder)
	return err
}

// holdSlot writes holder's row with a lease that starts now.
func (s sqlStore) holdSlot(db execer, pool, holder string, lease time.Duration) error {
	_, err := db.Exec(rewritePlaceholders(s.dialect, `INSERT INTO connection_slots (pool, holder, lease_expires_ms) VALUES (?, ?, `+s.nowMillis()+` + ?)
		ON CONFLICT (pool, holder) DO UPDATE SET lease_expires_ms = excluded.lease_expires_ms`), pool, holder, lease.Milliseconds())
	return err
}

// nowMillis reads the database's clock, in milliseconds. On Postgres it is
// clock_timestamp and not now(), which is when the transaction began and can
// be before a long wait for the pool's lock.
func (s sqlStore) nowMillis() string {
	if s.dialect == "postgres" {
		return `(EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::bigint`
	}
	return `CAST(unixepoch('subsec') * 1000 AS INTEGER)`
}
