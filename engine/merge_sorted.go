package engine

import (
	"container/heap"
	"context"
	"io"
)

// rowSource gives one row after the other, and io.EOF after the last.
type rowSource[R any] interface{ next() (R, error) }

// mergeSorted emits the rows of sources in the order that compare gives their
// keys. Each source is in that order by itself. Of rows whose keys are equal,
// those of an earlier source come first.
func mergeSorted[R, K any](ctx context.Context, sources []rowSource[R], keyOf func(R) K, compare func(a, b K) int, emit func(R) error) error {
	merge := &mergeHeap[R, K]{compare: compare}
	for i, source := range sources {
		row, err := source.next()
		if err == io.EOF {
			continue
		}
		if err != nil {
			return err
		}
		merge.heads = append(merge.heads, mergeHead[R, K]{row, keyOf(row), i})
	}
	heap.Init(merge)
	for n := 0; len(merge.heads) > 0; n++ {
		if n%joinBatchRows == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		first := &merge.heads[0]
		if err := emit(first.row); err != nil {
			return err
		}
		row, err := sources[first.source].next()
		if err == io.EOF {
			heap.Pop(merge)
			continue
		}
		if err != nil {
			return err
		}
		first.row, first.key = row, keyOf(row)
		heap.Fix(merge, 0)
	}
	return nil
}

// mergeHead is the next row of a source.
type mergeHead[R, K any] struct {
	row    R
	key    K
	source int
}

type mergeHeap[R, K any] struct {
	heads   []mergeHead[R, K]
	compare func(a, b K) int
}

func (h *mergeHeap[R, K]) Len() int { return len(h.heads) }
func (h *mergeHeap[R, K]) Less(i, j int) bool {
	if order := h.compare(h.heads[i].key, h.heads[j].key); order != 0 {
		return order < 0
	}
	return h.heads[i].source < h.heads[j].source
}
func (h *mergeHeap[R, K]) Swap(i, j int) { h.heads[i], h.heads[j] = h.heads[j], h.heads[i] }
func (h *mergeHeap[R, K]) Push(x any)    { h.heads = append(h.heads, x.(mergeHead[R, K])) }
func (h *mergeHeap[R, K]) Pop() any {
	last := h.heads[len(h.heads)-1]
	h.heads = h.heads[:len(h.heads)-1]
	return last
}
