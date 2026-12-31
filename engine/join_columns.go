package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A join only looks at the keys. When both sides are Arrow, the rest of the
// cells go to the output as they are, and no row is made of them. The output is
// the same as that of a join on rows.

// joinIndexBytes is about what the index takes for a row of the right side,
// besides its columns.
const joinIndexBytes = 80

// joinOnColumns is streamJoin for two sides that are Arrow, or small enough to
// make Arrow of. It returns no reference for any others.
func joinOnColumns(ctx context.Context, outputs *nodeOutputs, left, right joinSide, plan *joinPlan, memoryBytes int64) (ref *artifact.DatasetRef, partitions int, err error) {
	rows := right.rowCount()
	if rows == 0 || rows > math.MaxInt32 {
		return nil, 0, nil
	}
	rightRecords, err := openJoinRecords(outputs, right, plan.rightColumns)
	if rightRecords == nil || err != nil {
		return nil, 0, err
	}
	defer rightRecords.Close()
	leftRecords, err := openJoinRecords(outputs, left, plan.leftColumns)
	if leftRecords == nil || err != nil {
		return nil, 0, err
	}
	defer leftRecords.Close()

	// The batches are in memory twice while whole columns are made of them.
	if bytes := 2*rightRecords.bytes + rows*joinIndexBytes; bytes > memoryBytes {
		partitions = joinPartitions(bytes, memoryBytes)
	}
	ref, err = streamRowsOut(outputs, func(write func(rowBatch) error) ([]string, error) {
		if partitions > 0 {
			return plan.columns, joinColumnsOnDisk(ctx, leftRecords, rightRecords, plan, partitions, write)
		}
		table, err := newJoinTable(rightRecords.all(ctx), plan)
		if err != nil {
			return nil, err
		}
		out := &joinedColumns{plan: plan, right: table, write: write}
		return plan.columns, out.join(leftRecords.all(ctx), leftRecords.empty())
	})
	return ref, partitions, err
}

// sideColumns are the columns of one side by name, all of the same length.
type sideColumns map[string]arrow.Array

// joinRecords reads one side of a join.
type joinRecords struct {
	*ArrowBatchReader
	io.Closer
	fields map[string]int
	bytes  int64
}

// openJoinRecords returns nil for a side that is not one Arrow stream with
// types that canCarry allows.
func openJoinRecords(outputs *nodeOutputs, side joinSide, columns []string) (*joinRecords, error) {
	var size int64
	var batches *ArrowBatchReader
	var closer io.Closer
	if side.ref != nil {
		if side.ref.Format != artifact.FormatArrowIPC || side.ref.SizeBytes <= 0 {
			return nil, nil
		}
		reader, c, err := outputs.OpenBatches(side.ref)
		if err != nil {
			return nil, fmt.Errorf("open streamed input: %w", err)
		}
		batches, closer, size = reader.(*ArrowBatchReader), c, side.ref.SizeBytes
	} else {
		if _, ok := arrowEncodableSchema(side.data); !ok {
			return nil, nil
		}
		var content bytes.Buffer
		if err := EncodeArrowIPC(&content, side.data); err != nil {
			return nil, nil // the join on rows takes any value
		}
		size = int64(content.Len())
		reader, err := NewArrowBatchReader(&content, nil)
		if err != nil {
			return nil, fmt.Errorf("open streamed input: %w", err)
		}
		batches, closer = reader, io.NopCloser(nil)
	}

	records := &joinRecords{ArrowBatchReader: batches, Closer: closer, fields: make(map[string]int, len(columns)), bytes: size}
	schema := batches.rdr.Schema()
	for i, field := range schema.Fields() {
		records.fields[field.Name] = i // of two with one name, a row has the last
	}
	for _, column := range columns {
		if i, ok := records.fields[column]; !ok || !canCarry(schema.Field(i).Type) {
			return nil, closer.Close()
		}
	}
	batches.ReuseRows()
	batches.PickCells(func(schema *arrow.Schema) []bool { return make([]bool, schema.NumFields()) })
	return records, nil
}

// Close frees the batches, but not those that were retained.
func (r *joinRecords) Close() error {
	r.Release()
	return r.Closer.Close()
}

// columnBatches calls f with the columns of one batch after the other.
type columnBatches func(f func(sideColumns) error) error

func (r *joinRecords) all(ctx context.Context) columnBatches {
	return func(f func(sideColumns) error) error { return r.each(ctx, f) }
}

