package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// A step that waits (#1302).
//
// A plugin's action that waits for something outside ends its process and
// says when it wants to be called again (extensions.Wait). The run parks until
// then like one with a wait node, so the step holds no process and no place,
// and a restart of the server does not lose it. What the step left for its
// next call is stored with the run while it is parked.
//
// Whoever gives up on such a step tells it to stop what it started: it alone
// knows what that was.

// waitsForTime is the condition of a step that is called again at a given
// time. A run that has one is always woken, also when the step's time is over,
// since only the step can clean up after itself.
const waitsForTime = "time"

// stepStopTimeout bounds how long a step may take to stop what it started.
// Less than maxAttemptStopGrace, in which the stop of a step that timed out
// has to end. A var so a test can shrink it.
var stepStopTimeout = 20 * time.Second

// stepWait is what a step left when it asked to wait.
type stepWait struct {
	Scope          string          `json:"scope,omitempty"` // of the item, in a group
	NodeID         string          `json:"node_id"`
	Attempt        int             `json:"attempt"`
	IdempotencyKey string          `json:"idempotency_key"`
	Since          time.Time       `json:"since"` // when the attempt began
	Next           time.Time       `json:"next"`  // when to call it again
	State          json.RawMessage `json:"state,omitempty"`
	Message        string          `json:"message,omitempty"`
}

// stepWaits has the steps of a run that wait.
type stepWaits struct {
	mu     sync.Mutex
	parked map[string]*stepWait // by item scope and node ID
	// called has the steps that are being called again. The channel is closed
	// when the call is over.
	called map[string]chan struct{}
	ended  bool // the run does not go on
	stored bool // the store has an earlier version of parked
}

func (s *stepWaits) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.parked[key] != nil
}

// park keeps w, unless the run has ended meanwhile.
func (s *stepWaits) park(w *stepWait) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return false
	}
	if s.parked == nil {
		s.parked = map[string]*stepWait{}
	}
	s.parked[w.Scope+w.NodeID] = w
	return true
}

// call takes the wait with this key, for a call that goes on with it. release
// is to be called when that is over. Both are nil if there is no such wait.
func (s *stepWaits) call(key string) (w *stepWait, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w = s.parked[key]; w == nil || s.ended {
		return nil, nil
	}
	delete(s.parked, key)
	over := make(chan struct{})
	if s.called == nil {
		s.called = map[string]chan struct{}{}
	}
	s.called[key] = over
	return w, sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.called, key)
		close(over)
	})
}

// end takes every wait that is left, after the calls that are going on. Those
// see that the run is over and stop their step themselves.
func (s *stepWaits) end() []*stepWait {
	s.mu.Lock()
	s.ended = true
	calls := slices.Collect(maps.Values(s.called))
	s.mu.Unlock()
	giveUp := time.After(stepStopTimeout + maxAttemptStopGrace)
	for _, over := range calls {
		select {
		case <-over:
		case <-giveUp:
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	left := slices.Collect(maps.Values(s.parked))
	s.parked = nil
	return left
}

// stepCall is one call of a node on an executor whose nodes may wait.
type stepCall struct {
	r       *Runner
	node    models.Node
	exec    extensions.NodeExecutor
	stopper extensions.WaitStopper
	call    extensions.ExecutionContext
	timeout time.Duration
	scope   string
}

// executeStep calls the node, and parks it if it asks to wait. A process that
// cannot park a run, and a preview, wait here and call it again.
func (r *Runner) executeStep(ctx context.Context, node models.Node, exec extensions.NodeExecutor, call extensions.ExecutionContext) (*extensions.ExecutionResult, error) {
	stopper, ok := exec.(extensions.WaitStopper)
	if !ok || IsBuiltInNodeType(node.Type) {
		return exec.Execute(call)
	}
	call.CanWait = true
	s := &stepCall{r: r, node: node, exec: exec, stopper: stopper, call: call, timeout: r.attemptPolicyOf(node).timeout, scope: itemScope(ctx)}
	key := s.scope + node.ID
	w, release := r.stepWaits.call(key)
	if w == nil {
		since := time.Now().UTC()
		result, err := exec.Execute(call)
		if err != nil || result == nil || result.Wait == nil {
			return result, err
		}
		w = s.wait(result.Wait, since, "")
		if r.parksSteps() {
			return s.park(w)
		}
		if !r.stepWaits.park(w) {
			s.stop(w, extensions.StopCancelled)
			return nil, ErrRunCancelled
		}
		if w, release = r.stepWaits.call(key); w == nil {
			return nil, ErrRunCancelled // and whoever ended the run stops the step
		}
	}
	defer release()
	if time.Now().Before(w.Next) && r.parksSteps() {
		return s.park(w) // the run was woken for something else
	}
	return s.goOn(ctx, w)
}

// quietly says that the run was woken for a step that waits, or may have been.
// That happens as often as the step looks, so what is the same every time is
// not logged again.
func (r *Runner) quietly() bool { return r.stepWaits.stored }

// parksSteps says that a run with a step that waits can be put aside.
func (r *Runner) parksSteps() bool { return !r.waitInPlace && !r.dryRun }

// goOn calls a step that has waited until it is done, waits again or has to
// stop.
func (s *stepCall) goOn(ctx context.Context, w *stepWait) (*extensions.ExecutionResult, error) {
	deadline := w.Since.Add(s.timeout)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return nil, s.giveUp(ctx, w, deadline)
		case <-time.After(time.Until(w.Next)):
		}
		if ctx.Err() != nil {
			continue
		}
		s.call.Context, s.call.InputData, s.call.Waited = ctx, nil, w.left()
		result, err := s.exec.Execute(s.call)
		switch {
		case err != nil && ctx.Err() != nil:
			return result, s.giveUp(ctx, w, deadline)
		case err != nil || result == nil || result.Wait == nil:
			return result, err
		}
		w = s.wait(result.Wait, w.Since, w.Message)
		if s.r.parksSteps() {
			return s.park(w)
		}
	}
}

