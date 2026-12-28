package engine

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// textExpression is a parsed add_column expression:
//
//	or       = and { "or" and }
//	and      = not { "and" not }
//	not      = "not" not | compare
//	compare  = sum [ ( "=" | "==" | "!=" | "<>" | "<" | "<=" | ">" | ">=" ) sum ]
//	sum      = product { ( "+" | "-" ) product }
//	product  = unary { ( "*" | "/" | "%" ) unary }
//	unary    = "-" unary | primary
//	primary  = number | string | "true" | "false" | "null" | column
//	         | function "(" [ or { "," or } ] ")" | "(" or ")"
//
// A value that cannot take part (null, text in arithmetic, a division by
// zero) makes the result null, never text. "+" joins text when either side
// is text by its form: a quoted string, or a function that returns text.
type textExpression struct {
	eval    func(common.DataRow) any
	columns []string    // the columns it reads, each once
	sql     sqlForm     // nil when it cannot be a number that the database computes
	str     sqlTextForm // the same for a text
}

// parseTextExpression parses expr against the columns the rows have. It
// refuses what is not an expression, including a word that is not a column,
// because add_column takes those as text: see addColumnText.
func parseTextExpression(expr string, columns []string) (*textExpression, error) {
	p := &expressionParser{src: expr, known: slices.Clone(columns)}
	// The longest name first, so "unit-price" is not read as "unit" minus.
	slices.SortFunc(p.known, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	n, err := p.or()
	if err != nil {
		return nil, err
	}
	if p.space(); p.pos < len(p.src) {
		return nil, p.unexpected()
	}
	if !p.computes && (len(p.columns) == 0 || !p.structured) {
		return nil, errors.New("not a computation")
	}
	return &textExpression{eval: n.eval, columns: p.columns, sql: n.sql, str: n.str}, nil
}

// expressionNode is one parsed part. text says it is text by its form.
type expressionNode struct {
	eval func(common.DataRow) any
	text bool
	null bool // the literal null

	constant bool // eval reads no row

	// Its SQL, for a part that is a number, a text, and true or false. All
	// are nil when only the engine can evaluate it.
	sql  sqlForm
	str  sqlTextForm
	cond sqlCondition
}

// maxExpressionDepth bounds nesting, and with it the parser's recursion.
const maxExpressionDepth = 200

type expressionParser struct {
	src     string
	pos     int
	depth   int
	known   []string
	columns []string

	computes   bool // an arithmetic operator other than "+"
	structured bool // anything else a plain word or a "+" chain does not have
}

func (p *expressionParser) unexpected() error {
	return fmt.Errorf("unexpected %q at position %d", p.src[p.pos:], p.pos+1)
}

func (p *expressionParser) space() {
	p.pos = len(p.src) - len(strings.TrimLeftFunc(p.src[p.pos:], unicode.IsSpace))
}

// take consumes the first of the operators that comes next. Longer ones go
// before their prefixes.
func (p *expressionParser) take(operators ...string) string {
	p.space()
	for _, op := range operators {
		if strings.HasPrefix(p.src[p.pos:], op) {
			p.pos += len(op)
			return op
		}
	}
	return ""
}

// takeWord consumes a keyword that stands on its own and is not a column.
func (p *expressionParser) takeWord(word string) bool {
	p.space()
	rest := p.src[p.pos:]
	if len(rest) < len(word) || !strings.EqualFold(rest[:len(word)], word) || !endsWord(rest[len(word):]) || slices.Contains(p.known, rest[:len(word)]) {
		return false
	}
	// "not-started" is a word, not a negation.
	if strings.HasPrefix(rest[len(word):], "-") {
		return false
	}
	p.pos += len(word)
	return true
}

func isNameRune(r rune) bool {
	return r == '_' || r == '.' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func endsWord(rest string) bool {
	r, _ := utf8.DecodeRuneInString(rest)
	return rest == "" || !isNameRune(r)
}

func (p *expressionParser) or() (expressionNode, error) {
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > maxExpressionDepth {
		return expressionNode{}, errors.New("the expression is nested too deeply")
	}
	return p.logic("or", true, func() (expressionNode, error) {
		return p.logic("and", false, p.not)
	})
}

// logic parses a chain of one logical operator. decides is the value that
// settles it: true for or, false for and. A null leaves it null unless
// another value settles it, as in SQL.
func (p *expressionParser) logic(word string, decides bool, next func() (expressionNode, error)) (expressionNode, error) {
	left, err := next()
	if err != nil {
		return left, err
	}
	for p.takeWord(word) {
		p.structured = true
		right, err := next()
		if err != nil {
			return right, err
		}
		l, r := left.eval, right.eval
		left = expressionNode{cond: logicSQL(word, left.cond, right.cond), eval: func(row common.DataRow) any {
			lv, lok := truth(l(row))
			if lok && lv == decides {
				return decides
			}
			rv, rok := truth(r(row))
			switch {
			case rok && rv == decides:
				return decides
			case !lok || !rok:
				return nil
			}
			return !decides
		}}
	}
	return left, nil
}

func (p *expressionParser) not() (expressionNode, error) {
	negate := false
	for p.takeWord("not") {
		p.structured = true
		negate = !negate
	}
	n, err := p.compare()
	if err != nil || !negate {
		return n, err
	}
	return expressionNode{cond: notSQL(n.cond), eval: func(row common.DataRow) any {
		if v, ok := truth(n.eval(row)); ok {
			return !v
		}
		return nil
	}}, nil
}

func (p *expressionParser) compare() (expressionNode, error) {
	left, err := p.sum()
	if err != nil {
		return left, err
	}
	op := p.take("==", "=", "!=", "<>", "<=", ">=", "<", ">")
	if op == "" {
		return left, nil
	}
	p.structured = true
	right, err := p.sum()
	if err != nil {
		return right, err
	}
	var holds func(order int) bool
	switch op {
	case "=", "==":
		holds = func(order int) bool { return order == 0 }
	case "!=", "<>":
		holds = func(order int) bool { return order != 0 }
	case "<":
		holds = func(order int) bool { return order < 0 }
	case "<=":
		holds = func(order int) bool { return order <= 0 }
	case ">":
		holds = func(order int) bool { return order > 0 }
	default:
		holds = func(order int) bool { return order >= 0 }
	}
	l, r := left.eval, right.eval
	if left.null || right.null {
		// "x = null" asks whether x is null. No other operator can.
		if op[0] == '<' && op != "<>" || op[0] == '>' {
			return left, fmt.Errorf("null cannot be compared with %s", op)
		}
		return expressionNode{cond: isNullSQL(op, left, right), eval: func(row common.DataRow) any {
			if (l(row) == nil) == (r(row) == nil) {
				return holds(0)
			}
			return holds(1)
		}}, nil
	}
	return expressionNode{cond: compareSQL(op, left, right), eval: func(row common.DataRow) any {
		lv, rv := l(row), r(row)
		if lv == nil || rv == nil {
			return nil
		}
		return holds(compareExpressionValues(lv, rv))
	}}, nil
}

func (p *expressionParser) sum() (expressionNode, error) {
	left, err := p.product()
	if err != nil {
		return left, err
	}
	for {
		op := p.take("+", "-")
		if op == "" {
			return left, nil
		}
		right, err := p.product()
		if err != nil {
			return right, err
		}
		if op == "+" && (left.text || right.text) {
			left = joinText(left, right)
			continue
		}
		if op == "-" {
			p.computes = true
		}
		if left, err = arithmetic(op, left, right); err != nil {
			return left, err
		}
	}
}

func (p *expressionParser) product() (expressionNode, error) {
	left, err := p.unary()
	if err != nil {
		return left, err
	}
	for {
		op := p.take("*", "/", "%")
		if op == "" {
			return left, nil
		}
		p.computes = true
		right, err := p.unary()
		if err != nil {
			return right, err
		}
		if left, err = arithmetic(op, left, right); err != nil {
			return left, err
		}
	}
}

func (p *expressionParser) unary() (expressionNode, error) {
	negate := false
	for p.take("-") != "" {
		p.structured = true
		negate = !negate
	}
	n, err := p.primary()
	if err != nil || !negate {
		return n, err
	}
	return arithmetic("-", literalNode(0.0), n)
}

func (p *expressionParser) primary() (expressionNode, error) {
	p.space()
	rest := p.src[p.pos:]
	if rest == "" {
		return expressionNode{}, errors.New("the expression ends too early")
	}
	switch rest[0] {
	case '(':
		p.pos++
		p.structured = true
		n, err := p.or()
		if err != nil {
			return n, err
		}
		if p.take(")") == "" {
			return n, errors.New("a parenthesis is not closed")
		}
		return n, nil
	case '\'', '"':
		end := strings.IndexByte(rest[1:], rest[0])
		if end < 0 {
			return expressionNode{}, errors.New("a quoted string is not closed")
		}
		p.pos += end + 2
		if strings.Contains(rest[1:end+1], "+") {
			p.structured = true // a plain "+" chain cannot hold it: see addColumnText
		}
		return literalNode(rest[1 : end+1]), nil
	}
	word := rest[:len(rest)-len(strings.TrimLeftFunc(rest, isNameRune))]
	if fn, known := expressionFunctions[strings.ToLower(word)]; known && strings.HasPrefix(strings.TrimLeftFunc(rest[len(word):], unicode.IsSpace), "(") {
		return p.call(word, fn)
	}
	for _, name := range p.known {
		if name != "" && strings.HasPrefix(rest, name) && endsWord(rest[len(name):]) {
			p.pos += len(name)
			if !slices.Contains(p.columns, name) {
				p.columns = append(p.columns, name)
			}
			return expressionNode{eval: func(row common.DataRow) any { return row[name] }, sql: columnSQL(name), str: columnTextSQL(name)}, nil
		}
	}
	for keyword, value := range map[string]any{"true": true, "false": false, "null": nil} {
		if p.takeWord(keyword) {
			return literalNode(value), nil
		}
	}
	return p.number(rest)
}

func (p *expressionParser) number(rest string) (expressionNode, error) {
	end := 0
	for end < len(rest) {
		c := rest[end]
		exponentSign := (c == '-' || c == '+') && end > 0 && (rest[end-1] == 'e' || rest[end-1] == 'E')
		if c != '.' && (c < '0' || c > '9') && (end == 0 || c != 'e' && c != 'E') && !exponentSign {
			break
		}
		end++
	}
	f, err := strconv.ParseFloat(rest[:end], 64)
	if err != nil || !endsWord(rest[end:]) {
		return expressionNode{}, p.unexpected()
	}
	p.pos += end
	return literalNode(f), nil
}

func literalNode(v any) expressionNode {
	_, text := v.(string)
	return expressionNode{eval: func(common.DataRow) any { return v }, text: text, null: v == nil, constant: true, sql: literalSQL(v), str: literalTextSQL(v), cond: truthSQL(v)}
}

// arithmetic builds the node of one operator. Its result is null when an
// operand is not a number or the result is not finite.
func arithmetic(op string, left, right expressionNode) (expressionNode, error) {
	if left.text || right.text {
		return left, fmt.Errorf("%s needs numbers, not text", op)
	}
	var apply func(a, b float64) float64
	switch op {
	case "+":
		apply = func(a, b float64) float64 { return a + b }
	case "-":
		apply = func(a, b float64) float64 { return a - b }
	case "*":
		apply = func(a, b float64) float64 { return a * b }
	case "/":
		apply = func(a, b float64) float64 { return a / b }
	default:
		apply = func(a, b float64) float64 { return math.Mod(a, b) + 0 } // and not -0, for -4 % 2
	}
	l, r := left.eval, right.eval
	return expressionNode{constant: left.constant && right.constant, sql: arithmeticSQL(op, left.sql, right.sql), eval: func(row common.DataRow) any {
		a, aok := toFloat(l(row))
		b, bok := toFloat(r(row))
		if !aok || !bok {
			return nil
		}
		return finite(apply(a, b))
	}}, nil
}

// finite returns f, or null for an infinity or NaN, which no destination
// stores as a number.
func finite(f float64) any {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return nil
	}
	return f
}

func joinText(parts ...expressionNode) expressionNode {
	return expressionNode{text: true, str: joinTextSQL(parts), eval: func(row common.DataRow) any {
		var b strings.Builder
		for _, part := range parts {
			v := part.eval(row)
			if v == nil {
				return nil
			}
			fmt.Fprint(&b, v)
		}
		return b.String()
	}}
}

// truth reads a condition: a boolean, or its spelling as text. ok is false
// for null and for anything else.
func truth(v any) (value, ok bool) {
	switch v := v.(type) {
	case bool:
		return v, true
	case string:
		switch strings.ToLower(v) {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	}
	return false, false
}

// compareExpressionValues orders two values: as numbers when both are, as
// filter_rows does, and otherwise as the sort transform does.
func compareExpressionValues(a, b any) int {
	af, aok := toFloat(a)
	bf, bok := toFloat(b)
	if aok && bok {
		return cmp.Compare(af, bf)
	}
	return compareAggValues(a, b)
}

// expressionFunction is a function of add_column expressions. most is -1 for
// any number of arguments.
type expressionFunction struct {
	least, most int
	text        bool // it returns text
	yields      int  // it may return its arguments from this one on, counted from 1
	build       func(args []func(common.DataRow) any) func(common.DataRow) any

	// Its SQL, as in expressionNode. choice is for one that gives one of
	// several values, as it is, whether numbers or text.
	sql    func(args []expressionNode) sqlForm
	str    func(args []expressionNode) sqlTextForm
	choice func(args []expressionNode) sqlChoice
}

// ofNumber and ofText build functions of one value, null for null.
func ofNumber(f func(float64) float64, sqlName string) expressionFunction {
	return expressionFunction{least: 1, most: 1, sql: numberFunctionSQL(sqlName), build: func(args []func(common.DataRow) any) func(common.DataRow) any {
		return func(row common.DataRow) any {
			if x, ok := toFloat(args[0](row)); ok {
				return finite(f(x))
			}
			return nil
		}
	}}
}

func ofText(returnsText bool, f func(string) any) expressionFunction {
	return expressionFunction{least: 1, most: 1, text: returnsText, build: func(args []func(common.DataRow) any) func(common.DataRow) any {
		return func(row common.DataRow) any {
			v := args[0](row)
			if v == nil {
				return nil
			}
			return f(fmt.Sprint(v))
		}
	}}
}

var trimFunction = func() expressionFunction {
	fn := ofText(true, func(s string) any { return strings.TrimSpace(s) })
	fn.str = trimTextSQL
	return fn
}()

var lengthFunction = func() expressionFunction {
	fn := ofText(false, func(s string) any { return utf8.RuneCountInString(s) })
	fn.sql, fn.str = lengthSQL, lengthTextSQL
	return fn
}()

var expressionFunctions = map[string]expressionFunction{
	"abs":    ofNumber(math.Abs, "ABS"),
	"ceil":   ofNumber(math.Ceil, "CEIL"),
	"floor":  ofNumber(math.Floor, "FLOOR"),
	"upper":  ofText(true, func(s string) any { return strings.ToUpper(s) }),
	"lower":  ofText(true, func(s string) any { return strings.ToLower(s) }),
	"trim":   trimFunction,
	"length": lengthFunction,
	"round": {least: 1, most: 2, sql: roundSQL, build: func(args []func(common.DataRow) any) func(common.DataRow) any {
		return func(row common.DataRow) any {
			x, ok := toFloat(args[0](row))
			if !ok {
				return nil
			}
			places := 0
			if len(args) == 2 {
				if places, ok = roundingPlaces(args[1](row)); !ok {
					return nil
				}
			}
			return finite(roundTo(x, places))
		}
	}},
	"coalesce": {least: 1, most: -1, yields: 1, choice: coalesceSQL, build: func(args []func(common.DataRow) any) func(common.DataRow) any {
		return func(row common.DataRow) any {
			for _, arg := range args {
				if v := arg(row); v != nil {
					return v
				}
			}
			return nil
		}
	}},
	"concat": {least: 1, most: -1, text: true, str: joinTextSQL, build: func(args []func(common.DataRow) any) func(common.DataRow) any {
		parts := make([]expressionNode, len(args))
		for i, arg := range args {
			parts[i].eval = arg
		}
		return joinText(parts...).eval
	}},
	"if": {least: 2, most: 3, yields: 2, choice: ifSQL, build: func(args []func(common.DataRow) any) func(common.DataRow) any {
		return func(row common.DataRow) any {
			if yes, _ := truth(args[0](row)); yes {
				return args[1](row)
			}
			if len(args) == 3 {
				return args[2](row)
			}
			return nil
		}
	}},
}

// roundingPlaces reads the second argument of round. ok is false for one that
// makes the result null.
func roundingPlaces(v any) (places int, ok bool) {
	f, ok := toFloat(v)
	return int(f), ok && f == math.Trunc(f) && math.Abs(f) <= 15
}

// roundTo rounds half away from zero, as SQL does. It rounds the decimal
// form of x, so 1.005 to two places is 1.01 and not the 1 that its binary
// value, slightly below, would give.
func roundTo(x float64, places int) float64 {
	if places >= 0 && math.Abs(x) >= wholeFrom(places) {
		return x
	}
	shifted, err := strconv.ParseFloat(shiftDecimal(x, places), 64)
	if err != nil {
		return x
	}
	f, err := strconv.ParseFloat(shiftDecimal(math.Round(shifted), -places), 64)
	if err != nil {
		return x
	}
	return f + 0 // and not -0, for -0.3
}

// wholeFrom is the size from which on a double has no digits after that many
// places.
func wholeFrom(places int) float64 { return (1 << doubleDigits) / math.Pow10(places) }

// shiftDecimal writes x with its decimal exponent moved by places.
func shiftDecimal(x float64, places int) string {
	mantissa, exponent, _ := strings.Cut(strconv.FormatFloat(x, 'e', -1, 64), "e")
	e, _ := strconv.Atoi(exponent)
	return mantissa + "e" + strconv.Itoa(e+places)
}

func (p *expressionParser) call(name string, fn expressionFunction) (expressionNode, error) {
	p.pos += len(name)
	p.take("(")
	p.structured = true
	var args []func(common.DataRow) any
	var nodes []expressionNode
	text := fn.text
	if p.take(")") == "" {
		for {
			arg, err := p.or()
			if err != nil {
				return arg, err
			}
			args = append(args, arg.eval)
			nodes = append(nodes, arg)
			// A function that may return this argument returns text when the
			// argument is text, so "+" next to the call joins.
			if fn.yields > 0 && len(args) >= fn.yields && arg.text {
				text = true
			}
			if p.take(",") != "" {
				continue
			}
			if p.take(")") == "" {
				return arg, fmt.Errorf("%s( is not closed", name)
			}
			break
		}
	}
	if len(args) < fn.least || fn.most >= 0 && len(args) > fn.most {
		return expressionNode{}, fmt.Errorf("%s does not take %d arguments", name, len(args))
	}
	node := expressionNode{eval: fn.build(args), text: text}
	if fn.sql != nil {
		node.sql = fn.sql(nodes)
	}
	if fn.str != nil {
		node.str = fn.str(nodes)
	}
	if fn.choice != nil {
		choice := fn.choice(nodes)
		node.sql, node.str = choice.number(), choice.text()
	}
	return node, nil
}
