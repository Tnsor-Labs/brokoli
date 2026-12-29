package engine

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// The rows go through every case often enough for an order that is random to
// show.
func TestColumnsAreRenamedAllAtOnce(t *testing.T) {
	for name, c := range map[string]struct {
		mapping map[string]string
		columns []string
		row     common.DataRow
	}{
		"a swap":                   {map[string]string{"a": "b", "b": "a"}, []string{"b", "a", "c"}, common.DataRow{"b": 1, "a": 2, "c": 3}},
		"a chain":                  {map[string]string{"a": "b", "b": "c", "c": "d"}, []string{"b", "c", "d"}, common.DataRow{"b": 1, "c": 2, "d": 3}},
		"a circle":                 {map[string]string{"a": "b", "b": "c", "c": "a"}, []string{"b", "c", "a"}, common.DataRow{"b": 1, "c": 2, "a": 3}},
		"its own name":             {map[string]string{"a": "a"}, []string{"a", "b", "c"}, common.DataRow{"a": 1, "b": 2, "c": 3}},
		"no such column":           {map[string]string{"x": "a"}, []string{"a", "b", "c"}, common.DataRow{"a": 1, "b": 2, "c": 3}},
		"two to one name":          {map[string]string{"a": "x", "b": "x"}, []string{"x", "x", "c"}, common.DataRow{"x": 2, "c": 3}},
		"a name that is in use":    {map[string]string{"a": "c"}, []string{"c", "b", "c"}, common.DataRow{"c": 1, "b": 2}},
		"a value without a column": {map[string]string{"hidden": "h"}, []string{"a", "b", "c"}, common.DataRow{"a": 1, "b": 2, "c": 3}},
	} {
		ds := &common.DataSet{Columns: []string{"a", "b", "c"}}
		for range 200 {
			ds.Rows = append(ds.Rows, common.DataRow{"a": 1, "b": 2, "c": 3})
		}
		if name == "a value without a column" {
			ds.Rows, c.row = []common.DataRow{{"a": 1, "hidden": 4}, {"a": 1, "hidden": 4}}, common.DataRow{"a": 1, "h": 4}
		}
		if err := ApplyTransforms([]TransformRule{{Type: "rename_columns", Mapping: c.mapping}}, ds); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(ds.Columns, c.columns) {
			t.Errorf("%s: columns %q, want %q", name, ds.Columns, c.columns)
		}
		for i, row := range ds.Rows {
			if !reflect.DeepEqual(row, c.row) {
				t.Errorf("%s: row %d is %v, want %v", name, i, row, c.row)
				break
			}
		}
	}

	// A row need not have every column.
	ds := &common.DataSet{Columns: []string{"a", "b"}, Rows: []common.DataRow{{"a": 1}, {"b": nil}}}
	if err := ApplyTransforms([]TransformRule{{Type: "rename", Mapping: map[string]string{"a": "b", "b": "a"}}}, ds); err != nil {
		t.Fatal(err)
	}
	if want := []common.DataRow{{"b": 1}, {"a": nil}}; !reflect.DeepEqual(ds.Rows, want) {
		t.Errorf("rows without every column: %v, want %v", ds.Rows, want)
	}
}

// The rules of a streamed transform change the columns of its batches. The
// input's own list must stay, for the next batch and for whoever reads the same
// input.
func TestAStreamedTransformLeavesItsInputAsItWas(t *testing.T) {
	in := &common.DataSet{Columns: []string{"a", "b", "c"}}
	for i := range 2*streamBatchRows + 1 {
		in.Rows = append(in.Rows, common.DataRow{"a": fmt.Sprint("a", i), "b": fmt.Sprint("b", i), "c": fmt.Sprint("c", i/600)})
	}
	for name, rules := range map[string][]TransformRule{
		"swap": {{Type: "rename_columns", Mapping: map[string]string{"a": "b", "b": "a"}}},
		"all":  {{Type: "rename", Mapping: map[string]string{"a": "x"}}, {Type: "add_column", Name: "n", Expression: "'v'"}, {Type: "drop_columns", Columns: []string{"b"}}},
		// Groups that begin in one batch and end in the next.
		"groups": {{Type: "add_column", Name: "late", Expression: "'v'"}, {Type: "aggregate", GroupBy: []string{"c"}, AggFields: []AggField{{Column: "a", Function: "min"}, {Column: "b", Function: "max"}}}},
	} {
		for _, codec := range []string{"arrow", "ndjson"} {
			t.Setenv(streamCodecEnv, codec)
			outputs := streamOutputs(t)
			ref, err := outputs.PutStream(emitBatches(in), func() []string { return append(make([]string, 0, 9), in.Columns...) })
			if err != nil {
				t.Fatal(err)
			}
			want := &common.DataSet{Columns: append([]string{}, in.Columns...)}
			for _, row := range in.Rows {
				want.Rows = append(want.Rows, maps.Clone(row))
			}
			if err := ApplyTransforms(rules, want); err != nil {
				t.Fatal(err)
			}
			plan, _ := planTransformRules(rules)
			out, err := streamTransformToRef(t.Context(), outputs, ref, plan)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(ref.Columns, in.Columns) {
				t.Errorf("%s %s: the input's columns became %q", name, codec, ref.Columns)
			}
			if !reflect.DeepEqual(out.Columns, want.Columns) {
				t.Errorf("%s %s: columns %q, want %q", name, codec, out.Columns, want.Columns)
			}
			if rows := readBack(t, outputs, out); !reflect.DeepEqual(rows, want.Rows) {
				t.Errorf("%s %s: the rows differ from those of the rules on all rows at once", name, codec)
			}
		}
	}
}

func TestARenameDoesNotReachTheOtherReadersOfItsInput(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BROKOLI_DATA_DIRS", dir)
	content := "id,city\n" + strings.Repeat("1,Maputo\n", 3000)
	if err := os.WriteFile(filepath.Join(dir, "in.csv"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	eng, s := newResumeTestEngine(t)
	eng.ArtifactStore = NewLocalDiskArtifactStore(t.TempDir())
	eng.SpillThresholdBytes, eng.StreamThresholdBytes = 1, 1
	p := &models.Pipeline{ID: "two-readers", Name: "two readers", Enabled: true,
		Nodes: []models.Node{
			{ID: "in", Name: "in", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": filepath.Join(dir, "in.csv")}},
			{ID: "rename", Name: "rename", Type: models.NodeTypeTransform, Config: map[string]any{"rules": []any{
				map[string]any{"type": "rename_columns", "mapping": map[string]any{"id": "key", "city": "town"}}}}},
			{ID: "renamed", Name: "renamed", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": filepath.Join(dir, "renamed.csv")}},
			// After the rename, so that it always reads the input later.
			{ID: "plain", Name: "plain", Type: models.NodeTypeSinkFile, Config: map[string]any{"path": filepath.Join(dir, "plain.csv")}},
		},
		Edges: []models.Edge{{From: "in", To: "rename"}, {From: "rename", To: "renamed"}, {From: "in", To: "plain"}}}
	if err := s.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		run, err := eng.RunPipeline(p.ID)
		if err != nil || run.Status != models.RunStatusSuccess {
			t.Fatalf("the run is %v: %v", run, err)
		}
		for name, want := range map[string]string{"plain": content, "renamed": "key,town\n" + strings.Repeat("1,Maputo\n", 3000)} {
			got, err := os.ReadFile(filepath.Join(dir, name+".csv")) //nolint:gosec // test temp file
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Fatalf("%s.csv begins with %.40q, want %.40q", name, got, want)
			}
		}
	}
}
