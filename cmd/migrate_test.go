package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

func openCopyStore(t *testing.T, uri string) store.Store {
	t.Helper()
	s, err := openForCopy(uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// newPostgres is an empty schema of the test server.
func newPostgres(t *testing.T) string {
	t.Helper()
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL is not set")
	}
	db, err := sql.Open("pgx", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	name := fmt.Sprintf("copy_%d", time.Now().UnixNano())
	if _, err := db.Exec("CREATE SCHEMA " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db, err := sql.Open("pgx", uri)
		if err != nil {
			t.Error(err)
			return
		}
		defer db.Close()
		if _, err := db.Exec("DROP SCHEMA " + name + " CASCADE"); err != nil {
			t.Error(err)
		}
	})
	separator := "?"
	if strings.Contains(uri, "?") {
		separator = "&"
	}
	return uri + separator + "search_path=" + name
}

// fillEveryColumn gives every table one row with something in every column.
// All text is "x", so every foreign key finds its row.
func fillEveryColumn(t *testing.T, db *sql.DB) {
	t.Helper()
	rows, err := db.Query(`SELECT table_name, string_agg(quote_ident(column_name), ', ' ORDER BY ordinal_position),
		string_agg(CASE data_type WHEN 'text' THEN '''x''' WHEN 'boolean' THEN 'true' WHEN 'jsonb' THEN '''{"a": [1, "é"]}'''
			WHEN 'bytea' THEN '''\x00ff10''' WHEN 'real' THEN '1.5'
			WHEN 'timestamp with time zone' THEN '''2026-01-02 03:04:05.123456+02''' ELSE '7' END, ', ' ORDER BY ordinal_position)
		FROM information_schema.columns WHERE table_schema = current_schema() AND table_name <> 'schema_migrations' GROUP BY table_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	pending := map[string]string{}
	for rows.Next() {
		var table, columns, values string
		if err := rows.Scan(&table, &columns, &values); err != nil {
			t.Fatal(err)
		}
		pending[table] = fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", table, columns, values)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// A child waits for its parent.
	for len(pending) > 0 {
		var failed error
		before := len(pending)
		for table, insert := range pending {
			if _, err := db.Exec("DELETE FROM " + table); err != nil {
				failed = err
			} else if _, err := db.Exec(insert); err != nil {
				failed = fmt.Errorf("%s: %w", insert, err)
			} else {
				delete(pending, table)
			}
		}
		if len(pending) == before {
			t.Fatal(failed)
		}
	}
}

func contents(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	var tables []string
	rows, err := db.Query(`SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema()`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, table)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	all := map[string]string{}
	for _, table := range tables {
		var text string
		if err := db.QueryRow(`SELECT coalesce(string_agg(t::text, chr(10) ORDER BY t::text), '') FROM ` + table + ` t`).Scan(&text); err != nil {
			t.Fatal(err)
		}
		all[table] = text
	}
	return all
}

// Every column of every table survives the way to SQLite and back. A column
// that a migration adds to one of the two databases only fails here.
func TestMigrateCopiesEveryColumn(t *testing.T) {
	ctx := context.Background()
	from, back := openCopyStore(t, newPostgres(t)), openCopyStore(t, newPostgres(t))
	file := openCopyStore(t, filepath.Join(t.TempDir(), "copy.db"))
	fromDB, backDB := from.RawDB().(*sql.DB), back.RawDB().(*sql.DB)
	fillEveryColumn(t, fromDB)
	// SQLite has no such column, and nothing reads it. A value in it is
	// refused rather than dropped.
	_, err := store.CopyAll(ctx, from, file, store.CopyOptions{})
	if err == nil || !strings.Contains(err.Error(), "connections.org_id") {
		t.Fatalf("a column SQLite does not have: %v", err)
	}
	execAll(t, fromDB, `UPDATE connections SET org_id = DEFAULT`, `UPDATE pipelines SET enabled = false`)

	if _, err := store.CopyAll(ctx, from, file, store.CopyOptions{}); err != nil {
		t.Fatal(err)
	}
	fileDB := file.RawDB().(*sql.DB)
	var created string
	if err := fileDB.QueryRow(`SELECT created_at || '' FROM pipelines`).Scan(&created); err != nil || created != "2026-01-02T01:04:05.123456000Z" {
		t.Errorf("SQLite has the time as %q, %v, which does not sort with the others", created, err)
	}
	// What older versions left in SQLite, and what it means in Postgres.
	execAll(t, fileDB, `UPDATE node_runs SET started_at = ''`, `UPDATE run_events SET payload = ''`, `UPDATE logs SET message = 'x' || char(0)`,
		`UPDATE node_previews SET rows = '[{"a": "x\u0000", "b": "\\u0000"}]'`)
	execAll(t, fromDB, `UPDATE node_runs SET started_at = NULL`, `UPDATE run_events SET payload = DEFAULT`,
		`UPDATE logs SET message = 'x' || chr(65533)`, `UPDATE node_previews SET rows = '[{"a": "x\ufffd", "b": "\\u0000"}]'`)
	if _, err := store.CopyAll(ctx, file, back, store.CopyOptions{}); err != nil {
		t.Fatal(err)
	}
	want, got := contents(t, fromDB), contents(t, backDB)
	stay := []string{"schema_migrations", "scheduler_leader", "connection_slots", "generator_answers"}
	for table, rows := range want {
		if slices.Contains(stay, table) {
			continue
		}
		if rows == "" {
			t.Errorf("%s: the test wrote nothing", table)
		}
		if got[table] != rows {
			t.Errorf("%s:\n got %s\nwant %s", table, got[table], rows)
		}
	}
	// The next row gets the next number, not one that is taken.
	var id int64
	if err := backDB.QueryRow(`INSERT INTO logs (run_id, node_id, level, message, timestamp) VALUES ('x', '', '', '', now()) RETURNING id`).Scan(&id); err != nil || id != 8 {
		t.Errorf("the next log is number %d, %v; want 8", id, err)
	}
}

func execAll(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, stmt := range statements {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

func TestMigrateRefusesATableItDoesNotKnow(t *testing.T) {
	dir := t.TempDir()
	from, to := openCopyStore(t, filepath.Join(dir, "from.db")), openCopyStore(t, filepath.Join(dir, "to.db"))
	db := from.RawDB().(*sql.DB)
	execAll(t, db, `CREATE TABLE extra (id TEXT)`)
	if _, err := store.CopyAll(context.Background(), from, to, store.CopyOptions{}); err != nil {
		t.Errorf("an empty one: %v", err)
	}
	execAll(t, db, `INSERT INTO extra VALUES ('1')`)
	if _, err := store.CopyAll(context.Background(), from, to, store.CopyOptions{}); err == nil || !strings.Contains(err.Error(), "table extra has 1 rows") {
		t.Errorf("one with a row: %v", err)
	}
}

func newPipeline(t *testing.T, s store.Store, id string) {
	t.Helper()
	if err := s.CreatePipeline(&models.Pipeline{ID: id, Name: id, CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateReplacesATargetInUseOnlyWhenAsked(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	from, to := openCopyStore(t, filepath.Join(dir, "from.db")), openCopyStore(t, filepath.Join(dir, "to.db"))
	newPipeline(t, from, "new")
	newPipeline(t, to, "old")
	ids := func() string {
		all, err := to.ListPipelines()
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, p := range all {
			ids = append(ids, p.ID)
		}
		return strings.Join(ids, ",")
	}

	if _, err := store.CopyAll(ctx, from, to, store.CopyOptions{}); !errors.Is(err, store.ErrTargetNotEmpty) || ids() != "old" {
		t.Errorf("without --overwrite: %v, and the target has %q", err, ids())
	}
	tables, err := store.CopyAll(ctx, from, to, store.CopyOptions{Overwrite: true, DryRun: true})
	if err != nil || len(tables) == 0 || ids() != "old" {
		t.Errorf("a dry run: %v, %v, and the target has %q", tables, err, ids())
	}
	if _, err := store.CopyAll(ctx, from, to, store.CopyOptions{Overwrite: true}); err != nil || ids() != "new" {
		t.Errorf("with --overwrite: %v, and the target has %q", err, ids())
	}
}

// More rows than one statement can write.
func TestMigrateCopiesLargeTables(t *testing.T) {
	dir := t.TempDir()
	from, to := openCopyStore(t, filepath.Join(dir, "from.db")), openCopyStore(t, filepath.Join(dir, "to.db"))
	const n = 20_001
	execAll(t, from.RawDB().(*sql.DB), fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
		INSERT INTO settings (key, value) SELECT 'key-' || i, i FROM n`, n-1))
	if _, err := store.CopyAll(context.Background(), from, to, store.CopyOptions{}); err != nil {
		t.Fatal(err)
	}
	var rows, sum int
	if err := to.RawDB().(*sql.DB).QueryRow(`SELECT count(*), sum(CAST(value AS INTEGER)) FROM settings WHERE key LIKE 'key-%'`).Scan(&rows, &sum); err != nil {
		t.Fatal(err)
	}
	if rows != n || sum != n*(n-1)/2 {
		t.Errorf("%d rows with the sum %d", rows, sum)
	}
}

