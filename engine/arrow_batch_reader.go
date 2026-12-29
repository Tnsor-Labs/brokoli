package engine

// Streaming Arrow IPC datasets (ADR-033 section 8, ADR-012's DatasetRef).
//
// The materializing read path got Arrow first, and measured 6-8x faster
// than NDJSON there. But that path is capped -- maxTaskDatasetBytes and
// maxTaskDatasetRows stop it well before the sizes where a columnar
// transport matters most, on purpose, because it holds the whole
// DataSet in memory. Real volume travels a different route: above
// DefaultStreamThresholdBytes a dataset becomes an artifact.DatasetRef
// and is consumed in bounded batches, which is how a million rows fit
// through a worker that could never hold them at once.
//
// That route was NDJSON-only, so the format's advantage stopped exactly
// where the data got big. This is the same decode win applied there.
//
// Arrow IPC is natively a sequence of record batches, so the mapping is
// direct: one Arrow record batch becomes one batch of rows, and the
// reader's memory profile is the producer's batch size rather than
// anything chosen here. Rows are still materialized into
// common.DataRow, exactly as the NDJSON reader does -- that boxing is a
// cost both formats pay, and the measurement showed it was never what
// separated them. Avoiding it entirely would mean a columnar DataSet,
// which is a change to the engine's data model rather than to a codec.

