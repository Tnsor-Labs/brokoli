package api

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

func TestATestedConnectionSaysThatItIsOpen(t *testing.T) {
	for _, c := range []struct {
		name string
		conn models.Connection
		said any
		want string
	}{
		{"open", models.Connection{Type: models.ConnTypePostgres, Host: "db.example.com"}, false, `"sslmode" to "require"`},
		{"open mysql", models.Connection{Type: models.ConnTypeMySQL, Host: "10.0.0.7"}, false, `"tls" to "skip-verify"`},
		{"encrypted", models.Connection{Type: models.ConnTypePostgres, Host: "db.example.com"}, true, ""},
		{"not known", models.Connection{Type: models.ConnTypeOracle, Host: "db.example.com"}, nil, ""},
		{"this machine", models.Connection{Type: models.ConnTypePostgres, Host: "localhost"}, false, ""},
		{"this machine by address", models.Connection{Type: models.ConnTypePostgres, Host: "[::1]"}, false, ""},
		{"a socket", models.Connection{Type: models.ConnTypePostgres, Host: "/var/run/postgresql"}, false, ""},
	} {
		result := map[string]any{"success": true}
		if c.said != nil {
			result["encrypted"] = c.said
		}
		note, _ := withOpenTrafficNote(result, &c.conn)["note"].(string)
		if (note != "") != (c.want != "") || !strings.Contains(note, c.want) {
			t.Errorf("%s: the note is %q, want %q in it", c.name, note, c.want)
		}
	}
	// A server without TLS, where it is the default.
	failed := func(extra string) string {
		c := &models.Connection{Type: models.ConnTypePostgres, Host: "db.example.com", Extra: extra}
		note, _ := withOpenTrafficNote(map[string]any{"success": false}, c)["note"].(string)
		return note
	}
	if note := failed(""); note != "" {
		t.Errorf("a failed test without the default says %q", note)
	}
	t.Setenv("BROKOLI_CONNECTIONS_TLS_BY_DEFAULT", "true")
	if note := failed(""); !strings.Contains(note, "encrypted here unless") {
		t.Errorf("a failed test with the default says %q", note)
	}
	if note := failed(`{"sslmode": "require"}`); note != "" {
		t.Errorf("a failed test of a connection that asked for it says %q", note)
	}
	// It does not take the place of another note.
	c := &models.Connection{Type: models.ConnTypePostgres, Host: "db.example.com", PasswordRef: "env://PW"}
	note, _ := withResolvedHereNote(withOpenTrafficNote(map[string]any{"encrypted": false}, c), c)["note"].(string)
	if !strings.Contains(note, "not encrypted") || !strings.Contains(note, resolvedHereNote) {
		t.Errorf("the note is %q", note)
	}
}

// Against real servers: what the test of a connection says about encryption is
// how it is connected.
func TestATestedConnectionKnowsIfItIsEncrypted(t *testing.T) {
	check := func(t *testing.T, env, option, value string, want bool) {
		t.Helper()
		uri := os.Getenv(env)
		if uri == "" {
			t.Skip("set " + env)
		}
		base, query, _ := strings.Cut(uri, "?")
		values, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		values.Set(option, value)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := testDBConnection(ctx, base+"?"+values.Encode())
		if result["success"] != true || result["encrypted"] != want {
			t.Errorf("%s=%s: %v, want encrypted %v", option, value, result, want)
		}
	}
	t.Run("postgres", func(t *testing.T) { check(t, "BROKOLI_TEST_POSTGRES_URL", "sslmode", "disable", false) })
	t.Run("postgres with TLS", func(t *testing.T) { check(t, "BROKOLI_TEST_POSTGRES_TLS_URL", "sslmode", "require", true) })
	t.Run("mysql", func(t *testing.T) { check(t, "BROKOLI_TEST_MYSQL_URL", "tls", "false", false) })
	t.Run("mysql with TLS", func(t *testing.T) { check(t, "BROKOLI_TEST_MYSQL_URL", "tls", "skip-verify", true) })
}
