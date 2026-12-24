package store

import (
	"errors"

	"github.com/Tnsor-Labs/brokoli/models"
)

// workspaceOrDefault is the workspace of a row whose caller named none.
func workspaceOrDefault(id string) string {
	if id == "" {
		return models.DefaultWorkspaceID
	}
	return id
}

func scanWorkspace(row scanner) (*models.Workspace, error) {
	var w models.Workspace
	if err := row.Scan(&w.ID, &w.Name, &w.Slug, &w.Description, dbTime{&w.CreatedAt}, dbTime{&w.UpdatedAt}); err != nil {
		return nil, err
	}
	return &w, nil
}

const selectWorkspaces = `SELECT w.id, w.name, w.slug, w.description, w.created_at, w.updated_at FROM workspaces w `

func (s sqlStore) CreateWorkspace(w *models.Workspace) error {
	_, err := s.exec(`INSERT INTO workspaces (id, name, slug, description, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		w.ID, w.Name, w.Slug, w.Description, s.at(w.CreatedAt), s.at(w.UpdatedAt))
	return err
}

func (s sqlStore) GetWorkspace(id string) (*models.Workspace, error) {
	return scanWorkspace(s.queryRow(selectWorkspaces+`WHERE w.id = ?`, id))
}

func (s sqlStore) ListWorkspaces() ([]models.Workspace, error) {
	return collect(s, scanWorkspace, selectWorkspaces+`ORDER BY w.name`)
}

func (s sqlStore) GetUserWorkspaces(userID string) ([]models.Workspace, error) {
	return collect(s, scanWorkspace, selectWorkspaces+`JOIN workspace_members m ON m.workspace_id = w.id WHERE m.user_id = ? ORDER BY w.name`, userID)
}

// DeleteWorkspace takes the workspace's members and tokens with it. The
// default workspace stays: rows that name no workspace belong to it.
func (s sqlStore) DeleteWorkspace(id string) error {
	if id == models.DefaultWorkspaceID {
		return errors.New("cannot delete default workspace")
	}
	return s.change("workspace", id, `DELETE FROM workspaces WHERE id = ?`, id)
}

// AddWorkspaceMember adds a member, or gives one another role. A username
// that is not given does not replace the one on record.
func (s sqlStore) AddWorkspaceMember(m *models.WorkspaceMember) error {
	_, err := s.exec(`INSERT INTO workspace_members (workspace_id, user_id, username, role, joined_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (workspace_id, user_id) DO UPDATE SET role = excluded.role,
			username = CASE WHEN excluded.username = '' THEN workspace_members.username ELSE excluded.username END`,
		m.WorkspaceID, m.UserID, m.Username, m.Role, s.at(m.JoinedAt))
	return err
}

func (s sqlStore) RemoveWorkspaceMember(workspaceID, userID string) error {
	_, err := s.exec(`DELETE FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, workspaceID, userID)
	return err
}

func (s sqlStore) ListWorkspaceMembers(workspaceID string) ([]models.WorkspaceMember, error) {
	return collect(s, func(row scanner) (*models.WorkspaceMember, error) {
		var m models.WorkspaceMember
		err := row.Scan(&m.WorkspaceID, &m.UserID, &m.Username, &m.Role, dbTime{&m.JoinedAt})
		return &m, err
	}, `SELECT workspace_id, user_id, username, role, joined_at FROM workspace_members WHERE workspace_id = ? ORDER BY username, user_id`, workspaceID)
}

const apiTokenColumns = `id, name, token_hash, workspace_id, user_id, role, expires_at, created_at, last_used_at`

func scanAPIToken(row scanner) (*models.APIToken, error) {
	var t models.APIToken
	if err := row.Scan(&t.ID, &t.Name, &t.TokenHash, &t.WorkspaceID, &t.UserID, &t.Role,
		dbTime{&t.ExpiresAt}, dbTime{&t.CreatedAt}, dbTime{&t.LastUsedAt}); err != nil {
		return nil, err
	}
	return &t, nil
}

func (s sqlStore) CreateAPIToken(t *models.APIToken) error {
	_, err := s.exec(`INSERT INTO api_tokens (id, name, token_hash, workspace_id, user_id, role, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Name, t.TokenHash, t.WorkspaceID, t.UserID, t.Role, s.at(t.ExpiresAt), s.at(t.CreatedAt))
	return err
}

func (s sqlStore) GetAPITokenByHash(hash string) (*models.APIToken, error) {
	return scanAPIToken(s.queryRow(`SELECT `+apiTokenColumns+` FROM api_tokens WHERE token_hash = ?`, hash))
}

// ListAPITokens leaves the hashes out: a list has no use for them.
func (s sqlStore) ListAPITokens(workspaceID string) ([]models.APIToken, error) {
	tokens, err := collect(s, scanAPIToken, `SELECT `+apiTokenColumns+` FROM api_tokens WHERE workspace_id = ? ORDER BY created_at DESC, id DESC`, workspaceID)
	for i := range tokens {
		tokens[i].TokenHash = ""
	}
	return tokens, err
}

func (s sqlStore) DeleteAPIToken(id string) error {
	_, err := s.exec(`DELETE FROM api_tokens WHERE id = ?`, id)
	return err
}
