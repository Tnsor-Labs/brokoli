package engine

// Going on where a run failed: what a new run reuses of the runs before it, and
// how it gets their outputs. A run that parked and was woken reuses its own
// nodes in the same way.

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// ResumePlan is what a run that goes on from an earlier one has to know of it.
// It is part of RunOptions, and is JSON so that a host which executes runs on
// other machines can send it there: a worker that has no access to the earlier
// run decides nothing itself.
type ResumePlan struct {
	FromRunID string `json:"from_run_id"`
	// FromNode is the node that somebody asked to resume from, if they did.
	FromNode string `json:"from_node,omitempty"`
	// PipelineVersion is the one that the earlier run executed.
	PipelineVersion int `json:"pipeline_version"`
	// Reused are the nodes that do not execute again, by their ids.
	Reused map[string]ReusedNode `json:"reused,omitempty"`
}

// ReusedNode is a node that a run does not execute, because it succeeded in a
// run before it, or before this one parked.
type ReusedNode struct {
	// RunID is the run that has its output.
	RunID string `json:"run_id"`
	// Decision is a condition node's (IR 2.1). It is kept, so that a resume
	// cannot take another branch after variables or run metadata change.
	Decision *bool `json:"decision,omitempty"`
}

// events are those to record with a new run. A run that goes on to fail also
// says why it started where it did, and a worker reads from it where to start.
func (p *ResumePlan) events(runID string) []*models.RunEvent {
	if p == nil || p.FromNode == "" {
		return nil
	}
	return []*models.RunEvent{{RunID: runID, NodeID: p.FromNode, EventType: models.RunEventResumedFromNode}}
}

// ResumePlace is where a resumed run executes.
type ResumePlace int

const (
	ResumeHere    ResumePlace = iota // in this process
	ResumeOnQueue                    // JobQueue's workers
	ResumeByHost                     // where StartRun puts it
)

// reusableNodes walks a run's lineage (ResumedFromRunID chain) and answers
// which nodes have a durable outcome that can be reused. Shared by ResumeRun
// and WakeParkedRun (#399) -- a woken run continues exactly the way a resume
// does, minus the new run row.
func (e *Engine) reusableNodes(pipe *models.Pipeline, oldRun *models.Run) (map[string]ReusedNode, error) {
	nodes := make(map[string]ReusedNode)
	conditionNodes := make(map[string]bool)
	unresolvedNodes := make(map[string]bool)
	for _, node := range pipe.Nodes {
		unresolvedNodes[node.ID] = true
		if node.Type == models.NodeTypeCondition {
			conditionNodes[node.ID] = true
		}
	}
	lineageRun := oldRun
	seenRuns := make(map[string]bool)
	for lineageRun != nil && len(unresolvedNodes) > 0 {
		if seenRuns[lineageRun.ID] {
			return nil, fmt.Errorf("cannot resume: cycle in run lineage at %s", lineageRun.ID)
		}
		seenRuns[lineageRun.ID] = true
		latest := latestNodeOutcome(lineageRun.NodeRuns)
		events, eventErr := e.store.ListEventsByRun(lineageRun.ID)
		if eventErr != nil {
			return nil, fmt.Errorf("load reusable node outcomes from run %s: %w", lineageRun.ID, eventErr)
		}
		type reuseEvent struct {
			reused    bool
			condition *bool
		}
		reuseEvents := make(map[string]reuseEvent)
		for _, event := range events {
			if event.Attempt == nil {
				continue
			}
			nr, ok := latest[event.NodeID]
			if !ok || nr.Attempt != *event.Attempt {
				continue
			}
			metadata := reuseEvents[event.NodeID]
			if event.EventType == models.AttemptSkipped && event.Payload.Reused {
				metadata.reused = true
			}
			if (event.EventType == models.AttemptCompleted || event.EventType == models.AttemptSkipped) && event.Payload.ConditionResult != nil {
				selected := *event.Payload.ConditionResult
				metadata.condition = &selected
			}
			reuseEvents[event.NodeID] = metadata
		}

		for nodeID := range unresolvedNodes {
			nr, ok := latest[nodeID]
			if !ok {
				continue // carrying may have failed; inspect the ancestor
			}
			metadata := reuseEvents[nodeID]
			reusable := nr.Status == models.RunStatusSuccess || (nr.Status == models.RunStatusSkipped && metadata.reused)
			if reusable {
				node := ReusedNode{RunID: lineageRun.ID}
				if conditionNodes[nodeID] && models.IRVersionAtLeast(pipe.IRVersion, models.ConditionalEdgesIRVersion) {
					if metadata.condition == nil {
						return nil, fmt.Errorf("cannot resume: condition node %s has no durable routing decision", nodeID)
					}
					node.Decision = metadata.condition
				}
				nodes[nodeID] = node
			}
			// Any recorded non-reusable outcome belongs to this run and must
			// execute again; do not search past it for an older success.
			delete(unresolvedNodes, nodeID)
		}

		if lineageRun.ResumedFromRunID == "" {
			break
		}
		ancestor, ancestorErr := e.store.GetRun(lineageRun.ResumedFromRunID)
		if ancestorErr != nil {
			return nil, fmt.Errorf("load ancestor run %s: %w", lineageRun.ResumedFromRunID, ancestorErr)
		}
		lineageRun = ancestor
	}

	return nodes, nil
}

