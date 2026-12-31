package engine

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"unsafe"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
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
	records, err := openJoinRecords(outputs, side, input.Columns)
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
	batches []*columnBatch
	rows    int
	bytes   int64
	runs    sortedRuns[*columnSpool]
	rowGatherer
}

// newColumnSorter returns nil if the columns of the output are not those of the
// records, or if one to sort by is missing.
func newColumnSorter(rule TransformRule, records *joinRecords, columns []string, memoryBytes int64) *columnSorter {
	schema := records.rdr.Schema()
	if len(columns) != schema.NumFields() || len(records.fields) != schema.NumFields() {
		return nil
	}
	s := &columnSorter{rule: rule, memory: memoryBytes, schema: schema, runs: sortedRuns[*columnSpool]{most: openSpoolsMax}, rowGatherer: newRowGatherer(schema)}
	for _, column := range rule.Columns {
		i, ok := records.fields[column]
		if !ok {
			return nil
		}
		s.keys = append(s.keys, i)
	}
	return s
}

// batch returns a record with its keys. Nobody may release the record.
func (s *columnSorter) batch(record arrow.RecordBatch) (*columnBatch, error) {
	b := &columnBatch{columns: record.Columns(), keys: make([]keyCells, len(s.keys))}
	for k, i := range s.keys {
		var err error
		if b.keys[k], err = newKeyCells(record.Column(i)); err != nil {
			return nil, fmt.Errorf("column %q: %w", s.schema.Field(i).Name, err)
		}
	}
	return b, nil
}

func (s *columnSorter) add(ctx context.Context, record arrow.RecordBatch) error {
	record.Retain() // its reader releases it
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
func (s *columnSorter) inMemory(ctx context.Context, f func([]placedRow) error) error {
	places := make([]sortPlace, 0, s.rows)
	batches := s.batches
	for i, batch := range batches {
		for row := range batch.columns[0].Len() {
			places = append(places, sortPlace{batch: int32(i), row: int32(row)}) // #nosec G115 -- of rows in memory
		}
	}
	s.batches, s.rows, s.bytes = nil, 0, 0
	placeSorter{s.rule, func(p sortPlace, column int) sortKey { return batches[p.batch].keys[column].at(int(p.row)) }}.sort(places, 0, 0)
	some := make([]placedRow, 0, streamBatchRows)
	for chunk := range slices.Chunk(places, streamBatchRows) {
		if err := ctx.Err(); err != nil {
			return err
		}
		some = some[:0]
		for _, p := range chunk {
			some = append(some, placedRow{batches[p.batch], int(p.row)})
		}
		if err := f(some); err != nil {
			return err
		}
	}
	return nil
}

// spill writes the rows in memory to a run.
func (s *columnSorter) spill(ctx context.Context) error {
	run, err := s.newRun(func(write func([]placedRow) error) error { return s.inMemory(ctx, write) })
	if err != nil {
		return err
	}
	return s.runs.add(run, func(runs []*columnSpool) (*columnSpool, error) {
		return s.newRun(func(write func([]placedRow) error) error { return s.merge(ctx, runs, write) })
	})
}

// newRun writes the rows that fill gives.
func (s *columnSorter) newRun(fill func(write func([]placedRow) error) error) (*columnSpool, error) {
	dir, err := s.runs.folder()
	if err != nil {
		return nil, err
	}
	run, err := newColumnSpool(dir, s.schema)
	if err != nil {
		return nil, err
	}
	if err = fill(func(rows []placedRow) error { return run.write(s.gather(rows)) }); err == nil {
		err = run.close()
	}
	if err != nil {
		run.discard()
		return nil, err
	}
	return run, nil
}

// merge calls write with the rows of all runs, in order and some at a time.
func (s *columnSorter) merge(ctx context.Context, runs []*columnSpool, write func([]placedRow) error) error {
	return mergeColumnSpools(ctx, runs, s.batch, s.headOf, s.compareHeads, write)
}

// mergedRow is a row in a merge, with the prefix of its first key.
type mergedRow struct {
	placedRow
	prefix uint64
}

func (s *columnSorter) headOf(r placedRow) mergedRow {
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
	names := make([]string, s.schema.NumFields())
	for i, field := range s.schema.Fields() {
		names[i] = field.Name
	}
	write := func(rows []placedRow) error { return emit(carriedBatch(slices.Clone(names), s.gather(rows))) }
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
