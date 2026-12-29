package engine

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// Compiling a transform's row-wise prefix into SQL lets a source and sink on
// the same server do the work in the database, with no rows crossing the
// engine at all. The same plan already compiles to the Go streaming executor
// (stream_agg.go); this is a second backend for it.
//
// The hazard is that the two backends must agree. Brokoli's transform
// semantics are stringly-typed -- a value is rendered with fmt.Sprintf("%v")
// before it is compared or replaced, nil renders as "<nil>", and an ordered
// comparison is numeric only when BOTH sides parse as floats, byte-wise
// otherwise. SQL agrees with none of that by default: NULL comparisons yield
// NULL rather than comparing against "<nil>", ordering on text follows the
// database collation rather than byte order, and a numeric column compares
// numerically regardless of what the other side looks like.
//
// So a rule is compiled only when the two backends can be shown to produce
// identical results, and everything else falls back to the engine. A rule
// that is merely *probably* equivalent is not compiled: the failure mode is
// output that changes depending on where the planner decided to run it, which
// is the same class of bug as correctness varying with a memory threshold.
//
// Compiled: drop_columns and rename_columns, which move and remove columns
// without inspecting a value; filters, where the column types allow it;
// apply_function's trim and replace_values on a text column; and add_column
// with arithmetic, conditions and joined text (see text_expression_sql.go).
// upper, lower and title change letters by rules of their own on each side
// (#326).
type prefixSQL struct {
	// Query is a SELECT wrapping the source query.
	Query string
	// Columns is the output column order, matching what the Go executor
	// would produce.
	Columns []string
	// Kinds are what is known of the output columns' types.
	Kinds map[string]sqlColumnKind
	// Requires are queries that must each answer true on the connection for
	// Query to do what the engine would.
	Requires []string
}

// compilePrefixToSQLTyped renders a transform's row-wise prefix as a SELECT over
// srcQuery. ok is false when any rule in the prefix is not compilable, in
// which case the caller runs the whole transform in the engine -- prefixes are
// not split, because a half-pushed transform would need the engine to hold the
// intermediate anyway.
//
// It takes the source column types the caller was able to learn. Rules that need
// to know whether a column is text or numeric are compiled only when they are
// present.
func compilePrefixToSQLTyped(prefix []TransformRule, srcQuery string, srcColumns []string, dialect string, kinds map[string]sqlColumnKind) (prefixSQL, bool) {
	if srcQuery == "" || len(srcColumns) == 0 {
		return prefixSQL{}, false
	}
	d, ok := dbdialect.For(dialect)
	if !ok {
		// A backend claims a capability only when a differential test proves
		// it against the reference path (ADR-024). An unknown dialect has no
		// such proof, so the transform runs in the engine.
		return prefixSQL{}, false
	}
	p := &prefixCompiler{dialect: d, cols: make([]projectedColumn, 0, len(srcColumns))}
	for _, c := range srcColumns {
		p.cols = append(p.cols, projectedColumn{c, sqlColumnRef{Ident: d.QuoteIdent(c), Kind: kinds[c]}})
	}
	for _, rule := range prefix {
		if !p.apply(rule) {
			return prefixSQL{}, false
		}
	}
	if len(p.cols) == 0 {
		return prefixSQL{}, false
	}
	return p.selectFrom(srcQuery), true
}

// projectedColumn is an output column and the expression that computes it.
type projectedColumn struct {
	out string
	sqlColumnRef
}

// prefixCompiler holds a SELECT while the rules of a prefix change it, one after
// the other. The method of a rule reports whether SQL does the same.
type prefixCompiler struct {
	dialect  dbdialect.Dialect
	cols     []projectedColumn
	wheres   []string
	requires []string
}

func (p *prefixCompiler) apply(rule TransformRule) bool {
	switch rule.Type {
	case "drop_columns", "drop":
		return p.drop(rule.Columns)
	case "rename_columns", "rename":
		return p.rename(rule.Mapping)
	case "filter_rows", "filter":
		if rule.Condition == "" {
			return false
		}
		return p.where(compileFilterToSQL(rule.Condition, p.refs(), p.dialect))
	case "filter_native":
		if rule.ExpressionVersion != 1 || len(rule.Predicate) == 0 {
			return false
		}
		return p.where(compileNativePredicateToSQL(rule.Predicate, p.refs(), p.dialect))
	case "apply_function", "function":
		return strings.EqualFold(rule.Function, "trim") && p.trim(rule.Column)
	case "replace_values", "replace":
		return p.replace(rule.Column, rule.Mapping)
	case "add_column":
		return p.add(rule.Name, rule.Expression)
	}
	return false // not proven equivalent yet
}