// ResumeRun starts a new run that goes on where an earlier one failed, and
// returns its id. The earlier run stays as it was; the new one names it in
// models.Run.ResumedFromRunID.
//
// It runs the version of the pipeline that the earlier run did, not the
// current one, and a step it skips hands on the output it had then (#8).
//
// With opts.FromNode that node and everything after it run again, and the
// rest is reused. That also works on a run that succeeded, for example after
// the data behind one branch was corrected; see resumeFromNodeStatusError
// for what is refused.
func (e *Engine) ResumeRun(runID string, opts ResumeOptions) (string, error) {
	if e.closing() {
		return "", ErrEngineClosed
	}
	ready, run, err := e.planResume(runID, opts.FromNode)
	if err != nil {
		return "", err
	}
	// #241: a resume is a retry of an existing run, whoever asked for it.
	run.TriggeredBy = &models.RunAttribution{}
	if opts.RequestedBy != nil {
		*run.TriggeredBy = *opts.RequestedBy
	}
	run.TriggeredBy.Kind = models.RunTriggerKindRetry
	run.RunID = common.NewID()

	place := e.resumePlace(ready.pipe)
	if place == ResumeByHost {
		return run.RunID, e.StartRun(ready.pipe.ID, run)
	}
	return e.startAsync(ready, place == ResumeOnQueue, nil, run)
}

func (e *Engine) resumePlace(pipe *models.Pipeline) ResumePlace {
	place := ResumeHere
	switch {
	case e.StartRun == nil && e.JobQueue != nil:
		place = ResumeOnQueue
	case e.StartRun != nil && e.PlaceResumed != nil:
		place = e.PlaceResumed(pipe)
	}
	if place == ResumeOnQueue && (e.JobQueue == nil || IsGenerator(pipe) && e.generatorsRefused()) {
		return ResumeHere
	}
	return place
}

// queuedResumeRunner is the runner of a resumed run that came from the queue.
func (e *Engine) queuedResumeRunner(accepted *models.Run) (*Runner, error) {
	events, err := e.store.ListEventsByRun(accepted.ID)
	if err != nil {
		return nil, fmt.Errorf("read where to resume: %w", err)
	}
	var fromNode string
	for _, event := range events {
		if event.EventType == models.RunEventResumedFromNode {
			fromNode = event.NodeID
		}
	}
	ready, opts, err := e.planResume(accepted.ResumedFromRunID, fromNode)
	if err != nil {
		return nil, err
	}
	return ready.runner(e, opts), nil
}

// ResumeOptions says how ResumeRun resumes.
type ResumeOptions struct {
	// FromNode is the node to run again with everything after it. Empty
	// resumes a failed run where it failed.
	FromNode string
	// RequestedBy is who asked for it, if that is known.
	RequestedBy *models.RunAttribution
}

