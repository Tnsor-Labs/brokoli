package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// itemResult is how one item of a fan-out ended. An item that never started has
// none of these.
type itemResult struct {
	out   *common.DataSet
	err   error
	waits *WaitParkError
	// stored says that the item ended before this run was woken. Its output is
	// read from the artifact store when every item has ended, and not before: a
	// run can be woken many times until then.
	stored bool
}

// fanOut runs runItem once per item and combines the results: the part of
// mapping that every node type shares (ADR-050). It enforces the item limit,
// gives the items their keys, reuses the ones that succeeded in an earlier
// attempt of the node in this run, runs the rest up to cfg.parallelism(remote)
// at once, and applies cfg.OnItemFailure. runItem calls runMappedItem, which
// records the item.
func (r *Runner) fanOut(ctx context.Context, node models.Node, cfg *expansionConfig, rows []common.DataRow, attempt int, remote bool, runItem func(ctx context.Context, item mappedItem) (*common.DataSet, error)) (*common.DataSet, error) {
	for _, w := range cfg.limits.Warnings {
		r.log(node.ID, models.LogLevelWarning, "%s", w)
	}
	items, err := r.mappedItems(ctx, node, cfg, rows, attempt, remote)
	if err != nil {
		return nil, err
	}
	parallel := cfg.parallelism(remote)
	if remote && cfg.MaxParallel > parallel {
		r.log(node.ID, models.LogLevelInfo, "expansion: map.max_parallel is %d; dispatching at most %d item(s) to remote workers at once (%s)", cfg.MaxParallel, parallel, envMapMaxRemoteParallel)
	}
	r.log(node.ID, models.LogLevelInfo, "expansion: fanning out into %d instance(s), %d at a time", len(items), parallel)

	results := make([]itemResult, len(items))
	pending, err := r.earlierResults(items, results)
	if err != nil {
		return nil, err
	}
	reused := 0
	for _, res := range results {
		if res.out != nil {
			reused++
		}
	}
	r.runItems(ctx, items, pending, results, parallel, cfg.OnItemFailure == onItemFailureFail, runItem)
	for _, i := range pending {
		if results[i].out != nil {
			r.rememberExpansionInstance(node.ID, items[i].key, results[i].out)
		}
	}

	if err := r.parkItems(node, cfg, items, results); err != nil {
		return nil, err
	}
	if err := r.itemFailures(node, cfg, items, results); err != nil {
		return nil, err
	}
	if reused > 0 {
		r.log(node.ID, models.LogLevelInfo, "expansion: retry reused %d instance(s) that already succeeded on a prior attempt, re-ran %d", reused, len(items)-reused)
	}
	return r.combineItems(node, items, results)
}

// mappedItems checks how many items there are and gives each its key.
func (r *Runner) mappedItems(ctx context.Context, node models.Node, cfg *expansionConfig, rows []common.DataRow, attempt int, remote bool) ([]mappedItem, error) {
	if len(rows) > cfg.MaxInstances {
		return nil, itemLimitError(node, cfg, len(rows))
	}
	// The items count towards the limit of the run when they are found, and once
	// per node: a retry has the same ones. A group in a group fans out with the
	// attempt of the outer node, so every level of a first attempt counts, which
	// is what bounds nesting.
	if attempt == 0 {
		if err := r.chargeInstanceBudget(node, cfg, len(rows)); err != nil {
			return nil, err
		}
	}
	keys, err := instanceKeys(node, cfg, rows)
	if err != nil {
		return nil, err
	}
	items := make([]mappedItem, len(rows))
	for i, key := range keys {
		items[i] = mappedItem{node: node, attempt: attempt, index: i, total: len(rows), key: itemScope(ctx) + key, remote: remote}
	}
	return items, nil
}

// earlierResults fills in the results of the items that need not run, and
// returns the other ones.
func (r *Runner) earlierResults(items []mappedItem, results []itemResult) (pending []int, err error) {
	for i, item := range items {
		earlier, err := r.earlierItem(item.node, item.key)
		if err != nil {
			return nil, err
		}
		if earlier != nil && earlier.NodeAttempt == item.attempt {
			switch earlier.Status {
			case models.RunStatusSuccess:
				results[i].stored = true
				continue
			case models.RunStatusFailed:
				results[i].err = errors.New(earlier.Error)
				continue
			}
		}
		out, ok := r.reusedExpansionInstance(item.node.ID, item.key)
		if !ok && earlier != nil && earlier.Status == models.RunStatusSuccess {
			if out, err = r.artifactStore.ReadArtifact(r.run.ID, item.node.ID, item.key); err == nil {
				ok = true
				r.rememberExpansionInstance(item.node.ID, item.key, out)
			}
		}
		if !ok {
			pending = append(pending, i)
			continue
		}
		if err := r.recordReusedItem(item, out); err != nil {
			return nil, itemError(item, "recording the reuse", err)
		}
		results[i].out = out
	}
	return pending, nil
}

func itemError(item mappedItem, doing string, err error) error {
	return fmt.Errorf("node %s (%s): expansion instance %d/%d (key=%s): %s: %w",
		item.node.Name, item.node.ID, item.index+1, item.total, item.key, doing, err)
}

