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
// with arithmetic, conditions and joined text (see text_expression_sql.go). upper, lower and title change letters by rules of
// their own on each side (#326).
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
// It takes the source column types
// the caller was able to learn. Rules that need to know whether a column is
// text or numeric are compiled only when they are present; without them the
// compiler behaves as it did before types existed and declines those rules.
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

	var wheres, requires []string
	require := func(query string) {
		if !slices.Contains(requires, query) {
			requires = append(requires, query)
		}
	}

	// projected is an output column and the expression that computes it.
	type projected struct {
		out string
		sqlColumnRef
	}
	cols := make([]projected, 0, len(srcColumns))
	for _, c := range srcColumns {
		cols = append(cols, projected{c, sqlColumnRef{Ident: d.QuoteIdent(c), Kind: kinds[c]}})
	}
	// refs are the columns a filter can read, as they stand at this point in
	// the prefix: under their current names, with the rules so far applied.
	refs := func() map[string]sqlColumnRef {
		current := make(map[string]sqlColumnRef, len(cols))
		for _, c := range cols {
			current[c.out] = c.sqlColumnRef
		}
		return current
	}

	for _, rule := range prefix {
		switch rule.Type {
		case "drop_columns", "drop":
			if len(rule.Columns) == 0 {
				return prefixSQL{}, false
			}
			drop := make(map[string]bool, len(rule.Columns))
			for _, c := range rule.Columns {
				drop[c] = true
			}
			kept := cols[:0:0]
			for _, c := range cols {
				if !drop[c.out] {
					kept = append(kept, c)
				}
			}
			cols = kept

		case "rename_columns", "rename":
			if len(rule.Mapping) == 0 {
				return prefixSQL{}, false
			}
			// The Go executor renames by writing the new key and deleting the
			// old one. If a rename collides with a column that already exists
			// the surviving value depends on map iteration order, so refuse
			// rather than pick one.
			existing := make(map[string]bool, len(cols))
			for _, c := range cols {
				existing[c.out] = true
			}
			for old, new := range rule.Mapping {
				if !existing[old] {
					continue
				}
				if existing[new] && new != old {
					return prefixSQL{}, false
				}
			}
			for i, c := range cols {
				if nn, ok := rule.Mapping[c.out]; ok {
					cols[i].out = nn
				}
			}

		case "filter_rows", "filter":
			if rule.Condition == "" {
				return prefixSQL{}, false
			}
			expr, ok := compileFilterToSQL(rule.Condition, refs(), d)
			if !ok {
				return prefixSQL{}, false
			}
			wheres = append(wheres, expr)

		case "filter_native":
			if rule.ExpressionVersion != 1 || len(rule.Predicate) == 0 {
				return prefixSQL{}, false
			}
			expr, ok := compileNativePredicateToSQL(rule.Predicate, refs(), d)
			if !ok {
				return prefixSQL{}, false
			}
			wheres = append(wheres, expr)

		case "apply_function", "function":
			trimmer, ok := d.(dbdialect.TextTrimmer)
			if !ok || !strings.EqualFold(rule.Function, "trim") {
				return prefixSQL{}, false
			}
			for i, c := range cols {
				if c.out != rule.Column {
					continue
				}
				// The engine turns any other type into its text, in a
				// spelling SQL would have to match.
				if c.Kind != kindText {
					return prefixSQL{}, false
				}
				cols[i].Ident = trimmer.TrimText(c.Ident, trimmedSpace())
				require(trimmer.ReadsCharsSQL(trimmedSpace()))
			}

		case "replace_values", "replace":
			if len(rule.Mapping) == 0 {
				return prefixSQL{}, false
			}
			for i, c := range cols {
				if c.out != rule.Column {
					continue
				}
				// As for a trim, any other type is looked up by its text.
				if c.Kind != kindText {
					return prefixSQL{}, false
				}
				if cols[i].Ident, ok = replaceTextSQL(c.Ident, rule.Mapping, d, require); !ok {
					return prefixSQL{}, false
				}
			}

		case "add_column":
			names := make([]string, len(cols))
			for i, c := range cols {
				names[i] = c.out
			}
			// Under a name that is taken, the engine writes over that column.
			if rule.Name == "" || slices.Contains(names, rule.Name) {
				return prefixSQL{}, false
			}
			ref, ok := compileTextExpression(rule.Expression, names, sqlScope{Dialect: d, cols: refs(), require: require})
			if !ok {
				return prefixSQL{}, false
			}
			cols = append(cols, projected{rule.Name, ref})

		default:
			// Not proven equivalent yet.
			return prefixSQL{}, false
		}
	}

	if len(cols) == 0 {
		return prefixSQL{}, false
	}

	parts := make([]string, 0, len(cols))
	out := make([]string, 0, len(cols))
	outKinds := make(map[string]sqlColumnKind, len(cols))
	for _, c := range cols {
		if name := d.QuoteIdent(c.out); c.Ident == name {
			parts = append(parts, name)
		} else {
			parts = append(parts, c.Ident+" AS "+name)
		}
		out = append(out, c.out)
		outKinds[c.out] = c.Kind
	}
	query := fmt.Sprintf("SELECT %s FROM (%s) AS brokoli_src", strings.Join(parts, ", "), srcQuery)
	if len(wheres) > 0 {
		// A filter partway through a prefix still applies to the whole
		// projection: no rule before it can remove a row, and refs gave it
		// the columns as they stood there, so ordering the WHERE last is
		// equivalent.
		query += " WHERE " + strings.Join(wheres, " AND ")
	}
	return prefixSQL{
		Query:    query,
		Columns:  out,
		Kinds:    outKinds,
		Requires: requires,
	}, true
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
// A plan with rules after the aggregate is refused. Those run against grouped
// output, which is a different set of columns from anything the prefix
// compiler has typed, so pushing the front half down would leave the engine
// holding the aggregated result anyway.
func compilePlanToSQL(plan transformStreamPlan, srcQuery string, srcColumns []string, dialect string, kinds map[string]sqlColumnKind) (prefixSQL, bool) {
	base, ok := compilePrefixToSQLTyped(plan.prefix, srcQuery, srcColumns, dialect, kinds)
	if !ok {
		return prefixSQL{}, false
	}
	if plan.agg == nil {
		return base, true
	}
	if len(plan.suffix) > 0 {
		return prefixSQL{}, false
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
