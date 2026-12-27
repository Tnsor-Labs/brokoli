package engine

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/proctree"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundle"
	"github.com/Tnsor-Labs/brokoli/store"
)

// CodeNodeInput is the JSON structure passed to the Python script via stdin (small datasets).
type CodeNodeInput struct {
	Columns []string          `json:"columns"`
	Rows    []map[string]any  `json:"rows"`
	Config  map[string]any    `json:"config"`
	Params  map[string]string `json:"params"`
}

// CodeNodeOutput is the JSON structure expected from the Python script on stdout.
type CodeNodeOutput struct {
	Columns []string         `json:"columns"`
	Rows    []common.DataRow `json:"rows"`
}

// parseCodeOutput reads the rows that a script's wrapper printed.
//
// UseNumber for the same reason the NDJSON reader uses it (#334): a plain
// decode turns every number into a float64, and a script returning an id of
// 1000000 would have it rendered downstream as "1e+06". Normalising here keeps
// a script's numbers the same shape as a database's.
func parseCodeOutput(printed []byte) (*common.DataSet, error) {
	var output CodeNodeOutput
	dec := json.NewDecoder(bytes.NewReader(printed))
	dec.UseNumber()
	if err := dec.Decode(&output); err != nil {
		return nil, fmt.Errorf("script output is not valid JSON: %w", err)
	}
	ds := &common.DataSet{Columns: output.Columns, Rows: output.Rows}
	if ds.Rows == nil {
		ds.Rows = []common.DataRow{}
	}
	for i, row := range ds.Rows {
		for k, v := range row {
			row[k] = common.NormalizeJSONNumbers(v)
		}
		if err := common.UnmarkBytes(row); err != nil {
			return nil, fmt.Errorf("script output, row %d: %w", i+1, err)
		}
	}
	return ds, nil
}

// Threshold: above this many rows, use file-based transfer instead of stdin/stdout.
const fileModeThreshold = 10000

// ExecuteCodeNode runs a Python script with the given input data.
// For datasets > 10K rows, uses CSV temp files instead of JSON stdin/stdout for 5-10x speed.
// Auto-detects pyarrow/pandas for even faster transfers.
func ExecuteCodeNode(script string, input *common.DataSet, nodeConfig map[string]any, runParams map[string]string, taskParams map[string]any, timeoutSec int) (*common.DataSet, string, error) {
	return ExecuteCodeNodeContext(context.Background(), script, input, nodeConfig, runParams, taskParams, timeoutSec)
}

// ExecuteCodeNodeContext is ExecuteCodeNode with caller-controlled cancellation.
// The context is combined with the node's own timeout so remote workers can
// terminate an in-flight code WorkOrder when its run is cancelled.
func ExecuteCodeNodeContext(parent context.Context, script string, input *common.DataSet, nodeConfig map[string]any, runParams map[string]string, taskParams map[string]any, timeoutSec int) (*common.DataSet, string, error) {
	return ExecuteCodeNodeProgress(parent, script, input, nodeConfig, runParams, taskParams, timeoutSec, nil)
}

