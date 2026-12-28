package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// ADR-023 in practice: a source_db hands its consumer a TableRef instead of
// rows, a compilable transform rewrites that reference's query, and a sink_db
// on the same server turns the whole chain into one INSERT ... SELECT. The
// engine issues a statement and reads a row count; no row crosses the worker.
//
// Every step refuses rather than guesses. A refusal costs a pushdown; a wrong
// guess writes rows through the wrong connection or changes what a pipeline
// produces, so the fallback to today's interpreted path is the default and
// the pushdown is the exception that has to earn itself.

// tableRefFromSourceDB decides whether a source_db node can hand its consumer
// a reference instead of rows.
func (r *Runner) tableRefFromSourceDB(node models.Node) (*TableRef, bool) {
	if dataPlaneInterpreted() {
		return nil, false
	}
	uri, _ := node.Config["uri"].(string)
	query, _ := node.Config["query"].(string)
	if uri == "" || query == "" {
		return nil, false
	}
	// A query with run parameters is bound when it runs (bindSQLParams);
	// a pushed-down write would embed it in SQL that carries no bindings.
	if hasSQLParamReference(query) {
		return nil, false
	}
	dialectName := dialectForURI(uri)
	d, ok := dbdialect.For(dialectName)
	if !ok {
		return nil, false
	}
	if _, ok := d.(dbdialect.Addresser); !ok {
		// Without a same-server rule there is no way to know a write may read
		// this query directly, so the segment stays in the engine.
		return nil, false
	}
	// A node the pipeline reads more than once would have its query executed
	// once per consumer, which is a different amount of work against the
	// source than materialising once. Only a single consumer keeps the
	// pushdown honest about cost.
	if r.consumerCount(node.ID) != 1 {
		return nil, false
	}
	order, err := queryColumnOrder(r.ctx, uri, query, d)
	if err != nil || len(order) == 0 {
		return nil, false
	}
	ref := &TableRef{
		ConnURI:  uri,
		Query:    query,
		Columns:  order,
		Dialect:  dialectName,
		Absorbed: []string{node.ID},
	}

	// Look ahead before committing. A source that hands out a reference its
	// consumers cannot use leaves them with no input at all, and a transform
	// handed nothing writes nothing — the run reports success having moved
	// zero rows. So the whole chain is planned here, and the reference is
	// only produced if every node between this one and a sink on the same
	// server can consume it.
	if !r.segmentPushesDown(node.ID, ref) {
		return nil, false
	}
	return ref, true
}

// segmentPushesDown walks the single-consumer chain from a source and reports
// whether the entire segment can execute in the database. It is the same
// composition the nodes will perform when they run, done in advance, so that
// commitment happens once with full information rather than node by node with
// none.
func (r *Runner) segmentPushesDown(fromNodeID string, ref *TableRef) bool {
	current := ref
	nodeID := fromNodeID
	for hops := 0; hops < len(r.pipe.Nodes)+1; hops++ {
		next, ok := r.singleConsumer(nodeID)
		if !ok {
			return false
		}
		switch next.Type {
		case models.NodeTypeTransform, models.NodeTypeFilter:
			composed, ok := r.composeOntoTableRef(next, current)
			if !ok {
				return false
			}
			current, nodeID = composed, next.ID
		case models.NodeTypeSinkDB:
			_, ok := r.sinkStatement(next, current)
			return ok
		default:
			return false
		}
	}
	return false
}

// composeOntoTableRef rewrites a reference's query with the work of a node.
// The look-ahead and the run both ask here, so a kind of node that one of
// them knows is known to the other: the look-ahead alone knew filter, whose
// run was then left without input and wrote nothing.
func (r *Runner) composeOntoTableRef(node models.Node, in *TableRef) (*TableRef, bool) {
	if node.Type == models.NodeTypeFilter {
		return r.composeNativeFilterOntoTableRef(node, in)
	}
	return r.composeTransformOntoTableRef(node, in)
}

