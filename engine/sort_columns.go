package engine

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"unsafe"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/arrow/util"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A sort only looks at the columns it sorts by. When its input is Arrow, the
// cells of all columns go to the output as they are, and no row is made of
// them. The order is the same as that of a sort on rows.

// sortOnColumns sorts a stored input, and runs the rules after the sort. It
// returns no reference for an input or for rules that need rows.
func sortOnColumns(ctx context.Context, outputs *nodeOutputs, input *artifact.DatasetRef, plan transformStreamPlan, memoryBytes int64) (*artifact.DatasetRef, error) {
	if plan.sort == nil || len(plan.prefix) > 0 || transformRuleError(*plan.sort) != nil {
		return nil, nil
	}
	side := joinSide{ref: input}
	if side.rowCount() == 0 {
		return nil, nil
	}
	records, err := openJoinRecords(outputs, side, input.Columns, math.MaxInt64)
	if records == nil || err != nil {
		return nil, err
	}
	defer records.Close()
	sorter := newColumnSorter(*plan.sort, records, input.Columns, memoryBytes)
	if sorter == nil {
		return nil, nil
	}
	defer sorter.discard()

	return streamRowsOut(outputs, func(write func(rowBatch) error) ([]string, error) {
		if err := records.each(ctx, func(sideColumns) error { return sorter.add(ctx, records.Record()) }); err != nil {
			return nil, err
		}
		if plan.next == nil {
			return input.Columns, sorter.each(ctx, write)
		}
		next, err := newTransformStage(*plan.next, func(ds *common.DataSet) error { return write(rowBatch{DataSet: ds}) })
		if err != nil {
			return nil, err
		}
		defer next.discard()
		if err := sorter.each(ctx, func(batch rowBatch) error {
			rows, err := batch.whole()
			if err != nil {
				return err
			}
			return next.add(ctx, rows)
		}); err != nil {
			return nil, err
		}
		return next.finish(ctx)
	})
}

// sortBatch is a batch of rows, and what they are sorted by.
type sortBatch struct {
	columns []arrow.Array
	keys    []keyCells
}

// sortedRow is the place of a row.
type sortedRow struct {
	batch *sortBatch
	row   int
}

func (r sortedRow) key(column int) sortKey { return r.batch.keys[column].at(r.row) }

// keyCells is a column to sort by. Its keys are held only when it takes more
// than a look at the cell to make them.
type keyCells struct {
	cells arrow.Array
	keys  []sortKey
}

func newKeyCells(cells arrow.Array) (keyCells, error) {
	simple := true
	for row := 0; row < cells.Len() && simple; row++ {
		if cells.IsNull(row) {
			continue
		}
		switch cells := cells.(type) {
		case *array.Int64:
			n := cells.Value(row)
			simple = n > -maxExactInt && n < maxExactInt
		case *array.Float64:
			f := cells.Value(row)
			simple = !math.IsInf(f, 0) && !math.IsNaN(f)
		case *array.String:
			simple = !mayBeNumber(cells.Value(row))
		default:
			simple = false
		}
	}
	k := keyCells{cells: cells}
	if simple {
		return k, nil
	}
	k.keys = make([]sortKey, cells.Len())
	for row := range k.keys {
		value, err := arrowValue(cells, row)
		if err != nil {
			return k, err
		}
		k.keys[row] = sortKeyOf(value)
	}
	return k, nil
}

// at is sortKeyOf for the cell of a row.
func (k keyCells) at(row int) sortKey {
	if k.keys != nil {
		return k.keys[row]
	}
	if k.cells.IsNull(row) {
		return sortKey{class: sortClassNull}
	}
	switch cells := k.cells.(type) {
	case *array.Int64:
		return sortKey{class: sortClassNumber, f: float64(cells.Value(row))}
	case *array.Float64:
		return sortKey{class: sortClassNumber, f: cells.Value(row)}
	default:
		return sortKey{class: sortClassText, text: cells.(*array.String).Value(row)}
	}
}

// columnSorter is rowSorter for Arrow batches.
type columnSorter struct {
	rule    TransformRule
	memory  int64
	schema  *arrow.Schema
	keys    []int // the columns to sort by
	batches []*sortBatch
	rows    int
	bytes   int64
	runs    sortedRuns[*columnRun]
	cells   []array.Builder
}