// resumeFromNodeStatusError refuses by name the run statuses a node-scoped
// resume cannot act on, rather than returning a bare boolean the caller
// has to translate.
//
// Terminal runs are accepted: success, failed and cancelled all left a
// settled set of node outcomes behind, which is the whole input to
// reusableOutcomes. The rest are refused for two distinct reasons, and the
// messages keep them distinct: a live run has outcomes still in flight, so
// reusing them would race whatever is still writing them, while a blocked
// or skipped run never executed a node at all and so has nothing to resume
// from.
func resumeFromNodeStatusError(status models.RunStatus) error {
	switch status {
	case models.RunStatusSuccess, models.RunStatusFailed, models.RunStatusCancelled:
		return nil
	case models.RunStatusRunning, models.RunStatusPending, models.RunStatusWaiting:
		return fmt.Errorf("cannot resume from a node while the run is still %s: let it finish or cancel it first, so the outcomes this resume reuses are settled", status)
	case models.RunStatusBlocked, models.RunStatusSkipped:
		return fmt.Errorf("cannot resume from a node in a %s run: it never executed a node, so there is no earlier outcome to resume from", status)
	default:
		return fmt.Errorf("cannot resume from a node in a run with status %s", status)
	}
}

// descendantsInclusive returns the chosen node together with every node
// reachable from it by following edge direction.
//
// Edges whose endpoints are not both in the node set are skipped, the same
// way topoWaves builds its adjacency, so a dangling edge left by an edit
// cannot pull in a node that is not there.
//
// seen doubles as the visited set and the result, which is what makes this
// terminate on a cyclic graph and what makes a diamond correct: a node
// reachable by two paths is enqueued once, not twice. Validate refuses
// cycles at persistence, so the visited set is defence in depth rather
// than a case expected to arise.
func descendantsInclusive(pipe *models.Pipeline, start string) map[string]bool {
	known := make(map[string]bool, len(pipe.Nodes))
	for _, n := range pipe.Nodes {
		known[n.ID] = true
	}
	adj := make(map[string][]string)
	for _, edge := range pipe.Edges {
		if !known[edge.From] || !known[edge.To] {
			continue
		}
		adj[edge.From] = append(adj[edge.From], edge.To)
	}

	seen := map[string]bool{start: true}
	queue := []string{start}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, next := range adj[current] {
			if seen[next] {
				continue
			}
			seen[next] = true
			queue = append(queue, next)
		}
	}
	return seen
}

