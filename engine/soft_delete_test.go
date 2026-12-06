package engine

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

// A full-refresh soft-delete sync keeps rows that leave the source, stamping
// them deleted instead of dropping them, and un-deletes a row that comes back.
func TestSoftDeleteFullRefresh(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.db")
	dstPath := filepath.Join(dir, "dst.db")

	src := openFor(t, srcPath)
	mustExec(t, src, `CREATE TABLE s (id INTEGER PRIMARY KEY, name TEXT)`)
	mustExec(t, src, `INSERT INTO s (id, name) VALUES (1,'a'),(2,'b'),(3,'c')`)

	eng, st := reconcileEngine(t, dir)
	p := migratePipeline("sd-1", "SELECT * FROM s", "dst", "overwrite", nil)
	p.Nodes[0].Config["source_uri"] = srcPath
	p.Nodes[0].Config["dest_uri"] = dstPath
	p.Nodes[0].Config["key_columns"] = []interface{}{"id"}
	p.Nodes[0].Config["delete_policy"] = "soft_delete"
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}

	dst := openFor(t, dstPath)
	state := func(id string) string {
		return scalar(t, dst, `SELECT CASE WHEN __brokoli_deleted_at IS NULL THEN 'live' ELSE 'deleted' END FROM dst WHERE id=`+id)
	}

	// Run 1: all three land, none deleted.
	if r, err := eng.RunPipeline(p.ID); err != nil || r.Status != models.RunStatusSuccess {
		t.Fatalf("run 1: %+v err=%v", r, err)
	}
	if n := count(t, dst, "dst"); n != 3 {
		t.Fatalf("after run 1: %d rows, want 3", n)
	}
	if v := scalar(t, dst, `SELECT count(*) FROM dst WHERE __brokoli_deleted_at IS NOT NULL`); v != "0" {
		t.Fatalf("run 1 should delete nothing, got %s deleted", v)
	}

	// Remove id=2 at the source. Run 2: id=2 stays, marked deleted; others live.
	mustExec(t, src, `DELETE FROM s WHERE id=2`)
	if r, err := eng.RunPipeline(p.ID); err != nil || r.Status != models.RunStatusSuccess {
		t.Fatalf("run 2: %+v err=%v", r, err)
	}
	if n := count(t, dst, "dst"); n != 3 {
		t.Errorf("after run 2: %d rows, want 3 (deleted rows are kept)", n)
	}
	if state("2") != "deleted" {
		t.Errorf("id=2 should be marked deleted after it left the source")
	}
	if state("1") != "live" || state("3") != "live" {
		t.Errorf("ids 1 and 3 should stay live")
	}

	// id=2 comes back. Run 3: it is un-deleted and carries its new value.
	mustExec(t, src, `INSERT INTO s (id, name) VALUES (2,'b2')`)
	if r, err := eng.RunPipeline(p.ID); err != nil || r.Status != models.RunStatusSuccess {
		t.Fatalf("run 3: %+v err=%v", r, err)
	}
	if state("2") != "live" {
		t.Errorf("id=2 should be un-deleted after it returns")
	}
	if v := scalar(t, dst, `SELECT name FROM dst WHERE id=2`); v != "b2" {
		t.Errorf("id=2 should carry its new value, got %q", v)
	}
}

// Soft delete refuses an incremental sync: it cannot see deletions.
func TestSoftDeleteRefusesIncremental(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.db")
	dstPath := filepath.Join(dir, "dst.db")
	src := openFor(t, srcPath)
	mustExec(t, src, `CREATE TABLE s (id INTEGER PRIMARY KEY, ts TEXT)`)
	mustExec(t, src, `INSERT INTO s VALUES (1,'2026-01-01')`)
	eng, st := reconcileEngine(t, dir)
	p := migratePipeline("sd-inc", "SELECT * FROM s", "dst", "upsert", nil)
	p.Nodes[0].Config["source_uri"] = srcPath
	p.Nodes[0].Config["dest_uri"] = dstPath
	p.Nodes[0].Config["key_columns"] = []interface{}{"id"}
	p.Nodes[0].Config["incremental"] = true
	p.Nodes[0].Config["cursor_column"] = "ts"
	p.Nodes[0].Config["delete_policy"] = "soft_delete"
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	r, _ := eng.RunPipeline(p.ID)
	if r == nil || r.Status != models.RunStatusFailed {
		t.Fatalf("incremental soft delete should fail, got %+v", r)
	}
}

