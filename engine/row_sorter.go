package engine

import (
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// rowSorter is sortRows for any number of rows, with the same result. It holds
// as many as fit in its memory. More are written to the disk in runs that are
// each in order, and the runs are merged at the end.
type rowSorter struct {
	rule   TransformRule
	memory int64 // as estimateRowBytes counts it
	most   int   // runs of one level: see spill

	columns []string
	rows    []common.DataRow
	bytes   int64
	dir     string
	runs    []sortedRun // in the order of their rows in the input
}

// sortedRun is a run, and how many times its rows have been merged.
type sortedRun struct {
	*rowSpool
	level int
}

func newRowSorter(rule TransformRule, memory int64) *rowSorter {
	return &rowSorter{rule: rule, memory: memory, most: openSpoolsMax}
}

// add takes the rows of a batch. The caller must not use them again.
func (s *rowSorter) add(ctx context.Context, batch *common.DataSet) error {
	s.columns = batch.Columns
	for _, row := range batch.Rows {
		s.rows = append(s.rows, row)
		if s.bytes += estimateRowBytes(row); s.bytes > s.memory {
			if err := s.spill(ctx); err != nil {
				return fmt.Errorf("sort on disk: %w", err)
			}
		}
	}
	return nil
}

// sorted returns the rows held in memory in order, and holds them no longer.
func (s *rowSorter) sorted() ([]common.DataRow, error) {
	ds := &common.DataSet{Rows: s.rows}
	err := sortRows(s.rule, ds)
	s.rows, s.bytes = nil, 0
	return ds.Rows, err
}

// spill writes the rows in memory to a run. When enough runs of a level are
// there they become one of the next, so that few files are open at a time, and
// no row is merged more often than there are levels.
func (s *rowSorter) spill(ctx context.Context) error {
	rows, err := s.sorted()
	if err != nil {
		return err
	}
	if err := s.newRun(0, func(run *rowSpool) error {
		for _, row := range rows {
			if err := run.write(joinInput{row: row}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for {
		first, last := len(s.runs)-s.most, len(s.runs)-1
		if first < 0 || s.runs[first].level != s.runs[last].level {
			return nil
		}
		merged := slices.Clone(s.runs[first:])
		s.runs = s.runs[:first]
		err := s.newRun(merged[0].level+1, func(run *rowSpool) error {
			return s.merge(ctx, merged, func(row common.DataRow) error { return run.write(joinInput{row: row}) })
		})
		for _, run := range merged {
			run.discard()
		}
		if err != nil {
			return err
		}
	}
}

func (s *rowSorter) newRun(level int, fill func(*rowSpool) error) error {
	if s.dir == "" {
		dir, err := os.MkdirTemp("", "brokoli-sort-")
		if err != nil {
			return err
		}
		s.dir = dir
	}
	columns := slices.Clone(s.columns)
	for _, column := range s.rule.Columns {
		if !slices.Contains(columns, column) {
			columns = append(columns, column) // rows may have a value that no column is there for
		}
	}
	run, err := newRowSpool(s.dir, columns)
	if err != nil {
		return err
	}
	s.runs = append(s.runs, sortedRun{run, level})
	return fill(run)
}

// merge emits the rows of runs in order. Of rows that are equal, those of an
// earlier run come first: a sort keeps the order they had.
func (s *rowSorter) merge(ctx context.Context, runs []sortedRun, emit func(common.DataRow) error) error {
	spools := make([]*rowSpool, len(runs))
	for i, run := range runs {
		spools[i] = run.rowSpool
	}
	keyOf := func(in joinInput) []sortKey { return sortKeysOf(in.row, s.rule.Columns, nil) }
	return mergeSpools(ctx, spools, keyOf, s.rule.compareKeys, func(in joinInput) error { return emit(in.row) })
}

// each emits all rows in order, in batches.
func (s *rowSorter) each(ctx context.Context, emit func(*common.DataSet) error) error {
	if len(s.runs) == 0 {
		rows, err := s.sorted()
		if err != nil {
			return err
		}
		for batch := range slices.Chunk(rows, streamBatchRows) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := emit(&common.DataSet{Columns: s.columns, Rows: batch}); err != nil {
				return err
			}
		}
		return nil
	}
	if len(s.rows) > 0 {
		if err := s.spill(ctx); err != nil {
			return fmt.Errorf("sort on disk: %w", err)
		}
	}
	batch := make([]common.DataRow, 0, streamBatchRows)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := emit(&common.DataSet{Columns: s.columns, Rows: batch})
		batch = make([]common.DataRow, 0, streamBatchRows)
		return err
	}
	if err := s.merge(ctx, s.runs, func(row common.DataRow) error {
		if batch = append(batch, row); len(batch) < streamBatchRows {
			return nil
		}
		return flush()
	}); err != nil {
		return fmt.Errorf("sort on disk: %w", err)
	}
	return flush()
}

// discard removes the runs from the disk.
func (s *rowSorter) discard() {
	for _, run := range s.runs {
		run.discard()
	}
	if s.dir == "" {
		return
	}
	if err := os.RemoveAll(s.dir); err != nil {
		common.SLog().Warn("temporary files of a sort were not removed", "dir", s.dir, "error", err)
	}
}
