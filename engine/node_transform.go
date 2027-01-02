package engine

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// runCondition evaluates a condition and returns its decision separately from
// the unchanged data payload. IR 2.0 compatibility is applied by runNodeLogic.
func (r *Runner) runCondition(node models.Node, input *common.DataSet) (*common.DataSet, bool, error) {
	expr, _ := node.Config["expression"].(string)
	if expr == "" {
		r.log(node.ID, models.LogLevelWarning, "Condition node has no expression — passing through")
		return input, true, nil
	}

	result := EvaluateCondition(expr, input)
	r.log(node.ID, models.LogLevelInfo, "Condition '%s' → %v (%s)", expr, result.Passed, result.Reason)
	return input, result.Passed, nil
}

// parseNodeTransformRules decodes a transform node's rule list from its
// config — shared by runTransform and the ADR-019 streaming-eligibility
// check (stream_exec.go), so the two can never disagree about what the
// rules are.
func parseNodeTransformRules(node models.Node) ([]TransformRule, error) {
	rulesRaw := node.Config["rules"]
	rulesJSON, err := json.Marshal(rulesRaw)
	if err != nil {
		return nil, fmt.Errorf("marshal transform rules: %w", err)
	}
	var rules []TransformRule
	if err := json.Unmarshal(rulesJSON, &rules); err != nil {
		return nil, fmt.Errorf("parse transform rules: %w", err)
	}
	return rules, nil
}

// nodeTransformRules returns the rules of a node that does its work with them:
// those of a transform, and the one that a dedicated relational node is.
func nodeTransformRules(node models.Node) ([]TransformRule, error) {
	if node.Type == models.NodeTypeTransform {
		return parseNodeTransformRules(node)
	}
	config, err := json.Marshal(node.Config)
	if err != nil {
		return nil, fmt.Errorf("marshal %s config: %w", node.Type, err)
	}
	var rule TransformRule
	if err := json.Unmarshal(config, &rule); err != nil {
		return nil, fmt.Errorf("parse %s config: %w", node.Type, err)
	}
	rule.Type = string(node.Type)
	if node.Type == models.NodeTypeFilter {
		rule.Type = "filter_native"
	}
	return []TransformRule{rule}, nil
}

func (r *Runner) runTransform(node models.Node, input *common.DataSet, inputSchema columnSchema) (nodeExecutionResult, error) {
	if input == nil {
		return nodeExecutionResult{}, fmt.Errorf("transform node requires input data")
	}

	rules, err := parseNodeTransformRules(node)
	if err != nil {
		return nodeExecutionResult{}, err
	}

	// Clone dataset to avoid mutating upstream
	clone := &common.DataSet{
		Columns: make([]string, len(input.Columns)),
		Rows:    make([]common.DataRow, len(input.Rows)),
	}
	copy(clone.Columns, input.Columns)
	for i, row := range input.Rows {
		newRow := make(common.DataRow, len(row))
		maps.Copy(newRow, row)
		clone.Rows[i] = newRow
	}

	// Apply each rule individually with logging
	for i, rule := range rules {
		beforeRows := len(clone.Rows)
		beforeCols := len(clone.Columns)
		if err := ApplyTransforms([]TransformRule{rule}, clone); err != nil {
			return nodeExecutionResult{}, fmt.Errorf("rule %d (%s): %w", i+1, rule.Type, err)
		}
		afterRows := len(clone.Rows)
		afterCols := len(clone.Columns)

		detail := rule.Type
		switch rule.Type {
		case "filter_rows":
			dropped := beforeRows - afterRows
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [filter_rows] condition=%q: %d → %d rows (%d dropped, %.1f%% kept)",
				i+1, len(rules), rule.Condition, beforeRows, afterRows, dropped,
				float64(afterRows)/float64(beforeRows)*100)
		case "drop_columns":
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [drop_columns]: %d → %d columns (dropped: %s)",
				i+1, len(rules), beforeCols, afterCols, strings.Join(rule.Columns, ", "))
		case "add_column":
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [add_column] %q = %s: %d → %d columns",
				i+1, len(rules), rule.Name, rule.Expression, beforeCols, afterCols)
		case "apply_function":
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [apply_function] %s(%s) on %d rows",
				i+1, len(rules), rule.Function, rule.Column, afterRows)
		case "sort":
			dir := "ASC"
			if !rule.Ascending {
				dir = "DESC"
			}
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [sort] by %s %s on %d rows",
				i+1, len(rules), strings.Join(rule.Columns, ", "), dir, afterRows)
		case "rename_columns":
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [rename] %d columns renamed",
				i+1, len(rules), len(rule.Mapping))
		case "deduplicate":
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [deduplicate] by %s: %d → %d rows (%d duplicates removed)",
				i+1, len(rules), strings.Join(rule.Columns, ", "), beforeRows, afterRows, beforeRows-afterRows)
		case "aggregate":
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [aggregate] group by %s: %d → %d groups",
				i+1, len(rules), strings.Join(rule.GroupBy, ", "), beforeRows, afterRows)
		default:
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [%s]: %d rows, %d columns",
				i+1, len(rules), detail, afterRows, afterCols)
		}
	}

	r.log(node.ID, models.LogLevelInfo, "Transform summary: %d rules applied, %d → %d rows, %d → %d columns",
		len(rules), len(input.Rows), len(clone.Rows), len(input.Columns), len(clone.Columns))

	// #363: carry the input's column types through the same rules the rows
	// went through, so a downstream create_table keeps the ones no rule
	// touched. Per column: a rule that cannot describe its effect
	// invalidates only what it wrote.
	return nodeExecutionResult{
		output:       clone,
		outputSchema: applyRulesToSchema(rules, inputSchema),
	}, nil
}

