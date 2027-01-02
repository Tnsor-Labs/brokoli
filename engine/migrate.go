package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// defaultMigrateChunk is how many rows a migrate writes at a time.
const defaultMigrateChunk = 5000

// migration is one run of a migrate node: what it reads and how it writes it.
type migration struct {
	r    *Runner
	node models.Node

	sourceURI string
	query     string
	args      []any

	destURI string
	write   SQLGenConfig // its Mode applies to the migration as a whole

	createTable bool
	// softDelete keeps the rows that have left the source, and stamps
	// __brokoli_deleted_at on them. It loads the source as an upsert, so the
	// rows that are there merge and nothing is truncated.
	softDelete bool
}

// newMigration reads and checks the node's config. It touches no database.
func (r *Runner) newMigration(node models.Node) (*migration, error) {
	m := &migration{r: r, node: node}
	var err error
	if m.sourceURI, err = r.migrateURI(node, "source", models.NodeTypeSourceDB); err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	if m.destURI, err = r.migrateURI(node, "dest", models.NodeTypeSinkDB); err != nil {
		return nil, fmt.Errorf("destination: %w", err)
	}
	m.query = getStr(node.Config, "source_query")
	m.createTable, _ = node.Config["create_table"].(bool)
	m.softDelete = strings.EqualFold(strings.TrimSpace(getStr(node.Config, "delete_policy")), "soft_delete")
	m.write = SQLGenConfig{
		Dialect:     getStr(node.Config, "dialect"),
		Table:       getStr(node.Config, "dest_table"),
		Mode:        getStr(node.Config, "mode"),
		KeyColumns:  configStringSlice(node.Config["key_columns"]),
		BatchSize:   intConfig(node.Config["chunk_size"]),
		DedupPolicy: getStr(node.Config, "dedup_policy"),
		Partitioned: boolConfig(node.Config["_partition_disjoint"]),
		TableEngine: getStr(node.Config, "table_engine"),
	}
	if m.write.BatchSize <= 0 {
		m.write.BatchSize = defaultMigrateChunk
	}
	if m.write.Dialect == "" {
		m.write.Dialect = "generic"
		if m.destURI != "" {
			m.write.Dialect = dialectForURI(m.destURI)
		}
	}
	if of := dialectForURI(m.destURI); bulkOnly(of) {
		m.write.Dialect = of // another one would write in statements
		if m.softDelete || boolConfig(node.Config["cdc"]) {
			return nil, errors.New("migrate: cdc and delete_policy soft_delete are not supported into Oracle")
		}
	}

	if m.softDelete {
		// It needs a key to tell rows apart, and the whole source each run to
		// know what is gone, which an incremental read does not see.
		if len(m.write.KeyColumns) == 0 {
			return nil, fmt.Errorf("migrate: soft delete needs key_columns to tell rows apart")
		}
		if boolConfig(node.Config["incremental"]) {
			return nil, fmt.Errorf("migrate: soft delete needs the whole source each run to see deletions, so it cannot be used with an incremental cursor")
		}
		m.write.Mode = ModeUpsert
	}
	// CDC writes its first copy and every change with an upsert, whatever the
	// mode. A destination without one is refused here, before the capture
	// creates a replication slot that would hold the source's log.
	if boolConfig(node.Config["cdc"]) {
		m.write.Mode = ModeUpsert
	}

	if m.sourceURI == "" || m.query == "" {
		return nil, fmt.Errorf("migrate node requires source connection (source_conn_id or source_uri) and 'source_query'")
	}
	if m.destURI == "" || m.write.Table == "" {
		return nil, fmt.Errorf("migrate node requires dest connection (dest_conn_id or dest_uri) and 'dest_table'")
	}
	if err := RefuseUnearnedWrite(m.destURI, m.write.Mode); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return m, nil
}

func (r *Runner) runMigrateSingle(ctx context.Context, node models.Node, attempt int) (*common.DataSet, error) {
	m, err := r.newMigration(node)
	if err != nil {
		return nil, err
	}
	// Log-based CDC reads the source's change log from a stored position
	// instead of the table, and its apply handles deletes. Its first run comes
	// back here with a snapshot node.
	if boolConfig(node.Config["cdc"]) {
		return r.runCDCMigrate(ctx, node, m.sourceURI, m.destURI, m.write.Table, m.write.KeyColumns, m.softDelete, attempt)
	}

	// An incremental read takes the rows past the mark of the last run, and
	// the mark advances only once this run has written them.
	var saveMark func()
	if column := getStr(node.Config, "cursor_column"); column != "" && boolConfig(node.Config["incremental"]) {
		if m.query, saveMark, err = r.prepareIncrementalMigrate(ctx, node, r.copyMark(ctx, node, m.destURI, m.write.Dialect), m.sourceURI, m.query, column); err != nil {
			return nil, fmt.Errorf("migrate incremental: %w", err)
		}
	}
	summary, err := m.run(ctx, attempt)
	if err == nil && saveMark != nil {
		saveMark()
	}
	return summary, err
}

