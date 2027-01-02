package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/models"
)

func TestMovedSecretsProblem(t *testing.T) {
	const sealed = "encrypted://x"
	stored := func(kind models.ConnectionType) models.Connection {
		return models.Connection{Type: kind, Host: "one", Port: 1, PasswordRef: sealed, ExtraRef: sealed}
	}
	for _, c := range []struct {
		name   string
		kind   models.ConnectionType
		update models.Connection
		want   string // a part of the refusal, empty for none
	}{
		{"the same server", models.ConnTypeHTTP, models.Connection{Type: models.ConnTypeHTTP, Host: " ONE ", Port: 1}, ""},
		{"another host", models.ConnTypeHTTP, models.Connection{Type: models.ConnTypeHTTP, Host: "two", Port: 1}, "stored password is not kept"},
		{"another port", models.ConnTypeHTTP, models.Connection{Type: models.ConnTypeHTTP, Host: "one", Port: 2}, "stored password is not kept"},
		{"headers of an HTTP connection", models.ConnTypeHTTP, models.Connection{Type: models.ConnTypeHTTP, Host: "two", Port: 1, Password: "p"}, "stored extra settings are not kept"},
		{"all entered again", models.ConnTypeHTTP, models.Connection{Type: models.ConnTypeHTTP, Host: "two", Port: 1, Password: "p", Extra: "{}"}, ""},
		{"driver options of a database", models.ConnTypePostgres, models.Connection{Type: models.ConnTypePostgres, Host: "two", Port: 1, Password: "p"}, ""},
		{"driver options under another type", models.ConnTypePostgres, models.Connection{Type: models.ConnTypeMySQL, Host: "one", Port: 1, Password: "p"}, "stored extra settings are not kept"},
	} {
		t.Run(c.name, func(t *testing.T) {
			existing := stored(c.kind)
			got := movedSecretsProblem(&c.update, &existing)
			if (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestKeepUnsent(t *testing.T) {
	pin := &models.DriverIdentity{Name: "adbc"}
	existing := models.Connection{ID: "1", ConnID: "c", WorkspaceID: "w", Type: models.ConnTypeSFTP, Host: "one", DriverIdentity: pin, HostKey: "k", SkipHostKeyCheck: true}
	update := func(host string, sent ...string) models.Connection {
		c := models.Connection{ID: "2", ConnID: "d", WorkspaceID: "other", Type: models.ConnTypeSFTP, Host: host}
		fields := map[string]json.RawMessage{}
		for _, f := range sent {
			fields[f] = nil
		}
		keepUnsent(&c, &existing, fields)
		if c.ID != "1" || c.ConnID != "c" || c.WorkspaceID != "w" || c.UpdatedAt.IsZero() {
			t.Errorf("an update changed who the connection is: %+v", c)
		}
		return c
	}
	if c := update("one"); c.DriverIdentity != pin || c.HostKey != "k" || !c.SkipHostKeyCheck {
		t.Errorf("fields that were not sent are not kept: %+v", c)
	}
	if c := update("one", "driver_identity", "host_key", "insecure_skip_host_key_check"); c.DriverIdentity != nil || c.HostKey != "" || c.SkipHostKeyCheck {
		t.Errorf("fields that were sent empty are kept: %+v", c)
	}
	if c := update("two"); c.HostKey != "" || c.SkipHostKeyCheck {
		t.Errorf("the host key of one server went to another: %+v", c)
	}
}

// What is stored is sealed already. Sealed again, no run could read it.
func TestStoredSecretsAreNotSealedTwice(t *testing.T) {
	cfg := &crypto.Config{Key: make([]byte, 32)}
	h := &ConnectionHandler{crypto: cfg}
	// A row of a version that kept no reference beside the sealed password.
	existing := models.Connection{Password: "sealed-long-ago", ExtraRef: "env://EXTRA"}
	c := models.Connection{Extra: `{"a":1}`}
	if err := h.seal(context.Background(), &c); err != nil {
		t.Fatal(err)
	}
	keepSecrets(&c, &existing)
	if c.Password != "sealed-long-ago" || c.PasswordRef != "" {
		t.Errorf("the stored password changed: %q %q", c.Password, c.PasswordRef)
	}
	if c.ExtraRef != "encrypted://"+c.Extra || strings.Contains(c.Extra, `"a"`) {
		t.Errorf("the new settings are not sealed: %q %q", c.Extra, c.ExtraRef)
	}
}

func TestATypedSecretBesideAReferenceIsNotStored(t *testing.T) {
	h := &ConnectionHandler{crypto: &crypto.Config{Key: make([]byte, 32)}}
	c := models.Connection{Password: "typed", PasswordRef: "env://PW", Extra: "typed", ExtraRef: "env://EXTRA"}
	if err := h.seal(context.Background(), &c); err != nil {
		t.Fatal(err)
	}
	if c.Password != "" || c.Extra != "" {
		t.Errorf("a typed secret would be stored as it is: %+v", c)
	}
	if c.PasswordRef != "env://PW" || c.ExtraRef != "env://EXTRA" {
		t.Errorf("the references changed: %+v", c)
	}
}
