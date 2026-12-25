package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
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

const dataKeyColumns = `id, tenant, wrapped_dek, kek_id, state`

// uint32ID narrows a database row id to the uint32 the envelope key-id field
// carries (ADR-051). The on-disk blob references a DEK by a 4-byte id, so the
// id space is 2^32. An id past that means the deployment has outrun the format;
// that must fail loudly, never silently truncate and point a blob at the wrong
// key.
func uint32ID(id int64) (uint32, error) {
	if id < 0 || id > math.MaxUint32 {
		return 0, fmt.Errorf("data key id %d outside the uint32 key-id space (ADR-051)", id)
	}
	return uint32(id), nil // #nosec G115 -- guarded immediately above: id is in [0, math.MaxUint32].
}

func scanDataKey(row scanner) (*crypto.DataKey, error) {
	var dk crypto.DataKey
	var id int64
	err := row.Scan(&id, &dk.Tenant, &dk.WrappedDEK, &dk.KEKID, &dk.State)
	if err == nil {
		dk.ID, err = uint32ID(id)
	}
	return &dk, err
}

func (s sqlStore) dataKey(ctx context.Context, where string, arg any) (crypto.DataKey, error) {
	dk, err := scanDataKey(s.db.QueryRowContext(ctx, rewritePlaceholders(s.dialect, `SELECT `+dataKeyColumns+` FROM data_keys WHERE `+where), arg))
	if err != nil {
		return crypto.DataKey{}, err
	}
	return *dk, nil
}

func (s sqlStore) ActiveDataKey(ctx context.Context, tenant string) (crypto.DataKey, bool, error) {
	dk, err := s.dataKey(ctx, `tenant = ? AND state = 'active'`, tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return dk, false, nil
	}
	return dk, err == nil, err
}

func (s sqlStore) DataKeyByID(ctx context.Context, id uint32) (crypto.DataKey, error) {
	dk, err := s.dataKey(ctx, `id = ?`, int64(id))
	if errors.Is(err, sql.ErrNoRows) {
		return dk, fmt.Errorf("data key %d not found", id)
	}
	return dk, err
}

func (s sqlStore) InsertDataKey(ctx context.Context, dk crypto.DataKey) (uint32, error) {
	var id int64
	if err := s.db.QueryRowContext(ctx, rewritePlaceholders(s.dialect,
		`INSERT INTO data_keys (tenant, wrapped_dek, kek_id, state, created_at) VALUES (?, ?, ?, ?, ?) RETURNING id`),
		dk.Tenant, dk.WrappedDEK, dk.KEKID, dk.State, s.at(time.Now())).Scan(&id); err != nil {
		return 0, err
	}
	return uint32ID(id)
}

func (s sqlStore) ListDataKeys(ctx context.Context) ([]crypto.DataKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+dataKeyColumns+` FROM data_keys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // rows.Err has what went wrong
	var out []crypto.DataKey
	for rows.Next() {
		dk, err := scanDataKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *dk)
	}
	return out, rows.Err()
}

func (s sqlStore) UpdateDataKeyWrapping(ctx context.Context, id uint32, wrapped []byte, kekID string) error {
	_, err := s.db.ExecContext(ctx, rewritePlaceholders(s.dialect,
		`UPDATE data_keys SET wrapped_dek = ?, kek_id = ?, rotated_at = ? WHERE id = ?`), wrapped, kekID, s.at(time.Now()), int64(id))
	return err
}
