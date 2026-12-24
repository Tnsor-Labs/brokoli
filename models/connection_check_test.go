package models

import (
	"strings"
	"testing"
)

func TestConnectionProblem(t *testing.T) {
	for _, c := range []struct {
		name string
		conn Connection
		want string // "" is no problem
	}{
		{"complete", Connection{Type: ConnTypePostgres, Host: "db", Port: 5432, Extra: ` {"sslmode": "require"} `}, ""},
		{"default port", Connection{Type: ConnTypeMySQL, Host: "db"}, ""},
		{"no host", Connection{Type: ConnTypePostgres, Host: " "}, "needs a host"},
		{"no file", Connection{Type: ConnTypeSQLite}, "path of its file"},
		{"unknown type", Connection{Type: "postgress", Host: "db"}, `unknown connection type "postgress"`},
		{"port too high", Connection{Type: ConnTypePostgres, Host: "db", Port: 54320000}, "not between"},
		{"negative port", Connection{Type: ConnTypeHTTP, Port: -1}, "not between"},
		{"negative limit", Connection{Type: ConnTypePostgres, Host: "db", MaxConcurrent: -1}, "max_concurrent"},
		{"extra is not JSON", Connection{Type: ConnTypePostgres, Host: "db", Extra: "sslmode=require"}, "extra must be a JSON object"},
		{"extra is a list", Connection{Type: ConnTypeS3, Extra: "[1]"}, "extra must be a JSON object"},
		{"extra is null", Connection{Type: ConnTypeS3, Extra: "null"}, "extra must be a JSON object"},
		{"storage has no host", Connection{Type: ConnTypeS3, Extra: `{"bucket": "b"}`}, ""},
		{"http with credentials only", Connection{Type: ConnTypeHTTP, Login: "me"}, ""},
		{"generic takes any extra", Connection{Type: ConnTypeGeneric, Extra: "anything"}, ""},
	} {
		got := c.conn.Problem()
		if (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
