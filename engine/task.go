package engine

// 'task' IR node execution (ADR-033 rollout, issue #439 step 5). Phase 2b
// shipped local (in-process) execution only. Phase 2c adds remote
// dispatch: a task node whose Runner has both an execution-attempt store
// and an instance job queue wired (the same condition code-node dynamic
// expansion already uses) dispatches through the existing instance job
// queue instead of running in-process — one job per node, not a fan-out,
// since a task node has no expansion semantics.
//
// taskStep.execute is the shared core both paths call: given a resolved
// task_bundle digest, an org, and run parameters, fetch+extract the
// bundle, select a payload whose runtime class this build has a
// reference adapter for (phase 4a added the second one, node, alongside
// python), and run it through pkg/taskharness. Runner.runTask supplies these from its own
// fields for local execution; ExecuteTaskWorkOrderContext supplies them
// from an extensions.InstanceWorkOrder for remote execution — "how do I
// actually run a task bundle" is answered once, not once per transport,
// the same discipline ExecuteInstanceWorkOrderResolving's own doc comment
// states for code/source_api.
//
// Trusted isolation profile only, per this ADR's own OSS scoping
// decision.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
	"github.com/Tnsor-Labs/brokoli/pkg/proctree"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/pkg/taskharness"
	"github.com/Tnsor-Labs/brokoli/pkg/taskharness/jvmharness"
	"github.com/Tnsor-Labs/brokoli/pkg/taskharness/nodeharness"
	"github.com/Tnsor-Labs/brokoli/pkg/taskharness/pyharness"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
	"github.com/Tnsor-Labs/brokoli/pkg/taskruntime"
	"github.com/Tnsor-Labs/brokoli/store"
)

// ErrTaskInputContractViolation reports rows reaching a task node that
// its own declared input port refuses. Distinct from
// ErrTaskOutputContractViolation because the two name different faults:
// an output violation is the task's own code getting its contract
// wrong, while an input violation means an UPSTREAM node produced
// something this task never agreed to accept -- the task itself is
// blameless, and pointing at it would send an author to the wrong file.
var ErrTaskInputContractViolation = errors.New("task input violates its declared contract")

// ErrTaskOutputContractViolation reports a task node whose returned value
// does not conform to its own declared output port type (ADR-032 section
// 10, ADR-033 rollout phase 3b). This is the engine's own post-hoc check
// on a harness that already claimed "completed" -- independent of
// pkg/taskharness's wire-level failure taxonomy (FailureContractViolation
// there covers a harness's OWN self-reported failures; this sentinel
// covers a claim the engine itself caught being wrong). Mirrors
// ErrParameterResolution's wrapping pattern.
var ErrTaskOutputContractViolation = errors.New("task output violates its declared contract")

// taskBundleV2Reference parses a task node's 'task_bundle' config object
// into the digest it names. Unlike a code node (where task_bundle is one
// of two mutually exclusive script sources), a 'task' node has no
// bare-script form -- task_bundle is mandatory. Format is re-verified
// here, not just at validation, matching taskBundleReference's own
// reasoning in engine/codenode.go: a run-time path is not gated by
// validation for a pipeline that reached run time some other way.
func taskBundleV2Reference(config map[string]any) (digest string, err error) {
	raw, present := config["task_bundle"]
	if !present {
		return "", fmt.Errorf("task node requires 'task_bundle' in config")
	}
	m, isMap := raw.(map[string]any)
	if !isMap {
		return "", fmt.Errorf("task node 'task_bundle' must be an object with digest and format")
	}
	digest, _ = m["digest"].(string)
	if !taskbundlev2.IsDigest(digest) {
		return "", fmt.Errorf("task node 'task_bundle.digest' must be a content address of the form \"sha256:<64 hex chars>\"")
	}
	if format, _ := m["format"].(string); format != taskbundlev2.Format {
		return "", fmt.Errorf("task node 'task_bundle.format' is unsupported: %q", format)
	}
	return digest, nil
}

// materializeTaskBundleV2 fetches a task-bundle/v2 archive from the
// org-scoped store and safely extracts it to a fresh temp dir, verifying
// every declared file's size and digest along the way (Extract does
// this). The returned dir is owned by the caller and must be removed
// when execution is done. A free function, not a Runner method: the
// remote executor (ExecuteTaskWorkOrderContext) has a store but no
// Runner.
func materializeTaskBundleV2(s store.Store, orgID, digest string) (*taskbundlev2.Manifest, string, error) {
	if s == nil {
		return nil, "", fmt.Errorf("task bundle %s: this server has no task bundle store", digest)
	}
	sb, ok := s.(store.TaskBundleV2Store)
	if !ok {
		return nil, "", fmt.Errorf("task bundle %s: this server has no task bundle store", digest)
	}
	archive, err := sb.GetTaskBundleV2(orgID, digest)
	if err != nil {
		if errors.Is(err, store.ErrTaskBundleV2NotFound) {
			return nil, "", fmt.Errorf("task bundle %s is not stored for this org: upload the bundle before running a pipeline that references it", digest)
		}
		return nil, "", fmt.Errorf("task bundle %s: %w", digest, err)
	}
	dir, err := os.MkdirTemp("", "brokoli-taskbundlev2-")
	if err != nil {
		return nil, "", err
	}
	m, err := taskbundlev2.Extract(archive, dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, "", fmt.Errorf("task bundle %s: %w", digest, err)
	}
	return m, dir, nil
}

// executionProfile names the one resource/isolation policy this rollout
// phase applies to every task attempt -- "trusted@1": the trusted
// isolation profile (ADR-033 section 12), revision 1 of its concrete
// resource baseline (pkg/codeexec.Resolve's limits, reused as-is per
// taskStep.execute). Pinned into every resolved execution record; a
// future revision or profile bumps this string, the same "name@revision"
// convention ADR-033 section 4's own examples use ("standard@7").
const executionProfile = "trusted@1"

