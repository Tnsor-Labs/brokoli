package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// Names as long as the ones real pipelines have: a UUID and a node named
// after its table. Cut at 63 characters these two are the same.
const (
	cdcPipelineID = "019a0b1c-2d3e-7f40-8a5b-6c7d8e9f0a1b"
	cdcNodeOrders = "sync-customer_orders"
	cdcNodeItems  = "sync-customer_order_items"
)

func TestCDCNamesAreDistinctAndFit(t *testing.T) {
	a, b := cdcNamesFor(cdcPipelineID, cdcNodeOrders), cdcNamesFor(cdcPipelineID, cdcNodeItems)
	if a.slot == b.slot || a.pub == b.pub {
		t.Fatalf("two nodes share a capture: %+v and %+v", a, b)
	}
	if a != cdcNamesFor(cdcPipelineID, cdcNodeOrders) {
		t.Error("the names are not stable")
	}
	for _, n := range []string{a.slot, a.pub, b.slot, b.pub} {
		if len(n) > maxPGIdent || n != sanitizeIdent(n, maxPGIdent) {
			t.Errorf("%q is not a legal slot name", n)
		}
	}
	// A short name is the one earlier releases gave.
	if got, want := cdcNamesFor("p1", "n1"), cutCDCNamesFor("p1", "n1"); got != want {
		t.Errorf("short names changed: %+v, want %+v", got, want)
	}
}

func TestCollapseKeepsTheLastStateOfEachKey(t *testing.T) {
	row := func(kv ...any) common.DataRow {
		r := common.DataRow{}
		for i := 0; i < len(kv); i += 2 {
			r[kv[i].(string)] = kv[i+1]
		}
		return r
	}
	ins := func(r common.DataRow) ChangeEvent { return ChangeEvent{Op: ChangeInsert, After: r} }
	upd := func(r common.DataRow) ChangeEvent { return ChangeEvent{Op: ChangeUpdate, After: r} }
	del := func(id int) ChangeEvent { return ChangeEvent{Op: ChangeDelete, Key: row("id", id)} }

	for name, tc := range map[string]struct {
		events        []ChangeEvent
		softDelete    bool
		wantRows      []common.DataRow
		wantRemoved   []common.DataRow
		wantTruncated bool
	}{
		"an update keeps the columns it did not send": {
			events:   []ChangeEvent{ins(row("id", 1, "a", "x", "big", "B")), upd(row("id", 1, "a", "y"))},
			wantRows: []common.DataRow{row("id", 1, "a", "y", "big", "B")},
		},
		"removed": {
			events:      []ChangeEvent{ins(row("id", 1, "a", "x")), del(1)},
			wantRemoved: []common.DataRow{row("id", 1)},
		},
		"a row that came back does not inherit from the removed one": {
			events:   []ChangeEvent{upd(row("id", 1, "old", "x")), del(1), ins(row("id", 1, "a", "new"))},
			wantRows: []common.DataRow{row("id", 1, "a", "new")},
		},
		"a changed key removes the old one": {
			events:      []ChangeEvent{{Op: ChangeUpdate, Before: row("id", 1), After: row("id", 2, "a", "x")}},
			wantRows:    []common.DataRow{row("id", 2, "a", "x")},
			wantRemoved: []common.DataRow{row("id", 1)},
		},
		"old values with the same key remove nothing": {
			events:   []ChangeEvent{{Op: ChangeUpdate, Before: row("id", 1, "a", "x"), After: row("id", 1, "a", "y")}},
			wantRows: []common.DataRow{row("id", 1, "a", "y")},
		},
		"a truncate forgets what came before it": {
			events:        []ChangeEvent{ins(row("id", 1, "old", "x")), del(2), {Op: ChangeTruncate}, ins(row("id", 1, "a", "new"))},
			wantRows:      []common.DataRow{row("id", 1, "a", "new")},
			wantTruncated: true,
		},
		"soft delete clears the stamp of a row that is there": {
			events: []ChangeEvent{ins(row("id", 1))}, softDelete: true,
			wantRows: []common.DataRow{row("id", 1, deletedAtColumn, nil)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			left, err := changeApplier{table: "t", keyColumns: []string{"id"}, softDelete: tc.softDelete}.collapse(tc.events)
			if err != nil {
				t.Fatal(err)
			}
			var rows []common.DataRow
			for _, g := range left.rows {
				rows = append(rows, g.Rows...)
			}
			if !reflect.DeepEqual(rows, tc.wantRows) || !reflect.DeepEqual(left.removed, tc.wantRemoved) || left.truncated != tc.wantTruncated {
				t.Errorf("got %+v, want rows %v, removed %v, truncated %v", left, tc.wantRows, tc.wantRemoved, tc.wantTruncated)
			}
		})
	}
}

