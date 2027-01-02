package engine

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

// compileNativePredicateToSQL accepts only predicate forms whose SQL WHERE
// behavior is equivalent to the native evaluator. In particular, `not` is
// refused because SQL NULL semantics differ from native false-on-null logic.
func compileNativePredicateToSQL(expr map[string]any, cols map[string]sqlColumnRef, d dbdialect.Dialect) (string, bool) {
	op, ok := expr["op"].(string)
	if !ok {
		return "", false
	}
	switch op {
	case "and", "or":
		rawArgs, ok := expr["args"].([]any)
		if !ok || len(rawArgs) == 0 {
			return "", false
		}
		parts := make([]string, 0, len(rawArgs))
		for _, raw := range rawArgs {
			child, ok := raw.(map[string]any)
			if !ok {
				return "", false
			}
			part, ok := compileNativePredicateToSQL(child, cols, d)
			if !ok {
				return "", false
			}
			parts = append(parts, "("+part+")")
		}
		return strings.Join(parts, " "+strings.ToUpper(op)+" "), true
	case "is_null":
		arg, ok := expr["arg"].(map[string]any)
		if !ok {
			return "", false
		}
		col, ok := nativeColumnRef(arg, cols)
		if !ok {
			return "", false
		}
		return col.Ident + " IS NULL", true
	case "eq", "neq", "lt", "lte", "gt", "gte":
		left, lok := expr["left"].(map[string]any)
		right, rok := expr["right"].(map[string]any)
		if !lok || !rok {
			return "", false
		}
		ref, ok := nativeColumnRef(left, cols)
		if !ok {
			// A literal can come first: 5 < x is x > 5.
			left, right, op = right, left, mirrored(op)
			if ref, ok = nativeColumnRef(left, cols); !ok {
				return "", false
			}
		}
		if right["op"] != "literal" {
			return "", false
		}
		return nativeComparisonSQL(op, ref, right["value"], d)
	default:
		return "", false
	}
}

// mirrored is the operator that says the same with its sides swapped.
func mirrored(op string) string {
	if swapped, ok := map[string]string{"lt": "gt", "lte": "gte", "gt": "lt", "gte": "lte"}[op]; ok {
		return swapped
	}
	return op
}

func nativeColumnRef(expr map[string]any, cols map[string]sqlColumnRef) (sqlColumnRef, bool) {
	if expr["op"] != "column" {
		return sqlColumnRef{}, false
	}
	path, ok := expr["path"].([]any)
	if !ok || len(path) != 1 {
		return sqlColumnRef{}, false
	}
	name, ok := path[0].(string)
	if !ok {
		return sqlColumnRef{}, false
	}
	ref, ok := cols[name]
	return ref, ok && ref.Kind != kindUnclassified
}

func nativeComparisonSQL(op string, ref sqlColumnRef, value any, d dbdialect.Dialect) (string, bool) {
	operator := map[string]string{"eq": "=", "neq": "<>", "lt": "<", "lte": "<=", "gt": ">", "gte": ">="}[op]
	if ref.Kind.numeric() {
		f, ok := common.Float64(value)
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
			return "", false
		}
		if n, ok := wholeNumber(value, f); ok && ref.Kind == kindInteger {
			return fmt.Sprintf("%s %s %d", ref.Ident, operator, n), true
		}
		if math.Abs(f) >= maxExactInt {
			return "", false // the engine tells numbers apart that are one double
		}
		return fmt.Sprintf("%s %s %s", d.CastToFloat(ref.Ident), operator, strconv.FormatFloat(f, 'g', -1, 64)), true
	}
	if ref.Kind == kindText {
		text, ok := value.(string)
		if !ok {
			return "", false
		}
		if _, numeric := parseGoFloat(text); numeric {
			return "", false
		}
		if op == "eq" {
			return textIsSQL(ref.Ident, text, d), true
		}
		return fmt.Sprintf("%s %s %s", d.ByteOrderedText(ref.Ident), operator, d.QuoteLiteral(text)), true
	}
	return "", false
}

// wholeNumber is the int64 that v is, which is f as a float64.
func wholeNumber(v any, f float64) (int64, bool) {
	if math.Abs(f) < maxExactInt {
		return int64(f), f == math.Trunc(f)
	}
	exact := exactNumber(v)
	if !exact.IsInt() || !exact.Num().IsInt64() {
		return 0, false
	}
	return exact.Num().Int64(), true
}
