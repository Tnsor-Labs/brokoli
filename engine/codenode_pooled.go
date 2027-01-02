package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// The pool-backed launchers (ADR-029). Same inputs, same outputs, same
// error text families as the legacy spawn path — different lifecycle:
// a warm worker from pkg/codeexec's pool runs the exec, so interpreter
// boot and library imports are paid once per worker, not per node run.
//
// A task bundle (ADR-031) rides the same pool: the engine materializes
// it to a temp dir, and codeBundleSpec carries the mount. The pooled
// executor fills the Request's TaskBundle* fields, which join the pool
// sub-key by digest and scope the worker's imports to the bundle + stdlib.

// codeBundleSpec is an already-materialized, already-validated task bundle
// handed to the pooled executor. dir is owned by the caller and removed by
// the caller; the executor only reads it.
type codeBundleSpec struct {
	digest string   // the IR's task_bundle.digest (pool sub-key + audit)
	dir    string   // extracted bundle root
	entry  string   // entry module, relative to dir
	files  []string // authoritative manifest file list
}

// scriptErrorToEngineError maps a pool execution failure onto the same
// error shapes the legacy path produces, so callers and tests see one
// contract regardless of lifecycle.
func scriptErrorToEngineError(err error, language string, limits codeexec.Limits, stderr string) error {
	if scriptErr, ok := errors.AsType[*codeexec.ErrScript](err); ok {
		switch scriptErr.Kind {
		case codeexec.ErrKindResourceLimit:
			if limits.MemoryMB > 0 {
				mechanism := "address space"
				if language == "typescript" {
					mechanism = "V8 old-space heap"
				}
				return fmt.Errorf(
					"script exceeded the memory limit (%d MiB, enforced as %s): "+
						"raise max_memory_mb on the node or the server default, or stream with emit() "+
						"instead of materializing the dataset\nstderr: %s",
					limits.MemoryMB, mechanism, stderr)
			}
			return fmt.Errorf("script exceeded a resource limit: %s\nstderr: %s", scriptErr.Message, stderr)
		default:
			detail := scriptErr.Message
			if scriptErr.Traceback != "" {
				detail = scriptErr.Traceback
			}
			return fmt.Errorf("script failed: %s\nstderr: %s", scriptErr.Message, strings.TrimSpace(detail+"\n"+stderr))
		}
	}
	if strings.Contains(err.Error(), "timed out") || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	// A worker that died mid-execution with ceilings configured was most
	// often killed BY one of them: RLIMIT_CPU's hard limit is SIGKILL,
	// and a C-level allocator giving up under RLIMIT_AS exits without a
	// Python traceback. The unframed detail died with the process, so
	// name the plausible ceilings rather than reporting a bare EOF.
	if workerDied, ok := errors.AsType[*codeexec.ErrWorkerDied](err); ok {
		var hints []string
		if limits.CPUSeconds > 0 {
			hints = append(hints, fmt.Sprintf("the CPU limit (%d s)", limits.CPUSeconds))
		}
		if limits.MemoryMB > 0 {
			hints = append(hints, fmt.Sprintf("the memory limit (%d MiB)", limits.MemoryMB))
		}
		if len(hints) > 0 {
			detail := strings.TrimSpace(strings.Join([]string{stderr, workerDied.Stderr}, "\n"))
			return fmt.Errorf("script was killed, most likely by %s\nstderr: %s", strings.Join(hints, " or "), detail)
		}
	}
	return fmt.Errorf("script failed: %w\nstderr: %s", err, stderr)
}