// A change that does not name its row must stop the run: a delete without its
// key would otherwise match nothing and be lost.
func TestCollapseRefusesAChangeWithoutItsKey(t *testing.T) {
	_, err := changeApplier{table: "orders", keyColumns: []string{"code"}}.collapse(
		[]ChangeEvent{{Op: ChangeDelete, Key: common.DataRow{"id": 1}}})
	if err == nil || !strings.Contains(err.Error(), `"code"`) {
		t.Fatalf("err = %v, want one naming the missing key column", err)
	}
}

// cdcBed is a pipeline of CDC nodes over tables of a real Postgres.
type cdcBed struct {
	t     *testing.T
	uri   string
	db    *sql.DB
	store store.Store
	eng   *Engine
	pipe  *models.Pipeline
}

func newCDCBed(t *testing.T, nodes map[string]string) *cdcBed {
	t.Helper()
	uri := os.Getenv("BROKOLI_TEST_CDC_PG_URL")
	if uri == "" {
		t.Skip("BROKOLI_TEST_CDC_PG_URL not set")
	}
	b := &cdcBed{t: t, uri: uri, db: openFor(t, uri)}
	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	b.store = st
	b.eng = drainEngineOnCleanup(t, NewEngine(st))

	now := time.Now().UTC()
	b.pipe = &models.Pipeline{ID: cdcPipelineID, Name: "cdc", Enabled: true, CreatedAt: now, UpdatedAt: now}
	for id, table := range nodes {
		mustExec(t, b.db, `DROP TABLE IF EXISTS `+table)
		mustExec(t, b.db, `DROP TABLE IF EXISTS `+table+`_dst`)
		mustExec(t, b.db, `CREATE TABLE `+table+` (id int PRIMARY KEY, name text)`)
		b.pipe.Nodes = append(b.pipe.Nodes, models.Node{
			ID: id, Type: models.NodeTypeMigrate, Name: id,
			Config: map[string]any{
				"cdc": true, "source_uri": uri, "source_table": table, "source_query": "SELECT * FROM " + table,
				"dest_uri": uri, "dest_table": table + "_dst", "key_columns": []any{"id"}, "create_table": true,
			},
		})
	}
	b.dropAll()
	t.Cleanup(func() {
		b.dropAll()
		for _, table := range nodes {
			b.db.Exec(`DROP TABLE IF EXISTS ` + table)
			b.db.Exec(`DROP TABLE IF EXISTS ` + table + `_dst`)
		}
	})
	if err := st.CreatePipeline(b.pipe); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *cdcBed) dropAll() {
	for _, n := range b.pipe.Nodes {
		for _, names := range []cdcNames{cdcNamesFor(b.pipe.ID, n.ID), cutCDCNamesFor(b.pipe.ID, n.ID)} {
			if err := newPGCDCSource(b.uri, names).Drop(context.Background()); err != nil {
				b.t.Errorf("clean up: %v", err)
			}
		}
	}
}

func (b *cdcBed) run() {
	b.t.Helper()
	if r := mustRun(b.t, b.eng, b.pipe.ID); r.Status != models.RunStatusSuccess {
		b.t.Fatalf("run: %s", r.Error)
	}
}

// lastLog is the last line that starts with prefix in the latest run.
func (b *cdcBed) lastLog(prefix string) (line string) {
	b.t.Helper()
	runs, err := b.store.ListRunsByPipeline(b.pipe.ID, 1)
	if err != nil || len(runs) != 1 {
		b.t.Fatalf("runs: %v, %v", runs, err)
	}
	logs, err := b.store.GetLogs(runs[0].ID)
	if err != nil {
		b.t.Fatal(err)
	}
	for _, l := range logs {
		if strings.HasPrefix(l.Message, prefix) {
			line = l.Message
		}
	}
	return line
}