// giveUp stops a step whose run or whose time is over, and says which.
func (s *stepCall) giveUp(ctx context.Context, w *stepWait, deadline time.Time) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		s.stop(w, extensions.StopTimeout)
		return fmt.Errorf("node timed out after %s: it still waited at %s", s.timeout, deadline.Format(time.RFC3339))
	}
	s.stop(w, extensions.StopCancelled)
	return ctx.Err()
}

func (w *stepWait) left() *extensions.Waited {
	return &extensions.Waited{State: w.State, Since: w.Since}
}

// wait is what is kept of a request to wait. The log says what the step waits
// for when that changes, and not at every call: a step may be called every few
// seconds, for days.
func (s *stepCall) wait(asked *extensions.Wait, since time.Time, before string) *stepWait {
	w := &stepWait{
		Scope: s.scope, NodeID: s.node.ID, Attempt: s.call.Attempt, IdempotencyKey: s.call.IdempotencyKey,
		Since: since, Next: time.Now().UTC().Add(asked.For), State: asked.State, Message: asked.Message,
	}
	if w.Message == "" {
		w.Message = "waiting"
	}
	if w.Message != before {
		s.r.log(s.node.ID, models.LogLevelInfo, "%s (looks again in %s, gives up at %s)",
			w.Message, asked.For.Round(time.Second/10), since.Add(s.timeout).Format(time.RFC3339))
	}
	return w
}

// park keeps the wait and returns the signal that parks the run.
func (s *stepCall) park(w *stepWait) (*extensions.ExecutionResult, error) {
	if !s.r.stepWaits.park(w) {
		s.stop(w, extensions.StopCancelled)
		return nil, ErrRunCancelled
	}
	return nil, s.r.stepSignal(s.node, w)
}

// stepSignal is the signal of a step that waits. The run is woken when the
// step is to be called again, or when its time is over if that is sooner.
func (r *Runner) stepSignal(node models.Node, w *stepWait) *WaitParkError {
	deadline := w.Since.Add(r.attemptPolicyOf(node).timeout)
	next := w.Next
	if deadline.Before(next) {
		next = deadline
	}
	return &WaitParkError{
		NodeID: node.ID, Condition: waitCondition{Type: waitsForTime, At: next, Message: r.redact(w.Message)},
		Poll: max(time.Until(next), time.Millisecond), Deadline: deadline,
	}
}

// restingStep is the signal of a step in an item that is not to be called yet,
// or nil.
func (r *Runner) restingStep(ctx context.Context, node models.Node) error {
	r.stepWaits.mu.Lock()
	w := r.stepWaits.parked[itemScope(ctx)+node.ID]
	r.stepWaits.mu.Unlock()
	if w == nil {
		return nil
	}
	if signal := r.stepSignal(node, w); time.Now().Before(signal.Condition.At) {
		return signal
	}
	return nil
}

// stop tells a step that it is not called again.
func (s *stepCall) stop(w *stepWait, reason extensions.StopReason) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.r.ctx), stepStopTimeout)
	defer cancel()
	call := s.r.executorCall(ctx, s.node, s.exec, nil, w.Attempt, w.IdempotencyKey)
	call.Waited = w.left()
	s.r.log(s.node.ID, models.LogLevelInfo, "Stopping what the step waits for (%s)", reason)
	if err := s.stopper.StopWaiting(call, reason); err != nil {
		s.r.log(s.node.ID, models.LogLevelWarning, "The step did not stop what it waits for, which may go on elsewhere: %v", err)
	}
}

// wakeToStop has a cancelled run woken now if a step waits in it, so that the
// step stops what it started. The intent to cancel is stored, and a woken run
// looks for it before it starts a node. False: nothing waits that has to be
// told.
func (e *Engine) wakeToStop(runID string) bool {
	reader, ok := e.store.(store.ParkedWaitReader)
	if !ok {
		return false
	}
	parked, err := reader.GetParkedWait(runID)
	if err != nil || parked == nil {
		return false
	}
	var cond waitCondition
	if json.Unmarshal([]byte(parked.Condition), &cond) != nil || !cond.forStep() {
		return false
	}
	return e.store.BumpParkedWait(runID, time.Now().UTC()) == nil
}

