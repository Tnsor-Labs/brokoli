package engine

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// storeIn stores the batches in the format that codec asks for.
func storeIn(t *testing.T, codec string, columns []string, batches []*common.DataSet) (*nodeOutputs, *artifact.DatasetRef) {
	t.Helper()
	t.Setenv(streamCodecEnv, codec)
	outputs := streamOutputs(t)
	ref, err := outputs.PutStream(emitBatches(batches...), func() []string { return columns })
	if err != nil {
		t.Fatal(err)
	}
	return outputs, ref
}

// withoutNulls drops cells that are null, since a row of JSON need not have
// them and a row of Arrow always does.
func withoutNulls(rows []common.DataRow) []common.DataRow {
	for _, row := range rows {
		for column, v := range row {
			if v == nil {
				delete(row, column)
			}
		}
	}
	return rows
}

// stagedLines is what a script or a task gets for a stored dataset.
func stagedLines(t *testing.T, o *nodeOutputs, ref *artifact.DatasetRef) string {
	t.Helper()
	rc, err := o.blobs.Open(t.Context(), &ref.ArtifactRef)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	var b bytes.Buffer
	if err := writeRefAsNDJSON(ref, rc, &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// The format of each stream, and that no row is lost where it changes.
func TestAColumnMayChangeTypeInAStream(t *testing.T) {
	columns := []string{"id", "v", "after"}
	for name, tc := range map[string]struct {
		format string
		values []any // three for each batch
	}{
		"one type":                         {artifact.FormatArrowIPC, []any{int64(1), int64(2), int64(3), int64(4), nil, int64(6)}},
		"no values at all":                 {artifact.FormatArrowIPC, []any{nil, nil, nil, nil, nil, nil}},
		"no values, then a text":           {artifact.FormatArrowIPC, []any{nil, nil, nil, nil, "x", "y"}},
		"no values, then a number":         {artifact.FormatArrowParts, []any{nil, nil, nil, nil, int64(5), int64(6)}},
		"whole, then fractional":           {artifact.FormatArrowParts, []any{int64(1), int64(2), int64(3), int64(4), 5.5, int64(6)}},
		"fractional, then whole":           {artifact.FormatArrowIPC, []any{1.5, int64(2), int64(3), int64(4), int64(5), 6.5}},
		"fractional, then a large integer": {artifact.FormatArrowParts, []any{1.5, 2.5, int64(3), int64(4), int64(1)<<53 + 1, int64(6)}},
		"a number, then a text":            {artifact.FormatArrowParts, []any{int64(1), int64(2), int64(3), int64(4), "n/a", int64(6)}},
		"a number, then a list":            {artifact.FormatArrowParts, []any{int64(1), int64(2), int64(3), int64(4), []any{"a"}, int64(6)}},
		"a number, then bytes":             {artifact.FormatArrowPartsBytes, []any{int64(1), int64(2), int64(3), int64(4), common.Binary("\xff\x00"), int64(6)}},
		"three types":                      {artifact.FormatArrowParts, []any{nil, nil, nil, int64(4), int64(5), 6.5, "x", "y", int64(9)}},
		"a list at first":                  {artifact.FormatNDJSON, []any{[]any{"a"}, int64(2), int64(3)}},
	} {
		t.Run(name, func(t *testing.T) {
			var batches []*common.DataSet
			var want []common.DataRow
			for i, v := range tc.values {
				if i%3 == 0 {
					batches = append(batches, &common.DataSet{Columns: columns})
				}
				batch := batches[len(batches)-1]
				batch.Rows = append(batch.Rows, common.DataRow{"id": int64(i), "v": v, "after": "x"})
				want = append(want, common.DataRow{"id": int64(i), "v": v, "after": "x"})
			}
			o, ref := storeIn(t, "", columns, batches)
			if ref.Format != tc.format || ref.RowCount != int64(len(want)) {
				t.Errorf("stored %d rows as %s, want %d as %s", ref.RowCount, ref.Format, len(want), tc.format)
			}
			if got := readBack(t, o, ref); !reflect.DeepEqual(got, want) {
				t.Errorf("read  %v\nwrote %v", got, want)
			}
			whole, err := ReadDataset(t.Context(), o.blobs, ref)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(whole.Rows, want) || !reflect.DeepEqual(whole.Columns, columns) {
				t.Errorf("read as a whole: %v %v", whole.Columns, whole.Rows)
			}
			plain, plainRef := storeIn(t, artifact.FormatNDJSON, columns, batches)
			if got, want := stagedLines(t, o, ref), stagedLines(t, plain, plainRef); got != want {
				t.Errorf("a script gets\n%swant\n%s", got, want)
			}
		})
	}
}

// Whatever comes, in whatever order: a stream reads the same as if all of it
// were JSON.
func TestAStreamOfAnyTypesReadsLikeJSON(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	kinds := []func() any{
		func() any { return nil },
		func() any { return rng.Int64N(1000) },
		func() any { return rng.Int64() },
		func() any { return float64(rng.IntN(100)) },
		func() any { return rng.Float64() },
		func() any { return rng.IntN(2) == 0 },
		func() any { return fmt.Sprint("text ", rng.IntN(100)) },
		func() any { return time.Unix(rng.Int64N(1e9), 0).UTC() },
		func() any { return common.Binary([]byte{0xff, byte(rng.IntN(256))}) },
		func() any { return []any{"a", rng.Int64N(9)} },
	}
	formats := map[string]int{}
	for round := range 400 {
		columns := []string{"a", "b", "c", "d"}[:1+rng.IntN(4)]
		kind := make([]int, len(columns))
		var batches []*common.DataSet
		for range 1 + rng.IntN(8) {
			for i := range kind {
				if rng.IntN(4) == 0 { // most columns keep their type
					kind[i] = rng.IntN(len(kinds))
				}
			}
			batch := &common.DataSet{Columns: columns}
			if rng.IntN(30) == 0 {
				batch.Columns = append([]string{"new"}, columns...)
			}
			for range rng.IntN(6) {
				row := common.DataRow{}
				for i, column := range columns {
					if v := kinds[kind[i]](); rng.IntN(5) > 0 {
						row[column] = v
					}
				}
				if len(batch.Columns) > len(columns) {
					row["new"] = "here"
				}
				batch.Rows = append(batch.Rows, row)
			}
			batches = append(batches, batch)
		}
		o, ref := storeIn(t, "", columns, batches)
		plain, plainRef := storeIn(t, artifact.FormatNDJSON, columns, batches)
		formats[ref.Format]++
		got, want := withoutNulls(readBack(t, o, ref)), withoutNulls(readBack(t, plain, plainRef))
		if !reflect.DeepEqual(got, want) || ref.RowCount != plainRef.RowCount {
			t.Fatalf("round %d, %s:\ngot  %v\nwant %v", round, ref.Format, got, want)
		}
	}
	for _, format := range []string{artifact.FormatArrowIPC, artifact.FormatArrowParts, artifact.FormatArrowPartsBytes, artifact.FormatNDJSON} {
		if formats[format] == 0 {
			t.Errorf("no round was stored as %s: %v", format, formats)
		}
	}
}

// Columns that go back and forth must not make a part of every batch, and what
// Arrow can hold must not end up as JSON.
func TestThereAreFewParts(t *testing.T) {
	const batches = 200
	for name, tc := range map[string]struct {
		row   func(i int) common.DataRow
		parts int
		rest  bool // is JSON
	}{
		"whole and fractional": {func(i int) common.DataRow { return common.DataRow{"a": float64(i) / 2, "b": int64(i)} }, 1, false},
		"whole at first":       {func(i int) common.DataRow { return common.DataRow{"a": []any{int64(i), 1.5}[i%2], "b": nil} }, 2, false},
		"values by turns": {func(i int) common.DataRow {
			return []common.DataRow{{"a": int64(i), "b": nil}, {"a": nil, "b": int64(i)}}[i%2]
		}, 2, false},
		"another column starts among whole numbers": {func(i int) common.DataRow {
			return common.DataRow{"a": []any{1.5, int64(i)}[min(i, 1)], "b": []any{nil, int64(i)}[min(i, 1)]}
		}, 2, false},
		"too large by turns": {func(i int) common.DataRow { return common.DataRow{"a": []any{1.5, int64(1)<<60 + 1}[i%2], "b": "x"} }, 1, true},
		"texts by turns":     {func(i int) common.DataRow { return common.DataRow{"a": []any{int64(i), "x"}[i%2], "b": "x"} }, 1, true},
		"columns by turns":   {func(i int) common.DataRow { return []common.DataRow{{"a": "x", "b": "x"}, {"a": "x"}}[i%2] }, 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			var in []*common.DataSet
			for i := range batches {
				row := tc.row(i)
				in = append(in, &common.DataSet{Columns: slices.Sorted(maps.Keys(row)), Rows: []common.DataRow{row}})
			}
			o, ref := storeIn(t, "", []string{"a", "b"}, in)
			rc, err := o.blobs.Open(t.Context(), &ref.ArtifactRef)
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()
			reader := newArrowPartsReader(rc, ref)
			defer reader.Release()
			rows, parts, last := 0, 0, (*ArrowBatchReader)(nil)
			for {
				batch, err := reader.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				rows += len(batch.Rows)
				if reader.arrow != nil && reader.arrow != last {
					parts, last = parts+1, reader.arrow
				}
			}
			if rows != batches || parts != tc.parts || (reader.rest != nil) != tc.rest {
				t.Errorf("%d rows in %d parts, the rest as JSON is %v; want %d in %d, %v", rows, parts, reader.rest != nil, batches, tc.parts, tc.rest)
			}
		})
	}
}

// The maps of a batch are used again in every part, for a caller that asks.
func TestPartsReuseTheirRows(t *testing.T) {
	var in []*common.DataSet
	for i := range 2 {
		ds := &common.DataSet{Columns: []string{"v"}}
		for n := range 2 * arrowRecordRows {
			ds.Rows = append(ds.Rows, common.DataRow{"v": []any{int64(n), float64(n) + 0.5}[i]})
		}
		in = append(in, ds)
	}
	o, ref := storeIn(t, "", []string{"v"}, in)
	batches, closer, err := o.OpenBatches(ref)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	batches.(*arrowPartsReader).ReuseRows()
	var first []string
	for {
		batch, err := batches.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		first = append(first, fmt.Sprintf("%p", batch.Rows[0]))
	}
	if len(first) != 4 || first[0] != first[1] || first[2] != first[3] {
		t.Errorf("the first row of each batch is at %v", first)
	}
}

// What is lost or damaged in a later part must not pass for the end.
func TestADamagedPartIsAnError(t *testing.T) {
	columns := []string{"v"}
	o, ref := storeIn(t, "", columns, []*common.DataSet{
		{Columns: columns, Rows: []common.DataRow{{"v": int64(1)}}},
		{Columns: columns, Rows: []common.DataRow{{"v": 1.5}}},
		{Columns: columns, Rows: []common.DataRow{{"v": "text"}}},
	})
	rc, err := o.blobs.Open(t.Context(), &ref.ArtifactRef)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	read := func(r io.Reader) error {
		_, err := decodeDatasetRef(r, ref)
		return err
	}
	if err := read(bytes.NewReader(stored)); err != nil {
		t.Fatal(err)
	}
	second := bytes.LastIndex(stored, []byte{0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0}) - 20
	for name, cut := range map[string]int{"in the second part": second, "in the JSON": len(stored) - 4} {
		if err := read(bytes.NewReader(stored[:cut])); err == nil {
			t.Errorf("cut %s and read without an error", name)
		}
	}
	lost := errors.New("the store went away")
	if err := read(io.MultiReader(bytes.NewReader(stored), iotest.ErrReader(lost))); !errors.Is(err, lost) {
		t.Errorf("a store that fails at the end: %v", err)
	}
}
