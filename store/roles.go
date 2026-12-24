package store

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

const selectRoles = `SELECT id, name, description, permissions, is_system, created_at FROM roles `

func scanRole(row scanner) (*models.Role, error) {
	var r models.Role
	var permissions []byte
	if err := row.Scan(&r.ID, &r.Name, &r.Description, &permissions, &r.IsSystem, dbTimeText{&r.CreatedAt}); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(permissions, &r.Permissions); err != nil {
		return nil, fmt.Errorf("permissions of role %s: %w", r.ID, err)
	}
	return &r, nil
}

func (s sqlStore) CreateRole(r *models.Role) error {
	permissions, err := json.Marshal(r.Permissions)
	if err != nil {
		return fmt.Errorf("marshal permissions: %w", err)
	}
	// The model carries the time as text. Empty or unreadable means now.
	created, err := parseTime(r.CreatedAt)
	if err != nil {
		created = time.Now()
	}
	_, err = s.exec(`INSERT INTO roles (id, name, description, permissions, is_system, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		r.ID, r.Name, r.Description, string(permissions), r.IsSystem, s.at(created))
	return err
}

func (s sqlStore) GetRole(id string) (*models.Role, error) {
	return scanRole(s.queryRow(selectRoles+`WHERE id = ?`, id))
}

func (s sqlStore) ListRoles() ([]models.Role, error) {
	return collect(s, scanRole, selectRoles+`ORDER BY is_system DESC, name`)
}

func (s sqlStore) UpdateRole(r *models.Role) error {
	permissions, err := json.Marshal(r.Permissions)
	if err != nil {
		return fmt.Errorf("marshal permissions: %w", err)
	}
	return s.changeRole("modify", r.ID, `UPDATE roles SET name = ?, description = ?, permissions = ? WHERE id = ? AND is_system = ?`,
		r.Name, r.Description, string(permissions), r.ID, false)
}

func (s sqlStore) DeleteRole(id string) error {
	return s.changeRole("delete", id, `DELETE FROM roles WHERE id = ? AND is_system = ?`, id, false)
}

// changeRole runs a statement that passes over system roles, and says so
// when that is why nothing changed.
func (s sqlStore) changeRole(verb, id, statement string, args ...any) error {
	err := s.change("role", id, statement, args...)
	if err == nil {
		return nil
	}
	if n, countErr := s.count(`SELECT COUNT(*) FROM roles WHERE id = ? AND is_system = ?`, id, true); countErr == nil && n > 0 {
		return fmt.Errorf("cannot %s system role", verb)
	}
	return err
}
