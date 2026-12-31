package engine

import (
	"cmp"
	"context"
	"fmt"
	"hash/maphash"
	"io"
	"maps"
	"os"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/arrow/util"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// columnJoinSpill is joinSpill for rows in columns. The position of a row in its
// input is one more column of each side, so that the join carries it to the
// output like the others.
type columnJoinSpill struct {
	plan               *joinPlan // with the positions
	dir                string
	seed               maphash.Seed
	left, right        splitSide
	matched, unmatched []*columnSpool // of all partitions
}

// splitSide is one side of the join, in partitions.
type splitSide struct {
	names  []string // its columns, of which the last has the positions
	empty  sideColumns
	spools []*columnSpool
}

// joinColumnsOnDisk writes the output of a join whose right side does not fit
// in memory.
func joinColumnsOnDisk(ctx context.Context, left, right *joinRecords, plan *joinPlan, partitions int, write func(rowBatch) error) (err error) {
	taken := slices.Concat(plan.columns, plan.leftColumns, plan.rightColumns)
	leftAt, rightAt := unusedName("left position", taken), unusedName("right position", taken)
	s := &columnJoinSpill{plan: new(*plan), seed: maphash.MakeSeed()}
	s.plan.columns = append(slices.Clone(plan.columns), leftAt, rightAt)
	s.plan.leftColumns = append(slices.Clone(plan.leftColumns), leftAt)
	s.plan.rightColumns = append(slices.Clone(plan.rightColumns), rightAt)
	s.plan.rightNames = maps.Clone(plan.rightNames)
	s.plan.rightNames[rightAt] = rightAt

	if s.dir, err = os.MkdirTemp("", "brokoli-join-"); err != nil {
		return fmt.Errorf("make room for the join: %w", err)
	}
	defer s.discard()
	s.left.names, s.right.names = s.plan.leftColumns, s.plan.rightColumns
	if err := s.split(ctx, &s.right, right, partitions, plan.rightKey, plan.rightNulls); err != nil {
		return err
	}
	if err := s.split(ctx, &s.left, left, partitions, plan.leftKey, plan.leftNulls); err != nil {
		return err
	}
	for i := range partitions {
		if err := s.joinPartition(ctx, i); err != nil {
			return fmt.Errorf("join partition %d of %d: %w", i+1, partitions, err)
		}
	}
	// The order of an unsplit join: by left row, then the unmatched right rows.
	if err := s.merge(ctx, s.matched, leftAt, plan.columns, write); err != nil {
		return err
	}
	return s.merge(ctx, s.unmatched, rightAt, plan.columns, write)
}

func unusedName(name string, taken []string) string {
	for slices.Contains(taken, name) {
		name += "_"
	}
	return name
}

// discard removes everything on disk.
func (s *columnJoinSpill) discard() {
	for _, spool := range slices.Concat(s.left.spools, s.right.spools, s.matched, s.unmatched) {
		spool.discard() // those already read are gone: a second time does nothing
	}
	if err := os.RemoveAll(s.dir); err != nil {
		common.SLog().Warn("temporary files of a join were not removed", "dir", s.dir, "error", err)
	}
}

func (s *columnJoinSpill) spool(columns []carriedCells) (*columnSpool, error) {
	fields := make([]arrow.Field, len(columns))
	for i, column := range columns {
		fields[i] = arrow.Field{Name: fmt.Sprint(i), Type: column.DataType(), Nullable: true}
	}
	spool, err := newColumnSpool(s.dir, arrow.NewSchema(fields, nil))
	if err != nil {
		return nil, fmt.Errorf("make room for the join: %w", err)
	}
	return spool, nil
}

// split writes the rows of one side to partitions, so that those that can match
// are in the same one. A row without a key matches none: it is kept when the
// join keeps such rows, and goes to any.
func (s *columnJoinSpill) split(ctx context.Context, side *splitSide, records *joinRecords, partitions int, key string, keepNulls bool) error {
	at, position := side.names[len(side.names)-1], int64(0)
	side.empty = records.empty()
	side.empty[at] = positions(0, 0)
	for range partitions {
		spool, err := s.spool(side.cells(side.empty, nil))
		if err != nil {
			return err
		}
		side.spools = append(side.spools, spool)
	}

	rows := make([][]int, partitions)
	if err := records.each(ctx, func(columns sideColumns) error {
		keyOf, n := joinKeys(columns[key]), columns[key].Len()
		for i := range rows {
			rows[i] = rows[i][:0]
		}
		for row := range n {
			partition := row % partitions
			if k, ok := keyOf(row); ok {
				partition = int(maphash.Comparable(s.seed, k) % uint64(partitions)) // #nosec G115 -- less than the number of partitions
			} else if !keepNulls {
				continue
			}
			rows[partition] = append(rows[partition], row)
		}
		columns[at] = positions(position, n)
		position += int64(n)
		for i, some := range rows {
			if err := side.spools[i].add(side.cells(columns, some)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, spool := range side.spools {
		if err := spool.close(); err != nil {
			return err
		}
	}
	return nil
}

// cells returns the cells of the given rows, column by column.
func (side *splitSide) cells(columns sideColumns, rows []int) []carriedCells {
	cells := make([]carriedCells, len(side.names))
	for i, name := range side.names {
		cells[i] = carriedCells{columns[name], rows}
	}
	return cells
}

// drain calls f with the batches of a partition and about what each takes in a
// joinTable. It removes the partition after that, so that disk space is given
// back as the join goes on.
func (side *splitSide) drain(ctx context.Context, partition int, f func(columns sideColumns, size int64) error) error {
	spool := side.spools[partition]
	batches, err := spool.read()
	if err != nil {
		return err
	}
	defer batches.records.Release()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		record, err := batches.next()
		if err == io.EOF {
			spool.discard()
			return nil
		}
		if err != nil {
			return err
		}
		columns := make(sideColumns, len(side.names))
		for i, name := range side.names {
			columns[name] = record.Column(i)
		}
		if err := f(columns, util.TotalRecordSize(record)+record.NumRows()*joinIndexBytes); err != nil {
			return err
		}
	}
}

func positions(first int64, n int) arrow.Array {
	b := array.NewInt64Builder(memory.DefaultAllocator)
	b.Reserve(n)
	for i := range n {
		b.UnsafeAppend(first + int64(i))
	}
	return b.NewArray()
}

// joinPartition adds a spool with the results of a partition to matched, and one
// with the right rows that have no match to unmatched if the join keeps them.
func (s *columnJoinSpill) joinPartition(ctx context.Context, i int) error {
	budget, bytes := datasetMemoryBudget(), int64(0)
	table, err := newJoinTable(func(f func(sideColumns) error) error {
		if err := f(s.right.empty); err != nil { // the types, also of a partition without rows
			return err
		}
		return s.right.drain(ctx, i, func(columns sideColumns, size int64) error {
			if bytes += size; budget > 0 && bytes > budget {
				return tooManyRowsForAKey(s.plan, budget)
			}
			return f(columns)
		})
	}, s.plan)
	if err != nil {
		return err
	}

	// into returns what writes to a new spool in spools, once there is a row.
	into := func(spools *[]*columnSpool) func(rowBatch) error {
		var spool *columnSpool
		return func(batch rowBatch) (err error) {
			cells := make([]carriedCells, len(s.plan.columns))
			for i, name := range s.plan.columns {
				cells[i] = batch.carried[name]
			}
			if spool == nil {
				if spool, err = s.spool(cells); err != nil {
					return err
				}
				*spools = append(*spools, spool)
			}
			return spool.add(cells)
		}
	}
	out := &joinedColumns{plan: s.plan, right: table, write: into(&s.matched)}
	if err := s.left.drain(ctx, i, func(columns sideColumns, _ int64) error { return out.probe(columns) }); err != nil {
		return err
	}
	if s.plan.rightNulls {
		out.write = into(&s.unmatched)
		if err := out.unmatched(s.left.empty); err != nil {
			return err
		}
	}
	return nil
}

// merge writes the rows of spools in the order of the positions in column at.
func (s *columnJoinSpill) merge(ctx context.Context, spools []*columnSpool, at string, names []string, write func(rowBatch) error) error {
	if len(spools) == 0 {
		return nil
	}
	for _, spool := range spools {
		if err := spool.close(); err != nil {
			return err
		}
	}
	position := slices.Index(s.plan.columns, at)
	cells := newRowGatherer(arrow.NewSchema(spools[0].schema.Fields()[:len(names)], nil))
	return mergeColumnSpools(ctx, spools,
		func(record arrow.RecordBatch) (*columnBatch, error) {
			return &columnBatch{columns: record.Columns()}, nil
		},
		func(r placedRow) int64 { return r.batch.columns[position].(*array.Int64).Value(r.row) }, cmp.Compare[int64],
		func(rows []placedRow) error { return write(carriedBatch(names, cells.gather(rows))) },
	)
}