// resolveExecutionRecord returns the payload a task attempt must run and
// the execution record pinning that choice (ADR-033 section 4): the
// first attempt for (runID, nodeID) resolves fresh and pins the result;
// every later attempt (a retry, or a redelivery of the same remote job)
// fetches that same pin and reuses it verbatim rather than re-resolving
// -- so a worker-fleet change between attempts can never silently swap
// out what an already-running attempt lineage executes. Degrades to
// fresh resolution every time (the pre-phase-2d behavior) on a store
// that has not adopted the optional ResolvedExecutionRecordStore
// capability yet.
//
// key is what the record is kept under, see executionRecordKey. The record of
// a non_idempotent payload is returned and not pinned: pinning it is what
// starts the task (claimOnlyStart), and finding it pinned means it was.
func resolveExecutionRecord(s store.Store, runID, key, digest string, manifest *taskbundlev2.Manifest) (*taskbundlev2.Payload, *taskruntime.ResolvedExecutionRecord, error) {
	rs, ok := s.(store.ResolvedExecutionRecordStore)
	if !ok {
		announceFallbackOnce(fmt.Sprintf("resolved-execution-record:%T", s),
			"task nodes: store %T cannot pin a resolved execution record, so each attempt selects its payload afresh and a retry may run a different payload than the attempt it replaces", s)
		payload, err := taskbundlev2.SelectPayload(manifest, checkRunsHere)
		if err != nil {
			return nil, nil, fmt.Errorf("task bundle %s: %w", digest, err)
		}
		return payload, nil, nil
	}

	pinned, err := rs.GetResolvedExecutionRecord(runID, key)
	if err == nil {
		payload, found := taskbundlev2.FindPayload(manifest, pinned.PayloadID)
		if !found {
			// Cannot happen for a content-addressed, immutable bundle (the
			// same digest always yields the same manifest) short of a
			// genuine bug -- named loudly rather than silently falling
			// back to a fresh selection, which would be exactly the
			// determinism violation this phase exists to prevent.
			return nil, nil, fmt.Errorf("task bundle %s: resolved execution record pins payload %q, which is not in this bundle's manifest", digest, pinned.PayloadID)
		}
		if payload.Effects == taskbundlev2.EffectNonIdempotent {
			return nil, nil, fmt.Errorf("task bundle %s: %w", digest, errTaskAlreadyStarted)
		}
		if !taskbundlev2.PlatformMatches(payload.OS, payload.Arch) {
			return nil, nil, fmt.Errorf(
				"task bundle %s: platform: pinned payload %q (os=%s arch=%s) is not available on this host (%s/%s) -- retries reuse the resolved execution record rather than silently re-resolving to a different payload; an operator-approved re-resolution is required (not yet built)",
				digest, payload.ID, payload.OS, payload.Arch, runtime.GOOS, runtime.GOARCH,
			)
		}
		if err := checkRunsHere(payload); err != nil {
			return nil, nil, fmt.Errorf("task bundle %s: payload %q, which an earlier attempt of this step ran, does not run here: %w", digest, payload.ID, err)
		}
		return payload, pinned, nil
	}
	if !errors.Is(err, store.ErrResolvedExecutionRecordNotFound) {
		return nil, nil, fmt.Errorf("task bundle %s: read resolved execution record: %w", digest, err)
	}

	payload, err := taskbundlev2.SelectPayload(manifest, checkRunsHere)
	if err != nil {
		return nil, nil, fmt.Errorf("task bundle %s: %w", digest, err)
	}
	envDigest, err := computeExecutionEnvironmentDigest(payload, manifest)
	if err != nil {
		return nil, nil, fmt.Errorf("task bundle %s: compute execution environment digest: %w", digest, err)
	}
	record := &taskruntime.ResolvedExecutionRecord{
		RuntimeProtocol:            taskharness.Protocol,
		BundleDigest:               digest,
		PayloadID:                  payload.ID,
		PayloadDigest:              payload.PayloadDigest,
		ExecutionEnvironmentDigest: envDigest,
		InterfaceDigest:            manifest.InterfaceDigest,
		ExecutionProfile:           executionProfile,
	}
	if payload.Effects == taskbundlev2.EffectNonIdempotent {
		return payload, record, nil
	}
	if _, err := rs.PutResolvedExecutionRecord(runID, key, record); err != nil {
		if errors.Is(err, store.ErrResolvedExecutionRecordConflict) {
			return nil, nil, fmt.Errorf("task bundle %s: a different execution environment is already pinned for this run's node -- refusing to run (this should be impossible for one serialized attempt lineage; investigate a concurrency bug rather than retrying)", digest)
		}
		return nil, nil, fmt.Errorf("task bundle %s: pin resolved execution record: %w", digest, err)
	}
	return payload, record, nil
}

