package engine

// Mapping a task node over a collection (ADR-050 phase 1, #967).
//
// A task node with a `map` block runs its bundle once per item of the
// upstream node named in map.over, each item handed to the task as its
// input: a dataset of exactly that one row, validated against the task's
// declared input like any other input. Each item is its own instance,
// locally or dispatched to a remote worker under the item's own attempt.

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// mappedTaskErrors checks a task node's `map` block, when the pipeline is
// saved and when the node runs.
func mappedTaskErrors(n models.Node) []string {
	if !nodeIsMapped(n) {
		return nil
	}
	var errs []string
	if _, err := parseMapConfig(n); err != nil {
		errs = append(errs, err.Error())
	}
	if !taskDeclaresInput(n) {
		errs = append(errs, fmt.Sprintf("Node %q: a mapped task receives each item as its input, but this task declares no input port", n.Name))
	}
	return errs
}

// runMappedTask runs a mapped task node through fanOut.
func (r *Runner) runMappedTask(ctx context.Context, node models.Node, edgeInputsByFrom map[string]*common.DataSet, nodeAttempt int) (*common.DataSet, error) {
	if errs := mappedTaskErrors(node); len(errs) > 0 {
		return nil, fmt.Errorf("%s", errs[0])
	}
	cfg, rows, err := r.mapOver(node, edgeInputsByFrom)
	if err != nil {
		return nil, err
	}
	digest, err := taskBundleV2Reference(node.Config)
	if err != nil {
		return nil, err
	}
	timeoutSec := configTimeout(node, 30)
	// The item's task sees the node's config without the fan-out block,
	// which is the engine's to act on.
	itemNode := node
	itemNode.Config = maps.Clone(node.Config)
	delete(itemNode.Config, "map")
	storesOutput := taskNeedsOutputBlobStore(itemNode)
	return r.fanOut(ctx, node, cfg, rows, nodeAttempt, r.sendsItems(), func(ctx context.Context, item mappedItem) (*common.DataSet, error) {
		input := inputInMemory(rowDataset(rows[item.index]))
		return r.runMappedItem(ctx, item, timeoutSec, func(ctx context.Context, fencing int64) (*common.DataSet, error) {
			var ds *common.DataSet
			var err error
			if item.remote {
				ds, err = r.dispatchTaskInstanceRemotely(ctx, itemNode, digest, onInput(input), timeoutSec, item.attempt, item.key, fencing)
			} else {
				var result nodeExecutionResult
				result, err = r.runTaskLocally(ctx, itemNode, digest, onInput(input), nil, timeoutSec, item.key)
				if err == nil {
					ds, err = result.onlyOutput()
				}
			}
			if err == nil && storesOutput {
				ds = withMapKey(ds, item.key)
			}
			return ds, err
		})
	})
}

// MapKeyColumn names, in the output of a mapped task that stores files, the
// item each row came from. A reference to stored bytes says nothing about the
// item, and the task cannot add a column to it as it can to a dataset.
const MapKeyColumn = "map_key"

// withMapKey returns ds with the item of instanceKey in MapKeyColumn: the
// value of the key column, or the item's index when map.key names none.
func withMapKey(ds *common.DataSet, instanceKey string) *common.DataSet {
	_, item, _ := strings.Cut(instanceKey, ":")
	out := &common.DataSet{
		Columns: append([]string{MapKeyColumn}, ds.Columns...),
		Rows:    make([]common.DataRow, len(ds.Rows)),
	}
	for i, row := range ds.Rows {
		out.Rows[i] = maps.Clone(row)
		out.Rows[i][MapKeyColumn] = item
	}
	return out
}