// What cannot be copied leaves the target as it was, and the command fails.
func TestAFailedMigrateChangesNothing(t *testing.T) {
	dir := t.TempDir()
	fromPath, toPath := filepath.Join(dir, "from.db"), filepath.Join(dir, "to.db")
	from, to := openCopyStore(t, fromPath), openCopyStore(t, toPath)
	newPipeline(t, from, "new")
	newPipeline(t, to, "old")
	db := from.RawDB().(*sql.DB)
	// A run without its pipeline, which the target's foreign key refuses.
	execAll(t, db, `PRAGMA foreign_keys = OFF`, `INSERT INTO runs (id, pipeline_id, status) VALUES ('r', 'gone', 'success')`, `PRAGMA foreign_keys = ON`)
	run := func(args ...string) error {
		t.Cleanup(func() { migrateOverwrite, migrateDryRun = false, false })
		rootCmd.SetArgs(append([]string{"migrate"}, args...))
		rootCmd.SetOut(&bytes.Buffer{})
		rootCmd.SetErr(&bytes.Buffer{})
		return rootCmd.Execute()
	}
	if err := run("--from", fromPath, "--to", toPath, "--overwrite"); err == nil || !strings.Contains(err.Error(), "nothing was copied: copy runs") {
		t.Errorf("error = %v", err)
	}
	if p, err := to.GetPipeline("old"); err != nil || p == nil {
		t.Errorf("the target lost its pipeline: %v", err)
	}
	missing := filepath.Join(dir, "typo.db")
	if err := run("--from", missing, "--to", toPath, "--overwrite"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a source that does not exist: %v", err)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("the command created the missing source")
	}
}