func executeCodeNodePooled(parent context.Context, script string, bundle *codeBundleSpec, input *common.DataSet, nodeConfig map[string]any, runParams map[string]string, taskParams map[string]any, timeoutSec int, progress func(int, string)) (*common.DataSet, string, error) {
	limits := codeexec.Resolve(nodeConfig)
	language, interpreter, err := resolveCodeRuntime(nodeConfig)
	if err != nil {
		return nil, "", err
	}
	dir, err := newUserCodeDir(parent, "brokoli-code-")
	if err != nil {
		return nil, "", err
	}
	defer dir.remove()
	outputPath := dir.join("out.ndjson")

	req := codeexec.Request{
		Language:     language,
		Script:       script,
		Config:       nodeConfig,
		Params:       runParams,
		TaskParams:   taskParams,
		Timeout:      time.Duration(timeoutSec) * time.Second,
		Interpreter:  interpreter,
		Limits:       limits,
		OutputNDJSON: outputPath,
		OutputTable:  dir.join(scriptTableFile),
	}
	if bundle != nil {
		// A bundle is the script source: the same single-source contract
		// the legacy path keeps for script, expressed through the
		// TaskBundle* request fields (which suppress Script on the wire
		// and split the pool by digest).
		req.Script = ""
		req.BundleDigest = bundle.digest
		req.TaskBundleDir = bundle.dir
		req.TaskBundleEntry = bundle.entry
		req.TaskBundleFiles = bundle.files
	}

	// Same threshold, same staging as the legacy path: large inputs go
	// by file reference, small ones ride the exec frame inline.
	if input != nil && len(input.Rows) >= fileModeThreshold {
		inputPath := dir.join("in.ndjson")
		if err := WriteNDJSON(inputPath, input); err != nil {
			return nil, "", fmt.Errorf("stage code input: %w", err)
		}
		req.InputNDJSON = inputPath
		req.InputColumns = input.Columns
	} else if input != nil {
		if req.InlineRows, err = rowsJSON(input); err != nil {
			return nil, "", fmt.Errorf("stage code input: %w", err)
		}
		req.InputColumns = input.Columns
	}

	if err := handOverCodeFiles(dir, bundle); err != nil {
		return nil, "", err
	}

	printed := newScriptPrinted(parent)
	req.LogHandler = func(level, message string) { printed.keep(models.LogLevel(level), message) }
	req.ProgressHandler = progress

	res, err := codeexec.GlobalPool().Exec(parent, req)
	stderrStr := printed.String()
	if err != nil {
		return nil, stderrStr, scriptErrorToEngineError(err, language, limits, stderrStr)
	}

	if res.Table {
		claimed, claimErr := dir.claim(scriptTableFile)
		if claimErr != nil {
			return nil, stderrStr, fmt.Errorf("read code output: %w", claimErr)
		}
		ds, readErr := (&codeStreamResult{outputPath: claimed, table: true}).dataset()
		return ds, stderrStr, readErr
	}
	if res.Path != "" {
		claimed, claimErr := dir.claim("out.ndjson")
		if claimErr != nil {
			return nil, stderrStr, fmt.Errorf("read code output: %w", claimErr)
		}
		defer os.Remove(claimed)
		ds, readErr := ReadNDJSON(claimed)
		if readErr != nil {
			return nil, stderrStr, fmt.Errorf("read code output: %w", readErr)
		}
		if len(res.Columns) > 0 {
			// The declared column order travels in the result frame now
			// (the sidecar file's successor).
			ds.Columns = res.Columns
		}
		return ds, stderrStr, nil
	}
	ds := &common.DataSet{Columns: res.Columns, Rows: make([]common.DataRow, len(res.Rows))}
	if ds.Columns == nil {
		ds.Columns = []string{}
	}
	for i, row := range res.Rows {
		if err := common.UnmarkBytes(row); err != nil {
			return nil, stderrStr, fmt.Errorf("read code output, row %d: %w", i+1, err)
		}
		ds.Rows[i] = row
	}
	return ds, stderrStr, nil
}

func executeCodeNodeStreamedPooled(parent context.Context, script string, bundle *codeBundleSpec, input codeInput, nodeConfig map[string]any, runParams map[string]string, taskParams map[string]any, timeoutSec int, progress func(int, string)) (*codeStreamResult, error) {
	limits := codeexec.Resolve(nodeConfig)
	language, interpreter, err := resolveCodeRuntime(nodeConfig)
	if err != nil {
		return nil, err
	}
	dir, err := newUserCodeDir(parent, "brokoli-code-")
	if err != nil {
		return nil, err
	}
	defer dir.remove()
	outputPath := dir.join("out.ndjson")
	if err := input.moveInto(dir); err != nil {
		return nil, err
	}

	req := codeexec.Request{
		Language:     language,
		Script:       script,
		Config:       nodeConfig,
		Params:       runParams,
		TaskParams:   taskParams,
		Timeout:      time.Duration(timeoutSec) * time.Second,
		Interpreter:  interpreter,
		Limits:       limits,
		InputAs:      input.as,
		InputColumns: input.columns,
		OutputNDJSON: outputPath,
		OutputTable:  dir.join(scriptTableFile),
	}
	if input.arrow {
		req.InputArrow = input.path
	} else {
		req.InputNDJSON = input.path
	}
	if bundle != nil {
		req.Script = ""
		req.BundleDigest = bundle.digest
		req.TaskBundleDir = bundle.dir
		req.TaskBundleEntry = bundle.entry
		req.TaskBundleFiles = bundle.files
	}
	if err := handOverCodeFiles(dir, bundle); err != nil {
		return nil, err
	}
	printed := newScriptPrinted(parent)
	req.LogHandler = func(level, message string) { printed.keep(models.LogLevel(level), message) }
	req.ProgressHandler = progress

	res, err := codeexec.GlobalPool().Exec(parent, req)
	stderrStr := printed.String()
	if err != nil {
		return nil, scriptErrorToEngineError(err, language, limits, stderrStr)
	}
	out := &codeStreamResult{stderr: stderrStr}
	if res.Path != "" {
		// Out of the folder before it is removed; the caller removes it.
		claimed, claimErr := dir.claim(filepath.Base(req.OutputPath(res.Table)))
		if claimErr != nil {
			return nil, fmt.Errorf("read code output: %w", claimErr)
		}
		out.outputPath = claimed
		out.table = res.Table
		out.columns = res.Columns
		return out, nil
	}
	// Inline (zero-emit) result: hand the caller the same JSON shape the
	// legacy stdout fallback produced.
	payload, marshalErr := json.Marshal(map[string]any{
		"columns": res.Columns, "rows": res.Rows,
	})
	if marshalErr != nil {
		return nil, marshalErr
	}
	out.stdout = payload
	return out, nil
}

// handOverCodeFiles gives the execution's folder, and the bundle it runs,
// to the user the code runs as.
func handOverCodeFiles(dir *userCodeDir, bundle *codeBundleSpec) error {
	if bundle != nil {
		if err := dir.id.Own(bundle.dir); err != nil {
			return err
		}
	}
	return dir.handOver()
}
