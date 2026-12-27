package engine

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// runOnExecutor runs a node the engine does not run itself: a plugin's, or
// one an extension places on Kubernetes or Docker.
func (r *Runner) runOnExecutor(ctx context.Context, node models.Node, input *common.DataSet, exec extensions.NodeExecutor, attempt int, idempotencyKey string) (*common.DataSet, error) {
	if !r.stepWaits.has(itemScope(ctx) + node.ID) {
		r.log(node.ID, models.LogLevelInfo, "Dispatching to %s executor", exec.Name())
	}
	call := r.executorCall(ctx, node, exec, input, attempt, idempotencyKey)
	if reader, ok := exec.(extensions.UnitReader); ok && reader.PlansUnits(call.NodeType) {
		return r.readInUnits(ctx, node, exec, reader, call)
	}
	result, err := r.executeStep(ctx, node, exec, call)
	return executorOutput(call, node, exec, result, err)
}

// executorFor is the executor that runs nodes of type t, nil if the engine
// runs them itself or nothing does.
func (r *Runner) executorFor(t models.NodeType) extensions.NodeExecutor {
	for _, exec := range r.executors {
		if exec != nil && exec.CanHandle(string(t)) {
			return exec
		}
	}
	return nil
}

func (r *Runner) executorCall(ctx context.Context, node models.Node, exec extensions.NodeExecutor, input *common.DataSet, attempt int, idempotencyKey string) extensions.ExecutionContext {
	call := extensions.ExecutionContext{
		RunID:      r.run.ID,
		NodeID:     node.ID,
		NodeType:   string(node.Type),
		NodeName:   node.Name,
		Config:     node.Config,
		InputData:  input,
		PipelineID: r.pipe.ID,

		CursorConfig: r.cursorConfig(node),
		Log: func(line string) {
			if line != "" {
				r.log(node.ID, models.LogLevelInfo, "[%s] %s", exec.Name(), line)
			}
		},

		Attempt:        attempt,
		IdempotencyKey: idempotencyKey,
		// FencingGeneration left at its zero value: see
		// extensions.ExecutionContext's doc comment.
		Context: ctx,
	}
	if r.connResolver != nil {
		call.Connection = func(connID string) (*models.Connection, error) {
			return r.connResolver.ResolveConnectionScoped(connID, r.credScope(node.ID))
		}
	}
	return call
}

// howRead are the settings of a node that say how the engine runs it.
var howRead = []string{"timeout", "max_retries", "retry_delay", "retry_backoff", "pool", "execution"}

// cursorConfig is the ExecutionContext.CursorConfig of node, for a plugin's.
func (r *Runner) cursorConfig(node models.Node) map[string]any {
	authored := r.authoredNode(node.ID)
	if authored == nil || r.varCtx == nil || IsBuiltInNodeType(node.Type) {
		return nil
	}
	config := mapStrings(authored.Config, r.varCtx.resolveLasting)
	maps.DeleteFunc(config, func(key string, _ any) bool { return slices.Contains(howRead, key) })
	return config
}

// authoredNode is the node with this id as the pipeline has it, before its
// config is resolved. Nil if there is no such node, or several: an id is
// unique only within its group.
func (r *Runner) authoredNode(id string) *models.Node {
	var found []*models.Node
	var search func([]models.Node)
	search = func(nodes []models.Node) {
		for i := range nodes {
			if nodes[i].ID == id {
				found = append(found, &nodes[i])
			}
			search(nodes[i].Nodes)
		}
	}
	search(r.pipe.Nodes)
	if len(found) != 1 {
		return nil
	}
	return found[0]
}

// executorOutput returns the rows an executor produced, and logs the lines it
// did not log itself. A failed node's are logged too: they say why.
func executorOutput(call extensions.ExecutionContext, node models.Node, exec extensions.NodeExecutor, result *extensions.ExecutionResult, err error) (*common.DataSet, error) {
	if result != nil {
		logLines(call, result.Logs)
	}
	if err != nil {
		return nil, err
	}
	if result != nil && result.OutputData != nil {
		ds, ok := result.OutputData.(*common.DataSet)
		if !ok {
			// Always a bug in the executor. Taken for an empty success, the
			// next node would read nothing.
			return nil, fmt.Errorf("%s executor returned output of type %T for node %q; expected *common.DataSet",
				exec.Name(), result.OutputData, node.ID)
		}
		return ds, nil
	}
	if externalExecutorMustReturnData(node) {
		// An executor that ran nothing must not look like a node that
		// legitimately produced no rows.
		return nil, fmt.Errorf("%s executor returned no data for node %q (%s), which must produce a dataset; the executor accepted the node but produced nothing",
			exec.Name(), node.ID, node.Type)
	}
	return nil, nil
}

func logLines(call extensions.ExecutionContext, lines []string) {
	for _, line := range lines {
		call.Log(line)
	}
}

// forUnit is call for one unit. Its lines say so, because those of units that
// are read at the same time come mixed.
func forUnit(call extensions.ExecutionContext, unit extensions.Unit) extensions.ExecutionContext {
	log := call.Log
	call.Log = func(line string) {
		if line != "" {
			log("unit " + unit.ID + ": " + line)
		}
	}
	return call
}

// unitColumn is the column of a planned unit's item that holds its id, which
// is the unit's instance key.
const unitColumn = "unit"