// runNativeOperator executes a dedicated relational node without passing
// through a language runtime. The evaluator is shared with legacy transform
// rules, but the node type makes planning and capability negotiation explicit.
func (r *Runner) runNativeOperator(node models.Node, input *common.DataSet, inputSchema columnSchema) (nodeExecutionResult, error) {
	if input == nil {
		return nodeExecutionResult{}, fmt.Errorf("%s node requires input data", node.Type)
	}
	rules, err := nodeTransformRules(node)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	clone := &common.DataSet{Columns: append([]string(nil), input.Columns...), Rows: make([]common.DataRow, len(input.Rows))}
	for i, row := range input.Rows {
		clone.Rows[i] = make(common.DataRow, len(row))
		maps.Copy(clone.Rows[i], row)
	}
	if err := ApplyTransforms(rules, clone); err != nil {
		return nodeExecutionResult{}, fmt.Errorf("%s operator: %w", node.Type, err)
	}
	r.log(node.ID, models.LogLevelInfo, "Native %s: %d rows, %d -> %d columns", node.Type, len(clone.Rows), len(input.Columns), len(clone.Columns))
	return nodeExecutionResult{output: clone, outputSchema: applyRulesToSchema(rules, inputSchema)}, nil
}

func (r *Runner) runSQLGenerate(node models.Node, input *common.DataSet) (*common.DataSet, error) {
	if input == nil {
		return nil, fmt.Errorf("sql_generate node requires input data")
	}

	dialectName, _ := node.Config["dialect"].(string)
	tableName, _ := node.Config["table"].(string)
	batchSize := 100
	if bs, ok := node.Config["batch_size"].(float64); ok {
		batchSize = int(bs)
	}
	createTable, _ := node.Config["create_table"].(bool)

	cfg := SQLGenConfig{
		Dialect:     dialectName,
		Table:       tableName,
		BatchSize:   batchSize,
		CreateTable: createTable,
	}

	sql, err := GenerateSQL(cfg, input)
	if err != nil {
		return nil, fmt.Errorf("generate SQL: %w", err)
	}

	numBatches := (len(input.Rows) + batchSize - 1) / batchSize
	sqlMB := float64(len(sql)) / 1024 / 1024
	r.log(node.ID, models.LogLevelInfo, "Generated %s SQL for table %q", cfg.Dialect, cfg.Table)
	r.log(node.ID, models.LogLevelInfo, "  Rows: %d, Batches: %d (batch size: %d)", len(input.Rows), numBatches, batchSize)
	r.log(node.ID, models.LogLevelInfo, "  Columns: %d, CREATE TABLE: %v", len(input.Columns), createTable)
	if sqlMB >= 1 {
		r.log(node.ID, models.LogLevelInfo, "  Output: %.1f MB SQL (%d bytes)", sqlMB, len(sql))
	} else {
		r.log(node.ID, models.LogLevelInfo, "  Output: %.0f KB SQL (%d bytes)", float64(len(sql))/1024, len(sql))
	}

	// Pass SQL downstream as a single-row dataset
	return &common.DataSet{
		Columns: []string{"sql_output"},
		Rows:    []common.DataRow{{"sql_output": sql}},
	}, nil
}
