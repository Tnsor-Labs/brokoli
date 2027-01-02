package engine

import (
	"context"
	"fmt"

	"github.com/Tnsor-Labs/brokoli/models"
)

// runSourceDB reads under ctx, the attempt's context, so a timed-out or
// cancelled attempt's query is cancelled in the database. It used a
// background context with a five-minute ceiling, and the run's context
// for native and BigQuery sources, so a query outlived its attempt.
func (r *Runner) runSourceDB(ctx context.Context, node models.Node, attempt int) (nodeExecutionResult, error) {
	if native, err := r.nativeSourceRequest(ctx, node); err != nil {
		return nodeExecutionResult{}, err
	} else if native != nil {
		maxRows := 0
		if r.dryRun {
			maxRows = r.dryRunMaxRows
		}
		return r.runNativeSource(ctx, node, native, attempt, maxRows)
	}
	uri, _ := node.Config["uri"].(string)
	query, _ := node.Config["query"].(string)
	if uri == "" {
		return nodeExecutionResult{}, fmt.Errorf("source_db node requires 'uri' config")
	}
	if query == "" {
		return nodeExecutionResult{}, fmt.Errorf("source_db node requires 'query' config")
	}

	query, args, err := r.bindNodeSQL(ctx, uri, query)
	if err != nil {
		return nodeExecutionResult{}, fmt.Errorf("source_db query: %w", err)
	}
	r.recordExecutedSQL(node.ID, attempt, query)
	if isBigQueryURI(uri) {
		config, auth, err := r.bigQueryRequest(node)
		if err != nil {
			return nodeExecutionResult{}, err
		}
		ds, err := QueryBigQuery(ctx, uri, query, config, auth, args...)
		if err != nil {
			return nodeExecutionResult{}, fmt.Errorf("query BigQuery: %w", err)
		}
		r.log(node.ID, models.LogLevelInfo, "Queried %d rows, %d columns from BigQuery", len(ds.Rows), len(ds.Columns))
		return nodeExecutionResult{output: ds}, nil
	}
	ds, err := QueryDatabaseContext(ctx, uri, query, args...)
	if err != nil {
		return nodeExecutionResult{}, fmt.Errorf("query database: %w", err)
	}
	r.log(node.ID, models.LogLevelInfo, "Queried %d rows, %d columns from database", len(ds.Rows), len(ds.Columns))

	// #363: the server already knows what these columns are. Ask it, so a
	// downstream sink creating a table does not have to guess from the
	// values. Only when something downstream would use the answer -- this
	// is a second round trip, and most pipelines have no use for it.
	return nodeExecutionResult{output: ds, outputSchema: r.sourceSchema(node, uri, query, args...)}, nil
}

// sourceSchema probes a source's column types, or returns nil.
//
// Every failure is nil, never an error: a source that cannot report types is
// the absent-capability-degrades path (a file source never could), and the
// consumer falls back to inference exactly as before.
func (r *Runner) sourceSchema(node models.Node, uri, query string, args ...any) columnSchema {
	if !r.schemaCarryWanted() {
		return nil
	}
	if isBigQueryURI(uri) {
		config, auth, err := r.bigQueryRequest(node)
		if err != nil {
			r.log(node.ID, models.LogLevelWarning, "BigQuery dry-run schema discovery skipped: %v", err)
			return nil
		}
		schema, bytesProcessed, err := bigQuerySourceSchema(r.ctx, uri, query, config, auth, args...)
		if err != nil {
			r.log(node.ID, models.LogLevelWarning, "BigQuery dry-run schema discovery failed: %v", err)
			return nil
		}
		r.log(node.ID, models.LogLevelInfo, "BigQuery dry run discovered %d columns; estimated %d bytes processed", len(schema), bytesProcessed)
		return schema
	}
	types, _, ok := sourceColumnTypes(r.ctx, uri, query, args...)
	if !ok {
		r.log(node.ID, models.LogLevelWarning,
			"This source could not report its column types, so a downstream create_table will "+
				"infer them from values -- widths and precision may not match")
		return nil
	}
	return columnSchema(types)
}
