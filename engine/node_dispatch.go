package engine

import (
	"context"
	"fmt"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// nodeTry says which of the attempts at a node this is.
type nodeTry struct {
	number int
	// key tells an external executor that it was given this attempt before.
	key string
	// fence is the generation under which the attempt is claimed, 0 for a
	// node of a group. A task that runs on a worker does it under this claim,
	// since it is the whole node, and not under one of its own as an item of
	// a map does (ADR-033).
	fence int64
}

// runNodeLogic runs node on rows in memory, on whatever runs a node of its
// type: an executor of its own, or a handler of this package.
func (r *Runner) runNodeLogic(ctx context.Context, node models.Node, in *nodeInputs, try nodeTry) (nodeExecutionResult, error) {
	// A disabled node type is refused here as well as at validation: this
	// runs on the worker, whose operator may disable what the server that
	// dispatched the run did not.
	if err := nodeTypeDisabledError(node.Type); err != nil {
		return nodeExecutionResult{}, err
	}
	// Refused here as well as at validation: a pipeline stored before the
	// check, or by another route, must not run its node once over the
	// whole input as if the block were not there.
	if err := mapUnsupportedError(node); err != nil {
		return nodeExecutionResult{}, err
	}
	if r.dryRun {
		node = previewNode(node, r.dryRunMaxRows)
	}
	if res, ok, err := r.runMappedNode(ctx, node, in, try.number); ok {
		return res, err
	}
	// Branch selection is control-plane behavior owned by the Go engine.
	// External executors return data only and cannot replace this decision.
	if node.Type == models.NodeTypeCondition {
		return r.runBranch(node, in.data, in.schema)
	}
	if exec := r.executorFor(node.Type); exec != nil {
		return outputExecutionResult(r.runOnExecutor(ctx, node, in.data, exec, try.number, try.key))
	}
	if !IsBuiltInNodeType(node.Type) {
		return nodeExecutionResult{}, fmt.Errorf("unsupported node type %q", node.Type)
	}
	if r.dryRun {
		if res, ok, err := r.previewBuiltInNode(ctx, node, in.data, try.number); ok {
			return res, err
		}
	}
	return r.runBuiltInNode(ctx, node, in, try)
}

// runMappedNode runs a node once for each item, if it is one that does. A code
// node is not among them: an executor may take it with its map (runCodeNode).
func (r *Runner) runMappedNode(ctx context.Context, node models.Node, in *nodeInputs, attempt int) (res nodeExecutionResult, ok bool, err error) {
	switch {
	case node.Type == models.NodeTypeGroup:
		// Always mapped in this version (ADR-050 phase 2); runMappedGroup
		// validates its shape.
		res.output, err = r.runMappedGroup(ctx, node, in.byNode, attempt)
	case !nodeIsMapped(node):
		return res, false, nil
	case node.Type == models.NodeTypeSourceDB:
		res, err = r.runMappedSourceDB(ctx, node, in.byNode, attempt)
	case node.Type == models.NodeTypeSourceAPI:
		res, err = r.runMappedSourceAPI(ctx, node, in.byNode, attempt)
	case node.Type == models.NodeTypeTask:
		res.output, err = r.runMappedTask(ctx, node, in.byNode, attempt)
	case mappableSinks[node.Type]:
		err = r.runMappedSink(ctx, node, in.schema, in.byNode, attempt)
	default:
		return res, false, nil
	}
	return res, true, err
}

func (r *Runner) runBranch(node models.Node, input *common.DataSet, schema columnSchema) (nodeExecutionResult, error) {
	output, selected, err := r.runCondition(node, input)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	if !models.IRVersionAtLeast(r.pipe.IRVersion, models.ConditionalEdgesIRVersion) && !selected {
		output, schema = &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}, nil
	}
	return nodeExecutionResult{output: output, outputSchema: schema, condition: &selected}, nil
}

// previewBuiltInNode runs a node whose handler would do more than a preview
// needs: a source stops once it has the rows that are kept.
func (r *Runner) previewBuiltInNode(ctx context.Context, node models.Node, input *common.DataSet, attempt int) (res nodeExecutionResult, ok bool, err error) {
	switch node.Type {
	case models.NodeTypeSourceFile:
		res.output, ok, err = r.previewSourceFile(ctx, node)
		return res, ok, err
	case models.NodeTypeSourceDB:
		return r.previewSourceDB(ctx, node, attempt)
	case models.NodeTypeCode:
		return r.previewCode(ctx, node, input)
	default:
		return res, false, nil
	}
}

