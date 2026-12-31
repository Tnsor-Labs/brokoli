package engine

import (
	"fmt"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// BenchmarkStreamJoin gives each of a million stored orders the columns of its
// customer.
func BenchmarkStreamJoin(b *testing.B) {
	outputs := newNodeOutputs(artifact.NewLocalDiskStore(b.TempDir()), "bench", 1)
	orders := storeMadeRows(b, outputs, []string{"id", "customer_id", "amount", "quantity", "note"}, 1_000_000, func(i int) common.DataRow {
		return common.DataRow{"id": int64(i), "customer_id": int64(i * 7919 % 60_000), "amount": float64(i) + 0.25, "quantity": int64(i % 9), "note": fmt.Sprintf("order %d", i)}
	})
	customers := storeMadeRows(b, outputs, []string{"customer_id", "name", "country", "credit"}, 50_000, func(i int) common.DataRow {
		return common.DataRow{"customer_id": int64(i), "name": fmt.Sprintf("customer %d", i), "country": "MZ", "credit": float64(i) / 4}
	})
	for _, joinType := range []JoinType{JoinInner, JoinLeft} {
		b.Run(string(joinType), func(b *testing.B) {
			plan, err := newJoinPlan(orders.Columns, customers.Columns, "customer_id", "customer_id", joinType, JoinOptions{})
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				ref, _, err := streamJoin(b.Context(), outputs, joinSide{ref: orders}, joinSide{ref: customers}, plan, workMemoryBytes)
				if err != nil {
					b.Fatal(err)
				}
				b.ReportMetric(float64(ref.RowCount), "rows")
			}
		})
	}
}

// BenchmarkStreamJoinOnDisk joins two inputs of a million rows, which do not fit
// in memory.
func BenchmarkStreamJoinOnDisk(b *testing.B) {
	const rows = 1_000_000
	outputs := newNodeOutputs(artifact.NewLocalDiskStore(b.TempDir()), "bench", 1)
	orders := storeMadeRows(b, outputs, []string{"id", "customer_id", "amount", "note"}, rows, func(i int) common.DataRow {
		return common.DataRow{"id": int64(i), "customer_id": int64(i * 7919 % rows), "amount": float64(i) + 0.25, "note": fmt.Sprintf("order %d", i)}
	})
	customers := storeMadeRows(b, outputs, []string{"customer_id", "name", "email", "about"}, rows, func(i int) common.DataRow {
		return common.DataRow{"customer_id": int64(i), "name": fmt.Sprintf("customer %d", i), "email": fmt.Sprintf("c%d@example.com", i), "about": "somebody who buys things from time to time"}
	})
	plan, err := newJoinPlan(orders.Columns, customers.Columns, "customer_id", "customer_id", JoinInner, JoinOptions{})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		ref, partitions, err := streamJoin(b.Context(), outputs, joinSide{ref: orders}, joinSide{ref: customers}, plan, workMemoryBytes)
		if err != nil || partitions == 0 || ref.RowCount != rows {
			b.Fatal(partitions, err)
		}
	}
}

// storeMadeRows stores n rows that row makes.
func storeMadeRows(tb testing.TB, outputs *nodeOutputs, columns []string, n int, row func(i int) common.DataRow) *artifact.DatasetRef {
	tb.Helper()
	ref, err := outputs.PutStream(func(emit func(*common.DataSet) error) error {
		for from := 0; from < n; from += 1000 {
			batch := &common.DataSet{Columns: columns}
			for i := from; i < min(from+1000, n); i++ {
				batch.Rows = append(batch.Rows, row(i))
			}
			if err := emit(batch); err != nil {
				return err
			}
		}
		return nil
	}, func() []string { return columns })
	if err != nil {
		tb.Fatal(err)
	}
	return ref
}
