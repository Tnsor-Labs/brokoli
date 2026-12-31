package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// rowSorter is sortRows for any number of rows, with the same result. It holds
// as many as fit in its memory. More are written to the disk in runs that are
// each in order, and the runs are merged at the end.
type rowSorter struct {
	rule    TransformRule
	memory  int64 // as estimateRowBytes counts it
	columns []string
	rows    []common.DataRow
	bytes   int64
	runs    sortedRuns[*rowSpool]
}

func newRowSorter(rule TransformRule, memory int64) *rowSorter {
	return &rowSorter{rule: rule, memory: memory, runs: sortedRuns[*rowSpool]{most: openSpoolsMax}}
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

// spill writes the rows in memory to a run.
func (s *rowSorter) spill(ctx context.Context) error {
	rows, err := s.sorted()
	if err != nil {
		return err
	}
	run, err := s.newRun(func(write func(common.DataRow) error) error {
		for _, row := range rows {
			if err := write(row); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.runs.add(run, func(runs []*rowSpool) (*rowSpool, error) {
		return s.newRun(func(write func(common.DataRow) error) error { return s.merge(ctx, runs, write) })
	})
}

// newRun writes the rows that fill gives.
func (s *rowSorter) newRun(fill func(write func(common.DataRow) error) error) (*rowSpool, error) {
	dir, err := s.runs.folder()
	if err != nil {
		return nil, err
	}
	columns := slices.Clone(s.columns)
	for _, column := range s.rule.Columns {
		if !slices.Contains(columns, column) {
			columns = append(columns, column) // rows may have a value that no column is there for
		}
	}
	run, err := newRowSpool(dir, columns)
	if err != nil {
		return nil, err
	}
	if err := fill(func(row common.DataRow) error { return run.write(joinInput{row: row}) }); err != nil {
		run.discard()
		return nil, err
	}
	return run, nil
}

// merge emits the rows of runs in order. Of rows that are equal, those of an
// earlier run come first: a sort keeps the order they had.
func (s *rowSorter) merge(ctx context.Context, runs []*rowSpool, emit func(common.DataRow) error) error {
	keyOf := func(in joinInput) []sortKey { return sortKeysOf(in.row, s.rule.Columns, nil) }
	return mergeSpools(ctx, runs, keyOf, s.rule.compareKeys, func(in joinInput) error { return emit(in.row) })
}

// each emits all rows in order, in batches.
func (s *rowSorter) each(ctx context.Context, emit func(*common.DataSet) error) error {
	if len(s.runs.runs) == 0 {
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
	if err := s.merge(ctx, s.runs.all(), func(row common.DataRow) error {
		if batch = append(batch, row); len(batch) < streamBatchRows {
			return nil
		}
		return flush()
	}); err != nil {
		return fmt.Errorf("sort on disk: %w", err)
	}
	return flush()
}

func (s *rowSorter) discard() { s.runs.discard() }

// sortedRuns are the files of a sort, in the order that their rows had in the
// input. When enough runs of a level are there they become one of the next, so
// that few files are open at a time, and no row is merged more often than there
// are levels.
type sortedRuns[R interface{ discard() }] struct {
	most int // of one level
	dir  string
	runs []sortedRun[R]
}

// sortedRun is a run, and how many times its rows have been merged.
type sortedRun[R any] struct {
	file  R
	level int
}

// folder is where the files go. It is made when there is a first one.
func (s *sortedRuns[R]) folder() (_ string, err error) {
	if s.dir == "" {
		s.dir, err = os.MkdirTemp("", "brokoli-sort-")
	}
	return s.dir, err
}

func (s *sortedRuns[R]) all() []R { return s.last(len(s.runs)) }

func (s *sortedRuns[R]) last(n int) []R {
	files := make([]R, 0, n)
	for _, run := range s.runs[len(s.runs)-n:] {
		files = append(files, run.file)
	}
	return files
}

// add takes a run with rows that come after those of the others. merge makes
// one of several.
func (s *sortedRuns[R]) add(file R, merge func([]R) (R, error)) error {
	s.runs = append(s.runs, sortedRun[R]{file, 0})
	for {
		first, last := len(s.runs)-s.most, len(s.runs)-1
		if first < 0 || s.runs[first].level != s.runs[last].level {
			return nil
		}
		files, level := s.last(s.most), s.runs[last].level+1
		merged, err := merge(files)
		if err != nil {
			return err
		}
		s.runs = append(s.runs[:first], sortedRun[R]{merged, level})
		for _, file := range files {
			file.discard()
		}
	}
}

// discard removes the files.
func (s *sortedRuns[R]) discard() {
	for _, run := range s.runs {
		run.file.discard()
	}
	if s.dir == "" {
		return
	}
	if err := os.RemoveAll(s.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		common.SLog().Warn("temporary files of a sort were not removed", "dir", s.dir, "error", err)
	}
}
