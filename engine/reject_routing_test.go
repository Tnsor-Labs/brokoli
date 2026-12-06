package engine

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// A managed sync must keep the rows the destination accepts and quarantine
// the ones it rejects, rather than failing the whole run on one poison row.
// Proven end to end on SQLite: a CHECK constraint rejects one row of three;
// the run succeeds, the two good rows land, and the rejected row is captured
// in <table>_rejects with its values.
func TestMigrateRoutesRejectedRows(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.db")
	dstPath := filepath.Join(dir, "dst.db")

	src := openFor(t, srcPath)
	mustExec(t, src, `CREATE TABLE t (id INTEGER PRIMARY KEY, val TEXT)`)
	mustExec(t, src, `INSERT INTO t (id, val) VALUES (1,'ok'),(2,'BAD'),(3,'fine')`)

	// The destination exists with a CHECK the middle row breaks. create_table
	// is idempotent (#1078), so the sync leaves this table and its constraint
	// in place.
	dst := openFor(t, dstPath)
	mustExec(t, dst, `CREATE TABLE t (id INTEGER PRIMARY KEY, val TEXT CHECK (val <> 'BAD'))`)

	st, err := storetest.NewSQLiteStore(filepath.Join(dir, "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng := drainEngineOnCleanup(t, NewEngine(st))

	now := time.Now().UTC()
	p := &models.Pipeline{
		ID: "rej-1", Name: "rej", Enabled: true,
		Nodes: []models.Node{{
			ID: "m", Type: models.NodeTypeMigrate, Name: "t",
			Config: map[string]interface{}{
				"source_uri": srcPath, "source_query": "SELECT * FROM t",
				"dest_uri": dstPath, "dest_table": "t",
				"mode": "upsert", "key_columns": []interface{}{"id"}, "create_table": true,
				"route_rejects": true,
			},
		}},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := st.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}

	if r := mustRun(t, eng, p.ID); r.Status != models.RunStatusSuccess {
		t.Fatalf("run must succeed despite a poison row: status=%s err=%s", r.Status, r.Error)
	}
	// Two good rows landed.
	if n := count(t, dst, "t"); n != 2 {
		t.Fatalf("destination has %d rows, want 2 (the poison row must not be there)", n)
	}
	if v := scalar(t, dst, `SELECT val FROM t WHERE id=1`); v != "ok" {
		t.Errorf("id=1 val=%q, want ok", v)
	}
	if v := scalar(t, dst, `SELECT val FROM t WHERE id=3`); v != "fine" {
		t.Errorf("id=3 val=%q, want fine", v)
	}
	// The rejected row is quarantined with its values and a reason.
	if n := count(t, dst, "t_rejects"); n != 1 {
		t.Fatalf("t_rejects has %d rows, want 1", n)
	}
	row := scalar(t, dst, `SELECT brk_row FROM t_rejects`)
	if row == "" || !strings.Contains(row, "BAD") {
		t.Errorf("quarantined row payload = %q, want it to contain the rejected value BAD", row)
	}
	reason := scalar(t, dst, `SELECT brk_error FROM t_rejects`)
	if reason == "" {
		t.Error("quarantined row has no error reason")
	}
}