// ExecuteCodeNodeProgress additionally consumes the script's typed
// progress reports (ADR-029; pool path only — the legacy transport
// emitted #PROGRESS: markers on stderr and always discarded them).
func ExecuteCodeNodeProgress(parent context.Context, script string, input *common.DataSet, nodeConfig map[string]any, runParams map[string]string, taskParams map[string]any, timeoutSec int, progress func(percent int, message string)) (*common.DataSet, string, error) {
	if script == "" {
		return nil, "", fmt.Errorf("code node requires a 'script' in config")
	}
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	if _, err := validateCodeRuntimeConstraint(nodeConfig); err != nil {
		return nil, "", err
	}
	if codeexec.PoolEnabled() {
		return executeCodeNodePooled(parent, script, nil, input, nodeConfig, runParams, taskParams, timeoutSec, progress)
	}

	// Contract v2 (ADR-029): the wrapper is the embedded, versioned
	// pywrapper library materialized to disk; the user script travels as
	// its own file (BROKED_SCRIPT) and is exec'd in the wrapper's
	// globals — no more %-interpolation, and tracebacks carry the user
	// script's own line numbers.
	dir, err := newUserCodeDir(parent, "brokoli-code-")
	if err != nil {
		return nil, "", err
	}
	defer dir.remove()
	wrapperFile, err := dir.wrapper()
	if err != nil {
		return nil, "", fmt.Errorf("materialize code wrapper: %w", err)
	}
	scriptFile := dir.join("script.py")
	if err := os.WriteFile(scriptFile, []byte(script), 0o600); err != nil {
		return nil, "", fmt.Errorf("write script file: %w", err)
	}

	// Decide transfer mode: file-based for large datasets, stdin/stdout for small
	// NDJSON is preferred over CSV — faster for pyarrow and preserves JSON types (no string coercion).
	useFileMode := input != nil && len(input.Rows) >= fileModeThreshold
	transferMode := TransferJSON // default: small datasets via stdin
	var inputCSV, outputCSV string
	var inputNDJSON, outputNDJSON string

	if useFileMode {
		// Try NDJSON first (faster, type-preserving)
		inputNDJSON = dir.join("in.ndjson")
		outputNDJSON = dir.join("out.ndjson")

		if err := WriteNDJSON(inputNDJSON, input); err != nil {
			// Fall back to CSV
			os.Remove(inputNDJSON)
			inputNDJSON = ""
			outputNDJSON = ""

			inputCSV = dir.join("in.csv")
			outputCSV = dir.join("out.csv")

			if err := writeCSVFile(input, inputCSV); err != nil {
				// Fall back to JSON stdin mode
				useFileMode = false
			} else {
				transferMode = TransferCSV
			}
		} else {
			transferMode = TransferNDJSON
		}
	}

	// Prepare JSON input for small datasets
	var inputJSON []byte
	if !useFileMode {
		if input != nil {
			inp := CodeNodeInput{
				Columns: input.Columns,
				Rows:    markedRows(input),
				Config:  nodeConfig,
				Params:  runParams,
			}
			var err error
			inputJSON, err = json.Marshal(inp)
			if err != nil {
				return nil, "", fmt.Errorf("marshal input: %w", err)
			}
		} else {
			inputJSON = []byte("{}")
		}
	}

	// Config and params via env (always small, fast)
	configJSON, _ := json.Marshal(nodeConfig)
	paramsJSON, _ := json.Marshal(runParams)
	// ADR-032 declared parameters travel in their own binding, never
	// merged into params (models.Pipeline.Parameters is documented as
	// "never silently merged" with the legacy string params).
	taskParamsJSON := marshalTaskParams(taskParams)

	// Python path: custom or default
	pythonPath := "python3"
	if pp, ok := nodeConfig["python_path"].(string); ok && pp != "" {
		pythonPath = pp
	}

	// Execute
	ctx, cancel := context.WithTimeout(parent, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	limits := codeexec.Resolve(nodeConfig)

	cmd := exec.CommandContext(ctx, pythonPath, wrapperFile)
	// codeexec.WorkerEnv(), not os.Environ(): a code node runs
	// pipeline-author code, and the server's own environment holds its
	// database URL, signing secret and encryption key. The pooled
	// executor (pkg/codeexec/worker.go) has always filtered; this path
	// and the streamed one did not, so which of two interchangeable
	// executors happened to run a script decided whether that script
	// could read the deployment's secrets.
	//
	// BROKOLI_CODE_PASS_ENV opts names back in, the same knob the
	// pooled path already documents.
	cmd.Env = append(codeexec.WorkerEnv(),
		"BROKED_SCRIPT="+scriptFile,
		"BROKED_CONFIG="+string(configJSON),
		"BROKED_PARAMS="+string(paramsJSON),
		"BROKED_TASK_PARAMS="+string(taskParamsJSON),
	)
	cmd.Env = append(cmd.Env, limits.Env()...)
	if useFileMode && transferMode == TransferNDJSON {
		cmd.Env = append(cmd.Env,
			"BROKED_INPUT_NDJSON="+inputNDJSON,
			"BROKED_OUTPUT_NDJSON="+outputNDJSON,
		)
		cmd.Stdin = bytes.NewReader([]byte(""))
	} else if useFileMode {
		cmd.Env = append(cmd.Env,
			"BROKED_INPUT_CSV="+inputCSV,
			"BROKED_OUTPUT_CSV="+outputCSV,
		)
		cmd.Stdin = bytes.NewReader([]byte(""))
	} else {
		cmd.Stdin = bytes.NewReader(inputJSON)
	}

	if err := dir.handOver(); err != nil {
		return nil, "", err
	}
	dir.prepare(cmd)
	stdout, stderrStr, err := runScript(ctx, cmd, limits, timeoutSec)
	if err != nil {
		return nil, stderrStr, err
	}

	// Read output: try NDJSON first (fastest), then CSV, then JSON stdout
	// Through claim: the folder is the script's by now (see userCodeDir).
	if useFileMode && transferMode == TransferNDJSON {
		if _, statErr := os.Lstat(outputNDJSON); statErr == nil {
			path, claimErr := dir.claim(filepath.Base(outputNDJSON))
			if claimErr != nil {
				return nil, stderrStr, fmt.Errorf("read code output: %w", claimErr)
			}
			defer os.Remove(path)
			ds, readErr := ReadNDJSON(path)
			if readErr == nil {
				return ds, stderrStr, nil
			}
		}
	}
	if useFileMode && (transferMode == TransferCSV || transferMode == TransferNDJSON) {
		if outputCSV != "" {
			if _, statErr := os.Lstat(outputCSV); statErr == nil {
				path, claimErr := dir.claim(filepath.Base(outputCSV))
				if claimErr != nil {
					return nil, stderrStr, fmt.Errorf("read code output: %w", claimErr)
				}
				defer os.Remove(path)
				ds, readErr := readCSVFile(path)
				if readErr == nil {
					return ds, stderrStr, nil
				}
			}
		}
	}

	ds, err := parseCodeOutput(stdout)
	if err != nil {
		return nil, stderrStr, fmt.Errorf("%w\nstdout: %s", err, stdout)
	}
	return ds, stderrStr, nil
}

// runScript runs the interpreter of a script that has a process of its own, and
// returns what it printed. ctx carries the script's timeout.
func runScript(ctx context.Context, cmd *exec.Cmd, limits codeexec.Limits, timeoutSec int) (stdout []byte, stderr string, err error) {
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	proctree.StopGently(cmd, childGrace)
	err = proctree.Run(cmd)

	var lines []string
	for line := range strings.Lines(errOut.String()) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#PROGRESS:") {
			lines = append(lines, line)
		}
	}
	stderr = strings.Join(lines, "\n")
	if err == nil {
		return out.Bytes(), stderr, nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, stderr, fmt.Errorf("script timed out after %ds", timeoutSec)
	}
	if ctx.Err() == nil {
		if breach := limitBreachError(err, stderr, limits); breach != nil {
			return nil, stderr, breach
		}
	}
	return nil, stderr, fmt.Errorf("script failed: %w\nstderr: %s", err, stderr)
}