// runCodeNode runs a script once, or once for each item (#31).
func (r *Runner) runCodeNode(ctx context.Context, node models.Node, in *nodeInputs, attempt int) (res nodeExecutionResult, err error) {
	if nodeHasExpansion(node) {
		res.output, err = r.runCodeExpansion(ctx, node, in.byNode, attempt)
	} else {
		res.output, err = r.runCode(ctx, node, in.data)
	}
	if err != nil {
		return nodeExecutionResult{}, err
	}
	nameColumns(res.output, node.Interface, defaultOutputPort, nil)
	if res.outputSchema, err = declaredOutputSchema(node.Config); err != nil {
		return nodeExecutionResult{}, err
	}
	return res, nil
}

func (r *Runner) runBuiltInNode(ctx context.Context, node models.Node, in *nodeInputs, try nodeTry) (nodeExecutionResult, error) {
	switch node.Type {
	case models.NodeTypeSourceFile:
		return outputExecutionResult(r.runSourceFile(ctx, node))
	case models.NodeTypeSourceAPI:
		return outputExecutionResult(r.runSourceAPI(ctx, node))
	case models.NodeTypeSourceDB:
		// Returns a full result: a source that can report its column
		// types hands them downstream alongside the rows (#363).
		return r.runSourceDB(ctx, node, try.number)
	case models.NodeTypeTransform:
		return r.runTransform(node, in.data, in.schema)
	case models.NodeTypeProject, models.NodeTypeAggregate, models.NodeTypeFilter:
		return r.runNativeOperator(node, in.data, in.schema)
	case models.NodeTypeQualityCheck:
		return r.runQualityCheck(node, in.data, in.schema)
	case models.NodeTypeContractGate:
		return r.runContractGate(node, in.data, in.schema)
	case models.NodeTypeCode:
		return r.runCodeNode(ctx, node, in, try.number)
	case models.NodeTypeTask:
		// ADR-033 rollout phase 2c: local or remote task-runtime/v1
		// dispatch -- see engine/task.go's own doc comment.
		return r.runTask(ctx, node, in.forTask(nil), nil, try.number, try.fence)
	case models.NodeTypeJoin:
		return r.runJoin(node, in.all, in.allSchemas)
	case models.NodeTypeSQLGenerate:
		return outputExecutionResult(r.runSQLGenerate(node, in.data))
	case models.NodeTypeSinkFile:
		return outputExecutionResult(r.runSinkFile(ctx, node, in.data))
	case models.NodeTypeSinkDB:
		return outputExecutionResult(r.runSinkDB(ctx, node, in.data, in.schema, try.number))
	case models.NodeTypeSinkAPI:
		return outputExecutionResult(r.runSinkAPI(ctx, node, in.data))
	case models.NodeTypeMigrate:
		return outputExecutionResult(r.runMigrate(ctx, node, try.number))
	case models.NodeTypeDBT:
		// dbt can hand downstream a reference rather than rows (#353
		// Phase 3), so it returns a full result rather than a dataset.
		return r.runDBT(ctx, node, try.number)
	case models.NodeTypeNotify:
		return outputExecutionResult(r.runNotify(ctx, node, in.data))
	case models.NodeTypeBash:
		return outputExecutionResult(r.runBash(ctx, node, in.data))
	case models.NodeTypeWait:
		return outputExecutionResult(r.runWait(ctx, node, in.data))
	case models.NodeTypeCall:
		return outputExecutionResult(r.runCall(ctx, node))
	case models.NodeTypeApplyPipelines:
		return outputExecutionResult(r.runApplyPipelines(ctx, node, in.data))
	case models.NodeTypeUnion:
		return r.runUnion(node, in.all, in.allSchemas)
	case models.NodeTypeDatasetMap:
		return outputExecutionResult(r.runDatasetMap(ctx, node, in.data))
	case models.NodeTypeDatasetFilter:
		return outputExecutionResult(r.runDatasetFilter(ctx, node, in.data))
	default:
		return nodeExecutionResult{}, fmt.Errorf("built-in node type %q has no runtime handler", node.Type)
	}
}