// A slot holds the source's log until something reads it. For a destination
// that the changes can never be written to, nothing would.
func TestCDCCapturesNothingForADestinationWithoutUpsert(t *testing.T) {
	b := newCDCBed(t, map[string]string{"n": "cdc_refused"})
	b.pipe.Nodes[0].Config["dest_uri"] = "clickhouse://127.0.0.1:1/events"
	if err := b.store.UpdatePipeline(b.pipe); err != nil {
		t.Fatal(err)
	}
	r, err := b.eng.RunPipeline(b.pipe.ID)
	if err == nil && r != nil {
		err = errors.New(r.Error)
	}
	if err == nil || !strings.Contains(err.Error(), errClickHouseUpsert.Error()) {
		t.Errorf("the run ended with %v, want %v", err, errClickHouseUpsert)
	}
	names := cdcNamesFor(b.pipe.ID, "n")
	if n := b.count(`SELECT count(*) FROM pg_replication_slots WHERE slot_name = '` + names.slot + `'`); n != 0 {
		t.Error("the source was left with a replication slot")
	}
	if n := b.count(`SELECT count(*) FROM pg_publication WHERE pubname = '` + names.pub + `'`); n != 0 {
		t.Error("the source was left with a publication")
	}
}

func (b *cdcBed) watermark(node string) string {
	b.t.Helper()
	wm, _, err := b.store.(nodeWatermarkStore).GetNodeWatermark(b.pipe.ID, node)
	if err != nil {
		b.t.Fatal(err)
	}
	return wm
}

func (b *cdcBed) count(q string) int {
	b.t.Helper()
	var n int
	if err := b.db.QueryRow(q).Scan(&n); err != nil {
		b.t.Fatal(err)
	}
	return n
}

func (b *cdcBed) captures() (slots, pubs int) {
	return b.count(`SELECT count(*) FROM pg_replication_slots WHERE slot_name LIKE 'brk\_slot\_019a0b1c%'`),
		b.count(`SELECT count(*) FROM pg_publication WHERE pubname LIKE 'brk\_pub\_019a0b1c%'`)
}

// A slot that is never told what was applied makes the source keep its WAL
// for ever, even while the pipeline runs well.
func TestCDCLetsTheSourceRecycleItsLog(t *testing.T) {
	b := newCDCBed(t, map[string]string{"n": "cdc_wal"})
	b.run()
	mustExec(t, b.db, `INSERT INTO cdc_wal VALUES (1,'a')`)
	b.run()
	applied := b.watermark("n")
	mustExec(t, b.db, `INSERT INTO cdc_wal VALUES (2,'b')`)
	b.run()

	slot := cdcNamesFor(b.pipe.ID, "n").slot
	if n := b.count(fmt.Sprintf(`SELECT count(*) FROM pg_replication_slots WHERE slot_name='%s' AND confirmed_flush_lsn >= '%s'`, slot, applied)); n != 1 {
		t.Errorf("the slot was not moved to %s, which the last run had applied", applied)
	}
}

// A table nobody writes must not hold the WAL of the tables around it.
func TestCDCMovesPastOtherTablesChanges(t *testing.T) {
	b := newCDCBed(t, map[string]string{"n": "cdc_quiet"})
	mustExec(t, b.db, `DROP TABLE IF EXISTS cdc_busy`)
	mustExec(t, b.db, `CREATE TABLE cdc_busy (id int)`)
	t.Cleanup(func() { b.db.Exec(`DROP TABLE IF EXISTS cdc_busy`) })
	b.run()
	mustExec(t, b.db, `INSERT INTO cdc_busy SELECT generate_series(1, 5000)`)
	var busyEnd string
	if err := b.db.QueryRow(`SELECT pg_current_wal_lsn()::text`).Scan(&busyEnd); err != nil {
		t.Fatal(err)
	}
	b.run()
	if b.count(fmt.Sprintf(`SELECT ('%s'::pg_lsn >= '%s'::pg_lsn)::int`, b.watermark("n"), busyEnd)) != 1 {
		t.Errorf("position %s is still before %s, the end of the other table's changes", b.watermark("n"), busyEnd)
	}
}

