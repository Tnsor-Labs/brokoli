package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A key in a column matches exactly what the same value in a row does.
func TestTheKeysOfAColumnAreThoseOfItsRows(t *testing.T) {
	type cell struct {
		value any
		key   joinKey
		valid bool
	}
	var cells []cell
	for _, values := range [][]any{
		{"1", "", "true", "NaN", "n:1", nil},
		{common.Binary("1"), common.Binary("\xff"), common.Binary(""), nil},
		{int64(0), int64(1), int64(-1), int64(1) << 53, int64(1)<<53 + 1, int64(math.MaxInt64), int64(math.MinInt64), nil},
		{0.0, math.Copysign(0, -1), 1.0, -1.0, 0.5, float64(1 << 53), -float64(1 << 63), float64(1 << 63), math.MaxFloat64, nil},
		{true, false, nil},
	} {
		ds := &common.DataSet{Columns: []string{"k"}}
		for _, value := range values {
			ds.Rows = append(ds.Rows, common.DataRow{"k": value})
		}
		records, err := openJoinRecords(nil, joinSide{data: ds}, ds.Columns)
		if err != nil || records == nil {
			t.Fatalf("%v: %v", values, err)
		}
		if err := records.each(t.Context(), func(columns sideColumns) error {
			key := joinKeys(columns["k"])
			for row, value := range values {
				k, valid := key(row)
				cells = append(cells, cell{value, k, valid})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []float64{math.Inf(1), math.Inf(-1), math.NaN(), math.Float64frombits(math.Float64bits(math.NaN()) + 1)} {
		cells = append(cells, cell{f, floatJoinKey(f), true})
	}

	for _, a := range cells {
		keyA, okA := joinValueKey(a.value)
		if okA != a.valid {
			t.Errorf("%#v has a key: %v, want %v", a.value, a.valid, okA)
		}
		for _, b := range cells {
			keyB, okB := joinValueKey(b.value)
			if got, want := a.valid && b.valid && a.key == b.key, okA && okB && keyA == keyB; got != want {
				t.Errorf("%#v matches %#v: %v, want %v", a.value, b.value, got, want)
			}
		}
	}
}

// Both sides change after the rows that decided the types: a column that starts
// null, a key with fractions only on the right, and a side without rows.
func TestAJoinOnColumnsWhoseTypesChange(t *testing.T) {
	outputs := joinTestOutputs(t)
	left := &common.DataSet{Columns: []string{"id", "l"}}
	right := &common.DataSet{Columns: []string{"id", "r", "none", "raw", "yes"}}
	for i := range 3 * joinBatchRows {
		left.Rows = append(left.Rows, common.DataRow{"id": int64(i), "l": fmt.Sprint(i)})
		id := any(float64(i) + 0.5)
		if i%3 == 0 {
			id = float64(i + joinBatchRows)
		}
		right.Rows = append(right.Rows, common.DataRow{"id": id, "r": float64(i), "none": nil, "raw": common.Binary([]byte{0xff, byte(i)}), "yes": i%2 == 0})
	}
	for name, rows := range map[string][2][]common.DataRow{
		"both have rows": {left.Rows, right.Rows},
		"no left rows":   {nil, right.Rows},
		"no right rows":  {left.Rows, nil},
		"no match":       {left.Rows[:10], right.Rows[1:2]},
		"one key":        {left.Rows[joinBatchRows : joinBatchRows+1], slices.Repeat(right.Rows[:1], 2*joinBatchRows+5)},
	} {
		left, right := &common.DataSet{Columns: left.Columns, Rows: rows[0]}, &common.DataSet{Columns: right.Columns, Rows: rows[1]}
		for _, joinType := range []JoinType{JoinInner, JoinLeft, JoinRight, JoinFull} {
			want, err := JoinDatasetsWithOptions(left, right, "id", "id", joinType, JoinOptions{})
			if err != nil {
				t.Fatal(err)
			}
			plan, err := newJoinPlan(left.Columns, right.Columns, "id", "id", joinType, JoinOptions{})
			if err != nil {
				t.Fatal(err)
			}
			for where, memory := range map[string]int64{"in memory": 1 << 30, "on disk": 1 << 10} {
				t.Run(name+"/"+string(joinType)+"/"+where, func(t *testing.T) {
					ref, _, err := streamJoin(t.Context(), outputs, streamedSide(t, outputs, left), streamedSide(t, outputs, right), plan, memory)
					if err != nil {
						t.Fatal(err)
					}
					got := materialize(t, outputs, ref)
					if len(got.Rows) != len(want.Rows) || ref.RowCount != int64(len(want.Rows)) {
						t.Fatalf("%d rows, want %d", len(got.Rows), len(want.Rows))
					}
					for i := range want.Rows {
						if !reflect.DeepEqual(numbersAsFloats(got.Rows[i]), numbersAsFloats(want.Rows[i])) {
							t.Fatalf("row %d is %v, want %v", i, got.Rows[i], want.Rows[i])
						}
					}
				})
			}
		}
	}
}

// Rows without a key are left out unless the join keeps them, and are then
// spread like the others. A partition is gone from the disk once it was read.
func TestTheSplitOfAJoinOnColumns(t *testing.T) {
	outputs := joinTestOutputs(t)
	data := &common.DataSet{Columns: []string{"id"}}
	for i := range 100 {
		row := common.DataRow{"id": nil}
		if i < 40 {
			row["id"] = int64(i)
		}
		data.Rows = append(data.Rows, row)
	}
	for keepNulls, want := range map[bool]int{true: 100, false: 40} {
		records, err := openJoinRecords(outputs, streamedSide(t, outputs, data), data.Columns)
		if err != nil {
			t.Fatal(err)
		}
		defer records.Close()
		s := &columnJoinSpill{dir: t.TempDir(), seed: maphash.MakeSeed()}
		side := &splitSide{names: []string{"id", "at"}}
		if err := s.split(t.Context(), side, records, 4, "id", keepNulls); err != nil {
			t.Fatal(err)
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if err := side.drain(canceled, 0, func(sideColumns, int64) error { return nil }); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled: %v", err)
		}
		total := 0
		for i, spool := range side.spools {
			nulls := 0
			if err := side.drain(t.Context(), i, func(columns sideColumns, _ int64) error {
				total += columns["id"].Len()
				nulls += columns["id"].NullN()
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if keepNulls && nulls != 15 {
				t.Errorf("partition %d has %d of the 60 rows without a key", i, nulls)
			}
			if _, err := os.Stat(spool.file.Name()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("partition %d is still on disk: %v", i, err)
			}
		}
		if total != want {
			t.Errorf("%d rows, want %d", total, want)
		}
	}
}

// The positions that a join on disk adds to the columns have names of their own.
func TestAJoinOnDiskOfColumnsNamedLikeItsPositions(t *testing.T) {
	outputs := joinTestOutputs(t)
	left := &common.DataSet{Columns: []string{"id", "left position"}, Rows: []common.DataRow{
		{"id": int64(2), "left position": "a"}, {"id": int64(1), "left position": "b"}, {"id": nil, "left position": "c"}}}
	right := &common.DataSet{Columns: []string{"id", "right position", "left position_"}, Rows: []common.DataRow{
		{"id": int64(1), "right position": "d", "left position_": "e"}, {"id": int64(3), "right position": "f", "left position_": "g"}}}
	want, err := JoinDatasetsWithOptions(left, right, "id", "id", JoinFull, JoinOptions{})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := newJoinPlan(left.Columns, right.Columns, "id", "id", JoinFull, JoinOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ref, partitions, err := streamJoin(t.Context(), outputs, streamedSide(t, outputs, left), streamedSide(t, outputs, right), plan, 1)
	if err != nil || partitions == 0 {
		t.Fatalf("%d partitions, error %v", partitions, err)
	}
	if got := materialize(t, outputs, ref); !reflect.DeepEqual(got.Rows, want.Rows) || !slices.Equal(got.Columns, want.Columns) {
		t.Errorf("%q %v, want %q %v", got.Columns, got.Rows, want.Columns, want.Rows)
	}
}

// One left row can match more rows than fit in memory, so the output goes out
// in batches.
func TestAJoinOnColumnsWritesBatches(t *testing.T) {
	outputs := joinTestOutputs(t)
	one := &common.DataSet{Columns: []string{"id"}, Rows: []common.DataRow{{"id": int64(1)}}}
	many := &common.DataSet{Columns: one.Columns, Rows: slices.Repeat(one.Rows, 2*joinBatchRows+5)}
	plan, err := newJoinPlan(one.Columns, many.Columns, "id", "id", JoinInner, JoinOptions{})
	if err != nil {
		t.Fatal(err)
	}
	records := func(data *common.DataSet) *joinRecords {
		r, err := openJoinRecords(outputs, streamedSide(t, outputs, data), data.Columns)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		return r
	}
	table, err := newJoinTable(records(many).all(t.Context()), plan)
	if err != nil {
		t.Fatal(err)
	}
	var sizes []int
	output := &joinedColumns{plan: plan, right: table, write: func(batch rowBatch) error {
		sizes = append(sizes, len(batch.Rows))
		return nil
	}}
	if err := records(one).each(t.Context(), output.probe); err != nil {
		t.Fatal(err)
	}
	if want := []int{joinBatchRows, joinBatchRows, 5}; !slices.Equal(sizes, want) {
		t.Errorf("batches of %v rows, want %v", sizes, want)
	}
}

// numbersAsFloats makes 5 and 5.0 the same, which they are in every codec.
func numbersAsFloats(row common.DataRow) common.DataRow {
	out := make(common.DataRow, len(row))
	for column, value := range row {
		if n, ok := value.(int64); ok {
			value = float64(n)
		}
		out[column] = value
	}
	return out
}

// What the columns cannot do goes on as rows, and an input that cannot be read
// is an error.
func TestAJoinThatIsNotOnColumns(t *testing.T) {
	outputs := joinTestOutputs(t)
	small := &common.DataSet{Columns: []string{"id"}, Rows: []common.DataRow{{"id": int64(1)}, {"id": int64(2)}}}
	stored := streamedSide(t, outputs, small)
	plan, err := newJoinPlan([]string{"id"}, []string{"id"}, "id", "id", JoinInner, JoinOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var content bytes.Buffer
	schema := arrow.NewSchema([]arrow.Field{{Name: "id", Type: arrow.FixedWidthTypes.Date32}}, nil)
	dates := oneRecord(t, arrow.FixedWidthTypes.Date32, func(b array.Builder) { b.(*array.Date32Builder).Append(1) })
	w := ipc.NewWriter(&content, ipc.WithSchema(schema))
	if err := errors.Join(w.Write(array.NewRecordBatch(schema, dates.Columns(), 1)), w.Close()); err != nil {
		t.Fatal(err)
	}
	blob, err := outputs.blobs.Put(t.Context(), "run", &content, artifact.PutOptions{MediaType: artifact.MediaTypeArrowIPC})
	if err != nil {
		t.Fatal(err)
	}
	dated := joinSide{ref: &artifact.DatasetRef{ArtifactRef: *blob, Format: artifact.FormatArrowIPC, Columns: []string{"id"}, RowCount: 1}}
	mixed := joinSide{data: &common.DataSet{Columns: []string{"id"}, Rows: []common.DataRow{{"id": int64(1)}, {"id": "1"}}}}

	need := 2*joinIndexBytes + 2*stored.ref.SizeBytes
	if _, partitions, err := joinOnColumns(t.Context(), outputs, stored, stored, plan, need); err != nil || partitions != 0 {
		t.Errorf("a side that fits was split into %d, %v", partitions, err)
	}
	for name, c := range map[string]struct {
		left, right joinSide
		memory      int64
		want        bool
	}{
		"fits":           {stored, stored, need, true},
		"does not fit":   {stored, stored, need - 1, true}, // on disk
		"a type of rows": {stored, dated, 1 << 30, false},
		"on the left":    {dated, stored, 1 << 30, false},
		"mixed values":   {stored, mixed, 1 << 30, false},
	} {
		ref, partitions, err := joinOnColumns(t.Context(), outputs, c.left, c.right, plan, c.memory)
		if err != nil || (ref != nil) != c.want {
			t.Errorf("%s: %v, %v", name, ref != nil, err)
		}
		if (partitions > 0) != (name == "does not fit") {
			t.Errorf("%s: %d partitions", name, partitions)
		}
	}

	// A script that returns a table without rows leaves such a stream.
	content.Reset()
	if err := ipc.NewWriter(&content, ipc.WithSchema(arrow.NewSchema([]arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64}}, nil))).Close(); err != nil {
		t.Fatal(err)
	}
	noRows, err := storeTable(outputs, &content, nil)
	if err != nil || noRows.Format != artifact.FormatArrowIPC || noRows.RowCount != 0 {
		t.Fatalf("%+v, %v", noRows, err)
	}
	for name, sides := range map[string][2]joinSide{"left": {{ref: noRows}, stored}, "right": {stored, {ref: noRows}}} {
		full, err := newJoinPlan([]string{"id"}, []string{"id"}, "id", "id", JoinFull, JoinOptions{})
		if err != nil {
			t.Fatal(err)
		}
		ref, _, err := streamJoin(t.Context(), outputs, sides[0], sides[1], full, 1<<30)
		if err != nil {
			t.Fatal(err)
		}
		if got := readBack(t, outputs, ref); !reflect.DeepEqual(got, small.Rows) {
			t.Errorf("without rows on the %s: %v", name, got)
		}
	}

	lost := stored
	ref := *stored.ref
	ref.Checksum = "sha256:" + strings.Repeat("0", 64)
	lost.ref = &ref
	for name, sides := range map[string][2]joinSide{"left": {lost, stored}, "right": {stored, lost}} {
		if ref, _, err := joinOnColumns(t.Context(), outputs, sides[0], sides[1], plan, 1<<30); err == nil || ref != nil {
			t.Errorf("a %s side that changed in the store: %v, %v", name, ref, err)
		}
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := joinOnColumns(canceled, outputs, stored, stored, plan, 1<<30); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
}
