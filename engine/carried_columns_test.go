package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// storeRows stores batches in a format of its own choice, or as NDJSON.
func storeRows(t *testing.T, outputs *nodeOutputs, codec string, columns []string, batches []*common.DataSet) *artifact.DatasetRef {
	t.Helper()
	t.Setenv(streamCodecEnv, codec)
	ref, err := streamOut(outputs, func(write func(*common.DataSet) error) ([]string, error) {
		for _, batch := range batches {
			if err := write(batch); err != nil {
				return nil, err
			}
		}
		return columns, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(streamCodecEnv, "")
	return ref
}

// transformed runs rules over a stored input, and returns the rows and columns
// that come out, or the error.
func transformed(t *testing.T, outputs *nodeOutputs, input *artifact.DatasetRef, rules []TransformRule) (*artifact.DatasetRef, []common.DataRow, error) {
	t.Helper()
	plan, ok := planTransformRules(rules)
	if !ok {
		t.Fatalf("the rules do not stream: %+v", rules)
	}
	ref, err := streamTransformToRef(outputs, input, plan)
	if err != nil {
		return nil, nil, err
	}
	rows := readBack(t, outputs, ref)
	if int64(len(rows)) != ref.RowCount {
		t.Fatalf("%d rows, and the reference says %d", len(rows), ref.RowCount)
	}
	return ref, rows, nil
}

// Rules give the same over an input in Arrow, whose columns are carried, and
// over the same input in NDJSON, whose rows have every cell.
func TestCarriedColumnsChangeNothing(t *testing.T) {
	const seed = 7
	r := rand.New(rand.NewPCG(seed, seed))
	columns := []string{"a", "b", "c", "d", "e", "f"}
	pick := func() string { return append(columns, "g", "h")[r.IntN(8)] }
	mixed := false // c gets a number late, and the rows from there on are NDJSON
	cell := func(column string, late bool) any {
		if r.IntN(6) == 0 {
			return nil
		}
		switch column {
		case "a":
			return int64(r.IntN(9))
		case "b":
			if late {
				return float64(r.IntN(9)) + 0.5 // the stream gets another part
			}
			return int64(r.IntN(9))
		case "c":
			if late && mixed {
				return int64(5)
			}
			return []string{" x ", "Yes", "", "5", "a"}[r.IntN(5)]
		case "d":
			return r.IntN(2) == 0
		case "e":
			return float64(r.IntN(40)) / 8
		default:
			if late {
				return "text" // f had no values before
			}
			return nil
		}
	}
	rule := func() TransformRule {
		switch r.IntN(8) {
		case 0:
			mapping := map[string]string{}
			for range 1 + r.IntN(3) {
				mapping[pick()] = pick()
			}
			return TransformRule{Type: "rename_columns", Mapping: mapping}
		case 1:
			return TransformRule{Type: "add_column", Name: pick(), Expression: []string{
				pick() + " * " + pick(), pick() + " + '-' + " + pick(), "plain", pick(), "coalesce(" + pick() + ", 0)", pick() + " > 3",
			}[r.IntN(6)]}
		case 2:
			return TransformRule{Type: "filter_rows", Condition: pick() + []string{" > 2", " != 5", " in [1, 2, 3, true, a]", " <= x"}[r.IntN(4)]}
		case 3:
			return TransformRule{Type: "filter_native", ExpressionVersion: 1, Predicate: map[string]any{"op": "not", "arg": map[string]any{
				"op": "is_null", "arg": map[string]any{"op": "column", "path": []any{pick()}},
			}}}
		case 4:
			return TransformRule{Type: "apply_function", Column: pick(), Function: []string{"upper", "trim"}[r.IntN(2)]}
		case 5:
			return TransformRule{Type: "replace_values", Column: pick(), Mapping: map[string]string{"5": "five", "true": "yes"}}
		default:
			return TransformRule{Type: "drop_columns", Columns: []string{pick(), pick()}}
		}
	}

	outputs := streamOutputs(t)
	var parts, carried, fewer, failed int
	for round := range 1500 {
		var batches []*common.DataSet
		mixed = r.IntN(3) == 0
		for b := range 3 {
			batch := &common.DataSet{Columns: columns}
			for range r.IntN(8) {
				row := common.DataRow{}
				for _, column := range columns {
					row[column] = cell(column, b == 2)
				}
				batch.Rows = append(batch.Rows, row)
			}
			batches = append(batches, batch)
		}
		rules := []TransformRule{rule()}
		for range r.IntN(4) {
			rules = append(rules, rule())
		}
		if r.IntN(5) == 0 {
			rules = append(rules, TransformRule{Type: "aggregate", GroupBy: []string{pick()}, AggFields: []AggField{
				{Column: pick(), Function: "count", Alias: "n"}, {Column: pick(), Function: "max", Alias: "most"},
			}})
		}

		inArrow := storeRows(t, outputs, "", columns, batches)
		if inArrow.Format == artifact.FormatArrowParts {
			parts++
		}
		plan, _ := planTransformRules(rules)
		if use := columnUseOf(plan, columns); use != nil && len(use.unchanged) > 0 {
			carried++
		}
		got, gotRows, gotErr := transformed(t, outputs, inArrow, rules)
		want, wantRows, wantErr := transformed(t, outputs, storeRows(t, outputs, "ndjson", columns, batches), rules)
		if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
			t.Fatalf("round %d, %+v: error %v, want %v", round, rules, gotErr, wantErr)
		}
		if wantErr != nil {
			failed++
			continue
		}
		if !slices.Equal(got.Columns, want.Columns) {
			t.Fatalf("round %d, %+v: columns %q, want %q", round, rules, got.Columns, want.Columns)
		}
		if len(gotRows) != len(wantRows) {
			t.Fatalf("round %d, %+v: %d rows, want %d", round, rules, len(gotRows), len(wantRows))
		}
		if len(wantRows) > 0 && len(wantRows) < len(batches[0].Rows)+len(batches[1].Rows)+len(batches[2].Rows) {
			fewer++
		}
		for i := range wantRows {
			for _, column := range want.Columns {
				if !reflect.DeepEqual(gotRows[i][column], wantRows[i][column]) {
					t.Fatalf("round %d, %+v: row %d, column %q is %#v, want %#v", round, rules, i, column, gotRows[i][column], wantRows[i][column])
				}
			}
		}
	}
	if parts < 100 || carried < 500 || fewer < 100 {
		t.Errorf("of the rounds, %d had an input in parts, %d carried columns and %d dropped some rows: too few to say anything", parts, carried, fewer)
	}
	t.Logf("%d in parts, %d carried columns, %d dropped some rows, %d failed the same way", parts, carried, fewer, failed)
}

func TestColumnUse(t *testing.T) {
	columns := []string{"a", "b", "c", "d"}
	for name, c := range map[string]struct {
		rules     []TransformRule
		read      []string
		unchanged map[string]string
	}{
		"a condition reads one": {
			[]TransformRule{{Type: "filter_rows", Condition: "a > 2"}},
			[]string{"a"}, map[string]string{"a": "a", "b": "b", "c": "c", "d": "d"},
		},
		"under a new name": {
			[]TransformRule{{Type: "rename", Mapping: map[string]string{"a": "b", "b": "a"}}, {Type: "filter", Condition: "a > 2"}},
			[]string{"b"}, map[string]string{"a": "b", "b": "a", "c": "c", "d": "d"},
		},
		"what a rule writes is not carried": {
			[]TransformRule{{Type: "add_column", Name: "sum", Expression: "a * b"}, {Type: "apply_function", Column: "c", Function: "trim"}, {Type: "drop", Columns: []string{"d"}}},
			[]string{"a", "b", "c"}, map[string]string{"a": "a", "b": "b"},
		},
		"text joined with +": {
			[]TransformRule{{Type: "add_column", Name: "a", Expression: "a + x + c"}, {Type: "filter", Condition: "a = 1"}},
			[]string{"a", "c"}, map[string]string{"b": "b", "c": "c", "d": "d"},
		},
		"an aggregate": {
			[]TransformRule{{Type: "aggregate", GroupBy: []string{"a"}, Aggregations: []AggField{{Column: "c", Function: "sum"}}}},
			[]string{"a", "c"}, map[string]string{"a": "a", "b": "b", "c": "c", "d": "d"},
		},
	} {
		plan, _ := planTransformRules(c.rules)
		use := columnUseOf(plan, columns)
		if use == nil {
			t.Errorf("%s: the use is not known", name)
			continue
		}
		var read []string
		for _, column := range columns {
			if use.read[column] {
				read = append(read, column)
			}
		}
		if !slices.Equal(read, c.read) || !reflect.DeepEqual(use.unchanged, c.unchanged) {
			t.Errorf("%s: reads %q and leaves %v, want %q and %v", name, read, use.unchanged, c.read, c.unchanged)
		}
	}
	plan, _ := planTransformRules([]TransformRule{{Type: "rename", Mapping: map[string]string{"a": "b"}}})
	if use := columnUseOf(plan, columns); use != nil {
		t.Errorf("two columns got one name, and the use is %+v", use)
	}
	if use := columnUseOf(transformStreamPlan{}, []string{"a", "a"}); use != nil {
		t.Errorf("two columns had one name, and the use is %+v", use)
	}
}

// A row holds a cell only if a rule reads it. A database driver may give a type
// that a row holds as text: such a column is not carried.
func TestRowsHoldOnlyTheCellsThatRulesRead(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64},
		{Name: "name", Type: arrow.BinaryTypes.String},
		{Name: "at", Type: arrow.FixedWidthTypes.Timestamp_us},
	}, nil)
	builder := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer builder.Release()
	for i := range 3 {
		builder.Field(0).(*array.Int64Builder).Append(int64(i))
		builder.Field(1).(*array.StringBuilder).Append(fmt.Sprint("n", i))
		builder.Field(2).(*array.TimestampBuilder).Append(arrow.Timestamp(time.Date(2026, 1, 1+i, 0, 0, 0, 0, time.UTC).UnixMicro()))
	}
	record := builder.NewRecordBatch()
	defer record.Release()
	var blob bytes.Buffer
	w := ipc.NewWriter(&blob, ipc.WithSchema(schema))
	if err := w.Write(record); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	rules := []TransformRule{{Type: "filter_rows", Condition: "id != 1"}, {Type: "rename", Mapping: map[string]string{"name": "label", "at": "seen"}}}
	plan, _ := planTransformRules(rules)

	batches, err := NewArrowBatchReader(bytes.NewReader(blob.Bytes()), []string{"id", "name", "at"})
	if err != nil {
		t.Fatal(err)
	}
	batch, err := newCarriedInput(batches, plan).Next()
	if err != nil {
		t.Fatal(err)
	}
	if want := (common.DataRow{"id": int64(0), "at": "2026-01-01T00:00:00Z"}); !reflect.DeepEqual(batch.Rows[0], want) {
		t.Errorf("the row is %v, want %v", batch.Rows[0], want)
	}

	outputs := streamOutputs(t)
	stored, err := outputs.blobs.Put(context.Background(), outputs.namespace, &blob, artifact.PutOptions{MediaType: artifact.MediaTypeArrowIPC})
	if err != nil {
		t.Fatal(err)
	}
	out, rows, err := transformed(t, outputs, &artifact.DatasetRef{ArtifactRef: *stored, Format: artifact.FormatArrowIPC, Columns: []string{"id", "name", "at"}, RowCount: 3}, rules)
	if err != nil {
		t.Fatal(err)
	}
	want := []common.DataRow{
		{"id": int64(0), "label": "n0", "seen": "2026-01-01T00:00:00Z"},
		{"id": int64(2), "label": "n2", "seen": "2026-01-03T00:00:00Z"},
	}
	if !reflect.DeepEqual(rows, want) || out.Format != artifact.FormatArrowIPC {
		t.Errorf("%s with %v, want %v", out.Format, rows, want)
	}
}

