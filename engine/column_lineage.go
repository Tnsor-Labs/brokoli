package engine

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
)

// Column lineage that says how it knows (ADR-039).
//
// What this replaces: inferColumnMappings compared the observed column
// names either side of an edge and emitted an edge wherever a name
// appeared on both, with a hardcoded Confidence of 0.7. Three problems,
// all of them visible to a user as confident output:
//
//   - a derived column got no edge at all, so "total = price * qty" --
//     the strongest fact in the pipeline -- was the one thing the graph
//     could not say;
//   - two unrelated datasets that both had "id" got an edge asserting a
//     derivation nobody performed;
//   - 0.7 was the same for every edge, so it carried no information while
//     reading as a calibrated probability.
//
// The replacement asks the node type. A transform node is not opaque
// text: add_column carries an expression, rename carries a pair, join
// carries its keys. Those mappings are not inferred, they are read.
//
// WHERE IT CANNOT BE READ, NOTHING IS DRAWN. A code node runs arbitrary
// Python, JavaScript or JVM bytecode and no analysis available here can
// say which output column came from which input. Such a node declares
// itself opaque and no column edges pass through it. That is a real loss
// of apparent capability, and it is the point: a plausible claim about a
// black box is the worst available answer.
//
// Node-level lineage is unaffected and stays complete. Which node
// produced which dataset is always knowable, code node or not.

// EvidenceLevel says how a column edge was established.
//
// It replaces the Confidence float. A consumer that wants only facts
// filters to EvidenceDeclared and EvidenceAttested, which was not
// possible before at any price.
type EvidenceLevel string

const (
	// EvidenceDeclared is read from the pipeline definition: an
	// expression, a rename pair, a join key, a node type that provably
	// does not alter columns. Exact.
	EvidenceDeclared EvidenceLevel = "declared"

	// EvidenceAttested is proven by the execution record, and checkable
	// after the fact.
	//
	// Produced for one claim today: an identity edge through a node whose
	// run stored its single input and its output with the same digest.
	// The bytes did not change, so the column provably passed through
	// untouched, whatever the node's type says it does. Anything short of
	// that stays declared.
	EvidenceAttested EvidenceLevel = "attested"

	// EvidenceParsed is extracted from user-authored SQL. Table-level
	// only, never column-level.
	//
	// Not produced yet. Reserved for source_db table-reference
	// extraction.
	EvidenceParsed EvidenceLevel = "parsed"

	// EvidenceInferred is a column-name match: a guess, labelled as one.
	//
	// Not produced by any node type today. It is the level the old
	// behaviour would have carried, kept in the vocabulary so that a
	// consumer's filter is written against the whole set rather than
	// against what happens to be emitted this release.
	EvidenceInferred EvidenceLevel = "inferred"
)

// ColumnRef is one upstream column.
type ColumnRef struct {
	// Node is the upstream node's ID.
	Node string `json:"node"`
	// Column is the column name on that node's output.
	Column string `json:"column"`
}

// ColumnDerivation is one output column and where it came from.
type ColumnDerivation struct {
	// Output is the column this node produces.
	Output string
	// From is what it derives from. Empty means the column is a
	// constant, or is produced from nothing the node can name.
	From []ColumnRef
	// Evidence is how this was established.
	Evidence EvidenceLevel
	// Rule states the derivation in the pipeline's own terms:
	// "renamed from qty", "price * qty", "join key". It is shown to a
	// person, so it names what the pipeline says, not how this code
	// works.
	Rule string
}

// ColumnLineage is what a node type declares about its output columns.
//
// A node type must return one or the other: derivations, or opacity with
// a reason. Returning neither is what the coverage gate refuses, because
// silence is indistinguishable from an unfinished declaration.
type ColumnLineage struct {
	// Opaque means the node cannot say which output came from which
	// input. No column edges are drawn through it.
	Opaque bool
	// Reason is why, and it is shown in the graph. A node that declares
	// itself opaque is making a statement, not failing to make one.
	Reason string
	// Derivations is one entry per output column, when not opaque.
	Derivations []ColumnDerivation
}

