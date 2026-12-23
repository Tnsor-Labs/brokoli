package engine

import (
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
)

func nativeColumn(path string) map[string]any {
	return map[string]any{"op": "column", "path": []any{path}}
}

func nativeLiteralExpr(value any) map[string]any {
	return map[string]any{"op": "literal", "value": value}
}

func TestCompileNativeFilterToSQL(t *testing.T) {
	rule := TransformRule{
		Type:              "filter_native",
		ExpressionVersion: 1,
		Predicate: map[string]any{
			"op": "and",
			"args": []any{
				map[string]any{"op": "gte", "left": nativeColumn("amount"), "right": nativeLiteralExpr(100)},
				map[string]any{"op": "is_null", "arg": nativeColumn("deleted_at")},
			},
		},
	}
	compiled, ok := compilePlanToSQL(
		transformStreamPlan{prefix: []TransformRule{rule}},
		"SELECT amount, deleted_at FROM events",
		[]string{"amount", "deleted_at"},
		"postgres",
		map[string]sqlColumnKind{"amount": kindNumeric, "deleted_at": kindText},
	)
	if !ok {
		t.Fatal("native predicate should compile")
	}
	if !strings.Contains(compiled.Query, "WHERE") || !strings.Contains(compiled.Query, "IS NULL") {
		t.Fatalf("compiled query = %q; want native WHERE and IS NULL", compiled.Query)
	}
}

func TestCompileNativeFilterRefusesUnsafeShapes(t *testing.T) {
	unsafe := []map[string]any{
		{"op": "not", "arg": map[string]any{"op": "eq", "left": nativeColumn("amount"), "right": nativeLiteralExpr(1)}},
		{"op": "eq", "left": nativeColumn("amount"), "right": map[string]any{"op": "column", "path": []any{"other"}}},
	}
	for _, predicate := range unsafe {
		d, ok := dbdialect.For("postgres")
		if !ok {
			t.Fatal("postgres dialect unavailable")
		}
		if _, ok := compileNativePredicateToSQL(predicate, map[string]sqlColumnRef{"amount": {Ident: `"amount"`, Kind: kindNumeric}}, d); ok {
			t.Fatalf("predicate %v compiled unexpectedly", predicate)
		}
	}
}
