package store

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
)

// SecretStoreStore persists secret stores (ADR-041 section 1).
//
// Optional capability, not embedded in Store (the same shape as
// PhysicalPlanStore): the built-in SQLite and Postgres stores implement
// it, and a caller type-asserts (`if ss, ok := s.(store.SecretStoreStore)`).
// A store that does not implement it has no secret stores, and secret://
// references fail on it with a message saying so.
//
// Names are unique within a workspace, and every read is scoped to one:
// there is no lookup across workspaces, so a store name cannot leak access
// from one workspace to another.
type SecretStoreStore interface {
	CreateSecretStore(s *models.SecretStore) error
	GetSecretStore(workspaceID, id string) (*models.SecretStore, error)
	GetSecretStoreByName(workspaceID, name string) (*models.SecretStore, error)
	ListSecretStores(workspaceID string) ([]models.SecretStore, error)
	UpdateSecretStore(s *models.SecretStore) error
	DeleteSecretStore(workspaceID, id string) error
}

// ErrSecretStoreNotFound is returned when no store matches in the workspace.
var ErrSecretStoreNotFound = errors.New("secret store not found")

// ErrSecretStoreNameTaken is returned when the workspace already has a
// store with that name.
var ErrSecretStoreNameTaken = errors.New("a secret store with this name already exists in the workspace")

// createSecretStoresTable is called from both databases' migrations.
func (s sqlStore) createSecretStoresTable() error {
	ts := "TEXT"
	if s.dialect == "postgres" {
		ts = "TIMESTAMPTZ"
	}
	if _, err := s.exec(`CREATE TABLE IF NOT EXISTS secret_stores (
		id TEXT PRIMARY KEY,
		workspace_id TEXT NOT NULL,
		org_id TEXT NOT NULL DEFAULT '',
		name TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		provider TEXT NOT NULL,
		settings TEXT NOT NULL DEFAULT '{}',
		auth_method TEXT NOT NULL,
		auth_settings TEXT NOT NULL DEFAULT '{}',
		credential_ref TEXT NOT NULL DEFAULT '',
		created_at ` + ts + ` NOT NULL,
		updated_at ` + ts + ` NOT NULL)`); err != nil {
		return fmt.Errorf("create secret_stores: %w", err)
	}
	if _, err := s.exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_secret_stores_ws_name ON secret_stores(workspace_id, name)`); err != nil {
		return fmt.Errorf("index secret_stores: %w", err)
	}
	return nil
}

func encodeStringMap(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func decodeStringMap(s string) map[string]string {
	m := map[string]string{}
	_ = json.Unmarshal([]byte(s), &m)
	return m
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique") || strings.Contains(msg, "duplicate key")
}

// #nosec G101 -- a column list; "credential_ref" names a column holding an encrypted:// reference, not a credential.
const secretStoreColumns = `id, workspace_id, org_id, name, description, provider, settings, auth_method, auth_settings, credential_ref, created_at, updated_at`

func scanSecretStore(row scanner) (*models.SecretStore, error) {
	var st models.SecretStore
	var settings, authSettings string
	err := row.Scan(&st.ID, &st.WorkspaceID, &st.OrgID, &st.Name, &st.Description, &st.Provider, &settings,
		&st.AuthMethod, &authSettings, &st.CredentialRef, dbTime{&st.CreatedAt}, dbTime{&st.UpdatedAt})
	st.Settings, st.AuthSettings = decodeStringMap(settings), decodeStringMap(authSettings)
	return &st, err
}

func (s sqlStore) CreateSecretStore(st *models.SecretStore) error {
	_, err := s.exec(`INSERT INTO secret_stores (`+secretStoreColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		st.ID, st.WorkspaceID, st.OrgID, st.Name, st.Description, st.Provider, encodeStringMap(st.Settings),
		st.AuthMethod, encodeStringMap(st.AuthSettings), st.CredentialRef, s.at(st.CreatedAt), s.at(st.UpdatedAt))
	if isUniqueViolation(err) {
		return ErrSecretStoreNameTaken
	}
	return err
}

func (s sqlStore) GetSecretStore(workspaceID, id string) (*models.SecretStore, error) {
	return s.secretStoreWhere(`workspace_id = ? AND id = ?`, workspaceID, id)
}

func (s sqlStore) GetSecretStoreByName(workspaceID, name string) (*models.SecretStore, error) {
	return s.secretStoreWhere(`workspace_id = ? AND name = ?`, workspaceID, name)
}

func (s sqlStore) secretStoreWhere(condition string, args ...any) (*models.SecretStore, error) {
	st, err := scanSecretStore(s.queryRow(`SELECT `+secretStoreColumns+` FROM secret_stores WHERE `+condition, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSecretStoreNotFound
	}
	if err != nil {
		return nil, err
	}
	return st, nil
}

// ListSecretStores returns an empty list, not nil, for a workspace without any.
func (s sqlStore) ListSecretStores(workspaceID string) ([]models.SecretStore, error) {
	stores, err := collect(s, scanSecretStore, `SELECT `+secretStoreColumns+` FROM secret_stores WHERE workspace_id = ? ORDER BY name`, workspaceID)
	if stores == nil && err == nil {
		stores = []models.SecretStore{}
	}
	return stores, err
}

func (s sqlStore) UpdateSecretStore(st *models.SecretStore) error {
	err := s.changeSecretStore(`UPDATE secret_stores SET name = ?, description = ?, provider = ?, settings = ?,
		auth_method = ?, auth_settings = ?, credential_ref = ?, updated_at = ? WHERE workspace_id = ? AND id = ?`,
		st.Name, st.Description, st.Provider, encodeStringMap(st.Settings), st.AuthMethod, encodeStringMap(st.AuthSettings),
		st.CredentialRef, s.at(st.UpdatedAt), st.WorkspaceID, st.ID)
	if isUniqueViolation(err) {
		return ErrSecretStoreNameTaken
	}
	return err
}

func (s sqlStore) DeleteSecretStore(workspaceID, id string) error {
	return s.changeSecretStore(`DELETE FROM secret_stores WHERE workspace_id = ? AND id = ?`, workspaceID, id)
}

func (s sqlStore) changeSecretStore(statement string, args ...any) error {
	res, err := s.exec(statement, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return cmp.Or(err, ErrSecretStoreNotFound)
	}
	return nil
}

var (
	_ SecretStoreStore = (*SQLiteStore)(nil)
	_ SecretStoreStore = (*PostgresStore)(nil)
)
