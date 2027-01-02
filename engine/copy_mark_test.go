package engine

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// copyBed is a pipeline that copies a table of five rows into an empty
// database, reading forward on id.
type copyBed struct {
	t        *testing.T
	src, dst *sql.DB
	store    store.Store
	eng      *Engine
	pipe     *models.Pipeline
}

func newCopyBed(t *testing.T) *copyBed {
	t.Helper()
	dir := t.TempDir()
	srcPath, dstPath := filepath.Join(dir, "src.db"), filepath.Join(dir, "dst.db")
	b := &copyBed{t: t, src: openFor(t, srcPath), dst: openFor(t, dstPath)}
	for _, table := range []string{"t", "u"} {
		mustExec(t, b.src, `CREATE TABLE `+table+` (id INTEGER PRIMARY KEY, seen INTEGER, val TEXT)`)
		mustExec(t, b.src, `INSERT INTO `+table+` VALUES (1,50,'a'),(2,40,'b'),(3,30,'c'),(4,20,'d'),(5,10,'e')`)
	}
	st, err := storetest.NewSQLiteStore(filepath.Join(dir, "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	b.store, b.eng = st, drainEngineOnCleanup(t, NewEngine(st))
	now := time.Now().UTC()
	b.pipe = &models.Pipeline{
		ID: "copy", Name: "copy", Enabled: true, CreatedAt: now, UpdatedAt: now,
		Params: map[string]string{"day": "1"},
		Nodes: []models.Node{{
			ID: "m", Type: models.NodeTypeMigrate, Name: "orders",
			Config: map[string]any{
				"source_uri": srcPath, "source_query": "SELECT * FROM t", "source_table": "t",
				"dest_uri": dstPath, "dest_table": "t",
				"mode": "upsert", "key_columns": []any{"id"}, "create_table": true,
				"incremental": true, "cursor_column": "id",
			},
		}},
	}
	if err := st.CreatePipeline(b.pipe); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *copyBed) run() {
	b.t.Helper()
	if r := mustRun(b.t, b.eng, b.pipe.ID); r.Status != models.RunStatusSuccess {
		b.t.Fatalf("run: %s", r.Error)
	}
}

func (b *copyBed) set(key string, value any) {
	b.t.Helper()
	b.pipe.Nodes[0].Config[key] = value
	if err := b.store.UpdatePipeline(b.pipe); err != nil {
		b.t.Fatal(err)
	}
}

// What a node has copied says nothing about another copy. Going on from the
// old mark would leave rows out, and the run would succeed.
func TestACopyThatChangedStartsFromTheBeginning(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(b *copyBed)
		table  string
	}{
		"another table is read": {func(b *copyBed) {
			b.set("source_query", "SELECT id, seen, val || '!' AS val FROM u")
			mustExec(b.t, b.dst, `DELETE FROM t`)
		}, "t"},
		"another column tells what is new": {func(b *copyBed) {
			b.set("cursor_column", "seen") // the mark of id is 5, the lowest seen is 10
			mustExec(b.t, b.dst, `DELETE FROM t`)
			mustExec(b.t, b.src, `UPDATE t SET seen = seen - 9`)
		}, "t"},
		"another table is written": {func(b *copyBed) { b.set("dest_table", "other") }, "other"},
		"the table is gone":        {func(b *copyBed) { mustExec(b.t, b.dst, `DROP TABLE t`) }, "t"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newCopyBed(t)
			b.run()
			tc.change(b)
			b.run()
			if n := count(t, b.dst, tc.table); n != 5 {
				t.Errorf("%d rows in %s, want all 5", n, tc.table)
			}
			// It goes on from there, and does not start over each time.
			mustExec(t, b.dst, `DELETE FROM `+tc.table+` WHERE id = 3`)
			b.run()
			if n := count(t, b.dst, tc.table); n != 4 {
				t.Errorf("%d rows after the next run, want 4: it read everything again", n)
			}
		})
	}
}

// Only what is copied counts. A run that reads everything again for a change
// of something else costs hours on a large table.
func TestTheSameCopyGoesOnFromItsMark(t *testing.T) {
	for name, change := range map[string]func(b *copyBed){
		"nothing changed":       func(*copyBed) {},
		"a setting of the work": func(b *copyBed) { b.set("chunk_size", 2) },
		"a mark of an earlier version": func(b *copyBed) {
			b.forget("m@copies")
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newCopyBed(t)
			b.run()
			change(b)
			mustExec(t, b.dst, `DELETE FROM t WHERE id = 3`)
			b.run()
			if n := count(t, b.dst, "t"); n != 4 {
				t.Errorf("%d rows, want 4: it read everything again", n)
			}
			b.set("dest_table", "other")
			b.run()
			if n := count(t, b.dst, "other"); n != 5 {
				t.Errorf("%d rows in the new table, want all 5", n)
			}
		})
	}
}

func (b *copyBed) forget(node string) {
	b.t.Helper()
	if err := b.store.DeleteNodeWatermark(b.pipe.ID, node); err != nil {
		b.t.Fatal(err)
	}
}

// The name of a table can have the date of the run in it. It is one setting,
// and each day's table gets what is new that day.
func TestACopyIsWhatThePipelineSaysNotWhatItBecomes(t *testing.T) {
	b := newCopyBed(t)
	b.set("dest_table", "t_${param.day}")
	b.run()
	mustExec(t, b.src, `INSERT INTO t VALUES (6,60,'f')`)
	b.pipe.Params["day"] = "2"
	if err := b.store.UpdatePipeline(b.pipe); err != nil {
		t.Fatal(err)
	}
	mustExec(t, b.dst, `CREATE TABLE t_2 (id INTEGER PRIMARY KEY, seen INTEGER, val TEXT)`)
	b.run()
	if n := count(t, b.dst, "t_2"); n != 2 {
		t.Errorf("%d rows, want the 2 from the mark on", n)
	}
}