// ExecuteTaskBundleNodeProgress executes a materialized task bundle
// (ADR-031) with the same progress contract as ExecuteCodeNodeProgress.
// v1 mounts python bundles through the warm pool; the legacy spawned
// path cannot scope a worker's imports to a bundle (no resident
// interpreter to fence), so a store-less or pool-less host refuses here
// rather than silently degrading from bundle semantics.
func ExecuteTaskBundleNodeProgress(parent context.Context, bundle codeBundleSpec, input *common.DataSet, nodeConfig map[string]any, runParams map[string]string, taskParams map[string]any, timeoutSec int, progress func(int, string)) (*common.DataSet, string, error) {
	if bundle.digest == "" || bundle.dir == "" || bundle.entry == "" {
		return nil, "", fmt.Errorf("code node requires a task bundle to execute")
	}
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	if _, err := validateCodeRuntimeConstraint(nodeConfig); err != nil {
		return nil, "", err
	}
	if !codeexec.PoolEnabled() {
		return nil, "", fmt.Errorf("task bundle %s requires the code worker pool, which is disabled (BROKOLI_CODE_POOL=0)", bundle.digest)
	}
	return executeCodeNodePooled(parent, "", &bundle, input, nodeConfig, runParams, taskParams, timeoutSec, progress)
}

// taskBundleReference parses a code node's 'task_bundle' config object
// into the digest it names. ok=false means the node has no task_bundle
// (it is a bare-script node); any other malformation is an error. Format
// is re-verified here, not just at validation, so a bundle field served
// from a stale persisted pipeline cannot slip through a run-time path.
func taskBundleReference(config map[string]any) (digest string, ok bool, err error) {
	raw, present := config["task_bundle"]
	if !present {
		return "", false, nil
	}
	m, isMap := raw.(map[string]any)
	if !isMap {
		return "", false, fmt.Errorf("code node 'task_bundle' must be an object with digest and format")
	}
	digest, _ = m["digest"].(string)
	if !taskbundle.IsDigest(digest) {
		return "", false, fmt.Errorf("code node 'task_bundle.digest' must be a content address of the form \"sha256:<64 hex chars>\"")
	}
	if format, _ := m["format"].(string); format != taskbundle.Format {
		return "", false, fmt.Errorf("code node 'task_bundle.format' is unsupported: %q", format)
	}
	return digest, true, nil
}