// refs are the columns a rule can read, as they stand at this point in the
// prefix: under their current names, with the rules so far applied.
func (p *prefixCompiler) refs() map[string]sqlColumnRef {
	current := make(map[string]sqlColumnRef, len(p.cols))
	for _, c := range p.cols {
		current[c.out] = c.sqlColumnRef
	}
	return current
}

func (p *prefixCompiler) require(query string) {
	if !slices.Contains(p.requires, query) {
		p.requires = append(p.requires, query)
	}
}

func (p *prefixCompiler) drop(names []string) bool {
	p.cols = slices.DeleteFunc(p.cols, func(c projectedColumn) bool { return slices.Contains(names, c.out) })
	return len(names) > 0
}

// rename gives columns other names, all at once: two can swap theirs. It is not
// compiled when a new name is not the only one of its kind. A row then has one
// value for it, and a query both.
func (p *prefixCompiler) rename(mapping map[string]string) bool {
	var renamed []string
	for i, c := range p.cols {
		if name, ok := mapping[c.out]; ok {
			p.cols[i].out = name
			renamed = append(renamed, name)
		}
	}
	return len(mapping) > 0 && !slices.ContainsFunc(renamed, func(name string) bool { return p.named(name) > 1 })
}

// named counts the columns of a name. MySQL takes names that differ in case
// for the same one.
func (p *prefixCompiler) named(name string) int {
	n := 0
	for _, c := range p.cols {
		if strings.EqualFold(c.out, name) {
			n++
		}
	}
	return n
}

func (p *prefixCompiler) where(expr string, ok bool) bool {
	p.wheres = append(p.wheres, expr)
	return ok
}

func (p *prefixCompiler) trim(column string) bool {
	trimmer, ok := p.dialect.(dbdialect.TextTrimmer)
	return ok && p.changeText(column, func(ident string) (string, bool) {
		p.require(trimmer.ReadsCharsSQL(trimmedSpace()))
		return trimmer.TrimText(ident, trimmedSpace()), true
	})
}

func (p *prefixCompiler) replace(column string, mapping map[string]string) bool {
	return len(mapping) > 0 && p.changeText(column, func(ident string) (string, bool) {
		return replaceTextSQL(ident, mapping, p.dialect, p.require)
	})
}

// changeText changes the expression of a text column. The engine turns any other
// type into its text, in a spelling that SQL would have to match.
func (p *prefixCompiler) changeText(column string, change func(ident string) (string, bool)) bool {
	for i, c := range p.cols {
		if c.out != column {
			continue
		}
		if c.Kind != kindText {
			return false
		}
		ident, ok := change(c.Ident)
		if !ok {
			return false
		}
		p.cols[i].Ident = ident
	}
	return true
}

func (p *prefixCompiler) add(name, expression string) bool {
	// Under a name that is taken, the engine writes over that column.
	if name == "" || p.named(name) > 0 {
		return false
	}
	names := make([]string, len(p.cols))
	for i, c := range p.cols {
		names[i] = c.out
	}
	ref, ok := compileTextExpression(expression, names, sqlScope{Dialect: p.dialect, cols: p.refs(), require: p.require})
	p.cols = append(p.cols, projectedColumn{name, ref})
	return ok
}

// selectFrom is the query that the rules came to.
func (p *prefixCompiler) selectFrom(srcQuery string) prefixSQL {
	parts := make([]string, 0, len(p.cols))
	out := prefixSQL{Columns: make([]string, 0, len(p.cols)), Kinds: make(map[string]sqlColumnKind, len(p.cols)), Requires: p.requires}
	for _, c := range p.cols {
		if name := p.dialect.QuoteIdent(c.out); c.Ident == name {
			parts = append(parts, name)
		} else {
			parts = append(parts, c.Ident+" AS "+name)
		}
		out.Columns = append(out.Columns, c.out)
		out.Kinds[c.out] = c.Kind
	}
	out.Query = fmt.Sprintf("SELECT %s FROM (%s) AS brokoli_src", strings.Join(parts, ", "), srcQuery)
	if len(p.wheres) > 0 {
		// A filter partway through a prefix still applies to the whole
		// projection: no rule before it can remove a row, and refs gave it
		// the columns as they stood there, so ordering the WHERE last is
		// equivalent.
		out.Query += " WHERE " + strings.Join(p.wheres, " AND ")
	}
	return out
}