// newColumnSorter returns nil if the columns of the output are not those of the
// records, or if one to sort by is missing.
func newColumnSorter(rule TransformRule, records *joinRecords, columns []string, memoryBytes int64) *columnSorter {
	schema := records.rdr.Schema()
	if len(columns) != schema.NumFields() || len(records.fields) != schema.NumFields() {
		return nil
	}
	s := &columnSorter{rule: rule, memory: memoryBytes, schema: schema, runs: sortedRuns[*columnRun]{most: openSpoolsMax}}
	for _, column := range rule.Columns {
		i, ok := records.fields[column]
		if !ok {
			return nil
		}
		s.keys = append(s.keys, i)
	}
	for _, field := range schema.Fields() {
		s.cells = append(s.cells, array.NewBuilder(memory.DefaultAllocator, field.Type))
	}
	return s
}

// batch returns a record with its keys. The record stays valid after its
// reader has gone on.
func (s *columnSorter) batch(record arrow.RecordBatch) (*sortBatch, error) {
	record.Retain()
	b := &sortBatch{columns: record.Columns(), keys: make([]keyCells, len(s.keys))}
	for k, i := range s.keys {
		var err error
		if b.keys[k], err = newKeyCells(record.Column(i)); err != nil {
			return nil, fmt.Errorf("column %q: %w", s.schema.Field(i).Name, err)
		}
	}
	return b, nil
}

func (s *columnSorter) add(ctx context.Context, record arrow.RecordBatch) error {
	batch, err := s.batch(record)
	if err != nil {
		return err
	}
	s.batches = append(s.batches, batch)
	s.rows += int(record.NumRows())
	s.bytes += util.TotalRecordSize(record) + record.NumRows()*int64(unsafe.Sizeof(sortPlace{}))
	for _, k := range batch.keys {
		s.bytes += int64(len(k.keys)) * int64(unsafe.Sizeof(sortKey{}))
	}
	if s.bytes <= s.memory {
		return nil
	}
	if err := s.spill(ctx); err != nil {
		return fmt.Errorf("sort on disk: %w", err)
	}
	return nil
}

// inMemory calls f with the rows in memory, in order and some at a time, and
// then holds them no longer.
func (s *columnSorter) inMemory(ctx context.Context, f func([]sortedRow) error) error {
	places := make([]sortPlace, 0, s.rows)
	batches := s.batches
	for i, batch := range batches {
		for row := range batch.columns[0].Len() {
			places = append(places, sortPlace{batch: int32(i), row: int32(row)}) // #nosec G115 -- of rows in memory
		}
	}
	s.batches, s.rows, s.bytes = nil, 0, 0
	placeSorter{s.rule, func(p sortPlace, column int) sortKey { return batches[p.batch].keys[column].at(int(p.row)) }}.sort(places, 0, 0)
	some := make([]sortedRow, 0, streamBatchRows)
	for chunk := range slices.Chunk(places, streamBatchRows) {
		if err := ctx.Err(); err != nil {
			return err
		}
		some = some[:0]
		for _, p := range chunk {
			some = append(some, sortedRow{batches[p.batch], int(p.row)})
		}
		if err := f(some); err != nil {
			return err
		}
	}
	return nil
}