import (
	"fmt"
	"io"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// ArrowBatchReader is the arrow-ipc counterpart of NDJSONBatchReader,
// and deliberately mirrors its contract: Next returns io.EOF when the
// stream is exhausted, an empty stream yields io.EOF immediately, and
// Columns reports the order rows are keyed by.
type ArrowBatchReader struct {
	src     io.Reader
	rdr     *ipc.Reader
	columns []string
	err     error

	reuseRows bool
	rows      []common.DataRow // the ones to use again
	first     int              // see FirstRows, 0 for all
	cells     []bool           // see PickCells, nil for all
}

// NewArrowBatchReader wraps r, which must contain an Arrow IPC stream.
//
// columns, when non-empty, is the caller's declared order (a
// DatasetRef.Columns); it is used verbatim so a ref's recorded order
// wins over the file's, matching NewNDJSONBatchReader. Otherwise the
// schema's field order is used, which -- unlike NDJSON, where order has
// to be recovered from a map and is lost -- Arrow actually carries.
func NewArrowBatchReader(r io.Reader, columns []string) (*ArrowBatchReader, error) {
	rdr, err := ipc.NewReader(r, ipc.WithAllocator(memory.DefaultAllocator))
	if err != nil {
		return nil, fmt.Errorf("not a readable arrow ipc stream: %w", err)
	}
	b := &ArrowBatchReader{src: r, rdr: rdr, columns: columns}
	if len(b.columns) == 0 {
		for _, f := range rdr.Schema().Fields() {
			b.columns = append(b.columns, f.Name)
		}
	}
	return b, nil
}

// ReuseRows makes Next fill the rows of the batch before again, for a caller
// that keeps none of them.
func (b *ArrowBatchReader) ReuseRows() { b.reuseRows = true }

// reuseRows is ReuseRows for a reader of any format.
func reuseRows(batches DatasetBatchReader) {
	if typed, ok := batches.(interface{ ReuseRows() }); ok {
		typed.ReuseRows()
	}
}

// FirstRows is for a caller that wants the first n rows of the stream and
// nothing after them: Next makes rows of no more than n of a batch.
func (b *ArrowBatchReader) FirstRows(n int) { b.first = n }

// firstRows is FirstRows for a reader of any format.
func firstRows(batches DatasetBatchReader, n int) {
	if typed, ok := batches.(interface{ FirstRows(n int) }); ok {
		typed.FirstRows(n)
	}
}

// PickCells implements columnarReader.
func (b *ArrowBatchReader) PickCells(pick func(*arrow.Schema) []bool) {
	b.cells = pick(b.rdr.Schema())
}

// Record implements columnarReader.
func (b *ArrowBatchReader) Record() arrow.RecordBatch { return b.rdr.RecordBatch() }

// Next returns the next record batch as rows, or io.EOF when the stream
// ends.
func (b *ArrowBatchReader) Next() (*common.DataSet, error) {
	if b.err != nil {
		return nil, b.err
	}
	if !b.rdr.Next() {
		b.err = io.EOF
		if err := arrowStreamEnd(b.rdr, b.src); err != nil {
			b.err = fmt.Errorf("arrow batch decode: %w", err)
		}
		return nil, b.err
	}
	rows, err := b.rowsOf(b.rdr.RecordBatch())
	if err != nil {
		b.err = err
		return nil, err
	}
	if len(rows) == 0 {
		// A zero-row batch is legal in Arrow and is not the end of the
		// stream; skip it rather than reporting EOF early.
		return b.Next()
	}
	return &common.DataSet{Columns: b.columns, Rows: rows}, nil
}

func (b *ArrowBatchReader) rowsOf(rec arrow.RecordBatch) ([]common.DataRow, error) {
	// Field order comes from the schema, but the caller's declared
	// columns may name them in a different order; index by schema
	// position and key by the caller's name for that position, so a
	// ref's Columns stays authoritative without reordering the data.
	schemaNames := make([]string, rec.NumCols())
	for i, f := range b.rdr.Schema().Fields() {
		if i < len(schemaNames) {
			schemaNames[i] = f.Name
		}
	}

	wanted := int(rec.NumRows())
	if b.first > 0 {
		wanted = min(wanted, b.first)
	}
	rows := make([]common.DataRow, 0, wanted)
	for i := range wanted {
		row := b.newRow(i, int(rec.NumCols()))
		for c, col := range rec.Columns() {
			if b.cells != nil && !b.cells[c] {
				continue
			}
			v, err := arrowValue(col, i)
			if err != nil {
				return nil, fmt.Errorf("arrow batch decode: column %q: %w", schemaNames[c], err)
			}
			row[schemaNames[c]] = v
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// newRow returns an empty row to be the one at index i of a batch.
func (b *ArrowBatchReader) newRow(i, columns int) common.DataRow {
	if i < len(b.rows) {
		clear(b.rows[i])
		return b.rows[i]
	}
	row := make(common.DataRow, columns)
	if b.reuseRows {
		b.rows = append(b.rows, row)
	}
	return row
}

// arrowStreamEnd is the error a finished rdr ended with, if any. It reads src
// to its end first. An Arrow stream ends at its own mark, or wherever it was
// cut between two batches, and a store compares the checksum only at the end
// of the content.
func arrowStreamEnd(rdr *ipc.Reader, src io.Reader) error {
	if err := rdr.Err(); err != nil && err != io.EOF {
		return err
	}
	if src == nil {
		return nil // more follows: see arrowPartsReader
	}
	_, err := io.Copy(io.Discard, src)
	return err
}

// Columns reports the column order this reader keys rows by.
func (b *ArrowBatchReader) Columns() []string { return b.columns }

// Release frees the Arrow reader's buffers. Callers that finish early
// must call it; the io.Closer returned alongside the reader handles the
// underlying blob.
func (b *ArrowBatchReader) Release() { b.rdr.Release() }

// DatasetBatchReader is what OpenBatches hands back: bounded batches of
// rows, whichever encoding the ref names.
//
// An interface rather than a concrete type because the format is now a
// property of the data, not of the code path -- callers stream batches
// and should not care which codec produced them, which is exactly
// ADR-033 section 8's rule that transport choice "does not change the
// logical dataset contract".
type DatasetBatchReader interface {
	// Next returns the next batch, or io.EOF when the stream ends.
	Next() (*common.DataSet, error)
	// Columns reports the order rows are keyed by.
	Columns() []string
}

var (
	_ DatasetBatchReader = (*NDJSONBatchReader)(nil)
	_ DatasetBatchReader = (*ArrowBatchReader)(nil)
)
