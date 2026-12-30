package engine

import (
	"cmp"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"os"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A join of large inputs, in bounded memory (#328). The output is the same,
// row for row, as JoinDatasetsWithOptions gives.
//
// The right side is held in memory if it fits, and the left side streams past
// it, as columns if both can be (see join_columns.go). If it does not fit,
// both sides are split by key into partitions on disk, so that rows that can
// match are in the same one, and the partitions are joined one at a time.
// Splitting loses the order of the rows, so every row carries its position and
// the results are merged by it.

const (
	// workMemoryBytes is how much of its rows a node holds in memory, as
	// estimateRowBytes counts it, before it goes to the disk: the right side of
	// a join, and what a sort has to order.
	workMemoryBytes int64 = 128 << 20
	// openSpoolsMax bounds the open files, and joinBatchRows the output
	// held before it is written.
	openSpoolsMax = 128
	joinBatchRows = 1000
)

// workMemory is workMemoryBytes, or less on a worker with little memory.
func workMemory() int64 {
	if budget := datasetMemoryBudget(); budget > 0 {
		return min(workMemoryBytes, budget)
	}
	return workMemoryBytes
}

// joinSide is one input: held in memory (data) or stored (ref).
type joinSide struct {
	data   *common.DataSet
	ref    *artifact.DatasetRef
	schema columnSchema
}

func (s joinSide) columns() []string {
	if s.ref != nil {
		return s.ref.Columns
	}
	return s.data.Columns
}

func (s joinSide) rowCount() int64 {
	if s.ref != nil {
		return s.ref.RowCount
	}
	return int64(len(s.data.Rows))
}

// each calls f with the rows in order. key is the column to join on.
func (s joinSide) each(ctx context.Context, outputs *nodeOutputs, key string, f func(joinInput) error) error {
	ordinal := int64(0)
	batch := func(rows []common.DataRow) error {
		for _, row := range rows {
			k, ok := joinValueKey(row[key])
			if err := f(joinInput{ordinal: ordinal, key: k, hasKey: ok, row: row}); err != nil {
				return err
			}
			ordinal++
		}
		return ctx.Err()
	}
	if s.ref == nil {
		return batch(s.data.Rows)
	}
	batches, closer, err := outputs.OpenBatches(s.ref)
	if err != nil {
		return fmt.Errorf("open join input: %w", err)
	}
	defer closer.Close()
	for {
		ds, err := batches.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read join input: %w", err)
		}
		if err := batch(ds.Rows); err != nil {
			return err
		}
	}
}

// streamJoin joins two inputs into a stored dataset. partitions is how many
// the join was split into, 0 when the right side fit in memory.
func streamJoin(ctx context.Context, outputs *nodeOutputs, left, right joinSide, plan *joinPlan, memory int64) (ref *artifact.DatasetRef, partitions int, err error) {
	if ref, err = joinOnColumns(ctx, outputs, left, right, plan, memory); ref != nil || err != nil {
		return ref, 0, err
	}
	var spill *joinSpill
	defer func() {
		if spill != nil {
			spill.discard()
		}
	}()
	ref, err = streamOut(outputs, func(write func(*common.DataSet) error) ([]string, error) {
		out := &joinWriter{columns: plan.columns, write: write}
		index := newJoinIndex(plan)
		held, bytes := []joinInput(nil), int64(0)
		err := right.each(ctx, outputs, plan.rightKey, func(in joinInput) error {
			if spill != nil {
				return spill.addRight(in)
			}
			held = append(held, in)
			bytes += estimateRowBytes(in.row)
			if bytes <= memory {
				return nil
			}
			perRow := bytes / int64(len(held))
			var err error
			if spill, err = newJoinSpill(plan, joinPartitions(perRow*right.rowCount(), memory)); err != nil {
				return err
			}
			for _, in := range held {
				if err := spill.addRight(in); err != nil {
					return err
				}
			}
			held = nil
			return nil
		})
		if err != nil {
			return nil, err
		}

		if spill == nil {
			for _, in := range held {
				index.add(in)
			}
			held = nil
			if err := left.each(ctx, outputs, plan.leftKey, func(in joinInput) error { return index.probe(in, out.add) }); err != nil {
				return nil, err
			}
			if err := index.unmatched(out.add); err != nil {
				return nil, err
			}
			return plan.columns, out.flush()
		}

		partitions = len(spill.right)
		if err := left.each(ctx, outputs, plan.leftKey, spill.addLeft); err != nil {
			return nil, err
		}
		if err := spill.join(ctx, out.add); err != nil {
			return nil, err
		}
		return plan.columns, out.flush()
	})
	return ref, partitions, err
}

// joinSides returns the two inputs of a join that should stream: one or both
// are stored. It returns nil for a join that runs in memory.
func (r *Runner) joinSides(node models.Node, outputs *nodeOutputs, edgeStates []edgeResolution) []joinSide {
	if node.Type != models.NodeTypeJoin || !r.canStream(node, outputs) {
		return nil
	}
	var sides []joinSide
	stored := false
	for i, edge := range r.pipe.Edges {
		if edge.To != node.ID || edgeStates[i] != edgeActive {
			continue
		}
		side := joinSide{schema: outputs.Schema(sourceKey(edge))}
		if ref, ok := outputs.GetRef(sourceKey(edge)); ok {
			if len(ref.Columns) == 0 {
				return nil // the columns are only known once the rows are read
			}
			side.ref, stored = ref, true
		} else if ds, ok := outputs.inlineOutput(sourceKey(edge)); ok {
			side.data = ds
		} else {
			return nil
		}
		sides = append(sides, side)
	}
	if !stored || len(sides) != 2 {
		return nil
	}
	return sides
}

func (r *Runner) runJoinStreamed(ctx context.Context, node models.Node, sides []joinSide, outputs *nodeOutputs) (nodeExecutionResult, error) {
	cfg, err := parseJoinConfig(node)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	left, right := sides[0], sides[1]
	plan, err := newJoinPlan(left.columns(), right.columns(), cfg.leftKey, cfg.rightKey, cfg.joinType, cfg.options)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	schema, err := cfg.outputSchema([]columnSchema{left.schema, right.schema}, left.columns(), right.columns())
	if err != nil {
		return nodeExecutionResult{}, err
	}
	ref, partitions, err := streamJoin(ctx, outputs, left, right, plan, workMemory())
	if err != nil {
		return nodeExecutionResult{}, err
	}
	how := "with the right side in memory"
	if partitions > 0 {
		how = fmt.Sprintf("on disk in %d parts", partitions)
	}
	r.log(node.ID, models.LogLevelInfo, "%s join on %s=%s: %d + %d -> %d rows, streamed %s",
		cfg.joinType, cfg.leftKey, cfg.rightKey, left.rowCount(), right.rowCount(), ref.RowCount, how)
	return nodeExecutionResult{outputRef: ref, outputSchema: schema}, nil
}

// joinPartitions is how many partitions leave each one half the memory, so
// that one with more than its share of the rows still fits.
func joinPartitions(rightBytes, memory int64) int {
	return int(min(max(2*rightBytes/memory+1, 2), openSpoolsMax))
}

// joinWriter batches output rows.
type joinWriter struct {
	columns []string
	rows    []common.DataRow
	write   func(*common.DataSet) error
}

func (w *joinWriter) add(_ int64, row common.DataRow) error {
	w.rows = append(w.rows, row)
	if len(w.rows) < joinBatchRows {
		return nil
	}
	return w.flush()
}

func (w *joinWriter) flush() error {
	if len(w.rows) == 0 {
		return nil
	}
	err := w.write(&common.DataSet{Columns: w.columns, Rows: w.rows})
	w.rows = nil
	return err
}

// joinSpill is a join split into partitions on disk.
type joinSpill struct {
	plan        *joinPlan
	dir         string
	seed        maphash.Seed
	left, right []*rowSpool
	open        []*rowSpool // every spool there is
}

func newJoinSpill(plan *joinPlan, partitions int) (_ *joinSpill, err error) {
	dir, err := os.MkdirTemp("", "brokoli-join-")
	if err != nil {
		return nil, fmt.Errorf("make room for the join: %w", err)
	}
	s := &joinSpill{plan: plan, dir: dir, seed: maphash.MakeSeed()}
	for range partitions {
		left, lerr := s.spool(plan.leftColumns)
		right, rerr := s.spool(plan.rightColumns)
		if err := errors.Join(lerr, rerr); err != nil {
			s.discard()
			return nil, err
		}
		s.left, s.right = append(s.left, left), append(s.right, right)
	}
	return s, nil
}

func (s *joinSpill) spool(columns []string) (*rowSpool, error) {
	spool, err := newRowSpool(s.dir, columns)
	if err != nil {
		return nil, fmt.Errorf("make room for the join: %w", err)
	}
	s.open = append(s.open, spool)
	return spool, nil
}

// discard removes everything on disk.
func (s *joinSpill) discard() {
	for _, spool := range s.open {
		spool.discard() // those already read are gone: a second time does nothing
	}
	if err := os.RemoveAll(s.dir); err != nil {
		common.SLog().Warn("temporary files of a join were not removed", "dir", s.dir, "error", err)
	}
}

func (s *joinSpill) partition(key string) int {
	return int(maphash.String(s.seed, key) % uint64(len(s.right))) // #nosec G115 -- less than the number of partitions
}

// addRight and addLeft drop a row without a key when only a match could
// have kept it.
func (s *joinSpill) addRight(in joinInput) error {
	if !in.hasKey && !s.plan.rightNulls {
		return nil
	}
	return s.right[s.partition(in.key)].write(in)
}

func (s *joinSpill) addLeft(in joinInput) error {
	if !in.hasKey && !s.plan.leftNulls {
		return nil
	}
	return s.left[s.partition(in.key)].write(in)
}

// join joins each partition by itself and then emits all their results in
// the order an unsplit join has: by left row, then the unmatched right rows.
func (s *joinSpill) join(ctx context.Context, emit func(ordinal int64, row common.DataRow) error) error {
	var matched, unmatched []*rowSpool
	for i := range s.right {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, rest, err := s.joinPartition(ctx, i)
		if err != nil {
			return fmt.Errorf("join partition %d of %d: %w", i+1, len(s.right), err)
		}
		matched, unmatched = append(matched, rows), append(unmatched, rest)
	}
	byOrdinal := func(spools []*rowSpool) error {
		return mergeSpools(ctx, spools, func(in joinInput) int64 { return in.ordinal }, cmp.Compare[int64],
			func(in joinInput) error { return emit(in.ordinal, in.row) })
	}
	if err := byOrdinal(matched); err != nil {
		return err
	}
	return byOrdinal(unmatched)
}

func (s *joinSpill) joinPartition(ctx context.Context, i int) (matched, unmatched *rowSpool, err error) {
	index := newJoinIndex(s.plan)
	budget, bytes := datasetMemoryBudget(), int64(0)
	if err := drainSpool(ctx, s.right[i], func(in joinInput) error {
		if bytes += estimateRowBytes(in.row); budget > 0 && bytes > budget {
			return fmt.Errorf("too many right rows share few values of %q to hold in memory (budget %s, BROKOLI_DATASET_MEMORY_BUDGET overrides it); "+
				"swap the inputs so the side with fewer rows per key is on the right, or reduce that side first", s.plan.rightKey, humanBytes(budget))
		}
		index.add(in)
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if matched, err = s.spool(s.plan.columns); err != nil {
		return nil, nil, err
	}
	if unmatched, err = s.spool(s.plan.columns); err != nil {
		return nil, nil, err
	}
	into := func(spool *rowSpool) func(int64, common.DataRow) error {
		return func(ordinal int64, row common.DataRow) error {
			return spool.write(joinInput{ordinal: ordinal, row: row})
		}
	}
	if err := drainSpool(ctx, s.left[i], func(in joinInput) error { return index.probe(in, into(matched)) }); err != nil {
		return nil, nil, err
	}
	if err := index.unmatched(into(unmatched)); err != nil {
		return nil, nil, err
	}
	return matched, unmatched, nil
}

// drainSpool reads a spool to its end and removes it, so that disk space is
// given back as the join goes on.
func drainSpool(ctx context.Context, spool *rowSpool, f func(joinInput) error) error {
	r, err := spool.rewind()
	if err != nil {
		return err
	}
	for n := 0; ; n++ {
		if n%joinBatchRows == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		in, err := r.next()
		if err == io.EOF {
			spool.discard()
			return nil
		}
		if err != nil {
			return err
		}
		if err := f(in); err != nil {
			return err
		}
	}
}

// mergeSpools emits the rows of spools in the order that compare gives their
// keys. Each spool is in that order by itself. Of rows whose keys are equal, those
// of an earlier spool come first.
func mergeSpools[K any](ctx context.Context, spools []*rowSpool, keyOf func(joinInput) K, compare func(a, b K) int, emit func(joinInput) error) error {
	merge := &spoolHeap[K]{compare: compare}
	for i, spool := range spools {
		r, err := spool.rewind()
		if err != nil {
			return err
		}
		in, err := r.next()
		if err == io.EOF {
			continue
		}
		if err != nil {
			return err
		}
		merge.heads = append(merge.heads, spoolHead[K]{in, keyOf(in), i, r})
	}
	heap.Init(merge)
	for n := 0; len(merge.heads) > 0; n++ {
		if n%joinBatchRows == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		first := &merge.heads[0]
		if err := emit(first.in); err != nil {
			return err
		}
		in, err := first.r.next()
		if err == io.EOF {
			heap.Pop(merge)
			continue
		}
		if err != nil {
			return err
		}
		first.in, first.key = in, keyOf(in)
		heap.Fix(merge, 0)
	}
	return nil
}

// spoolHead is a spool and the next row it has.
type spoolHead[K any] struct {
	in    joinInput
	key   K
	spool int
	r     *rowSpoolReader
}

type spoolHeap[K any] struct {
	heads   []spoolHead[K]
	compare func(a, b K) int
}

func (h *spoolHeap[K]) Len() int { return len(h.heads) }
func (h *spoolHeap[K]) Less(i, j int) bool {
	if order := h.compare(h.heads[i].key, h.heads[j].key); order != 0 {
		return order < 0
	}
	return h.heads[i].spool < h.heads[j].spool
}
func (h *spoolHeap[K]) Swap(i, j int) { h.heads[i], h.heads[j] = h.heads[j], h.heads[i] }
func (h *spoolHeap[K]) Push(x any)    { h.heads = append(h.heads, x.(spoolHead[K])) }
func (h *spoolHeap[K]) Pop() any {
	last := h.heads[len(h.heads)-1]
	h.heads = h.heads[:len(h.heads)-1]
	return last
}
