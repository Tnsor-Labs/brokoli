package store

import (
	"github.com/Tnsor-Labs/brokoli/models"
)

const variableColumns = `key, value, type, description, created_at, updated_at`

func scanVariable(row scanner) (*models.Variable, error) {
	var v models.Variable
	if err := row.Scan(&v.Key, &v.Value, &v.Type, &v.Description, dbTime{&v.CreatedAt}, dbTime{&v.UpdatedAt}); err != nil {
		return nil, err
	}
	return &v, nil
}

func (s sqlStore) SetVariable(v *models.Variable) error {
	_, err := s.exec(`INSERT INTO variables (key, value, type, description, workspace_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (workspace_id, key) DO UPDATE SET value = excluded.value, type = excluded.type,
			description = excluded.description, updated_at = excluded.updated_at`,
		v.Key, v.Value, v.Type, v.Description, workspaceOrDefault(v.WorkspaceID), s.at(v.CreatedAt), s.at(v.UpdatedAt))
	return err
}

func (s sqlStore) GetVariable(workspaceID, key string) (*models.Variable, error) {
	return scanVariable(s.queryRow(`SELECT `+variableColumns+` FROM variables WHERE workspace_id = ? AND key = ?`, workspaceOrDefault(workspaceID), key))
}

func (s sqlStore) ListVariables() ([]models.Variable, error) {
	return collect(s, scanVariable, `SELECT `+variableColumns+` FROM variables ORDER BY key`)
}

func (s sqlStore) ListVariablesByWorkspace(workspaceID string) ([]models.Variable, error) {
	return collect(s, scanVariable, `SELECT `+variableColumns+` FROM variables WHERE workspace_id = ? ORDER BY key`, workspaceID)
}

func (s sqlStore) ListVariablesByWorkspacePaged(workspaceID string, limit, offset int) ([]models.Variable, int, error) {
	total, err := s.CountVariables(workspaceID)
	if err != nil {
		return nil, 0, err
	}
	page, err := collect(s, scanVariable, `SELECT `+variableColumns+` FROM variables WHERE workspace_id = ? ORDER BY key LIMIT ? OFFSET ?`, workspaceID, limit, offset)
	return page, total, err
}

func (s sqlStore) CountVariables(workspaceID string) (int, error) {
	return s.count(`SELECT COUNT(*) FROM variables WHERE workspace_id = ?`, workspaceID)
}

func (s sqlStore) DeleteVariable(workspaceID, key string) error {
	return s.change("variable", key, `DELETE FROM variables WHERE workspace_id = ? AND key = ?`, workspaceOrDefault(workspaceID), key)
}
