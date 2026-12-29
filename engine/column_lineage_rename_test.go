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