func (m *migration) log(level models.LogLevel, format string, args ...any) {
	m.r.log(m.node.ID, level, format, args...)
}

func (m *migration) run(ctx context.Context, attempt int) (*common.DataSet, error) {
	source := redactURI(m.sourceURI)
	m.log(models.LogLevelInfo, "Migration: %s → %s.%s (chunk size: %d)", source[:min(40, len(source))], m.write.Table, m.write.Dialect, m.write.BatchSize)
	m.log(models.LogLevelInfo, "Reading from source...")
	var err error
	if m.query, m.args, err = m.r.bindNodeSQL(ctx, m.sourceURI, m.query); err != nil {
		return nil, fmt.Errorf("source query: %w", err)
	}
	if partitionArgs, ok := m.node.Config["_partition_args"].([]any); ok {
		m.args = partitionArgs
	}
	m.r.recordExecutedSQL(m.node.ID, attempt, m.query)

	// replay: the bulk write failed on a row, and the node wants the others.
	replay := false
	if !m.softDelete && !m.createTable {
		summary, err := m.copyUnread(ctx)
		if err == nil && summary != nil {
			return summary, nil
		}
		if replay = m.replaysRows(err); err != nil && !replay {
			return nil, bulkMigrateError(err, m.write.Table, m.write.KeyColumns)
		}
	}

	rows, err := QueryDatabaseContext(ctx, m.sourceURI, m.query, m.args...)
	if err != nil {
		if table := getStr(m.node.Config, "source_table"); table != "" {
			return nil, humanizeOr(err, dbErrorHints{Role: "source", Table: table}, "source query")
		}
		return nil, fmt.Errorf("source query: %w", err)
	}
	m.log(models.LogLevelInfo, "Source: %d rows, %d columns", len(rows.Rows), len(rows.Columns))
	if m.softDelete {
		// NULL in every row, so one that is back in the source is no longer
		// deleted when it merges.
		addDeletedAtColumn(rows)
	}
	if err := m.prepareTable(ctx, rows); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}

	// Soft delete stamps every live row with a sentinel first. The upsert
	// clears it on the rows of the source, and what still has it afterwards has
	// left the source. No list of keys has to be carried for that.
	d := getDialect(m.write.Dialect)
	if m.softDelete {
		if err := m.r.markSoftDeletePending(ctx, m.destURI, d, m.write.Table); err != nil {
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}
	summary, err := m.load(ctx, rows, replay)
	if err != nil {
		return nil, err
	}
	if m.softDelete {
		if err := m.r.finalizeSoftDeletes(ctx, m.destURI, d, m.write.Table, m.node); err != nil {
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}
	return summary, nil
}

// prepareTable makes a table that is there fit the rows, and has the write
// create one that is not. The types are the ones the source declares (#360),
// and are inferred from the values where the source cannot tell them or the
// destination cannot render them.
//
// The statement is only made here. A bulk writer runs it in the transaction of
// its load, so creating the table does not cost the fast path, and PostgreSQL
// takes it back when the load fails (#376).
func (m *migration) prepareTable(ctx context.Context, rows *common.DataSet) error {
	m.write.CreateTable = m.createTable
	if err := m.r.checkMySQLUpsertKey(ctx, m.node.ID, m.destURI, m.write); err != nil {
		return err
	}
	if !m.createTable {
		return nil
	}

	types, _, haveTypes := sourceColumnTypes(ctx, m.sourceURI, m.query, m.args...)
	if m.softDelete && haveTypes {
		// The source has no such column. The stamps are written as text that a
		// column of timestamps takes.
		types[deletedAtColumn] = dbdialect.ColumnType{Class: dbdialect.TypeTimestamp, Nullable: true}
	}
	// Add the columns that the source has gained, and see that an upsert has a
	// unique key to merge on.
	ignored, err := m.r.reconcileDestSchema(ctx, m.node, m.destURI, getDialect(m.write.Dialect), m.write.Table,
		rows.Columns, types, inferTypes(rows.Columns, rows.Rows), m.write.Mode, m.write.KeyColumns)
	if err != nil {
		return err
	}
	// With the drift policy "ignore" the table keeps its columns, and the rows
	// lose the ones it does not have.
	if len(ignored) > 0 {
		dropColumnsFromDataSet(rows, ignored)
	}

	if haveTypes && rendersColumnTypes(m.write.Dialect) {
		m.write.CreateTable = false
		m.write.CreateDDL, err = createTableFromSourceTypes(m.write.Dialect, m.write.TableEngine, m.write.Table, rows.Columns, types, m.write.createdKey())
		return err
	}
	m.log(models.LogLevelWarning,
		"%s is created with column types inferred from the values: the source's own types cannot be carried to %s, "+
			"so widths and precision may not match", m.write.Table, m.write.Dialect)
	if len(rows.Rows) > 0 { // only rows tell what types to infer
		m.write, err = bulkCreateReady(m.write, rows.Columns, typesFromRows(rows.Rows))
	}
	return err
}

// load writes the rows in bulk where the destination has a way to, and as
// statements otherwise or when a bulk write is repeated row by row.
func (m *migration) load(ctx context.Context, rows *common.DataSet, replay bool) (*common.DataSet, error) {
	if w, ok := bulkWriterFor(m.write); ok && !replay {
		summary, err := m.loadInBulk(ctx, w, rows)
		if err == nil {
			return summary, nil
		}
		if !m.replaysRows(err) {
			return nil, bulkMigrateError(err, m.write.Table, m.write.KeyColumns)
		}
	}
	if err := m.createNow(ctx, rows); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return m.loadInStatements(ctx, rows)
}

func (m *migration) loadInBulk(ctx context.Context, w bulkBatchWriter, rows *common.DataSet) (*common.DataSet, error) {
	sent, chunk := 0, 0
	next := func() (*common.DataSet, error) {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("cancelled at chunk %d", chunk+1)
		}
		if sent >= len(rows.Rows) {
			return nil, io.EOF
		}
		end := min(sent+m.write.BatchSize, len(rows.Rows))
		batch := &common.DataSet{Columns: rows.Columns, Rows: rows.Rows[sent:end]}
		sent = end
		chunk++
		m.log(models.LogLevelInfo, "Chunk %d/%d: %d rows handed to the bulk writer (%d total)",
			chunk, m.chunksOf(rows), len(batch.Rows), sent)
		return batch, nil
	}
	affected, err := w(ctx, m.destURI, m.write, rows.Columns, next)
	if err != nil {
		return nil, err
	}
	if m.write.CreateDDL != "" {
		m.log(models.LogLevelInfo, "Created %s, unless it was there", m.write.Table)
	}
	m.log(models.LogLevelInfo, "Migration complete: %d rows migrated to %s in %d chunks (bulk)", affected, m.write.Table, chunk)
	return migrateSummary(int(affected), m.write.Table, chunk), nil
}

