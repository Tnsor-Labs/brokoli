package engine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// A group whose items wait (#1241).
//
// A `call` or a `wait` in a group parks its item, and the run parks when no
// item can go on. An item that waits keeps its slot of map.max_parallel, so
// that many called pipelines run at once and not one per item. The run is
// woken as soon as one of the items can go on.
//
// A woken run is executed by another runner, maybe in another process. What
// it needs is in the store: how each item ended is in its instance record,
// and the outputs are artifacts. An item that waits has its progress there
// too, so that the nodes before the one that waits do not run twice.

// earlierItem is the record of an item of a group that waited, or that ran
// before the run was woken, or nil. No other mapped node can have been left
// half done.
func (r *Runner) earlierItem(node models.Node, key string) (*models.ExpansionInstance, error) {
	if parked, ok := r.parkedItems.Load(instanceRef{node.ID, key}); ok {
		return parked.(*models.ExpansionInstance), nil
	}
	if r.earlierItems == nil || node.Type != models.NodeTypeGroup {
		return nil, nil
	}
	items, err := r.earlierItems()
	if err != nil {
		return nil, fmt.Errorf("find the items that ran before the wait: %w", err)
	}
	return items[instanceRef{node.ID, key}], nil
}

type instanceRef struct{ nodeID, key string }

// itemsOf returns a function that reads the item records of a run when one is
// first asked for. Of the records of one item, the last attempt's counts.
func itemsOf(st store.Store, runID string) func() (map[instanceRef]*models.ExpansionInstance, error) {
	return func() (map[instanceRef]*models.ExpansionInstance, error) {
		instances, ok := st.(store.ExpansionInstanceStore)
		if !ok {
			return nil, nil
		}
		records, err := instances.ListExpansionInstancesByRun(runID)
		if err != nil {
			return nil, err
		}
		items := make(map[instanceRef]*models.ExpansionInstance, len(records))
		for i := range records {
			rec := &records[i]
			ref := instanceRef{rec.NodeID, rec.InstanceKey}
			if seen := items[ref]; seen == nil || rec.NodeAttempt >= seen.NodeAttempt {
				items[ref] = rec
			}
		}
		return items, nil
	}
}

// itemProgress is how far a waiting item of a group has come.
type itemProgress struct {
	done    map[string]doneNode // by node ID
	waiting string              // the node that waits
	since   time.Time
}

type doneNode struct {
	hasOutput bool
	condition *bool // a condition node's decision
}

const (
	progressKey = "progress" // no item key: those start with "key:" or "idx:"

	// The columns of a progress record, which has a row per node.
	progressNode   = "node"
	progressState  = "state"
	progressBranch = "branch" // a condition node's decision
	progressSince  = "since"

	stateWaiting = "waiting"
	stateDone    = "done"
	stateOutput  = "output" // done, and its output is stored
)

func (p *itemProgress) nodeDone(id string) (doneNode, bool) {
	if p == nil {
		return doneNode{}, false
	}
	node, ok := p.done[id]
	return node, ok
}

// loadProgress returns the progress of the item ctx runs for, or nil if it
// has not waited.
func (r *Runner) loadProgress(ctx context.Context, group models.Node, key string) (*itemProgress, error) {
	scope := itemScope(ctx)
	if p, ok := r.itemProgress.Load(scope); ok {
		return p.(*itemProgress), nil
	}
	rec, err := r.earlierItem(group, key)
	if err != nil || rec == nil || rec.Status != models.RunStatusWaiting {
		return nil, err
	}
	ds, err := r.artifactStore.ReadArtifact(r.run.ID, group.ID, scope+progressKey)
	if err != nil {
		return nil, fmt.Errorf("read how far the item had come before it waited: %w", err)
	}
	p := &itemProgress{done: map[string]doneNode{}}
	for _, row := range ds.Rows {
		id, _ := row[progressNode].(string)
		switch state, _ := row[progressState].(string); state {
		case stateWaiting:
			p.waiting = id
			since, _ := row[progressSince].(string)
			if p.since, err = time.Parse(time.RFC3339Nano, since); err != nil {
				return nil, fmt.Errorf("read since when node %s waits: %w", id, err)
			}
			r.waitingSince.LoadOrStore(scope+id, p.since)
		default:
			node := doneNode{hasOutput: state == stateOutput}
			if branch, _ := row[progressBranch].(string); branch != "" {
				node.condition = new(branch == strconv.FormatBool(true))
			}
			p.done[id] = node
		}
	}
	r.itemProgress.Store(scope, p)
	return p, nil
}

