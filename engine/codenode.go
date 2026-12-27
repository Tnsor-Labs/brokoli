package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundle"
	"github.com/Tnsor-Labs/brokoli/store"
)

// CodeNodeInput is what a script's wrapper reads from stdin: the few rows that
// are not worth a file.
type CodeNodeInput struct {
	Columns []string         `json:"columns"`
	Rows    []map[string]any `json:"rows"`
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
	// The wrapper prints them last, on a line of their own, and what the script
	// itself printed comes before.
	printed = bytes.TrimSpace(printed)
	printed = printed[bytes.LastIndexByte(printed, '\n')+1:]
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

// fileModeThreshold is the number of rows from which a script gets its input in
// a file.
const fileModeThreshold = 10000

// ExecuteCodeNode runs a script over the input and returns its output and what
// it printed on stderr.
func ExecuteCodeNode(script string, input *common.DataSet, nodeConfig map[string]any, runParams map[string]string, taskParams map[string]any, timeoutSec int) (*common.DataSet, string, error) {
	return ExecuteCodeNodeContext(context.Background(), script, input, nodeConfig, runParams, taskParams, timeoutSec)
}

// ExecuteCodeNodeContext is ExecuteCodeNode with caller-controlled cancellation.
// The context is combined with the node's own timeout so remote workers can
// terminate an in-flight code WorkOrder when its run is cancelled.
func ExecuteCodeNodeContext(parent context.Context, script string, input *common.DataSet, nodeConfig map[string]any, runParams map[string]string, taskParams map[string]any, timeoutSec int) (*common.DataSet, string, error) {
	return ExecuteCodeNodeProgress(parent, script, input, nodeConfig, runParams, taskParams, timeoutSec, nil)
}

// ExecuteCodeNodeProgress is ExecuteCodeNodeContext with the script's progress
// reports (ADR-029), which only the warm pool has.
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

	s := oneShotScript{source: script, config: nodeConfig, params: runParams, taskParams: taskParams, timeoutSec: timeoutSec}
	switch {
	case input == nil:
	case len(input.Rows) < fileModeThreshold:
		var err error
		if s.stdin, err = json.Marshal(CodeNodeInput{Columns: input.Columns, Rows: markedRows(input)}); err != nil {
			return nil, "", fmt.Errorf("marshal input: %w", err)
		}
	default:
		s.columns = input.Columns
		s.stage = func(dir *userCodeDir) (string, error) {
			path := dir.join("in.ndjson")
			return path, WriteNDJSON(path, input)
		}
	}
	res, err := s.run(parent)
	if err != nil {
		return nil, res.stderr, err
	}
	ds, err := res.dataset()
	return ds, res.stderr, err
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
