package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/quality"
)

// qualityChecksOf returns the checks of a quality_check node.
func qualityChecksOf(node models.Node) ([]quality.Check, error) {
	raw := node.Config["rules"]
	if raw == nil {
		raw = node.Config["checks"]
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("marshal checks config: %w", err)
	}
	var checks []quality.Check
	if err := json.Unmarshal(encoded, &checks); err != nil {
		return nil, fmt.Errorf("parse checks config: %w", err)
	}
	onFailure, _ := node.Config["on_failure"].(string)
	if onFailure == "" {
		onFailure = "warn"
	}
	for i := range checks {
		if checks[i].OnFailure == "" {
			checks[i].OnFailure = onFailure
		}
	}
	return checks, nil
}

// runQualityCheck checks rows in memory and passes them on.
func (r *Runner) runQualityCheck(node models.Node, input *common.DataSet, schema columnSchema) (nodeExecutionResult, error) {
	if input == nil {
		return nodeExecutionResult{}, errors.New("quality_check node requires input data")
	}
	checks, err := qualityChecksOf(node)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	r.logQualityInput(node.ID, input, len(input.Rows))
	checker := quality.NewChecker(checks, 0)
	if err := checker.Add(input.Rows); err != nil {
		return nodeExecutionResult{}, err
	}
	if err := r.reportQuality(node.ID, checker, input.Columns); err != nil {
		return nodeExecutionResult{}, err
	}
	return nodeExecutionResult{output: input, outputSchema: schema}, nil
}

// runQualityCheckStreamed checks a stored input a batch at a time. Its output
// is the same stored rows: a check changes none of them. Of a columnar input
// it reads only the columns that have a check.
func (r *Runner) runQualityCheckStreamed(ctx context.Context, node models.Node, inputRef *artifact.DatasetRef, schema columnSchema, outputs *nodeOutputs) (nodeExecutionResult, error) {
	checks, err := qualityChecksOf(node)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	first, err := previewFromRef(outputs, inputRef, smallQualityInput+1)
	if err != nil {
		return nodeExecutionResult{}, fmt.Errorf("read streamed input: %w", err)
	}
	r.logQualityInput(node.ID, first, int(inputRef.RowCount))

	batches, closer, err := outputs.OpenBatches(inputRef)
	if err != nil {
		return nodeExecutionResult{}, fmt.Errorf("open streamed input: %w", err)
	}
	defer closer.Close()
	reuseRows(batches)
	checker := quality.NewChecker(checks, datasetMemoryBudget())
	if columnar, ok := batches.(columnarReader); ok {
		columnar.PickCells(func(s *arrow.Schema) []bool {
			picked := make([]bool, s.NumFields())
			for i, field := range s.Fields() {
				picked[i] = checker.Reads(field.Name)
			}
			return picked
		})
	}
	for {
		if err := ctx.Err(); err != nil {
			return nodeExecutionResult{}, err
		}
		batch, err := batches.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nodeExecutionResult{}, fmt.Errorf("read streamed input: %w", err)
		}
		if err := checker.Add(batch.Rows); err != nil {
			return nodeExecutionResult{}, keyMemoryError(err)
		}
	}
	if err := r.reportQuality(node.ID, checker, inputRef.Columns); err != nil {
		return nodeExecutionResult{}, err
	}
	return nodeExecutionResult{outputRef: inputRef, outputSchema: schema}, nil
}

// smallQualityInput is how many rows an input has at most for the log to say
// which cells each of them has. So few are often a mistake in reading them.
const smallQualityInput = 3

// logQualityInput says what is checked, which helps to see why a check fails.
// first holds the first rows, of rows.
func (r *Runner) logQualityInput(nodeID string, first *common.DataSet, rows int) {
	r.log(nodeID, models.LogLevelInfo, "Input: %d rows, %d columns: [%s]",
		rows, len(first.Columns), truncateList(first.Columns, 10))
	switch {
	case rows == 0 || len(first.Rows) == 0:
	case rows <= smallQualityInput:
		for i, row := range first.Rows {
			var cells []string
			for _, column := range first.Columns {
				if _, ok := row[column]; ok {
					cells = append(cells, column)
				}
			}
			r.log(nodeID, models.LogLevelInfo, "  Row %d keys: [%s]", i+1, truncateList(cells, 8))
		}
	default:
		var sample []string
		for i, column := range first.Columns {
			if i == 4 {
				sample = append(sample, "...")
				break
			}
			value := []rune(fmt.Sprintf("%v", first.Rows[0][column]))
			if len(value) > 40 {
				value = append(value[:40], []rune("...")...)
			}
			sample = append(sample, column+"="+string(value))
		}
		r.log(nodeID, models.LogLevelInfo, "  Sample row: {%s}", strings.Join(sample, ", "))
	}
}

// reportQuality logs what each check found. Its error is the failed checks
// that block.
func (r *Runner) reportQuality(nodeID string, checker *quality.Checker, columns []string) error {
	results := checker.Results()
	failed := 0
	for i, result := range results {
		check := result.Check
		if result.Passed {
			r.log(nodeID, models.LogLevelInfo, "Check %d/%d PASS: %s(%s)", i+1, len(results), check.Rule, check.Column)
			continue
		}
		failed++
		r.log(nodeID, models.LogLevelWarning, "Check %d/%d FAIL: %s(%s) [%s]: %s",
			i+1, len(results), check.Rule, check.Column, check.OnFailure, result.Message)
		if check.Rule != quality.RuleRowCount && !slices.Contains(columns, check.Column) {
			r.log(nodeID, models.LogLevelWarning, "  Column %q not found in data. Available columns: [%s]",
				check.Column, truncateList(columns, 15))
		}
	}
	r.log(nodeID, models.LogLevelInfo, "Quality summary: %d passed, %d failed out of %d checks on %d rows",
		len(results)-failed, failed, len(results), checker.Rows())

	blocking := quality.Blocking(results)
	if len(blocking) == 0 {
		return nil
	}
	var message strings.Builder
	fmt.Fprintf(&message, "quality check failed: %d/%d checks failed on %d rows", len(blocking), len(results), checker.Rows())
	for _, result := range blocking {
		fmt.Fprintf(&message, "\n  FAIL: %s(%s): %s", result.Check.Rule, result.Check.Column, result.Message)
	}
	return errors.New(message.String())
}

// keyMemoryError says how to raise the limit that a set of keys has reached.
func keyMemoryError(err error) error {
	if full, ok := errors.AsType[*common.TooManyKeysError](err); ok {
		return fmt.Errorf("%w (budget %s, BROKOLI_DATASET_MEMORY_BUDGET overrides it)", err, humanBytes(full.Limit))
	}
	return err
}
