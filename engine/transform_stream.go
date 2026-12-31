package engine

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Every list of rules runs over a stored input a batch at a time. A rule that
// looks at one row, or at one row and the keys before it, passes the rows on.
// An aggregate and a sort have to see all rows first. They end a stage: an
// aggregate keeps its groups, a sort goes to the disk when its rows are too
// many, and the rules after them are a stage of their own.

// transformStreamPlan is a list of rules in stages.
type transformStreamPlan struct {
	first  int // the position in the list of its first rule
	prefix []TransformRule
	// One of them, or none in the last stage.
	agg  *TransformRule
	sort *TransformRule
	next *transformStreamPlan // the rules after it, nil for none
}

// planTransformRules returns the stages of a list of rules. It does not know
// every type a list may have: a wrong one is for the caller to report.
func planTransformRules(rules []TransformRule) (transformStreamPlan, bool) {
	return planStage(rules, 0)
}

func planStage(rules []TransformRule, first int) (transformStreamPlan, bool) {
	plan := transformStreamPlan{first: first}
	for i, rule := range rules {
		switch rule.Type {
		case "aggregate", "agg":
			plan.agg = &rule
		case "sort":
			plan.sort = &rule
		default:
			if _, known := transformRuleRequirements[rule.Type]; !known {
				return transformStreamPlan{}, false
			}
			plan.prefix = append(plan.prefix, rule)
			continue
		}
		if i == len(rules)-1 {
			return plan, true
		}
		next, ok := planStage(rules[i+1:], first+i+1)
		plan.next = &next
		return plan, ok
	}
	return plan, true
}

// streamTransformToRef applies rules to a stored input and stores the result.
// Neither is ever in memory as a whole.
//
// The rules are not logged one by one, as runTransform does, since they run
// once for each batch.
func streamTransformToRef(ctx context.Context, outputs *nodeOutputs, inputRef *artifact.DatasetRef, plan transformStreamPlan) (*artifact.DatasetRef, error) {
	if ref, err := sortOnColumns(ctx, outputs, inputRef, plan, workMemory()); ref != nil || err != nil {
		return ref, err
	}
	batches, closer, err := outputs.OpenBatches(inputRef)
	if err != nil {
		return nil, fmt.Errorf("open streamed input: %w", err)
	}
	defer closer.Close()
	if plan.sort == nil {
		reuseRows(batches) // a batch is written, or added to its groups, before the next
	}
	input := newCarriedInput(batches, plan)

	return streamRowsOut(outputs, func(write func(rowBatch) error) ([]string, error) {
		stage, err := newTransformStage(plan, func(ds *common.DataSet) error {
			return write(input.output(ds))
		})
		if err != nil {
			return nil, err
		}
		defer stage.discard()
		// The rules see the columns before there is a row, so an input without
		// any has the columns of the result, and an error of its rules.
		if err := stage.add(ctx, &common.DataSet{Columns: slices.Clone(inputRef.Columns)}); err != nil {
			return nil, err
		}
		for {
			batch, err := input.Next()
			if err == io.EOF {
				return stage.finish(ctx)
			}
			if err != nil {
				return nil, fmt.Errorf("read streamed input: %w", err)
			}
			if err := stage.add(ctx, batch); err != nil {
				return nil, err
			}
		}
	})
}

// transformStage runs the rules of one stage. What they give goes to the stage
// after it, or is written.
type transformStage struct {
	plan    transformStreamPlan
	seen    map[int]*deduplicator // of the prefix, by position
	agg     *streamAggState
	sorter  *rowSorter
	next    *transformStage
	write   func(*common.DataSet) error
	columns []string // after the rules of the prefix
}

func newTransformStage(plan transformStreamPlan, write func(*common.DataSet) error) (*transformStage, error) {
	s := &transformStage{plan: plan, write: write, seen: map[int]*deduplicator{}}
	for i, rule := range plan.prefix {
		if rule.Type == "deduplicate" || rule.Type == "dedup" {
			s.seen[i] = newDeduplicator(rule, datasetMemoryBudget())
		}
	}
	var err error
	switch last := plan.first + len(plan.prefix); {
	case plan.agg != nil:
		if s.agg, err = newStreamAggState(*plan.agg); err != nil {
			return nil, ruleError(last, *plan.agg, err)
		}
	case plan.sort != nil:
		if err = transformRuleError(*plan.sort); err != nil {
			return nil, ruleError(last, *plan.sort, err)
		}
		s.sorter = newRowSorter(*plan.sort, workMemory())
	}
	if plan.next != nil {
		s.next, err = newTransformStage(*plan.next, write)
	}
	return s, err
}

// add runs the rules over a batch.
func (s *transformStage) add(ctx context.Context, batch *common.DataSet) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	batch.Columns = slices.Clone(batch.Columns) // it may be the list of the input's reference
	for i, rule := range s.plan.prefix {
		apply := applyRule
		if seen := s.seen[i]; seen != nil {
			apply = seen.applyRule
		}
		if err := apply(rule, batch); err != nil {
			return ruleError(s.plan.first+i, rule, err)
		}
	}
	s.columns = batch.Columns
	switch {
	case s.agg != nil:
		s.agg.fold(batch)
		return nil
	case s.sorter != nil:
		return s.sorter.add(ctx, batch)
	default:
		return s.write(batch)
	}
}

// finish passes on what the stage has kept, and returns the columns of the
// result.
func (s *transformStage) finish(ctx context.Context) ([]string, error) {
	pass := s.write
	if s.next != nil {
		pass = func(batch *common.DataSet) error { return s.next.add(ctx, batch) }
	}
	switch {
	case s.agg != nil:
		groups := s.agg.finalize()
		s.columns = groups.Columns
		if err := pass(groups); err != nil {
			return nil, err
		}
	case s.sorter != nil:
		if err := pass(&common.DataSet{Columns: s.columns}); err != nil {
			return nil, err
		}
		if err := s.sorter.each(ctx, pass); err != nil {
			return nil, err
		}
	}
	if s.next != nil {
		return s.next.finish(ctx)
	}
	return s.columns, nil
}

// discard gives back what the stages have on disk.
func (s *transformStage) discard() {
	if s.sorter != nil {
		s.sorter.discard()
	}
	if s.next != nil {
		s.next.discard()
	}
}
