package engine

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Log-based change data capture (CDC): a source that reads a database's own
// change log (Postgres WAL via logical decoding, Oracle redo via LogMiner, ...)
// instead of re-querying a table on a cursor. It is the near-real-time tier of an incremental migrate: the same read-from-offset /
// apply / advance-offset loop as
// cursor-incremental (engine/migrate_incremental.go), but the offset is a log
// position (an LSN or SCN) and the change-set carries deletes, not only
// inserts and updates.
//
// The design is micro-batch: each run drains the changes since the stored
// position up to the log's current end, applies them, and records the new
// position, then disconnects. The log retains everything until it is consumed,
// so no change is missed between runs; running the loop every few seconds is
// what makes it near-real-time. A persistent always-connected stream is a later
// latency optimization, not a prerequisite, and it would reuse this same
// decode-and-apply path.

// ChangeOp is the kind of row change a CDC event carries.
type ChangeOp string

const (
	ChangeInsert ChangeOp = "insert"
	ChangeUpdate ChangeOp = "update"
	ChangeDelete ChangeOp = "delete"
	// ChangeTruncate removes every row of the table. It carries no row.
	ChangeTruncate ChangeOp = "truncate"
)

// ChangeEvent is one row change decoded from a source's change log, normalized
// across databases. Insert and update carry After (the new row); delete carries
// Key (the row's key columns, enough to find it in the destination). Before is
// set on an update when the source sent the row's old key or old values.
type ChangeEvent struct {
	Op        ChangeOp
	Namespace string // source schema, if the backend reports one
	Table     string // source table name
	Key       common.DataRow
	After     common.DataRow
	Before    common.DataRow
}

// CDCSource reads a database's change log. Implementations are per-backend
// (Postgres logical decoding, Oracle LogMiner, ...). The contract mirrors the
// cursor-incremental seam: EnsureSetup records the position of a consistent
// initial snapshot, and Drain reads forward from a stored position, returning
// the new position to persist only after the caller has applied the changes.
type CDCSource interface {
	// EnsureSetup prepares the backend to capture the given tables (a Postgres
	// publication + replication slot, say) and returns where to read on from
	// after a snapshot that is taken now: no later than now, and as early as
	// the log was kept from, so that it also holds what was deleted since.
	EnsureSetup(ctx context.Context, tables []string) (startPos string, err error)
	// Drain reads changes from fromPos up to the log's current end, in commit
	// order, and hands them to apply in parts of max events. It returns the
	// position to store once what apply did is durable. It stops at the end
	// of the transaction that reaches max events, so the position is never
	// inside a transaction, but a part can end inside one: after an error the
	// caller must undo every part. fromPos must already be applied and
	// stored: the source is told it may forget the log before it.
	Drain(ctx context.Context, fromPos string, max int, apply func([]ChangeEvent) error) (newPos string, err error)
	// Drop removes the capture objects. They must survive between runs, so
	// this is only for a capture that will not run again. It is not an error
	// when they are already gone.
	Drop(ctx context.Context) error
}

// changeApplier writes drained changes to one destination table.
type changeApplier struct {
	uri        string
	dialect    string
	table      string
	keyColumns []string
	// softDelete stamps a removed row's tombstone column instead of deleting
	// the row, and clears the stamp when the row comes back.
	softDelete bool
	// columns are the lower-case names of what the table has, and the rest of
	// a row is left out. Nil writes every column.
	columns map[string]bool
}

// cdcUpsertBatch is how many rows one upsert statement carries.
const cdcUpsertBatch = 500

// changeWriter applies the parts of one drain in one destination
// transaction, so a source transaction that came in several parts is never
// seen half applied, and a drain that fails leaves nothing.
type changeWriter struct {
	changeApplier
	db *sql.DB
	tx *sql.Tx
	// changes is how many events were written, truncates how many of them
	// emptied the table. upserts and deletes count rows.
	changes, truncates, upserts, deletes int
}

func (a changeApplier) begin(ctx context.Context) (*changeWriter, error) {
	if len(a.keyColumns) == 0 {
		return nil, fmt.Errorf("cdc apply: table %q needs key columns to apply changes by key", a.table)
	}
	if err := validateIdentifier(a.table); err != nil {
		return nil, fmt.Errorf("cdc apply: table %q: %w", a.table, err)
	}
	driver, dsn, err := DetectDriver(a.uri)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("cdc apply: open destination: %w", RedactDSNError(err, dsn))
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("cdc apply: open destination: %w", RedactDSNError(err, dsn))
	}
	return &changeWriter{changeApplier: a, db: db, tx: tx}, nil
}

func (w *changeWriter) commit() error {
	if err := w.tx.Commit(); err != nil {
		return fmt.Errorf("cdc apply: commit: %w", err)
	}
	return nil
}