func (r *Runner) composeNativeFilterOntoTableRef(node models.Node, in *TableRef) (*TableRef, bool) {
	if in == nil || dataPlaneInterpreted() || r.consumerCount(node.ID) != 1 {
		return nil, false
	}
	ruleJSON, err := json.Marshal(node.Config)
	if err != nil {
		return nil, false
	}
	var rule TransformRule
	if err := json.Unmarshal(ruleJSON, &rule); err != nil {
		return nil, false
	}
	rule.Type = "filter_native"
	d, ok := dbdialect.For(in.Dialect)
	if !ok {
		return nil, false
	}
	kinds, err := describeQueryColumns(r.ctx, in.ConnURI, in.Query, d)
	if err != nil {
		return nil, false
	}
	compiled, ok := compilePlanToSQL(transformStreamPlan{prefix: []TransformRule{rule}}, in.Query, in.Columns, in.Dialect, kinds)
	if !ok {
		return nil, false
	}
	return in.with(node.ID, compiled.Query, compiled.Columns, []TransformRule{rule}), true
}

// singleConsumer returns the one node reading this node's output, or false if
// there is not exactly one.
func (r *Runner) singleConsumer(nodeID string) (models.Node, bool) {
	var toID string
	n := 0
	for _, e := range r.pipe.Edges {
		if e.From == nodeID {
			n++
			toID = e.To
		}
	}
	if n != 1 {
		return models.Node{}, false
	}
	for _, node := range r.pipe.Nodes {
		if node.ID == toID {
			return node, true
		}
	}
	return models.Node{}, false
}

// sinkStatement is the one statement with which a sink writes this reference in
// the database. ok is false when that would not store what the engine does.
func (r *Runner) sinkStatement(node models.Node, in *TableRef) (insert string, ok bool) {
	uri, _ := node.Config["uri"].(string)
	table, _ := node.Config["table"].(string)
	if uri == "" || table == "" || in == nil || len(in.Columns) == 0 || dataPlaneInterpreted() {
		return "", false
	}
	if boolConfig(node.Config["create_table"]) {
		// The statement writes to a table that exists. The engine's path
		// creates it, and knows the types of its columns.
		return "", false
	}
	if !sameServer(in.Dialect, uri, in.ConnURI) {
		return "", false
	}
	mode, _ := node.Config["mode"].(string)
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "append", "overwrite":
	default:
		// upsert needs a conflict target and its own equivalence argument.
		return "", false
	}
	d, ok := dbdialect.For(in.Dialect)
	if !ok {
		return "", false
	}
	return r.insertThatFits(d, uri, table, in)
}

// insertThatFits is the statement that writes a reference to a table, when the
// database stores in each column what the engine would have. PostgreSQL does
// not assign text to a number at all, where the engine's rows go through the
// column's own reader.
func (r *Runner) insertThatFits(d dbdialect.Dialect, uri, table string, in *TableRef) (insert string, ok bool) {
	columns := quoteIdents(d, in.Columns)
	target := d.QuoteQualifiedIdent(table)
	from, err := queryColumnTypes(r.ctx, uri, in.Query, d)
	if err != nil {
		return "", false
	}
	to, err := queryColumnTypes(r.ctx, uri, "SELECT "+strings.Join(columns, ", ")+" FROM "+target, d)
	if err != nil || len(from) != len(to) {
		return "", false
	}
	byName := make(map[string]string, len(from))
	for _, c := range from {
		byName[c.Name()] = c.DatabaseTypeName()
	}
	decimals, hasDecimals := d.(dbdialect.DoubleDecimals)
	values := slices.Clone(columns)
	var requires []string
	for i, c := range in.Columns {
		stored := to[i].DatabaseTypeName()
		switch {
		case keepsValue(d, byName[c], stored):
		case hasDecimals && d.ClassifyType(byName[c]) == dbdialect.KindDouble && isExactNumeric(stored):
			// The server's own conversion keeps 15 digits. The engine writes
			// all that the double has.
			values[i] = decimals.DoubleToDecimal(columns[i])
			requires = []string{decimals.KeepsDoublesSQL()}
		default:
			return "", false
		}
	}
	insert = fmt.Sprintf("INSERT INTO %s (%s) SELECT %s FROM (%s) AS brokoli_pushdown",
		target, strings.Join(columns, ", "), strings.Join(values, ", "), in.Query)
	return insert, allTrue(r.ctx, uri, requires) && prepares(r.ctx, uri, insert)
}

