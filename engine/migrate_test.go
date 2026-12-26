package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

// An overwrite that is written in several chunks clears the table once, before
// the first, and not again before each of the others.
func TestMigrateOverwritesOnceForAllChunks(t *testing.T) {
	uri := "sqlite://" + filepath.Join(t.TempDir(), "db.db")
	db := openFor(t, uri)
	mustExec(t, db, "CREATE TABLE src (id INTEGER PRIMARY KEY)")
	mustExec(t, db, "INSERT INTO src VALUES (1), (2), (3), (4), (5)")
	mustExec(t, db, "CREATE TABLE dst (id INTEGER)")
	mustExec(t, db, "INSERT INTO dst VALUES (99)")
	run := runCreate(t, "migrate", uri, "SELECT id FROM src", uri, "dst", map[string]any{"mode": "overwrite", "chunk_size": 2})
	if run.Status != models.RunStatusSuccess {
		t.Fatal(run.Error)
	}
	if got := scalar(t, db, "SELECT group_concat(id) FROM (SELECT id FROM dst ORDER BY id)"); got != "1,2,3,4,5" {
		t.Errorf("the table has %s, want the five rows of the source", got)
	}
}

// The mark of an incremental migrate only advances past rows that were
// written. Otherwise the next run would leave them out, and nobody would know.
func TestFailedMigrateKeepsItsMark(t *testing.T) {
	uri := "sqlite://" + filepath.Join(t.TempDir(), "db.db")
	db := openFor(t, uri)
	mustExec(t, db, "CREATE TABLE src (id INTEGER PRIMARY KEY, v TEXT)")
	mustExec(t, db, "INSERT INTO src VALUES (1, 'good')")
	mustExec(t, db, "CREATE TABLE dst (id INTEGER PRIMARY KEY, v TEXT CHECK (v <> 'bad'))")
	eng, st := newExecCtxTestEngine(t)
	p := &models.Pipeline{ID: "mark", Name: "mark", Enabled: true, Nodes: []models.Node{{
		ID: "m", Name: "Copy", Type: models.NodeTypeMigrate, Config: map[string]any{
			"source_uri": uri, "source_query": "SELECT * FROM src", "dest_uri": uri, "dest_table": "dst",
			"mode": "upsert", "key_columns": []any{"id"}, "incremental": true, "cursor_column": "id",
		},
	}}}
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	check := func(status models.RunStatus, mark string) {
		t.Helper()
		run, _ := eng.RunPipeline(p.ID)
		if run == nil || run.Status != status {
			t.Fatalf("run = %+v, want it to be %s", run, status)
		}
		if got, _, _ := st.GetNodeWatermark(p.ID, "m"); got != mark {
			t.Errorf("the mark is %q, want %q", got, mark)
		}
	}
	check(models.RunStatusSuccess, "1")
	mustExec(t, db, "INSERT INTO src VALUES (2, 'bad')")
	check(models.RunStatusFailed, "1")
	mustExec(t, db, "UPDATE src SET v = 'fixed' WHERE id = 2")
	check(models.RunStatusSuccess, "2")
	if got := scalar(t, db, "SELECT v FROM dst WHERE id = 2"); got != "fixed" {
		t.Errorf("the row that failed first is %q now", got)
	}
}

// dedup_policy "fail" stops a migrate whose source has a key twice.
func TestMigrateStopsOnTwoRowsWithOneKey(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	source := "sqlite://" + filepath.Join(t.TempDir(), "source.db")
	src := openFor(t, source)
	mustExec(t, src, "CREATE TABLE src (id INTEGER, v TEXT)")
	mustExec(t, src, "INSERT INTO src VALUES (1, 'a'), (1, 'b')")
	db := openFor(t, uri)
	mustExec(t, db, "DROP TABLE IF EXISTS migrate_twice")
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE migrate_twice") })
	for policy, want := range map[string]models.RunStatus{"fail": models.RunStatusFailed, "": models.RunStatusSuccess} {
		mustExec(t, db, "DROP TABLE IF EXISTS migrate_twice")
		mustExec(t, db, "CREATE TABLE migrate_twice (id BIGINT PRIMARY KEY, v TEXT)")
		run := runCreate(t, "migrate", source, "SELECT * FROM src", uri, "migrate_twice", map[string]any{
			"mode": "upsert", "key_columns": []any{"id"}, "dedup_policy": policy, "create_table": false,
		})
		if run.Status != want {
			t.Errorf("with the policy %q the run is %s: %s", policy, run.Status, run.Error)
		}
		if policy == "fail" && !strings.Contains(run.Error, "duplicate-key policy") {
			t.Errorf("the error does not say why: %s", run.Error)
		}
	}
}

// The name of a column that comes out of the source is checked before it is
// part of the statement that creates the table.
func TestMigrateRefusesAColumnNameThatIsNoName(t *testing.T) {
	uri := "sqlite://" + filepath.Join(t.TempDir(), "db.db")
	db := openFor(t, uri)
	run := runCreate(t, "migrate", uri, "SELECT 1 AS [a\"b]", uri, "dst", nil)
	if run.Status != models.RunStatusFailed || !strings.Contains(run.Error, "identifier") {
		t.Errorf("the run is %s: %s", run.Status, run.Error)
	}
	if n := count(t, db, "sqlite_master"); n != 0 {
		t.Error("the run created the table before it refused the name")
	}
}
