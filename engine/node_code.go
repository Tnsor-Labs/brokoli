package engine

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

func (r *Runner) runCode(ctx context.Context, node models.Node, input *common.DataSet) (*common.DataSet, error) {
	// A code node's script source is exactly one of: a bare 'script'
	// string, or a 'task_bundle' reference (ADR-031). Validation has
	// already refused the "both" and "neither" shapes at deploy time;
	// this re-parses because validation is not the arbiter of a node
	// that reached run time through a version-gated path.
	var script string
	var bundle *codeBundleSpec
	digest, isBundle, tbErr := taskBundleReference(node.Config)
	if tbErr != nil {
		return nil, tbErr
	}
	if isBundle {
		b, err := r.materializeTaskBundle(digest)
		if err != nil {
			return nil, err
		}
		bundle = b
		defer os.RemoveAll(bundle.dir)
	} else {
		script, _ = node.Config["script"].(string)
		if script == "" {
			return nil, fmt.Errorf("code node requires 'script' in config")
		}
	}

	timeoutSec := configTimeout(node, 30)

	// Remove the script source from config before passing to the script
	// (avoid circular ref).
	configForScript := make(map[string]any)
	for k, v := range node.Config {
		if k != "script" && k != "task_bundle" {
			configForScript[k] = v
		}
	}

	// Get run params
	var runParams map[string]string
	if r.varCtx != nil {
		runParams = r.varCtx.Params
	}

	// ADR-029 P0 audit line: which wrapper contract and which ceilings
	// this execution ran under, durable with the run.
	language, languageErr := codeLanguage(configForScript)
	if languageErr != nil {
		return nil, languageErr
	}
	r.log(node.ID, models.LogLevelInfo, "code exec: language=%s wrapper v%d, %s",
		language, codeWrapperVersion(language), codeexec.Resolve(configForScript))

	budget := &logBudget{remaining: maxOutputLogLines}
	defer r.logDroppedLines(node.ID, budget)
	ctx = r.withScriptLog(ctx, node.ID, language, budget)
	result, _, err := func() (*common.DataSet, string, error) {
		if bundle != nil {
			return ExecuteTaskBundleNodeProgress(ctx, *bundle, input, configForScript, runParams, r.parameters, timeoutSec,
				func(percent int, message string) {
					r.log(node.ID, models.LogLevelInfo, "progress %d%%: %s", percent, message)
				})
		}
		return ExecuteCodeNodeProgress(ctx, script, input, configForScript, runParams, r.parameters, timeoutSec,
			func(percent int, message string) {
				r.log(node.ID, models.LogLevelInfo, "progress %d%%: %s", percent, message)
			})
	}()
	if err != nil {
		return nil, err
	}

	inRows := 0
	inCols := ""
	if input != nil {
		inRows = len(input.Rows)
		inCols = truncateList(input.Columns, 6)
	}
	outRows := 0
	outCols := ""
	if result != nil {
		outRows = len(result.Rows)
		outCols = truncateList(result.Columns, 6)
	}
	r.log(node.ID, models.LogLevelInfo, "Python: %d rows in [%s] → %d rows out [%s]", inRows, inCols, outRows, outCols)
	return result, nil
}

func truncateList(items []string, max int) string {
	if len(items) == 0 {
		return "(empty)"
	}
	var result strings.Builder
	for i, item := range items {
		if i >= max {
			fmt.Fprintf(&result, ", ...+%d more", len(items)-max)
			break
		}
		if i > 0 {
			result.WriteString(", ")
		}
		result.WriteString(item)
	}
	return result.String()
}

// configTimeout is the node's own time limit in seconds, or fallback.
func configTimeout(node models.Node, fallback int) int {
	if t, ok := node.Config["timeout"].(float64); ok && t > 0 {
		return int(t)
	}
	return fallback
}
