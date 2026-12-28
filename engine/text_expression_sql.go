package engine

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// The SQL of an add_column expression, for a transform that runs in the
// database. It has to give what the engine gives, for every row.
//
// Both sides compute with the same double precision numbers, and one
// operation on two of them has one correctly rounded result. What differs is
// what they do beyond the range of a double: the engine makes the result
// null, and PostgreSQL and MySQL fail the statement, PostgreSQL also for a
// result too close to zero. For whole numbers and decimals of declared
// precision it is known before that no row can take an expression there, and
// one that a row could take there is not compiled. For other columns it shows
// when the statement runs, and the engine then does the work (refusedBy).
type sqlNumber struct {
	expr string
	span numberSpan
	any  bool // it can be of any size, and span says nothing
	own  bool // it can be a column's own value, which the engine passes on in its own type
	wild bool // it can be NaN or infinite

	// whole is the value as the database's own whole number, which is what the
	// engine has. It is empty for a number that the engine has as a double.
	whole string
}

// value is n as an operand of arithmetic, which gives null for NaN and for an
// infinity.
func (n sqlNumber) value(s sqlScope) string {
	if !n.wild {
		return n.expr
	}
	return "CASE WHEN " + s.doubles().FiniteSQL(n.expr) + " THEN " + n.expr + " END"
}

// divisor is n as what is divided by. Dividing by an infinity gives 0.
func (n sqlNumber) divisor(s sqlScope) string {
	if !n.wild {
		return n.expr
	}
	return "CASE WHEN " + s.doubles().NotNaNSQL(n.expr) + " THEN " + n.expr + " END"
}