// saveProgress keeps what the item's nodes have done, for when it goes on.
// before is its progress when it was last saved, or nil.
func (r *Runner) saveProgress(ctx context.Context, group models.Node, before *itemProgress, results map[string]nodeExecutionResult, waiting string) error {
	if r.artifactStore == nil {
		return errors.New("a wait or a call in a group needs a store for the outputs of the nodes, and this server has none")
	}
	scope := itemScope(ctx)
	ds := &common.DataSet{Columns: []string{progressNode, progressState, progressBranch, progressSince}}
	since := r.waitDeadline(ctx, models.Node{ID: waiting}, 0)
	now := &itemProgress{done: map[string]doneNode{}, waiting: waiting, since: since}
	changed := before == nil || before.waiting != waiting
	for _, node := range group.Nodes {
		result, ran := results[node.ID]
		if !ran {
			continue
		}
		hasOutput := result.output != nil && len(result.output.Columns) > 0
		if was, known := before.nodeDone(node.ID); known {
			hasOutput = was.hasOutput // it was not read back if nothing needs it
		} else {
			changed = true
			if hasOutput {
				if err := r.artifactStore.WriteArtifact(r.run.ID, node.ID, scope, result.output); err != nil {
					return fmt.Errorf("keep the output of node %s while the item waits: %w", node.ID, err)
				}
			}
		}
		now.done[node.ID] = doneNode{hasOutput, result.condition}
		state, branch := stateDone, ""
		if hasOutput {
			state = stateOutput
		}
		if result.condition != nil {
			branch = strconv.FormatBool(*result.condition)
		}
		ds.Rows = append(ds.Rows, common.DataRow{progressNode: node.ID, progressState: state, progressBranch: branch, progressSince: ""})
	}
	if changed {
		ds.Rows = append(ds.Rows, common.DataRow{progressNode: waiting, progressState: stateWaiting, progressBranch: "",
			progressSince: since.Format(time.RFC3339Nano)})
		if err := r.artifactStore.WriteArtifact(r.run.ID, group.ID, scope+progressKey, ds); err != nil {
			return fmt.Errorf("keep how far the item has come while it waits: %w", err)
		}
	}
	r.itemProgress.Store(scope, now)
	return nil
}

// stillWaits asks the node that an item waits at again, and returns its signal
// if the item cannot go on. The item then stays as it is recorded. A group
// inside a group has to look at its own items, so it is run.
func (r *Runner) stillWaits(ctx context.Context, prepare map[string]func() (preparedNode, error), progress *itemProgress) *WaitParkError {
	if progress == nil || prepare[progress.waiting] == nil {
		return nil
	}
	node, err := prepare[progress.waiting]()
	if err != nil {
		return nil // reported when the item goes on
	}
	switch node.Type {
	case models.NodeTypeCall:
		if child, findErr := r.calledRun(ctx, node.Node); findErr == nil && child != nil && !isTerminalRunStatus(child.Status) {
			err = r.parkOnChild(ctx, node.Node, child.ID)
		}
	case models.NodeTypeWait:
		_, err = r.runWait(ctx, node.Node, nil)
	default:
		err = r.restingStep(ctx, node.Node)
	}
	parked, _ := errors.AsType[*WaitParkError](err)
	return parked
}
