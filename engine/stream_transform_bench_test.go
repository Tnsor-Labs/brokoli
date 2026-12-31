package engine

import (
	"fmt"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// BenchmarkStreamTransform runs rules over 200,000 rows of eight columns that
// are in the blob store.
func BenchmarkStreamTransform(b *testing.B) {
	outputs := newNodeOutputs(artifact.NewLocalDiskStore(b.TempDir()), "bench", 1)
	columns := []string{"id", "customer", "country", "note", "price", "quantity", "discount", "paid"}
	const rows = 200_000
	input, err := streamOut(outputs, func(write func(*common.DataSet) error) ([]string, error) {
		for from := 0; from < rows; from += 1000 {
			ds := &common.DataSet{Columns: columns}
			for i := from; i < from+1000; i++ {
				ds.Rows = append(ds.Rows, common.DataRow{
					"id": int64(i), "customer": fmt.Sprintf("customer %d", i%5000), "country": []string{"MZ", "PT", "BR"}[i%3],
					"note": "left at the door", "price": float64(i%900) + 0.25, "quantity": int64(i % 7), "discount": float64(i%10) / 16, "paid": i%2 == 0,
				})
			}
			if err := write(ds); err != nil {
				return nil, err
			}
		}
		return columns, nil
	})
	if err != nil {
		b.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		rules []TransformRule
	}{
		{"rename", []TransformRule{{Type: "rename_columns", Mapping: map[string]string{"note": "remark"}}}},
		{"filter", []TransformRule{{Type: "filter_rows", Condition: "quantity > 2"}}},
		{"add", []TransformRule{{Type: "add_column", Name: "total", Expression: "price * quantity"}}},
		{"aggregate", []TransformRule{{Type: "aggregate", GroupBy: []string{"country"}, AggFields: []AggField{{Column: "price", Function: "sum"}}}}},
		{"sort", []TransformRule{{Type: "sort", Columns: []string{"price"}}}},
		{"sort by text", []TransformRule{{Type: "sort", Columns: []string{"country", "customer"}, Ascending: true}}},
		{"four rules", []TransformRule{
			{Type: "filter_rows", Condition: "quantity > 2"},
			{Type: "add_column", Name: "total", Expression: "price * quantity"},
			{Type: "drop_columns", Columns: []string{"discount"}},
			{Type: "rename_columns", Mapping: map[string]string{"note": "remark"}},
		}},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			plan, ok := planTransformRules(c.rules)
			if !ok {
				b.Fatal("not a rule that streams")
			}
			for b.Loop() {
				if _, err := streamTransformToRef(b.Context(), outputs, input, plan); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/rows, "ns/row")
		})
	}
}
