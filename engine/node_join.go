package engine

import (
	"fmt"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// joinConfig is a join node's settings.
type joinConfig struct {
	leftKey, rightKey string
	joinType          JoinType
	options           JoinOptions
}

func parseJoinConfig(node models.Node) (joinConfig, error) {
	var c joinConfig
	c.leftKey, _ = node.Config["left_key"].(string)
	c.rightKey, _ = node.Config["right_key"].(string)
	joinType, _ := node.Config["join_type"].(string)
	policy, policyIsString := node.Config["collision_policy"].(string)
	if raw, present := node.Config["collision_policy"]; present && raw != nil && !policyIsString {
		return c, fmt.Errorf("join node 'collision_policy' must be a string")
	}
	alias, aliasIsString := node.Config["right_alias"].(string)
	if raw, present := node.Config["right_alias"]; present && raw != nil && !aliasIsString {
		return c, fmt.Errorf("join node 'right_alias' must be a string")
	}
	if c.leftKey == "" {
		return c, fmt.Errorf("join node requires 'left_key' config")
	}
	if c.rightKey == "" {
		c.rightKey = c.leftKey
	}
	c.joinType = ParseJoinType(joinType)
	c.options = JoinOptions{CollisionPolicy: JoinCollisionPolicy(policy), RightAlias: alias}
	return c, nil
}

// outputSchema is the types of the join's columns, as far as its inputs'
// are known.
func (c joinConfig) outputSchema(inputs []columnSchema, left, right []string) (columnSchema, error) {
	if len(inputs) < 2 {
		return nil, nil
	}
	return joinSchema(inputs[0], inputs[1], left, right, c.leftKey, c.rightKey, c.options)
}

func (r *Runner) runJoin(node models.Node, inputs []*common.DataSet, inputSchemas []columnSchema) (nodeExecutionResult, error) {
	if len(inputs) < 2 {
		return nodeExecutionResult{}, fmt.Errorf("join node requires exactly 2 inputs, got %d", len(inputs))
	}
	cfg, err := parseJoinConfig(node)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	result, err := JoinDatasetsWithOptions(inputs[0], inputs[1], cfg.leftKey, cfg.rightKey, cfg.joinType, cfg.options)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	schema, err := cfg.outputSchema(inputSchemas, inputs[0].Columns, inputs[1].Columns)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	r.log(node.ID, models.LogLevelInfo, "%s join on %s=%s: %d + %d -> %d rows",
		cfg.joinType, cfg.leftKey, cfg.rightKey, len(inputs[0].Rows), len(inputs[1].Rows), len(result.Rows))
	return nodeExecutionResult{output: result, outputSchema: schema}, nil
}

// runUnion concatenates all of a union node's upstream datasets into one.
// See UnionDatasets (engine/union.go) for the schema-mismatch and
// output-shape design decisions.
//
// Identity-union exception (#31): a single input is passed through
// unchanged instead of erroring. This is the compiled shape of
// `CollectionRef.collect(mode="union")` on a `.expand()` node — brokoli-sdk
// always emits exactly one static edge into the union node in that case
// (see engine/expansion.go's top-of-file doc comment for the full trace),
// and by the time execution reaches here that shape has already been
// vetted by validate.go's validateEdgeSemantics (which still requires >=2
// edges into a union node UNLESS the sole upstream is a dynamic-expansion
// node) — so a single input at runtime is a legitimate "identity union",
// not a validation gap slipping through.
func (r *Runner) runUnion(node models.Node, inputs []*common.DataSet, schemas []columnSchema) (nodeExecutionResult, error) {
	if len(inputs) == 1 {
		result := inputs[0]
		if result == nil {
			result = &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}
		}
		r.log(node.ID, models.LogLevelInfo, "union: single input (identity union — see #31, e.g. .collect(mode=\"union\") over a single .expand() node) — passing through %d rows (%d columns) unchanged",
			len(result.Rows), len(result.Columns))
		return nodeExecutionResult{output: result, outputSchema: schemas[0]}, nil
	}

	result, err := UnionDatasets(inputs)
	if err != nil {
		return nodeExecutionResult{}, fmt.Errorf("union node: %w", err)
	}
	r.log(node.ID, models.LogLevelInfo, "union: combined %d input dataset(s) into %d rows (%d columns)",
		len(inputs), len(result.Rows), len(result.Columns))
	return nodeExecutionResult{output: result, outputSchema: unionSchema(result.Columns, inputs, schemas)}, nil
}
