package engine

import (
	"context"
	"fmt"
	"io"
	"iter"
	"os/exec"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
)

// BenchmarkScriptOnATable is the same step on rows and on a table, from the
// store to the store.
func BenchmarkScriptOnATable(b *testing.B) {
	if err := exec.Command("python3", "-c", "import pyarrow").Run(); err != nil {
		b.Skip("python3 has no pyarrow")
	}
	outputs, ref := storedOrders(b, orders)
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
				if res.outputRef == nil || res.outputRef.RowCount != orders {
					b.Fatalf("%+v", res)
				}
			}
		})
	}
}

const orders = 200_000

// storedOrders is a table of eight columns in the store.
func storedOrders(b *testing.B, count int) (*nodeOutputs, *artifact.DatasetRef) {
	b.Helper()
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
	return outputs, ref
}

// BenchmarkTableForAWorker is the way of a table from the store of the server to
// the file of a task on another machine, without the network.
func BenchmarkTableForAWorker(b *testing.B) {
	outputs, ref := storedOrders(b, orders)
	blobs := artifact.NewLocalDiskStore(b.TempDir())
	for _, as := range []string{inputAsRows, inputAsTable} {
		b.Run("sent as "+as, func(b *testing.B) {
			var sent *artifact.ArtifactRef
			for b.Loop() {
				digest, format, err := spillTaskInput(b.Context(), blobs, "run", inputInStore(outputs, ref), as)
				if err != nil {
					b.Fatal(err)
				}
				blob, err := blobs.ResolveDigest("run", digest)
				if err != nil {
					b.Fatal(err)
				}
				open := func() (io.ReadCloser, error) { return blobs.Open(b.Context(), blob) }
				there := &taskInput{columns: ref.Columns, count: ref.RowCount, rows: func(context.Context) iter.Seq2[common.DataRow, error] {
					rc, err := open()
					if err != nil {
						b.Fatal(err)
					}
					b.Cleanup(func() { rc.Close() })
					return readNDJSONRows(rc)
				}}
				if format != "" {
					there = inputInStore(&nodeOutputs{blobs: blobs}, &artifact.DatasetRef{ArtifactRef: *blob, Format: format, Columns: ref.Columns, RowCount: ref.RowCount})
				}
				staged, err := there.stageAs(b.Context(), inputAsTable, b.TempDir(), "input", taskinterface.PortValue{})
				if err != nil || staged.Codec != CodecArrowIPC {
					b.Fatalf("%+v, %v", staged, err)
				}
				sent = blob
			}
			rc, err := blobs.Open(b.Context(), sent)
			if err != nil {
				b.Fatal(err)
			}
			defer rc.Close()
			size, err := io.Copy(io.Discard, rc)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportMetric(float64(size), "sent-bytes")
		})
	}
}