// keepsValue reports whether a value of one column type is stored in another
// as the engine would store it. Between most types it is not: a database
// spells a time in its own way, reads one in the session's zone, and rounds a
// number that does not fit. TestCopiesBetweenTypes compares the pairs that are
// here.
func keepsValue(d dbdialect.Dialect, from, to string) bool {
	if from == to {
		return from != ""
	}
	target := d.ClassifyType(to)
	if from == "BIT" && target == dbdialect.KindInteger {
		return true // the engine has only its bytes, and fails to write them
	}
	switch d.ClassifyType(from) {
	case dbdialect.KindText:
		return target == dbdialect.KindText
	case dbdialect.KindInteger:
		return target != dbdialect.KindUnclassified
	case dbdialect.KindNumeric:
		// Not a REAL, which the server and the engine spell differently.
		return isExactNumeric(from) && (target == dbdialect.KindNumeric || target == dbdialect.KindDouble || target == dbdialect.KindText)
	default:
		return false
	}
}

func isExactNumeric(typ string) bool { return typ == "NUMERIC" || typ == "DECIMAL" }

func quoteIdents(d dbdialect.Dialect, names []string) []string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = d.QuoteIdent(name)
	}
	return quoted
}

// prepares reports whether the server accepts a statement, without running it.
func prepares(ctx context.Context, uri, statement string) bool {
	driver, dsn, err := DetectDriver(uri)
	if err != nil {
		return false
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return false
	}
	defer db.Close()
	stmt, err := db.PrepareContext(ctx, statement)
	if err != nil {
		return false
	}
	return stmt.Close() == nil
}

// materializeTableRef reads a reference's rows into the engine, for a node
// that cannot use them where they are. A source_db looks ahead and offers a
// reference only to a chain that can take it. A dbt node offers one to
// whatever reads its output_model, so any node can be given one.
func (r *Runner) materializeTableRef(ctx context.Context, nodeID string, in *TableRef, refused bool, attempt int) (ds *common.DataSet, err error) {
	err = r.readTableRef(nodeID, in, refused, attempt, func(query string, steps [][]TransformRule) (rows int64, err error) {
		if ds, err = QueryDatabaseContext(ctx, in.ConnURI, query); err != nil {
			return 0, err
		}
		rows = int64(len(ds.Rows))
		for _, rules := range steps {
			if err := ApplyTransforms(rules, ds); err != nil {
				return 0, err
			}
		}
		return rows, nil
	})
	return ds, err
}

// streamTableRef is materializeTableRef for a node that reads a batch at a
// time. The rows go to the store.
func (r *Runner) streamTableRef(ctx context.Context, nodeID string, in *TableRef, refused bool, outputs *nodeOutputs, attempt int) (ref *artifact.DatasetRef, err error) {
	err = r.readTableRef(nodeID, in, refused, attempt, func(query string, steps [][]TransformRule) (rows int64, err error) {
		var columns []string
		ref, err = outputs.PutStream(func(emit func(*common.DataSet) error) (err error) {
			columns, _, err = streamQueryDatabase(ctx, in.ConnURI, query, nil, 0, emit)
			return err
		}, func() []string { return columns })
		if err != nil {
			return 0, err
		}
		rows = ref.RowCount
		for _, rules := range steps {
			plan, ok := planTransformRules(rules)
			if !ok {
				return 0, errors.New("a transform that ran in the database cannot run a batch at a time")
			}
			if ref, err = streamTransformToRef(outputs, ref, plan); err != nil {
				return 0, err
			}
		}
		return rows, nil
	})
	return ref, err
}

// readTableRef has the rows of a reference read by its query. When the database
// has refused that, or does now, they are read as they were before the
// pipeline's transforms, which the engine then has to do.
func (r *Runner) readTableRef(nodeID string, in *TableRef, refused bool, attempt int, read func(query string, steps [][]TransformRule) (int64, error)) error {
	var rows int64
	if !refused {
		r.recordExecutedSQL(nodeID, attempt, in.Query)
		var err error
		rows, err = read(in.Query, nil)
		if refused = in.refusedBy(err); err != nil && !refused {
			return fmt.Errorf("read the rows that %s left in the database: %w", strings.Join(in.Absorbed, ", "), err)
		}
	}
	if !refused {
		r.log(nodeID, models.LogLevelInfo,
			"Read %d row(s) from the database: this node cannot work on them there", rows)
		return nil
	}
	r.recordExecutedSQL(nodeID, attempt, in.Origin)
	rows, err := read(in.Origin, in.Steps)
	if err != nil {
		return fmt.Errorf("do the work of %s in the engine: %w", strings.Join(in.Absorbed, ", "), err)
	}
	r.log(nodeID, models.LogLevelWarning,
		"A computed number does not fit in the database's double precision, so the engine read %d row(s) and did the work of %s",
		rows, strings.Join(in.Absorbed, ", "))
	return nil
}

