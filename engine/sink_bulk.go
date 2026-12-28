package engine

import (
	"context"
	"fmt"
	"io"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// sinkWriteConfig is how a sink_db node writes, and where.
func sinkWriteConfig(node models.Node) (uri string, cfg SQLGenConfig) {
	uri = getStr(node.Config, "uri")
	return uri, SQLGenConfig{
		Dialect:     dialectForURI(uri),
		Table:       getStr(node.Config, "table"),
		Mode:        getStr(node.Config, "mode"),
		KeyColumns:  configStringSlice(node.Config["key_columns"]),
		DedupPolicy: getStr(node.Config, "dedup_policy"),
		CreateTable: boolConfig(node.Config["create_table"]),
		Truncate:    boolConfig(node.Config["truncate"]),
		TableEngine: getStr(node.Config, "table_engine"),
	}
}

// canBulkWrite reports whether a bulk writer takes the write, once it has the
// statement that creates the table.
func canBulkWrite(cfg SQLGenConfig) bool {
	cfg.CreateTable = false
	_, ok := bulkWriterFor(cfg)
	return ok
}

// sinkInput opens the rows of a sink from the start.
type sinkInput func() (DatasetBatchReader, io.Closer, error)

// bulkSink writes the input of a sink with the bulk writer of its database.
// The rows are read a second time when the table is created and a column's
// type can only be told from its values.
func (r *Runner) bulkSink(ctx context.Context, nodeID, uri string, cfg SQLGenConfig, columns []string, schema columnSchema, attempt int, input sinkInput) (int64, error) {
	cfg = r.createWithCarriedTypes(nodeID, cfg, columns, schema)
	if err := r.checkMySQLUpsertKey(ctx, nodeID, uri, cfg); err != nil {
		return 0, fmt.Errorf("sink_db: %w", err)
	}
	// #376: the statement that creates the table runs in the writer's own
	// transaction.
	cfg, err := bulkCreateReady(cfg, columns, input.types(ctx))
	if err != nil {
		return 0, fmt.Errorf("sink_db: %w", err)
	}
	write, ok := bulkWriterFor(cfg)
	if !ok {
		return 0, fmt.Errorf("no bulk writer for %q (dispatch bug: eligibility should have caught this)", cfg.Dialect)
	}
	batches, closer, err := input()
	if err != nil {
		return 0, fmt.Errorf("open streamed input: %w", err)
	}
	defer closer.Close()
	reuseRows(batches) // a writer is done with a batch when it asks for the next
	r.recordBulkWrite(nodeID, attempt, cfg.Dialect, cfg.Table)
	written, err := write(ctx, uri, cfg, columns, batches.Next)
	if err != nil {
		return 0, fmt.Errorf("bulk write to %s: %w", cfg.Table, err)
	}
	return written, nil
}

// types infers the types of columns from every row, one batch at a time.
func (input sinkInput) types(ctx context.Context) typeSource {
	return func(columns []string) (map[string]string, error) {
		batches, closer, err := input()
		if err != nil {
			return nil, fmt.Errorf("open streamed input: %w", err)
		}
		defer closer.Close()
		reuseRows(batches)
		seen := make([]seenValues, len(columns))
		for {
			batch, err := batches.Next()
			if err == io.EOF {
				break
			}
			if err == nil {
				err = ctx.Err()
			}
			if err != nil {
				return nil, fmt.Errorf("infer the column types: %w", err)
			}
			for _, row := range batch.Rows {
				for i, column := range columns {
					seen[i].add(row[column])
				}
			}
		}
		types := make(map[string]string, len(columns))
		for i, column := range columns {
			types[column] = seen[i].columnType()
		}
		return types, nil
	}
}

// createWithCarriedTypes has a table that is created take the types which the
// nodes before the sink could report (#363).
func (r *Runner) createWithCarriedTypes(nodeID string, cfg SQLGenConfig, columns []string, schema columnSchema) SQLGenConfig {
	switch {
	case !cfg.CreateTable:
	case schema.anyKnown(columns):
		cfg.ColumnTypes = schema
		r.log(nodeID, models.LogLevelInfo,
			"Creating %s from %d of %d column types carried from upstream; the rest are inferred from values",
			cfg.Table, schema.countKnown(columns), len(columns))
	default:
		r.log(nodeID, models.LogLevelWarning,
			"No column types reached this sink, so %s will be created from sampled values -- "+
				"widths and precision may not match the source", cfg.Table)
	}
	return cfg
}

// warnOfRepeatedAppend is ADR-027's resume carve-out, surfaced in the run at
// risk rather than only in the ADR. ClickHouse has no transactions, so the
// failed attempt this run resumes from may have durably committed some of its
// batches -- re-running the append writes them again. The operator reading
// this run's log is exactly the person who needs to know.
func (r *Runner) warnOfRepeatedAppend(nodeID, uri string) {
	if dialectForURI(uri) != "clickhouse" || r.run == nil || r.run.ResumedFromRunID == "" {
		return
	}
	r.log(nodeID, models.LogLevelWarning,
		"This resumed run re-runs a ClickHouse write. Batches the failed attempt already committed "+
			"are still in the table (ClickHouse has no transaction to roll them back), so an append can "+
			"duplicate rows. Use overwrite for idempotent re-runs, or deduplicate downstream "+
			"(e.g. a ReplacingMergeTree table)")
}

// wholeDataset reads a dataset that is in memory as one batch.
type wholeDataset struct {
	ds   *common.DataSet
	done bool
}

func (w *wholeDataset) Columns() []string { return w.ds.Columns }

func (w *wholeDataset) Next() (*common.DataSet, error) {
	if w.done {
		return nil, io.EOF
	}
	w.done = true
	return w.ds, nil
}