// Soft delete on a real Postgres source+destination, which takes the typed
// create-table path (the source reports column types). This covers the case
// the SQLite test cannot: the tombstone column has no source type, so the
// typed DDL must still be given one. Gated on a live Postgres.
//
//	BROKOLI_TEST_POSTGRES_URL=postgres://user:pw@host:5432/db?sslmode=disable \
//	  go test ./engine/ -run TestSoftDeleteFullRefreshPostgres -count=1
func TestSoftDeleteFullRefreshPostgres(t *testing.T) {
	pg := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if pg == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	db := openFor(t, pg)
	db.Exec("DROP TABLE IF EXISTS sd_src")
	db.Exec("DROP TABLE IF EXISTS sd_dst")
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS sd_src"); db.Exec("DROP TABLE IF EXISTS sd_dst") })
	if _, err := db.Exec("CREATE TABLE sd_src (id bigint PRIMARY KEY, name text)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO sd_src VALUES (1,'alpha'),(2,'bravo'),(3,'charlie')"); err != nil {
		t.Fatal(err)
	}

	eng, st := reconcileEngine(t, t.TempDir())
	p := migratePipeline("sd-pg", "SELECT * FROM sd_src", "sd_dst", "overwrite", nil)
	p.Nodes[0].Config["source_uri"] = pg
	p.Nodes[0].Config["dest_uri"] = pg
	p.Nodes[0].Config["key_columns"] = []interface{}{"id"}
	p.Nodes[0].Config["delete_policy"] = "soft_delete"
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}

	state := func(id string) string {
		return scalar(t, db, `SELECT CASE WHEN __brokoli_deleted_at IS NULL THEN 'live' ELSE 'deleted' END FROM sd_dst WHERE id=`+id)
	}

	if r, err := eng.RunPipeline(p.ID); err != nil || r.Status != models.RunStatusSuccess {
		t.Fatalf("run 1: %+v err=%v", r, err)
	}
	if v := scalar(t, db, `SELECT count(*) FROM sd_dst WHERE __brokoli_deleted_at IS NOT NULL`); v != "0" {
		t.Fatalf("run 1 should delete nothing, got %s", v)
	}

	if _, err := db.Exec("DELETE FROM sd_src WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	if r, err := eng.RunPipeline(p.ID); err != nil || r.Status != models.RunStatusSuccess {
		t.Fatalf("run 2: %+v err=%v", r, err)
	}
	if v := scalar(t, db, `SELECT count(*) FROM sd_dst`); v != "3" {
		t.Errorf("after run 2: %s rows, want 3 (deleted rows kept)", v)
	}
	if state("2") != "deleted" {
		t.Errorf("id=2 should be marked deleted")
	}
	if state("1") != "live" || state("3") != "live" {
		t.Errorf("ids 1 and 3 should stay live")
	}

	if _, err := db.Exec("INSERT INTO sd_src VALUES (2,'bravo2')"); err != nil {
		t.Fatal(err)
	}
	if r, err := eng.RunPipeline(p.ID); err != nil || r.Status != models.RunStatusSuccess {
		t.Fatalf("run 3: %+v err=%v", r, err)
	}
	if state("2") != "live" {
		t.Errorf("id=2 should be un-deleted after it returns")
	}
	if v := scalar(t, db, `SELECT name FROM sd_dst WHERE id=2`); v != "bravo2" {
		t.Errorf("id=2 should carry its new value, got %q", v)
	}
}
