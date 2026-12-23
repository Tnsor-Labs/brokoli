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
	// publication + replication slot, say) and returns the log position at
	// which a consistent initial snapshot sits. created reports whether this
	// call made the capture objects (so the caller knows to take the snapshot).
	EnsureSetup(ctx context.Context, tables []string) (startPos string, created bool, err error)
	// Drain reads changes from fromPos up to the log's current end, in commit
	// order, and returns the position to store after they are applied. It
	// stops at the end of the transaction that reaches max events, so a batch
	// never holds part of a transaction. fromPos must already be applied and
	// stored: the source is told it may forget the log before it.
	Drain(ctx context.Context, fromPos string, max int) (events []ChangeEvent, newPos string, err error)
	// CurrentPosition returns the log's current end, the start position for a
	// snapshot taken against capture objects that already exist.
	CurrentPosition(ctx context.Context) (string, error)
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
}

// cdcUpsertBatch is how many rows one upsert statement carries.
const cdcUpsertBatch = 500

// apply writes events in one transaction and reports how many rows it wrote
// and removed. Only each key's final state is written, so a row changed many
// times in a batch costs one write.
//
// It is idempotent on the key: replaying a batch after a crash between the
// apply and the saved position leaves the destination the same.
func (a changeApplier) apply(ctx context.Context, events []ChangeEvent) (upserts, deletes int, err error) {
	if len(events) == 0 {
		return 0, 0, nil
	}
	if len(a.keyColumns) == 0 {
		return 0, 0, fmt.Errorf("cdc apply: table %q needs key columns to apply changes by key", a.table)
	}
	groups, removed, err := a.collapse(events)
	if err != nil {
		return 0, 0, err
	}

	driver, dsn, err := DetectDriver(a.uri)
	if err != nil {
		return 0, 0, err
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return 0, 0, fmt.Errorf("cdc apply: open destination: %w", RedactDSNError(err, dsn))
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("cdc apply: open destination: %w", RedactDSNError(err, dsn))
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after the commit

	// Deletes go first: a new row may reuse a unique value a removed row had.
	if err := a.deleteRows(ctx, tx, removed); err != nil {
		return 0, 0, err
	}
	for _, g := range groups {
		stmts, err := GenerateSQL(SQLGenConfig{
			Dialect: a.dialect, Table: a.table, Mode: ModeUpsert,
			KeyColumns: a.keyColumns, BatchSize: cdcUpsertBatch,
		}, g)
		if err != nil {
			return 0, 0, fmt.Errorf("cdc apply: build upsert for %q: %w", a.table, err)
		}
		for _, stmt := range splitStatements(stmts) {
			if strings.TrimSpace(stmt) == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return 0, 0, fmt.Errorf("cdc apply: upsert into %q: %w", a.table, err)
			}
		}
		upserts += len(g.Rows)
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("cdc apply: commit: %w", err)
	}
	return upserts, len(removed), nil
}

// keyState is what a batch leaves one key as: a row to write, or removed.
type keyState struct {
	key common.DataRow
	row common.DataRow // nil when the row was removed
}

// collapse reduces events to the final state of each key: the rows to write,
// grouped by the columns they carry, and the keys to remove.
//
// Rows differ in columns because Postgres leaves out a large value an update
// did not change; writing the group's own columns keeps the stored one.
func (a changeApplier) collapse(events []ChangeEvent) (groups []*common.DataSet, removed []common.DataRow, err error) {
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
		for col, v := range row {
			st.row[col] = v
		}
		return nil
	}

	for _, ev := range events {
		if ev.Op == ChangeDelete {
			if err := set(ev.Key, nil); err != nil {
				return nil, nil, err
			}
			continue
		}
		// An update that changed the key moved the row: the old key is gone.
		if len(ev.Before) > 0 {
			before, err := a.keyID(ev.Before)
			if err != nil {
				return nil, nil, err
			}
			if after, err := a.keyID(ev.After); err != nil {
				return nil, nil, err
			} else if before != after {
				if err := set(ev.Before, nil); err != nil {
					return nil, nil, err
				}
			}
		}
		row := maps.Clone(ev.After)
		if a.softDelete {
			row[deletedAtColumn] = nil
		}
		if err := set(ev.After, row); err != nil {
			return nil, nil, err
		}
	}

	byColumns := map[string]*common.DataSet{}
	for _, id := range order {
		st := states[id]
		if st.row == nil {
			removed = append(removed, st.key)
			continue
		}
		cols := slices.Sorted(maps.Keys(st.row))
		shape := strings.Join(cols, "\x00")
		g, ok := byColumns[shape]
		if !ok {
			g = &common.DataSet{Columns: cols}
			byColumns[shape] = g
			groups = append(groups, g)
		}
		g.Rows = append(g.Rows, st.row)
	}
	return groups, removed, nil
}

// keyID identifies a row by its key columns. A change without one of them
// cannot be applied: the source sends only its own key columns for a delete,
// so key_columns must be part of the source table's replica identity.
func (a changeApplier) keyID(row common.DataRow) (string, error) {
	vals := make([]interface{}, len(a.keyColumns))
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
	if err := validateIdentifier(a.table); err != nil {
		return fmt.Errorf("cdc apply: table %q: %w", a.table, err)
	}
	stmt, err := tx.PrepareContext(ctx, deleteByKeySQL(getDialect(a.dialect), a.table, a.keyColumns, a.softDelete))
	if err != nil {
		return fmt.Errorf("cdc apply: delete from %q: %w", a.table, err)
	}
	defer stmt.Close()
	args := make([]interface{}, len(a.keyColumns))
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
// key columns. A soft-delete migrate stamps the reserved deleted-at column instead
// of deleting, so a row removed at the source is kept and marked.
func deleteByKeySQL(d dialect, table string, keyColumns []string, softDelete bool) string {
	conds := make([]string, 0, len(keyColumns))
	for i, k := range keyColumns {
		conds = append(conds, d.quoteIdent(k)+" = "+cdcPlaceholder(d.name, i+1))
	}
	where := strings.Join(conds, " AND ")
	if softDelete {
		col := d.quoteIdent(deletedAtColumn)
		return "UPDATE " + d.quoteIdent(table) + " SET " + col + " = CURRENT_TIMESTAMP WHERE " + col + " IS NULL AND " + where
	}
	return "DELETE FROM " + d.quoteIdent(table) + " WHERE " + where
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