// Rows of batches of any size end up in records of the usual size, and a
// column that is carried stays next to the ones that are not.
func TestCarriedColumnsFillWholeRecords(t *testing.T) {
	outputs := streamOutputs(t)
	var batches []*common.DataSet
	for from := 0; from < 7000; from += 700 {
		batches = append(batches, typedBatch(from, 700))
	}
	columns := batches[0].Columns
	input := storeRows(t, outputs, "", columns, batches)
	out, rows, err := transformed(t, outputs, input, []TransformRule{
		{Type: "filter_rows", Condition: "active = true"}, {Type: "add_column", Name: "twice", Expression: "id * 2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, row := range rows {
		id := int64(2 * i)
		if row["id"] != id || row["twice"] != 2*id || row["name"] != fmt.Sprintf("row-%d", id) {
			t.Fatalf("row %d is %v", i, row)
		}
	}
	reader, closer, err := outputs.OpenBatches(out)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	var sizes []int
	for {
		batch, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, len(batch.Rows))
	}
	if want := []int{1000, 1000, 1000, 500}; !slices.Equal(sizes, want) {
		t.Errorf("records of %v rows, want %v", sizes, want)
	}
}

// The codec of a stream is chosen from the first rows there are. A filter that
// drops the whole first batch chose NDJSON for all that followed.
func TestAnEmptyFirstBatchDoesNotChooseTheCodec(t *testing.T) {
	outputs := streamOutputs(t)
	input := storeRows(t, outputs, "", typedBatch(0, 1).Columns, []*common.DataSet{typedBatch(0, 3000)})
	out, rows, err := transformed(t, outputs, input, []TransformRule{{Type: "filter_rows", Condition: "id >= 2500"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 500 || out.Format != artifact.FormatArrowIPC {
		t.Errorf("%d rows as %s, want 500 as %s", len(rows), out.Format, artifact.FormatArrowIPC)
	}
	out, rows, err = transformed(t, outputs, input, []TransformRule{{Type: "filter_rows", Condition: "id > 9999"}})
	if err != nil || len(rows) != 0 || !slices.Equal(out.Columns, input.Columns) {
		t.Errorf("no row fits: %d rows, columns %q, error %v", len(rows), out.Columns, err)
	}
}

func TestNativeExpressionReads(t *testing.T) {
	column := func(name string) map[string]any { return map[string]any{"op": "column", "path": []any{name, "inner"}} }
	got := nativeExpressionReads(map[string]any{
		"op": "case_when",
		"branches": []any{map[string]any{
			"when": map[string]any{"op": "not", "arg": map[string]any{"op": "is_null", "arg": column("a")}},
			"then": map[string]any{"op": "concat", "left": column("b"), "right": map[string]any{"op": "literal", "value": column("no")}},
		}},
		"else": map[string]any{"op": "coalesce", "args": []any{column("c"), column("a")}},
	})
	if want := []string{"a", "b", "c"}; !slices.Equal(got, want) {
		t.Errorf("it reads %q, want %q", got, want)
	}
}

// A column with no values yet has no type, also when it is carried. The first
// value then starts another part, and not NDJSON to the end.
func TestACarriedColumnGetsItsTypeLater(t *testing.T) {
	outputs := streamOutputs(t)
	input := storeRows(t, outputs, "", []string{"a", "n"}, []*common.DataSet{
		{Columns: []string{"a", "n"}, Rows: []common.DataRow{{"a": int64(1), "n": nil}}},
		{Columns: []string{"a", "n"}, Rows: []common.DataRow{{"a": int64(2), "n": int64(7)}}},
	})
	rules := []TransformRule{{Type: "filter_rows", Condition: "a > 0"}}
	stored, storedCloser, err := outputs.OpenBatches(input)
	if err != nil {
		t.Fatal(err)
	}
	defer storedCloser.Close()
	plan, _ := planTransformRules(rules)
	narrow := newCarriedInput(stored, plan)
	for _, want := range []common.DataRow{{"a": int64(1)}, {"a": int64(2)}} {
		if batch, err := narrow.Next(); err != nil || !reflect.DeepEqual(batch.Rows, []common.DataRow{want}) {
			t.Errorf("the rules get %v and error %v, want %v", batch, err, want)
		}
	}
	out, rows, err := transformed(t, outputs, input, rules)
	if err != nil {
		t.Fatal(err)
	}
	if want := []common.DataRow{{"a": int64(1), "n": nil}, {"a": int64(2), "n": int64(7)}}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows %v, want %v", rows, want)
	}
	reader, closer, err := outputs.OpenBatches(out)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	for range 2 {
		if _, err := reader.Next(); err != nil {
			t.Fatal(err)
		}
	}
	if parts, ok := reader.(*arrowPartsReader); !ok || parts.rest != nil {
		t.Errorf("the rows of the second batch are not Arrow: %T", reader)
	}
}

// A rule finds a cell also when the reference of the input does not name its
// column.
func TestACellWithoutAColumnIsStillFound(t *testing.T) {
	outputs := streamOutputs(t)
	batches := []*common.DataSet{{Columns: []string{"a", "hidden"}, Rows: []common.DataRow{{"a": "x", "hidden": "y"}}}}
	for _, codec := range []string{"", "ndjson"} {
		input := storeRows(t, outputs, codec, []string{"a"}, batches)
		_, rows, err := transformed(t, outputs, input, []TransformRule{{Type: "add_column", Name: "both", Expression: "a + hidden"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0]["both"] != "xy" {
			t.Errorf("codec %q: %v, want both to be xy", codec, rows)
		}
	}
}
