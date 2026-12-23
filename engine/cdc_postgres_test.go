package engine

import (
	"context"
	"database/sql"
	"os"
	"testing"
)

// End-to-end Postgres CDC: set up a slot, stream inserts/updates/deletes from
// the source's WAL, apply them to a destination, and resume from the saved
// position on the next drain. Needs a wal_level=logical Postgres and a role
// with REPLICATION.
//
//	BROKOLI_TEST_CDC_PG_URL=postgres://postgres:cdc@localhost:55433/cdc?sslmode=disable \
//	  go test ./engine/ -run TestPostgresCDCEndToEnd -count=1
func TestPostgresCDCEndToEnd(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_CDC_PG_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_CDC_PG_URL not set")
	}
	ctx := context.Background()
	db := openFor(t, uri)

	// A clean source table and a matching destination. Drop any slot/publication
	// a previous run left behind.
	src := newPGCDCSource(uri, cdcNames{slot: "brk_cdc_test_slot", pub: "brk_cdc_test_pub"})
	_ = src.Drop(ctx)
	for _, s := range []string{
		`DROP TABLE IF EXISTS cdc_src`,
		`DROP TABLE IF EXISTS cdc_dst`,
		`CREATE TABLE cdc_src (id int PRIMARY KEY, name text)`,
		`CREATE TABLE cdc_dst (id int PRIMARY KEY, name text)`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = src.Drop(ctx)
		db.Exec(`DROP TABLE IF EXISTS cdc_src`)
		db.Exec(`DROP TABLE IF EXISTS cdc_dst`)
	})

	// Set up capture BEFORE the changes, so the slot holds every one of them.
	startPos, created, err := src.EnsureSetup(ctx, []string{"cdc_src"})
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	if !created || startPos == "" {
		t.Fatalf("expected a fresh slot with a start position, got created=%v pos=%q", created, startPos)
	}

	keys := []string{"id"}
	apply := func(label, from string) string {
		dest, err := changeApplier{uri: uri, dialect: "postgres", table: "cdc_dst", keyColumns: keys}.begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer dest.close()
		newPos, err := src.Drain(ctx, from, 1000, func(events []ChangeEvent) error { return dest.write(ctx, events) })
		if err != nil {
			t.Fatalf("%s drain: %v", label, err)
		}
		if err := dest.commit(); err != nil {
			t.Fatalf("%s apply: %v", label, err)
		}
		return newPos
	}

	// First change-set: two inserts, one update, one delete.
	for _, s := range []string{
		`INSERT INTO cdc_src VALUES (1,'alpha'),(2,'bravo')`,
		`UPDATE cdc_src SET name='alpha2' WHERE id=1`,
		`DELETE FROM cdc_src WHERE id=2`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	pos := apply("batch1", startPos)

	assertRows(t, db, "cdc_dst", map[int]string{1: "alpha2"}) // id=2 was deleted

	// Resume from the saved position: only the new change is seen and applied.
	if _, err := db.Exec(`INSERT INTO cdc_src VALUES (3,'charlie')`); err != nil {
		t.Fatal(err)
	}
	pos2 := apply("batch2", pos)
	if pos2 == pos {
		t.Errorf("position did not advance on the second batch (%s)", pos2)
	}
	assertRows(t, db, "cdc_dst", map[int]string{1: "alpha2", 3: "charlie"})

	// A drain with no new changes returns the same position and applies nothing.
	apply("batch3-empty", pos2)
	assertRows(t, db, "cdc_dst", map[int]string{1: "alpha2", 3: "charlie"})
}

// assertRows checks the destination table holds exactly the wanted id -> name
// rows, so both a missing row (a lost change) and a stray row (a delete that
// did not apply) fail.
func assertRows(t *testing.T, db *sql.DB, table string, want map[int]string) {
	t.Helper()
	rows, err := db.Query("SELECT id, name FROM " + table + " ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[int]string{}
	for rows.Next() {
		var id int
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			t.Fatal(err)
		}
		got[id] = name
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("%s has %d rows, want %d: got=%v want=%v", table, len(got), len(want), got, want)
	}
	for id, name := range want {
		if got[id] != name {
			t.Errorf("%s id=%d = %q, want %q", table, id, got[id], name)
		}
	}
}
