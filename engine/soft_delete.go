package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Soft delete keeps rows that have left the source instead of dropping them,
// stamping a deletion time in a reserved column. It is driven by a sentinel so
// it needs no record of which keys are live:
//
//  1. before the load, every currently-live row (deleted_at IS NULL) is
//     stamped with the sentinel time;
//  2. the full-refresh load runs as an upsert that writes deleted_at = NULL
//     for every source row, clearing the sentinel on the rows that are back;
//  3. after the load, whatever still carries the sentinel is a row that is no
//     longer in the source, so it gets the real deletion time.
//
// Rows deleted on an earlier run keep their original (real, non-sentinel)
// timestamp throughout, and a row that reappears in the source is un-deleted
// in step 2. The markers are written as plain timestamp strings, valid whether
// the column ended up TEXT or a real timestamp type on any dialect.

// deletedAtColumn is the reserved tombstone column a soft-delete sync writes.
const deletedAtColumn = "__brokoli_deleted_at"

// softDeleteSentinel is the "pending this run" marker. It is a real, valid
// timestamp literal that no genuine deletion will ever carry (deletions use the
// current time), so finalize can tell the two apart.
const softDeleteSentinel = "1970-01-01 00:00:00"

// addDeletedAtColumn adds the tombstone column to a dataset with a NULL value
// in every row, so the load writes NULL for each source row (keeping present
// rows un-deleted) and the create/reconcile path gives the destination the
// column.
func addDeletedAtColumn(ds *common.DataSet) {
	if ds == nil {
		return
	}
	for _, c := range ds.Columns {
		if strings.EqualFold(c, deletedAtColumn) {
			return // already present
		}
	}
	ds.Columns = append(ds.Columns, deletedAtColumn)
	for _, row := range ds.Rows {
		row[deletedAtColumn] = nil
	}
}

// markSoftDeletePending stamps every currently-live row with the sentinel
// before the load. It is a no-op when the destination does not exist yet (the
// first run) or does not carry the tombstone column.
func (r *Runner) markSoftDeletePending(ctx context.Context, destURI string, d dialect, table string) error {
	_, cols, ok := destTableColumns(ctx, destURI, d, table)
	if !ok || !containsFold(cols, deletedAtColumn) {
		return nil
	}
	col := d.quoteIdent(deletedAtColumn)
	stmt := "UPDATE " + d.quoteIdent(table) + " SET " + col + " = '" + softDeleteSentinel + "' WHERE " + col + " IS NULL" + d.terminator
	if _, err := ExecuteSQLContext(ctx, destURI, stmt); err != nil {
		return fmt.Errorf("soft delete: mark rows pending in %s: %w", table, err)
	}
	return nil
}

// finalizeSoftDeletes stamps the real deletion time on the rows that still
// carry the sentinel after the load: the rows that were live before and are no
// longer in the source.
func (r *Runner) finalizeSoftDeletes(ctx context.Context, destURI string, d dialect, table string, node models.Node) error {
	_, cols, ok := destTableColumns(ctx, destURI, d, table)
	if !ok || !containsFold(cols, deletedAtColumn) {
		return nil
	}
	col := d.quoteIdent(deletedAtColumn)
	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	stmt := "UPDATE " + d.quoteIdent(table) + " SET " + col + " = '" + now + "' WHERE " + col + " = '" + softDeleteSentinel + "'" + d.terminator
	n, err := ExecuteSQLContext(ctx, destURI, stmt)
	if err != nil {
		return fmt.Errorf("soft delete: mark removed rows in %s: %w", table, err)
	}
	if n > 0 {
		r.log(node.ID, models.LogLevelInfo, "soft delete: %d row(s) left the source and were marked deleted in %s (kept, not dropped)", n, table)
	}
	return nil
}

// containsFold reports whether cols holds target, case-insensitively.
func containsFold(cols []string, target string) bool {
	for _, c := range cols {
		if strings.EqualFold(c, target) {
			return true
		}
	}
	return false
}