// computeExecutionEnvironmentDigest hashes together everything ADR-033
// section 4 rule 3 says an execution environment digest must cover that
// this phase can actually observe: the harness adapter identity, the
// resolved runtime's own reported version, the payload's dependency lock
// digest (already verified by pkg/taskbundlev2.Extract's own per-file
// digest check -- reused here, not rehashed), and the platform ABI.
// "Declared system libraries" is the one listed component with nothing
// to hash yet anywhere in this codebase -- a real, documented gap, not
// silently ignored.
//
// The adapter identity and runtime version are per runtime class, so a
// python payload and a node payload of the same bundle never collide on
// one environment digest -- exactly the distinction a pinned record
// exists to preserve across retries.
func computeExecutionEnvironmentDigest(payload *taskbundlev2.Payload, manifest *taskbundlev2.Manifest) (string, error) {
	rt, err := resolveTaskRuntime(payload)
	if err != nil {
		return "", err
	}
	depLockDigest := "none"
	if payload.DependencyLock != "" {
		for _, f := range manifest.Files {
			if f.Path == payload.DependencyLock {
				depLockDigest = f.SHA256
				break
			}
		}
	}
	sum := sha256.Sum256(fmt.Appendf(nil,
		"adapter=%s;adapter_version=%s;runtime=%s;runtime_version=%s;os=%s;arch=%s;dependency_lock_sha256=%s",
		rt.adapter, rt.adapterVersion, payload.Runtime, rt.fullVersion, runtime.GOOS, runtime.GOARCH, depLockDigest,
	))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// TaskRuntime is a runtime of this machine that a payload can run on.
type TaskRuntime struct {
	Path    string // of its executable
	Version string // the first line of what the executable reports

	fullVersion             string
	adapter, adapterVersion string
}

// resolveTaskRuntime finds the runtime that payload would run on here.
func resolveTaskRuntime(payload *taskbundlev2.Payload) (TaskRuntime, error) {
	var rt TaskRuntime
	switch payload.Runtime {
	case taskbundlev2.RuntimePython:
		rt.adapter, rt.adapterVersion = pyharness.Adapter, pyharness.AdapterVersion
		path, reason := plugins.ResolvePython("")
		if reason != "" {
			return rt, fmt.Errorf("resolve python interpreter: %s", reason)
		}
		rt.Path = path
	case taskbundlev2.RuntimeNode:
		rt.adapter, rt.adapterVersion = nodeharness.Adapter, nodeharness.AdapterVersion
		path, reason := plugins.ResolveNode("")
		if reason != "" {
			return rt, fmt.Errorf("resolve node runtime: %s", reason)
		}
		rt.Path = path
	case taskbundlev2.RuntimeJVM:
		rt.adapter, rt.adapterVersion = jvmharness.Adapter, jvmharness.AdapterVersion
		tc, err := jvmharness.Resolve()
		if err != nil {
			return rt, fmt.Errorf("resolve jvm runtime: %w", err)
		}
		rt.Path = tc.Java
	default:
		return rt, fmt.Errorf("runtime %q is not one this server can run (%s)", payload.Runtime, strings.Join(supportedTaskRuntimes, ", "))
	}
	var err error
	rt.fullVersion, err = runtimeVersionString(rt.Path)
	rt.Version, _, _ = strings.Cut(rt.fullVersion, "\n")
	return rt, err
}

// TaskCapabilities returns what this machine tells a job queue about the task
// bundles it can run: its platform, and the runtimes that it has. It starts
// each runtime once to ask for its version.
func TaskCapabilities() []string {
	versions := make(map[string]string, len(supportedTaskRuntimes))
	for _, class := range supportedTaskRuntimes {
		if rt, err := resolveTaskRuntime(&taskbundlev2.Payload{Runtime: class}); err == nil {
			versions[class] = rt.Version
		}
	}
	return taskruntime.Offered(runtime.GOOS, runtime.GOARCH, versions)
}

// checkRunsHere returns why this machine cannot run payload, or nil: its runtime
// is not installed, or has a version that the payload does not run on.
func checkRunsHere(payload *taskbundlev2.Payload) error {
	rt, err := resolveTaskRuntime(payload)
	if err != nil {
		return err
	}
	return payload.CheckVersion(rt.Version)
}

// runtimeVersionString runs "<binPath> --version" and returns its
// trimmed output (e.g. "Python 3.12.3", "v20.20.2") -- part of the
// execution environment digest's "exact runtime build" coverage. Both
// reference adapters' runtimes answer the same flag.
// versionKey identifies a binary by path and the stat fields that change
// when it is replaced, so the version probe below runs once per distinct
// binary rather than on every task attempt. See issue #1038.
type versionKey struct {
	path  string
	size  int64
	mtime int64
}

var (
	versionCacheMu sync.Mutex
	versionCache   = map[versionKey]string{}
)

func binaryVersionKey(binPath string) (versionKey, bool) {
	fi, err := os.Stat(binPath)
	if err != nil {
		return versionKey{}, false
	}
	return versionKey{path: binPath, size: fi.Size(), mtime: fi.ModTime().UnixNano()}, true
}

func runtimeVersionString(binPath string) (string, error) {
	key, keyed := binaryVersionKey(binPath)
	if keyed {
		versionCacheMu.Lock()
		cached, hit := versionCache[key]
		versionCacheMu.Unlock()
		if hit {
			return cached, nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, binPath, "--version").CombinedOutput() // #nosec G204 -- binPath is resolved via pkg/plugins' runtime resolution, not attacker input
	if err != nil {
		return "", fmt.Errorf("%s --version: %w", binPath, err)
	}
	version := strings.TrimSpace(string(out))
	if keyed {
		versionCacheMu.Lock()
		versionCache[key] = version
		versionCacheMu.Unlock()
	}
	return version, nil
}

// taskStep is a step that runs a task: on this server, or on a worker that has
// its work order.
type taskStep struct {
	db store.Store

	// The execution that a resolved payload is pinned to (ADR-033 section 4).
	// itemKey is that of an item of a mapped step, or "".
	orgID, runID, nodeID, itemKey string

	digest        string
	config        map[string]any
	nodeInterface map[string]any
	runParams     map[string]string
	typedParams   map[string]any
	inputs        map[string]*taskInput // by port
	timeoutSec    int
	handlers      taskharness.Handlers

	blobs   artifact.Store // as in taskAttempt
	outputs *nodeOutputs   // as in taskAttempt
}

// execute gets the bundle, resolves its payload or takes the one that the
// record of this execution names, and runs it as a taskAttempt.
func (t *taskStep) execute(ctx context.Context) (nodeExecutionResult, error) {
	none := nodeExecutionResult{}
	manifest, bundleDir, err := materializeTaskBundleV2(t.db, t.orgID, t.digest)
	if err != nil {
		return none, err
	}
	defer os.RemoveAll(bundleDir)

	recordKey := executionRecordKey(manifest, t.nodeID, t.itemKey)
	payload, record, err := resolveExecutionRecord(t.db, t.runID, recordKey, t.digest, manifest)
	if err != nil {
		return none, err
	}

	attempt := &taskAttempt{
		digest:    t.digest,
		manifest:  manifest,
		payload:   payload,
		bundleDir: bundleDir,

		config:        t.config,
		nodeInterface: t.nodeInterface,
		// A task's keyword parameters come from the pipeline's run
		// parameters -- the same "sugar for a pipeline-level parameter"
		// mechanism ADR-032 step 3 already established for an inferred task
		// keyword parameter (issue #439's own step-3 scoping note), since no
		// typed per-node parameter binding exists yet.
		kwargs:     taskKwargs(t.runParams, t.typedParams),
		inputs:     t.inputs,
		timeoutSec: t.timeoutSec,

		effectKey: effectKey(t.runID, t.nodeID, t.itemKey),
		blobs:     t.blobs,
		namespace: t.runID,
		outputs:   t.outputs,
		handlers:  t.handlers,
	}
	if payload.Effects != taskbundlev2.EffectNonIdempotent {
		return attempt.run(ctx)
	}

	started := false
	attempt.beforeStart = func() error {
		if err := claimOnlyStart(t.db, t.runID, recordKey, record); err != nil {
			return err
		}
		started = true
		return nil
	}
	out, err := attempt.run(ctx)
	if started {
		// The result of a task that completes when the time of its attempt
		// is over does not count, and its node must know that it ran.
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return none, &startedOnceError{err}
		}
	}
	return out, err
}

// taskAttempt is one start of a payload of an extracted bundle.
type taskAttempt struct {
	digest    string
	manifest  *taskbundlev2.Manifest
	payload   *taskbundlev2.Payload
	bundleDir string

	config        map[string]any // the node's, for its limits
	nodeInterface map[string]any
	kwargs        map[string]any
	inputs        map[string]*taskInput // by port
	timeoutSec    int                   // 0 is 30 seconds

	effectKey string // for a task that is idempotent_with_key
	// beforeStart is called when everything that can fail before the task
	// starts has succeeded. Its error is the attempt's.
	beforeStart func() error

	blobs     artifact.Store // for what the task returns as a file; may be nil
	namespace string         // in blobs
	// outputs stores a large dataset that the task returns. Nil returns every
	// dataset in memory, and then its size is limited.
	outputs  *nodeOutputs
	handlers taskharness.Handlers
}

// run runs the payload through pkg/taskharness and its runtime's reference
// adapter, and maps the outcome into the dataset that every other node type
// returns.
func (a *taskAttempt) run(ctx context.Context) (nodeExecutionResult, error) {
	none := nodeExecutionResult{}
	// The attempt's folder, handed (with the bundle) to the user the task
	// runs as just before it starts; see userCodeDir.
	dir, err := newUserCodeDir(ctx, "brokoli-task-attempt-")
	if err != nil {
		return none, err
	}
	defer dir.remove()

	outputStagingDir := dir.join("out")
	if err := os.MkdirAll(outputStagingDir, 0o750); err != nil {
		return none, err
	}
	resultPath := dir.join("result.json")
	invocationPath := dir.join("invocation.json")

	// Trusted-profile resource baseline: reused, not reimplemented, from
	// the same ADR-029 primitive a code node is bounded by.
	limits := codeexec.Resolve(a.config)

	inputAs, err := taskInputAs(a.config)
	if err != nil {
		return none, err
	}
	if inputAs == inputAsTable {
		if err := requireTables(a.payload); err != nil {
			return none, err
		}
	}
	// The rows are checked against the task's contract as they are written
	// (ADR-032 section 10: "Input validation occurs before user code observes
	// a value"), so a task never starts with data that its contract refuses.
	inputs, err := a.stageInputs(ctx, inputAs, dir.path)
	if err != nil {
		return none, err
	}

	command, err := prepareTaskHarness(a.payload, a.manifest, a.bundleDir, dir.path, invocationPath, a.kwargs, a.nodeInterface, inputs, limits, dir.id.Enabled())
	if err != nil {
		return none, err
	}
	if err := dir.id.Own(a.bundleDir); err != nil {
		return none, err
	}
	if err := dir.handOver(); err != nil {
		return none, err
	}

	timeoutSec := a.timeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	// The memory ceiling is applied per adapter, not here: harness.py
	// self-applies RLIMIT_AS from the BROKED_LIMIT_MEMORY_MB env var
	// below, while the Node adapter takes V8's --max-old-space-size in
	// its argv (pkg/proctree.Rlimits has no memory field, and ADR-030
	// records why RLIMIT_AS is the wrong instrument for Node) -- see
	// prepareTaskHarness. CPU, file size and open files are enforced
	// externally, identically, for both.
	// codeexec.WorkerEnv, not os.Environ: a task runs user code, and
	// handing it the engine's whole environment hands it whatever
	// credentials the engine holds. ADR-029 found and fixed exactly that
	// for code nodes; task nodes reintroduced it by inheriting the
	// parent environment wholesale, which a test now proves is not the
	// case. Same policy, same escape hatch (BROKOLI_CODE_PASS_ENV),
	// because "what may user code see" should not differ by which
	// execution path happened to run it.
	env := append(codeexec.WorkerEnv(), limits.Env()...)
	if a.payload.Effects == taskbundlev2.EffectIdempotentWithKey {
		env = append(env, effectKeyEnv+"="+a.effectKey)
	}

	if a.beforeStart != nil {
		// Last, so that whatever failed before this may be tried again.
		if err := runCtx.Err(); err != nil {
			return none, err
		}
		if err := a.beforeStart(); err != nil {
			return none, fmt.Errorf("task bundle %s: %w", a.digest, err)
		}
	}

	start := taskharness.NewStartFrame(invocationPath, resultPath, outputStagingDir)
	result, err := taskharness.Run(runCtx, start, taskharness.Options{
		Command: command,
		Env:     env,
		Prepare: dir.prepare,
		Rlimits: proctree.Rlimits{
			CPUSeconds:    uint64(max(limits.CPUSeconds, 0)),
			FileSizeBytes: uint64(max(limits.FileSizeMB, 0)) * 1024 * 1024,
			OpenFiles:     uint64(max(limits.OpenFiles, 0)),
		},
	}, a.handlers)
	if err != nil {
		return none, fmt.Errorf("task bundle %s: run harness: %w", a.digest, err)
	}
	if failure := result.Failure; failure != nil {
		if failure.Category == taskharness.FailureCancelled && ctx.Err() == nil {
			// Nobody cancelled it: its own time is over.
			failure.Category = taskharness.FailureDeadlineExceeded
			failure.Message = fmt.Sprintf("the task did not finish within its timeout of %ds", timeoutSec)
		}
		return none, fmt.Errorf("task bundle %s: %s: %s", a.digest, failure.Category, failure.Message)
	}

	claimedResult, err := dir.claim(filepath.Base(resultPath))
	if err != nil {
		return none, fmt.Errorf("read task result: %w", err)
	}
	defer os.Remove(claimedResult)
	returned, err := readTaskResult(claimedResult, a.manifest.InterfaceDigest)
	if err != nil {
		return none, err
	}
	return a.results(ctx, returned, outputStagingDir)
}

// declaredOutputMediaType is the first media type the node's output port
// allows, handed to the harness so an artifact it writes is labelled the
// way the contract says rather than defaulting to opaque bytes. For a
// collection it is that of its items, which are what is written. Empty
// when the port constrains nothing -- the harness then says
// octet-stream, and artifactMediaType accepts it because an
// unconstrained port accepts anything.
func declaredOutputMediaType(nodeInterface map[string]any, port string) string {
	pv, ok := portValueFromInterface(nodeInterface, "outputs", port)
	if ok && pv.Kind == taskinterface.ValueCollection {
		pv = *pv.Items
	}
	if len(pv.MediaTypes) == 0 {
		return ""
	}
	return pv.MediaTypes[0]
}

// declaredOutputKind reports the ADR-032 value kind the node's declared
// interface says a port produces, or "" when the node
// declares no interface (absence stays honest -- the harness then uses
// its inline scalar default rather than being told to produce something
// nothing asked for).
func declaredOutputKind(nodeInterface map[string]any, port string) string {
	pv, ok := portValueFromInterface(nodeInterface, "outputs", port)
	if !ok {
		return ""
	}
	return string(pv.Kind)
}

// harnessOutputs tells the harness the outputs of a task that names them.
func harnessOutputs(nodeInterface map[string]any) []taskharness.OutputPort {
	named := namedOutputs(models.Node{Type: models.NodeTypeTask, Interface: nodeInterface})
	var ports []taskharness.OutputPort
	for _, port := range slices.Sorted(maps.Keys(named)) {
		ports = append(ports, taskharness.OutputPort{
			Port: port, Kind: declaredOutputKind(nodeInterface, port), MediaType: declaredOutputMediaType(nodeInterface, port),
			Optional: named[port] == "optional",
		})
	}
	return ports
}

// taskBlobStore returns this Runner's blob store when it has one, for a
// task producing an artifact output.
//
// Optional by the same type assertion attachArtifactSink uses: an
// ArtifactStore that is not a BlobStoreProvider has nowhere to put
// bytes. nil is a legitimate answer -- readTaskArtifactOutput then
// refuses an artifact output by name, which is the honest result when
// there is nowhere to store one.
func (r *Runner) taskBlobStore() artifact.Store {
	provider, ok := r.artifactStore.(BlobStoreProvider)
	if !ok {
		return nil
	}
	return provider.Blobs()
}

// taskSharedBlobStore is the store for bytes another process will read:
// a task input staged for a remote worker, or an output that worker
// writes back.
//
// Distinct from taskBlobStore for the reason ADR-038 gives. That one is
// local-disk scratch in a distributed deployment, and handing it to a
// caller staging bytes for a different pod produced a 404 three hops
// later, from a component that had done nothing wrong (#572).
//
// nil is a legitimate answer, and callers must refuse by name rather
// than falling back to the per-pod store.
func (r *Runner) taskSharedBlobStore() artifact.Store {
	provider, ok := r.artifactStore.(SharedBlobStoreProvider)
	if !ok {
		return nil
	}
	return provider.SharedBlobs()
}

// supportedTaskRuntimes are the runtime classes this build has a
// reference adapter for (ADR-033 section 3's required two). Order here
// does not express a preference -- taskbundlev2.SelectPayload takes the
// first payload in MANIFEST order that runs here, so a bundle author
// picks between equivalent payloads, not this list.
var supportedTaskRuntimes = []string{taskbundlev2.RuntimePython, taskbundlev2.RuntimeNode, taskbundlev2.RuntimeJVM}

// prepareTaskHarness materializes the reference adapter for payload's
// runtime class into attemptDir, writes that adapter's own invocation
// descriptor, and returns the argv to launch it.
//
// This switch is the ONLY language-specific invocation code in the
// engine (ADR-033 section 3: "the scheduler does not contain Python- or
// Node-specific invocation code. It selects an adapter by runtime class
// and protocol version"). Everything after it -- the JSONL protocol
// exchange, resource ceilings, result reading, contract validation -- is
// identical for every adapter.
//
// ownCopy is set when the task runs as another user than the server, which
// cannot read the server's own harness cache: the JVM harness's classes
// are then copied into the attempt folder.
func prepareTaskHarness(payload *taskbundlev2.Payload, manifest *taskbundlev2.Manifest, bundleDir, attemptDir, invocationPath string, kwargs map[string]any, nodeInterface map[string]any, inputs []taskharness.InputFile, limits codeexec.Limits, ownCopy bool) ([]string, error) {
	outputKind := declaredOutputKind(nodeInterface, defaultOutputPort)
	outputMediaType := declaredOutputMediaType(nodeInterface, defaultOutputPort)
	outputs := harnessOutputs(nodeInterface)
	switch payload.Runtime {
	case taskbundlev2.RuntimePython:
		pythonPath, reason := plugins.ResolvePython("")
		if reason != "" {
			return nil, fmt.Errorf("task node requires a python interpreter: %s", reason)
		}
		harnessPath, err := pyharness.Materialize(attemptDir)
		if err != nil {
			return nil, fmt.Errorf("materialize task harness: %w", err)
		}
		if err := pyharness.WriteInvocation(invocationPath, pyharness.Invocation{
			SysPath:         []string{bundleDir},
			Module:          payload.Entrypoint.Module,
			Symbol:          payload.Entrypoint.Symbol,
			Kwargs:          kwargs,
			InterfaceDigest: manifest.InterfaceDigest,
			OutputKind:      outputKind,
			OutputMediaType: outputMediaType,
			Outputs:         outputs,
			Inputs:          inputs,
		}); err != nil {
			return nil, fmt.Errorf("write task invocation: %w", err)
		}
		return pyharness.Command(pythonPath, harnessPath), nil
	case taskbundlev2.RuntimeNode:
		nodePath, reason := plugins.ResolveNode("")
		if reason != "" {
			return nil, fmt.Errorf("task node requires a node runtime: %s", reason)
		}
		harnessPath, err := nodeharness.Materialize(attemptDir)
		if err != nil {
			return nil, fmt.Errorf("materialize task harness: %w", err)
		}
		if err := nodeharness.WriteInvocation(invocationPath, nodeharness.Invocation{
			ModuleRoots:     []string{bundleDir},
			Module:          payload.Entrypoint.Module,
			Symbol:          payload.Entrypoint.Symbol,
			Kwargs:          kwargs,
			InterfaceDigest: manifest.InterfaceDigest,
			OutputKind:      outputKind,
			OutputMediaType: outputMediaType,
			Outputs:         outputs,
			Inputs:          inputs,
		}); err != nil {
			return nil, fmt.Errorf("write task invocation: %w", err)
		}
		return nodeharness.Command(nodePath, harnessPath, limits.MemoryMB), nil
	case taskbundlev2.RuntimeJVM:
		// The one structural difference between adapters, and the reason
		// ADR-036 exists: python and node materialize their harness into
		// the ATTEMPT dir because an interpreter reads source directly,
		// while this one compiles once into a HOST-level cache and reuses
		// the classes. Everything after this -- the protocol exchange,
		// resource ceilings, result reading, contract validation -- is
		// identical to the other two.
		tc, err := jvmharness.Resolve()
		if err != nil {
			return nil, fmt.Errorf("task node requires a JVM: %w", err)
		}
		classDir, err := jvmharness.Materialize(jvmharness.DefaultCacheDir(), tc)
		if err != nil {
			return nil, fmt.Errorf("materialize task harness: %w", err)
		}
		if ownCopy {
			copied := filepath.Join(attemptDir, "jvmharness")
			if err := copyRegularTree(classDir, copied); err != nil {
				return nil, fmt.Errorf("copy task harness: %w", err)
			}
			classDir = copied
		}
		// Module/Symbol carry the fully-qualified class and its static
		// method. No new manifest fields: the managed-language entrypoint
		// shape task-bundle/v2 already defines fits the JVM exactly, and
		// the classpath is derived from the bundle's own file list rather
		// than declared a second time (see jvmharness.Classpath).
		if err := jvmharness.WriteInvocation(invocationPath, jvmharness.Invocation{
			Classpath:       jvmharness.Classpath(bundleDir, manifestFilePaths(manifest)),
			ClassName:       payload.Entrypoint.Module,
			MethodName:      payload.Entrypoint.Symbol,
			Kwargs:          kwargs,
			InterfaceDigest: manifest.InterfaceDigest,
			OutputKind:      outputKind,
			OutputMediaType: outputMediaType,
			Outputs:         outputs,
			Inputs:          inputs,
		}); err != nil {
			return nil, fmt.Errorf("write task invocation: %w", err)
		}
		return jvmharness.Command(tc.Java, classDir, limits.MemoryMB), nil
	default:
		return nil, fmt.Errorf(
			"task payload %q declares runtime %q, which this server has no adapter for (supported: %s)",
			payload.ID, payload.Runtime, strings.Join(supportedTaskRuntimes, ", "),
		)
	}
}

// runTask executes a 'task' IR node. Local (in-process) when this Runner
// has no execution-attempt store or no instance job queue wired (single-
// process deployments, or a shared-store deployment with no remote
// workers configured) -- the exact condition code-node dynamic expansion
// already uses to make the same choice. Remote otherwise: dispatched as
// one instance job, not a fan-out (a task node has no expansion
// semantics), through dispatchTaskInstanceRemotely.
//
// attempt/execFencingGen are the caller's own node-level attempt number
// and already-claimed fencing generation for this node's whole-node
// execution attempt (see runNodeLogic's own doc comment) -- meaningless
// when there is no execution-attempt store, which is exactly when they
// go unused below.
func (r *Runner) runTask(ctx context.Context, node models.Node, inputs map[string]*taskInput, outputs *nodeOutputs, attempt int, execFencingGen int64) (nodeExecutionResult, error) {
	digest, err := taskBundleV2Reference(node.Config)
	if err != nil {
		return nodeExecutionResult{}, err
	}

	timeoutSec := configTimeout(node, 30)

	// A step of a group runs where its item does. It has no attempt of its
	// own, which is what a worker reports to.
	scope := itemScope(ctx)
	if _, ok := r.store.(store.ExecutionAttemptStore); ok && r.instanceJobQueue != nil && scope == "" {
		sent, err := r.dispatchTaskInstanceRemotely(ctx, node, digest, inputs, timeoutSec, attempt, "", execFencingGen)
		if err != nil {
			return nodeExecutionResult{output: sent}, err
		}
		return unpackOutputs(node, sent)
	}
	return r.runTaskLocally(ctx, node, digest, inputs, outputs, timeoutSec, scope)
}

// taskKwargs is a task's keyword parameters: typed when the pipeline
// declares its parameters, the legacy strings when it declares none, never
// both. A task's keyword arguments are one namespace, and declared
// parameters are never merged with the string ones (ADR-032, update of
// 2026-09-08); a code node keeps them apart as `params` and `parameters`.
// Nil when there are none.
func taskKwargs(runParams map[string]string, typedParams map[string]any) map[string]any {
	if typedParams != nil {
		kwargs := make(map[string]any, len(typedParams))
		maps.Copy(kwargs, typedParams)
		return kwargs
	}
	if len(runParams) == 0 {
		return nil
	}
	kwargs := make(map[string]any, len(runParams))
	for k, v := range runParams {
		kwargs[k] = v
	}
	return kwargs
}

// taskParameters is what a task node of this run receives: the resolved
// typed parameters (taskinterface.ResolveParameters: validated, with
// declared defaults, in the task interface's JSON form) when the pipeline
// declares any, and otherwise the run's string parameters, as before.
func (r *Runner) taskParameters() (map[string]string, map[string]any) {
	if r.pipe != nil && len(r.pipe.Parameters) > 0 {
		typed := r.parameters
		if typed == nil {
			typed = map[string]any{}
		}
		return nil, typed
	}
	if r.varCtx != nil {
		return r.varCtx.Params, nil
	}
	return nil, nil
}

// runTaskLocally runs a task node's bundle in this process.
func (r *Runner) runTaskLocally(ctx context.Context, node models.Node, digest string, inputs map[string]*taskInput, outputs *nodeOutputs, timeoutSec int, instanceKey string) (nodeExecutionResult, error) {
	runParams, typedParams := r.taskParameters()
	limits := codeexec.Resolve(node.Config)
	r.log(node.ID, models.LogLevelInfo, "task exec: bundle=%s %s", digest, limits)
	handlers, done := r.taskHandlers(node.ID)
	defer done()
	step := &taskStep{
		db:    r.store,
		orgID: r.orgID, runID: r.run.ID, nodeID: node.ID, itemKey: instanceKey,
		digest: digest, config: node.Config, nodeInterface: node.Interface,
		runParams: runParams, typedParams: typedParams, inputs: inputs,
		timeoutSec: timeoutSec, handlers: handlers,
		blobs: r.taskBlobStore(), outputs: outputs,
	}
	return step.execute(ctx)
}

// taskHandlers write what a task reports and prints to the run's log. done
// writes what is left once the task has ended.
func (r *Runner) taskHandlers(nodeID string) (handlers taskharness.Handlers, done func()) {
	budget := &logBudget{remaining: maxOutputLogLines}
	printed := &lineWriter{emit: func(line string) { r.logOutputLine(nodeID, models.LogLevelInfo, "task", line, budget) }}
	handlers = taskharness.Handlers{
		OnLog: func(l taskharness.Log) {
			level := models.LogLevelInfo
			switch l.Level {
			case "warning":
				level = models.LogLevelWarning
			case "error":
				level = models.LogLevelError
			}
			r.log(nodeID, level, "%s", l.Message)
		},
		OnProgress: func(p taskharness.Progress) {
			r.log(nodeID, models.LogLevelInfo, "progress: %v", p.Completed)
		},
		Stderr: printed,
	}
	return handlers, func() {
		printed.flush()
		r.logDroppedLines(nodeID, budget)
	}
}

// maxInlineTaskInputRows bounds what dispatchTaskInstanceRemotely will
// inline into a job payload, for all inputs of a task together. The rows
// travel inside the WorkOrder (no second fetch for the claimant), which is
// fine for a modest dataset. An input with more goes to the blob store, and
// the order has a reference to it: the cap keeps a big upstream from
// producing a huge queue message.
const maxInlineTaskInputRows = 10000

// addInputs puts the input of each port of a task into its work order. A port
// that the task does not declare is left out: a task that consumes nothing must
// not have rows attached just because an edge happens to feed it.
func (r *Runner) addInputs(ctx context.Context, wo *extensions.InstanceWorkOrder, node models.Node, inputs map[string]*taskInput, fencing int64) error {
	nodeInterface := effectiveNodeInterface(node)
	sent := make(map[string]extensions.WorkOrderInput)
	room := maxInlineTaskInputRows
	for _, port := range slices.Sorted(maps.Keys(inputs)) {
		input := inputs[port]
		if _, declared := portValueFromInterface(nodeInterface, "inputs", port); input == nil || !declared {
			continue
		}
		var one extensions.WorkOrderInput
		if input.count > int64(room) {
			var err error
			if one, err = r.stageTaskInputByReference(ctx, node, port, input, wo.CapabilityAttempt, fencing); err != nil {
				return err
			}
			wo.ControlPlaneURL = controlPlaneURL()
		} else {
			ds, err := input.collect(ctx)
			if err != nil {
				return err
			}
			one = extensions.WorkOrderInput{Columns: ds.Columns, Rows: make([]common.WireRow, len(ds.Rows))}
			for i, row := range ds.Rows {
				one.Rows[i] = common.WireRow(row)
			}
			room -= len(ds.Rows)
		}
		sent[port] = one
	}
	if one, ok := sent[defaultInputPort]; ok && len(sent) == 1 { // which every worker knows
		wo.HasInput, wo.InputColumns, wo.InputRows = true, one.Columns, one.Rows
		wo.InputRef, wo.InputCapability, wo.InputFormat = one.Ref, one.Capability, one.Format
	} else if len(sent) > 0 {
		wo.InputPorts = sent
	}
	return nil
}

// dispatchTaskInstanceRemotely enqueues this task node as a single
// WorkOrder-bearing extensions.RunJob and waits for a remote worker to
// complete it, reusing dispatchInstanceWorkOrderRemotely's existing
// enqueue-and-wait machinery (shared with code expansion items and
// source_api pagination pages -- only the WorkOrder payload and
// capability tags differ).
//
// Unlike expansion items and pagination pages (each their own distinct
// "idx:N"/"page-N" instance, claimed fresh here), a task node's one
// instance IS the whole node: runNodeLogic's caller already claimed and
// is already renewing the lease on (run, node.ID, "", attempt) before
// runTask ever runs (see runNodeLogic's own doc comment on
// execFencingGen), and settles it (CompleteAttempt/FailAttempt) generically
// after this function returns, exactly as it already does for a local
// task-node failure. Dispatching here just reuses that same row and
// fencing generation rather than claiming a second, competing one at the
// same key -- dispatchInstanceWorkOrderRemotely's own renewal goroutine
// then redundantly (but harmlessly -- RenewLease is idempotent per
// fencing generation) renews the same lease the outer caller is already
// renewing.
//
// instanceKey is "" for the whole node, or one item's key when the node is
// mapped; execFencingGen is the generation of that instance's attempt.
func (r *Runner) dispatchTaskInstanceRemotely(ctx context.Context, node models.Node, digest string, inputs map[string]*taskInput, timeoutSec, attempt int, instanceKey string, execFencingGen int64) (*common.DataSet, error) {
	runParams, typedParams := r.taskParameters()
	workOrder := &extensions.InstanceWorkOrder{
		NodeType:           string(models.NodeTypeTask),
		OrgID:              r.pipe.OrgID,
		Config:             node.Config,
		NodeInterface:      node.Interface,
		CapabilityAttempt:  attempt,
		CapabilityInstance: instanceKey,
		RunParams:          runParams,
		TypedParams:        typedParams,
		TimeoutSeconds:     timeoutSec,
	}
	if err := r.addInputs(ctx, workOrder, node, inputs, execFencingGen); err != nil {
		return nil, err
	}
	// A declared artifact or collection output needs somewhere to put its
	// bytes, and a remote claimant holds no blob store -- so the order
	// carries a write grant it can present instead.
	if taskNeedsOutputBlobStore(node) {
		var err error
		workOrder.OutputCapability, workOrder.ControlPlaneURL, err = r.stageTaskOutputCapability(node, instanceKey, attempt, execFencingGen)
		if err != nil {
			return nil, err
		}
	}
	output, err := r.dispatchInstanceWorkOrderRemotely(node.ID, attempt, instanceKey, execFencingGen, workOrder, timeoutSec, r.taskJobCapabilities(digest))
	if err != nil && r.startedOnWorker(node.ID, instanceKey, digest) {
		err = &startedOnceError{err}
	}
	return output, err
}

// taskJobCapabilities reads the bundle's manifest to learn which runtime
// classes it offers, so the job only goes to a worker that actually has
// the right runtime (see taskruntime.Required).
//
// Best-effort by design: a bundle this Runner cannot read here is NOT a
// dispatch failure, because the worker fetches and validates the bundle
// itself anyway and will report a far better error than "could not
// pre-read the manifest" -- and failing dispatch here would turn a
// placement optimization into a new way for runs to break. Falling back
// to the bare protocol tag restores exactly the pre-phase-4b behavior.
func (r *Runner) taskJobCapabilities(digest string) []string {
	sb, ok := r.store.(store.TaskBundleV2Store)
	if !ok {
		announceFallbackOnce(fmt.Sprintf("task-job-capabilities-store:%T", r.store),
			"task nodes: store %T cannot read task bundles, so remote task jobs carry only %q and any worker may claim one whatever runtimes it has", r.store, taskruntime.Capability)
		return taskruntime.Required(nil)
	}
	archive, err := sb.GetTaskBundleV2(r.pipe.OrgID, digest)
	if err != nil {
		fallbackLogf("task nodes: could not read task bundle %s to tag its job with the runtimes it needs, so it carries only %q: %v", digest, taskruntime.Capability, err)
		return taskruntime.Required(nil)
	}
	manifest, err := taskbundlev2.ReadManifest(archive)
	if err != nil {
		announceFallbackOnce("task-job-capabilities-manifest:"+digest,
			"task nodes: task bundle %s has no readable manifest, so its job carries only %q and any worker may claim it: %v", digest, taskruntime.Capability, err)
		return taskruntime.Required(nil)
	}
	return taskruntime.Required(manifest)
}

// ExecuteTaskWorkOrderContext runs a task-node WorkOrder's actual work --
// the worker-side half of remote task-node dispatch. Unlike
// ExecuteInstanceWorkOrderResolving (code/source_api, which carry their
// work inline and need no store), a task node's work is "go fetch this
// bundle and run it," so this function takes an explicit store rather
// than growing ExecuteInstanceWorkOrderResolving's own signature -- doing
// that would ripple to every existing caller of that function (the
// enterprise WorkPool worker included) for a capability only the
// shared-store worker path (engine/instance_worker.go's
// executeInstanceJobContext) can support today. A caller without a
// store-aware dispatch loop yet (calling ExecuteInstanceWorkOrderResolving
// directly) still gets today's "unsupported node type" refusal for task
// nodes, exactly like task_bundle/1 code nodes already do on that same
// path -- this function is the new, additional capability a dispatch
// loop opts into, not a replacement.
//
// runID/nodeID identify the execution lineage a resolved execution
// record is pinned against (ADR-033 section 4) -- not carried on the
// WorkOrder itself (which stays a self-contained work description);
// callers with a extensions.RunJob already have both (job.RunID,
// job.NodeID) at hand, exactly the values a matching local execution
// would use (r.run.ID, node.ID).
func ExecuteTaskWorkOrderContext(ctx context.Context, s store.Store, runID, nodeID string, wo *extensions.InstanceWorkOrder) (*common.DataSet, error) {
	return ExecuteTaskWorkOrderWithArtifacts(ctx, s, nil, runID, nodeID, wo)
}

// ExecuteTaskWorkOrderWithArtifacts is ExecuteTaskWorkOrderContext with
// the claimant's artifact store, so a task producing an artifact or
// collection output has somewhere to put the bytes.
//
// Split from ExecuteTaskWorkOrderContext rather than added to its
// signature because that function is called from outside this module
// (the enterprise WorkPool worker), and a claimant without a blob store
// is a legitimate configuration that should keep compiling and keep
// getting today's honest refusal.
//
// artifacts may be nil, and may be an ArtifactStore that is not a
// BlobStoreProvider; both mean "no blob store", which
// readTaskArtifactOutput already refuses by name. What must not happen
// -- and did until now -- is a claimant that HAS one being told the
// server has none: engine/instance_worker.go holds an ArtifactStore at
// the call site and passed nothing, so a task node dispatched to an
// in-process instance worker could not emit an artifact even against a
// SQLArtifactStore whose Blobs() was right there.
func ExecuteTaskWorkOrderWithArtifacts(ctx context.Context, s store.Store, artifacts ArtifactStore, runID, nodeID string, wo *extensions.InstanceWorkOrder) (*common.DataSet, error) {
	if wo == nil {
		return nil, fmt.Errorf("execute task instance work order: nil work order")
	}
	ctx = workOrderTenant(ctx, wo)
	digest, err := taskBundleV2Reference(wo.Config)
	if err != nil {
		return nil, fmt.Errorf("execute task instance work order: %w", err)
	}
	inputs, err := workOrderInputs(wo, runID, nodeID)
	if err != nil {
		return nil, fmt.Errorf("execute task instance work order: %w", err)
	}
	r := logRunner(s, runID, wo)
	handlers, done := r.taskHandlers(nodeID)
	defer func() {
		done()
		r.flushLogs() // before the run learns that the task has ended
	}()
	step := &taskStep{
		db:    s,
		orgID: wo.OrgID, runID: runID, nodeID: nodeID, itemKey: wo.CapabilityInstance,
		digest: digest, config: wo.Config, nodeInterface: wo.NodeInterface,
		runParams: wo.RunParams, typedParams: wo.TypedParams, inputs: inputs,
		timeoutSec: wo.TimeoutSeconds, handlers: handlers,
		blobs: taskOutputStore(artifacts, wo, runID, nodeID),
	}
	result, err := step.execute(ctx)
	if err != nil {
		return result.output, err
	}
	return packOutputs(workOrderTask(wo), result)
}

// workOrderTask is the step that a work order runs, as far as its ports go.
func workOrderTask(wo *extensions.InstanceWorkOrder) models.Node {
	return models.Node{Type: models.NodeType(wo.NodeType), Interface: wo.NodeInterface}
}

// taskOutputPort is one entry of a task-result-v1 candidate's outputs,
// and — via Items — one entry of a collection's item list too, since the
// contract defines those recursively (a collection's items are output
// port results in their own right, each carrying whatever its own kind
// requires).
type taskOutputPort struct {
	Kind      string           `json:"kind"`
	Value     any              `json:"value"`
	Path      string           `json:"path"`
	Codec     string           `json:"codec"`
	SizeBytes int64            `json:"size_bytes"`
	Checksum  string           `json:"checksum"`
	Items     []taskOutputPort `json:"items"`
	ItemKey   any              `json:"item_key"`
}

// readTaskResult reads what a task said about each of its outputs
// (task-result-v1).
func readTaskResult(resultPath, wantInterfaceDigest string) (map[string]taskOutputPort, error) {
	raw, err := os.ReadFile(resultPath) // #nosec G304 -- resultPath is this attempt's own worker-generated scratch path, not attacker-controlled
	if err != nil {
		return nil, fmt.Errorf("read task result: %w", err)
	}
	var candidate struct {
		Contract        string                    `json:"contract"`
		InterfaceDigest string                    `json:"interface_digest"`
		Outputs         map[string]taskOutputPort `json:"outputs"`
	}
	// UseNumber, not a plain Unmarshal: every JSON number would otherwise
	// become a float64, and a float64 cannot hold an integer above 2^53.
	// That is #479 exactly -- fixed there for dataset rows, and still
	// live on this path until #496, where all three adapters emitted
	// 9007199254740993 correctly and the engine handed the pipeline
	// ...992. normalizeJSONNumbers below restores int64 where the literal
	// was integral.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&candidate); err != nil {
		return nil, fmt.Errorf("task result is not valid JSON: %w", err)
	}
	// Convert the json.Numbers UseNumber left behind into int64/float64
	// immediately, so nothing downstream has to know this path decodes
	// differently. Skipping this is not merely untidy: taskinterface's
	// int64 validation accepts a tagged value, an int64 or a whole
	// float64 and would reject a json.Number outright, so a task with a
	// declared int64 output port would fail validation instead of
	// passing it.
	for name, out := range candidate.Outputs {
		candidate.Outputs[name] = normalizeTaskOutputNumbers(out)
	}
	if candidate.Contract != "brokoli.task-result/v1" {
		return nil, fmt.Errorf("task result has unexpected contract %q", candidate.Contract)
	}
	if candidate.InterfaceDigest != wantInterfaceDigest {
		return nil, fmt.Errorf("task result interface_digest %q does not match the bundle's %q", candidate.InterfaceDigest, wantInterfaceDigest)
	}
	return candidate.Outputs, nil
}

