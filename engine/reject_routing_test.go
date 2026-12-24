package engine

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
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
			Config: map[string]any{
				"source_uri": srcPath, "source_query": "SELECT * FROM t",
				"dest_uri": dstPath, "dest_table": "t",
				"mode": "upsert", "key_columns": []any{"id"}, "create_table": true,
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

// PostgreSQL copies without create_table never hold the rows, so they fail
// inside the bulk write. The rejected row is set aside there too: copied within
// one server, streamed from another database, and in partitions.
func TestMigrateRoutesRejectsOfABulkCopy(t *testing.T) {
	uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
	}
	pg := openFor(t, uri)
	elsewhere := filepath.Join(t.TempDir(), "src.db")
	for name, c := range map[string]struct {
		source string
		mode   string
		extra  map[string]any
	}{
		"within one server":   {uri, ModeUpsert, nil},
		"from another, added": {elsewhere, ModeAppend, nil},
		"from another, merge": {elsewhere, ModeUpsert, nil},
		"in partitions": {uri, ModeUpsert, map[string]any{
			"partition": map[string]any{"column": "id", "strategy": "numeric", "boundaries": []any{0.0, 2.0, 10.0}},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			from := "rej_" + strings.ReplaceAll(common.NewID(), "-", "")
			to := from + "_to"
			src := openFor(t, c.source)
			mustExec(t, src, "CREATE TABLE "+from+" (id BIGINT PRIMARY KEY, val TEXT)")
			mustExec(t, src, "INSERT INTO "+from+" VALUES (1,'ok'),(2,'BAD'),(3,'fine')")
			mustExec(t, pg, "CREATE TABLE "+to+" (id BIGINT PRIMARY KEY, val TEXT CHECK (val <> 'BAD'))")
			t.Cleanup(func() {
				_, _ = src.Exec("DROP TABLE " + from)
				_, _ = pg.Exec("DROP TABLE IF EXISTS " + to + ", " + to + "_rejects")
			})
			config := map[string]any{
				"source_uri": c.source, "source_query": "SELECT * FROM " + from,
				"dest_uri": uri, "dest_table": to, "mode": c.mode, "key_columns": []any{"id"},
			}
			maps.Copy(config, c.extra)
			nodes := []models.Node{{ID: "m", Name: "Copy", Type: models.NodeTypeMigrate, Config: config}}

			// Unless asked, a bad row fails the node and nothing is written.
			if c.extra == nil {
				if run, _ := runSQLRecordPipeline(t, nodes, nil); run.Status != models.RunStatusFailed || count(t, pg, to) != 0 {
					t.Fatalf("without route_rejects: %s with %d rows", run.Status, count(t, pg, to))
				}
			}
			config["route_rejects"] = true
			if run, _ := runSQLRecordPipeline(t, nodes, nil); run.Status != models.RunStatusSuccess {
				t.Fatal(run.Error)
			}
			if good, bad := count(t, pg, to), count(t, pg, to+"_rejects"); good != 2 || bad != 1 {
				t.Errorf("%d rows copied and %d set aside, want 2 and 1", good, bad)
			}
		})
	}
}

// A failed quality check names the checks that failed the node, not the ones
// that only warn.
func TestQualityErrorNamesOnlyBlockingChecks(t *testing.T) {
	path := writeCSV(t, t.TempDir(), "in.csv", "id,note\n1,\n1,\n")
	run, _ := runSQLRecordPipeline(t, []models.Node{
		{ID: "in", Name: "In", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": path}},
		{ID: "q", Name: "Q", Type: models.NodeTypeQualityCheck, Config: map[string]any{"rules": []any{
			map[string]any{"column": "id", "rule": "unique", "on_failure": "block"},
			map[string]any{"column": "note", "rule": "not_null", "on_failure": "warn"},
		}}},
	}, []models.Edge{{From: "in", To: "q"}})
	if !strings.Contains(run.Error, "1/2 checks failed") || !strings.Contains(run.Error, "unique(id)") || strings.Contains(run.Error, "not_null") {
		t.Errorf("run error = %q", run.Error)
	}
}
