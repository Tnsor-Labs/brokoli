package engine

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// runSinkDB writes under ctx, the attempt's context: when the attempt
// times out or the run is cancelled, the write is cancelled with it. It
// used to write under the run's context or a background one, so a write
// blocked on a lock carried on after its attempt gave up, and the retry
// wrote the rows a second time.
func (r *Runner) runSinkDB(ctx context.Context, node models.Node, input *common.DataSet, inputSchema columnSchema, attempt int) (*common.DataSet, error) {
	if input == nil {
		return nil, fmt.Errorf("sink_db node requires input data")
	}

	uri, _ := node.Config["uri"].(string)
	if uri == "" {
		return nil, fmt.Errorf("sink_db node requires 'uri' config")
	}
	if err := RefuseUnearnedWrite(uri, sinkMode(node)); err != nil {
		return nil, fmt.Errorf("sink_db: %w", err)
	}
	if isBigQueryURI(uri) {
		if len(input.Rows) == 1 {
			if _, ok := input.Rows[0]["sql_output"].(string); ok {
				return nil, fmt.Errorf("sink_db: BigQuery does not support SQL execution in this build")
			}
		}
		table, _ := node.Config["table"].(string)
		if table == "" {
			return nil, fmt.Errorf("sink_db requires a 'table' for BigQuery")
		}
		if len(input.Rows) == 0 {
			if err := r.writeNoRowsToBigQuery(ctx, node, uri, table); err != nil {
				return nil, fmt.Errorf("sink_db: %w", err)
			}
			return nil, nil
		}
		mode, _ := node.Config["mode"].(string)
		config, auth, err := r.bigQueryRequest(node)
		if err != nil {
			return nil, fmt.Errorf("sink_db: %w", err)
		}
		if err := LoadBigQuery(ctx, uri, table, mode, input, config, auth); err != nil {
			return nil, fmt.Errorf("sink_db: %w", err)
		}
		r.log(node.ID, models.LogLevelInfo, "Loaded %d rows into BigQuery table %s", len(input.Rows), table)
		return nil, nil
	}
	if err := refuseNativeDatabase(uri, "writes"); err != nil {
		return nil, fmt.Errorf("sink_db: %w", err)
	}
	r.warnOfRepeatedAppend(node.ID, uri)

	// Path 1 (kept for back-compat): an upstream sql_generate node already
	// produced ready-to-run SQL in a single sql_output row.
	if len(input.Rows) == 1 {
		if s, ok := input.Rows[0]["sql_output"].(string); ok && s != "" {
			if bulkOnly(dialectForURI(uri)) {
				return nil, errors.New("sink_db: Oracle does not run the SQL of a sql_generate node; give the sink the rows and a table instead")
			}
			// Author-written (#667): a person wrote this SQL in a
			// sql_generate node and that node forwarded it here.
			r.recordExecutedSQL(node.ID, attempt, s)
			return r.execSinkSQL(ctx, node, uri, s)
		}
	}

	// Path 2: generate INSERT/UPSERT/overwrite SQL from table + mode + the
	// input rows, so sink_db writes a dataset on its own — no sql_generate
	// node required (brokoli-sdk#12).
	_, cfg := sinkWriteConfig(node)
	if cfg.Table == "" {
		return nil, fmt.Errorf("sink_db requires a 'table' (or input from a sql_generate node providing sql_output)")
	}
	if len(input.Rows) == 0 {
		if err := r.writeNoRows(ctx, node.ID, uri, cfg); err != nil {
			return nil, fmt.Errorf("sink_db: %w", err)
		}
		return nil, nil
	}
	if canBulkWrite(cfg) {
		// Appends and overwrites go through the dialect's bulk path where one
		// exists -- Postgres COPY (measured at 3.3x on 25k rows, see
		// copy_postgres.go), MySQL LOAD DATA LOCAL INFILE (see bulk_mysql.go)
		// -- which carries the rows as data instead of rendering them into
		// megabytes of SQL text for the server to parse back.
		affected, err := r.bulkSink(ctx, node.ID, uri, cfg, input.Columns, inputSchema, attempt, func() (DatasetBatchReader, io.Closer, error) {
			return &wholeDataset{ds: input}, io.NopCloser(nil), nil
		})
		if err != nil {
			return nil, err
		}
		r.log(node.ID, models.LogLevelInfo, "Bulk-loaded %d rows into %s", affected, cfg.Table)
		return nil, nil
	}
	cfg = r.createWithCarriedTypes(node.ID, cfg, input.Columns, inputSchema)
	if err := r.checkMySQLUpsertKey(ctx, node.ID, uri, cfg); err != nil {
		return nil, fmt.Errorf("sink_db: %w", err)
	}

	cfg.BinaryColumns = binaryColumnsOf(ctx, uri, cfg, input)
	sql, err := GenerateSQL(cfg, input)
	if err != nil {
		return nil, fmt.Errorf("sink_db: %w", err)
	}
	// Engine-generated (#667): GenerateSQL rendered the input rows into
	// INSERT ... VALUES. Nobody wrote it, so a note is recorded in its place.
	r.recordGeneratedWrite(node.ID, attempt, cfg.Table)
	return r.execSinkSQL(ctx, node, uri, sql)
}

// execSinkSQL executes a sink's SQL and deliberately does NOT record it. Its
// two callers are not equivalent: one forwards author-written SQL from a
// sql_generate node, the other passes SQL the engine generated. Only the
// caller knows which (#667); recording here would have to guess from the
// text.
func (r *Runner) execSinkSQL(ctx context.Context, node models.Node, uri, sql string) (*common.DataSet, error) {
	affected, err := ExecuteSQLContext(ctx, uri, sql)
	if err != nil {
		return nil, fmt.Errorf("execute SQL: %w", err)
	}
	r.log(node.ID, models.LogLevelInfo, "Executed SQL against database: %d rows affected", affected)
	return nil, nil
}

// configStringSlice reads a config value that may be []string or the
// []any JSON decoding produces, into []string.
func configStringSlice(v any) []string {
	switch xs := v.(type) {
	case []string:
		return xs
	case []any:
		out := make([]string, 0, len(xs))
		for _, x := range xs {
			if s, ok := x.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// sinkMode is a sink_db node's write mode, for gates that run before the
// full config is assembled.
func sinkMode(node models.Node) string {
	m, _ := node.Config["mode"].(string)
	return m
}