// results makes what the task returned into the result of its node.
func (a *taskAttempt) results(ctx context.Context, returned map[string]taskOutputPort, stagingDir string) (nodeExecutionResult, error) {
	named := namedOutputs(models.Node{Type: models.NodeTypeTask, Interface: a.nodeInterface})
	if named == nil {
		out, ok := returned[defaultOutputPort]
		if !ok {
			return nodeExecutionResult{}, fmt.Errorf("task result has no %q output port", defaultOutputPort)
		}
		return a.output(ctx, defaultOutputPort, out, stagingDir)
	}
	for port := range returned {
		if !hasPort(named, port) {
			return nodeExecutionResult{}, fmt.Errorf("%w: the task returned the output %q, which it does not declare", ErrTaskOutputContractViolation, port)
		}
	}
	ports := make(map[string]nodeExecutionResult, len(named))
	for _, port := range slices.Sorted(maps.Keys(named)) {
		out, ok := returned[port]
		if !ok {
			if named[port] != "optional" {
				return nodeExecutionResult{}, fmt.Errorf("%w: the task returned no value for its output %q", ErrTaskOutputContractViolation, port)
			}
			empty := &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}
			nameColumns(empty, a.nodeInterface, port, nil)
			ports[port] = nodeExecutionResult{output: empty}
			continue
		}
		var err error
		if ports[port], err = a.output(ctx, port, out, stagingDir); err != nil {
			return nodeExecutionResult{}, fmt.Errorf("output %q: %w", port, err)
		}
	}
	return nodeExecutionResult{ports: ports}, nil
}