// runItems runs the pending items, at most parallel at once, and writes to
// results. With stopOnFailure no item starts after one has failed. The ones that
// run then still finish, so that a retry can use their results. An item that
// waits keeps its place.
func (r *Runner) runItems(ctx context.Context, items []mappedItem, pending []int, results []itemResult, parallel int, stopOnFailure bool, runItem func(ctx context.Context, item mappedItem) (*common.DataSet, error)) {
	places := make(chan bool, parallel) // false: an item that waits has it
	for range parallel {
		places <- true
	}
	var stopped atomic.Bool
	var wg sync.WaitGroup
	defer wg.Wait()
	held := 0
	for _, i := range pending {
		for held < parallel && !<-places {
			held++
		}
		if held == parallel || stopOnFailure && stopped.Load() {
			return
		}
		wg.Go(func() {
			item, res := items[i], &results[i]
			out, err := runItem(ctx, item)
			parked, waits := errors.AsType[*WaitParkError](err)
			switch {
			case waits:
				res.waits = parked
			case err != nil:
				res.err = fmt.Errorf("node %s (%s): expansion instance %d/%d (key=%s) failed: %w",
					item.node.Name, item.node.ID, item.index+1, item.total, item.key, err)
				stopped.Store(true)
			default:
				res.out = out
			}
			places <- res.waits == nil
		})
	}
}

// parkItems returns the signal to park the run if an item waits, and nil if none
// does or if the node has failed anyway. What the other items have returned is
// stored for the woken run.
func (r *Runner) parkItems(node models.Node, cfg *expansionConfig, items []mappedItem, results []itemResult) error {
	var parked []*WaitParkError
	for _, res := range results {
		if res.err != nil && cfg.OnItemFailure == onItemFailureFail {
			return nil
		}
		if res.waits != nil {
			parked = append(parked, res.waits)
		}
	}
	if len(parked) == 0 {
		return nil
	}
	for i, res := range results {
		if res.out == nil {
			continue
		}
		if err := r.artifactStore.WriteArtifact(r.run.ID, node.ID, items[i].key, res.out); err != nil {
			return itemError(items[i], "keep its output while others wait", err)
		}
	}
	if !r.quietly() {
		r.log(node.ID, models.LogLevelInfo, "expansion: %d instance(s) wait, and the run goes on when one of them can", len(parked))
	}
	return parkOnAny(node.ID, parked)
}

// itemFailures returns the error of a node whose items failed, or nil if none
// did or if the node goes on without them.
func (r *Runner) itemFailures(node models.Node, cfg *expansionConfig, items []mappedItem, results []itemResult) error {
	const maxNamed = 10
	var first error
	var named []string
	failed := 0
	for i, res := range results {
		if res.err == nil {
			continue
		}
		if failed++; failed == 1 {
			first = res.err
		}
		if failed <= maxNamed {
			named = append(named, items[i].key)
		}
	}
	if failed > maxNamed {
		named = append(named, fmt.Sprintf("and %d more", failed-maxNamed))
	}
	switch {
	case failed == 0:
		return nil
	case cfg.OnItemFailure == onItemFailureSkip && failed < len(items):
		r.log(node.ID, models.LogLevelWarning, "expansion: %d of %d item(s) failed and were left out of the output (map.on_item_failure=skip): %s",
			failed, len(items), strings.Join(named, ", "))
		return nil
	case failed == 1:
		return first
	}
	return fmt.Errorf("node %s (%s): %d of %d expansion instances failed (%s); first: %w", node.Name, node.ID, failed, len(items), strings.Join(named, ", "), first)
}

// combineItems makes the output of the node of what its items returned, in the
// order of the items.
func (r *Runner) combineItems(node models.Node, items []mappedItem, results []itemResult) (*common.DataSet, error) {
	outputs := make([]*common.DataSet, 0, len(items))
	for i, res := range results {
		if res.stored {
			var err error
			if res.out, err = r.artifactStore.ReadArtifact(r.run.ID, node.ID, items[i].key); err != nil {
				return nil, itemError(items[i], "read its output from before the wait", err)
			}
		}
		if res.out != nil {
			outputs = append(outputs, res.out)
		}
	}
	combined, err := combineExpansionResults(outputs)
	if err != nil {
		return nil, fmt.Errorf("node %s (%s): combining %d expansion instance result(s): %w", node.Name, node.ID, len(outputs), err)
	}
	if mappableSinks[node.Type] {
		r.log(node.ID, models.LogLevelInfo, "expansion: %d of %d item(s) written", len(outputs), len(items))
		return combined, nil
	}
	r.log(node.ID, models.LogLevelInfo, "expansion: combined %d instance result(s) into %d rows (%d columns)",
		len(outputs), len(combined.Rows), len(combined.Columns))
	return combined, nil
}

// mapOver returns the map of a node and the rows it runs over: in a dry run,
// the first few.
func (r *Runner) mapOver(node models.Node, edgeInputsByFrom map[string]*common.DataSet) (*expansionConfig, []common.DataRow, error) {
	cfg, err := parseMapConfig(node)
	if err != nil {
		return nil, nil, err
	}
	rows, err := resolveExpansionItems(node, cfg, edgeInputsByFrom)
	if err != nil {
		return nil, nil, err
	}
	if r.dryRun && len(rows) > dryRunMappedItems {
		r.log(node.ID, models.LogLevelInfo, "dry run: mapping the first %d of %d item(s)", dryRunMappedItems, len(rows))
		rows = rows[:dryRunMappedItems]
	}
	return cfg, rows, nil
}
