package engine

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// TransformRule defines a single transformation to apply.
type TransformRule struct {
	Type       string            `json:"type"`
	Name       string            `json:"name,omitempty"`
	Expression string            `json:"expression,omitempty"`
	Column     string            `json:"column,omitempty"`
	Function   string            `json:"function,omitempty"`
	Columns    []string          `json:"columns,omitempty"`
	Mapping    map[string]string `json:"mapping,omitempty"`
	Condition  string            `json:"condition,omitempty"`
	Ascending  bool              `json:"ascending,omitempty"`
	// Aggregate fields
	GroupBy           []string          `json:"group_by,omitempty"`     // columns to group by
	AggFields         []AggField        `json:"agg_fields,omitempty"`   // aggregation definitions
	Aggregations      []AggField        `json:"aggregations,omitempty"` // alias for agg_fields (template compat)
	Projections       []ProjectionField `json:"projections,omitempty"`
	ExpressionVersion int               `json:"expression_version,omitempty"`
	Predicate         common.Settings   `json:"predicate,omitempty"`
}

// ProjectionField is a named output expression in a native project rule.
type ProjectionField struct {
	Name string          `json:"name"`
	Expr common.Settings `json:"expr"`
}

// AggField defines an aggregation operation on a column.
type AggField struct {
	Column   string `json:"column"`          // source column
	Function string `json:"function"`        // sum, count, avg, min, max
	Alias    string `json:"alias,omitempty"` // output column name (optional override)
}

// ApplyTransforms runs a sequence of transform rules on a dataset.
func ApplyTransforms(rules []TransformRule, ds *common.DataSet) error {
	for i, rule := range rules {
		if err := applyRule(rule, ds); err != nil {
			return ruleError(i, rule, err)
		}
	}
	return nil
}

// ruleError is an error of the rule at index i of its list.
func ruleError(i int, rule TransformRule, err error) error {
	return fmt.Errorf("transform #%d (%s): %w", i+1, rule.Type, err)
}

func applyRule(r TransformRule, ds *common.DataSet) error {
	// What a rule needs is declared once, in transform_requirements.go,
	// and checked here so execution enforces exactly what validation
	// promised at save time. A type missing from that table is rejected
	// here; a type missing from the switch below falls to its default.
	// The two cover each other.
	if err := transformRuleError(r); err != nil {
		return err
	}
	switch r.Type {
	case "rename_columns", "rename":
		return renameColumns(r, ds)
	case "add_column":
		return addColumn(r, ds)
	case "project", "projection":
		return project(r, ds)
	case "filter_rows", "filter":
		return filterRows(r, ds)
	case "apply_function", "function":
		return applyFunction(r, ds)
	case "replace_values", "replace":
		return replaceValues(r, ds)
	case "drop_columns", "drop":
		return dropColumns(r, ds)
	case "sort":
		return sortRows(r, ds)
	case "deduplicate", "dedup":
		return newDeduplicator(r, 0).apply(ds)
	case "aggregate", "agg":
		return aggregate(r, ds)
	case "filter_native":
		return filterNative(r, ds)
	default:
		return fmt.Errorf("unsupported transform type: %s", r.Type)
	}
}

func filterNative(r TransformRule, ds *common.DataSet) error {
	kept := make([]common.DataRow, 0, len(ds.Rows))
	for _, row := range ds.Rows {
		match, err := evalPredicate(r.Predicate, row)
		if err != nil {
			return fmt.Errorf("filter predicate: %w", err)
		}
		if match {
			kept = append(kept, row)
		}
	}
	ds.Rows = kept
	return nil
}

// project gives the rows other cells. The rows stay the same ones: see
// carriedInput.
func project(r TransformRule, ds *common.DataSet) error {
	columns := make([]string, 0, len(r.Projections))
	seenColumns := make(map[string]struct{}, len(r.Projections))
	for _, projection := range r.Projections {
		if strings.TrimSpace(projection.Name) == "" || len(projection.Expr) == 0 {
			return fmt.Errorf("project projections require name and expr")
		}
		if _, exists := seenColumns[projection.Name]; exists {
			return fmt.Errorf("project output column %q is declared more than once", projection.Name)
		}
		seenColumns[projection.Name] = struct{}{}
		columns = append(columns, projection.Name)
	}
	values := make([]any, len(columns))
	for _, row := range ds.Rows {
		for i, projection := range r.Projections {
			var err error
			if values[i], err = evalExpression(projection.Expr, row); err != nil {
				return fmt.Errorf("project column %q: %w", projection.Name, err)
			}
		}
		clear(row)
		for i, column := range columns {
			row[column] = values[i]
		}
	}
	ds.Columns = columns
	return nil
}

