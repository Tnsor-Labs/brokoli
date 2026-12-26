package engine

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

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
	own  bool // it can be a column's own value, which the engine passes on in its own type
	nan  bool // it can be NaN
}

// Every number that compiles is well inside these two.
const aboveAll, belowAll = "1e305", "-1e305"

// value is n as an operand of arithmetic. PostgreSQL's numeric can be NaN,
// which it sorts above every number. The engine gives null for it.
func (n sqlNumber) value() string {
	if !n.nan {
		return n.expr
	}
	return "CASE WHEN " + n.expr + " < " + aboveAll + " THEN " + n.expr + " END"
}

// ordered is n as one side of a comparison, where the engine has a NaN below
// every number.
func (n sqlNumber) ordered() string {
	if !n.nan {
		return n.expr
	}
	return "CASE WHEN " + n.expr + " < " + aboveAll + " THEN " + n.expr + " WHEN " + n.expr + " IS NOT NULL THEN " + belowAll + " END"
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
func compileTextExpression(expr string, names []string, s sqlScope) (sqlColumnRef, bool) {
	parsed, err := parseTextExpression(expr, names)
	if err != nil || parsed.sql == nil {
		return sqlColumnRef{}, false
	}
	n, ok := parsed.sql(s)
	if !ok || len(n.expr) > maxCompiledExpression {
		return sqlColumnRef{}, false
	}
	ref := sqlColumnRef{Ident: n.expr, Kind: kindDouble, Computed: &n}
	if n.own {
		// The engine has the value in the column's own type here, which a
		// filter or an aggregate could tell from a double.
		ref.Kind = kindUnclassified
	}
	return ref, true
}

// sqlScope is what an expression is rendered against.
type sqlScope struct {
	dbdialect.Dialect
	cols map[string]sqlColumnRef
	// require takes a query that must answer true on the connection.
	require func(query string)
}

type sqlForm func(s sqlScope) (sqlNumber, bool)

func columnSQL(name string) sqlForm {
	return func(s sqlScope) (sqlNumber, bool) {
		ref := s.cols[name]
		if ref.Computed != nil {
			n := *ref.Computed
			n.expr = ref.Ident
			return n, true
		}
		span, ok := spanOf(ref.Kind)
		if !ok {
			return sqlNumber{}, false
		}
		return sqlNumber{expr: s.CastToFloat(ref.Ident), span: span, own: true, nan: ref.Kind == kindDecimal}, true
	}
}

func literalSQL(v any) sqlForm {
	f, ok := v.(float64)
	if !ok {
		return nil
	}
	return func(s sqlScope) (sqlNumber, bool) {
		_, exponent := math.Frexp(f)
		span := numberSpan{high: exponent, low: exponent - doubleDigits}
		return sqlNumber{expr: s.CastToFloat(strconv.FormatFloat(f, 'g', -1, 64)), span: span}, span.fits()
	}
}

// arithmeticSQL is the SQL of one operator, or nil for one that has none.
func arithmeticSQL(op string, left, right sqlForm) sqlForm {
	if left == nil || right == nil || op == "%" {
		return nil
	}
	return func(s sqlScope) (sqlNumber, bool) {
		l, ok := left(s)
		if !ok {
			return l, false
		}
		r, ok := right(s)
		if !ok {
			return r, false
		}
		var span numberSpan
		divisor := r.value()
		switch op {
		case "*":
			span = numberSpan{high: l.span.high + r.span.high, low: l.span.low + r.span.low}
		case "/":
			// The engine gives null for a division by zero, the database fails.
			divisor = "NULLIF(" + divisor + ", 0)"
			span = numberSpan{high: l.span.high - r.span.low, low: l.span.low - r.span.high - doubleDigits}
		default:
			span = numberSpan{high: max(l.span.high, r.span.high) + 1, low: min(l.span.low, r.span.low)}
		}
		return sqlNumber{expr: "(" + l.value() + " " + op + " " + divisor + ")", span: span},
			span.fits() && len(l.expr)+len(r.expr) <= maxCompiledExpression
	}
}

// numberFunctionSQL is the SQL of ABS, CEIL and FLOOR. All three give a double
// exactly: there is no rounding to agree on.
func numberFunctionSQL(name string) func(args []expressionNode) sqlForm {
	return func(args []expressionNode) sqlForm {
		if len(args) != 1 || args[0].sql == nil {
			return nil
		}
		return func(s sqlScope) (sqlNumber, bool) {
			n, ok := args[0].sql(s)
			if !ok {
				return n, false
			}
			span := n.span
			if name != "ABS" {
				// A whole number, and 1 or -1 for a value next to zero.
				span = numberSpan{high: max(span.high, 0), low: max(span.low, 0)}
			}
			return sqlNumber{expr: name + "(" + n.value() + ")", span: span}, true
		}
	}
}

// roundSQL does what roundTo does: it moves the point of the number's decimal
// form, rounds the double that this is, and moves the point back. ROUND of a
// double will not do, since PostgreSQL makes 2 of 2.5.
//
// Negative places are left to the engine. They would need the decimal form of
// a number beyond 2^53, and there PostgreSQL and Go can write another one.
func roundSQL(args []expressionNode) sqlForm {
	places := 0
	if len(args) == 2 {
		if !args[1].constant {
			return nil
		}
		n, ok := roundingPlaces(args[1].eval(nil))
		if !ok || n < 0 {
			return nil
		}
		places = n
	}
	number := args[0].sql
	if number == nil {
		return nil
	}
	shift := int(math.Ceil(float64(places) * math.Log2(10))) // 10^places is at most 2^shift
	return func(s sqlScope) (sqlNumber, bool) {
		decimals, ok := s.Dialect.(dbdialect.DoubleDecimals)
		if !ok {
			return sqlNumber{}, false
		}
		n, ok := number(s)
		if !ok || n.span.high+shift > maxSpan || len(n.expr) > maxCompiledExpression {
			return n, false
		}
		s.require(decimals.KeepsDoublesSQL())
		x := n.value()
		moved := x
		if places > 0 {
			moved = s.CastToFloat(fmt.Sprintf("%s * 1e%d", decimals.DoubleToDecimal(x), places))
		}
		rounded := s.CastToFloat(fmt.Sprintf("ROUND(%s) * 1e-%d", decimals.DoubleToDecimal(moved), places))
		whole := strconv.FormatFloat(wholeFrom(places), 'g', -1, 64)
		return sqlNumber{
			expr: "CASE WHEN ABS(" + x + ") >= " + whole + " THEN " + x + " ELSE " + rounded + " END",
			span: numberSpan{high: max(n.span.high, 0) + 1, low: -shift - doubleDigits},
		}, true
	}
}

// ifSQL and coalesceSQL give one of several numbers, each as it is.
func ifSQL(args []expressionNode) sqlForm {
	if len(args) < 2 || args[0].cond == nil {
		return nil
	}
	return oneOfSQL(args[1:], func(s sqlScope, results []string) (string, bool) {
		cond, ok := args[0].cond(s)
		if len(results) == 1 {
			results = append(results, "NULL")
		}
		return "CASE WHEN " + cond + " THEN " + results[0] + " ELSE " + results[1] + " END", ok
	})
}

func coalesceSQL(args []expressionNode) sqlForm {
	return oneOfSQL(args, func(_ sqlScope, results []string) (string, bool) {
		return "COALESCE(" + strings.Join(results, ", ") + ")", true
	})
}

func oneOfSQL(nodes []expressionNode, choose func(s sqlScope, results []string) (string, bool)) sqlForm {
	if !slices.ContainsFunc(nodes, func(n expressionNode) bool { return !n.null }) {
		return nil // null has no type of its own
	}
	return func(s sqlScope) (sqlNumber, bool) {
		var chosen sqlNumber
		var results []string
		size, first := 0, true
		for _, node := range nodes {
			if node.null {
				results = append(results, "NULL")
				continue
			}
			if node.sql == nil {
				return chosen, false
			}
			n, ok := node.sql(s)
			if !ok {
				return n, false
			}
			if first {
				chosen.span, first = n.span, false
			}
			chosen.span = numberSpan{high: max(chosen.span.high, n.span.high), low: min(chosen.span.low, n.span.low)}
			chosen.own, chosen.nan = chosen.own || n.own, chosen.nan || n.nan
			results = append(results, n.expr)
			size += len(n.expr)
		}
		var ok bool
		chosen.expr, ok = choose(s, results)
		return chosen, ok && size <= maxCompiledExpression
	}
}

// sqlCondition renders a part that is true, false or null, as SQL's own.
type sqlCondition func(s sqlScope) (string, bool)

func truthSQL(v any) sqlCondition {
	b, ok := v.(bool)
	if !ok {
		return nil
	}
	return func(sqlScope) (string, bool) {
		return strings.ToUpper(strconv.FormatBool(b)), true
	}
}

func notSQL(c sqlCondition) sqlCondition {
	if c == nil {
		return nil
	}
	return func(s sqlScope) (string, bool) {
		cond, ok := c(s)
		return "(NOT " + cond + ")", ok
	}
}

func logicSQL(word string, left, right sqlCondition) sqlCondition {
	if left == nil || right == nil {
		return nil
	}
	return func(s sqlScope) (string, bool) {
		l, ok := left(s)
		if !ok {
			return "", false
		}
		r, ok := right(s)
		return "(" + l + " " + strings.ToUpper(word) + " " + r + ")", ok && len(l)+len(r) <= maxCompiledExpression
	}
}

// compareSQL compares two numbers, which has a null result for a null.
func compareSQL(op string, left, right sqlForm) sqlCondition {
	if left == nil || right == nil {
		return nil
	}
	switch op {
	case "==":
		op = "="
	case "!=":
		op = "<>"
	}
	return func(s sqlScope) (string, bool) {
		l, ok := left(s)
		if !ok {
			return "", false
		}
		r, ok := right(s)
		return "(" + l.ordered() + " " + op + " " + r.ordered() + ")", ok && len(l.expr)+len(r.expr) <= maxCompiledExpression
	}
}

// isNullSQL is a number compared with the literal null.
func isNullSQL(op string, left, right expressionNode) sqlCondition {
	number, test := left.sql, " IS NULL)"
	if left.null {
		number = right.sql
	}
	if number == nil {
		return nil
	}
	if op == "!=" || op == "<>" {
		test = " IS NOT NULL)"
	}
	return func(s sqlScope) (string, bool) {
		n, ok := number(s)
		return "(" + n.expr + test, ok
	}
}