// readInUnits reads a source as the units its executor divides it into
// (ADR-013). Each unit is an instance of the node, so it is recorded on its
// own, and a retry within the run reads only the units that have not
// succeeded. One that fails fails the node: a source that is missing a part
// must not pass for a complete one.
func (r *Runner) readInUnits(ctx context.Context, node models.Node, exec extensions.NodeExecutor, reader extensions.UnitReader, call extensions.ExecutionContext) (*common.DataSet, error) {
	limits := currentMapLimits()
	parallel, err := unitConcurrency(node, limits)
	if err != nil {
		return nil, err
	}
	plan, err := r.unitPlan(ctx, node, exec, reader, call)
	if err != nil {
		return nil, err
	}
	if len(plan.Units) > limits.MaxItems {
		return nil, fmt.Errorf("node %s (%s): the source planned %d units, above this server's ceiling of %d (%s)", node.Name, node.ID, len(plan.Units), limits.MaxItems, envMapMaxItems)
	}

	items := make([]common.DataRow, len(plan.Units))
	for i, u := range plan.Units {
		items[i] = common.DataRow{unitColumn: u.ID}
	}
	cfg := &expansionConfig{
		MaxInstances: limits.MaxItems, maxInstancesDeclared: true,
		KeyColumn: unitColumn, MaxParallel: parallel, OnItemFailure: onItemFailureFail, limits: limits,
	}
	seconds := func() int {
		timeout := defaultNodeTimeout
		if deadline, ok := ctx.Deadline(); ok {
			timeout = time.Until(deadline)
		}
		return max(1, int(timeout.Seconds())) // to a worker, 0 is no limit
	}
	authored, capability := r.remoteUnits(ctx, node, exec, parallel)
	remote := authored != nil
	out, err := r.fanOut(ctx, node, cfg, items, call.Attempt, remote, func(ctx context.Context, i int, key string) (*common.DataSet, error) {
		return r.executeMappedInstance(ctx, node, call.Attempt, i, key, len(items), seconds(), remote, func(ctx context.Context, fencing int64, _ bool) (*common.DataSet, string, error) {
			unit := plan.Units[i]
			if unit.Label != "" {
				r.log(node.ID, models.LogLevelInfo, "unit %s: %s", unit.ID, unit.Label)
			}
			if remote {
				ds, err := r.dispatchWorkOrder(r.unitJobQueue, node.ID, call.Attempt, key, fencing, &extensions.InstanceWorkOrder{
					NodeType: string(node.Type), Config: authored.Config, WorkspaceID: r.workspaceID(), TimeoutSeconds: seconds(), RunParams: r.varCtx.Params,
					Unit: &extensions.UnitWorkOrder{
						Unit: unit, State: plan.State, NextState: plan.NextState, NodeName: node.Name,
						RunStartedAt: r.varCtx.StartedAt, IntervalStart: r.varCtx.IntervalStart, IntervalEnd: r.varCtx.IntervalEnd,
					},
				}, seconds(), []string{capability})
				return ds, "", err
			}
			unitCall := forUnit(call, unit)
			unitCall.Context = ctx
			unitCall.IdempotencyKey += ":" + key
			result, err := reader.ReadUnit(unitCall, plan, unit)
			ds, err := executorOutput(unitCall, node, exec, result, err)
			return ds, "", err
		})
	})
	if err != nil {
		return nil, err
	}
	lines, err := reader.CompleteUnits(call, plan)
	logLines(call, lines)
	return out, err
}

// unitPlan returns how the node's read is divided, asking the executor once
// per run: see Runner.unitPlans.
func (r *Runner) unitPlan(ctx context.Context, node models.Node, exec extensions.NodeExecutor, reader extensions.UnitReader, call extensions.ExecutionContext) (*extensions.UnitPlan, error) {
	key := itemScope(ctx) + node.ID
	if plan, ok := r.unitPlans.Load(key); ok {
		return plan.(*extensions.UnitPlan), nil
	}
	plan, err := reader.PlanUnits(call)
	if plan != nil {
		logLines(call, plan.Logs)
	}
	if err != nil {
		return nil, err
	}
	r.unitPlans.Store(key, plan)
	return plan, nil
}

// remoteUnits decides whether other workers read the units of node, and is
// then the node as the pipeline has it, without the secrets that resolving it
// writes into the config, and what a worker needs to read one. The units are
// read here if they are read one at a time, which another worker would not
// make faster, and inside a group: a worker's result is found by node id,
// which every item of the group shares.
func (r *Runner) remoteUnits(ctx context.Context, node models.Node, exec extensions.NodeExecutor, parallel int) (authored *models.Node, capability string) {
	dispatcher, ok := exec.(extensions.UnitDispatcher)
	_, hasAttempts := r.store.(store.ExecutionAttemptStore)
	if !ok || !hasAttempts || r.unitJobQueue == nil || r.dryRun || parallel == 1 || itemScope(ctx) != "" {
		return nil, ""
	}
	authored, capability = r.authoredNode(node.ID), dispatcher.UnitCapability(string(node.Type))
	if authored == nil || capability == "" {
		return nil, ""
	}
	return authored, capability
}

// unitConcurrency is how many units are read at once: the setting a
// paginated source has for its pages, and like it 1 unless the node asks for
// more, since only the author knows what the source allows.
func unitConcurrency(node models.Node, limits mapLimits) (int, error) {
	execution, _ := mapField(node.Config, "execution")
	n, ok := intField(execution, "max_concurrency")
	if !ok || n < 1 {
		return 1, nil
	}
	if n > limits.MaxParallel {
		return 0, fmt.Errorf("node %s (%s): 'execution.max_concurrency' is %d, above this server's ceiling of %d (%s)", node.Name, node.ID, n, limits.MaxParallel, envMapMaxParallel)
	}
	return n, nil
}