// createNow creates the table for a write that is made of statements. Inferred
// types come from all of the rows, since a later chunk may have what the first
// does not.
func (m *migration) createNow(ctx context.Context, rows *common.DataSet) error {
	if m.write.CreateTable && len(rows.Rows) > 0 {
		ddl, err := createTableDDL(getDialect(m.write.Dialect), m.write, rows.Columns, typesFromRows(rows.Rows))
		if err != nil {
			return err
		}
		m.write.CreateDDL = ddl
	}
	if m.write.CreateDDL == "" {
		return nil
	}
	if err := m.write.validateIdentifiers(rows.Columns); err != nil {
		return err
	}
	if _, err := ExecuteSQLContext(ctx, m.destURI, m.write.CreateDDL); err != nil {
		return fmt.Errorf("create %s: %w", m.write.Table, err)
	}
	m.log(models.LogLevelInfo, "Created %s, unless it was there", m.write.Table)
	return nil
}

func (m *migration) loadInStatements(ctx context.Context, rows *common.DataSet) (*common.DataSet, error) {
	// The first chunk of an overwrite clears the table, so a source without
	// rows needs the clear on its own. The bulk writers do it by themselves.
	if len(rows.Rows) == 0 && overwrites(m.write.Mode) {
		if err := m.r.writeNoRows(ctx, m.node.ID, m.destURI, m.write); err != nil {
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}

	cfg := m.write
	cfg.CreateTable, cfg.CreateDDL = false, ""
	cfg.BinaryColumns = binaryColumnsOf(ctx, m.destURI, cfg, rows)
	table, chunks := cfg.Table, m.chunksOf(rows)
	written, rejected := 0, 0
	for chunk := 1; chunk <= chunks; chunk++ {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("cancelled at chunk %d", chunk)
		}
		start := (chunk - 1) * cfg.BatchSize
		batch := &common.DataSet{Columns: rows.Columns, Rows: rows.Rows[start:min(start+cfg.BatchSize, len(rows.Rows))]}
		n, refused, err := m.writeChunk(ctx, cfg, batch, chunk)
		if err != nil {
			return nil, err
		}
		written += n
		rejected += refused
		if refused > 0 {
			m.log(models.LogLevelWarning, "Chunk %d/%d: %d rows written, %d rejected to %s (%d written total)",
				chunk, chunks, n, refused, rejectsTableName(table), written)
		} else {
			m.log(models.LogLevelInfo, "Chunk %d/%d: %d rows written (%d total)", chunk, chunks, n, written)
		}
		// Only the first chunk clears the table, or the others would delete
		// what came before them.
		if overwrites(cfg.Mode) {
			cfg.Mode = ModeAppend
		}
	}

	if rejected > 0 {
		m.log(models.LogLevelWarning, "Migration complete: %d rows migrated to %s in %d chunks, %d rejected to %s",
			written, table, chunks, rejected, rejectsTableName(table))
	} else {
		m.log(models.LogLevelInfo, "Migration complete: %d rows migrated to %s in %d chunks", written, table, chunks)
	}
	return migrateSummaryWithRejects(written, table, chunks, rejected), nil
}