// failingMarks fails the write of one key.
type failingMarks struct {
	nodeWatermarkStore
	key string
}

var errMarks = errors.New("the store is away")

func (s failingMarks) SetNodeWatermark(pipelineID, nodeID, value string) error {
	if nodeID == s.key {
		return errMarks
	}
	return s.nodeWatermarkStore.SetNodeWatermark(pipelineID, nodeID, value)
}

// A process can stop between the two writes. What it leaves must make the next
// run read too much, never too little.
func TestAMarkLeftHalfWrittenStartsOver(t *testing.T) {
	for _, key := range []string{"m", "m@copies"} {
		t.Run(key, func(t *testing.T) {
			b := newCopyBed(t)
			b.run()
			b.set("dest_table", "other")
			m := b.mark()
			m.store = failingMarks{m.store, key}
			if err := m.advance("99"); !errors.Is(err, errMarks) {
				t.Fatalf("advance: %v", err)
			}
			if _, anew, err := b.mark().read(); err != nil || anew != copyChanged {
				t.Errorf("read: %q, %v; want %q", anew, err, copyChanged)
			}
		})
	}
}

// A mark that an earlier version kept is taken over when it is read. A capture
// without changes reads it and never writes it, and may be changed after that.
func TestAMarkOfAnEarlierVersionIsNoted(t *testing.T) {
	b := newCopyBed(t)
	b.run()
	b.forget("m@copies")
	if mark, anew, err := b.mark().read(); err != nil || anew != "" || mark != "5" {
		t.Fatalf("read: %q, %q, %v; want to go on from 5", mark, anew, err)
	}
	b.set("dest_table", "other")
	if _, anew, err := b.mark().read(); err != nil || anew != copyChanged {
		t.Errorf("read: %q, %v; want %q", anew, err, copyChanged)
	}
}

func (b *copyBed) mark() *copyMark {
	return &copyMark{
		store: b.store.(nodeWatermarkStore), pipelineID: b.pipe.ID, nodeID: "m",
		copies: whatIsCopied(b.pipe.Nodes[0].Config), tableGone: func() bool { return false },
	}
}

func TestWhatIsCopied(t *testing.T) {
	base := func() map[string]any {
		return map[string]any{
			"source_uri": "postgres://ann:one@db/shop", "source_table": "t", "source_query": "SELECT 1",
			"dest_conn_id": "wh", "dest_table": "t", "cursor_column": "id",
		}
	}
	for name, tc := range map[string]struct {
		key   string
		value any
		same  bool
	}{
		"password":         {"source_uri", "postgres://ann:two@db/shop", true},
		"chunk size":       {"chunk_size", 5, true},
		"source database":  {"source_uri", "postgres://ann:one@db/other", false},
		"source host":      {"source_uri", "postgres://ann:one@new/shop", false},
		"source conn":      {"source_conn_id", "shop", false},
		"source table":     {"source_table", "u", false},
		"query":            {"source_query", "SELECT 2", false},
		"cursor":           {"cursor_column", "seen", false},
		"change log":       {"cdc", true, false},
		"destination":      {"dest_conn_id", "lake", false},
		"table written to": {"dest_table", "u", false},
	} {
		changed := base()
		changed[tc.key] = tc.value
		if same := whatIsCopied(changed) == whatIsCopied(base()); same != tc.same {
			t.Errorf("%s: the same copy = %v, want %v", name, same, tc.same)
		}
	}
}

// Change capture keeps a position in the log and not a value of a column, and
// loses as much when it goes on from the position of another copy.
func TestCDCCopiesIntoANewDestinationInFull(t *testing.T) {
	b := newCDCBed(t, map[string]string{"n": "cdc_moved"})
	t.Cleanup(func() { b.db.Exec(`DROP TABLE IF EXISTS cdc_moved_new`) })
	mustExec(t, b.db, `INSERT INTO cdc_moved VALUES (1,'a'),(2,'b')`)
	b.run()

	before := *b.pipe
	before.Nodes = []models.Node{b.pipe.Nodes[0]}
	before.Nodes[0].Config = cloneConfig(b.pipe.Nodes[0].Config)
	b.pipe.Nodes[0].Config["dest_table"] = "cdc_moved_new"
	if err := b.store.UpdatePipeline(b.pipe); err != nil {
		t.Fatal(err)
	}
	b.eng.ConnResolver.ReleaseCaptures(context.Background(), &before, b.pipe)
	b.run()
	if n := b.count(`SELECT count(*) FROM cdc_moved_new`); n != 2 {
		t.Errorf("%d rows in the new table, want 2", n)
	}

	mustExec(t, b.db, `DROP TABLE cdc_moved_new`)
	b.run()
	mustExec(t, b.db, `DELETE FROM cdc_moved WHERE id = 1`)
	mustExec(t, b.db, `INSERT INTO cdc_moved VALUES (3,'c')`)
	b.run()
	if n := b.count(`SELECT count(*) FROM cdc_moved_new WHERE id IN (2, 3)`); n != 2 || b.count(`SELECT count(*) FROM cdc_moved_new`) != 2 {
		t.Errorf("the table that was dropped does not follow the source")
	}
}