// NodeInput is one incoming edge's contribution.
type NodeInput struct {
	// Node is the upstream node's ID.
	Node string
	// Columns are the column names on its output, in order.
	//
	// These come from the observed profile of the last run, because a
	// source's columns are not in the pipeline definition: a CSV's
	// header is a fact about the file. Empty when nothing has run yet,
	// which every declarer must handle -- a pipeline that has never run
	// still has a lineage graph, and it must not claim columns it has
	// not seen.
	Columns []string
}

// ColumnLineageRequest is what a declarer is given.
type ColumnLineageRequest struct {
	// Node is the node, with variables already resolved.
	Node models.Node
	// Inputs are the incoming edges in DAG order. Join and union depend
	// on that order: for a join, Inputs[0] is the left side.
	Inputs []NodeInput
}

// ColumnLineageFunc declares a node type's column mapping.
type ColumnLineageFunc func(ColumnLineageRequest) ColumnLineage

// columnLineageByType is the declaration per node type.
//
// A map rather than a switch in the graph builder, and this is the whole
// design point of ADR-039 part 3: a switch's default case silently
// absorbs every node type added after it was written, so the absence of
// a declaration is undetectable. A map's absence is a missing key, and
// TestEveryNodeTypeDeclaresItsColumnLineage fails on it.
var columnLineageByType = map[models.NodeType]ColumnLineageFunc{
	// Sources produce columns from outside the graph. There is no
	// upstream column for an edge to come from, so there is nothing to
	// declare and nothing is opaque about it.
	models.NodeTypeSourceFile: sourceColumns,
	models.NodeTypeSourceAPI:  sourceColumns,

	// source_db carries user-authored SQL. Its columns come from a query
	// this engine does not parse, so at the column level it can say
	// nothing -- but it is a source, so there is no upstream to point at
	// either. Table-reference extraction is a later piece of ADR-039 and
	// is table-level, never column-level.
	models.NodeTypeSourceDB: sourceColumns,

	// The structured transforms: the mappings are in the IR.
	models.NodeTypeTransform: transformColumns,
	models.NodeTypeProject:   dedicatedOperatorColumns,
	models.NodeTypeAggregate: dedicatedOperatorColumns,
	models.NodeTypeFilter:    dedicatedOperatorColumns,
	models.NodeTypeJoin:      joinColumns,
	models.NodeTypeUnion:     unionColumns,

	// Nodes that provably preserve the input columns. quality_check
	// runs its checks and returns the same dataset; condition evaluates
	// a predicate and passes the input through on the branch it takes;
	// the sinks write what they are given. Verified in the handlers, not
	// assumed: runQualityCheck returns `input`,
	// runCondition returns `input`.
	models.NodeTypeQualityCheck: passThroughColumns("quality_check validates and returns its input unchanged"),
	models.NodeTypeContractGate: passThroughColumns("contract_gate validates and preserves the input columns"),
	models.NodeTypeCondition:    passThroughColumns("condition evaluates a predicate and passes its input through"),
	models.NodeTypeSinkFile:     passThroughColumns("sink_file writes the columns it is given"),
	models.NodeTypeSinkDB:       passThroughColumns("sink_db writes the columns it is given"),
	models.NodeTypeSinkAPI:      passThroughColumns("sink_api sends the columns it is given"),
	models.NodeTypeNotify:       passThroughColumns("notify sends a message and passes its input through"),
	models.NodeTypeBash:         passThroughColumns("bash runs a worker command and passes its input through"),
	models.NodeTypeWait:         passThroughColumns("wait delays and passes its input through"),

	// migrate has no dataset input at all: it reads source_uri and
	// writes dest_uri itself, and what it returns is a summary row, not
	// the migrated data. So its output columns derive from nothing in
	// this graph.
	models.NodeTypeMigrate: migrateColumns,

	// The black boxes. Each states why, because a node declaring itself
	// opaque is making a statement and the graph renders it as one.
	models.NodeTypeCode: opaqueColumns(
		"a code node runs arbitrary user code; which output column derives from which input is not knowable here"),
	models.NodeTypeDatasetMap: opaqueColumns(
		"dataset_map applies a user-supplied Python function, which may produce any columns"),
	models.NodeTypeDatasetFilter: opaqueColumns(
		"dataset_filter applies a user-supplied Python function; it is expected to filter rows, but nothing constrains it to leave columns alone"),
	models.NodeTypeSQLGenerate: opaqueColumns(
		"sql_generate emits SQL text derived from its input, not a dataset whose columns descend from it"),
	models.NodeTypeDBT: opaqueColumns(
		"a dbt node runs a separate tool whose models this engine does not read"),
	models.NodeTypeTask: opaqueColumns(
		"a task node runs a user-authored harness; ADR-033's output contract declares shape, not column provenance"),
	models.NodeTypeGroup: opaqueColumns(
		"a group's output columns come from its subgraph's terminal node and its collect mode (ADR-050 phase 2), not from the group node itself"),
	models.NodeTypeCall: opaqueColumns(
		"a call node runs another pipeline (ADR-050 phase 3); its output is a summary of the child run, not columns traced from any input in this graph"),
	models.NodeTypeApplyPipelines: opaqueColumns(
		"apply_pipelines reports what it did with each pipeline; its columns come from no input column"),
}