// output makes what the task returned for a port into rows, once it has
// checked it against the contract of the node's port: a task's own word that its
// output is valid is not enough (ADR-032 section 10). A node without a contract
// has nothing to check against.
func (a *taskAttempt) output(ctx context.Context, name string, out taskOutputPort, stagingDir string) (nodeExecutionResult, error) {
	port, _ := portValueFromInterface(a.nodeInterface, "outputs", name)
	switch out.Kind {
	case "dataset":
		return a.datasetOutput(name, &stagedDataset{stagingDir, out.Path, out.Codec, out.SizeBytes, out.Checksum}, port)
	case "artifact":
		// Its bytes stay opaque: they go to the blob store and the output is
		// the reference, in the columns that a source_api node with
		// response="artifact" gives it.
		return outputExecutionResult(readTaskArtifactOutput(ctx, a.blobs, a.namespace, stagingDir, out.Path, out.Codec, out.SizeBytes, out.Checksum, port))
	case "collection":
		return outputExecutionResult(readTaskCollectionOutput(ctx, a.blobs, a.namespace, stagingDir, out.Items, port))
	case "scalar":
		return outputExecutionResult(scalarOutput(name, out.Value, port))
	default:
		return nodeExecutionResult{}, fmt.Errorf("task output kind %q is not recognised (this server reads \"scalar\", \"dataset\", \"artifact\" and \"collection\")", out.Kind)
	}
}

