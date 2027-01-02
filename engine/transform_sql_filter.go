package engine

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// sqlColumnRef is how the prefix compiler describes one visible column to the
// filter compiler: the identifier to emit in SQL, and what kind of comparison
// it supports. The two can differ in name, because a rename earlier in the
// prefix changes what the condition calls a column without changing what the
// subquery exposes.
type sqlColumnRef struct {
	Ident string
	Kind  sqlColumnKind

	Computed *sqlNumber // what a column is that this prefix computes
}

// compileFilterToSQL renders a filter condition as a SQL boolean expression
// that evaluates exactly as the Go matcher does, or reports that it cannot.
//
// "Exactly as the Go matcher does" is the whole specification, and it is not
// the same as "correctly". The Go matcher compares the fmt.Sprintf("%v")
// rendering of a value, treats a missing value as the literal string
// "<nil>", and compares numerically only when both sides parse as float64.
// Reproducing that means deliberately importing its quirks:
//
//   - Numeric comparison casts to double precision, so a bigint beyond 2^53
//     loses the same precision it loses going through Go's ParseFloat. Casting
//     to numeric would be more accurate and would therefore disagree.
//   - Text comparison uses the C collation, because Go compares bytes and the
//     database's default collation does not.
//   - Go compares a NULL as the text "<nil>" against the target, so the outcome
//     for a NULL row is a constant, computed here at compile time.
//
// Where the two cannot be shown to agree, ok is false and the filter runs in
// the engine.
func compileFilterToSQL(cond string, cols map[string]sqlColumnRef, d dbdialect.Dialect) (string, bool) {
	pc, err := parseCondition(cond)
	if err != nil {
		return "", false
	}
	ref, known := cols[pc.Column]
	if !known || ref.Kind == kindUnclassified {
		return "", false
	}
	// The emitted identifier is the SOURCE column, not the name the condition
	// uses. A rule can rename a column earlier in the prefix, and SQL cannot
	// refer to a SELECT alias from the WHERE of the same query level -- the
	// filter has to name what the subquery actually exposes.
	col, kind := ref.Ident, ref.Kind

	// What the Go matcher decides for a row whose value is absent or NULL. It
	// depends only on the target, so it is known now.
	nullOutcome, ok := goOutcomeForNil(pc)
	if !ok {
		return "", false
	}
	var live string
	switch pc.Op {
	case "in":
		// Set membership compares rendered text. Reproducible, but the
		// rendering of a numeric column has to match %v exactly for every
		// member; not yet demonstrated, so it waits for its own comparison.
		return "", false

	case "=", "==", "!=":
		// String equality on the rendered value.
		op := "="
		if pc.Op == "!=" {
			op = "<>"
		}
		n, err := strconv.ParseInt(pc.Target, 10, 64)
		switch {
		case kind == kindInteger && err == nil && strconv.FormatInt(n, 10) == pc.Target:
			// Only this number has this text, and a comparison of the column
			// itself can use its index. No number has the text "007".
			live = fmt.Sprintf("%s %s %d", col, op, n)
		case kind.numeric():
			live = fmt.Sprintf("%s %s %s", d.CastToText(col), op, d.QuoteLiteral(pc.Target))
		case op == "=":
			live = textIsSQL(col, pc.Target, d)
		default:
			live = fmt.Sprintf("%s %s %s", d.ByteOrderedText(col), op, d.QuoteLiteral(pc.Target))
		}

	case ">", "<", ">=", "<=":
		targetNum, targetIsNum := parseGoFloat(pc.Target)
		switch {
		case math.IsNaN(targetNum) || math.IsInf(targetNum, 0):
			return "", false // Go reads "NaN" and "Inf" as numbers, and SQL as columns
		case kind == kindInteger && targetIsNum && targetNum == math.Trunc(targetNum) && math.Abs(targetNum) < maxExactInt:
			// As below: rounding a column this far from 2^53 or past it does
			// not move it to the other side of the target. Without the cast,
			// the column's index can be used.
			live = fmt.Sprintf("%s %s %d", col, pc.Op, int64(targetNum))
		case kind.numeric() && targetIsNum:
			// Both sides parse, so Go compares numerically -- through
			// float64, which the cast reproduces.
			live = fmt.Sprintf("%s %s %s",
				d.CastToFloat(col), pc.Op, strconv.FormatFloat(targetNum, 'g', -1, 64))
		case kind == kindText && !targetIsNum:
			// Neither side can parse, so Go compares bytes.
			live = fmt.Sprintf("%s %s %s", d.ByteOrderedText(col), pc.Op, d.QuoteLiteral(pc.Target))
		default:
			// A text column against a numeric-looking target is the case that
			// cannot be compiled: Go decides per row, comparing numerically
			// for values that happen to parse and byte-wise for the rest, so
			// '9' and '10' order differently depending on the row's content.
			return "", false
		}

	default:
		return "", false
	}

	if nullOutcome {
		return fmt.Sprintf("(%s IS NULL OR %s)", col, live), true
	}
	// A NULL makes live NULL, and a WHERE takes that for false. Saying so with
	// a CASE would hide the comparison from the database's planner.
	return live, true
}

// textIsSQL compares text by its bytes. Text with the same bytes is equal in
// every collation, so asking that first changes nothing, and lets the database
// use an index, which is in the column's collation.
func textIsSQL(col, text string, d dbdialect.Dialect) string {
	literal := d.QuoteLiteral(text)
	plain := col + " = " + literal
	if bytes := d.ByteOrderedText(col); bytes != col {
		return fmt.Sprintf("(%s AND %s = %s)", plain, bytes, literal)
	}
	return plain
}

// nilRendering is the text a null has where a rule looks at text.
const nilRendering = "<nil>"

// goOutcomeForNil computes what the Go matcher returns for a row whose value
// is absent, where it renders as the string "<nil>" and is compared like any
// other value. ok is false for a form this compiler does not handle.
func goOutcomeForNil(pc parsedCondition) (bool, bool) {
	switch pc.Op {
	case "=", "==":
		return nilRendering == pc.Target, true
	case "!=":
		return nilRendering != pc.Target, true
	case ">", "<", ">=", "<=":
		cmp := strings.Compare(nilRendering, pc.Target)
		if lf, lok := parseGoFloat(nilRendering); lok {
			if rf, rok := parseGoFloat(pc.Target); rok {
				switch {
				case lf < rf:
					cmp = -1
				case lf > rf:
					cmp = 1
				default:
					cmp = 0
				}
			}
		}
		switch pc.Op {
		case ">":
			return cmp > 0, true
		case "<":
			return cmp < 0, true
		case ">=":
			return cmp >= 0, true
		case "<=":
			return cmp <= 0, true
		}
	}
	return false, false
}

// parseGoFloat mirrors the matcher's strconv.ParseFloat check, so both
// backends agree about which values count as numbers.
func parseGoFloat(s string) (float64, bool) {
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil
}