// A transaction larger than the batch was cut in the middle, so its position
// never moved and every run applied its first rows again.
func TestCDCAppliesATransactionLargerThanTheBatch(t *testing.T) {
	b := newCDCBed(t, map[string]string{"n": "cdc_large"})
	b.pipe.Nodes[0].Config["cdc_max_batch"] = 20
	if err := b.store.UpdatePipeline(b.pipe); err != nil {
		t.Fatal(err)
	}
	b.run()
	mustExec(t, b.db, `INSERT INTO cdc_large SELECT g, 'x' FROM generate_series(1, 1200) g`)
	mustExec(t, b.db, `INSERT INTO cdc_large VALUES (5000,'after')`)
	b.run()
	if n := b.count(`SELECT count(*) FROM cdc_large_dst`); n != 1200 {
		t.Fatalf("%d rows after the first run, want the whole transaction of 1200 and not the next", n)
	}
	b.run()
	if n := b.count(`SELECT count(*) FROM cdc_large_dst`); n != 1201 {
		t.Fatalf("%d rows after the second run, want 1201", n)
	}
}

// A transaction comes in parts no larger than the batch, and the destination
// gets all of it or nothing.
func TestCDCAppliesALargeTransactionInParts(t *testing.T) {
	b := newCDCBed(t, map[string]string{"n": "cdc_parts"})
	b.pipe.Nodes[0].Config["cdc_max_batch"] = 100
	if err := b.store.UpdatePipeline(b.pipe); err != nil {
		t.Fatal(err)
	}
	b.run()
	start := b.watermark("n")
	mustExec(t, b.db, `INSERT INTO cdc_parts SELECT g, 'x' FROM generate_series(1, 950) g`)

	var parts []int
	src := newPGCDCSource(b.uri, cdcNamesFor(b.pipe.ID, "n"))
	if _, err := src.Drain(t.Context(), start, 100, func(events []ChangeEvent) error {
		parts = append(parts, len(events))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if want := []int{100, 100, 100, 100, 100, 100, 100, 100, 100, 50}; !reflect.DeepEqual(parts, want) {
		t.Errorf("the parts were %v, want %v", parts, want)
	}

	// The last part cannot be written.
	mustExec(t, b.db, `ALTER TABLE cdc_parts_dst ADD CONSTRAINT small CHECK (id < 940)`)
	if r, err := b.eng.RunPipeline(b.pipe.ID); err == nil && r.Status == models.RunStatusSuccess {
		t.Fatal("the run wrote a row the destination refuses")
	}
	if n := b.count(`SELECT count(*) FROM cdc_parts_dst`); n != 0 || b.watermark("n") != start {
		t.Errorf("a failed run left %d rows and moved from %s to %s", n, start, b.watermark("n"))
	}
	mustExec(t, b.db, `ALTER TABLE cdc_parts_dst DROP CONSTRAINT small`)
	b.run()
	if n := b.count(`SELECT count(*) FROM cdc_parts_dst`); n != 950 {
		t.Errorf("%d rows, want 950", n)
	}
}

// A destination slower than the source's patience does not end the drain.
func TestCDCKeepsTheSourceWaiting(t *testing.T) {
	b := newCDCBed(t, map[string]string{"n": "cdc_slow"})
	b.run()
	start := b.watermark("n")
	// More than the sockets between them hold, so the source has to wait.
	mustExec(t, b.db, `INSERT INTO cdc_slow SELECT g, repeat('x', 1000) FROM generate_series(1, 60000) g`)

	parts := 0
	if _, err := newPGCDCSource(impatientSource(t, b.uri), cdcNamesFor(b.pipe.ID, "n")).Drain(t.Context(), start, 10000, func([]ChangeEvent) error {
		if parts++; parts == 1 {
			time.Sleep(4 * time.Second)
		}
		return nil
	}); err != nil || parts != 6 {
		t.Errorf("%d parts, %v", parts, err)
	}
}

// Nor does a connection that brings nothing for a while, unless that goes on
// for longer than the source has to answer.
func TestCDCOverAConnectionThatStalls(t *testing.T) {
	b := newCDCBed(t, map[string]string{"n": "cdc_stall"})
	b.run()
	start := b.watermark("n")
	// About 60 MB.
	mustExec(t, b.db, `INSERT INTO cdc_stall SELECT g, repeat('x', 1000) FROM generate_series(1, 60000) g`)
	u, err := url.Parse(impatientSource(t, b.uri))
	if err != nil {
		t.Fatal(err)
	}
	target := u.Host
	defer func(d time.Duration) { cdcReplyWait = d }(cdcReplyWait)

	for _, tt := range []struct {
		name         string
		every        int64
		stall, reply time.Duration
		wantErr      string
	}{
		{"once, for longer than the source waits for a report", 40 << 20, 4 * time.Second, 30 * time.Second, ""},
		{"often, each time for less than the source has to answer", 8 << 20, 800 * time.Millisecond, 2 * time.Second, ""},
		{"for good", 8 << 20, time.Minute, time.Second, "stopped answering"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cdcReplyWait = tt.reply
			u.Host = stallingProxy(t, target, tt.every, tt.stall)
			read := 0
			_, err := newPGCDCSource(u.String(), cdcNamesFor(b.pipe.ID, "n")).Drain(t.Context(), start, 10000, func(events []ChangeEvent) error {
				read += len(events)
				return nil
			})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("%d changes, %v, want an error with %q", read, err, tt.wantErr)
				}
			} else if err != nil || read != 60000 {
				t.Errorf("%d changes, %v", read, err)
			}
		})
	}
}