// planResume prepares the run that ResumeRun starts: what it executes, and the
// options that start it. An empty fromNodeID is the plain resume.
func (e *Engine) planResume(runID, fromNodeID string) (ready *runnable, opts RunOptions, err error) {
	oldRun, err := e.store.GetRun(runID)
	if err != nil {
		return nil, opts, fmt.Errorf("get run: %w", err)
	}
	if fromNodeID == "" {
		if oldRun.Status != models.RunStatusFailed {
			return nil, opts, fmt.Errorf("can only resume failed runs (current: %s)", oldRun.Status)
		}
	} else if err := resumeFromNodeStatusError(oldRun.Status); err != nil {
		return nil, opts, err
	}

	pipe, err := e.resolvePipelineForRun(oldRun.PipelineID, oldRun.PipelineVersion)
	if err != nil {
		return nil, opts, fmt.Errorf("resolve pipeline definition for resume: %w", err)
	}

	// Prefer the exact version oldRun was pinned to. For a legacy run with
	// no recorded version (resolvePipelineForRun fell back to the live
	// pipeline above), pin the NEW resumed run to a freshly resolved
	// version instead of propagating the same "unknown" state forward —
	// this progressively closes the gap so a resume-of-this-resume is
	// pinned even though oldRun itself wasn't.
	newRunVersion := oldRun.PipelineVersion
	if newRunVersion <= 0 {
		if v, verr := resolveRunPipelineVersion(e.store, pipe); verr == nil {
			newRunVersion = v
		}
	}

	// The chosen node must exist in the DAG this run actually executed,
	// not in the live pipeline, which may have been edited since.
	var reRun map[string]bool
	if fromNodeID != "" {
		known := false
		for _, n := range pipe.Nodes {
			if n.ID == fromNodeID {
				known = true
				break
			}
		}
		if !known {
			return nil, opts, fmt.Errorf("cannot resume from node %q: the pipeline version this run executed (version %d) has no such node", fromNodeID, oldRun.PipelineVersion)
		}
		reRun = descendantsInclusive(pipe, fromNodeID)
	}

	reused, err := e.reusableNodes(pipe, oldRun)
	if err != nil {
		return nil, opts, err
	}
	maps.DeleteFunc(reused, func(id string, _ ReusedNode) bool { return reRun[id] })

	ready = &runnable{pipe: pipe, version: newRunVersion, parameters: oldRun.Parameters}
	return ready, RunOptions{
		Params:      oldRun.Params,
		TypedParams: oldRun.Parameters,
		// ADR-028: a resume processes the slice the failed run was
		// responsible for, so the original's data interval carries over. The
		// TRIGGER deliberately does not -- a resumed run with trigger
		// "scheduled" would collide with the original on the scheduled-
		// dispatch unique index, and ResumedFromRunID already records the
		// provenance a resume has.
		DataIntervalStart: oldRun.DataIntervalStart,
		DataIntervalEnd:   oldRun.DataIntervalEnd,
		Resume:            &ResumePlan{FromRunID: oldRun.ID, FromNode: fromNodeID, PipelineVersion: newRunVersion, Reused: reused},
	}, nil
}

// reuseNode stands in for a node that succeeded in the run being resumed.
// Its output is restored for the nodes after it, never left out: they would
// run against an empty dataset (Tnsor-Labs/brokoli#8).
func (r *Runner) reuseNode(node models.Node, outputs *nodeOutputs, readyAt time.Time) (*bool, error) {
	decision := r.reused[node.ID].Decision
	if r.recorded[node.ID] && !r.outputIsUsed(node) {
		return decision, nil // a run may be woken often, and its outputs may be large
	}
	artifactRunID, rows := "", 0
	for _, port := range outputPortsOf(node) {
		ds, restored, err := r.restoreSkippedNodeOutput(node, port)
		if err != nil {
			return nil, err
		}
		if !restored {
			continue
		}
		artifactRunID = r.run.ID
		if err := outputs.Put(outputKey(node.ID, port), ds); err != nil {
			r.log(node.ID, models.LogLevelWarning, "Could not spill restored output, keeping it in memory: %v", err)
		}
		// Carry the artifact into this run so a resume-of-a-resume can
		// restore from its immediate parent without losing lineage.
		if r.artifactStore != nil && !r.recorded[node.ID] {
			if err := r.writeOutputArtifact(node.ID, port, ds, outputs); err != nil {
				return nil, fmt.Errorf("carry resumed artifact for node %s: %w", node.Name, err)
			}
		}
		if ds != nil {
			rows += len(ds.Rows)
		}
	}
	if artifactRunID != "" {
		r.log(node.ID, models.LogLevelInfo, "Resumed node %s (already succeeded) — restored %d row(s) from durable artifact", node.Name, rows)
	} else {
		r.log(node.ID, models.LogLevelInfo, "Skipping node %s (already succeeded, and nothing that runs now needs its output)", node.Name)
	}
	if err := r.persistSkippedOutcome(node, readyAt, true, decision, artifactRunID); err != nil {
		return nil, err
	}
	return decision, nil
}

// outputIsUsed reports whether a node that is still to run reads the output of
// a node that ran before the run was woken. A step that waits had it in its
// first call.
func (r *Runner) outputIsUsed(node models.Node) bool {
	return slices.ContainsFunc(r.pipe.Edges, func(e models.Edge) bool {
		return e.From == node.ID && r.executes(e.To) && !r.stepWaits.has(e.To)
	})
}