func (a *taskAttempt) datasetOutput(name string, staged *stagedDataset, port taskinterface.PortValue) (nodeExecutionResult, error) {
	if a.outputs != nil && staged.size >= min(a.outputs.streamThreshold, maxTaskDatasetBytes) {
		contract := newRowContract(port, -1, taskinterface.DirectionOutput, name, ErrTaskOutputContractViolation)
		ref, err := staged.store(a.outputs, contract)
		if err == nil {
			a.say(contract.coverage())
		}
		return nodeExecutionResult{outputRef: ref}, err
	}
	ds, err := staged.inMemory()
	if err != nil {
		return nodeExecutionResult{}, err
	}
	contract := newRowContract(port, int64(len(ds.Rows)), taskinterface.DirectionOutput, name, ErrTaskOutputContractViolation)
	if err := contract.checkAll(ds.Rows); err != nil {
		return nodeExecutionResult{}, err
	}
	a.say(contract.coverage())
	nameColumns(ds, a.nodeInterface, name, a.onlyInputColumns())
	return nodeExecutionResult{output: ds}, nil
}

func scalarOutput(name string, value any, port taskinterface.PortValue) (*common.DataSet, error) {
	if port.Kind == taskinterface.ValueScalar && port.ScalarType != nil {
		if verr := taskinterface.ValidateValue(value, *port.ScalarType, "$"); verr != nil {
			// Output ports carry no "sensitive" flag today (only
			// ParameterDeclaration does -- see NewValidationFailure's own
			// doc comment), so a task output is never redacted here.
			failure := taskinterface.NewValidationFailure(taskinterface.DirectionOutput, name, *port.ScalarType, value, verr, "$", false)
			// Multi-%w for the same reason the input boundary uses it
			// (engine/task_dataset.go): errors.Is classifies the fault,
			// errors.As reaches the structured report's own fields.
			return nil, fmt.Errorf("%w: %w", ErrTaskOutputContractViolation, failure)
		}
	}
	row := common.DataRow{name: value}
	if err := common.UntagBytes(row); err != nil {
		return nil, fmt.Errorf("task output: %w", err)
	}
	return &common.DataSet{Columns: []string{name}, Rows: []common.DataRow{row}}, nil
}

