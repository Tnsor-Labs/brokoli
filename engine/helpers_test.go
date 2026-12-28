package engine

import (
	"bytes"
	"context"
	"fmt"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

func bulkWriteRows(w bulkBatchWriter, uri string, cfg SQLGenConfig, ds *common.DataSet) (int64, error) {
	return bulkWriteRowsContext(context.Background(), w, uri, cfg, ds)
}

func bulkWriteRowsContext(ctx context.Context, w bulkBatchWriter, uri string, cfg SQLGenConfig, ds *common.DataSet) (int64, error) {
	return w(ctx, uri, cfg, ds.Columns, (&wholeDataset{ds: ds}).Next)
}

// spilledCount reports how many outputs are currently held by reference.
func (o *nodeOutputs) spilledCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.spilled)
}

// arrowIPCFromRows is the Arrow IPC stream a task harness would send, with
// every value as text.
func arrowIPCFromRows(columns []string, rows []common.DataRow) ([]byte, error) {
	fields := make([]arrow.Field, 0, len(columns))
	for _, c := range columns {
		fields = append(fields, arrow.Field{Name: c, Type: arrow.BinaryTypes.String, Nullable: true})
	}
	schema := arrow.NewSchema(fields, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer b.Release()
	for _, row := range rows {
		for i, c := range columns {
			fb := b.Field(i).(*array.StringBuilder)
			v, ok := row[c]
			if !ok || v == nil {
				fb.AppendNull()
				continue
			}
			fb.Append(fmt.Sprintf("%v", v))
		}
	}
	rec := b.NewRecordBatch()
	defer rec.Release()

	var buf bytes.Buffer
	w := ipc.NewWriter(&buf, ipc.WithSchema(schema))
	if err := w.Write(rec); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