// gather returns columns with the cells of the given rows.
func (s *columnSorter) gather(rows []sortedRow) []arrow.Array {
	columns := make([]arrow.Array, len(s.cells))
	for i, cells := range s.cells {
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

func gatheredBytes[A interface{ ValueLen(int) int }](rows []sortedRow, column int) int {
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
}, rows []sortedRow, column int) {
	for _, r := range rows {
		if from := r.batch.columns[column].(A); from.IsNull(r.row) {
			to.AppendNull()
		} else {
			to.Append(from.Value(r.row))
		}
	}
}

// spill writes the rows in memory to a run.
func (s *columnSorter) spill(ctx context.Context) error {
	run, err := s.newRun(func(write func([]sortedRow) error) error { return s.inMemory(ctx, write) })
	if err != nil {
		return err
	}
	return s.runs.add(run, func(runs []*columnRun) (*columnRun, error) {
		return s.newRun(func(write func([]sortedRow) error) error { return s.merge(ctx, runs, write) })
	})
}

// newRun writes the rows that fill gives.
func (s *columnSorter) newRun(fill func(write func([]sortedRow) error) error) (_ *columnRun, err error) {
	dir, err := s.runs.folder()
	if err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(dir, "columns-*")
	if err != nil {
		return nil, err
	}
	run := &columnRun{file: file}
	defer func() {
		if err != nil {
			run.discard()
		}
	}()
	buffer := bufio.NewWriterSize(file, encodeBufferSize)
	out := ipc.NewWriter(buffer, ipc.WithSchema(s.schema))
	if err := fill(func(rows []sortedRow) error {
		run.rows += len(rows)
		return out.Write(array.NewRecordBatch(s.schema, s.gather(rows), int64(len(rows))))
	}); err != nil {
		return nil, err
	}
	if err := out.Close(); err != nil {
		return nil, err
	}
	return run, buffer.Flush()
}

// merge calls write with the rows of all runs, in order and some at a time.
func (s *columnSorter) merge(ctx context.Context, runs []*columnRun, write func([]sortedRow) error) error {
	readers := make([]rowSource[sortedRow], len(runs))
	for i, run := range runs {
		if _, err := run.file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		src := bufio.NewReaderSize(run.file, encodeBufferSize)
		records, err := ipc.NewReader(src, ipc.WithAllocator(memory.DefaultAllocator))
		if err != nil {
			return fmt.Errorf("read sorted rows: %w", err)
		}
		defer records.Release()
		readers[i] = &columnRunReader{sorter: s, src: src, records: records, left: run.rows}
	}
	some := make([]sortedRow, 0, streamBatchRows)
	if err := mergeSorted(ctx, readers, s.headOf, s.compareHeads, func(r sortedRow) error {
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

// mergedRow is a row in a merge, with the prefix of its first key.
type mergedRow struct {
	sortedRow
	prefix uint64
}

func (s *columnSorter) headOf(r sortedRow) mergedRow {
	return mergedRow{r, s.rule.prefixOf(r.key(0), 0)}
}

func (s *columnSorter) compareHeads(a, b mergedRow) int {
	if a.prefix != b.prefix {
		return cmp.Compare(a.prefix, b.prefix)
	}
	return s.rule.compareRows(func(c int) (_, _ sortKey) { return a.key(c), b.key(c) })
}

// each emits all rows in order, in batches that hold their cells in columns.
func (s *columnSorter) each(ctx context.Context, emit func(rowBatch) error) error {
	at := make([]int, streamBatchRows)
	for i := range at {
		at[i] = i
	}
	names := make([]string, s.schema.NumFields())
	for i, field := range s.schema.Fields() {
		names[i] = field.Name
	}
	write := func(rows []sortedRow) error {
		batch := rowBatch{
			DataSet: &common.DataSet{Columns: slices.Clone(names), Rows: make([]common.DataRow, len(rows))},
			carried: make(map[string]carriedCells, len(names)),
		}
		for i, column := range s.gather(rows) {
			batch.carried[names[i]] = carriedCells{column, at[:len(rows)]}
		}
		return emit(batch)
	}
	if len(s.runs.runs) == 0 {
		return s.inMemory(ctx, write)
	}
	if s.rows > 0 {
		if err := s.spill(ctx); err != nil {
			return fmt.Errorf("sort on disk: %w", err)
		}
	}
	if err := s.merge(ctx, s.runs.all(), write); err != nil {
		return fmt.Errorf("sort on disk: %w", err)
	}
	return nil
}

func (s *columnSorter) discard() { s.runs.discard() }

// columnRun is a file of rows that are in order, as an Arrow stream.
type columnRun struct {
	file *os.File
	rows int
}

func (r *columnRun) discard() {
	_ = r.file.Close()
	_ = os.Remove(r.file.Name())
}

type columnRunReader struct {
	sorter  *columnSorter
	src     io.Reader
	records *ipc.Reader
	left    int // rows that have not been read
	batch   *sortBatch
	row     int
}

// next returns the next row, or io.EOF after the last one that was written. A
// file that ends before that is an error, never a short result.
func (r *columnRunReader) next() (sortedRow, error) {
	if r.left == 0 {
		return sortedRow{}, io.EOF
	}
	for r.batch == nil || r.row == r.batch.columns[0].Len() {
		if !r.records.Next() {
			if err := arrowStreamEnd(r.records, r.src); err != nil {
				return sortedRow{}, fmt.Errorf("read sorted rows: %w", err)
			}
			return sortedRow{}, fmt.Errorf("read sorted rows: %w", io.ErrUnexpectedEOF)
		}
		var err error
		if r.batch, err = r.sorter.batch(r.records.RecordBatch()); err != nil {
			return sortedRow{}, err
		}
		r.row = 0
	}
	r.left--
	r.row++
	return sortedRow{r.batch, r.row - 1}, nil
}
