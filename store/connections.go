package store

import (
	"github.com/Tnsor-Labs/brokoli/models"
)

// connectionColumns are the columns scanConnection reads, in its order.
const connectionColumns = `id, conn_id, type, description, host, port, schema_name, login, password_enc, extra_enc, password_ref, extra_ref, created_at, updated_at, max_concurrent, workspace_id, driver_identity, host_key, insecure_skip_host_key_check`

func scanConnection(row scanner) (*models.Connection, error) {
	var c models.Connection
	var driverIdentity string
	if err := row.Scan(&c.ID, &c.ConnID, &c.Type, &c.Description, &c.Host, &c.Port, &c.Schema, &c.Login,
		&c.Password, &c.Extra, &c.PasswordRef, &c.ExtraRef, dbTime{&c.CreatedAt}, dbTime{&c.UpdatedAt}, &c.MaxConcurrent,
		&c.WorkspaceID, &driverIdentity, &c.HostKey, &c.SkipHostKeyCheck); err != nil {
		return nil, err
	}
	if err := setConnectionDriverIdentity(&c, driverIdentity); err != nil {
		return nil, err
	}
	return &c, nil
}

// connectionSecretRefs are the references to a connection's password and
// extra. A secret given without one is encrypted text, which is also kept
// in the older column for a server that reads only that.
func connectionSecretRefs(c *models.Connection) (password, extra string) {
	password, extra = c.PasswordRef, c.ExtraRef
	if password == "" && c.Password != "" {
		password = "encrypted://" + c.Password
	}
	if extra == "" && c.Extra != "" {
		extra = "encrypted://" + c.Extra
	}
	return password, extra
}

func (s sqlStore) CreateConnection(c *models.Connection) error {
	passwordRef, extraRef := connectionSecretRefs(c)
	driverIdentity, err := connectionDriverIdentity(c)
	if err != nil {
		return err
	}
	_, err = s.exec(`INSERT INTO connections (`+connectionColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.ConnID, c.Type, c.Description, c.Host, c.Port, c.Schema, c.Login,
		c.Password, c.Extra, passwordRef, extraRef, s.at(c.CreatedAt), s.at(c.UpdatedAt), c.MaxConcurrent,
		workspaceOrDefault(c.WorkspaceID), driverIdentity, c.HostKey, c.SkipHostKeyCheck)
	return err
}

func (s sqlStore) GetConnection(connID string) (*models.Connection, error) {
	return scanConnection(s.queryRow(`SELECT `+connectionColumns+` FROM connections WHERE conn_id = ?`, connID))
}

// GetConnectionIn finds a connection by conn_id within one workspace, where
// conn_id is unique.
func (s sqlStore) GetConnectionIn(workspaceID, connID string) (*models.Connection, error) {
	return scanConnection(s.queryRow(`SELECT `+connectionColumns+` FROM connections WHERE workspace_id = ? AND conn_id = ?`, workspaceID, connID))
}

func (s sqlStore) ListConnections() ([]models.Connection, error) {
	return collect(s, scanConnection, `SELECT `+connectionColumns+` FROM connections ORDER BY conn_id`)
}

func (s sqlStore) ListConnectionsByWorkspace(workspaceID string) ([]models.Connection, error) {
	return collect(s, scanConnection, `SELECT `+connectionColumns+` FROM connections WHERE workspace_id = ? ORDER BY conn_id`, workspaceID)
}

func (s sqlStore) ListConnectionsByWorkspacePaged(workspaceID string, limit, offset int) ([]models.Connection, int, error) {
	total, err := s.CountConnections(workspaceID)
	if err != nil {
		return nil, 0, err
	}
	page, err := collect(s, scanConnection, `SELECT `+connectionColumns+` FROM connections WHERE workspace_id = ? ORDER BY conn_id LIMIT ? OFFSET ?`, workspaceID, limit, offset)
	return page, total, err
}

func (s sqlStore) CountConnections(workspaceID string) (int, error) {
	return s.count(`SELECT COUNT(*) FROM connections WHERE workspace_id = ?`, workspaceID)
}

// UpdateConnection finds the connection by conn_id within its workspace. One
// with no workspace set is a legacy caller, matched by conn_id alone.
func (s sqlStore) UpdateConnection(c *models.Connection) error {
	passwordRef, extraRef := connectionSecretRefs(c)
	driverIdentity, err := connectionDriverIdentity(c)
	if err != nil {
		return err
	}
	return s.change("connection", c.ConnID, `UPDATE connections SET type = ?, description = ?, host = ?, port = ?, schema_name = ?, login = ?,
		password_enc = ?, extra_enc = ?, password_ref = ?, extra_ref = ?, updated_at = ?, max_concurrent = ?,
		driver_identity = ?, host_key = ?, insecure_skip_host_key_check = ?
		WHERE conn_id = ? AND (? = '' OR workspace_id = ?)`,
		c.Type, c.Description, c.Host, c.Port, c.Schema, c.Login,
		c.Password, c.Extra, passwordRef, extraRef, s.at(c.UpdatedAt), c.MaxConcurrent,
		driverIdentity, c.HostKey, c.SkipHostKeyCheck, c.ConnID, c.WorkspaceID, c.WorkspaceID)
}

// DeleteConnectionIn removes one workspace's connection.
func (s sqlStore) DeleteConnectionIn(workspaceID, connID string) error {
	return s.change("connection", connID, `DELETE FROM connections WHERE workspace_id = ? AND conn_id = ?`, workspaceID, connID)
}

func (s sqlStore) DeleteConnection(connID string) error {
	return s.change("connection", connID, `DELETE FROM connections WHERE conn_id = ?`, connID)
}