// PostgreSQL holds a slot for a while after its reader is gone. The next run
// waits for it, and not for ever.
func TestCDCWaitsForItsSlot(t *testing.T) {
	b := newCDCBed(t, map[string]string{"n": "cdc_held"})
	b.run()
	mustExec(t, b.db, `INSERT INTO cdc_held VALUES (1, 'a')`)
	src := newPGCDCSource(b.uri, cdcNamesFor(b.pipe.ID, "n"))
	hold := func() *pgconn.PgConn {
		t.Helper()
		conn, err := pgconn.Connect(t.Context(), src.replicationConnString())
		if err != nil {
			t.Fatal(err)
		}
		if err := src.startReplication(t.Context(), conn, 0); err != nil {
			t.Fatal(err)
		}
		return conn
	}

	holder := hold()
	released := time.AfterFunc(600*time.Millisecond, func() { holder.Close(context.Background()) })
	b.run()
	if released.Stop() {
		t.Error("the run did not wait for the slot")
	}
	if n := b.count(`SELECT count(*) FROM cdc_held_dst`); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}

	holder = hold()
	defer holder.Close(context.Background())
	mustExec(t, b.db, `INSERT INTO cdc_held VALUES (2, 'b')`)
	drain := func(ctx context.Context) error {
		_, err := src.Drain(ctx, b.watermark("n"), 100, func([]ChangeEvent) error { return nil })
		return err
	}
	ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
	defer cancel()
	if err := drain(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a cancelled drain returned %v", err)
	}
	defer func(d time.Duration) { cdcSlotWait = d }(cdcSlotWait)
	cdcSlotWait = 400 * time.Millisecond
	if err := drain(t.Context()); err == nil || !strings.Contains(err.Error(), "is active for PID") {
		t.Errorf("a slot that is never free: %v", err)
	}
}

// impatientSource returns uri with a source that hangs up after 1.5 seconds
// without a report, and has the drain report every 0.3 seconds.
func impatientSource(t *testing.T, uri string) string {
	every := cdcStatusEvery
	t.Cleanup(func() { cdcStatusEvery = every })
	cdcStatusEvery = 300 * time.Millisecond
	sep := "?"
	if strings.Contains(uri, "?") {
		sep = "&"
	}
	return uri + sep + "options=-c%20wal_sender_timeout%3D1500"
}

// stallingProxy returns an address that leads to target. Each time that many
// bytes have come from the target, it passes nothing more from it for the
// given time. The other direction always works.
func stallingProxy(t *testing.T, target string, every int64, stall time.Duration) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			go func() {
				defer server.Close()
				io.Copy(server, client)
			}()
			go func() {
				defer client.Close()
				for {
					if _, err := io.CopyN(client, server, every); err != nil {
						return
					}
					select {
					case <-time.After(stall):
					case <-t.Context().Done():
						return
					}
				}
			}()
		}
	}()
	return l.Addr().String()
}

