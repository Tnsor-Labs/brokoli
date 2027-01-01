package api

import (
	"database/sql"
	"fmt"

	"github.com/Tnsor-Labs/brokoli/store"
)

// createTables runs create, which makes tables and indexes that may be there
// already. Every process does so when it starts. On Postgres they take turns
// under the store's migration lock, because CREATE ... IF NOT EXISTS fails on
// Postgres's own catalog when two run at once (store.WithMigrationLock).
func createTables(db *sql.DB, dialect string, create func() error) error {
	if dialect == "postgres" {
		return store.WithMigrationLock(db, create)
	}
	return create()
}

// EnsureTables creates the tables this package keeps in the server's
// database, for a command that works on one without starting a server.
func EnsureTables(db *sql.DB) error {
	for _, create := range []func() error{
		func() error { _, err := NewUserStore(db); return err },
		func() error { _, err := NewChangeRequestStore(db); return err },
		func() error { _, err := NewMessageStore(db); return err },
		// Without a key a trigger cannot be made, which nobody does here.
		func() error { _, err := NewTriggerStore(db, nil); return err },
		func() error { _, err := NewGeneratorStore(db); return err },
	} {
		if err := create(); err != nil {
			return fmt.Errorf("create the server's tables: %w", err)
		}
	}
	return nil
}
