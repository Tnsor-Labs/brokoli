package engine

import (
	"bytes"
	"context"
	"fmt"

	"github.com/Tnsor-Labs/brokoli/extensions"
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

// What follows calls the engine without a context, or with the defaults of a
// setting that a test does not care about.

func QueryDatabase(uri, query string, args ...any) (*common.DataSet, error) {
	return QueryDatabaseContext(context.Background(), uri, query, args...)
}

func StreamQueryDatabase(ctx context.Context, uri, query string, batchSize int, emit func(*common.DataSet) error) ([]string, int64, error) {
	return streamQueryDatabase(ctx, uri, query, nil, batchSize, emit)
}

func ExecuteSQL(uri, sqlStatements string) (int64, error) {
	return ExecuteSQLContext(context.Background(), uri, sqlStatements)
}

func ExecuteCodeNode(script string, input *common.DataSet, nodeConfig map[string]any, runParams map[string]string, taskParams map[string]any, timeoutSec int) (*common.DataSet, string, error) {
	return ExecuteCodeNodeContext(context.Background(), script, input, nodeConfig, runParams, taskParams, timeoutSec)
}

func ExecuteInstanceWorkOrder(wo *extensions.InstanceWorkOrder) (*common.DataSet, error) {
	return ExecuteInstanceWorkOrderResolving(context.Background(), wo, nil)
}

func JoinDatasets(left, right *common.DataSet, leftKey, rightKey string, joinType JoinType) (*common.DataSet, error) {
	return JoinDatasetsWithOptions(left, right, leftKey, rightKey, joinType, JoinOptions{CollisionPolicy: JoinCollisionPrefix})
}