func TestCDCAppliesATruncate(t *testing.T) {
	for _, policy := range []string{"", "soft_delete"} {
		t.Run("policy "+policy, func(t *testing.T) {
			b := newCDCBed(t, map[string]string{"n": "cdc_trunc"})
			if policy != "" {
				b.pipe.Nodes[0].Config["delete_policy"] = policy
				if err := b.store.UpdatePipeline(b.pipe); err != nil {
					t.Fatal(err)
				}
			}
			mustExec(t, b.db, `INSERT INTO cdc_trunc VALUES (1,'a'),(2,'b'),(3,'c')`)
			b.run()
			mustExec(t, b.db, `INSERT INTO cdc_trunc VALUES (4,'d')`)
			mustExec(t, b.db, `TRUNCATE cdc_trunc`)
			mustExec(t, b.db, `INSERT INTO cdc_trunc VALUES (2,'again')`)
			b.run()

			if log := b.lastLog("cdc: applied"); !strings.Contains(log, "applied 3 change(s) to cdc_trunc_dst (1 row(s) written, 3 removed)") {
				t.Errorf("the run logged %q", log)
			}

			all, live := `SELECT count(*) FROM cdc_trunc_dst`, `SELECT count(*) FROM cdc_trunc_dst WHERE id = 2 AND name = 'again'`
			want := 1
			if policy != "" {
				live += ` AND ` + deletedAtColumn + ` IS NULL`
				want = 3
				if n := b.count(all + ` WHERE ` + deletedAtColumn + ` IS NOT NULL`); n != 2 {
					t.Errorf("%d rows are marked as removed, want 2", n)
				}
			}
			if n := b.count(all); n != want {
				t.Errorf("%d rows, want %d", n, want)
			}
			if b.count(live) != 1 {
				t.Error("the row written after the truncate is missing")
			}
		})
	}
}

func TestCDCAppliesAChangedKeyAndAReturningRow(t *testing.T) {
	b := newCDCBed(t, map[string]string{"n": "cdc_keys"})
	b.pipe.Nodes[0].Config["delete_policy"] = "soft_delete"
	if err := b.store.UpdatePipeline(b.pipe); err != nil {
		t.Fatal(err)
	}
	mustExec(t, b.db, `INSERT INTO cdc_keys VALUES (1,'a'),(2,'b')`)
	b.run()
	live := `SELECT coalesce(sum(id), 0) FROM cdc_keys_dst WHERE ` + deletedAtColumn + ` IS NULL`

	mustExec(t, b.db, `UPDATE cdc_keys SET id = 10 WHERE id = 1`)
	mustExec(t, b.db, `DELETE FROM cdc_keys WHERE id = 2`)
	b.run()
	if got := b.count(live); got != 10 {
		t.Errorf("sum of live ids = %d, want 10: the old key and the removed row must be marked", got)
	}
	mustExec(t, b.db, `INSERT INTO cdc_keys VALUES (2,'back')`)
	b.run()
	if got := b.count(live); got != 12 {
		t.Errorf("sum of live ids = %d, want 12: a row that came back is not deleted", got)
	}
}

// Two tables with similar names shared one slot and publication, so the
// second was copied once and never again.
func TestCDCCapturesTablesWithSimilarNames(t *testing.T) {
	b := newCDCBed(t, map[string]string{cdcNodeOrders: "cdc_orders", cdcNodeItems: "cdc_order_items"})
	b.run()
	mustExec(t, b.db, `INSERT INTO cdc_orders VALUES (1,'o')`)
	mustExec(t, b.db, `INSERT INTO cdc_order_items VALUES (1,'i'),(2,'i')`)
	b.run()
	if o, i := b.count(`SELECT count(*) FROM cdc_orders_dst`), b.count(`SELECT count(*) FROM cdc_order_items_dst`); o != 1 || i != 2 {
		t.Errorf("orders %d items %d, want 1 and 2", o, i)
	}
}

