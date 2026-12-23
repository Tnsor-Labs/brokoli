package store

import (
	"database/sql"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// connectionColumns are the columns scanConnection reads, in its order.
const connectionColumns = `id, conn_id, type, description, host, port, schema_name, login, password_enc, extra_enc, password_ref, extra_ref, created_at, updated_at, max_concurrent, workspace_id, driver_identity, host_key, insecure_skip_host_key_check`

// scanConnection reads one row of connectionColumns, from either database.
func scanConnection(scan func(...any) error) (*models.Connection, error) {
	var c models.Connection
	var createdAt, updatedAt any
	var driverIdentity string
	if err := scan(&c.ID, &c.ConnID, &c.Type, &c.Description, &c.Host, &c.Port, &c.Schema, &c.Login,
		&c.Password, &c.Extra, &c.PasswordRef, &c.ExtraRef, &createdAt, &updatedAt, &c.MaxConcurrent,
		&c.WorkspaceID, &driverIdentity, &c.HostKey, &c.SkipHostKeyCheck); err != nil {
		return nil, err
	}
	c.CreatedAt, c.UpdatedAt = connectionTime(createdAt), connectionTime(updatedAt)
	if err := setConnectionDriverIdentity(&c, driverIdentity); err != nil {
		return nil, err
	}
	return &c, nil
}

// scanConnections reads and closes rows of connectionColumns.
func scanConnections(rows *sql.Rows) ([]models.Connection, error) {
	defer rows.Close() //nolint:errcheck
	var conns []models.Connection
	for rows.Next() {
		c, err := scanConnection(rows.Scan)
		if err != nil {
			return nil, err
		}
		conns = append(conns, *c)
	}
	return conns, rows.Err()
}

// connectionTime reads a timestamp as Postgres returns it, a time, or as
// SQLite stores it, text. Text that does not parse reads as no time.
func connectionTime(v any) time.Time {
	switch v := v.(type) {
	case time.Time:
		return v
	case string:
		t, _ := parseTime(v)
		return t
	}
	return time.Time{}
}