// renameColumns gives columns other names, all at once: two can swap theirs.
// Of two that get the same name, the later one has its values in the rows, and
// a renamed column wins from one that had the name already.
func renameColumns(r TransformRule, ds *common.DataSet) error {
	var from []string
	for i, column := range ds.Columns {
		if name, ok := r.Mapping[column]; ok {
			from = append(from, column)
			ds.Columns[i] = name
		}
	}
	for _, column := range slices.Sorted(maps.Keys(r.Mapping)) {
		if !slices.Contains(from, column) { // a value of the rows that no column is there for
			from = append(from, column)
		}
	}
	values := make([]any, len(from))
	present := make([]bool, len(from))
	for _, row := range ds.Rows {
		for i, column := range from {
			values[i], present[i] = row[column]
			delete(row, column)
		}
		for i, column := range from {
			if present[i] {
				row[r.Mapping[column]] = values[i]
			}
		}
	}
	return nil
}

// addColumn computes a column. Its expression is read once, for the columns
// the rows have: as a computation when it is one (see textExpression), and
// otherwise as text (see addColumnText).
func addColumn(r TransformRule, ds *common.DataSet) error {
	value := func(row common.DataRow) any { return addColumnText(r.Expression, row) }
	if expr, err := parseTextExpression(r.Expression, ds.Columns); err == nil {
		value = expr.eval
	}
	ds.Columns = append(ds.Columns, r.Name)
	for _, row := range ds.Rows {
		row[r.Name] = value(row)
	}
	return nil
}

// addColumnText is what an expression that computes nothing gives: columns,
// quoted strings and words joined by "+", or one of them as it is. A column
// name on its own is a word, not that column's value.
func addColumnText(expr string, row common.DataRow) string {
	if !strings.Contains(expr, "+") {
		if len(expr) >= 2 && (expr[0] == '\'' || expr[0] == '"') && expr[len(expr)-1] == expr[0] {
			return expr[1 : len(expr)-1]
		}
		return expr
	}
	var result strings.Builder
	for part := range strings.SplitSeq(expr, "+") {
		part = strings.TrimSpace(part)
		if val, ok := row[part]; ok {
			fmt.Fprint(&result, val)
		} else {
			result.WriteString(chainedText(part))
		}
	}
	return result.String()
}

// chainedText is a part of a "+" chain that is no column.
func chainedText(part string) string {
	if len(part) >= 2 && (part[0] == '\'' || part[0] == '"') {
		return part[1 : len(part)-1]
	}
	return part
}

func filterRows(r TransformRule, ds *common.DataSet) error {

	// Parsed once, up front, so an unrecognized form fails loudly, even
	// for an empty dataset, instead of silently keeping every row
	// (brokoli-sdk#14), and so no row pays for the parse.
	m, err := newConditionMatcher(r.Condition)
	if err != nil {
		return fmt.Errorf("filter_rows: %w", err)
	}

	var kept []common.DataRow
	for _, row := range ds.Rows {
		if m.matches(row) {
			kept = append(kept, row)
		}
	}
	ds.Rows = kept
	return nil
}

// comparisonOps are the operators a condition understands beyond the
// “in“ set membership form. Order does not matter here — detection is by
// leftmost position with the longest operator winning at a tie, so ">="
// beats ">" and "!=" beats "=" (below).
var comparisonOps = []string{">=", "<=", "!=", "==", "=", ">", "<"}

// parsedCondition is the shared parse of a filter condition. Both backends —
// the Go matcher below and the SQL compiler in transform_sql.go — read it, so
// they cannot disagree about which column, operator, and target a condition
// names. Only evaluation can differ, and that is what the differential tests
// check.
type parsedCondition struct {
	Column string
	Op     string   // "in", "=", "==", "!=", ">", "<", ">=", "<="
	Target string   // everything except "in"
	Set    []string // "in" only, already trimmed of quotes and spaces
}

