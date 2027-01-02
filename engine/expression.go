package engine

import (
	"cmp"
	"fmt"
	"math"
	"math/big"
	"strings"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// evalExpression evaluates the versioned, JSON-compatible expression subset
// used by native project rules. Missing fields and explicit nulls evaluate to
// nil; unsupported operators fail closed rather than silently changing rows.
func evalExpression(expr map[string]any, row common.DataRow) (any, error) {
	op, ok := expr["op"].(string)
	if !ok || strings.TrimSpace(op) == "" {
		return nil, fmt.Errorf("expression requires string op")
	}
	switch op {
	case "column":
		return evalColumn(expr, row)
	case "literal":
		return expr["value"], nil
	case "case_when":
		return evalCaseWhen(expr, row)
	case "coalesce":
		return evalCoalesce(expr, row)
	case "add", "subtract", "multiply", "divide", "concat":
		return evalBinary(op, expr, row)
	}
	return nil, fmt.Errorf("unsupported expression op %q", op)
}

func evalColumn(expr map[string]any, row common.DataRow) (any, error) {
	path, ok := expr["path"].([]any)
	if !ok || len(path) == 0 {
		return nil, fmt.Errorf("column requires non-empty path")
	}
	var value any = map[string]any(row)
	for _, segment := range path {
		name, ok := segment.(string)
		if !ok || name == "" {
			return nil, fmt.Errorf("column path segments must be non-empty strings")
		}
		object, ok := value.(map[string]any)
		if !ok {
			return nil, nil
		}
		value = object[name]
	}
	return value, nil
}

func evalCaseWhen(expr map[string]any, row common.DataRow) (any, error) {
	branches, ok := expr["branches"].([]any)
	if !ok || len(branches) == 0 {
		return nil, fmt.Errorf("case_when requires branches")
	}
	for _, raw := range branches {
		branch, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("case_when branch must be object")
		}
		when, ok := branch["when"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("case_when branch requires when")
		}
		match, err := evalPredicate(when, row)
		if err != nil {
			return nil, err
		}
		if match {
			then, ok := branch["then"].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("case_when branch requires then")
			}
			return evalExpression(then, row)
		}
	}
	if otherwise, ok := expr["else"].(map[string]any); ok {
		return evalExpression(otherwise, row)
	}
	return nil, nil
}

func evalCoalesce(expr map[string]any, row common.DataRow) (any, error) {
	args, ok := expr["args"].([]any)
	if !ok || len(args) == 0 {
		return nil, fmt.Errorf("coalesce requires args")
	}
	for _, raw := range args {
		child, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("coalesce args must be expressions")
		}
		if value, err := evalExpression(child, row); err != nil || value != nil {
			return value, err
		}
	}
	return nil, nil
}

func evalBinary(op string, expr map[string]any, row common.DataRow) (any, error) {
	left, right, err := binaryOperands(expr, row)
	if err != nil || left == nil || right == nil {
		return nil, err
	}
	if op == "concat" {
		return fmt.Sprintf("%v%v", left, right), nil
	}
	a, aok := common.Float64(left)
	b, bok := common.Float64(right)
	if !aok || !bok {
		return nil, fmt.Errorf("%s requires numeric operands", op)
	}
	switch op {
	case "add":
		return a + b, nil
	case "subtract":
		return a - b, nil
	case "multiply":
		return a * b, nil
	}
	if b == 0 {
		return nil, fmt.Errorf("divide by zero")
	}
	return a / b, nil
}

func evalPredicate(expr map[string]any, row common.DataRow) (bool, error) {
	op, ok := expr["op"].(string)
	if !ok || op == "" {
		return false, fmt.Errorf("predicate requires string op")
	}
	switch op {
	case "and", "or":
		return evalAll(op, expr, row)
	case "not", "is_null":
		child, ok := expr["arg"].(map[string]any)
		if !ok {
			return false, fmt.Errorf("%s requires arg", op)
		}
		if op == "is_null" {
			value, err := evalExpression(child, row)
			return value == nil, err
		}
		predicate, err := evalPredicate(child, row)
		return !predicate, err
	}
	left, right, err := binaryOperands(expr, row)
	if err != nil || left == nil || right == nil {
		return false, err
	}
	return compareValues(op, left, right)
}

// evalAll evaluates every argument, so that one that cannot be evaluated is an
// error whatever the others are.
func evalAll(op string, expr map[string]any, row common.DataRow) (bool, error) {
	args, ok := expr["args"].([]any)
	if !ok || len(args) == 0 {
		return false, fmt.Errorf("%s requires args", op)
	}
	result := op == "and"
	for _, raw := range args {
		child, ok := raw.(map[string]any)
		if !ok {
			return false, fmt.Errorf("predicate args must be objects")
		}
		value, err := evalPredicate(child, row)
		if err != nil {
			return false, err
		}
		if op == "and" {
			result = result && value
		} else {
			result = result || value
		}
	}
	return result, nil
}

// compareValues compares two numbers as numbers and anything else as its text.
func compareValues(op string, left, right any) (bool, error) {
	var order int
	a, aok := common.Float64(left)
	b, bok := common.Float64(right)
	switch {
	case aok && bok && (math.IsNaN(a) || math.IsNaN(b)):
		return op == "neq", nil
	case aok && bok:
		order = compareNumbers(left, right, a, b)
	default:
		order = strings.Compare(fmt.Sprint(left), fmt.Sprint(right))
	}
	switch op {
	case "eq":
		return order == 0, nil
	case "neq":
		return order != 0, nil
	case "lt":
		return order < 0, nil
	case "lte":
		return order <= 0, nil
	case "gt":
		return order > 0, nil
	case "gte":
		return order >= 0, nil
	}
	return false, fmt.Errorf("unsupported predicate op %q", op)
}

// compareNumbers compares left and right, which are a and b as float64s. When
// those differ, the numbers differ the same way. From 2^53 on, different whole
// numbers can be the same float64, as 9007199254740992 and the next one are.
func compareNumbers(left, right any, a, b float64) int {
	if a != b || math.Abs(a) < maxExactInt || math.IsInf(a, 0) {
		return cmp.Compare(a, b)
	}
	return exactNumber(left).Cmp(exactNumber(right))
}

// exactNumber is the exact value of a finite number that common.Float64 takes.
func exactNumber(v any) *big.Rat {
	switch n := v.(type) {
	case float64:
		return new(big.Rat).SetFloat64(n)
	case float32:
		return new(big.Rat).SetFloat64(float64(n))
	}
	n, _ := new(big.Rat).SetString(fmt.Sprint(v))
	return n
}

func binaryOperands(expr map[string]any, row common.DataRow) (left, right any, err error) {
	l, ok := expr["left"].(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("expression requires left operand")
	}
	r, ok := expr["right"].(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("expression requires right operand")
	}
	if left, err = evalExpression(l, row); err != nil {
		return nil, nil, err
	}
	right, err = evalExpression(r, row)
	return left, right, err
}
