package api

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"
)

// Servers that start together on an empty database create the same tables at
// once. Without taking turns some of them fail on the catalog of Postgres
// (pg_type_typname_nsp_index) and exit.
func TestServersThatStartTogetherAllCreateTheTables(t *testing.T) {
	base := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if base == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	for round := range 5 {
		name := fmt.Sprintf("brokoli_tables_%d_%d", time.Now().UnixNano(), round)
		if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
			t.Fatalf("this test creates a database per round and needs CREATEDB: %v", err)
		}
		t.Cleanup(func() { _, _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)") })
		uri, err := url.Parse(base)
		if err != nil {
			t.Fatal(err)
		}
		uri.Path = "/" + name

		var servers sync.WaitGroup
		start := make(chan struct{})
		failed := make(chan error, 8)
		for range 8 {
			servers.Go(func() {
				db, err := sql.Open("pgx", uri.String())
				if err != nil {
					failed <- err
					return
				}
				defer db.Close()
				if err := db.Ping(); err != nil {
					failed <- err
					return
				}
				<-start
				if err := EnsureTables(db); err != nil {
					failed <- err
				}
			})
		}
		close(start)
		servers.Wait()
		close(failed)
		for err := range failed {
			t.Errorf("round %d: %v", round, err)
		}
	}
}
