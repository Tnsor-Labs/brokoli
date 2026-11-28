package engine

// The `call` node runs another pipeline as a step (ADR-050 phase 3, #969).
//
// Executing a call starts the named pipeline as a CHILD RUN, parks the
// parent until the child reaches a terminal state, and outputs a one-row
// summary of the child. It reuses the wait park/wake machinery: the parent
// parks on a "child_run" condition (engine/wait.go) that the watcher marks
// met once the child finishes, so the same watcher that wakes a wait wakes a
// call. Child runs are ordinary runs linked to the parent by
// ParentRunID/ParentNodeID, so they keep their own history and retries, and
// cancelling the parent cancels them (Engine.CancelRun).
//
// This first slice runs the pipeline's CURRENT version; a pinned version is
// recognised in config but refused, pending the follow-up that runs a
// pinned snapshot through async dispatch. `map` over a call (one child run
// per item) is also a follow-up.

import (
	"context"
	"fmt"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// callPollDefault is how often the watcher re-checks a call's child run.
// A var, not a const, so a test can poll faster than production's 5s.
var callPollDefault = 5 * time.Second

const callTimeoutDefault = 24 * time.Hour

// callConfig is a `call` node's parsed config.
type callConfig struct {
	PipelineID string
	Params     map[string]string
}

// ChildRunRequest is what a `call` node asks the engine to start.
type ChildRunRequest struct {
	PipelineID   string
	Params       map[string]string
	ParentRunID  string
	ParentNodeID string
	ParentOrgID  string
}

// CallStarter starts the child run a `call` node needs (ADR-050 phase 3).
// The Engine implements it; a Runner holds one so it can launch a child
// without reaching back into the Engine directly.
type CallStarter interface {
	StartChildRun(req ChildRunRequest) (childRunID string, err error)
}

// CallAuthorizer decides whether a run may call another pipeline (ADR-050
// phase 3). It is a seam the EE fills with a workspace check; a nil
// authorizer (the community default) allows every call. The engine itself
// holds no tenancy, exactly as it holds none for a top-level run -- the
// difference is only that a call runs below the request boundary, so the
// check moves from the API handler to here.
type CallAuthorizer interface {
	// MayCall reports whether a run owned by callerOrgID may start a child
	// run of called. A non-nil error refuses the call, and its message is
	// surfaced on the node; the reason is the EE's to word.
	MayCall(callerOrgID string, called *models.Pipeline) error
}

// StartChildRun starts a `call` node's child run (ADR-050 phase 3): it
// resolves and authorizes the called pipeline, then dispatches it as an
// ordinary run linked to the parent. Satisfies CallStarter.
func (e *Engine) StartChildRun(req ChildRunRequest) (string, error) {
	called, err := e.store.GetPipeline(req.PipelineID)
	if err != nil {
		return "", fmt.Errorf("pipeline %q: %w", req.PipelineID, err)
	}
	if called == nil {
		return "", fmt.Errorf("pipeline %q not found", req.PipelineID)
	}
	// The permission check a top-level run gets in its API handler, moved
	// here because a call runs below the request boundary. Nil authorizer
	// (community) allows it.
	if e.CallAuthorizer != nil {
		if err := e.CallAuthorizer.MayCall(req.ParentOrgID, called); err != nil {
			return "", fmt.Errorf("not permitted to run %q: %w", req.PipelineID, err)
		}
	}
	return e.RunPipelineAsyncOpts(req.PipelineID, RunOptions{
		Params:       req.Params,
		ParentRunID:  req.ParentRunID,
		ParentNodeID: req.ParentNodeID,
		TriggeredBy:  &models.RunAttribution{Kind: models.RunTriggerKindCall},
	})
}

// parseCallConfig reads a call node's (variable-resolved) config.
func parseCallConfig(node models.Node) (callConfig, error) {
	cfg := callConfig{PipelineID: getStr(node.Config, "pipeline_id")}
	if cfg.PipelineID == "" {
		return cfg, fmt.Errorf("call node %q: 'pipeline_id' is required", node.Name)
	}
	if v, ok := node.Config["version"]; ok && v != nil {
		if s, isStr := v.(string); !isStr || (s != "" && s != "current") {
			return cfg, fmt.Errorf("call node %q: a pinned 'version' is not supported yet; use the current version (omit 'version' or set it to \"current\")", node.Name)
		}
	}
	cfg.Params = callParams(node.Config["params"])
	return cfg, nil
}

// callParams reads the optional params object as a string map, the legacy
// run-parameter channel the child receives. Non-string values are rendered
// with %v -- the child validates them against its own declarations.
func callParams(raw interface{}) map[string]string {
	m, ok := raw.(map[string]interface{})
	if !ok || len(m) == 0 {
		return nil
	}
	params := make(map[string]string, len(m))
	for k, v := range m {
		if v == nil {
			continue
		}
		params[k] = fmt.Sprintf("%v", v)
	}
	return params
}

// callNodeErrors validates a call node at save and run time.
func callNodeErrors(node models.Node) []string {
	if _, err := parseCallConfig(node); err != nil {
		return []string{err.Error()}
	}
	return nil
}

// runCall is the call node's handler. On first execution it starts the child
// and parks; woken once the child is terminal, it emits the child's result
// (or fails if the child did not succeed).
func (r *Runner) runCall(ctx context.Context, node models.Node) (*common.DataSet, error) {
	cfg, err := parseCallConfig(node)
	if err != nil {
		return nil, err
	}

	// Resume: a child already started for this (run, node)?
	var child *models.Run
	if cs, ok := r.store.(store.ChildRunStore); ok {
		child, err = cs.ChildRun(r.run.ID, node.ID)
		if err != nil {
			return nil, fmt.Errorf("call node %q: finding the child run: %w", node.Name, err)
		}
	}

	if child == nil {
		// First execution: start the child and park on it.
		if r.callStarter == nil {
			return nil, fmt.Errorf("call node %q: this process cannot start child runs", node.Name)
		}
		childID, err := r.callStarter.StartChildRun(ChildRunRequest{
			PipelineID:   cfg.PipelineID,
			Params:       cfg.Params,
			ParentRunID:  r.run.ID,
			ParentNodeID: node.ID,
			ParentOrgID:  r.run.OrgID,
		})
		if err != nil {
			return nil, fmt.Errorf("call node %q: %w", node.Name, err)
		}
		r.log(node.ID, models.LogLevelInfo, "Started child run %s of pipeline %q; waiting for it to finish", childID, cfg.PipelineID)
		return nil, r.parkOnChild(node, childID)
	}

	if !isTerminalRunStatus(child.Status) {
		// Woken while the child is still running -- re-park. The watcher
		// only wakes a call when its child is terminal, so this is a rare
		// defensive path (e.g. a status read racing a restart).
		return nil, r.parkOnChild(node, child.ID)
	}
	if child.Status != models.RunStatusSuccess {
		return nil, fmt.Errorf("call node %q: child run %s finished %s", node.Name, child.ID, child.Status)
	}
	r.log(node.ID, models.LogLevelInfo, "Child run %s succeeded", child.ID)
	return callResultDataset(child, cfg.PipelineID), nil
}

// parkOnChild builds the WaitParkError that parks the parent on a child run.
func (r *Runner) parkOnChild(node models.Node, childRunID string) error {
	deadline := time.Now().UTC().Add(callTimeoutDefault)
	if first, loaded := r.waitDeadlines.LoadOrStore(node.ID, deadline); loaded {
		deadline = first.(time.Time)
	}
	return &WaitParkError{
		NodeID:    node.ID,
		Condition: waitCondition{Type: "child_run", ChildRunID: childRunID},
		Poll:      callPollDefault,
		Deadline:  deadline,
	}
}

// callResultDataset is a call node's output: one row naming the child run it
// ran and how it ended. This first slice reports the outcome rather than
// materializing the child's terminal dataset (a follow-up), which is what a
// call used for orchestration -- "run B, then continue" -- needs.
func callResultDataset(child *models.Run, pipelineID string) *common.DataSet {
	return &common.DataSet{
		Columns: []string{"child_run_id", "pipeline_id", "status"},
		Rows: []common.DataRow{{
			"child_run_id": child.ID,
			"pipeline_id":  pipelineID,
			"status":       string(child.Status),
		}},
	}
}
