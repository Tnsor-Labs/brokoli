package engine

import (
	"fmt"
	"strings"

	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// compileAggregateToSQL renders an aggregate rule as a GROUP BY over the
// projection the prefix produced, or reports that it cannot.
//
// The Go implementation aggregates through float64 and treats a group with no
// convertible values as zero rather than null, so the SQL has to do both.
//
// count, min and max compile. sum and avg do over integers, which both sides
// add exactly and round once (see exactSum). They do not over fractional
// columns: a database adds floats in whatever order its plan reads them and
// rounds at every step, and it adds decimals as decimals, where the engine
// adds the float64 nearest to each.
func compileAggregateToSQL(rule TransformRule, cols map[string]sqlColumnRef, d dbdialect.Dialect) (selectList []string, groupBy []string, outCols []string, ok bool) {
	if len(rule.GroupBy) == 0 {
		return nil, nil, nil, false
	}
	fields := rule.AggFields
	if len(fields) == 0 {
		fields = rule.Aggregations
	}
	if len(fields) == 0 {
		return nil, nil, nil, false
	}

	for _, g := range rule.GroupBy {
		ref, known := cols[g]
		if !known {
			return nil, nil, nil, false
		}
		// Grouping happens on the fmt.Sprintf("%v") rendering in Go, so it
		// only matches SQL's grouping when rendering is the identity. On a
		// numeric column it is not: 10.50 and 10.5 render differently and
		// land in different groups, where SQL considers them equal.
		if ref.Kind != kindText {
			return nil, nil, nil, false
		}
		// The grouping expression is byte-ordered, because Go groups on
		// bytes. On Postgres this is belt-and-braces -- text equality under
		// a deterministic collation is already byte equality -- but on MySQL
		// the default collations are case- and accent-insensitive, and a
		// bare GROUP BY city collapses 'Lisbon' and 'lisbon' into one group
		// where Go keeps two. The differential corpus caught exactly that.
		key := d.ByteOrderedText(ref.Ident)
		value := key
		if d.Name() == "mysql" {
			// There the key is bytes. Every row of the group has the same
			// text, and MIN returns it as text.
			value = "MIN(" + ref.Ident + ")"
		}
		selectList = append(selectList, value+" AS "+d.QuoteIdent(g))
		groupBy = append(groupBy, key)
		outCols = append(outCols, g)
	}

	for _, af := range fields {
		name := af.Alias
		if name == "" {
			name = af.Function + "_" + af.Column
		}
		expr, ok := aggExprSQL(af, cols, d)
		if !ok {
			return nil, nil, nil, false
		}
		selectList = append(selectList, expr+" AS "+d.QuoteIdent(name))
		outCols = append(outCols, name)
	}
	return selectList, groupBy, outCols, true
}

func aggExprSQL(af AggField, cols map[string]sqlColumnRef, d dbdialect.Dialect) (string, bool) {
	switch strings.ToLower(af.Function) {
	case "count":
		// The Go implementation returns len(rows): it counts every row in the
		// group and never looks at the column, so this is COUNT(*) and not
		// COUNT(column), which would skip nulls.
		return "COUNT(*)", true

	case "min", "max":
		ref, known := cols[af.Column]
		if !known || !ref.Kind.numeric() {
			// A text column would have to reproduce toAggFloat, which skips
			// values that do not parse rather than failing, where a SQL cast
			// would error on the first one.
			return "", false
		}
		fn := strings.ToUpper(strings.ToLower(af.Function))
		// COALESCE to zero: a group whose values are all null contributes
		// nothing in Go, which leaves min/max at their zero value rather than
		// returning null.
		return fmt.Sprintf("COALESCE(%s(%s), 0)", fn, d.CastToFloat(ref.Ident)), true

	case "sum", "avg":
		ref, known := cols[af.Column]
		if !known || ref.Kind != kindInteger {
			return "", false
		}
		expr := d.CastToFloat("SUM(" + ref.Ident + ")")
		if strings.EqualFold(af.Function, "avg") {
			expr += " / COUNT(" + ref.Ident + ")"
		}
		return "COALESCE(" + expr + ", 0)", true

	default:
		return "", false
	}
}