func parseCondition(cond string) (parsedCondition, error) {
	if strings.Contains(cond, " in ") {
		parts := strings.SplitN(cond, " in ", 2)
		valuesStr := strings.Trim(strings.TrimSpace(parts[1]), "[]")
		raw := strings.Split(valuesStr, ",")
		set := make([]string, 0, len(raw))
		for _, v := range raw {
			set = append(set, strings.Trim(v, " '\""))
		}
		return parsedCondition{Column: strings.TrimSpace(parts[0]), Op: "in", Set: set}, nil
	}

	// Find the leftmost operator; at a tie, the longest wins so a two-char
	// operator isn't shadowed by the single-char one it contains.
	bestIdx, bestOp := -1, ""
	for _, op := range comparisonOps {
		if idx := strings.Index(cond, op); idx >= 0 {
			if bestIdx == -1 || idx < bestIdx || (idx == bestIdx && len(op) > len(bestOp)) {
				bestIdx, bestOp = idx, op
			}
		}
	}
	if bestIdx == -1 {
		return parsedCondition{}, fmt.Errorf(
			"unrecognized condition %q: expected \"column <op> value\" with op one of "+
				"in, =, ==, !=, >, <, >=, <=", cond)
	}
	return parsedCondition{
		Column: strings.TrimSpace(cond[:bestIdx]),
		Op:     bestOp,
		Target: strings.Trim(strings.TrimSpace(cond[bestIdx+len(bestOp):]), "'\""),
	}, nil
}

// matches reports whether row satisfies the condition, which is one of:
//
//	column in [a, b, c]           set membership
//	column = value / == value     string equality
//	column != value               string inequality
//	column > / < / >= / <= value  ordered comparison (numeric when both
//	                              sides parse as numbers, else lexicographic)
//
// An unrecognized form is an error from newConditionMatcher, not a silent
// "keep the row" — the
// silent pass-through was a data-quality footgun (brokoli-sdk#14): a
// condition like "id > 100" against a matcher that didn't know ">" kept
// every row with no error.
func (m conditionMatcher) matches(row common.DataRow) bool {
	cell := row[m.Column]
	switch m.Op {
	case "in", "=", "==", "!=":
		return m.matchesText(cellText(cell))
	}

	// Ordered comparison: numeric when both sides parse as numbers,
	// otherwise lexicographic (so dates/strings still order sensibly).
	cmp, numeric := 0, false
	if m.targetIsNum {
		var lf float64
		if lf, numeric = cellNumber(cell); numeric {
			switch {
			case lf < m.targetNum:
				cmp = -1
			case lf > m.targetNum:
				cmp = 1
			}
		}
	}
	if !numeric {
		cmp = strings.Compare(cellText(cell), m.Target)
	}
	switch m.Op {
	case ">":
		return cmp > 0
	case "<":
		return cmp < 0
	case ">=":
		return cmp >= 0
	default: // "<="
		return cmp <= 0
	}
}

// matchesText evaluates the set and equality forms, which compare text.
func (m conditionMatcher) matchesText(left string) bool {
	switch m.Op {
	case "in":
		return slices.Contains(m.Set, left)
	case "=", "==":
		return left == m.Target
	default: // "!="
		return left != m.Target
	}
}

// conditionMatcher is a filter condition parsed once, with its target
// already read as a number when it is one, to be evaluated against many
// rows.
type conditionMatcher struct {
	parsedCondition
	targetNum   float64
	targetIsNum bool
}

func newConditionMatcher(cond string) (conditionMatcher, error) {
	pc, err := parseCondition(cond)
	if err != nil {
		return conditionMatcher{}, err
	}
	m := conditionMatcher{parsedCondition: pc}
	m.targetNum, err = strconv.ParseFloat(pc.Target, 64)
	m.targetIsNum = err == nil
	return m, nil
}

// cellNumber is a cell read as a number, as the condition reads it: its
// text parsed as a float. float64, int64 and int skip the text, which gives
// the same value: %v writes a float64 in the shortest form that parses back
// exactly, and parsing a decimal integer rounds as converting it does.
// float32 is not among them, because its %v is shortest for 32 bits and
// parses back as a different float64.
func cellNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	}
	f, err := strconv.ParseFloat(cellText(v), 64)
	return f, err == nil
}

// cellText is a cell as the condition compares it: its %v rendering,
// without the formatting call for the common case of a string.
func cellText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

func applyFunction(r TransformRule, ds *common.DataSet) error {
	for _, row := range ds.Rows {
		if val, ok := row[r.Column]; ok {
			if val == nil {
				// A NULL has no text to transform. It used to be rendered
				// with %v first, so upper turned a missing value into the
				// literal string "<NIL>" and lower into "<nil>" — a NULL
				// silently replaced by garbage that then travelled
				// downstream as real data. Every SQL engine leaves NULL
				// alone here; so does this now.
				continue
			}
			str, isStr := val.(string)
			if !isStr {
				str = fmt.Sprintf("%v", val)
			}
			switch strings.ToLower(r.Function) {
			case "lower":
				row[r.Column] = strings.ToLower(str)
			case "upper":
				row[r.Column] = strings.ToUpper(str)
			case "trim":
				row[r.Column] = strings.TrimSpace(str)
			case "title":
				// cases.Title also lowercases the rest of each word, so
				// switching would change what existing pipelines produce.
				//lint:ignore SA1019 the output is a contract; see above
				row[r.Column] = strings.Title(str)
			default:
				return fmt.Errorf("unsupported function: %s", r.Function)
			}
		}
	}
	return nil
}

