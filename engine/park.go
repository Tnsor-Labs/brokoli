package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// waitsForAny is the condition of a run in which several nodes, or several
// items of a group, wait. It is met when one of them can go on, also because
// its own time is over: the run is woken, and what waited too long fails there
// like any other node or item.
const waitsForAny = "any"

type pendingWait struct {
	Condition waitCondition `json:"condition"`
	Until     time.Time     `json:"until"`
}

func anyWaitIsOver(ctx context.Context, st waitStore, run *models.Run, waits []pendingWait) (bool, error) {
	var problem error
	for _, w := range waits {
		if !time.Now().Before(w.Until) {
			return true, nil
		}
		met, err := waitConditionMet(ctx, st, run, w.Condition)
		if met {
			return true, nil
		}
		problem = errors.Join(problem, err)
	}
	return false, problem
}

// parkOnAny is the signal that parks on nodeID until one of the waits is over.
func parkOnAny(nodeID string, waits []*WaitParkError) *WaitParkError {
	first := *waits[0]
	first.NodeID, first.Condition = nodeID, waitCondition{Type: waitsForAny}
	for _, w := range waits {
		first.Condition.Any = append(first.Condition.Any, pendingWait{w.Condition, w.Deadline})
		first.Poll = min(first.Poll, w.Poll)
		if w.Deadline.Before(first.Deadline) {
			first.Deadline = w.Deadline
		}
	}
	return &first
}

// park is the signal of a node that waits for cond, or an error if it has
// waited for longer than timeout. The time it started to wait is kept, over
// its retries and over the times its run is woken.
func (r *Runner) park(ctx context.Context, node models.Node, cond waitCondition, poll, timeout time.Duration) error {
	deadline := r.waitDeadline(ctx, node, timeout)
	if !time.Now().Before(deadline) {
		return waitTimedOut(node.ID, cond.Type, deadline)
	}
	return &WaitParkError{NodeID: node.ID, Condition: cond, Poll: poll, Deadline: deadline}
}

func waitTimedOut(nodeID, condition string, deadline time.Time) error {
	return fmt.Errorf("wait node %s timed out: condition %s not met by %s", nodeID, condition, deadline.Format(time.RFC3339))
}

func (r *Runner) waitDeadline(ctx context.Context, node models.Node, timeout time.Duration) time.Time {
	since, _ := r.waitingSince.LoadOrStore(itemScope(ctx)+node.ID, time.Now().UTC())
	return since.(time.Time).Add(timeout)
}
