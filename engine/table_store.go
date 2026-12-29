package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// storeTable puts one Arrow stream, which user code has written, into outputs
// once contract has accepted its rows. A stream with the types that a stored
// dataset has anyway is copied; any other is read and written as rows, as if
// the code had returned those.
func storeTable(outputs *nodeOutputs, r io.Reader, contract *rowContract) (*artifact.DatasetRef, error) {
	if !outputs.spillEnabled() {
		return nil, fmt.Errorf("stream output: spilling is not enabled")
	}
	var start bytes.Buffer // what is read of r before it is known where it goes
	copied := &redirect{to: &start}
	batches, err := NewArrowBatchReader(io.TeeReader(r, copied), nil)
	if err != nil {
		return nil, err
	}
	defer batches.Release()
	if streamCodecFromEnv() == streamCodecNDJSON || !storedTypes(batches.rdr.Schema()) {
		return storeBatches(outputs, arrowTaskBatches, io.MultiReader(&start, r), contract)
	}

	pr, pw := io.Pipe()
	defer pw.CloseWithError(errors.New("the output was not read to its end"))
	type stored struct {
		ref *artifact.ArtifactRef
		err error
	}
	done := make(chan stored, 1)
	go func() {
		ref, err := outputs.blobs.Put(context.Background(), outputs.namespace, io.MultiReader(&start, pr),
			artifact.PutOptions{MediaType: artifact.MediaTypeArrowIPC})
		_ = pr.CloseWithError(err) // or the copy waits for a reader forever
		done <- stored{ref, err}
	}()
	copied.to = pw
	rows, err := checkTable(batches, contract)
	_ = pw.CloseWithError(err)
	put := <-done
	// Either side can fail first, and the other then fails on the pipe.
	if err != nil && (put.err == nil || errors.Is(put.err, err)) {
		return nil, err
	}
	if put.err != nil {
		return nil, fmt.Errorf("store output: %w", put.err)
	}
	return &artifact.DatasetRef{ArtifactRef: *put.ref, Format: artifact.FormatArrowIPC, Columns: batches.Columns(), RowCount: rows}, nil
}

// checkTable reads the stream to its end and returns how many rows it has. What
// reads it later takes its offsets for true, so they are checked here.
func checkTable(batches *ArrowBatchReader, contract *rowContract) (rows int64, err error) {
	batches.ReuseRows()
	for batches.rdr.Next() {
		record := batches.rdr.RecordBatch()
		if err := validRecord(record); err != nil {
			return rows, fmt.Errorf("batch after row %d: %w", rows, err)
		}
		if contract != nil {
			checked, err := batches.rowsOf(record)
			if err != nil {
				return rows, err
			}
			for i, row := range checked {
				if err := contract.check(rows+int64(i), row); err != nil {
					return rows, err
				}
			}
		}
		rows += record.NumRows()
	}
	return rows, arrowStreamEnd(batches.rdr, batches.src)
}

// validRecord is ValidateRecordFull, which itself reads past the end of a text
// column whose offsets go back.
func validRecord(record arrow.RecordBatch) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("not valid Arrow data: %v", p)
		}
	}()
	return array.ValidateRecordFull(record)
}

// storedTypes reports whether every column has the type that the engine writes
// it as. See arrowTypesOf.
func storedTypes(schema *arrow.Schema) bool {
	for _, field := range schema.Fields() {
		switch field.Type.ID() {
		case arrow.BOOL, arrow.INT64, arrow.FLOAT64, arrow.STRING, arrow.BINARY:
		default:
			return false
		}
	}
	return true
}

// storeBatches puts the rows that read finds in r into outputs without holding
// them.
func storeBatches(outputs *nodeOutputs, read func(io.Reader, func(*common.DataSet) error) error, r io.Reader, contract *rowContract) (*artifact.DatasetRef, error) {
	var columns []string
	var n int64
	return outputs.PutStream(func(emit func(*common.DataSet) error) error {
		return read(r, func(batch *common.DataSet) error {
			for _, row := range batch.Rows {
				if err := contract.check(n, row); err != nil {
					return err
				}
				n++
			}
			columns = batch.Columns
			return emit(batch)
		})
	}, func() []string { return columns })
}

// redirect is a writer whose target can change.
type redirect struct{ to io.Writer }

func (w *redirect) Write(p []byte) (int, error) { return w.to.Write(p) }
