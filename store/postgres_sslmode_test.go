package store

import "testing"

// TestEnsureMetadataSSLMode covers H6: the metadata-store connection string
// always names an sslmode, so pgx's "prefer" default (silent cleartext
// fallback) can never apply to the database that holds every credential.
func TestEnsureMetadataSSLMode(t *testing.T) {
	t.Run("default-and-form-handling", func(t *testing.T) {
		t.Setenv("BROKOLI_DB_SSLMODE", "") // force the built-in default
		cases := []struct {
			name string
			in   string
			want string
		}{
			{"url-no-query", "postgres://u:p@h:5432/db", "postgres://u:p@h:5432/db?sslmode=require"},
			{"url-with-query", "postgresql://h/db?connect_timeout=5", "postgresql://h/db?connect_timeout=5&sslmode=require"},
			{"keyword-form", "host=h user=u dbname=db", "host=h user=u dbname=db sslmode=require"},
			{"already-set-url", "postgres://h/db?sslmode=verify-full", "postgres://h/db?sslmode=verify-full"},
			{"already-set-keyword", "host=h sslmode=disable", "host=h sslmode=disable"},
			{"empty", "", ""},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				if got := ensureMetadataSSLMode(c.in); got != c.want {
					t.Fatalf("ensureMetadataSSLMode(%q) = %q, want %q", c.in, got, c.want)
				}
			})
		}
	})

	t.Run("env-override", func(t *testing.T) {
		t.Setenv("BROKOLI_DB_SSLMODE", "verify-full")
		if got := ensureMetadataSSLMode("postgres://h/db"); got != "postgres://h/db?sslmode=verify-full" {
			t.Fatalf("env override not applied: %q", got)
		}
	})
}
