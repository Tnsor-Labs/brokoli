package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Bad-row routing: a single row the destination rejects (a bad value, a
// failed constraint, a type the column will not hold) must not fail a whole
// managed sync. When a chunk's write fails on a row-level (deterministic)
// error and the node opts in, the chunk is replayed one row at a time: the
// rows the destination accepts are written, and each row it rejects is
// quarantined in a side table "<table>_rejects" with the error and the row
// as JSON, so the run finishes with the good data and a person can see
// exactly which rows did not make it and why.
//
// This runs only on the failure path. A chunk that writes cleanly never
// touches any of this, so the happy path keeps its batch speed. A transient
// error (a dropped connection, a deadlock) is NOT a bad row: it is returned
// unchanged so the node's retry handles it, and nothing is quarantined.

// rejectRoutingEnabled reports whether this node opts into quarantining bad
// rows. Managed syncs set it; other pipelines keep the fail-on-bad-row
// behavior unless they ask for this.
func rejectRoutingEnabled(node models.Node) bool {
	return boolConfig(node.Config["route_rejects"])
}

// writeChunkWithRejects writes one chunk, quarantining the rows the
// destination rejects. It first tries the chunk as one statement (the fast
// path). If that fails with a deterministic error, it replays the chunk row
// by row, writing the good rows and routing each rejected row to the rejects
// table. It returns how many rows were written and how many were quarantined.
//
// A transient failure of the whole-chunk write is returned as-is (good=0),
// so the caller's retry can run: a blip is not a bad row.
func (r *Runner) writeChunkWithRejects(
	ctx context.Context, nodeID, destURI string, cfg SQLGenConfig, chunk *common.DataSet, rejectsTable string,
) (written int, rejected int, err error) {
	sql, gerr := GenerateSQL(cfg, chunk)
	if gerr != nil {
		return 0, 0, gerr
	}
	affected, xerr := ExecuteSQLContext(ctx, destURI, sql)
	if xerr == nil {
		return int(affected), 0, nil
	}
	// Only a per-row data error is worth replaying: a transient blip belongs
	// to the node's retry, and a schema error (a missing column or table)
	// fails every row alike, so routing it would quarantine the whole batch
	// rather than surface the real problem. Both are returned unchanged.
	// A multi-row INSERT is atomic, so a failed chunk committed nothing and
	// replaying it row by row cannot double-write.
	if !isRowDataError(xerr) {
		return 0, 0, xerr
	}

	r.log(nodeID, models.LogLevelWarning,
		"a row in this batch was rejected by %s; replaying the batch one row at a time to keep the good rows and quarantine the bad ones",
		cfg.Table)

	// Per-row writes append/upsert the same way the chunk did; a single
	// CREATE is never replayed per row.
	rowCfg := cfg
	rowCfg.CreateTable = false
	rowCfg.CreateDDL = ""
	if strings.EqualFold(strings.TrimSpace(rowCfg.Mode), ModeOverwrite) || strings.EqualFold(strings.TrimSpace(rowCfg.Mode), "replace") {
		// The chunk's overwrite already cleared the table (or would have);
		// per-row writes must append, not clear once per row.
		rowCfg.Mode = ModeAppend
	}

	for _, row := range chunk.Rows {
		one := &common.DataSet{Columns: chunk.Columns, Rows: []common.DataRow{row}}
		rowSQL, rerr := GenerateSQL(rowCfg, one)
		if rerr != nil {
			// Cannot even render this row: quarantine it rather than fail.
			if qerr := r.quarantineRow(ctx, destURI, cfg.Dialect, rejectsTable, chunk.Columns, row, rerr); qerr != nil {
				return written, rejected, qerr
			}
			rejected++
			continue
		}
		if _, oerr := ExecuteSQLContext(ctx, destURI, rowSQL); oerr != nil {
			// Quarantine only a row the destination genuinely refused on its
			// data. A transient error (retry it) or a schema error (fails
			// every row) is not this row's fault: stop and return it.
			if !isRowDataError(oerr) {
				return written, rejected, oerr
			}
			if qerr := r.quarantineRow(ctx, destURI, cfg.Dialect, rejectsTable, chunk.Columns, row, oerr); qerr != nil {
				return written, rejected, qerr
			}
			rejected++
			continue
		}
		written++
	}
	return written, rejected, nil
}

// quarantineRow writes one rejected row to the rejects table, creating the
// table on first use. The row is stored as JSON in a single text column, so
// a value the destination's typed column could not hold is still captured --
// the rejects table never shares the types that rejected the row.
func (r *Runner) quarantineRow(
	ctx context.Context, destURI, dialect, rejectsTable string, columns []string, row common.DataRow, cause error,
) error {
	if err := r.ensureRejectsTable(ctx, destURI, dialect, rejectsTable); err != nil {
		return fmt.Errorf("create rejects table %s: %w", rejectsTable, err)
	}
	ordered := make(map[string]interface{}, len(row))
	for _, c := range columns {
		ordered[c] = row[c]
	}
	payload, merr := json.Marshal(ordered)
	if merr != nil {
		payload = []byte(fmt.Sprintf("%v", row))
	}
	reason := humanizeDBError(cause, dbErrorHints{Role: "destination", Table: rejectsTable})
	if reason == "" {
		reason = cause.Error()
	}
	d := getDialect(dialect)
	stmt := "INSERT INTO " + d.quoteIdent(rejectsTable) +
		" (brk_rejected_at, brk_error, brk_row) VALUES (" +
		nowExpr(dialect) + ", " + sqlTextLiteral(reason) + ", " + sqlTextLiteral(string(payload)) + ")" + d.terminator
	if _, err := ExecuteSQLContext(ctx, destURI, stmt); err != nil {
		return fmt.Errorf("write rejected row to %s: %w", rejectsTable, err)
	}
	return nil
}

// ensureRejectsTable creates the side table once per run. Its columns are
// fixed and dialect-portable: when the row was rejected, it was a timestamp,
// a message and text, never the destination's own types.
func (r *Runner) ensureRejectsTable(ctx context.Context, destURI, dialect, rejectsTable string) error {
	d := getDialect(dialect)
	ts := "TIMESTAMP"
	if dialect == "postgres" {
		ts = "TIMESTAMPTZ"
	}
	stmt := "CREATE TABLE IF NOT EXISTS " + d.quoteIdent(rejectsTable) + " (" +
		d.quoteIdent("brk_rejected_at") + " " + ts + ", " +
		d.quoteIdent("brk_error") + " TEXT, " +
		d.quoteIdent("brk_row") + " TEXT)" + d.terminator
	_, err := ExecuteSQLContext(ctx, destURI, stmt)
	return err
}

// nowExpr is the dialect's current-timestamp expression.
func nowExpr(dialect string) string {
	switch dialect {
	case "sqlite":
		return "CURRENT_TIMESTAMP"
	default:
		return "CURRENT_TIMESTAMP"
	}
}

// sqlTextLiteral renders a string as a quoted SQL literal, doubling single
// quotes. Used only for values this file controls (a message, a JSON row),
// never for identifiers.
func sqlTextLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// rejectsTableName is the side table a table's rejected rows go to. A
// schema-qualified destination keeps its schema; the leaf gets the suffix.
func rejectsTableName(destTable string) string {
	if i := strings.LastIndex(destTable, "."); i >= 0 {
		return destTable[:i+1] + strings.Trim(destTable[i+1:], `"`) + "_rejects"
	}
	return strings.Trim(destTable, `"`) + "_rejects"
}
