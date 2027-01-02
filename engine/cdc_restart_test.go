package engine

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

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

// A capture that reads its table again, because somebody asked for it or its
// first run stopped before the end, has missed what was deleted since.
func TestCDCThatStartsAgainSeesWhatWasDeleted(t *testing.T) {
	b := newCDCBed(t, map[string]string{"n": "cdc_again"})
	mustExec(t, b.db, `INSERT INTO cdc_again VALUES (1,'a'),(2,'b'),(3,'c')`)
	b.run()
	if err := b.store.DeleteNodeWatermark(b.pipe.ID, "n"); err != nil {
		t.Fatal(err)
	}
	mustExec(t, b.db, `DELETE FROM cdc_again WHERE id = 1`)
	mustExec(t, b.db, `UPDATE cdc_again SET name = 'new' WHERE id = 2`)
	b.run()
	b.run()
	if n := b.count(`SELECT count(*) FROM cdc_again_dst WHERE id = 1`); n != 0 {
		t.Error("a row that was deleted at the source is still there")
	}
	if n := b.count(`SELECT count(*) FROM cdc_again_dst WHERE (id, name) IN ((2,'new'),(3,'c'))`); n != 2 {
		t.Errorf("%d of the 2 rows that are left are right", n)
	}
}

// What a slot kept for another table is not for this one.
func TestCDCDoesNotApplyTheLogOfAnotherTable(t *testing.T) {
	b := newCDCBed(t, map[string]string{"n": "cdc_mine", "other": "cdc_theirs"})
	b.pipe.Nodes = slices.DeleteFunc(b.pipe.Nodes, func(n models.Node) bool { return n.ID == "other" })
	if err := b.store.UpdatePipeline(b.pipe); err != nil {
		t.Fatal(err)
	}
	if _, err := newPGCDCSource(b.uri, cdcNamesFor(b.pipe.ID, "n")).EnsureSetup(context.Background(), []string{"cdc_theirs"}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, b.db, `INSERT INTO cdc_theirs VALUES (7,'theirs')`)
	mustExec(t, b.db, `INSERT INTO cdc_mine VALUES (1,'mine')`)
	b.run()
	b.run()
	if n := b.count(`SELECT count(*) FROM cdc_mine_dst`); n != 1 {
		t.Errorf("%d rows, want the one of this table", n)
	}
}

// The bulk copy adds a column that the source has gained. A capture failed on
// it in every run from then on, and its slot kept the log of the source.
func TestCDCFollowsTheColumnsOfItsSource(t *testing.T) {
	const gained = "ALTER TABLE cdc_shape ADD COLUMN price numeric(10,2)"
	setup := func(t *testing.T, policy string) *cdcBed {
		b := newCDCBed(t, map[string]string{"n": "cdc_shape"})
		if policy != "" {
			b.pipe.Nodes[0].Config["drift_policy"] = policy
			if err := b.store.UpdatePipeline(b.pipe); err != nil {
				t.Fatal(err)
			}
		}
		mustExec(t, b.db, `INSERT INTO cdc_shape VALUES (1,'a')`)
		b.run()
		return b
	}
	columns := func(b *cdcBed) int {
		return b.count(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'cdc_shape_dst' AND column_name = 'price'`)
	}

	t.Run("a new one is added with its type", func(t *testing.T) {
		b := setup(t, "")
		mustExec(t, b.db, gained)
		mustExec(t, b.db, `INSERT INTO cdc_shape VALUES (2,'b',3.5)`)
		b.run()
		if n := b.count(`SELECT count(*) FROM cdc_shape_dst WHERE id = 2 AND price = 3.5`); n != 1 {
			t.Error("the new column did not arrive")
		}
		if typ := pgColumnType(t, b.uri, "cdc_shape_dst", "price"); !strings.Contains(typ, "numeric") {
			t.Errorf("it has the type %s", typ)
		}
	})
	t.Run("a new one is left out when the node says so", func(t *testing.T) {
		b := setup(t, "ignore")
		mustExec(t, b.db, gained)
		mustExec(t, b.db, `INSERT INTO cdc_shape VALUES (2,'b',3.5)`)
		b.run()
		if b.count(`SELECT count(*) FROM cdc_shape_dst WHERE name = 'b'`) != 1 || columns(b) != 0 {
			t.Error("want the row without the new column")
		}
	})
	t.Run("a new one stops the run when the node says so", func(t *testing.T) {
		b := setup(t, "fail")
		mustExec(t, b.db, gained)
		mustExec(t, b.db, `INSERT INTO cdc_shape VALUES (2,'b',3.5)`)
		if _, err := b.eng.RunPipeline(b.pipe.ID); err == nil || !strings.Contains(err.Error(), "price") {
			t.Errorf("run: %v, want a failure that names the column", err)
		}
		if columns(b) != 0 {
			t.Error("the table was changed")
		}
	})
	t.Run("one that is gone is still in the log", func(t *testing.T) {
		b := setup(t, "")
		mustExec(t, b.db, gained)
		mustExec(t, b.db, `INSERT INTO cdc_shape VALUES (2,'b',3.5)`)
		mustExec(t, b.db, `ALTER TABLE cdc_shape DROP COLUMN price`)
		b.run()
		if n := b.count(`SELECT count(*) FROM cdc_shape_dst`); n != 2 {
			t.Errorf("%d rows, want 2", n)
		}
	})
}
