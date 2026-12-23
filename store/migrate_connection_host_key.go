package store

import (
	"database/sql"
	"fmt"
)

// host_key and insecure_skip_host_key_check are what an SFTP connection
// checks its server against (#651). They were kept in the encrypted extra
// settings, where nobody could read the key back.
//
// This is SQLite migration 10 and Postgres migration 9. Existing connections
// keep their values in the extra settings, which a migration cannot decrypt;
// engine.SFTPConfig still reads them there.

func addConnectionHostKeySQLite(tx *sql.Tx) error {
	if err := addSQLiteColumn(tx, "connections", "host_key", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	return addSQLiteColumn(tx, "connections", "insecure_skip_host_key_check", "INTEGER NOT NULL DEFAULT 0")
}

func addConnectionHostKeyPostgres(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE connections
		ADD COLUMN IF NOT EXISTS host_key TEXT NOT NULL DEFAULT '',
		ADD COLUMN IF NOT EXISTS insecure_skip_host_key_check BOOLEAN NOT NULL DEFAULT FALSE`)
	return err
}

// addSQLiteColumn adds a column unless the table has it, since SQLite has no
// ADD COLUMN IF NOT EXISTS and every migration must be safe to run twice.
func addSQLiteColumn(tx *sql.Tx, table, column, definition string) error {
	var have bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM pragma_table_info(?) WHERE name = ?)`, table, column).Scan(&have); err != nil {
		return err
	}
	if have {
		return nil
	}
	_, err := tx.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, definition))
	return err
}