// textLiteralSQL is a literal that the database reads as exactly this text.
func textLiteralSQL(text string, d dbdialect.Dialect, require func(query string)) (string, bool) {
	if strings.ContainsFunc(text, func(r rune) bool { return r < ' ' || r == '\\' || r == unicode.ReplacementChar }) {
		return "", false // a server's settings decide on how it reads some of these
	}
	if strings.ContainsFunc(text, func(r rune) bool { return r > unicode.MaxASCII }) {
		reader, ok := d.(dbdialect.TextTrimmer)
		if !ok {
			return "", false
		}
		require(reader.ReadsCharsSQL(text))
	}
	return d.QuoteLiteral(text), true
}

// replaceTextSQL is a text column with the values of a mapping replaced. The
// column is made text first: PostgreSQL would cut a replacement to what a name
// holds, or to one letter for a "char".
func replaceTextSQL(ident string, mapping map[string]string, d dbdialect.Dialect, require func(query string)) (string, bool) {
	text := d.CastToText(ident)
	var whens strings.Builder
	null := ""
	for _, from := range slices.Sorted(maps.Keys(mapping)) {
		key, ok := textLiteralSQL(from, d, require)
		if !ok {
			return "", false
		}
		to, ok := textLiteralSQL(mapping[from], d, require)
		if !ok {
			return "", false
		}
		if from == nilRendering {
			null = "WHEN " + ident + " IS NULL THEN " + to + " "
		}
		whens.WriteString(" WHEN " + key + " THEN " + to)
	}
	expr := "CASE " + d.ByteOrderedText(text) + whens.String() + " ELSE " + text + " END"
	if null != "" {
		expr = "CASE " + null + "ELSE " + expr + " END"
	}
	return "(" + expr + ")", len(expr) <= maxCompiledExpression
}

// trimmedSpace is every character strings.TrimSpace removes, so that a
// database told to trim them does what the engine does. SQL's own TRIM takes
// off spaces only.
var trimmedSpace = sync.OnceValue(func() string {
	var chars strings.Builder
	for r := range unicode.MaxRune {
		if unicode.IsSpace(r) {
			chars.WriteRune(r)
		}
	}
	return chars.String()
})

// compilePlanToSQL compiles a whole transform plan -- the row-wise prefix and
// the aggregate that may follow it -- into one statement.
//
// A plan with a sort, or with rules after the aggregate, is refused. Those run against grouped
// output, which is a different set of columns from anything the prefix
// compiler has typed, so pushing the front half down would leave the engine
// holding the aggregated result anyway.
func compilePlanToSQL(plan transformStreamPlan, srcQuery string, srcColumns []string, dialect string, kinds map[string]sqlColumnKind) (prefixSQL, bool) {
	base, ok := compilePrefixToSQLTyped(plan.prefix, srcQuery, srcColumns, dialect, kinds)
	if !ok {
		return prefixSQL{}, false
	}
	if plan.sort != nil || plan.next != nil {
		return prefixSQL{}, false
	}
	if plan.agg == nil {
		return base, true
	}

	// After the prefix, a column is named by its output name and reachable in
	// the outer query by that name, since the aggregate wraps the projection
	// rather than sitting beside it.
	d, ok := dbdialect.For(dialect)
	if !ok {
		return prefixSQL{}, false
	}
	visible := make(map[string]sqlColumnRef, len(base.Columns))
	for _, c := range base.Columns {
		visible[c] = sqlColumnRef{Ident: d.QuoteIdent(c), Kind: base.Kinds[c]}
	}

	selectList, groupBy, outCols, ok := compileAggregateToSQL(*plan.agg, visible, d)
	if !ok {
		return prefixSQL{}, false
	}

	return prefixSQL{
		Query: fmt.Sprintf("SELECT %s FROM (%s) AS brokoli_agg GROUP BY %s",
			strings.Join(selectList, ", "), base.Query, strings.Join(groupBy, ", ")),
		Columns:  outCols,
		Requires: base.Requires,
	}, true
}
