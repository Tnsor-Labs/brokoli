package engine

import (
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// The lineage of a rename says what the rename does, also when columns swap
// their names or take one that another gives up.
func TestLineageOfARenameIsWhatItDoes(t *testing.T) {
	for name, mapping := range map[string]map[string]any{
		"one":            {"a": "x"},
		"a swap":         {"a": "b", "b": "a"},
		"a chain":        {"a": "b", "b": "c", "c": "d"},
		"a circle":       {"a": "b", "b": "c", "c": "a"},
		"to itself":      {"a": "a", "b": "x"},
		"over a column":  {"a": "b"},
		"over one later": {"c": "a"},
	} {
		t.Run(name, func(t *testing.T) {
			node := models.Node{ID: "n", Type: models.NodeTypeTransform, Config: map[string]any{
				"rules": []any{map[string]any{"type": "rename_columns", "mapping": mapping}}}}
			// The value of a column is its name, so the result says where
			// each came from.
			columns := []string{"a", "b", "c"}
			ds := &common.DataSet{Columns: append([]string{}, columns...), Rows: []common.DataRow{{"a": "a", "b": "b", "c": "c"}}}
			rules, err := parseNodeTransformRules(node)
			if err != nil {
				t.Fatal(err)
			}
			if err := renameColumns(rules[0], ds); err != nil {
				t.Fatal(err)
			}
			var want []string
			seen := map[string]bool{}
			for _, column := range ds.Columns {
				if !seen[column] {
					want = append(want, column+" from "+ds.Rows[0][column].(string))
				}
				seen[column] = true
			}
			for range 20 { // the mapping is read in no fixed order
				var got []string
				for _, d := range transformColumns(ColumnLineageRequest{Node: node, Inputs: []NodeInput{{Node: "up", Columns: columns}}}).Derivations {
					if len(d.From) != 1 {
						t.Fatalf("%s comes from %v", d.Output, d.From)
					}
					got = append(got, d.Output+" from "+d.From[0].Column)
				}
				if strings.Join(got, ", ") != strings.Join(want, ", ") {
					t.Fatalf("lineage says %v, the rows have %v", got, want)
				}
			}
		})
	}

	node := models.Node{ID: "n", Type: models.NodeTypeTransform, Config: map[string]any{
		"rules": []any{map[string]any{"type": "rename_columns", "mapping": map[string]any{"z": "y", "a": "x"}}}}}
	got := transformColumns(ColumnLineageRequest{Node: node, Inputs: []NodeInput{{Node: "up", Columns: []string{"a"}}}}).Derivations
	if len(got) != 2 || got[0].Output != "x" || got[1].Output != "y" || len(got[1].From) != 0 {
		t.Errorf("with a column that nobody has seen: %+v", got)
	}
}

// The nodes that are one rule have the lineage of that rule. A filter had that
// of an aggregate without columns, which is none.
func TestLineageOfTheNodesThatAreOneRule(t *testing.T) {
	column := func(name string) map[string]any { return map[string]any{"op": "column", "path": []any{name}} }
	for _, c := range []struct {
		kind   models.NodeType
		config map[string]any
		want   string
	}{
		{models.NodeTypeFilter, map[string]any{"expression_version": 1, "predicate": map[string]any{"op": "is_null", "arg": column("a")}}, "a<a b<b"},
		{models.NodeTypeProject, map[string]any{"expression_version": 1, "projections": []any{
			map[string]any{"name": "x", "expr": map[string]any{"op": "case_when", "branches": []any{map[string]any{"when": map[string]any{"op": "is_null", "arg": column("a")}, "then": column("b")}}}},
		}}, "x<a,b"},
		{models.NodeTypeAggregate, map[string]any{"group_by": []any{"a"}, "agg_fields": []any{map[string]any{"column": "b", "function": "sum", "alias": "s"}}}, "a<a s<b"},
	} {
		lineage := ColumnLineageFor(ColumnLineageRequest{
			Node:   models.Node{ID: "n", Type: c.kind, Config: c.config},
			Inputs: []NodeInput{{Node: "up", Columns: []string{"a", "b"}}},
		})
		var got []string
		for _, d := range lineage.Derivations {
			var from []string
			for _, ref := range d.From {
				from = append(from, ref.Column)
			}
			got = append(got, d.Output+"<"+strings.Join(from, ","))
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s: %q (%s), want %q", c.kind, strings.Join(got, " "), lineage.Reason, c.want)
		}
	}
}

func TestLineageOfTheRulesOfATransform(t *testing.T) {
	both := []NodeInput{{Node: "left", Columns: []string{"id", "a", "b"}}, {Node: "right", Columns: []string{"id"}}}
	for _, c := range []struct {
		name string
		rule map[string]any
		want string
	}{
		{"a column of two inputs comes from both", map[string]any{"type": "sort", "columns": []any{"a"}},
			"id<left.id,right.id (passed through); a<left.a (passed through); b<left.b (passed through)"},
		{"a dropped column is gone", map[string]any{"type": "drop_columns", "columns": []any{"a"}},
			"id<left.id,right.id (passed through); b<left.b (passed through)"},
		{"a rename to the same name is none", map[string]any{"type": "rename_columns", "mapping": map[string]any{"a": "a"}},
			"id<left.id,right.id (passed through); a<left.a (passed through); b<left.b (passed through)"},
		{"a column that is not known here", map[string]any{"type": "rename_columns", "mapping": map[string]any{"later": "x"}},
			"id<left.id,right.id (passed through); a<left.a (passed through); b<left.b (passed through); x< (renamed from later)"},
		{"an aggregation without a name", map[string]any{"type": "aggregate", "group_by": []any{"id"}, "agg_fields": []any{map[string]any{"column": "b", "function": "sum"}}},
			"id<left.id,right.id (grouped by id); sum_b<left.b (sum(b))"},
	} {
		lineage := transformColumns(ColumnLineageRequest{Inputs: both, Node: models.Node{ID: "n", Type: models.NodeTypeTransform,
			Config: map[string]any{"rules": []any{c.rule}}}})
		var got []string
		for _, d := range lineage.Derivations {
			var from []string
			for _, ref := range d.From {
				from = append(from, ref.Node+"."+ref.Column)
			}
			got = append(got, d.Output+"<"+strings.Join(from, ",")+" ("+d.Rule+")")
		}
		if strings.Join(got, "; ") != c.want {
			t.Errorf("%s:\n got %s (%s)\nwant %s", c.name, strings.Join(got, "; "), lineage.Reason, c.want)
		}
	}
}