// endStepWaits stops every step that waits, for a run that does not go on.
func (r *Runner) endStepWaits(reason extensions.StopReason) {
	left := r.stepWaits.end()
	if len(left) == 0 {
		return
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, defaultMaxParallelNodes(r))
	for _, w := range left {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			if err := r.endStepWait(w, reason); err != nil {
				r.log(w.NodeID, models.LogLevelWarning, "The step was not told to stop what it waits for, which may go on elsewhere: %v", err)
			}
		})
	}
	wg.Wait()
	r.endWaitingNodeRuns(reason)
}

func (r *Runner) endStepWait(w *stepWait, reason extensions.StopReason) error {
	authored := nodeInScope(r.pipe.Nodes, w.Scope, w.NodeID)
	if authored == nil {
		return errors.New("the pipeline does not have the node any more")
	}
	node, err := r.prepareNode(*authored)
	if err != nil {
		return err
	}
	exec := r.executorFor(node.Type)
	stopper, ok := exec.(extensions.WaitStopper)
	if !ok {
		return fmt.Errorf("nothing here runs a node of type %q", node.Type)
	}
	(&stepCall{r: r, node: node.Node, exec: exec, stopper: stopper}).stop(w, reason)
	return nil
}

// endWaitingNodeRuns closes the records of the nodes that waited when the run
// ended: they do not wait any more.
func (r *Runner) endWaitingNodeRuns(reason extensions.StopReason) {
	run, err := r.store.GetRun(r.run.ID)
	if err != nil {
		common.SLog().Warn("read the nodes that waited", common.RunAttr(r.run.ID), "error", err)
		return
	}
	for i := range run.NodeRuns {
		nr := &run.NodeRuns[i]
		if nr.Status != models.RunStatusWaiting {
			continue
		}
		nr.Status = models.RunStatusCancelled
		nr.Error = "it waited when the run was cancelled"
		if reason == extensions.StopFailed {
			nr.Error = "it waited when the run failed"
		}
		if err := r.store.UpdateNodeRun(nr); err != nil {
			common.SLog().Warn("close a node that waited", common.RunAttr(r.run.ID), common.NodeAttr(nr.NodeID), "error", err)
		}
	}
}

// nodeInScope is the node id in the group that scope says, which withItemScope
// made. An id is unique only within its group.
func nodeInScope(nodes []models.Node, scope, id string) *models.Node {
	find := func(id string) *models.Node {
		if i := slices.IndexFunc(nodes, func(n models.Node) bool { return n.ID == id }); i >= 0 {
			return &nodes[i]
		}
		return nil
	}
	parts := strings.Split(scope, "/") // group, item, group, item, ""
	for i := 0; i+1 < len(parts); i += 2 {
		group := find(itemScopeUnescaper.Replace(parts[i]))
		if group == nil {
			return nil
		}
		nodes = group.Nodes
	}
	return find(id)
}

// Where the waits of a parked run are stored. No item has this key: those
// start with "key:", "idx:" or a group's scope.
const (
	stepWaitsNode   = "run"
	stepWaitsKey    = "step-waits"
	stepWaitsColumn = "wait"
)

// saveStepWaits stores the waits of a run that parks.
func (r *Runner) saveStepWaits() error {
	s := &r.stepWaits
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.parked) == 0 && !s.stored {
		return nil
	}
	if r.artifactStore == nil {
		return errors.New("a step that waits needs a store for the outputs of the nodes, and this server has none")
	}
	ds := &common.DataSet{Columns: []string{stepWaitsColumn}}
	for _, w := range s.parked {
		b, err := json.Marshal(w)
		if err != nil {
			return fmt.Errorf("keep what node %s left while it waits: %w", w.NodeID, err)
		}
		ds.Rows = append(ds.Rows, common.DataRow{stepWaitsColumn: string(b)})
	}
	if err := r.artifactStore.WriteArtifact(r.run.ID, stepWaitsNode, stepWaitsKey, ds); err != nil {
		return fmt.Errorf("keep what the steps left while they wait: %w", err)
	}
	s.stored = true
	return nil
}

// loadStepWaits reads the waits of a run that is woken. Only a node that the
// engine does not run itself can have one.
func (r *Runner) loadStepWaits(runID string) error {
	if r.artifactStore == nil || !hasForeignNode(r.pipe.Nodes) {
		return nil
	}
	ds, err := r.artifactStore.ReadArtifact(runID, stepWaitsNode, stepWaitsKey)
	if errors.Is(err, ErrArtifactNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read what the steps left while they waited: %w", err)
	}
	for _, row := range ds.Rows {
		text, _ := row[stepWaitsColumn].(string)
		w := &stepWait{}
		if err := json.Unmarshal([]byte(text), w); err != nil {
			return fmt.Errorf("read what a step left while it waited: %w", err)
		}
		r.stepWaits.park(w)
	}
	r.stepWaits.stored = true
	return nil
}

func hasForeignNode(nodes []models.Node) bool {
	return slices.ContainsFunc(nodes, func(n models.Node) bool {
		return !IsBuiltInNodeType(n.Type) || hasForeignNode(n.Nodes)
	})
}