// close ends the transaction, undoing it unless commit did it.
func (w *changeWriter) close() {
	_ = w.tx.Rollback()
	_ = w.db.Close()
}

// write applies events, which follow the ones written before. Only each
// key's final state is written, so a row changed many times costs one write.
//
// It is idempotent on the key: replaying the changes after a crash between
// the commit and the saved position leaves the destination the same.
func (w *changeWriter) write(ctx context.Context, events []ChangeEvent) error {
	left, err := w.collapse(events)
	if err != nil {
		return err
	}
	if left.truncated {
		n, err := w.empty(ctx)
		if err != nil {
			return err
		}
		w.deletes += n
	}
	// Deletes go first: a new row may reuse a unique value a removed row had.
	if err := w.deleteRows(ctx, w.tx, left.removed); err != nil {
		return err
	}
	for _, g := range left.rows {
		stmts, err := GenerateSQL(SQLGenConfig{
			Dialect: w.dialect, Table: w.table, Mode: ModeUpsert,
			KeyColumns: w.keyColumns, BatchSize: cdcUpsertBatch,
		}, g)
		if err != nil {
			return fmt.Errorf("cdc apply: build upsert for %q: %w", w.table, err)
		}
		for _, stmt := range splitStatements(stmts) {
			if strings.TrimSpace(stmt) == "" {
				continue
			}
			if _, err := w.tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("cdc apply: upsert into %q: %w", w.table, err)
			}
		}
		w.upserts += len(g.Rows)
	}
	w.changes += len(events)
	w.truncates += left.truncates
	w.deletes += len(left.removed)
	return nil
}

// empty removes (or tombstones) every row and reports how many. It is a
// DELETE because a TRUNCATE commits the transaction on MySQL and locks out
// readers on Postgres.
func (w *changeWriter) empty(ctx context.Context) (int, error) {
	res, err := w.tx.ExecContext(ctx, removeSQL(getDialect(w.dialect), w.table, "", w.softDelete))
	if err != nil {
		return 0, fmt.Errorf("cdc apply: empty %q: %w", w.table, err)
	}
	n, _ := res.RowsAffected() // a driver that cannot count still emptied it
	return int(n), nil
}

// finalState is what a run of events leaves behind: the table emptied first
// if truncated, then rows removed, then rows written, grouped by the columns
// they carry.
type finalState struct {
	truncated bool
	truncates int
	removed   []common.DataRow
	rows      []*common.DataSet
}

// keyState is what a batch leaves one key as: a row to write, or removed.
type keyState struct {
	key common.DataRow
	row common.DataRow // nil when the row was removed
}

// collapse reduces events to the final state of each key.
//
// Rows differ in columns because Postgres leaves out a large value an update
// did not change; writing the group's own columns keeps the stored one.
func (a changeApplier) collapse(events []ChangeEvent) (left finalState, err error) {
	states := map[string]*keyState{}
	var order []string
	set := func(key, row common.DataRow) error {
		id, err := a.keyID(key)
		if err != nil {
			return err
		}
		st, seen := states[id]
		if !seen {
			st = &keyState{}
			states[id] = st
			order = append(order, id)
		}
		st.key = key
		if row == nil || st.row == nil {
			st.row = row
			return nil
		}
		maps.Copy(st.row, row)
		return nil
	}

	for _, ev := range events {
		switch ev.Op {
		case ChangeTruncate:
			// Nothing before it is left to write.
			clear(states)
			order = nil
			left.truncated = true
			left.truncates++
			continue
		case ChangeDelete:
			if err := set(ev.Key, nil); err != nil {
				return left, err
			}
			continue
		}
		// An update that changed the key moved the row: the old key is gone.
		if len(ev.Before) > 0 {
			before, err := a.keyID(ev.Before)
			if err != nil {
				return left, err
			}
			if after, err := a.keyID(ev.After); err != nil {
				return left, err
			} else if before != after {
				if err := set(ev.Before, nil); err != nil {
					return left, err
				}
			}
		}
		row := maps.Clone(ev.After)
		if a.columns != nil {
			maps.DeleteFunc(row, func(c string, _ any) bool { return !a.columns[strings.ToLower(c)] })
		}
		if a.softDelete {
			row[deletedAtColumn] = nil
		}
		if err := set(ev.After, row); err != nil {
			return left, err
		}
	}

	byColumns := map[string]*common.DataSet{}
	for _, id := range order {
		st := states[id]
		if st.row == nil {
			left.removed = append(left.removed, st.key)
			continue
		}
		cols := slices.Sorted(maps.Keys(st.row))
		shape := strings.Join(cols, "\x00")
		g, ok := byColumns[shape]
		if !ok {
			g = &common.DataSet{Columns: cols}
			byColumns[shape] = g
			left.rows = append(left.rows, g)
		}
		g.Rows = append(g.Rows, st.row)
	}
	return left, nil
}