// writeChunk writes one chunk, and says how many rows it wrote and how many
// the destination refused. A node that sets bad rows aside, such as a managed
// sync, keeps the others. Elsewhere one bad row fails the chunk.
func (m *migration) writeChunk(ctx context.Context, cfg SQLGenConfig, batch *common.DataSet, chunk int) (written, refused int, err error) {
	if rejectRoutingEnabled(m.node) {
		written, refused, err = m.r.writeChunkWithRejects(ctx, m.node.ID, m.destURI, cfg, batch, rejectsTableName(cfg.Table))
	} else {
		sql, genErr := GenerateSQL(cfg, batch)
		if genErr != nil {
			return 0, 0, fmt.Errorf("generate SQL chunk %d: %w", chunk, genErr)
		}
		var affected int64
		affected, err = ExecuteSQLContext(ctx, m.destURI, sql)
		written = int(affected)
	}
	if err != nil {
		hints := dbErrorHints{Role: "destination", Table: cfg.Table, KeyCols: cfg.KeyColumns}
		return 0, 0, humanizeOr(err, hints, fmt.Sprintf("execute chunk %d", chunk))
	}
	return written, refused, nil
}

// chunksOf is how many chunks the rows are written in.
func (m *migration) chunksOf(rows *common.DataSet) int {
	return (len(rows.Rows) + m.write.BatchSize - 1) / m.write.BatchSize
}

// migrateURI is the database at one side of a migrate node, "source" or
// "dest": the connection it names, or else the URI written in it.
func (r *Runner) migrateURI(node models.Node, side string, as models.NodeType) (string, error) {
	uri := getStr(node.Config, side+"_uri")
	connID := getStr(node.Config, side+"_conn_id")
	if connID == "" || r.connResolver == nil {
		return uri, nil
	}
	resolved, err := r.connResolver.ResolveScoped(map[string]any{"conn_id": connID}, as, r.credScope(node.ID))
	if err != nil {
		return "", err
	}
	if u, ok := resolved["uri"].(string); ok {
		uri = u
	}
	return uri, nil
}

// copyUnread copies without holding the rows: inside PostgreSQL when both
// sides are one server, else from the source's cursor into the bulk writer.
// It returns nil when neither can take this copy.
func (m *migration) copyUnread(ctx context.Context) (*common.DataSet, error) {
	cfg := m.write
	if canMigratePostgresSameServer(m.sourceURI, m.destURI, cfg.Dialect, cfg.Mode, m.query) {
		m.log(models.LogLevelInfo, "Migration: staging the source query inside PostgreSQL")
		affected, err := migratePostgresSameServer(ctx, m.destURI, m.query, m.args, cfg)
		if err != nil {
			return nil, err
		}
		return migrateSummary(int(affected), cfg.Table, 1), nil
	}
	writer, ok := bulkWriterFor(cfg)
	if !ok || !strings.EqualFold(cfg.Dialect, "postgres") {
		return nil, nil
	}
	m.log(models.LogLevelInfo, "Migration: streaming source batches into the bulk writer")
	affected, chunks, err := m.r.streamMigrateBulk(ctx, m.sourceURI, m.query, m.args, m.destURI, cfg, writer)
	if err != nil {
		return nil, err
	}
	m.log(models.LogLevelInfo, "Migration complete: %d rows migrated to %s in %d streamed chunks", affected, cfg.Table, chunks)
	return migrateSummary(int(affected), cfg.Table, chunks), nil
}

