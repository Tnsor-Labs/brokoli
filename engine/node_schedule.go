package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

// edgeResolution is what became of an edge: unresolved until the node it
// leaves has ended, then active, or inactive when that node was skipped or
// routed elsewhere. Rows never decide it: an empty output is still active.
type edgeResolution uint8

const (
	edgeUnresolved edgeResolution = iota
	edgeInactive
	edgeActive
)

// nodeSchedule says which nodes of a run may start. It does no work and
// keeps no clock; Runner.runNodes acts on what it says. Only one goroutine
// may use it.
type nodeSchedule struct {
	pipe *models.Pipeline
	// routes says that the pipeline is of a version whose edges may have a
	// condition.
	routes bool
	index  map[string]int // node ID -> position in pipe.Nodes
	out    [][]int        // node -> the edges that leave it
	in     []int          // node -> how many edges enter it
	open   []int          // node -> how many of those are unresolved
	active []int          // node -> how many of those are active
	edges  []edgeResolution
	// decided has the nodes whose last edge was resolved since next was
	// called.
	decided []int
	left    int // nodes that have neither finished nor been skipped
}

func newNodeSchedule(pipe *models.Pipeline) (*nodeSchedule, error) {
	n := len(pipe.Nodes)
	s := &nodeSchedule{
		pipe:   pipe,
		routes: models.IRVersionAtLeast(pipe.IRVersion, models.ConditionalEdgesIRVersion),
		index:  make(map[string]int, n),
		out:    make([][]int, n), in: make([]int, n), open: make([]int, n), active: make([]int, n),
		edges: make([]edgeResolution, len(pipe.Edges)),
		left:  n,
	}
	for i, node := range pipe.Nodes {
		if _, twice := s.index[node.ID]; twice {
			return nil, fmt.Errorf("two nodes have the id %q", node.ID)
		}
		s.index[node.ID] = i
	}
	for i, edge := range pipe.Edges {
		to, exists := s.index[edge.To]
		if !exists {
			continue // an edit left it behind, and nothing waits for it
		}
		from, exists := s.index[edge.From]
		if !exists {
			return nil, fmt.Errorf("node %s waits for %s, which is not in the pipeline", edge.To, edge.From)
		}
		s.out[from] = append(s.out[from], i)
		s.in[to]++
		s.open[to]++
	}
	for i := range pipe.Nodes {
		if s.in[i] == 0 {
			s.decided = append(s.decided, i)
		}
	}
	return s, nil
}

// next returns the nodes that were decided since the last call, in the order
// of the pipeline: those that may start, since every edge into them is
// resolved and one is active, and those that are to be skipped, since none
// is. Skipping one can decide more, so call it until it returns nothing.
func (s *nodeSchedule) next() (ready, skipped []models.Node, err error) {
	slices.Sort(s.decided)
	for _, i := range s.decided {
		node := s.pipe.Nodes[i]
		switch {
		case s.in[i] > 0 && s.active[i] == 0:
			skipped = append(skipped, node)
		case node.Type == models.NodeTypeJoin && s.active[i] != s.in[i]:
			return nil, nil, fmt.Errorf("join node %s (%s) has an inactive required input: %d of %d inputs active", node.Name, node.ID, s.active[i], s.in[i])
		default:
			ready = append(ready, node)
		}
	}
	s.decided = s.decided[:0]
	return ready, skipped, nil
}

// skip ends a node that next said to skip: nothing follows from it.
func (s *nodeSchedule) skip(node models.Node) {
	i := s.index[node.ID]
	s.left--
	for _, edge := range s.out[i] {
		s.resolve(edge, edgeInactive)
	}
}

// finish ends a node that succeeded. decision is what a condition node
// chose, and picks between its edges.
func (s *nodeSchedule) finish(node models.Node, decision *bool) error {
	i := s.index[node.ID]
	s.left--
	for _, e := range s.out[i] {
		state := edgeActive
		if edge := s.pipe.Edges[e]; s.routes && edge.Condition != nil {
			if node.Type != models.NodeTypeCondition {
				return fmt.Errorf("conditional edge %s -> %s originates from non-condition node", edge.From, edge.To)
			}
			if decision == nil {
				return fmt.Errorf("condition node %s (%s) completed without a routing decision", node.Name, node.ID)
			}
			if *edge.Condition != *decision {
				state = edgeInactive
			}
		}
		s.resolve(e, state)
	}
	return nil
}

