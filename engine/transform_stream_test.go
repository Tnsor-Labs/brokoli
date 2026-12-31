package engine

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// tempFiles returns what is left in the directory for temporary files.
func tempFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// A sort on disk gives what one in memory gives, also for rows that are equal,
// with any number of runs.
func TestASortOnDiskIsTheSortInMemory(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	r := rand.New(rand.NewPCG(3, 3))
	var rows []common.DataRow
	for i := range 4321 {
		row := common.DataRow{"n": int64(i), "k": []any{int64(r.IntN(50)), fmt.Sprint(r.IntN(50)), float64(r.IntN(99)) / 4, "text", nil, int64(1)<<60 + int64(r.IntN(3))}[r.IntN(6)], "hidden": int64(r.IntN(4))}
		if r.IntN(9) == 0 {
			delete(row, "k")
		}
		rows = append(rows, row)
	}
	for _, c := range []struct {
		memory int64
		most   int
		levels int // of merges, at least
	}{
		{1 << 40, 3, 0},
		{100_000, 100, 1},
		{4_000, 3, 4},
		{1, 7, 4}, // a run for every row
	} {
		for _, ascending := range []bool{true, false} {
			rule := TransformRule{Type: "sort", Columns: []string{"k", "hidden"}, Ascending: ascending}
			want := &common.DataSet{Columns: []string{"n", "k"}, Rows: slices.Clone(rows)}
			if err := sortRows(rule, want); err != nil {
				t.Fatal(err)
			}

			sorter := newRowSorter(rule, c.memory)
			sorter.runs.most = c.most
			for batch := range slices.Chunk(rows, 1000) {
				if err := sorter.add(t.Context(), &common.DataSet{Columns: want.Columns, Rows: batch}); err != nil {
					t.Fatal(err)
				}
				if len(sorter.runs.runs) > 12*c.most {
					t.Fatalf("%d runs are open", len(sorter.runs.runs))
				}
			}
			if c.levels == 1 { // no run was merged, and none is smaller than it must be
				size := int64(0)
				for _, row := range rows {
					size += estimateRowBytes(row)
				}
				if most := int(size/c.memory) + 1; len(sorter.runs.runs) > most {
					t.Errorf("memory %d: %d runs, want at most %d", c.memory, len(sorter.runs.runs), most)
				}
			}
			if sorter.runs.dir != "" {
				if files := tempFiles(t, sorter.runs.dir); len(files) != len(sorter.runs.runs) {
					t.Errorf("memory %d: %d files for %d runs", c.memory, len(files), len(sorter.runs.runs))
				}
			}
			level := 0
			for _, run := range sorter.runs.runs {
				level = max(level, run.level+1)
			}
			if level < c.levels || (c.levels == 0) != (len(sorter.runs.runs) == 0) {
				t.Errorf("memory %d: %d runs of %d levels, want %d levels", c.memory, len(sorter.runs.runs), level, c.levels)
			}
			var got []any
			if err := sorter.each(t.Context(), func(batch *common.DataSet) error {
				if len(batch.Rows) > streamBatchRows || !slices.Equal(batch.Columns, want.Columns) {
					t.Errorf("a batch of %d rows with columns %q", len(batch.Rows), batch.Columns)
				}
				for _, row := range batch.Rows {
					got = append(got, row["n"])
					if !reflect.DeepEqual(row, rows[row["n"].(int64)]) {
						t.Fatalf("a row came back as %v", row)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for i, row := range want.Rows {
				if i >= len(got) || got[i] != row["n"] {
					t.Fatalf("memory %d, ascending %v: another order from row %d", c.memory, ascending, i)
				}
			}
			if len(got) != len(rows) {
				t.Errorf("memory %d: %d rows, want %d", c.memory, len(got), len(rows))
			}
			sorter.discard()
			if left := tempFiles(t, dir); len(left) > 0 {
				t.Fatalf("memory %d: left on disk: %q", c.memory, left)
			}
		}
	}
}

// The three nodes that are one rule, and the rules that need all rows, take an
// input that does not fit in memory. They failed with "too large to
// materialize".
func TestNodesWithRulesTakeAnInputLargerThanTheMemory(t *testing.T) {
	const rows = 5000
	t.Setenv("BROKOLI_DATASET_MEMORY_BUDGET", "30000")
	column := func(name string) map[string]any { return map[string]any{"op": "column", "path": []any{name}} }
	for name, c := range map[string]struct {
		node models.Node
		want int64
		row  common.DataRow // the first one
	}{
		"filter": {
			models.Node{Type: models.NodeTypeFilter, Config: map[string]any{"expression_version": 1, "predicate": map[string]any{
				"op": "gte", "left": column("id"), "right": map[string]any{"op": "literal", "value": 4000},
			}}},
			1000, common.DataRow{"id": int64(4000), "name": "row-4000", "amount": 4000.5, "active": true},
		},
		"project": {
			models.Node{Type: models.NodeTypeProject, Config: map[string]any{"expression_version": 1, "projections": []any{
				map[string]any{"name": "key", "expr": column("name")},
				map[string]any{"name": "next", "expr": map[string]any{"op": "add", "left": column("id"), "right": map[string]any{"op": "literal", "value": 1}}},
			}}},
			rows, common.DataRow{"key": "row-0", "next": int64(1)},
		},
		"aggregate": {
			models.Node{Type: models.NodeTypeAggregate, Config: map[string]any{
				"group_by": []any{"active"}, "agg_fields": []any{map[string]any{"column": "id", "function": "sum", "alias": "total"}},
			}},
			2, common.DataRow{"active": true, "total": int64(2499 * 2500)},
		},
		"sort, and rules after it": {
			models.Node{Type: models.NodeTypeTransform, Config: map[string]any{"rules": []any{
				map[string]any{"type": "sort", "columns": []any{"id"}},
				map[string]any{"type": "filter_rows", "condition": "id < 100"},
				map[string]any{"type": "drop_columns", "columns": []any{"amount"}},
			}}},
			100, common.DataRow{"id": int64(99), "name": "row-99", "active": false},
		},
		"two sorts": {
			models.Node{Type: models.NodeTypeTransform, Config: map[string]any{"rules": []any{
				map[string]any{"type": "sort", "columns": []any{"id"}},
				map[string]any{"type": "sort", "columns": []any{"active"}, "ascending": true},
			}}},
			rows, common.DataRow{"id": int64(4999), "name": "row-4999", "amount": 4999.5, "active": false},
		},
		"deduplicate": {
			models.Node{Type: models.NodeTypeTransform, Config: map[string]any{"rules": []any{
				map[string]any{"type": "deduplicate", "columns": []any{"active"}},
			}}},
			2, common.DataRow{"id": int64(0), "name": "row-0", "amount": 0.5, "active": true},
		},
	} {
		t.Run(name, func(t *testing.T) {
			outputs := streamOutputs(t)
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			outputs.threshold, outputs.streamThreshold = 1, 1
			c.node.ID = "work"
			r := &Runner{ctx: t.Context(), pipe: &models.Pipeline{
				Nodes: []models.Node{{ID: "src", Type: models.NodeTypeSourceDB}, c.node},
				Edges: []models.Edge{{From: "src", To: "work"}},
			}}
			input := storeRows(t, outputs, "", typedBatch(0, 1).Columns, []*common.DataSet{typedBatch(0, rows)})
			outputs.PutRef("src", input)
			in, err := r.resolveInputs(c.node, outputs, []edgeResolution{edgeActive})
			if err != nil {
				t.Fatal(err)
			}
			if !in.streamed {
				t.Fatal("the node reads its whole input into memory")
			}
			result, err := r.runNodeStreamed(t.Context(), c.node, in, outputs, nodeTry{})
			if err != nil {
				t.Fatal(err)
			}
			got := readBack(t, outputs, result.outputRef)
			if result.outputRef.RowCount != c.want || !reflect.DeepEqual(got[0], c.row) {
				t.Errorf("%d rows, the first is %v; want %d and %v", result.outputRef.RowCount, got[0], c.want, c.row)
			}
			if left := tempFiles(t, dir); len(left) > 0 {
				t.Errorf("left on disk: %q", left)
			}

			// Rows that are in memory already are not stored for this.
			if err := newMemoryInput(outputs, typedBatch(0, 1)); err != nil {
				t.Fatal(err)
			}
			if in, err := r.resolveInputs(c.node, outputs, []edgeResolution{edgeActive}); err != nil || in.streamed || len(in.data.Rows) != 1 {
				t.Errorf("an input in memory: streamed %v, error %v", in.streamed, err)
			}
		})
	}
}

// newMemoryInput makes ds the output of the node src, in memory.
func newMemoryInput(outputs *nodeOutputs, ds *common.DataSet) error {
	outputs.threshold, outputs.streamThreshold = 1<<40, 1<<40
	delete(outputs.spilled, "src")
	return outputs.Put("src", ds)
}

// A sort keeps the rows of every batch, so the reader must not use them again.
// It goes to the disk when they are too many for the memory of the worker.
func TestASortHoldsRowsOfManyBatches(t *testing.T) {
	outputs := streamOutputs(t)
	input := storeRows(t, outputs, "", typedBatch(0, 1).Columns, []*common.DataSet{typedBatch(0, 3500)})
	rules := []TransformRule{{Type: "sort", Columns: []string{"id"}}}
	_, rows, err := transformed(t, outputs, input, rules)
	if err != nil {
		t.Fatal(err)
	}
	for i, row := range rows {
		if id := int64(3499 - i); row["id"] != id || row["name"] != fmt.Sprintf("row-%d", id) {
			t.Fatalf("row %d is %v", i, row)
		}
	}

	t.Setenv("BROKOLI_DATASET_MEMORY_BUDGET", "30000")
	t.Setenv("TMPDIR", "/nowhere")
	if _, _, err := transformed(t, outputs, input, rules); err == nil || !strings.Contains(err.Error(), "sort on disk") {
		t.Errorf("a sort without room on the disk ended with error %v", err)
	}
}

// The database gets no part of a plan that it cannot do as a whole.
func TestAPlanWithASortIsNotCompiled(t *testing.T) {
	trim := TransformRule{Type: "drop", Columns: []string{"b"}}
	order := TransformRule{Type: "sort", Columns: []string{"a"}}
	count := TransformRule{Type: "aggregate", GroupBy: []string{"a"}, AggFields: []AggField{{Column: "a", Function: "count", Alias: "n"}}}
	for _, c := range []struct {
		rules    []TransformRule
		compiles bool
	}{
		{[]TransformRule{trim}, true},
		{[]TransformRule{trim, count}, true},
		{[]TransformRule{trim, order}, false},
		{[]TransformRule{trim, count, order}, false},
		{[]TransformRule{trim, count, {Type: "rename", Mapping: map[string]string{"n": "m"}}}, false},
		{[]TransformRule{trim, order, count}, false},
		{[]TransformRule{{Type: "deduplicate", Columns: []string{"a"}}}, false},
	} {
		plan, ok := planTransformRules(c.rules)
		if !ok {
			t.Fatalf("%+v has no plan", c.rules)
		}
		_, compiles := compilePlanToSQL(plan, "SELECT a, b FROM t", []string{"a", "b"}, "postgres", map[string]sqlColumnKind{"a": kindText, "b": kindInteger})
		if compiles != c.compiles {
			t.Errorf("%+v compiles: %v, want %v", c.rules, compiles, c.compiles)
		}
	}
}

func TestRulesOverAnInputWithoutRows(t *testing.T) {
	outputs := streamOutputs(t)
	input := storeRows(t, outputs, "", []string{"a", "b"}, nil)
	for _, c := range []struct {
		rules   []TransformRule
		columns []string
		fails   string
	}{
		{[]TransformRule{{Type: "rename", Mapping: map[string]string{"a": "c"}}}, []string{"c", "b"}, ""},
		{[]TransformRule{{Type: "sort", Columns: []string{"a"}}, {Type: "drop", Columns: []string{"b"}}}, []string{"a"}, ""},
		{[]TransformRule{{Type: "aggregate", GroupBy: []string{"b"}, AggFields: []AggField{{Column: "a", Function: "sum"}}}, {Type: "add_column", Name: "x", Expression: "1"}}, []string{"b", "sum_a", "x"}, ""},
		{[]TransformRule{{Type: "drop", Columns: []string{"a", "b"}}}, []string{}, ""},
		{[]TransformRule{{Type: "sort", Columns: []string{"a"}}, {Type: "filter", Condition: "nonsense"}}, nil, "transform #2 (filter)"},
		{[]TransformRule{{Type: "drop", Columns: []string{"a"}}, {Type: "sort"}}, nil, "transform #2 (sort)"},
		{[]TransformRule{{Type: "sort", Columns: []string{"a"}}, {Type: "aggregate"}}, nil, "transform #2 (aggregate)"},
	} {
		out, rows, err := transformed(t, outputs, input, c.rules)
		if c.fails != "" {
			if err == nil || !strings.Contains(err.Error(), c.fails) {
				t.Errorf("%+v: error %v, want one of %s", c.rules, err, c.fails)
			}
			continue
		}
		if err != nil || len(rows) != 0 || !slices.Equal(out.Columns, c.columns) {
			t.Errorf("%+v: %d rows with columns %q and error %v, want none with %q", c.rules, len(rows), out.Columns, err, c.columns)
		}
	}
}

func TestATransformStopsWhenItsRunIsCancelled(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	rule := TransformRule{Type: "sort", Columns: []string{"id"}}
	for _, memory := range []int64{1 << 40, 30_000} {
		ctx, cancel := context.WithCancel(t.Context())
		sorter := newRowSorter(rule, memory)
		if err := sorter.add(ctx, typedBatch(0, 5000)); err != nil {
			t.Fatal(err)
		}
		batches := 0
		err := sorter.each(ctx, func(*common.DataSet) error { batches++; cancel(); return nil })
		if !errors.Is(err, context.Canceled) || batches > 2 {
			t.Errorf("memory %d: %d batches after the run was cancelled, error %v", memory, batches, err)
		}
		sorter.discard()
	}

	outputs := streamOutputs(t)
	input := storeRows(t, outputs, "", typedBatch(0, 1).Columns, []*common.DataSet{typedBatch(0, 5000)})
	plan, _ := planTransformRules([]TransformRule{{Type: "filter_rows", Condition: "id > 1"}})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := streamTransformToRef(ctx, outputs, input, plan); !errors.Is(err, context.Canceled) {
		t.Errorf("the transform of a cancelled run ended with error %v", err)
	}
	if left := tempFiles(t, dir); len(left) > 0 {
		t.Errorf("left on disk: %q", left)
	}
}

func TestTooManyKeysToDeduplicate(t *testing.T) {
	t.Setenv("BROKOLI_DATASET_MEMORY_BUDGET", "30000")
	outputs := streamOutputs(t)
	input := storeRows(t, outputs, "", typedBatch(0, 1).Columns, []*common.DataSet{typedBatch(0, 5000)})
	_, _, err := transformed(t, outputs, input, []TransformRule{{Type: "deduplicate", Columns: []string{"id"}}})
	if err == nil || !strings.Contains(err.Error(), "transform #1 (deduplicate): more than") || !strings.Contains(err.Error(), "BROKOLI_DATASET_MEMORY_BUDGET") {
		t.Errorf("error %v", err)
	}
}

// The result of an aggregate can have the name of a column that no rule reads.
func TestAnAggregateNamedAfterAColumnNoRuleReads(t *testing.T) {
	outputs := streamOutputs(t)
	input := storeRows(t, outputs, "", typedBatch(0, 1).Columns, []*common.DataSet{typedBatch(0, 4)})
	_, rows, err := transformed(t, outputs, input, []TransformRule{
		{Type: "aggregate", GroupBy: []string{"active"}, AggFields: []AggField{{Column: "id", Function: "count", Alias: "name"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if _, text := row["name"].(string); text || row["name"] == nil {
			t.Errorf("the count is %#v, want a number", row["name"])
		}
	}
	if len(rows) == 0 {
		t.Error("no groups")
	}
}
