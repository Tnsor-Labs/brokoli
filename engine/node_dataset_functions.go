package engine

import (
	"context"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// runDatasetMap applies a dataset_map node's referenced function to every
// row of the WHOLE upstream dataset. See ExecutePartitionTransform
// (engine/partition_transform.go) for the exact config shape, the current
// brokoli-sdk gap it works around, and why this is whole-dataset (not
// per-partition) execution.
func (r *Runner) runDatasetMap(ctx context.Context, node models.Node, input *common.DataSet) (*common.DataSet, error) {
	return r.runPartitionTransform(ctx, node, input, "dataset_map")
}

// runDatasetFilter applies a dataset_filter node's referenced predicate to
// the WHOLE upstream dataset. See ExecutePartitionTransform
// (engine/partition_transform.go) for the exact config shape, the current
// brokoli-sdk gap it works around, and why this is whole-dataset (not
// per-partition) execution.
func (r *Runner) runDatasetFilter(ctx context.Context, node models.Node, input *common.DataSet) (*common.DataSet, error) {
	return r.runPartitionTransform(ctx, node, input, "dataset_filter")
}

func (r *Runner) runPartitionTransform(ctx context.Context, node models.Node, input *common.DataSet, kind string) (*common.DataSet, error) {
	var runParams map[string]string
	if r.varCtx != nil {
		runParams = r.varCtx.Params
	}

	budget := &logBudget{remaining: maxOutputLogLines}
	defer r.logDroppedLines(node.ID, budget)
	result, fnName, _, err := ExecutePartitionTransform(r.withScriptLog(ctx, node.ID, "python", budget), node.Config, input, runParams, r.parameters, kind)
	if err != nil {
		return nil, err
	}

	inRows := 0
	if input != nil {
		inRows = len(input.Rows)
	}
	outRows := 0
	if result != nil {
		outRows = len(result.Rows)
	}
	r.log(node.ID, models.LogLevelInfo, "%s: applied function %q to whole dataset (no partitioning yet): %d rows in -> %d rows out",
		kind, fnName, inRows, outRows)
	return result, nil
}
