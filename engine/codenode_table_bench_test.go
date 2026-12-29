package engine

import (
	"fmt"
	"os/exec"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// BenchmarkScriptOnATable is the same step on rows and on a table, from the
// store to the store.
func BenchmarkScriptOnATable(b *testing.B) {
	if err := exec.Command("python3", "-c", "import pyarrow").Run(); err != nil {
		b.Skip("python3 has no pyarrow")
	}
	const count = 200_000
	outputs := newNodeOutputs(artifact.NewLocalDiskStore(b.TempDir()), "bench", 1)
	columns := []string{"id", "customer", "amount", "quantity", "country", "status", "paid", "created_at"}
	ref, err := outputs.PutStream(func(emit func(*common.DataSet) error) error {
		for start := 0; start < count; start += streamBatchRows {
			batch := &common.DataSet{Columns: columns}
			for i := start; i < start+streamBatchRows; i++ {
				batch.Rows = append(batch.Rows, common.DataRow{"id": int64(i), "customer": fmt.Sprintf("customer-%d", i%5000),
					"amount": float64(i%9000) + 0.25, "quantity": int64(i % 7), "country": "MZ", "status": "shipped", "paid": i%3 == 0,
					"created_at": "2026-12-29T10:00:00Z"})
			}
			if err := emit(batch); err != nil {
				return err
			}
		}
		return nil
	}, func() []string { return columns })
	if err != nil {
		b.Fatal(err)
	}
	for name, config := range map[string]map[string]any{
		"rows": {"timeout": 300, "script": `
for r in rows:
    r["total"] = r["amount"] * r["quantity"]
output_data = {"columns": columns + ["total"], "rows": rows}`},
		"table": {"timeout": 300, "input_as": "table", "script": `
import pyarrow.compute as pc
output_data = rows.append_column("total", pc.multiply(rows["amount"], rows["quantity"]))`},
	} {
		b.Run(name, func(b *testing.B) {
			r := &Runner{}
			for b.Loop() {
				res, err := r.runCodeStreamed(b.Context(), models.Node{ID: "code", Type: models.NodeTypeCode, Config: config}, ref, outputs)
				if err != nil {
					b.Fatal(err)
				}
				if res.outputRef == nil || res.outputRef.RowCount != count {
					b.Fatalf("%+v", res)
				}
			}
		})
	}
}