func dedicatedOperatorColumns(req ColumnLineageRequest) ColumnLineage {
	synthetic := req.Node
	if rules, err := nodeTransformRules(req.Node); err == nil {
		synthetic.Type = models.NodeTypeTransform
		synthetic.Config = map[string]any{"rules": rules}
	}
	return transformColumns(ColumnLineageRequest{Node: synthetic, Inputs: req.Inputs})
}

// ColumnLineageFor returns a node's declaration.
//
// An unregistered node type is opaque rather than absent: a graph must
// still render, and refusing to draw column edges through something this
// build does not recognise is the safe direction. The coverage gate is
// what stops that becoming the normal case.
func ColumnLineageFor(req ColumnLineageRequest) ColumnLineage {
	declare, ok := columnLineageByType[req.Node.Type]
	if !ok {
		return ColumnLineage{
			Opaque: true,
			Reason: fmt.Sprintf("this build has no column lineage declaration for node type %q", req.Node.Type),
		}
	}
	return declare(req)
}

// sourceColumns: a source has no upstream, so no column edge enters it.
func sourceColumns(ColumnLineageRequest) ColumnLineage {
	return ColumnLineage{}
}

// migrateColumns: migrate's output is a summary of what it did, and its
// data never passes through the graph.
func migrateColumns(ColumnLineageRequest) ColumnLineage {
	return ColumnLineage{}
}

// passThroughColumns declares a node type that returns its input as it
// received it.
//
// The derivation is declared even though the column names come from an
// observed profile: what is declared is the RULE -- this node type does
// not alter columns -- which is exact and comes from the node type, not
// from a name comparison. Observing which columns exist is a separate
// question from knowing that they pass through unchanged.
func passThroughColumns(reason string) ColumnLineageFunc {
	return func(req ColumnLineageRequest) ColumnLineage {
		var out []ColumnDerivation
		for _, in := range req.Inputs {
			for _, col := range in.Columns {
				out = append(out, ColumnDerivation{
					Output:   col,
					From:     []ColumnRef{{Node: in.Node, Column: col}},
					Evidence: EvidenceDeclared,
					Rule:     reason,
				})
			}
		}
		return ColumnLineage{Derivations: out}
	}
}

// opaqueColumns declares a node type that cannot say.
func opaqueColumns(reason string) ColumnLineageFunc {
	return func(ColumnLineageRequest) ColumnLineage {
		return ColumnLineage{Opaque: true, Reason: reason}
	}
}