// materializeTaskBundle fetches a task bundle from the org-scoped store,
// re-verifies that the stored bytes hash to the referenced digest, and
// safely extracts them to a fresh temp dir. The returned dir is owned by
// the caller and must be removed when execution is done (the only
// caller, runCode, defers RemoveAll on it). Every failure mode here is
// "refuse to run": a stored archive that no longer hashes to its digest,
// a manifest that cannot validate, or a file list that does not match
// the archive is a broken delivery, not something to discover at line
// one of a user script.
func (r *Runner) materializeTaskBundle(digest string) (*codeBundleSpec, error) {
	if r.store == nil {
		return nil, fmt.Errorf("task bundle %s: this server has no task bundle store", digest)
	}
	sb, ok := r.store.(store.TaskBundleStore)
	if !ok {
		return nil, fmt.Errorf("task bundle %s: this server has no task bundle store", digest)
	}
	archive, err := sb.GetTaskBundle(r.orgID, digest)
	if err != nil {
		if errors.Is(err, store.ErrTaskBundleNotFound) {
			return nil, fmt.Errorf("task bundle %s is not stored for this org: upload the bundle before running a pipeline that references it", digest)
		}
		return nil, fmt.Errorf("task bundle %s: %w", digest, err)
	}
	if taskbundle.DigestOf(archive) != digest {
		return nil, fmt.Errorf("stored task bundle does not match its digest %s: refusing to execute", digest)
	}
	dir, err := os.MkdirTemp("", "brokoli-bundle-")
	if err != nil {
		return nil, err
	}
	m, err := taskbundle.Extract(archive, dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("task bundle %s: %w", digest, err)
	}
	// Extract already ran manifest validation, which pinned format and the
	// python language; the entry and file list travel from the same
	// manifest the digest bound at upload.
	return &codeBundleSpec{digest: digest, dir: dir, entry: m.Entry, files: m.Files}, nil
}

// writeCSVFile writes a DataSet to a CSV temp file.
func writeCSVFile(ds *common.DataSet, path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()

	w := csv.NewWriter(f)
	defer w.Flush()

	// Header
	if err := w.Write(ds.Columns); err != nil {
		return err
	}

	// Rows
	for _, row := range ds.Rows {
		record := make([]string, len(ds.Columns))
		for i, col := range ds.Columns {
			if v, ok := row[col]; ok && v != nil {
				record[i] = fmt.Sprintf("%v", v)
			}
		}
		if err := w.Write(record); err != nil {
			return err
		}
	}

	return w.Error()
}

// readCSVFile reads a CSV file back into a DataSet.
func readCSVFile(path string) (*common.DataSet, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	r := csv.NewReader(f)

	// Read header
	columns, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("read header: %w", err)
	}

	// Read all rows
	var rows []common.DataRow
	for {
		record, err := r.Read()
		if err != nil {
			break
		}
		row := make(common.DataRow, len(columns))
		for i, col := range columns {
			if i < len(record) {
				row[col] = record[i]
			}
		}
		rows = append(rows, row)
	}

	return &common.DataSet{
		Columns: columns,
		Rows:    rows,
	}, nil
}

// marshalTaskParams renders the run's resolved ADR-032 declared
// parameters for BROKED_TASK_PARAMS.
//
// Always valid JSON, "{}" when there are none, so the wrapper's decode
// never has to distinguish "absent" from "empty" -- a pipeline that
// declares no parameters and one whose parameters all defaulted look the
// same to a script, which is correct: both mean "nothing was supplied".
func marshalTaskParams(taskParams map[string]any) []byte {
	if len(taskParams) == 0 {
		return []byte("{}")
	}
	b, err := json.Marshal(taskParams)
	if err != nil {
		// Resolved parameters were validated against their declaration
		// before the run started, so this is unreachable; falling back to
		// empty is still better than shipping a broken env var that would
		// fail the wrapper's json.loads for every node in the run.
		return []byte("{}")
	}
	return b
}