func (s *nodeSchedule) resolve(edge int, state edgeResolution) {
	s.edges[edge] = state
	to := s.index[s.pipe.Edges[edge].To]
	s.open[to]--
	if state == edgeActive {
		s.active[to]++
	}
	if s.open[to] == 0 {
		s.decided = append(s.decided, to)
	}
}

// edgeStates is a copy that a running node may read while others finish.
func (s *nodeSchedule) edgeStates() []edgeResolution { return slices.Clone(s.edges) }

// stalled names the nodes that can never start. A pipeline has some only
// when its edges form a circle, which saving one refuses.
func (s *nodeSchedule) stalled() error {
	var stuck []string
	for i, node := range s.pipe.Nodes {
		if s.open[i] > 0 {
			stuck = append(stuck, fmt.Sprintf("%s(unresolved=%d,active=%d)", node.ID, s.open[i], s.active[i]))
		}
	}
	return fmt.Errorf("scheduler stalled with unresolved nodes: %s", strings.Join(stuck, ", "))
}

// runNodes runs the nodes of the pipeline, each as soon as the nodes before
// it have ended, and returns the error that stopped it. After an error no
// node is started, and those that are running are waited for.
func (r *Runner) runNodes(outputs *nodeOutputs) error {
	schedule, err := newNodeSchedule(r.pipe)
	if err != nil {
		return err
	}
	type endedNode struct {
		node     models.Node
		decision *bool
		err      error
	}
	type readyNode struct {
		node models.Node
		at   time.Time
	}
	var (
		limit   = defaultMaxParallelNodes(r)
		ended   = make(chan endedNode, limit)
		waiting []readyNode
		running int
		failure error
		parked  []*WaitParkError
	)
	for {
		if failure == nil {
			failure = r.checkCancelled()
		}
		if failure == nil {
			var ready []models.Node
			ready, failure = r.readyNodes(schedule)
			at := time.Now().UTC()
			for _, node := range ready {
				waiting = append(waiting, readyNode{node, at})
			}
		}
		for failure == nil && len(waiting) > 0 && running < limit {
			next := waiting[0]
			waiting = waiting[1:]
			running++
			go func(edges []edgeResolution) {
				decision, err := r.runScheduledNode(next.node, outputs, edges, next.at)
				ended <- endedNode{next.node, decision, err}
			}(schedule.edgeStates())
		}
		if running == 0 {
			break
		}

		done := <-ended
		running--
		switch {
		case failure != nil:
		case done.err != nil:
			// A node that waits holds back only what comes after it.
			if p, waits := errors.AsType[*WaitParkError](done.err); waits && !r.dryRun {
				parked = append(parked, p)
			} else {
				failure = done.err
			}
		default:
			failure = schedule.finish(done.node, done.decision)
		}
	}
	switch {
	case failure != nil:
		return failure
	case len(parked) == 1:
		return parked[0]
	case len(parked) > 1:
		return parkOnAny(parked[0].NodeID, parked)
	case schedule.left > 0:
		return schedule.stalled()
	}
	return nil
}

// checkCancelled is asked before nodes are started. A cancel whose message
// was lost, or that came while no process owned the run, is found in the
// store (store.RunCancelRequester). A read that fails is no cancel.
func (r *Runner) checkCancelled() error {
	if r.run != nil && r.cancelRequested(r.run.ID) {
		r.Cancel()
	}
	if r.ctx.Err() != nil {
		return ErrRunCancelled
	}
	return nil
}

// readyNodes returns the nodes that may start now, and records the ones
// that are skipped on the way there.
func (r *Runner) readyNodes(schedule *nodeSchedule) ([]models.Node, error) {
	var all []models.Node
	for {
		ready, skipped, err := schedule.next()
		if err != nil {
			return nil, err
		}
		all = append(all, ready...)
		if len(skipped) == 0 {
			return all, nil
		}
		for _, node := range skipped {
			if err := r.persistSkippedNode(node, time.Now().UTC()); err != nil {
				return nil, err
			}
			schedule.skip(node)
		}
	}
}

// runScheduledNode runs one node in its goroutine. A panic fails the node:
// unrecovered it would end the process, and every other run in it.
func (r *Runner) runScheduledNode(node models.Node, outputs *nodeOutputs, edges []edgeResolution, readyAt time.Time) (decision *bool, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			r.log(node.ID, models.LogLevelError, "PANIC in node %s: %v", node.Name, rec)
			decision, err = nil, fmt.Errorf("node %s panicked: %v", node.Name, rec)
		}
	}()
	if r.ctx.Err() != nil {
		return nil, ErrRunCancelled
	}
	return r.executeNode(node, outputs, edges, readyAt)
}