// transformColumns walks the transform node's rules.
//
// The rules are applied in order and each one rewrites the column set,
// so this simulates that: it tracks the current columns and where each
// currently traces back to, then reports the final state. Applying them
// in order matters -- a rename followed by an add_column referencing the
// new name must resolve through the rename.
func transformColumns(req ColumnLineageRequest) ColumnLineage {
	rules, err := parseNodeTransformRules(req.Node)
	if err != nil {
		// A config this build cannot read is not a licence to guess.
		return ColumnLineage{
			Opaque: true,
			Reason: fmt.Sprintf("the transform's rules could not be read: %v", err),
		}
	}

	columns := tracedInputs(req.Inputs)
	for _, r := range rules {
		if !columns.apply(r) {
			// A rule this build does not recognise may do anything to the
			// column set, so the whole node stops making claims. Refusing
			// per-rule would leave the earlier rules' mappings standing
			// as if the unknown rule had not run.
			return ColumnLineage{
				Opaque: true,
				Reason: fmt.Sprintf("the transform uses a rule this build does not recognise (%q), so its effect on columns is unknown", r.Type),
			}
		}
	}
	return ColumnLineage{Derivations: columns.derivations()}
}

// tracedColumns are the columns that a transform has after some of its rules,
// and where each comes from.
type tracedColumns struct {
	names []string               // in their order
	from  map[string][]ColumnRef // the upstream columns of each
	how   map[string]string      // the rule that made it, for a person
}

func newTracedColumns() *tracedColumns {
	return &tracedColumns{from: map[string][]ColumnRef{}, how: map[string]string{}}
}

func tracedInputs(inputs []NodeInput) *tracedColumns {
	t := newTracedColumns()
	for _, in := range inputs {
		for _, col := range in.Columns {
			t.set(col, append(t.from[col], ColumnRef{Node: in.Node, Column: col}), "passed through")
		}
	}
	return t
}

func (t *tracedColumns) has(name string) bool {
	_, ok := t.from[name]
	return ok
}

// set says where a column comes from. A new one goes to the end.
func (t *tracedColumns) set(name string, from []ColumnRef, how string) {
	if !t.has(name) {
		t.names = append(t.names, name)
	}
	t.from[name] = from
	t.how[name] = how
}

func (t *tracedColumns) drop(name string) {
	delete(t.from, name)
	delete(t.how, name)
	t.names = slices.DeleteFunc(t.names, func(c string) bool { return c == name })
}

// apply does what a rule does to the columns. It is false for a rule that this
// build does not know.
func (t *tracedColumns) apply(r TransformRule) bool {
	switch normaliseTransformType(r.Type) {
	case "rename":
		t.rename(r.Mapping)
	case "add_column":
		if r.Name != "" {
			t.set(r.Name, resolveExpressionColumns(r.Expression, t.from), r.Expression)
		}
	case "project":
		t.project(r.Projections)
	case "drop":
		for _, c := range r.Columns {
			t.drop(c)
		}
	case "function":
		// apply_function rewrites a column in place from itself.
		if t.has(r.Column) {
			t.how[r.Column] = r.Function + "(" + r.Column + ")"
		}
	case "replace":
		if t.has(r.Column) {
			t.how[r.Column] = "values replaced in " + r.Column
		}
	case "aggregate":
		t.aggregate(r)
	case "filter", "sort", "dedup":
		// Row-level operations. The column set is untouched, which is
		// why they are listed rather than defaulted: a reader can see
		// they were considered.
	default:
		return false
	}
	return true
}

// rename gives columns new names, all at once as renameColumns does it: columns
// may swap their names, or take one that another gives up.
func (t *tracedColumns) rename(mapping map[string]string) {
	was := *t
	*t = *newTracedColumns()
	renamed := func(column string) (to string, ok bool) {
		to, ok = mapping[column]
		return to, ok && to != column
	}
	for _, column := range was.names {
		if to, ok := renamed(column); ok {
			t.set(to, nil, "") // its place among the columns
		} else {
			t.set(column, was.from[column], was.how[column])
		}
	}
	for _, column := range was.names {
		if to, ok := renamed(column); ok {
			t.set(to, was.from[column], "renamed from "+column)
		}
	}
	// Renaming a column this build has not seen. The mapping is still
	// declared by the config, so the output column is recorded with no
	// traceable origin rather than dropped: the pipeline says it exists.
	for _, column := range slices.Sorted(maps.Keys(mapping)) {
		if to, ok := renamed(column); ok && !was.has(column) && !t.has(to) {
			t.set(to, nil, "renamed from "+column)
		}
	}
}