// composeTransformOntoTableRef rewrites a reference's query with a transform's
// compiled SQL, or reports that the transform must run in the engine.
func (r *Runner) composeTransformOntoTableRef(node models.Node, in *TableRef) (*TableRef, bool) {
	if in == nil || dataPlaneInterpreted() {
		return nil, false
	}
	if r.consumerCount(node.ID) != 1 {
		return nil, false
	}
	rules, err := parseNodeTransformRules(node)
	if err != nil {
		return nil, false
	}
	plan, ok := planTransformRules(rules)
	if !ok {
		return nil, false
	}
	d, ok := dbdialect.For(in.Dialect)
	if !ok {
		return nil, false
	}
	kinds, err := describeQueryColumns(r.ctx, in.ConnURI, in.Query, d)
	if err != nil {
		return nil, false
	}
	// The dialect is the connection's, not a literal. It was threaded through
	// this compiler from the start and every caller passed "postgres"
	// (ADR-024).
	compiled, ok := compilePlanToSQL(plan, in.Query, in.Columns, in.Dialect, kinds)
	if !ok {
		return nil, false
	}
	if !allTrue(r.ctx, in.ConnURI, compiled.Requires) {
		return nil, false
	}
	return in.with(node.ID, compiled.Query, compiled.Columns, rules), true
}

// allTrue reports whether every query, each for one boolean, answers true.
func allTrue(ctx context.Context, uri string, queries []string) bool {
	if len(queries) == 0 {
		return true
	}
	driver, dsn, err := DetectDriver(uri)
	if err != nil {
		return false
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return false
	}
	defer db.Close()
	for _, q := range queries {
		var yes bool
		if err := db.QueryRowContext(ctx, q).Scan(&yes); err != nil || !yes {
			return false
		}
	}
	return true
}

