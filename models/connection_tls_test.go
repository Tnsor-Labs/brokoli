package models

import (
	"net/url"
	"strings"
	"testing"
)

func TestTLSByDefault(t *testing.T) {
	query := func(c Connection) string {
		t.Helper()
		_, q, _ := strings.Cut(c.BuildURI(), "?")
		values, err := url.ParseQuery(q)
		if err != nil {
			t.Fatal(err)
		}
		values.Del("database")
		return values.Encode()
	}
	for _, c := range []struct {
		name, setting, want string
		conn                Connection
	}{
		{"not asked for", "", "", Connection{Type: ConnTypePostgres}},
		{"refused", "false", "", Connection{Type: ConnTypePostgres}},
		{"postgres", "true", "sslmode=require", Connection{Type: ConnTypePostgres}},
		{"redshift", "true", "sslmode=require", Connection{Type: ConnTypeRedshift}},
		{"mysql", "1", "tls=skip-verify", Connection{Type: ConnTypeMySQL}},
		{"mssql", "true", "TrustServerCertificate=true&encrypt=true", Connection{Type: ConnTypeMSSQL}},
		{"clickhouse", "true", "secure=true", Connection{Type: ConnTypeClickHouse}},
		{"snowflake always encrypts", "true", "", Connection{Type: ConnTypeSnowflake}},
		{"a value that is not clear", "yes", "sslmode=require", Connection{Type: ConnTypePostgres}},
		// What the connection says counts, also when it says no.
		{"its own", "true", "sslmode=verify-full", Connection{Type: ConnTypePostgres, Extra: `{"sslmode": "verify-full"}`}},
		{"its own no", "true", "encrypt=disable", Connection{Type: ConnTypeMSSQL, Extra: `{"encrypt": "disable"}`}},
		{"other options stay", "true", "connect_timeout=5&sslmode=require", Connection{Type: ConnTypePostgres, Extra: `{"connect_timeout": 5}`}},
		{"its own way to check", "true", "TrustServerCertificate=false&encrypt=true", Connection{Type: ConnTypeMSSQL, Extra: `{"TrustServerCertificate": "false"}`}},
	} {
		t.Setenv("BROKOLI_CONNECTIONS_TLS_BY_DEFAULT", c.setting)
		c.conn.Host = "db.example.com"
		for range 2 { // the defaults are not changed by who uses them
			if got := query(c.conn); got != c.want {
				t.Errorf("%s: %q, want %q", c.name, got, c.want)
			}
		}
	}
}