func (t *tracedColumns) project(projections []ProjectionField) {
	next := newTracedColumns()
	for _, p := range projections {
		next.set(p.Name, resolveNativeExpressionColumns(p.Expr, t.from), "native expression")
	}
	*t = *next
}

// aggregate replaces all columns: the group-by keys plus one column for each
// aggregation.
func (t *tracedColumns) aggregate(r TransformRule) {
	next := newTracedColumns()
	for _, g := range r.GroupBy {
		next.set(g, t.from[g], "grouped by "+g)
	}
	for _, f := range aggFieldsOf(r) {
		next.set(cmp.Or(f.Alias, f.Function+"_"+f.Column), t.from[f.Column], f.Function+"("+f.Column+")")
	}
	*t = *next
}

func (t *tracedColumns) derivations() []ColumnDerivation {
	out := make([]ColumnDerivation, 0, len(t.names))
	for _, name := range t.names {
		out = append(out, ColumnDerivation{Output: name, From: t.from[name], Evidence: EvidenceDeclared, Rule: t.how[name]})
	}
	return out
}

// normaliseTransformType collapses the aliases applyRule accepts.
//
// Kept in step with engine/transform.go's own switch by
// TestTransformAliasesMatchTheExecutor, because a rule name this misses
// is a rule whose column effect is silently ignored.
func normaliseTransformType(t string) string {
	switch t {
	case "rename_columns", "rename":
		return "rename"
	case "add_column":
		return "add_column"
	case "project", "projection":
		return "project"
	case "filter_rows", "filter", "filter_native":
		return "filter"
	case "apply_function", "function":
		return "function"
	case "replace_values", "replace":
		return "replace"
	case "drop_columns", "drop":
		return "drop"
	case "sort":
		return "sort"
	case "deduplicate", "dedup":
		return "dedup"
	case "aggregate", "agg":
		return "aggregate"
	default:
		return t
	}
}

func resolveNativeExpressionColumns(expr map[string]any, origin map[string][]ColumnRef) []ColumnRef {
	var refs []ColumnRef
	for _, name := range nativeExpressionReads(expr) {
		refs = append(refs, origin[name]...)
	}
	return refs
}

// nativeExpressionReads returns the columns that a native expression or
// predicate reads, each once and in the order of their names. It looks at every
// part that is not a literal, so that it cannot miss one of a new operator.
func nativeExpressionReads(expr map[string]any) []string {
	seen := map[string]bool{}
	var visit func(any)
	visit = func(node any) {
		switch node := node.(type) {
		case []any:
			for _, child := range node {
				visit(child)
			}
		case map[string]any:
			switch node["op"] {
			case "literal":
				return
			case "column":
				if path, _ := node["path"].([]any); len(path) > 0 {
					if name, ok := path[0].(string); ok {
						seen[name] = true
					}
				}
				return
			}
			for _, child := range node {
				visit(child)
			}
		}
	}
	visit(expr)
	return slices.Sorted(maps.Keys(seen))
}

// aggFieldsOf returns the aggregation list under either of its names.
func aggFieldsOf(r TransformRule) []AggField {
	if len(r.AggFields) > 0 {
		return r.AggFields
	}
	return r.Aggregations
}

// resolveExpressionColumns finds which known columns an add_column
// expression reads.
//
// A computation says itself which columns it reads. Text joined with "+" is
// scanned: a token that matches a live column is a reference, anything else
// a literal.
//
// The failure direction is chosen: an expression mentioning a column that
// happens to share a name with a literal over-reports one edge, whereas
// evaluating wrongly would under-report the derivation entirely, which is
// the case ADR-039 exists to fix.
func resolveExpressionColumns(expr string, origin map[string][]ColumnRef) []ColumnRef {
	if strings.TrimSpace(expr) == "" {
		return nil
	}
	var refs []ColumnRef
	if parsed, err := parseTextExpression(expr, slices.Collect(maps.Keys(origin))); err == nil {
		for _, name := range parsed.columns {
			refs = append(refs, origin[name]...)
		}
		return refs
	}
	seen := map[string]bool{}
	for _, token := range strings.FieldsFunc(expr, func(r rune) bool {
		return r == '+' || r == '-' || r == '*' || r == '/' || r == '(' || r == ')' || r == ' ' || r == ','
	}) {
		token = strings.TrimSpace(token)
		if token == "" || seen[token] {
			continue
		}
		// A quoted token is a literal, whatever it spells.
		if strings.HasPrefix(token, `"`) || strings.HasPrefix(token, "'") {
			continue
		}
		src, known := origin[token]
		if !known {
			continue
		}
		seen[token] = true
		refs = append(refs, src...)
	}
	return refs
}

