package engine

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// columnSpool is a rowSpool for rows in columns, of types that canCarry allows.
type columnSpool struct {
	schema  *arrow.Schema
	file    *os.File
	buffer  *bufio.Writer
	out     *ipc.Writer
	pending *array.RecordBuilder // of add
	rows    int
}

func newColumnSpool(dir string, schema *arrow.Schema) (*columnSpool, error) {
	file, err := os.CreateTemp(dir, "columns-*")
	if err != nil {
		return nil, err
	}
	buffer := bufio.NewWriterSize(file, rowSpoolBuffer)
	return &columnSpool{
		schema: schema, file: file, buffer: buffer, out: ipc.NewWriter(buffer, ipc.WithSchema(schema)),
		pending: array.NewRecordBuilder(memory.DefaultAllocator, schema),
	}, nil
}

// write writes a batch.
func (s *columnSpool) write(columns []arrow.Array) error {
	rows := columns[0].Len()
	s.rows += rows
	return s.out.Write(array.NewRecordBatch(s.schema, columns, int64(rows)))
}

// add writes cells, the same number of each column, once there are enough for a
// batch.
func (s *columnSpool) add(columns []carriedCells) error {
	for i, column := range columns {
		appendCarried(s.pending.Field(i), column.Array, column.at)
	}
	if s.pending.Field(0).Len() < joinBatchRows {
		return nil
	}
	return s.flush()
}

func (s *columnSpool) flush() error {
	if s.pending.Field(0).Len() == 0 {
		return nil
	}
	return s.write(s.pending.NewRecordBatch().Columns())
}

// close ends the writing. The rows are in the file then, and nothing of them is
// in memory.
func (s *columnSpool) close() error {
	if err := s.flush(); err != nil {
		return err
	}
	if err := s.out.Close(); err != nil {
		return err
	}
	err := s.buffer.Flush()
	s.out, s.buffer, s.pending = nil, nil, nil
	return err
}

// discard closes the file and removes it. Doing it again does nothing.
func (s *columnSpool) discard() {
	_ = s.file.Close()
	_ = os.Remove(s.file.Name())
}

// read returns a reader of all rows, once the spool is closed.
func (s *columnSpool) read() (*columnSpoolReader, error) {
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	src := bufio.NewReaderSize(s.file, rowSpoolBuffer)
	records, err := ipc.NewReader(src, ipc.WithAllocator(memory.DefaultAllocator))
	if err != nil {
		return nil, fmt.Errorf("read columns from disk: %w", err)
	}
	return &columnSpoolReader{src: src, records: records, left: s.rows}, nil
}

type columnSpoolReader struct {
	src     io.Reader
	records *ipc.Reader
	left    int // rows that have not been read
}

// next returns the next batch, or io.EOF after the last one that was written. A
// file that ends before that is an error, never a short result.
func (r *columnSpoolReader) next() (arrow.RecordBatch, error) {
	if r.left == 0 {
		return nil, io.EOF
	}
	if !r.records.Next() {
		err := arrowStreamEnd(r.records, r.src)
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return nil, fmt.Errorf("read columns from disk: %w", err)
	}
	record := r.records.RecordBatch()
	r.left -= int(record.NumRows())
	record.Retain() // the reader releases it with its next one
	return record, nil
}

// columnBatch is a batch of rows in columns. A sort adds what they are sorted
// by.
type columnBatch struct {
	columns []arrow.Array
	keys    []keyCells
}

// placedRow is a row by its place in a batch.
type placedRow struct {
	batch *columnBatch
	row   int
}

// key is what the row has in a column of the sort.
func (r placedRow) key(column int) sortKey { return r.batch.keys[column].at(r.row) }

// rowGatherer makes columns of rows that are in many batches.
type rowGatherer []array.Builder

func newRowGatherer(schema *arrow.Schema) rowGatherer {
	var g rowGatherer
	for _, field := range schema.Fields() {
		g = append(g, array.NewBuilder(memory.DefaultAllocator, field.Type))
	}
	return g
}