// runSinkDBFromTableRef writes a reference's rows straight into the sink's
// table with one statement, and returns how many rows the server reported.
func (r *Runner) runSinkDBFromTableRef(node models.Node, in *TableRef, attempt int) (int64, bool, error) {
	insert, ok := r.sinkStatement(node, in)
	if !ok {
		return 0, false, nil
	}
	uri, _ := node.Config["uri"].(string)
	table, _ := node.Config["table"].(string)
	mode, _ := node.Config["mode"].(string)
	d, ok := dbdialect.For(in.Dialect)
	if !ok {
		return 0, false, nil
	}
	target := d.QuoteQualifiedIdent(table)

	driver, dsn, err := DetectDriver(uri)
	if err != nil {
		return 0, false, err
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return 0, false, fmt.Errorf("open %s: %w", driver, err)
	}
	defer db.Close()

	// One transaction: the read, any clear, and the write either all happen
	// or none do. ADR-023's resume rule rests on this — inside a segment the
	// commit is the artifact, so there is no half-written state to resume
	// from, only a segment to re-run from its barrier.
	tx, err := db.BeginTx(r.ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()

	if strings.EqualFold(strings.TrimSpace(mode), "overwrite") {
		truncate, _ := node.Config["truncate"].(bool)
		clear := fmt.Sprintf("DELETE FROM %s", target)
		if truncate {
			clear = fmt.Sprintf("TRUNCATE TABLE %s", target)
		}
		// Not recorded (#667): the clear is engine boilerplate derived from
		// mode=overwrite, not SQL anyone wrote.
		if _, err := tx.ExecContext(r.ctx, clear); err != nil {
			return 0, false, fmt.Errorf("clear %s: %w", table, err)
		}
	}

	// Recorded even though the engine composed it, which departs from #667's
	// "skip sink INSERTs": it embeds the author's query verbatim as its SELECT,
	// carries no per-row VALUES so it stays small, and is the only record of
	// what the pushdown path actually ran.
	r.recordExecutedSQL(node.ID, attempt, insert)
	res, err := tx.ExecContext(r.ctx, insert)
	if err != nil {
		return 0, false, fmt.Errorf("pushdown write to %s: %w", table, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		// ADR-023: a path is only eligible when it has a free count source.
		// Without one there is nothing honest to report, so fail rather than
		// commit a write whose size is unknown.
		return 0, false, fmt.Errorf("pushdown write to %s reported no row count: %w", table, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, false, fmt.Errorf("commit pushdown write to %s: %w", table, err)
	}
	return affected, true, nil
}

// consumerCount is how many active edges read this node's output.
func (r *Runner) consumerCount(nodeID string) int {
	n := 0
	for _, e := range r.pipe.Edges {
		if e.From == nodeID {
			n++
		}
	}
	return n
}

// queryColumnOrder returns a query's columns in order. describeQueryColumns
// answers what type each column is but not their order, and the order is what
// an INSERT column list has to agree with.
func queryColumnOrder(ctx context.Context, uri, query string, d dbdialect.Dialect) ([]string, error) {
	driver, dsn, err := DetectDriver(uri)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, d.ProbeColumnsSQL(query))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return rows.Columns()
}

// tryPushdown asks whether a node's work can stay in its database. handled is
// false for every node and every shape the engine has not proven it can push
// down, which is the overwhelming majority; those fall through to the
// execution path they used before this existed.
func (r *Runner) tryPushdown(node models.Node, inputTable *TableRef, attempt int) (nodeExecutionResult, bool, error) {
	switch node.Type {
	case models.NodeTypeSourceDB:
		ref, ok := r.tableRefFromSourceDB(node)
		if !ok {
			return nodeExecutionResult{}, false, nil
		}
		r.log(node.ID, models.LogLevelInfo,
			"Kept in the database as a reference; no rows read into the engine")
		return nodeExecutionResult{outputTable: ref}, true, nil

	case models.NodeTypeTransform, models.NodeTypeFilter:
		ref, ok := r.composeOntoTableRef(node, inputTable)
		if !ok {
			return nodeExecutionResult{}, false, nil
		}
		r.log(node.ID, models.LogLevelInfo,
			"Compiled into the upstream query; no rows read into the engine")
		return nodeExecutionResult{outputTable: ref}, true, nil

	case models.NodeTypeSinkDB:
		if inputTable == nil {
			return nodeExecutionResult{}, false, nil
		}
		affected, ok, err := r.runSinkDBFromTableRef(node, inputTable, attempt)
		if err != nil {
			return nodeExecutionResult{}, true, err
		}
		if !ok {
			return nodeExecutionResult{}, false, nil
		}
		table, _ := node.Config["table"].(string)
		r.log(node.ID, models.LogLevelInfo,
			"Wrote %d row(s) to %s inside the database; the engine moved no rows (nodes: %s)",
			affected, table, strings.Join(inputTable.Absorbed, ", "))
		return nodeExecutionResult{
			pushedRowCount: affected,
			pushedAbsorbed: inputTable.Absorbed,
		}, true, nil
	}
	return nodeExecutionResult{}, false, nil
}

// creditAbsorbedNodes records the segment's row count against the nodes whose
// work the database performed.
//
// ADR-023 makes a segment that executed in the database one unit of work with
// one count source — the server's report at the consuming write. The nodes
// upstream of it did run, and did produce those rows; they simply never held
// them. Leaving them at zero would answer "how many rows did this source
// read?" with a number that is true of the engine and false of the pipeline.
func (r *Runner) creditAbsorbedNodes(absorbed []string, rowCount int64, sinkNodeID string) {
	if len(absorbed) == 0 || rowCount <= 0 {
		return
	}
	want := make(map[string]bool, len(absorbed))
	for _, id := range absorbed {
		if id != sinkNodeID {
			want[id] = true
		}
	}
	if len(want) == 0 {
		return
	}
	runs, err := r.store.ListNodeRunsByRun(r.run.ID)
	if err != nil {
		// Best effort: the run itself is complete and correct, and a wrong
		// count in the run view is not worth failing it over.
		r.log(sinkNodeID, models.LogLevelWarning,
			"could not credit pushed-down nodes with the segment row count: %v", err)
		return
	}
	for i := range runs {
		nr := runs[i]
		if !want[nr.NodeID] || nr.RowCount == int(rowCount) {
			continue
		}
		nr.RowCount = int(rowCount)
		if err := r.store.UpdateNodeRun(&nr); err != nil {
			r.log(nr.NodeID, models.LogLevelWarning,
				"could not record the segment row count: %v", err)
		}
	}
}