// restoreInputs reads back the outputs that a step's first call had, which
// reuseNode left out.
func (r *Runner) restoreInputs(node models.Node, outputs *nodeOutputs, edgeStates []edgeResolution) error {
	for i, edge := range r.pipe.Edges {
		if edge.To != node.ID || edgeStates[i] != edgeActive || r.executes(edge.From) || outputs.has(sourceKey(edge)) {
			continue
		}
		from := r.pipe.Nodes[slices.IndexFunc(r.pipe.Nodes, func(n models.Node) bool { return n.ID == edge.From })]
		port, _ := edgePorts(edge)
		ds, restored, err := r.restoreSkippedNodeOutput(from, port)
		if err != nil {
			return err
		}
		if restored {
			if err := outputs.Put(sourceKey(edge), ds); err != nil {
				r.log(from.ID, models.LogLevelWarning, "Could not spill restored output, keeping it in memory: %v", err)
			}
		}
	}
	return nil
}

// readsOutput reports whether a node that this run executes reads an output
// of node.
func (r *Runner) readsOutput(node models.Node, port string) bool {
	return slices.ContainsFunc(r.pipe.Edges, func(e models.Edge) bool {
		return e.From == node.ID && sourceKey(e) == outputKey(node.ID, port) && r.executes(e.To)
	})
}

func (r *Runner) executes(nodeID string) bool {
	_, reused := r.reused[nodeID]
	return !reused
}

// restoreSkippedNodeOutput reads the output of a node that is reused
// (Tnsor-Labs/brokoli#8). If it is not there, that is an error when a node of
// this run reads it, which would otherwise get an empty dataset, and
// restored=false when none does, as after a sink.
func (r *Runner) restoreSkippedNodeOutput(node models.Node, port string) (ds *common.DataSet, restored bool, err error) {
	runID := r.reused[node.ID].RunID
	if r.artifactStore == nil {
		err = errors.New("no artifact store is configured")
	} else {
		ds, err = r.artifactStore.ReadArtifact(runID, node.ID, artifactKey(port))
	}
	switch {
	case err == nil:
		return ds, true, nil
	case !r.readsOutput(node, port):
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("resume: the output that node %s (%s) had in run %s cannot be read: %w", node.Name, node.ID, runID, err)
	}
}

// runAgainWhatIsLost makes a resumed run execute the nodes whose output it
// needs and does not find: runs are purged, and a worker's disk goes with it.
// Reading a source again is safe. A node that may have written something is
// not run again, and the run fails before it starts anything.
func (r *Runner) runAgainWhatIsLost() error {
	if r.resumedFromRunID == "" || len(r.reused) == 0 {
		return nil
	}
	waves, err := topoWaves(r.pipe.Nodes, r.pipe.Edges)
	if err != nil {
		return err
	}
	// From the end, since a node that runs again needs what is before it.
	for _, wave := range slices.Backward(waves) {
		for _, node := range wave {
			reused, ok := r.reused[node.ID]
			if !ok || !r.lost(node, reused.RunID) {
				continue
			}
			if !nodeCannotWriteExternally(node) {
				return fmt.Errorf("the output of node %s (%s) in run %s is gone, and the node may have written something, so it is not run again by itself: resume from this node, or start a new run",
					node.Name, node.ID, reused.RunID)
			}
			r.log(node.ID, models.LogLevelInfo, "Running node %s again: its output in run %s is gone", node.Name, reused.RunID)
			delete(r.reused, node.ID)
			if reused.Decision != nil {
				if r.decided == nil {
					r.decided = make(map[string]bool)
				}
				r.decided[node.ID] = *reused.Decision
			}
		}
	}
	return nil
}

// lost reports whether this run reads an output of node that is not in the
// artifact store. A store that cannot say so now is asked again when the output
// is read.
func (r *Runner) lost(node models.Node, runID string) bool {
	return slices.ContainsFunc(outputPortsOf(node), func(port string) bool {
		if !r.readsOutput(node, port) {
			return false
		}
		return r.artifactStore == nil || !hasArtifact(r.artifactStore, runID, node.ID, artifactKey(port))
	})
}
