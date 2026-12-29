package engine

import (
	"fmt"
	"io"
	"reflect"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A preview has the first rows of an output, however it is stored and
// whatever the size of its batches, and no more rows are made than it needs.
func TestAPreviewReadsOnlyTheFirstRows(t *testing.T) {
	kinds := []func(i int) any{
		func(i int) any { return int64(i) }, func(i int) any { return float64(i) + 0.5 }, func(i int) any { return fmt.Sprint(i) }, func(i int) any { return i%2 == 0 },
	}
	for _, c := range []struct {
		name, codec, format string
		batches, rows       int
		changes             bool // of the type of the column, from one batch to the next
	}{
		{"one batch", "", artifact.FormatArrowIPC, 1, 500, false},
		{"small batches", "", artifact.FormatArrowIPC, 9, 20, false},
		{"fewer rows than a preview", "", artifact.FormatArrowIPC, 1, 7, false},
		{"parts", "", artifact.FormatArrowParts, 3, 20, true},
		{"parts and lines", "", artifact.FormatArrowParts, 60, 20, true},
		{"lines", "ndjson", artifact.FormatNDJSON, 3, 400, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var in []*common.DataSet
			var all []common.DataRow
			for b := range c.batches {
				kind := kinds[0]
				if c.changes {
					kind = kinds[b%len(kinds)]
				}
				ds := &common.DataSet{Columns: []string{"n", "v"}}
				for i := range c.rows {
					ds.Rows = append(ds.Rows, common.DataRow{"n": int64(len(all) + i), "v": kind(i)})
				}
				in, all = append(in, ds), append(all, ds.Rows...)
			}
			outputs, ref := storeIn(t, c.codec, []string{"n", "v"}, in)
			if ref.Format != c.format {
				t.Fatalf("stored as %s, want %s", ref.Format, c.format)
			}
			preview, err := previewFromRef(outputs, ref, 50)
			if err != nil {
				t.Fatal(err)
			}
			if want := all[:min(50, len(all))]; fmt.Sprint(preview.Rows) != fmt.Sprint(want) || !reflect.DeepEqual(preview.Columns, []string{"n", "v"}) {
				t.Errorf("preview %v of %v, want %v", preview.Rows, preview.Columns, want)
			}

			batches, closer, err := outputs.OpenBatches(ref)
			if err != nil {
				t.Fatal(err)
			}
			defer closer.Close()
			firstRows(batches, 5)
			for n := 0; ; n++ {
				batch, err := batches.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if len(batch.Rows) > 5 || n == 0 && fmt.Sprint(batch.Rows) != fmt.Sprint(all[:5]) {
					t.Fatalf("batch %d has the %d rows %v", n, len(batch.Rows), batch.Rows)
				}
			}
		})
	}
}

// Whoever wants more rows than a batch has still gets them in batches.
func TestFirstRowsMakesNoLargerBatches(t *testing.T) {
	ds := &common.DataSet{Columns: []string{"n"}}
	for i := range 2*streamBatchRows + 1 {
		ds.Rows = append(ds.Rows, common.DataRow{"n": int64(i)})
	}
	outputs, ref := storeIn(t, "ndjson", ds.Columns, []*common.DataSet{ds})
	batches, closer, err := outputs.OpenBatches(ref)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	firstRows(batches, 2*streamBatchRows)
	if batch, err := batches.Next(); err != nil || len(batch.Rows) != streamBatchRows {
		t.Errorf("a batch of %d rows, %v; want %d", len(batch.Rows), err, streamBatchRows)
	}
}

func BenchmarkPreview(b *testing.B) {
	ds := &common.DataSet{}
	for c := range 10 {
		ds.Columns = append(ds.Columns, fmt.Sprint("c", c))
	}
	for i := range streamBatchRows {
		row := common.DataRow{}
		for _, c := range ds.Columns {
			row[c] = int64(i)
		}
		ds.Rows = append(ds.Rows, row)
	}
	outputs := newNodeOutputs(artifact.NewLocalDiskStore(b.TempDir()), "r", 1)
	if err := outputs.Put("n", ds); err != nil {
		b.Fatal(err)
	}
	ref, _ := outputs.GetRef("n")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := previewFromRef(outputs, ref, 50); err != nil {
			b.Fatal(err)
		}
	}
}
