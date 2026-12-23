package store

import (
	"database/sql"
	"strconv"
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

// slotSQL is what the two databases share.
type slotSQL struct{ pg bool }

func (q slotSQL) ph(n int) string {
	if q.pg {
		return "$" + strconv.Itoa(n)
	}
	return "?"
}

// now reads the database's clock, in milliseconds. On Postgres it is
// clock_timestamp and not now(), which is when the transaction began and can
// be before a long wait for the pool's lock.
func (q slotSQL) now() string {
	if q.pg {
		return `(EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::bigint`
	}
	return `CAST(unixepoch('subsec') * 1000 AS INTEGER)`
}

// claim drops the pool's ended leases, counts what is left and adds holder
// if there is room. The caller keeps other claims on the pool out meanwhile.
func (q slotSQL) claim(tx *sql.Tx, pool, holder string, limit int, lease time.Duration) (claimed bool, inUse int, err error) {
	if _, err := tx.Exec(`DELETE FROM connection_slots WHERE pool = `+q.ph(1)+` AND lease_expires_ms <= `+q.now(), pool); err != nil { // #nosec G202 -- the concatenated parts are constants and placeholders; the pool is a bound argument
		return false, 0, err
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM connection_slots WHERE pool = `+q.ph(1), pool).Scan(&inUse); err != nil { // #nosec G202 -- the concatenated parts are constants and placeholders; the pool is a bound argument
		return false, 0, err
	}
	if inUse >= limit {
		return false, inUse, nil
	}
	if err := q.hold(tx, pool, holder, lease); err != nil {
		return false, 0, err
	}
	return true, inUse + 1, nil
}

// hold writes holder's row with a lease that starts now.
func (q slotSQL) hold(db sqlExecer, pool, holder string, lease time.Duration) error {
	_, err := db.Exec(`INSERT INTO connection_slots (pool, holder, lease_expires_ms)
		VALUES (`+q.ph(1)+`, `+q.ph(2)+`, `+q.now()+` + `+q.ph(3)+`)
		ON CONFLICT (pool, holder) DO UPDATE SET lease_expires_ms = excluded.lease_expires_ms`,
		pool, holder, lease.Milliseconds())
	return err
}

// ClaimConnectionSlot is one transaction that starts with a write, so SQLite
// runs claims one at a time.
func (s *SQLiteStore) ClaimConnectionSlot(pool, holder string, limit int, lease time.Duration) (claimed bool, inUse int, err error) {
	err = s.WithTx(func(tx *sql.Tx) error {
		claimed, inUse, err = slotSQL{}.claim(tx, pool, holder, limit, lease)
		return err
	})
	return claimed && err == nil, inUse, err
}

func (s *SQLiteStore) RenewConnectionSlot(pool, holder string, lease time.Duration) error {
	return slotSQL{}.hold(s.db, pool, holder, lease)
}

func (s *SQLiteStore) ReleaseConnectionSlot(pool, holder string) error {
	_, err := s.db.Exec(`DELETE FROM connection_slots WHERE pool = ? AND holder = ?`, pool, holder)
	return err
}

// ClaimConnectionSlot takes a lock on the pool's name first. Without it two
// servers could both count one free slot and both take it.
func (s *PostgresStore) ClaimConnectionSlot(pool, holder string, limit int, lease time.Duration) (claimed bool, inUse int, err error) {
	err = s.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('connection_slots/' || $1, 0))`, pool); err != nil {
			return err
		}
		claimed, inUse, err = slotSQL{pg: true}.claim(tx, pool, holder, limit, lease)
		return err
	})
	return claimed && err == nil, inUse, err
}

func (s *PostgresStore) RenewConnectionSlot(pool, holder string, lease time.Duration) error {
	return slotSQL{pg: true}.hold(s.db, pool, holder, lease)
}

func (s *PostgresStore) ReleaseConnectionSlot(pool, holder string) error {
	_, err := s.db.Exec(`DELETE FROM connection_slots WHERE pool = $1 AND holder = $2`, pool, holder)
	return err
}