// bulkMigrateError words a failed bulk write for the person who reads the run.
// A dedup policy that stopped it has said all there is to say.
func bulkMigrateError(err error, table string, keyColumns []string) error {
	if errors.Is(err, errDedupPolicyFail) {
		return fmt.Errorf("migrate: %w", err)
	}
	return humanizeOr(err, dbErrorHints{Role: "destination", Table: table, KeyCols: keyColumns}, "migrate: bulk write to "+table)
}

// replaysRows reports whether a failed bulk write is repeated row by row, to
// keep the rows the destination accepts and set the others aside. The bulk
// write was one transaction, so the replay cannot write a row twice. A dropped
// connection or a missing column is not one row's fault, and a dedup policy
// of "fail" is a deliberate stop.
func (m *migration) replaysRows(err error) bool {
	if !rejectRoutingEnabled(m.node) || errors.Is(err, errDedupPolicyFail) || !isRowDataError(err) {
		return false
	}
	if bulkOnly(m.write.Dialect) {
		m.log(models.LogLevelWarning, "a row stopped the write to %s, and Oracle has no way to set it aside: nothing was written", m.write.Table)
		return false
	}
	if policy, err := m.write.dedup(); err != nil || policy != dedupLatest {
		// Row by row, the last row of a key would win.
		m.log(models.LogLevelWarning, "a row stopped the write to %s, and dedup_policy %q does not allow a write row by row to set it aside: nothing was written", m.write.Table, m.write.DedupPolicy)
		return false
	}
	m.log(models.LogLevelWarning,
		"the bulk write to %s was rejected by a row; re-running it row by row to keep the good rows and quarantine the bad ones", m.write.Table)
	return true
}

// migrateSummary is the one-row dataset a migrate node reports, shared so
// the bulk and statement paths cannot describe the same work differently.
func migrateSummary(rows int, table string, chunks int) *common.DataSet {
	return &common.DataSet{
		Columns: []string{"migrated_rows", "table", "chunks"},
		Rows: []common.DataRow{{
			"migrated_rows": rows,
			"table":         table,
			"chunks":        chunks,
		}},
	}
}

// migrateSummaryWithRejects is migrateSummary plus the count of rows
// quarantined to the rejects table, reported so a run that kept its good
// rows still says how many it set aside and why a person should look.
func migrateSummaryWithRejects(rows int, table string, chunks, rejected int) *common.DataSet {
	ds := migrateSummary(rows, table, chunks)
	ds.Columns = append(ds.Columns, "rejected_rows")
	ds.Rows[0]["rejected_rows"] = rejected
	return ds
}

// migratedRowsFromSummary reads the true count a migrate node moved from its
// one-row summary dataset (migrateSummary / migrateSummaryWithRejects), so the
// runner reports the rows moved rather than the summary's single row.
func migratedRowsFromSummary(ds *common.DataSet) (int, bool) {
	if ds == nil || len(ds.Rows) != 1 {
		return 0, false
	}
	v, ok := ds.Rows[0]["migrated_rows"]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	}
	return 0, false
}

// redactURI returns uri with any embedded userinfo password replaced by
// url.URL.Redacted()'s "xxxxx" placeholder, for logging a connection
// string without leaking the credential it carries. Connection.BuildURI()
// builds these via url.UserPassword(...).String(), which embeds the
// plaintext password -- Redacted() is Go's own answer to exactly this
// (net/url's doc comment: "for cases such as logging"). Uses of this
// value are never for anything but display: the real, unredacted uri is
// what QueryDatabaseContext/GenerateSQL/ExecuteSQLContext actually connect with.
//
// A uri that doesn't parse as a URL (SQLite's BuildURI returns a bare
// file path, not a URL) has no userinfo component for Redacted() to
// find in the first place, so it comes back unchanged -- this is a
// no-op for that case, not a failure.
func redactURI(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	return u.Redacted()
}