func (g rowGatherer) gather(rows []placedRow) []arrow.Array {
	columns := make([]arrow.Array, len(g))
	for i, cells := range g {
		cells.Reserve(len(rows))
		switch cells := cells.(type) {
		case *array.BooleanBuilder:
			gatherCells[*array.Boolean](cells, rows, i)
		case *array.StringBuilder:
			cells.ReserveData(gatheredBytes[*array.String](rows, i))
			gatherCells[*array.String](cells, rows, i)
		case *array.BinaryBuilder:
			cells.ReserveData(gatheredBytes[*array.Binary](rows, i))
			gatherCells[*array.Binary](cells, rows, i)
		case *array.Int64Builder:
			gatherCells[*array.Int64](cells, rows, i)
		case *array.Float64Builder:
			gatherCells[*array.Float64](cells, rows, i)
		}
		columns[i] = cells.NewArray()
	}
	return columns
}

func gatheredBytes[A interface{ ValueLen(int) int }](rows []placedRow, column int) int {
	n := 0
	for _, r := range rows {
		n += r.batch.columns[column].(A).ValueLen(r.row)
	}
	return n
}

func gatherCells[A interface {
	arrow.Array
	Value(int) T
}, T any](to interface {
	Append(T)
	AppendNull()
}, rows []placedRow, column int) {
	for _, r := range rows {
		if from := r.batch.columns[column].(A); from.IsNull(r.row) {
			to.AppendNull()
		} else {
			to.Append(from.Value(r.row))
		}
	}
}

// mergeColumnSpools calls write with the rows of spools, some at a time, in the
// order that compare gives their keys. Each spool is in that order by itself.
// Of rows whose keys are equal, those of an earlier spool come first. batchOf
// makes the batch that keyOf and write get.
func mergeColumnSpools[K any](ctx context.Context, spools []*columnSpool, batchOf func(arrow.RecordBatch) (*columnBatch, error),
	keyOf func(placedRow) K, compare func(a, b K) int, write func([]placedRow) error) error {
	sources := make([]rowSource[placedRow], len(spools))
	for i, spool := range spools {
		r, err := spool.read()
		if err != nil {
			return err
		}
		defer r.records.Release()
		sources[i] = &spooledRows{batches: r, batchOf: batchOf}
	}
	some := make([]placedRow, 0, streamBatchRows)
	if err := mergeSorted(ctx, sources, keyOf, compare, func(r placedRow) error {
		if some = append(some, r); len(some) < streamBatchRows {
			return nil
		}
		err := write(some)
		some = some[:0]
		return err
	}); err != nil || len(some) == 0 {
		return err
	}
	return write(some)
}

// spooledRows gives the rows of a spool one by one.
type spooledRows struct {
	batches   *columnSpoolReader
	batchOf   func(arrow.RecordBatch) (*columnBatch, error)
	batch     *columnBatch
	row, rows int
}

func (s *spooledRows) next() (placedRow, error) {
	for s.row == s.rows {
		record, err := s.batches.next()
		if err != nil {
			return placedRow{}, err
		}
		if s.batch, err = s.batchOf(record); err != nil {
			return placedRow{}, err
		}
		s.row, s.rows = 0, int(record.NumRows())
	}
	s.row++
	return placedRow{s.batch, s.row - 1}, nil
}

// carriedBatch is a batch of rows whose cells are all in columns.
func carriedBatch(names []string, columns []arrow.Array) rowBatch {
	rows := columns[0].Len()
	at := make([]int, rows)
	for i := range at {
		at[i] = i
	}
	b := rowBatch{
		DataSet: &common.DataSet{Columns: names, Rows: make([]common.DataRow, rows)},
		carried: make(map[string]carriedCells, len(names)),
	}
	for i, name := range names {
		b.carried[name] = carriedCells{columns[i], at}
	}
	return b
}