// ordered is n as one side of a comparison where a side can be NaN. The engine
// has that below every number and the database above them.
func (n sqlNumber) ordered(s sqlScope) string {
	if !n.wild {
		return "(CASE WHEN " + n.expr + " IS NOT NULL THEN 1 END, " + n.expr + ")"
	}
	return "(CASE WHEN " + s.doubles().NotNaNSQL(n.expr) + " THEN 1 WHEN " + n.expr + " IS NOT NULL THEN 0 END, " + n.expr + ")"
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
// hold a number of any size.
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
	if err != nil {
		t, ok := chainSQL(expr, names, s)
		return sqlColumnRef{Ident: t, Kind: kindText}, ok && len(t) <= maxCompiledExpression
	}
	n, ok := parsed.sql.render(s)
	if !ok {
		t, ok := parsed.str.render(s)
		return sqlColumnRef{Ident: t.expr, Kind: kindText}, ok && len(t.expr) <= maxCompiledExpression
	}
	if len(n.expr) > maxCompiledExpression {
		return sqlColumnRef{}, false
	}
	if n.whole != "" {
		return sqlColumnRef{Ident: n.whole, Kind: kindInteger}, true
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

// doubles is what the database does with doubles of any size, or nil when that
// is not known.
func (s sqlScope) doubles() dbdialect.Doubles {
	d, _ := s.Dialect.(dbdialect.Doubles)
	return d
}

// canBeNaN reports whether the database's doubles can be NaN or infinite.
func (s sqlScope) canBeNaN() bool { return s.doubles() != nil && s.doubles().FiniteSQL("x") != "" }

type sqlForm func(s sqlScope) (sqlNumber, bool)

func (f sqlForm) render(s sqlScope) (sqlNumber, bool) {
	if f == nil {
		return sqlNumber{}, false
	}
	return f(s)
}

func columnSQL(name string) sqlForm {
	return func(s sqlScope) (sqlNumber, bool) {
		ref := s.cols[name]
		if ref.Computed != nil {
			n := *ref.Computed
			n.expr = ref.Ident
			return n, true
		}
		n := sqlNumber{expr: s.CastToFloat(ref.Ident), own: true}
		switch ref.Kind {
		case kindInteger:
			n.whole = ref.Ident
		case kindDecimal:
			n.wild = s.canBeNaN()
		case kindDouble, kindLargeDecimal:
			n.any, n.wild, n.own = true, s.canBeNaN(), ref.Kind != kindDouble
			return n, s.doubles() != nil
		}
		var ok bool
		n.span, ok = spanOf(ref.Kind)
		return n, ok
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
		if f == math.Trunc(f) {
			span.low = max(span.low, 0)
		}
		return sqlNumber{expr: s.CastToFloat(strconv.FormatFloat(f, 'g', -1, 64)), span: span}, span.fits()
	}
}

// arithmeticSQL is the SQL of one operator, or nil for one that has none.
func arithmeticSQL(op string, left, right sqlForm) sqlForm {
	if left == nil || right == nil {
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
		divisor := r.value(s)
		switch op {
		case "%":
			return remainderSQL(s, l, r)
		case "*":
			span = numberSpan{high: l.span.high + r.span.high, low: l.span.low + r.span.low}
		case "/":
			// The engine gives null for a division by zero, the database fails.
			divisor = "NULLIF(" + r.divisor(s) + ", 0)"
			span = numberSpan{high: l.span.high - r.span.low, low: l.span.low - r.span.high - doubleDigits}
		default:
			span = numberSpan{high: max(l.span.high, r.span.high) + 1, low: min(l.span.low, r.span.low)}
		}
		n := sqlNumber{expr: "(" + l.value(s) + " " + op + " " + divisor + ")", span: span, any: l.any || r.any}
		return n, (n.any || span.fits()) && len(l.expr)+len(r.expr) <= maxCompiledExpression
	}
}

func remainderSQL(s sqlScope, l, r sqlNumber) (sqlNumber, bool) {
	divider, ok := s.Dialect.(dbdialect.Remainders)
	if !ok {
		return sqlNumber{}, false
	}
	span := numberSpan{high: min(l.span.high, r.span.high), low: min(l.span.low, r.span.low)}
	unknown := l.any || r.any
	wholeBits := 0
	if span.low >= 0 && !unknown {
		wholeBits = max(l.span.high, r.span.high, 1)
	}
	expr, ok := divider.RemainderSQL(l.value(s), r.value(s), wholeBits)
	return sqlNumber{expr: expr, span: span, any: unknown}, ok && len(expr) <= maxCompiledExpression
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
			return sqlNumber{expr: name + "(" + n.value(s) + ")", span: span, any: n.any}, true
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
		if !ok || !n.any && n.span.high+shift > maxSpan || len(n.expr) > maxCompiledExpression {
			return n, false
		}
		s.require(decimals.KeepsDoublesSQL())
		x := n.value(s)
		moved := x
		if places > 0 {
			moved = s.CastToFloat(fmt.Sprintf("%s * 1e%d", decimals.DoubleToDecimal(x), places))
		}
		rounded := s.CastToFloat(fmt.Sprintf("ROUND(%s) * 1e-%d", decimals.DoubleToDecimal(moved), places))
		whole := strconv.FormatFloat(wholeFrom(places), 'g', -1, 64)
		return sqlNumber{
			expr: "CASE WHEN ABS(" + x + ") >= " + whole + " THEN " + x + " ELSE " + rounded + " END",
			span: numberSpan{high: max(n.span.high, 0) + 1, low: -shift - doubleDigits},
			any:  n.any,
		}, true
	}
}

// sqlChoice gives one of several values, as it is.
type sqlChoice struct {
	of     []expressionNode
	choose func(s sqlScope, results []string) (string, bool)
}

func ifSQL(args []expressionNode) sqlChoice {
	if len(args) < 2 || args[0].cond == nil {
		return sqlChoice{}
	}
	return sqlChoice{args[1:], func(s sqlScope, results []string) (string, bool) {
		cond, ok := args[0].cond(s)
		if len(results) == 1 {
			results = append(results, "NULL")
		}
		return "CASE WHEN " + cond + " THEN " + results[0] + " ELSE " + results[1] + " END", ok
	}}
}

func coalesceSQL(args []expressionNode) sqlChoice {
	return sqlChoice{args, func(_ sqlScope, results []string) (string, bool) {
		return "COALESCE(" + strings.Join(results, ", ") + ")", true
	}}
}

// render makes the SQL out of that of each value. It is for values of one type
// only: null has none of its own.
func (c sqlChoice) render(s sqlScope, value func(expressionNode) (string, bool)) (string, bool) {
	if !slices.ContainsFunc(c.of, func(n expressionNode) bool { return !n.null }) {
		return "", false
	}
	var results []string
	size := 0
	for _, node := range c.of {
		if node.null {
			results = append(results, "NULL")
			continue
		}
		expr, ok := value(node)
		if size += len(expr); !ok || size > maxCompiledExpression {
			return "", false
		}
		results = append(results, expr)
	}
	return c.choose(s, results)
}

func (c sqlChoice) number() sqlForm {
	return func(s sqlScope) (sqlNumber, bool) {
		chosen := sqlNumber{span: numberSpan{high: math.MinInt, low: math.MaxInt}}
		var ok bool
		chosen.expr, ok = c.render(s, func(node expressionNode) (string, bool) {
			n, ok := node.sql.render(s)
			chosen.span = numberSpan{high: max(chosen.span.high, n.span.high), low: min(chosen.span.low, n.span.low)}
			chosen.any, chosen.own, chosen.wild = chosen.any || n.any, chosen.own || n.own, chosen.wild || n.wild
			return n.expr, ok
		})
		return chosen, ok
	}
}

func (c sqlChoice) text() sqlTextForm {
	return func(s sqlScope) (sqlText, bool) {
		chosen := sqlText{word: true}
		var ok bool
		chosen.expr, ok = c.render(s, func(node expressionNode) (string, bool) {
			t, ok := node.str.render(s)
			chosen.word = chosen.word && t.word
			return t.expr, ok && !t.number
		})
		return chosen, ok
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

// compareSQL compares two numbers, or two texts of which one is a word. Its
// result for a null is null.
func compareSQL(op string, left, right expressionNode) sqlCondition {
	switch op {
	case "==":
		op = "="
	case "!=":
		op = "<>"
	}
	return func(s sqlScope) (string, bool) {
		l, lok := left.sql.render(s)
		r, rok := right.sql.render(s)
		if lok && rok {
			if !l.wild && !r.wild {
				return "(" + l.expr + " " + op + " " + r.expr + ")", len(l.expr)+len(r.expr) <= maxCompiledExpression
			}
			return "(" + l.ordered(s) + " " + op + " " + r.ordered(s) + ")", len(l.expr)+len(r.expr) <= maxCompiledExpression
		}
		return equalTextSQL(s, op, left, right)
	}
}

// equalTextSQL compares the bytes of two texts. The engine does so only when
// one of them cannot be read as a number: '1.0' equals '1' there. It also puts
// all numbers before all other text, so no order is compiled.
func equalTextSQL(s sqlScope, op string, left, right expressionNode) (string, bool) {
	l, lok := left.str.render(s)
	r, rok := right.str.render(s)
	if !lok || !rok || !l.word && !r.word || op != "=" && op != "<>" {
		return "", false
	}
	return "(" + s.ByteOrderedText(l.expr) + " " + op + " " + s.ByteOrderedText(r.expr) + ")", len(l.expr)+len(r.expr) <= maxCompiledExpression
}

// isNullSQL is a value compared with the literal null.
func isNullSQL(op string, left, right expressionNode) sqlCondition {
	value, test := left, " IS NULL)"
	if left.null {
		value = right
	}
	if op == "!=" || op == "<>" {
		test = " IS NOT NULL)"
	}
	return func(s sqlScope) (string, bool) {
		if n, ok := value.sql.render(s); ok {
			return "(" + n.expr + test, true
		}
		t, ok := value.str.render(s)
		return "(" + t.expr + test, ok
	}
}

// sqlText is a part of an expression that is text, or that a join makes text.
type sqlText struct {
	expr   string
	word   bool // it cannot be read as a number
	number bool // the engine has a number here
}

type sqlTextForm func(s sqlScope) (sqlText, bool)

func (f sqlTextForm) render(s sqlScope) (sqlText, bool) {
	if f == nil {
		return sqlText{}, false
	}
	return f(s)
}

func columnTextSQL(name string) sqlTextForm {
	return func(s sqlScope) (sqlText, bool) {
		ref := s.cols[name]
		switch ref.Kind {
		case kindText, kindInteger, kindDecimal:
			return sqlText{expr: s.CastToText(ref.Ident), number: ref.Kind != kindText}, true
		}
		return sqlText{}, false // a double is written in another way by each side
	}
}

func literalTextSQL(v any) sqlTextForm {
	_, number := v.(float64)
	if _, text := v.(string); !text && !number {
		return nil
	}
	text := fmt.Sprint(v)
	_, numeric := toFloat(text)
	word := !numeric && textSortKey(text).class == sortClassText
	return func(s sqlScope) (sqlText, bool) {
		literal, ok := textLiteralSQL(text, s.Dialect, s.require)
		return sqlText{expr: s.CastToText(literal), word: word, number: number}, ok
	}
}

// chainSQL is the SQL of addColumnText, which has a null as "<nil>".
func chainSQL(expr string, names []string, s sqlScope) (string, bool) {
	constant := true
	var parts []string
	if strings.Contains(expr, "+") {
		for part := range strings.SplitSeq(expr, "+") {
			part = strings.TrimSpace(part)
			form := literalTextSQL(chainedText(part))
			if slices.Contains(names, part) {
				constant, form = false, columnTextSQL(part)
			}
			t, ok := form.render(s)
			if !ok {
				return "", false
			}
			if slices.Contains(names, part) {
				t.expr = "COALESCE(" + t.expr + ", " + s.QuoteLiteral(nilRendering) + ")"
			}
			parts = append(parts, t.expr)
		}
	}
	if constant {
		t, ok := literalTextSQL(addColumnText(expr, nil)).render(s)
		return t.expr, ok
	}
	joiner, ok := s.Dialect.(dbdialect.TextJoiner)
	if !ok {
		return "", false
	}
	return joiner.JoinTextSQL(parts), true
}

func joinTextSQL(parts []expressionNode) sqlTextForm {
	return func(s sqlScope) (sqlText, bool) {
		joiner, ok := s.Dialect.(dbdialect.TextJoiner)
		if !ok {
			return sqlText{}, false
		}
		exprs := make([]string, len(parts))
		for i, part := range parts {
			t, ok := part.str.render(s)
			if !ok {
				return sqlText{}, false
			}
			exprs[i] = t.expr
		}
		return sqlText{expr: joiner.JoinTextSQL(exprs)}, true
	}
}

func trimTextSQL(args []expressionNode) sqlTextForm {
	return func(s sqlScope) (sqlText, bool) {
		trimmer, ok := s.Dialect.(dbdialect.TextTrimmer)
		if !ok || len(args) != 1 {
			return sqlText{}, false
		}
		t, ok := args[0].str.render(s)
		s.require(trimmer.ReadsCharsSQL(trimmedSpace()))
		return sqlText{expr: trimmer.TrimText(t.expr, trimmedSpace())}, ok
	}
}

// lengthSQL is the number of characters in a text, or in a number as it is
// written.
func lengthSQL(args []expressionNode) sqlForm {
	return func(s sqlScope) (sqlNumber, bool) {
		measurer, ok := s.Dialect.(dbdialect.TextMeasurer)
		if !ok || len(args) != 1 {
			return sqlNumber{}, false
		}
		t, ok := args[0].str.render(s)
		// A database that does not know its encoding counts bytes.
		s.require("SELECT " + measurer.TextLengthSQL(s.QuoteLiteral("é")) + " = 1")
		length := measurer.TextLengthSQL(t.expr)
		return sqlNumber{expr: s.CastToFloat(length), whole: length, own: true, span: numberSpan{high: 63}}, ok
	}
}

func lengthTextSQL(args []expressionNode) sqlTextForm {
	number := lengthSQL(args)
	return func(s sqlScope) (sqlText, bool) {
		n, ok := number(s)
		return sqlText{expr: s.CastToText(n.whole), number: true}, ok
	}
}