// joinColumns declares the join's output from its keys.
//
// JoinDatasetsWithOptions builds the output according to its explicit collision policy.
// This declarer delegates output naming to the same planner used by execution;
// TestJoinColumnLineageMatchesTheJoin also compares the resulting schema to a
// real join for the legacy policy.
func joinColumns(req ColumnLineageRequest) ColumnLineage {
	if len(req.Inputs) < 2 {
		return ColumnLineage{
			Opaque: true,
			Reason: fmt.Sprintf("a join needs two inputs and this one has %d", len(req.Inputs)),
		}
	}
	left, right := req.Inputs[0], req.Inputs[1]

	leftKey, _ := req.Node.Config["left_key"].(string)
	rightKey, _ := req.Node.Config["right_key"].(string)
	if leftKey == "" {
		return ColumnLineage{Opaque: true, Reason: "the join declares no left_key"}
	}
	if rightKey == "" {
		rightKey = leftKey
	}

	policy, _ := req.Node.Config["collision_policy"].(string)
	rightAlias, _ := req.Node.Config["right_alias"].(string)
	_, rightOutputNames, err := planJoinColumns(left.Columns, right.Columns, leftKey, rightKey, JoinOptions{
		CollisionPolicy: JoinCollisionPolicy(policy),
		RightAlias:      rightAlias,
	})
	if err != nil {
		return ColumnLineage{
			Opaque: true,
			Reason: fmt.Sprintf("the join output schema could not be planned: %v", err),
		}
	}

	var out []ColumnDerivation
	for _, c := range left.Columns {
		d := ColumnDerivation{
			Output: c, From: []ColumnRef{{Node: left.Node, Column: c}},
			Evidence: EvidenceDeclared, Rule: "passed through from the left input",
		}
		if c == leftKey {
			// The key column carries values matched against the right
			// side, so it derives from both.
			d.From = append(d.From, ColumnRef{Node: right.Node, Column: rightKey})
			d.Rule = fmt.Sprintf("join key: %s matched against %s", leftKey, rightKey)
		}
		out = append(out, d)
	}
	for _, c := range right.Columns {
		if c == rightKey && leftKey == rightKey {
			continue // JoinDatasetsWithOptions drops the duplicate key column
		}
		out = append(out, ColumnDerivation{
			Output: rightOutputNames[c], From: []ColumnRef{{Node: right.Node, Column: c}},
			Evidence: EvidenceDeclared,
			Rule:     "passed through from the right input",
		})
	}
	return ColumnLineage{Derivations: out}
}

// unionColumns declares the union's output.
//
// UnionDatasets takes the union of the inputs' column names in first-seen
// order, so a name present on several inputs is one output column fed by
// all of them.
func unionColumns(req ColumnLineageRequest) ColumnLineage {
	origin := map[string][]ColumnRef{}
	var order []string
	for _, in := range req.Inputs {
		for _, c := range in.Columns {
			if _, seen := origin[c]; !seen {
				order = append(order, c)
			}
			origin[c] = append(origin[c], ColumnRef{Node: in.Node, Column: c})
		}
	}
	out := make([]ColumnDerivation, 0, len(order))
	for _, c := range order {
		rule := "passed through by the union"
		if len(origin[c]) > 1 {
			rule = fmt.Sprintf("union of %s from %d inputs", c, len(origin[c]))
		}
		out = append(out, ColumnDerivation{
			Output: c, From: origin[c], Evidence: EvidenceDeclared, Rule: rule,
		})
	}
	return ColumnLineage{Derivations: out}
}