func (r *joinRecords) each(ctx context.Context, f func(sideColumns) error) error {
	for {
		if _, err := r.Next(); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("read join input: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		record := r.Record()
		columns := make(sideColumns, len(r.fields))
		for name, i := range r.fields {
			columns[name] = record.Column(i)
		}
		if err := f(columns); err != nil {
			return err
		}
	}
}

// empty returns the columns without any rows.
func (r *joinRecords) empty() sideColumns {
	columns := make(sideColumns, len(r.fields))
	for name, i := range r.fields {
		columns[name] = array.MakeArrayOfNull(memory.DefaultAllocator, r.rdr.Schema().Field(i).Type, 0)
	}
	return columns
}

// joinKey is a key of a row. Two are equal if joinValueKey gives the same text
// for both.
type joinKey struct {
	kind byte
	bits uint64
	text string
}

// joinKeys returns a function that gives the key of a row, or false for null.
func joinKeys(column arrow.Array) func(row int) (joinKey, bool) {
	var key func(row int) joinKey
	switch column := column.(type) {
	case *array.String:
		key = func(row int) joinKey { return joinKey{kind: 's', text: column.Value(row)} }
	case *array.Binary:
		key = func(row int) joinKey { return joinKey{kind: 's', text: column.ValueString(row)} }
	case *array.Int64:
		key = func(row int) joinKey { return joinKey{kind: 'n', bits: uint64(column.Value(row))} }
	case *array.Float64:
		key = func(row int) joinKey { return floatJoinKey(column.Value(row)) }
	case *array.Boolean:
		key = func(row int) joinKey {
			if column.Value(row) {
				return joinKey{kind: 'b', bits: 1}
			}
			return joinKey{kind: 'b'}
		}
	}
	return func(row int) (joinKey, bool) {
		if column.IsNull(row) {
			return joinKey{}, false
		}
		return key(row), true
	}
}

// floatJoinKey is floatKey: a whole number has the key of the integer.
func floatJoinKey(f float64) joinKey {
	switch {
	case f == math.Trunc(f) && f >= -(1<<63) && f < 1<<63:
		return joinKey{kind: 'n', bits: uint64(int64(f))}
	case math.IsNaN(f):
		return joinKey{kind: 'f', bits: math.Float64bits(math.NaN())}
	default:
		return joinKey{kind: 'f', bits: math.Float64bits(f)}
	}
}

// joinTable is the right side of a join, held in memory. The rows with one key
// are a list: first has the first of them, and next the one after each. It is
// noCell after the last.
type joinTable struct {
	columns sideColumns
	first   map[joinKey]int32
	next    []int32
	matched []bool // set only for a join that keeps rows without a match
}

func newJoinTable(batches columnBatches, plan *joinPlan) (*joinTable, error) {
	parts := make(map[string][]arrow.Array, len(plan.rightColumns))
	if err := batches(func(columns sideColumns) error {
		for name, column := range columns {
			column.Retain() // the reader releases its batches
			parts[name] = append(parts[name], column)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	table := &joinTable{columns: make(sideColumns, len(parts))}
	for name, column := range parts {
		whole, err := array.Concatenate(column, memory.DefaultAllocator)
		if err != nil {
			return nil, fmt.Errorf("read join input: column %q: %w", name, err)
		}
		table.columns[name] = whole
		delete(parts, name)
	}

	key := table.columns[plan.rightKey]
	keyOf, rows := joinKeys(key), key.Len()
	table.first, table.next = make(map[joinKey]int32, rows), make([]int32, rows)
	if plan.rightNulls {
		table.matched = make([]bool, rows)
	}
	for row := rows - 1; row >= 0; row-- { // from the last, so each list is in order
		table.next[row] = noCell
		if key, ok := keyOf(row); ok {
			if after, ok := table.first[key]; ok {
				table.next[row] = after
			}
			table.first[key] = int32(row)
		}
	}
	return table, nil
}

// joinedColumns writes the output of a join: for each row the place of its
// cells in the columns of the two sides.
type joinedColumns struct {
	plan            *joinPlan
	right           *joinTable
	write           func(rowBatch) error
	leftAt, rightAt []int
}

// join writes the output of all left rows, and then of the right rows without a
// match if the join keeps them. empty has the left columns without rows.
func (o *joinedColumns) join(left columnBatches, empty sideColumns) error {
	if err := left(o.probe); err != nil || !o.plan.rightNulls {
		return err
	}
	return o.unmatched(empty)
}

// probe writes the output of a batch of the left side.
func (o *joinedColumns) probe(left sideColumns) error {
	key, table := left[o.plan.leftKey], o.right
	keyOf := joinKeys(key)
	for row := range key.Len() {
		match := int32(noCell)
		if key, ok := keyOf(row); ok {
			if first, ok := table.first[key]; ok {
				match = first
			}
		}
		if match == noCell {
			if o.plan.leftNulls {
				if err := o.add(left, row, noCell); err != nil {
					return err
				}
			}
			continue
		}
		for ; match != noCell; match = table.next[match] {
			if table.matched != nil {
				table.matched[match] = true
			}
			if err := o.add(left, row, int(match)); err != nil {
				return err
			}
		}
	}
	return o.flush(left)
}

// unmatched writes the rows of the right side that no left row matched, once
// all of those have been probed. left has the types of its columns.
func (o *joinedColumns) unmatched(left sideColumns) error {
	if o.plan.sharedKey {
		// The key is one column, and has the value of the right side here.
		left[o.plan.leftKey] = nil
	}
	for row, matched := range o.right.matched {
		if !matched {
			if err := o.add(left, noCell, row); err != nil {
				return err
			}
		}
	}
	return o.flush(left)
}

func (o *joinedColumns) add(left sideColumns, leftRow, rightRow int) error {
	o.leftAt, o.rightAt = append(o.leftAt, leftRow), append(o.rightAt, rightRow)
	if len(o.leftAt) < joinBatchRows {
		return nil
	}
	return o.flush(left)
}

// flush writes the rows that were added.
func (o *joinedColumns) flush(left sideColumns) error {
	if len(o.leftAt) == 0 {
		return nil
	}
	batch := rowBatch{
		DataSet: &common.DataSet{Columns: o.plan.columns, Rows: make([]common.DataRow, len(o.leftAt))},
		carried: make(map[string]carriedCells, len(o.plan.columns)),
	}
	for _, name := range o.plan.leftColumns {
		batch.carried[name] = carriedCells{left[name], o.leftAt}
	}
	if o.plan.sharedKey && left[o.plan.leftKey] == nil {
		batch.carried[o.plan.leftKey] = carriedCells{o.right.columns[o.plan.rightKey], o.rightAt}
	}
	for _, column := range o.plan.rightColumns {
		if name, kept := o.plan.rightNames[column]; kept {
			batch.carried[name] = carriedCells{o.right.columns[column], o.rightAt}
		}
	}
	err := o.write(batch)
	o.leftAt, o.rightAt = o.leftAt[:0], o.rightAt[:0]
	return err
}
