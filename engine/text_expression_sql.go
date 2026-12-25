package engine

import (
	"fmt"
	"math"
	"strconv"

	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// The SQL form of an add_column expression, for a transform that runs in the
// database. It has to give what the engine gives, for every row.
//
// Both sides compute with the same double precision numbers, and one
// operation on two of them has one correctly rounded result. What differs is
// what they do beyond the range of a double: the engine makes the result
// null, and PostgreSQL and MySQL fail the statement, PostgreSQL also for a
// result too close to zero. So an expression is compiled only when no row can
// take it there, which is known for whole numbers and for decimals of
// declared precision, and not for a column of doubles.
type sqlNumber struct {
	expr string
	span numberSpan
	cast bool // expr is a double made of a value that is not one
}

// numberSpan bounds what an expression can be, in powers of two: its values
// are at most 2^high, either way from zero, and multiples of 2^low.
type numberSpan struct{ high, low int }

// maxSpan is well inside a double's own limits of 2^1024 and 2^-1074.
const maxSpan = 1000

func (s numberSpan) fits() bool { return s.high <= maxSpan && s.low >= -maxSpan }

// doubleDigits is how many binary digits a double has.
const doubleDigits = 53

// maxCompiledExpression bounds the SQL of one column. An expression that
// uses a column computed before it repeats that column's SQL.
const maxCompiledExpression = 8 << 10

// spanOf is what a column of a kind can hold. ok is false for one that can
// hold any double.
func spanOf(kind sqlColumnKind) (numberSpan, bool) {
	switch kind {
	case kindInteger:
		return numberSpan{high: 63, low: 0}, true
	case kindDecimal:
		// Below 10^38 and not closer to zero than 10^-38, as a double.
		return numberSpan{high: 127, low: -127 - doubleDigits}, true
	}
	return numberSpan{}, false
}

// compileTextExpression renders an add_column expression over the columns a
// query exposes. ok is false when the engine has to evaluate it.
func compileTextExpression(expr string, names []string, cols map[string]sqlColumnRef, d dbdialect.Dialect) (sqlColumnRef, bool) {
	parsed, err := parseTextExpression(expr, names)
	if err != nil || parsed.sql == nil {
		return sqlColumnRef{}, false
	}
	n, ok := parsed.sql(cols, d)
	// "(quantity)" is the column's own value, with its own type.
	if !ok || n.cast || len(n.expr) > maxCompiledExpression {
		return sqlColumnRef{}, false
	}
	return sqlColumnRef{Ident: n.expr, Kind: kindDouble, Span: &n.span}, true
}

type sqlForm func(cols map[string]sqlColumnRef, d dbdialect.Dialect) (sqlNumber, bool)

func columnSQL(name string) sqlForm {
	return func(cols map[string]sqlColumnRef, d dbdialect.Dialect) (sqlNumber, bool) {
		ref := cols[name]
		if ref.Span != nil {
			return sqlNumber{expr: ref.Ident, span: *ref.Span}, true
		}
		span, ok := spanOf(ref.Kind)
		if !ok {
			return sqlNumber{}, false
		}
		expr := d.CastToFloat(ref.Ident)
		if ref.Kind == kindDecimal {
			// PostgreSQL's numeric can be NaN, which it sorts above every
			// number. The engine gives null for it. The bound is above 10^38
			// because MySQL compares doubles, where 38 nines are 10^38.
			expr = fmt.Sprintf("CASE WHEN %s < 1.5e38 THEN %s END", ref.Ident, expr)
		}
		return sqlNumber{expr: expr, span: span, cast: true}, true
	}
}

func literalSQL(v any) sqlForm {
	f, ok := v.(float64)
	if !ok {
		return nil
	}
	return func(_ map[string]sqlColumnRef, d dbdialect.Dialect) (sqlNumber, bool) {
		_, exponent := math.Frexp(f)
		span := numberSpan{high: exponent, low: exponent - doubleDigits}
		return sqlNumber{expr: d.CastToFloat(strconv.FormatFloat(f, 'g', -1, 64)), span: span}, span.fits()
	}
}

// arithmeticSQL is the SQL of one operator, or nil for one that has none.
func arithmeticSQL(op string, left, right sqlForm) sqlForm {
	if left == nil || right == nil || op == "%" {
		return nil
	}
	return func(cols map[string]sqlColumnRef, d dbdialect.Dialect) (sqlNumber, bool) {
		l, ok := left(cols, d)
		if !ok {
			return l, false
		}
		r, ok := right(cols, d)
		if !ok {
			return r, false
		}
		var span numberSpan
		divisor := r.expr
		switch op {
		case "*":
			span = numberSpan{high: l.span.high + r.span.high, low: l.span.low + r.span.low}
		case "/":
			// The engine gives null for a division by zero, the database fails.
			divisor = "NULLIF(" + r.expr + ", 0)"
			span = numberSpan{high: l.span.high - r.span.low, low: l.span.low - r.span.high - doubleDigits}
		default:
			span = numberSpan{high: max(l.span.high, r.span.high) + 1, low: min(l.span.low, r.span.low)}
		}
		return sqlNumber{expr: "(" + l.expr + " " + op + " " + divisor + ")", span: span},
			span.fits() && len(l.expr)+len(r.expr) <= maxCompiledExpression
	}
}

// numberFunctionSQL is the SQL of ABS, CEIL or FLOOR, or nil when its argument
// has none. All three give a double exactly: there is no rounding to agree on.
func numberFunctionSQL(name string, arg sqlForm) sqlForm {
	if arg == nil {
		return nil
	}
	return func(cols map[string]sqlColumnRef, d dbdialect.Dialect) (sqlNumber, bool) {
		n, ok := arg(cols, d)
		if !ok {
			return n, false
		}
		span := n.span
		if name != "ABS" {
			// A whole number, and 1 or -1 for a value next to zero.
			span = numberSpan{high: max(span.high, 0), low: max(span.low, 0)}
		}
		return sqlNumber{expr: name + "(" + n.expr + ")", span: span}, true
	}
}
