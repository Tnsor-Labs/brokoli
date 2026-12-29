package engine

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// overwrites reports whether a write mode replaces the table's content.
// "replace" is its older name.
func overwrites(mode string) bool {
	mode = strings.TrimSpace(mode)
	return strings.EqualFold(mode, ModeOverwrite) || strings.EqualFold(mode, "replace")
}

// writeNoRows is a write of a result without rows. An overwrite makes the
// table's content exactly the result, so it empties the table; every other
// mode has nothing to do.
//
// It is one statement and not the ordinary write path, because an empty
// result often has no column names either, and neither an INSERT nor a COPY
// can be written without them.
func (r *Runner) writeNoRows(ctx context.Context, nodeID, uri string, cfg SQLGenConfig) error {
	return r.clearOrLeave(nodeID, cfg.Table, cfg.Mode, cfg.CreateTable, func() error {
		if bulkOnly(cfg.Dialect) {
			cfg.CreateTable = false
			w, _ := bulkWriterFor(cfg)
			_, err := w(ctx, uri, cfg, nil, func() (*common.DataSet, error) { return nil, io.EOF })
			return err
		}
		if err := validateIdentifier(cfg.Table); err != nil {
			return fmt.Errorf("invalid identifier %q: %w", cfg.Table, err)
		}
		_, err := ExecuteSQLContext(ctx, uri, getDialect(cfg.Dialect).clearTable(cfg.Table, cfg.Truncate))
		return err
	})
}

// writeNoRowsToBigQuery is writeNoRows for BigQuery, where a load creates the
// table it needs, so a table that is not there is never an error.
func (r *Runner) writeNoRowsToBigQuery(ctx context.Context, node models.Node, uri, table string) error {
	return r.clearOrLeave(node.ID, table, sinkMode(node), true, func() error {
		if err := validateIdentifier(table); err != nil {
			return fmt.Errorf("invalid identifier %q: %w", table, err)
		}
		config, auth, err := r.bigQueryRequest(node)
		if err != nil {
			return err
		}
		_, err = QueryBigQuery(ctx, uri, "TRUNCATE TABLE `"+table+"`", config, auth)
		return err
	})
}

// clearOrLeave runs clear if mode is an overwrite, and says in the run's log
// what happened to the table. With creates set, the node makes its table, and
// one that is missing is left to the first run that has rows: only they tell
// what types its columns have.
func (r *Runner) clearOrLeave(nodeID, table, mode string, creates bool, clear func() error) error {
	if !overwrites(mode) {
		r.log(nodeID, models.LogLevelInfo, "No rows to write to %q", table)
		return nil
	}
	if err := clear(); err != nil {
		if creates && isMissingTableError(err) {
			r.log(nodeID, models.LogLevelInfo, "No rows to write, and %q does not exist yet", table)
			return nil
		}
		return fmt.Errorf("clear %s: %w", table, err)
	}
	r.log(nodeID, models.LogLevelInfo, "The result has no rows, so the overwrite emptied %q", table)
	return nil
}