func replaceValues(r TransformRule, ds *common.DataSet) error {
	for _, row := range ds.Rows {
		if val, ok := row[r.Column]; ok {
			s := fmt.Sprintf("%v", val)
			if newVal, ok := r.Mapping[s]; ok {
				row[r.Column] = newVal
			}
		}
	}
	return nil
}

func dropColumns(r TransformRule, ds *common.DataSet) error {
	drop := make(map[string]bool, len(r.Columns))
	for _, c := range r.Columns {
		drop[c] = true
	}
	var kept []string
	for _, c := range ds.Columns {
		if !drop[c] {
			kept = append(kept, c)
		}
	}
	ds.Columns = kept
	for _, row := range ds.Rows {
		for c := range drop {
			delete(row, c)
		}
	}
	return nil
}

// sortRows orders rows by the given columns (#642).
//
// It used to format every value with %v and compare the strings, so a
// numeric column sorted as text: ascending 2, 10 came out 10, 2, and 9.5
// sorted after 10.5. The filter already compared numbers as numbers; the
// sort had never been taught to.
//
// It cannot simply borrow the filter's rule, which decides each pair on
// its own terms -- numeric when both parse, text otherwise. That is fine
// for a yes/no predicate and wrong for a sort, because it is not a
// consistent order: 9 < 10 as numbers, 10 < "5a" as text, "5a" < 9 as
// text, a cycle, and a sort given one returns an arbitrary order. So every
// value is given a class first, and the classes are ordered:
//
//   - numbers, compared exactly as numbers, whether typed or held as
//     numeric text (a CSV column is often the latter). Exactly, not as
//     float64: 9007199254740993 must still order after 9007199254740992;
//   - then text, compared as text;
//   - then empty values (nil).
//
// Descending is the exact reverse, so empty values come first there: the
// same placement Postgres uses by default. Keys are computed once per row
// rather than parsed again on every comparison. The sort is stable, so
// rows with equal keys keep their order.
func sortRows(r TransformRule, ds *common.DataSet) error {
	width := len(r.Columns)
	keys := make([]sortKey, 0, len(ds.Rows)*width)
	places := make([]sortPlace, len(ds.Rows))
	for i, row := range ds.Rows {
		keys = sortKeysOf(row, r.Columns, keys)
		places[i].row = int32(i) // #nosec G115 -- as many maps do not fit in any memory
	}
	placeSorter{r, func(p sortPlace, c int) sortKey { return keys[int(p.row)*width+c] }}.sort(places, 0, 0)
	sorted := make([]common.DataRow, len(ds.Rows))
	for i, p := range places {
		sorted[i] = ds.Rows[p.row]
	}
	ds.Rows = sorted
	return nil
}

// deduplicator keeps the first row of each key, over any number of batches.
type deduplicator struct {
	columns []string
	seen    *common.KeySet
	key     []any
}

// newDeduplicator is for one input. keyMemory is how many bytes its keys may
// take, and 0 is no limit.
func newDeduplicator(r TransformRule, keyMemory int64) *deduplicator {
	return &deduplicator{columns: r.Columns, seen: common.NewKeySet(keyMemory), key: make([]any, len(r.Columns))}
}

// applyRule is the function applyRule for the rule of the deduplicator.
func (d *deduplicator) applyRule(r TransformRule, ds *common.DataSet) error {
	if err := transformRuleError(r); err != nil {
		return err
	}
	return d.apply(ds)
}

func (d *deduplicator) apply(ds *common.DataSet) error {
	var kept []common.DataRow
	for _, row := range ds.Rows {
		for i, column := range d.columns {
			d.key[i] = row[column]
		}
		added, err := d.seen.Add(valuesKey(d.key))
		if err != nil {
			return keyMemoryError(err)
		}
		if added {
			kept = append(kept, row)
		}
	}
	ds.Rows = kept
	return nil
}

func aggregate(r TransformRule, ds *common.DataSet) error {
	state, err := newStreamAggState(r)
	if err != nil {
		return err
	}
	state.fold(ds)
	*ds = *state.finalize()
	return nil
}
