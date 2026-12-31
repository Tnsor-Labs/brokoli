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
// A call takes no data. A node before it only orders it: the call starts when
// that node has succeeded, so calls can follow one another.
//
// This first slice runs the pipeline's CURRENT version; a pinned version is
// recognised in config but refused, pending the follow-up that runs a
// pinned snapshot through async dispatch. `map` over a call (one child run
// per item) is also a follow-up.

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/tenancy"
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
	// Caller is the pipeline the call node is in. It decides which
	// pipelines the call may start.
	Caller *models.Pipeline
}

// CallStarter starts the child run a `call` node needs (ADR-050 phase 3).
// The Engine implements it; a Runner holds one so it can launch a child
// without reaching back into the Engine directly.
type CallStarter interface {
	StartChildRun(req ChildRunRequest) (childRunID string, err error)
}

// StartChildRun starts a `call` node's child run (ADR-050 phase 3): it
// resolves and authorizes the called pipeline, then dispatches it as an
// ordinary run linked to the parent. Satisfies CallStarter.
func (e *Engine) StartChildRun(req ChildRunRequest) (string, error) {
	// A call acts, so the rule is the one of a request that runs a pipeline:
	// it must be in the caller's own workspace.
	scope := tenancy.New(orgOrDefault(req.Caller.OrgID), req.Caller.WorkspaceID, []string{req.Caller.WorkspaceID}, tenancy.ActorPerson)
	called, err := findPipeline(e.store, req.Caller, req.PipelineID, scope.Acts)
	if err != nil {
		return "", err
	}
	return e.RunPipelineAsyncOpts(called.ID, RunOptions{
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

// callParams reads the optional params object as the text parameters the
// child receives. JSON has one kind of number, so a day such as 20261014
// arrives as a float64, which %v writes as 2.0261014e+07.
func callParams(raw any) map[string]string {
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	params := make(map[string]string, len(m))
	for k, v := range m {
		switch v := v.(type) {
		case nil:
		case float64:
			params[k] = strconv.FormatFloat(v, 'f', -1, 64)
		default:
			params[k] = valueText(v)
		}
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
// (or fails if the child did not succeed, and a retry starts another child).
func (r *Runner) runCall(ctx context.Context, node models.Node) (*common.DataSet, error) {
	cfg, err := parseCallConfig(node)
	if err != nil {
		return nil, err
	}

	// Resume: a child already started for this (run, node)?
	child, err := r.calledRun(ctx, node)
	if err != nil {
		return nil, err
	}
	if child == nil {
		// The first execution, or a retry: start the child and park on it.
		if r.callStarter == nil {
			return nil, fmt.Errorf("call node %q: this process cannot start child runs", node.Name)
		}
		childID, err := r.callStarter.StartChildRun(ChildRunRequest{
			PipelineID:   cfg.PipelineID,
			Params:       cfg.Params,
			ParentRunID:  r.run.ID,
			ParentNodeID: callerID(ctx, node),
			Caller:       r.pipe,
		})
		if err != nil {
			return nil, fmt.Errorf("call node %q: %w", node.Name, err)
		}
		r.log(node.ID, models.LogLevelInfo, "Started child run %s of pipeline %q; waiting for it to finish", childID, cfg.PipelineID)
		r.waitingSince.Store(callerID(ctx, node), time.Now().UTC()) // the time limit is that of one child
		return nil, r.parkOnChild(ctx, node, childID)
	}

	if !isTerminalRunStatus(child.Status) {
		// Woken while the child is still running -- re-park. The watcher
		// only wakes a call when its child is terminal, so this is a rare
		// defensive path (e.g. a status read racing a restart).
		return nil, r.parkOnChild(ctx, node, child.ID)
	}
	if child.Status != models.RunStatusSuccess {
		r.failedCalls.Store(child.ID, struct{}{})
		return nil, fmt.Errorf("call node %q: child run %s finished %s", node.Name, child.ID, child.Status)
	}
	r.log(node.ID, models.LogLevelInfo, "Child run %s succeeded", child.ID)
	return callResultDataset(child, cfg.PipelineID), nil
}

// calledRun is the run that a call node has started and still has to answer
// for, or nil. A run that is under way or has succeeded is never started again.
// One that failed counts for the attempt that waited for it, and the next
// attempt starts another.
func (r *Runner) calledRun(ctx context.Context, node models.Node) (*models.Run, error) {
	runs, ok := r.store.(store.ChildRunStore)
	if !ok {
		return nil, nil
	}
	child, err := runs.ChildRun(r.run.ID, callerID(ctx, node))
	if err != nil {
		return nil, fmt.Errorf("call node %q: finding the child run: %w", node.Name, err)
	}
	if child == nil || child.Status == models.RunStatusSuccess || !isTerminalRunStatus(child.Status) {
		return child, nil
	}
	_, failedHere := r.failedCalls.Load(child.ID)
	waited := true
	if scope := itemScope(ctx); scope != "" {
		// An item of a group may have failed before the run was woken, and be
		// tried again after that. It has no progress to go on from then.
		_, waited = r.itemProgress.Load(scope)
	}
	if failedHere || !waited {
		return nil, nil
	}
	return child, nil
}

// callerID is what a called run knows the call by. A node in a group runs once
// per item under one id, so there the item is part of it.
func callerID(ctx context.Context, node models.Node) string { return itemScope(ctx) + node.ID }

// parkOnChild parks the parent on a child run.
func (r *Runner) parkOnChild(ctx context.Context, node models.Node, childRunID string) error {
	return r.park(ctx, node, waitCondition{Type: "child_run", ChildRunID: childRunID}, callPollDefault, callTimeoutDefault)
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
