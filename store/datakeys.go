package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Tnsor-Labs/brokoli/crypto"
)

// Data keys (ADR-051): wrapped data-encryption keys for envelope encryption.
//
// Each row is a DEK sealed by the key-encryption key a KeyProvider custodies;
// the plaintext DEK is never stored. A field blob carries the id of the DEK
// that sealed it, so a key can be rotated and old blobs still read. One active
// key per tenant is enforced by a partial unique index, so two processes
// provisioning a tenant's first key converge on one winner.
//
// Both built-in stores implement crypto.DataKeyStore; cmd/serve type-asserts
// it to attach a DEKManager. A store without it stays in the legacy
// single-key format.

// addDataKeysSQLite creates the data_keys table on SQLite (migration).
func addDataKeysSQLite(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS data_keys (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		tenant TEXT NOT NULL DEFAULT 'default',
		wrapped_dek BLOB NOT NULL,
		kek_id TEXT NOT NULL,
		state TEXT NOT NULL DEFAULT 'active',
		created_at TEXT NOT NULL,
		rotated_at TEXT)`); err != nil {
		return fmt.Errorf("create data_keys: %w", err)
	}
	if _, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_data_keys_active
		ON data_keys(tenant) WHERE state = 'active'`); err != nil {
		return fmt.Errorf("index data_keys: %w", err)
	}
	return nil
}

// addDataKeysPostgres creates the data_keys table on Postgres (migration).
func addDataKeysPostgres(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS data_keys (
		id BIGSERIAL PRIMARY KEY,
		tenant TEXT NOT NULL DEFAULT 'default',
		wrapped_dek BYTEA NOT NULL,
		kek_id TEXT NOT NULL,
		state TEXT NOT NULL DEFAULT 'active',
		created_at TIMESTAMPTZ NOT NULL,
		rotated_at TIMESTAMPTZ)`); err != nil {
		return fmt.Errorf("create data_keys: %w", err)
	}
	if _, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_data_keys_active
		ON data_keys(tenant) WHERE state = 'active'`); err != nil {
		return fmt.Errorf("index data_keys: %w", err)
	}
	return nil
}

type dataKeySQL struct {
	db *sql.DB
	pg bool
}

func (q dataKeySQL) ph(n int) string {
	if q.pg {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

func (q dataKeySQL) timeArg(t time.Time) interface{} {
	if q.pg {
		return t.UTC()
	}
	return formatTime(t)
}

const dataKeyColumns = `id, tenant, wrapped_dek, kek_id, state`

func (q dataKeySQL) scan(row interface{ Scan(...interface{}) error }) (crypto.DataKey, error) {
	var dk crypto.DataKey
	var id int64
	if err := row.Scan(&id, &dk.Tenant, &dk.WrappedDEK, &dk.KEKID, &dk.State); err != nil {
		return crypto.DataKey{}, err
	}
	dk.ID = uint32(id)
	return dk, nil
}

func (q dataKeySQL) active(ctx context.Context, tenant string) (crypto.DataKey, bool, error) {
	row := q.db.QueryRowContext(ctx,
		`SELECT `+dataKeyColumns+` FROM data_keys WHERE tenant = `+q.ph(1)+` AND state = 'active'`, tenant)
	dk, err := q.scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return crypto.DataKey{}, false, nil
	}
	if err != nil {
		return crypto.DataKey{}, false, err
	}
	return dk, true, nil
}

func (q dataKeySQL) byID(ctx context.Context, id uint32) (crypto.DataKey, error) {
	row := q.db.QueryRowContext(ctx,
		`SELECT `+dataKeyColumns+` FROM data_keys WHERE id = `+q.ph(1), id)
	dk, err := q.scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return crypto.DataKey{}, fmt.Errorf("data key %d not found", id)
	}
	return dk, err
}

func (q dataKeySQL) insert(ctx context.Context, dk crypto.DataKey) (uint32, error) {
	now := q.timeArg(time.Now())
	if q.pg {
		var id int64
		err := q.db.QueryRowContext(ctx,
			`INSERT INTO data_keys (tenant, wrapped_dek, kek_id, state, created_at)
			 VALUES ($1, $2, $3, $4, $5) RETURNING id`,
			dk.Tenant, dk.WrappedDEK, dk.KEKID, dk.State, now).Scan(&id)
		if err != nil {
			return 0, err
		}
		return uint32(id), nil
	}
	res, err := q.db.ExecContext(ctx,
		`INSERT INTO data_keys (tenant, wrapped_dek, kek_id, state, created_at)
		 VALUES (?, ?, ?, ?, ?)`,
		dk.Tenant, dk.WrappedDEK, dk.KEKID, dk.State, now)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return uint32(id), nil
}

func (s *SQLiteStore) dataKeys() dataKeySQL { return dataKeySQL{db: s.db} }

func (s *SQLiteStore) ActiveDataKey(ctx context.Context, tenant string) (crypto.DataKey, bool, error) {
	return s.dataKeys().active(ctx, tenant)
}
func (s *SQLiteStore) DataKeyByID(ctx context.Context, id uint32) (crypto.DataKey, error) {
	return s.dataKeys().byID(ctx, id)
}
func (s *SQLiteStore) InsertDataKey(ctx context.Context, dk crypto.DataKey) (uint32, error) {
	return s.dataKeys().insert(ctx, dk)
}

func (s *PostgresStore) dataKeys() dataKeySQL { return dataKeySQL{db: s.db, pg: true} }

func (s *PostgresStore) ActiveDataKey(ctx context.Context, tenant string) (crypto.DataKey, bool, error) {
	return s.dataKeys().active(ctx, tenant)
}
func (s *PostgresStore) DataKeyByID(ctx context.Context, id uint32) (crypto.DataKey, error) {
	return s.dataKeys().byID(ctx, id)
}
func (s *PostgresStore) InsertDataKey(ctx context.Context, dk crypto.DataKey) (uint32, error) {
	return s.dataKeys().insert(ctx, dk)
}

var (
	_ crypto.DataKeyStore = (*SQLiteStore)(nil)
	_ crypto.DataKeyStore = (*PostgresStore)(nil)
)