// keyID identifies a row by its key columns. A change without one of them
// cannot be applied: the source sends only its own key columns for a delete,
// so key_columns must be part of the source table's replica identity.
func (a changeApplier) keyID(row common.DataRow) (string, error) {
	vals := make([]any, len(a.keyColumns))
	for i, k := range a.keyColumns {
		v, ok := row[k]
		if !ok {
			return "", fmt.Errorf("cdc apply: a change to %q does not carry the key column %q; key_columns must be the source table's primary key, or its REPLICA IDENTITY must include them", a.table, k)
		}
		vals[i] = v
	}
	id, err := json.Marshal(vals)
	return string(id), err
}

// deleteRows removes (or tombstones) the rows with the given keys.
func (a changeApplier) deleteRows(ctx context.Context, tx *sql.Tx, keys []common.DataRow) error {
	if len(keys) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, deleteByKeySQL(getDialect(a.dialect), a.table, a.keyColumns, a.softDelete))
	if err != nil {
		return fmt.Errorf("cdc apply: delete from %q: %w", a.table, err)
	}
	defer stmt.Close()
	args := make([]any, len(a.keyColumns))
	for _, key := range keys {
		for i, k := range a.keyColumns {
			args[i] = key[k]
		}
		if _, err := stmt.ExecContext(ctx, args...); err != nil {
			return fmt.Errorf("cdc apply: delete from %q: %w", a.table, err)
		}
	}
	return nil
}

// deleteByKeySQL builds the statement that removes (or tombstones) a row by its
// key columns.
func deleteByKeySQL(d dialect, table string, keyColumns []string, softDelete bool) string {
	conds := make([]string, 0, len(keyColumns))
	for i, k := range keyColumns {
		conds = append(conds, d.quoteIdent(k)+" = "+cdcPlaceholder(d.name, i+1))
	}
	return removeSQL(d, table, strings.Join(conds, " AND "), softDelete)
}

// removeSQL removes the rows where holds for, or all of them. A soft-delete
// migrate stamps the reserved deleted-at column instead, so a row removed at
// the source is kept and marked, with the time it was first removed.
func removeSQL(d dialect, table, where string, softDelete bool) string {
	stmt := "DELETE FROM " + d.quoteIdent(table)
	if softDelete {
		col := d.quoteIdent(deletedAtColumn)
		stmt = "UPDATE " + d.quoteIdent(table) + " SET " + col + " = CURRENT_TIMESTAMP"
		if where != "" {
			where = " AND " + where
		}
		where = col + " IS NULL" + where
	}
	if where != "" {
		stmt += " WHERE " + where
	}
	return stmt
}

// cdcNames are the replication slot and publication one capture owns on its
// source. They are derived from the pipeline and node, so they are the same
// in every run.
type cdcNames struct {
	slot string
	pub  string
}

// maxPGIdent is the longest name Postgres keeps for a slot or publication.
const maxPGIdent = 63

// cdcNamesFor names a capture. A name too long for Postgres ends in a digest
// of the whole of it: cutting it alone gave two tables with a similar start
// ("customer_orders", "customer_order_items") one slot between them.
func cdcNamesFor(pipelineID, nodeID string) cdcNames {
	name := func(prefix string) string {
		full := prefix + pipelineID + "_" + nodeID
		if len(full) <= maxPGIdent {
			return sanitizeIdent(full, maxPGIdent)
		}
		sum := sha256.Sum256([]byte(full))
		digest := hex.EncodeToString(sum[:6])
		return sanitizeIdent(full, maxPGIdent-len(digest)-1) + "_" + digest
	}
	return cdcNames{slot: name("brk_slot_"), pub: name("brk_pub_")}
}

// cutCDCNamesFor are the names v0.29.0 and earlier gave the same capture.
func cutCDCNamesFor(pipelineID, nodeID string) cdcNames {
	return cdcNames{
		slot: sanitizeIdent("brk_slot_"+pipelineID+"_"+nodeID, maxPGIdent),
		pub:  sanitizeIdent("brk_pub_"+pipelineID+"_"+nodeID, maxPGIdent),
	}
}

// sanitizeIdent lowercases and keeps only [a-z0-9_], so the result is a legal
// Postgres replication-slot name, and truncates to max characters.
func sanitizeIdent(s string, max int) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	out := b.String()
	if len(out) > max {
		out = out[:max]
	}
	return out
}

// cdcPlaceholder renders a bind placeholder for a parameterized statement: $N
// for Postgres, ? for the others.
func cdcPlaceholder(dialectName string, n int) string {
	if dialectName == "postgres" {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}
