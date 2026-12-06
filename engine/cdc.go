package engine

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Log-based change data capture (CDC): a source that reads a database's own
// change log (Postgres WAL via logical decoding, Oracle redo via LogMiner, ...)
// instead of re-querying a table on a cursor. It is the near-real-time tier of
// the near-real-time tier of an incremental migrate: the same read-from-offset /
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
// Key (the row's key columns, enough to find it in the destination).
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
	// order, at most max events, and returns the position to store after they
	// are applied. With no new changes it returns fromPos unchanged.
	Drain(ctx context.Context, fromPos string, max int) (events []ChangeEvent, newPos string, err error)
	// CurrentPosition returns the log's current end, the start position for a
	// snapshot taken against capture objects that already exist.
	CurrentPosition(ctx context.Context) (string, error)
	// Close releases the backend connection. It does NOT drop the capture
	// objects: the slot must survive between runs so no change is lost.
	Close() error
}

// applyChangeEvents writes a drained change-set to the destination: inserts and
// updates become an upsert on the key columns, deletes become a delete by key
// (or a soft-delete tombstone when the migrate keeps removed rows). It applies in
// the events' order so a later change to a key supersedes an earlier one.
//
// The apply is idempotent on the key, so replaying a batch after a crash
// between apply and offset-save converges to the same destination state: at-
// least-once delivery plus an idempotent apply is effectively-once for a
// replica.
func applyChangeEvents(ctx context.Context, destURI, dialect, table string, keyColumns []string, events []ChangeEvent, softDelete bool) (upserts, deletes int, err error) {
	if len(events) == 0 {
		return 0, 0, nil
	}
	if len(keyColumns) == 0 {
		return 0, 0, fmt.Errorf("cdc apply: table %q needs key columns to apply changes by key", table)
	}
	d := getDialect(dialect)

	for _, ev := range events {
		switch ev.Op {
		case ChangeInsert, ChangeUpdate:
			// Columns come from the row itself, not a fixed list: a pgoutput
			// UPDATE omits unchanged TOASTed columns, so the event carries only
			// the columns that were actually sent, and the upsert touches those.
			cols := sortedKeys(ev.After)
			ds := &common.DataSet{Columns: cols, Rows: []common.DataRow{ev.After}}
			cfg := SQLGenConfig{Dialect: dialect, Table: table, Mode: ModeUpsert, KeyColumns: keyColumns, BatchSize: 1}
			stmt, gerr := GenerateSQL(cfg, ds)
			if gerr != nil {
				return upserts, deletes, fmt.Errorf("cdc apply: build upsert for %q: %w", table, gerr)
			}
			if _, eerr := ExecuteSQLContext(ctx, destURI, stmt); eerr != nil {
				return upserts, deletes, fmt.Errorf("cdc apply: upsert into %q: %w", table, eerr)
			}
			upserts++
		case ChangeDelete:
			stmt, args := deleteByKeySQL(d, table, keyColumns, ev.Key, softDelete)
			if _, eerr := execWithArgs(ctx, destURI, stmt, args); eerr != nil {
				return upserts, deletes, fmt.Errorf("cdc apply: delete from %q: %w", table, eerr)
			}
			deletes++
		}
	}
	return upserts, deletes, nil
}

// deleteByKeySQL builds the statement that removes (or tombstones) a row by its
// key columns. A soft-delete migrate stamps the reserved deleted-at column instead
// of deleting, so a row removed at the source is kept and marked.
func deleteByKeySQL(d dialect, table string, keyColumns []string, key common.DataRow, softDelete bool) (string, []interface{}) {
	conds := make([]string, 0, len(keyColumns))
	args := make([]interface{}, 0, len(keyColumns))
	for i, k := range keyColumns {
		conds = append(conds, d.quoteIdent(k)+" = "+cdcPlaceholder(d.name, i+1))
		args = append(args, key[k])
	}
	where := strings.Join(conds, " AND ")
	if softDelete {
		col := d.quoteIdent(deletedAtColumn)
		return "UPDATE " + d.quoteIdent(table) + " SET " + col + " = CURRENT_TIMESTAMP WHERE " + col + " IS NULL AND " + where, args
	}
	return "DELETE FROM " + d.quoteIdent(table) + " WHERE " + where, args
}

// cdcSlotName and cdcPublicationName derive the stable, per-node Postgres slot
// and publication names a capture owns. They must survive between runs, so they
// are a deterministic function of the pipeline and node, and valid Postgres
// identifiers (lowercase, <=63 chars).
func cdcSlotName(pipelineID, nodeID string) string {
	return sanitizeIdent("brk_slot_"+pipelineID+"_"+nodeID, 63)
}

func cdcPublicationName(pipelineID, nodeID string) string {
	return sanitizeIdent("brk_pub_"+pipelineID+"_"+nodeID, 63)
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

// execWithArgs runs a parameterized statement (ExecuteSQLContext takes no
// args). Used by the CDC delete-by-key apply, whose key values must bind, not
// be rendered as literals.
func execWithArgs(ctx context.Context, uri, query string, args []interface{}) (int64, error) {
	driver, dsn, err := DetectDriver(uri)
	if err != nil {
		return 0, err
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	res, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}