// workOrderBlobStore mirrors Runner.taskBlobStore for the claimant side:
// the same optional-capability type assertion, so local and remote
// execution answer "is there somewhere to put artifact bytes" the same
// way rather than by two different rules.
func workOrderBlobStore(artifacts ArtifactStore) artifact.Store {
	provider, ok := artifacts.(BlobStoreProvider)
	if !ok {
		return nil
	}
	return provider.Blobs()
}

// manifestFilePaths is the manifest's declared file list, in order.
//
// Only the JVM adapter needs it today (to put a bundle's jars on the
// classpath); python and node resolve modules from the bundle root
// alone.
func manifestFilePaths(manifest *taskbundlev2.Manifest) []string {
	if manifest == nil {
		return nil
	}
	paths := make([]string, 0, len(manifest.Files))
	for _, f := range manifest.Files {
		paths = append(paths, f.Path)
	}
	return paths
}

// normalizeTaskOutputNumbers turns the json.Numbers a UseNumber decode
// leaves in a task-result-v1 candidate into int64 or float64, recursing
// into a collection's items because those carry values of their own.
//
// Shares normalizeJSONNumbers with the dataset path deliberately: one
// numeric contract for task output, however it was declared, is what
// #479 and #496 were both about.
func normalizeTaskOutputNumbers(out taskOutputPort) taskOutputPort {
	out.Value = common.NormalizeJSONNumbers(out.Value)
	out.ItemKey = common.NormalizeJSONNumbers(out.ItemKey)
	for i, item := range out.Items {
		out.Items[i] = normalizeTaskOutputNumbers(item)
	}
	return out
}
