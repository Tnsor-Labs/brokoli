package engine

import (
	"context"
	"encoding/json"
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
	// Node is the node of the pipeline that waits, "" for an item of a group.
	Node      string        `json:"node,omitempty"`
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

// parkOnAny is the signal that parks group until one of its items can go on.
func parkOnAny(group string, items []*WaitParkError) *WaitParkError {
	return parkOn(group, items, func(*WaitParkError) string { return "" })
}

// parkOnNodes is the signal that parks a run in which several nodes wait.
func parkOnNodes(waits []*WaitParkError) *WaitParkError {
	return parkOn(waits[0].NodeID, waits, func(w *WaitParkError) string { return w.NodeID })
}

func parkOn(nodeID string, waits []*WaitParkError, node func(*WaitParkError) string) *WaitParkError {
	first := *waits[0]
	first.NodeID, first.Condition = nodeID, waitCondition{Type: waitsForAny}
	for _, w := range waits {
		first.Condition.Any = append(first.Condition.Any, pendingWait{node(w), w.Condition, w.Deadline})
		first.Poll = min(first.Poll, w.Poll)
		if w.Deadline.Before(first.Deadline) {
			first.Deadline = w.Deadline
		}
	}
	return &first
}

// RunWaits says what a parked run waits for, a node at a time.
func RunWaits(p *models.ParkedWait) ([]models.RunWait, error) {
	var cond waitCondition
	if err := json.Unmarshal([]byte(p.Condition), &cond); err != nil {
		return nil, fmt.Errorf("read what run %s waits for: %w", p.RunID, err)
	}
	if len(cond.Any) == 0 || cond.Any[0].Node == "" {
		return []models.RunWait{nodeWait(pendingWait{p.NodeID, cond, p.ExpiresAt})}, nil
	}
	waits := make([]models.RunWait, len(cond.Any))
	for i, w := range cond.Any {
		waits[i] = nodeWait(w)
	}
	return waits, nil
}

// nodeWait sums up the wait of one node. Of a group's items the one that is
// looked at first speaks for all.
func nodeWait(w pendingWait) models.RunWait {
	out := models.RunWait{NodeID: w.Node, Condition: w.Condition.Type, Message: w.Condition.Message, GivesUpAt: w.Until}
	if at := w.Condition.At; !at.IsZero() {
		out.NextLookAt = &at
	}
	for i, item := range w.Condition.Any {
		sub := nodeWait(item)
		out.Items += max(1, sub.Items)
		if i == 0 {
			out.Condition = sub.Condition
		} else if out.Condition != sub.Condition {
			out.Condition = waitsForAny
		}
		if at := sub.NextLookAt; at != nil && (out.NextLookAt == nil || at.Before(*out.NextLookAt)) {
			out.NextLookAt, out.Message = at, sub.Message
		}
	}
	return out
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
