package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
)

// Workspaces "a" and "b" each have a connection, a variable and a secret store
// of the same name. Each scope reaches its own, and a member of both is kept to
// the one they work in.
func TestScopedCredentials(t *testing.T) {
	open := func(t *testing.T) *SQLiteStore {
		s, err := NewSQLiteStore(filepath.Join(t.TempDir(), "credentials.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		now := time.Now()
		for _, ws := range []string{"a", "b"} {
			for _, err := range []error{
				s.CreateConnection(&models.Connection{ID: "c" + ws, ConnID: "db", Type: models.ConnTypePostgres, Host: ws, WorkspaceID: ws, CreatedAt: now, UpdatedAt: now}),
				s.SetVariable(&models.Variable{Key: "key", Value: ws, Type: models.VarTypeString, WorkspaceID: ws, CreatedAt: now, UpdatedAt: now}),
				s.CreateSecretStore(&models.SecretStore{ID: "s" + ws, Name: "vault", Description: ws, WorkspaceID: ws, CreatedAt: now, UpdatedAt: now}),
			} {
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		return s
	}
	both := []string{"a", "b"}

	for _, ws := range both {
		t.Run("in "+ws, func(t *testing.T) {
			s := open(t)
			x := Scoped(s, tenancy.New("org", ws, both, tenancy.ActorPerson))
			other := map[string]string{"a": "b", "b": "a"}[ws]

			c, err := x.Connection("db")
			if err != nil || c.Host != ws {
				t.Fatalf("connection: %+v (%v)", c, err)
			}
			list, err := x.Connections()
			if err != nil || len(list) != 1 || list[0].Host != ws {
				t.Errorf("connections: %+v (%v)", list, err)
			}
			list, total, err := x.ConnectionsPage(10, 0)
			if err != nil || total != 1 || len(list) != 1 || list[0].Host != ws {
				t.Errorf("a page of connections: %+v of %d (%v)", list, total, err)
			}
			v, err := x.Variable("key")
			if err != nil || v.Value != ws {
				t.Fatalf("variable: %+v (%v)", v, err)
			}
			variables, err := x.Variables()
			if err != nil || len(variables) != 1 || variables[0].Value != ws {
				t.Errorf("variables: %+v (%v)", variables, err)
			}
			st, err := x.SecretStore("s" + ws)
			if err != nil || st.Description != ws {
				t.Fatalf("secret store: %+v (%v)", st, err)
			}
			if st, err := x.SecretStoreFor(ws, "vault"); err != nil || st.Description != ws {
				t.Errorf("secret store by name: %+v (%v)", st, err)
			}
			stores, err := x.SecretStores()
			if err != nil || len(stores) != 1 || stores[0].Description != ws {
				t.Errorf("secret stores: %+v (%v)", stores, err)
			}

			// What names the other workspace is refused, although its member asks.
			for name, err := range map[string]error{
				"read its secret store by id": func() error { _, err := x.SecretStore("s" + other); return err }(),
				"read it by name":             func() error { _, err := x.SecretStoreFor(other, "vault"); return err }(),
				"create a connection":         x.CreateConnection(&models.Connection{ID: "new", ConnID: "new", WorkspaceID: other}),
				"update a connection":         x.UpdateConnection(&models.Connection{ConnID: "db", Host: "changed", WorkspaceID: other}),
				"update one of no workspace":  x.UpdateConnection(&models.Connection{ConnID: "db", Host: "changed"}),
				"delete a connection":         x.DeleteConnection(&models.Connection{ConnID: "db", WorkspaceID: other}),
				"read a variable":             func() error { _, err := x.VariableIn(other, "key"); return err }(),
				"set a variable":              x.SetVariable(&models.Variable{Key: "key", Value: "changed", WorkspaceID: other}),
				"create a secret store":       x.CreateSecretStore(&models.SecretStore{ID: "new", Name: "new", WorkspaceID: other}),
				"update a secret store":       x.UpdateSecretStore(&models.SecretStore{ID: "s" + other, Name: "changed", WorkspaceID: other}),
				"delete a secret store":       x.DeleteSecretStore(&models.SecretStore{ID: "s" + other, WorkspaceID: other}),
			} {
				if !errors.Is(err, ErrNotVisible) && !errors.Is(err, ErrSecretStoreNotFound) {
					t.Errorf("%s of the other workspace: %v, want a refusal", name, err)
				}
			}

			// Its own can be changed and deleted, and the other's stay as they were.
			c.Host, v.Value, st.Description = "changed", "changed", "changed"
			for _, err := range []error{x.UpdateConnection(c), x.SetVariable(v), x.UpdateSecretStore(st)} {
				if err != nil {
					t.Error(err)
				}
			}
			for _, err := range []error{x.DeleteConnection(c), x.DeleteVariable("key"), x.DeleteSecretStore(st)} {
				if err != nil {
					t.Error(err)
				}
			}
			if _, err := x.Connection("db"); !errors.Is(err, ErrNotVisible) {
				t.Errorf("the deleted connection: %v", err)
			}
			if _, err := x.Variable("key"); !errors.Is(err, ErrNotVisible) {
				t.Errorf("the deleted variable: %v", err)
			}
			if c, err := s.GetConnectionIn(other, "db"); err != nil || c.Host != other {
				t.Errorf("the other's connection: %+v (%v)", c, err)
			}
			if v, err := s.GetVariable(other, "key"); err != nil || v.Value != other {
				t.Errorf("the other's variable: %+v (%v)", v, err)
			}
			if st, err := s.GetSecretStore(other, "s"+other); err != nil || st.Description != other {
				t.Errorf("the other's secret store: %+v (%v)", st, err)
			}
		})
	}

	// A request that belongs nowhere, for example of a member of no workspace.
	t.Run("nowhere", func(t *testing.T) {
		s := open(t)
		x := Scoped(s, tenancy.Scope{Workspace: "a"}) // not made by tenancy, so not valid
		connections, _ := x.Connections()
		page, total, _ := x.ConnectionsPage(10, 0)
		variables, _ := x.Variables()
		stores, _ := x.SecretStores()
		if n := len(connections) + len(page) + total + len(variables) + len(stores); n != 0 {
			t.Errorf("it lists %d credentials", n)
		}
		for name, err := range map[string]error{
			"connection":        func() error { _, err := x.Connection("db"); return err }(),
			"variable":          func() error { _, err := x.Variable("key"); return err }(),
			"secret store":      func() error { _, err := x.SecretStore("sa"); return err }(),
			"create":            x.CreateConnection(&models.Connection{ID: "new", ConnID: "new", WorkspaceID: "a"}),
			"set":               x.SetVariable(&models.Variable{Key: "new", WorkspaceID: "a"}),
			"delete a variable": x.DeleteVariable("key"),
			"create a store":    x.CreateSecretStore(&models.SecretStore{ID: "new", Name: "new", WorkspaceID: "a"}),
		} {
			if !errors.Is(err, ErrNotVisible) && !errors.Is(err, ErrSecretStoreNotFound) {
				t.Errorf("%s: %v, want a refusal", name, err)
			}
		}
	})

	// Without an organization a conn_id is matched alone, as before.
	t.Run("no organization", func(t *testing.T) {
		s := open(t)
		x := Scoped(s, tenancy.Unrestricted(""))
		if err := x.CreateConnection(&models.Connection{ID: "one", ConnID: "only", Type: models.ConnTypePostgres, WorkspaceID: "elsewhere"}); err != nil {
			t.Fatal(err)
		}
		c, err := x.Connection("only")
		if err != nil || c.WorkspaceID != "elsewhere" {
			t.Fatalf("connection: %+v (%v)", c, err)
		}
		if err := x.DeleteConnection(c); err != nil {
			t.Error(err)
		}
		if err := x.SetVariable(&models.Variable{Key: "plain", Value: "1", Type: models.VarTypeString}); err != nil {
			t.Fatal(err)
		}
		if v, err := x.Variable("plain"); err != nil || v.Value != "1" {
			t.Errorf("variable: %+v (%v)", v, err)
		}
		if v, err := x.VariableIn("b", "key"); err != nil || v.Value != "b" {
			t.Errorf("variable of a named workspace: %+v (%v)", v, err)
		}
	})
}