// A capture an earlier release made goes on under its own names, so an
// upgrade neither copies the table again nor leaves a slot behind.
func TestCDCKeepsACaptureFromAnEarlierRelease(t *testing.T) {
	b := newCDCBed(t, map[string]string{cdcNodeOrders: "cdc_old"})
	old := newPGCDCSource(b.uri, cutCDCNamesFor(b.pipe.ID, cdcNodeOrders))
	start, _, err := old.EnsureSetup(context.Background(), []string{"cdc_old"})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, b.db, `CREATE TABLE cdc_old_dst (id int PRIMARY KEY, name text)`)
	if err := b.store.(nodeWatermarkStore).SetNodeWatermark(b.pipe.ID, cdcNodeOrders, start); err != nil {
		t.Fatal(err)
	}
	mustExec(t, b.db, `INSERT INTO cdc_old VALUES (1,'a')`)
	b.run()
	if n := b.count(`SELECT count(*) FROM cdc_old_dst`); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}
	if slots, pubs := b.captures(); slots != 1 || pubs != 1 {
		t.Errorf("%d slots and %d publications, want the one it had", slots, pubs)
	}
	b.eng.ConnResolver.ReleaseCaptures(context.Background(), b.pipe, nil)
	if slots, pubs := b.captures(); slots != 0 || pubs != 0 {
		t.Errorf("%d slots and %d publications after the release, want none", slots, pubs)
	}
}

func TestCDCCopiesAgainWhenTheSlotIsGone(t *testing.T) {
	b := newCDCBed(t, map[string]string{"n": "cdc_lost"})
	b.run()
	if err := newPGCDCSource(b.uri, cdcNamesFor(b.pipe.ID, "n")).Drop(context.Background()); err != nil {
		t.Fatal(err)
	}
	mustExec(t, b.db, `INSERT INTO cdc_lost VALUES (1,'missed')`)
	b.run()
	mustExec(t, b.db, `INSERT INTO cdc_lost VALUES (2,'captured')`)
	b.run()
	if n := b.count(`SELECT count(*) FROM cdc_lost_dst`); n != 2 {
		t.Errorf("%d rows, want 2", n)
	}
}

func TestReleaseCaptures(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*models.Pipeline) *models.Pipeline
		release bool
	}{
		"pipeline deleted": {func(*models.Pipeline) *models.Pipeline { return nil }, true},
		"node removed":     {func(p *models.Pipeline) *models.Pipeline { p.Nodes = nil; return p }, true},
		"cdc turned off": {func(p *models.Pipeline) *models.Pipeline {
			p.Nodes[0].Config["cdc"] = false
			return p
		}, true},
		"another table": {func(p *models.Pipeline) *models.Pipeline {
			p.Nodes[0].Config["source_table"] = "elsewhere"
			return p
		}, true},
		"renamed": {func(p *models.Pipeline) *models.Pipeline {
			p.Name, p.Nodes[0].Config["cdc_max_batch"] = "other", 5
			return p
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			b := newCDCBed(t, map[string]string{"n": "cdc_release"})
			b.run()
			after := *b.pipe
			after.Nodes = []models.Node{b.pipe.Nodes[0]}
			after.Nodes[0].Config = cloneConfig(b.pipe.Nodes[0].Config)

			b.eng.ConnResolver.ReleaseCaptures(context.Background(), b.pipe, tc.change(&after))

			slots, pubs := b.captures()
			_, has, err := b.store.(nodeWatermarkStore).GetNodeWatermark(b.pipe.ID, "n")
			if err != nil {
				t.Fatal(err)
			}
			if want := !tc.release; (slots == 1) != want || (pubs == 1) != want || has != want {
				t.Errorf("slots %d, publications %d, position kept %v; want kept = %v", slots, pubs, has, want)
			}
		})
	}
}

// A publication left by a release that failed may cover another table, whose
// changes the node would read as its own.
func TestCDCRetargetsAPublicationLeftBehind(t *testing.T) {
	b := newCDCBed(t, map[string]string{"n": "cdc_now", "other": "cdc_before"})
	src := newPGCDCSource(b.uri, cdcNamesFor(b.pipe.ID, "n"))
	if err := src.ensurePublication(context.Background(), []string{"cdc_before"}); err != nil {
		t.Fatal(err)
	}
	b.run()
	mustExec(t, b.db, `INSERT INTO cdc_now VALUES (1,'a')`)
	b.run()
	if n := b.count(`SELECT count(*) FROM cdc_now_dst`); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}
}
