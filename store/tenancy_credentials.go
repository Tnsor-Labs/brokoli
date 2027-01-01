package store

import (
	"database/sql"
	"errors"

	"github.com/Tnsor-Labs/brokoli/models"
)

// Connections, variables and secret stores as one request may use them
// (ADR-049). They belong to a workspace and are named within it, so they are
// read and changed in the current workspace only: a name that two workspaces
// have must not reach the other one's. Without an organization there is nothing
// to keep apart.

// holds reports whether a credential of workspace ws is this scope's.
func (x ScopedStore) holds(ws string) bool {
	return x.scope.Valid() && (!x.scope.Tenanted() || ws == x.scope.Workspace)
}

// visible is a read that answers ErrNotVisible for a row that is not there.
func visible[T any](row *T, err error) (*T, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotVisible
	}
	return row, err
}

// Connection finds a connection by its conn_id.
func (x ScopedStore) Connection(connID string) (*models.Connection, error) {
	switch {
	case !x.scope.Valid():
		return nil, ErrNotVisible
	case !x.scope.Tenanted():
		return visible(x.st.GetConnection(connID))
	default:
		return visible(x.st.GetConnectionIn(x.scope.Workspace, connID))
	}
}

// Connections lists the connections.
func (x ScopedStore) Connections() ([]models.Connection, error) {
	if !x.scope.Valid() {
		return nil, nil
	}
	return x.st.ListConnectionsByWorkspace(x.scope.Workspace)
}

// ConnectionsPage is one page of Connections, and how many there are.
func (x ScopedStore) ConnectionsPage(limit, offset int) ([]models.Connection, int, error) {
	if !x.scope.Valid() {
		return nil, 0, nil
	}
	return x.st.ListConnectionsByWorkspacePaged(x.scope.Workspace, limit, offset)
}

// CreateConnection stores a new connection.
func (x ScopedStore) CreateConnection(c *models.Connection) error {
	if !x.holds(c.WorkspaceID) {
		return ErrOutsideScope
	}
	return x.st.CreateConnection(c)
}

// UpdateConnection stores c over the connection of its workspace and conn_id.
func (x ScopedStore) UpdateConnection(c *models.Connection) error {
	if !x.holds(c.WorkspaceID) {
		return ErrOutsideScope
	}
	return x.st.UpdateConnection(c)
}

// DeleteConnection removes c.
func (x ScopedStore) DeleteConnection(c *models.Connection) error {
	if !x.holds(c.WorkspaceID) {
		return ErrOutsideScope
	}
	return x.st.DeleteConnectionIn(c.WorkspaceID, c.ConnID)
}

// Variable finds a variable by its key.
func (x ScopedStore) Variable(key string) (*models.Variable, error) {
	return x.VariableIn(x.scope.Workspace, key)
}

// VariableIn is Variable for a request whose body names the workspace.
func (x ScopedStore) VariableIn(ws, key string) (*models.Variable, error) {
	if !x.holds(ws) {
		return nil, ErrNotVisible
	}
	return visible(x.st.GetVariable(ws, key))
}

// Variables lists the variables.
func (x ScopedStore) Variables() ([]models.Variable, error) {
	if !x.scope.Valid() {
		return nil, nil
	}
	return x.st.ListVariablesByWorkspace(x.scope.Workspace)
}

// SetVariable stores v, new or over the one of its workspace and key.
func (x ScopedStore) SetVariable(v *models.Variable) error {
	if !x.holds(v.WorkspaceID) {
		return ErrOutsideScope
	}
	return x.st.SetVariable(v)
}

// DeleteVariable removes the variable with this key.
func (x ScopedStore) DeleteVariable(key string) error {
	if !x.scope.Valid() {
		return ErrNotVisible
	}
	return x.st.DeleteVariable(x.scope.Workspace, key)
}

// secretStores is where stores of workspace ws are kept: nowhere if they are
// not this scope's, or if the metadata store keeps none.
func (x ScopedStore) secretStores(ws string) (SecretStoreStore, bool) {
	stores, ok := x.st.(SecretStoreStore)
	return stores, ok && x.holds(ws)
}

// SecretStore finds a secret store by its id.
func (x ScopedStore) SecretStore(id string) (*models.SecretStore, error) {
	stores, ok := x.secretStores(x.scope.Workspace)
	if !ok {
		return nil, ErrSecretStoreNotFound
	}
	return stores.GetSecretStore(x.scope.Workspace, id)
}

// SecretStoreFor finds the secret store that a connection of workspace ws names.
func (x ScopedStore) SecretStoreFor(ws, name string) (*models.SecretStore, error) {
	stores, ok := x.secretStores(ws)
	if !ok {
		return nil, ErrSecretStoreNotFound
	}
	return stores.GetSecretStoreByName(ws, name)
}

// SecretStores lists the secret stores.
func (x ScopedStore) SecretStores() ([]models.SecretStore, error) {
	stores, ok := x.secretStores(x.scope.Workspace)
	if !ok {
		return nil, nil
	}
	return stores.ListSecretStores(x.scope.Workspace)
}

// CreateSecretStore stores a new secret store.
func (x ScopedStore) CreateSecretStore(st *models.SecretStore) error {
	stores, ok := x.secretStores(st.WorkspaceID)
	if !ok {
		return ErrOutsideScope
	}
	return stores.CreateSecretStore(st)
}

// UpdateSecretStore stores st over the one of its workspace and id.
func (x ScopedStore) UpdateSecretStore(st *models.SecretStore) error {
	stores, ok := x.secretStores(st.WorkspaceID)
	if !ok {
		return ErrOutsideScope
	}
	return stores.UpdateSecretStore(st)
}

// DeleteSecretStore removes st.
func (x ScopedStore) DeleteSecretStore(st *models.SecretStore) error {
	stores, ok := x.secretStores(st.WorkspaceID)
	if !ok {
		return ErrOutsideScope
	}
	return stores.DeleteSecretStore(st.WorkspaceID, st.ID)
}
