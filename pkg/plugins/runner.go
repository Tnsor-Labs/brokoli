package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/proctree"
)

// pluginTerminationGrace bounds how long a plugin has to shut down
// cleanly after the host asks it to stop. On cancellation or timeout the
// runner sends SIGTERM. After this time it kills what is left of the plugin
// and stops reading its output, so that Run always returns.
//
// Carried on Runner as an unexported field defaulted from this
// constant: no plugin has needed a different value, so it stays off the
// package's API surface, while the cancellation tests can shrink it
// rather than paying the full period on every run of the suite.
const pluginTerminationGrace = 5 * time.Second

// Runner invokes a plugin binary and ferries messages between the
// host and the plugin process. One Runner handles one invocation —
// it's constructed per-call rather than reused so a cancelled run
// doesn't leak state into the next.
//
// The Runner is the only piece of the plugins package that knows how
// to spawn processes. Everything else (the manager, the node executor,
// the CLI commands) drives the Runner.
type Runner struct {
	manifest *Manifest
	timeout  time.Duration

	// terminationGrace is how long the plugin has between SIGTERM and
	// being killed. Defaults to pluginTerminationGrace. Unexported so it
	// stays off the package's API surface while the cancellation tests
	// can still shrink it rather than paying the full grace period on
	// every run of the suite.
	terminationGrace time.Duration

	// connections go to every call that works for a node.
	connections Connections

	// launch, when set, makes the call in place of a local process.
	launch func(ctx context.Context, cmd Command, stdinJSON []byte, extraStdin io.Reader) (*RunResult, error)

	// LogHandler is called for every MsgLog line the plugin emits
	// (via stdout) and for every non-empty stderr line. If nil, logs
	// are dropped. Runners in production wire this to the run log
	// infrastructure so plugin logs appear in the UI's run timeline.
	LogHandler func(level LogLevel, msg string)

	// ProgressHandler is called for every MsgProgress line the plugin
	// emits. If nil, progress messages are still recorded in
	// RunResult.LastProgress but otherwise dropped - the same no-op
	// behavior a host that predates MsgProgress already has.
	ProgressHandler func(Progress)
}

// ErrInvocationTimeout is why an invocation ended when the runner's own
// timeout fired, as opposed to a deadline on the caller's context.
var ErrInvocationTimeout = errors.New("plugin invocation timeout")

// NewRunner constructs a Runner for the given manifest. Timeout is
// an overall wall-clock cap on the plugin invocation; the runner sends
// SIGTERM on timeout and SIGKILL after a short grace period. Zero means the
// runner sets no cap, for a caller whose context already carries the deadline.
func NewRunner(m *Manifest, timeout time.Duration) *Runner {
	return &Runner{
		manifest:         m,
		timeout:          timeout,
		terminationGrace: pluginTerminationGrace,
	}
}

// invocationContext applies the runner's own timeout, if it has one, and
// records it as the cause, so the end of the context says whose deadline it was.
func (r *Runner) invocationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if r.timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeoutCause(ctx, r.timeout, ErrInvocationTimeout)
}

// RunResult is what a plugin invocation produces. Records is the
// collected data rows (for sources and transforms). State is the
// final state cursor (for incremental sources) — overwritten each
// time the plugin emits a state line, so the caller ends up with the
// last state the plugin declared. Streams is populated by discover.
// Status is populated by check/write.
type RunResult struct {
	Records []map[string]any
	// Columns has the keys of Records, in the order the plugin wrote them.
	Columns []string
	State   map[string]any

	// LastProgress is the most recent MsgProgress the plugin emitted,
	// overwritten each time - the same last-one-wins semantics State
	// already uses. Nil if the plugin never reported progress.
	LastProgress *Progress

	// WorkUnits is populated by `plan` (ADR-013 M3) — the independent
	// pieces of a stream's work the plugin declared. Nil for every
	// other command, or for a plan call from a plugin that returns
	// none.
	WorkUnits []WorkUnit

	Streams []Stream
	Status  string // "ok" | "error" | ""
	Message string // human-readable status detail

	// Problems is populated by `validate`.
	Problems []extensions.NodeProblem

	// Wait is the action's request to be run again later.
	Wait *extensions.Wait
}

// Run calls the plugin with a command. header is the line it reads first, and
// records, if there are any, the lines after it. Every message it answers with
// is collected in the RunResult, so all of its records are in memory.
//
// When ctx ends first, the plugin gets SIGTERM and has terminationGrace to
// clean up (see command; other systems than Unix have less of this).
//
// Run keeps no record of a call. When the host dies while the plugin works,
// what the plugin has already done elsewhere is done, and the call may be made
// again. A plugin that writes needs a way to recognize that, such as the
// idempotency key in RunInfo or an upsert.
func (r *Runner) Run(ctx context.Context, cmd Command, header []byte, records io.Reader) (*RunResult, error) {
	if r.manifest == nil {
		return nil, errors.New("runner: nil manifest")
	}
	if r.launch != nil {
		return r.launch(ctx, cmd, header, records)
	}

	ctx, cancel := r.invocationContext(ctx)
	defer cancel()
	proc := r.command(ctx, cmd)
	stdin, err := proc.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("plugin %s: stdin pipe: %w", r.manifest.Name, err)
	}
	// Not StdoutPipe: os/exec stops waiting for output that it copies itself
	// terminationGrace after the plugin or ctx has ended. What the plugin
	// spawned may ignore SIGTERM, or have left its process group, and hold the
	// output open, and the call would never return.
	stdout, toStdout := io.Pipe()
	stderr, toStderr := io.Pipe()
	proc.Stdout, proc.Stderr = toStdout, toStderr
	if err := proc.Start(); err != nil {
		return nil, fmt.Errorf("plugin %s: start %s: %w", r.manifest.Name, r.manifest.BinaryPath(), err)
	}

	// All three pipes at once, or the plugin blocks on one of them.
	fed := make(chan error, 1)
	go func() { fed <- feed(stdin, header, records) }()
	exited := make(chan error, 1)
	go func() {
		exited <- r.wait(ctx, proc)
		_ = toStdout.Close()
		_ = toStderr.Close()
	}()
	var logged sync.WaitGroup
	logged.Go(func() { r.logStderr(stderr) })
	answer := answer{runner: r, cmd: cmd, seen: map[string]bool{}}
	decodeErr := DecodeStream(stdout, answer.take)
	_ = stdout.CloseWithError(decodeErr) // or the plugin blocks on what nobody reads
	logged.Wait()
	exitErr := <-exited

	if err := r.failure(ctx, answer.err, fed, decodeErr, exitErr); err != nil {
		return &answer.result, fmt.Errorf("plugin %s %s: %w", r.manifest.Name, cmd, err)
	}
	return &answer.result, nil
}

// wait waits for the plugin to end. What it spawned is killed if the call was
// cut short, or if it holds the output open, which does not make a plugin that
// ended well fail. Other processes may stay: a later call may ask for them.
func (r *Runner) wait(ctx context.Context, proc *exec.Cmd) error {
	err := proc.Wait()
	heldOpen := errors.Is(err, exec.ErrWaitDelay)
	if heldOpen || ctx.Err() != nil {
		_ = proctree.KillProcessTree(proc.Process)
	}
	if heldOpen {
		return nil
	}
	return err
}

// Check runs the `check` command and returns nil on success or a
// descriptive error on failure. Shortcut for the common case.
func (r *Runner) Check(ctx context.Context, cfg Config) error {
	payload, err := json.Marshal(CheckParams{Config: cfg})
	if err != nil {
		return fmt.Errorf("marshal check params: %w", err)
	}
	result, err := r.Run(ctx, CmdCheck, payload, nil)
	if err != nil {
		return err
	}
	if result.Status == "error" {
		return fmt.Errorf("plugin %s check: %s", r.manifest.Name, result.Message)
	}
	return nil
}

// Discover runs the `discover` command and returns the streams the
// plugin exposes for the given config.
func (r *Runner) Discover(ctx context.Context, cfg Config) ([]Stream, error) {
	payload, err := json.Marshal(DiscoverParams{Config: cfg})
	if err != nil {
		return nil, fmt.Errorf("marshal discover params: %w", err)
	}
	result, err := r.Run(ctx, CmdDiscover, payload, nil)
	if err != nil {
		return nil, err
	}
	return result.Streams, nil
}

// Plan runs the `plan` command for one already-discovered stream and
// returns the independent work units the plugin says it can be broken
// into (ADR-013 M3). Only meaningful for a node type whose manifest
// sets NodeTypeDecl.SupportsPlan — calling it against a plugin that
// doesn't implement `plan` fails the same way any other unrecognized
// subcommand would (the plugin's own "unknown command" error), not a
// special case handled here. The caller is expected to check
// SupportsPlan first, same as it already resolves Kind before deciding
// whether to Read or Write.
//
// state is the stream's cursor, as for Read. The result holds the units and,
// in State, the cursor to store once all of them have been read.
func (r *Runner) Plan(ctx context.Context, cfg Config, stream string, state map[string]any) (*RunResult, error) {
	payload, err := json.Marshal(PlanParams{Config: cfg, Stream: stream, State: state, Connections: r.connections})
	if err != nil {
		return nil, fmt.Errorf("marshal plan params: %w", err)
	}
	return r.Run(ctx, CmdPlan, payload, nil)
}

// Read runs the `read` command for a stream and collects records.
// state is the incremental cursor from the previous run (may be nil
// for full refresh or first run). The returned RunResult's State field
// holds the advanced cursor the caller should persist.
func (r *Runner) Read(ctx context.Context, cfg Config, stream string, state map[string]any) (*RunResult, error) {
	payload, err := json.Marshal(ReadParams{Config: cfg, Stream: stream, State: state, Connections: r.connections})
	if err != nil {
		return nil, fmt.Errorf("marshal read params: %w", err)
	}
	return r.Run(ctx, CmdRead, payload, nil)
}

// ReadUnit runs the `read` command for one work unit a prior Plan call
// returned, threading unit through ReadParams.Unit so the plugin knows
// which piece of the stream to fetch. Identical to Read otherwise —
// kept as a separate method rather than adding a parameter to Read so
// every existing caller of Read (today, every source/sink plugin
// invocation in the codebase) is untouched by this addition.
func (r *Runner) ReadUnit(ctx context.Context, cfg Config, stream string, state map[string]any, unit map[string]any) (*RunResult, error) {
	payload, err := json.Marshal(ReadParams{Config: cfg, Stream: stream, State: state, Unit: unit, Connections: r.connections})
	if err != nil {
		return nil, fmt.Errorf("marshal read params: %w", err)
	}
	return r.Run(ctx, CmdRead, payload, nil)
}

// Write runs the `write` command for a stream and gives the plugin the rows
// of input as records.
func (r *Runner) Write(ctx context.Context, cfg Config, stream string, input *common.DataSet) error {
	_, err := r.runWithRecords(ctx, CmdWrite, WriteParams{Config: cfg, Stream: stream, Connections: r.connections}, input)
	return err
}

// Transform runs the `transform` command and returns the records the plugin
// makes from the rows of input.
func (r *Runner) Transform(ctx context.Context, cfg Config, input *common.DataSet) (*RunResult, error) {
	return r.runWithRecords(ctx, CmdTransform, TransformParams{Config: cfg, Connections: r.connections}, input)
}

// Action runs the `run` command and returns the records the plugin answers
// with, or its request to wait. input is nil for a node without one.
func (r *Runner) Action(ctx context.Context, params RunParams, input *common.DataSet) (*RunResult, error) {
	res, err := r.runWithRecords(ctx, CmdRun, params, input)
	if err != nil || res.Wait == nil {
		return res, err
	}
	switch {
	case !params.Run.CanWait:
		return res, fmt.Errorf("plugin %s run: it asked to wait, which this host does not offer (run.can_wait)", r.manifest.Name)
	case len(res.Records) > 0:
		return res, fmt.Errorf("plugin %s run: it returned records and asked to wait: an action has its output when it is done", r.manifest.Name)
	}
	return res, nil
}

// Stop runs the `stop` command of an action that waits.
func (r *Runner) Stop(ctx context.Context, params RunParams) error {
	_, err := r.runWithRecords(ctx, CmdStop, params, nil)
	return err
}

// Validate runs the `validate` command and returns what is wrong with nodes.
func (r *Runner) Validate(ctx context.Context, nodes []extensions.NodeConfig) ([]extensions.NodeProblem, error) {
	res, err := r.runWithRecords(ctx, CmdValidate, ValidateParams{Nodes: nodes}, nil)
	if res == nil {
		return nil, err
	}
	return res.Problems, err
}

func (r *Runner) runWithRecords(ctx context.Context, cmd Command, params any, input *common.DataSet) (*RunResult, error) {
	header, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("marshal %s params: %w", cmd, err)
	}
	var records io.Reader
	if input != nil {
		// They go through a pipe, so they are not all in memory again.
		pr, pw := io.Pipe()
		// A call that ends without reading every record would leave the
		// writer waiting for a reader.
		defer pr.Close()
		go func() { pw.CloseWithError(writeRecords(pw, input)) }()
		records = pr
	}
	result, err := r.Run(ctx, cmd, header, records)
	if err != nil {
		return result, err
	}
	if result.Status == "error" {
		return result, fmt.Errorf("plugin %s %s: %s", r.manifest.Name, cmd, result.Message)
	}
	return result, nil
}

// Spec runs the `spec` command — no stdin, plugin just prints its
// manifest JSON to stdout. Used at install time to snapshot what the
// plugin declares it can do. The host validates the result against
// the on-disk manifest to catch drift between a plugin's build-time
// capabilities and its declared manifest.
//
// Returns the raw JSON bytes so the caller can do their own comparison.
func (r *Runner) Spec(ctx context.Context) ([]byte, error) {
	// Bypass the JSONL decoder — `spec` emits a single JSON object, not
	// a line-delimited stream. Run exec directly.
	ctx, cancel := r.invocationContext(ctx)
	defer cancel()
	out, err := r.command(ctx, CmdSpec).Output()
	if err != nil {
		return nil, fmt.Errorf("plugin %s spec: %w", r.manifest.Name, err)
	}
	return out, nil
}

// pluginEnv is the environment a plugin starts with. A plugin is third-party
// code, so it gets what other such code gets (codeexec.AllowlistedEnv): a
// baseline that finds an interpreter, the network settings below, and the
// names the operator lists in BROKOLI_PLUGIN_PASS_ENV. The server's own keys
// never reach it.
//
// A plugin talks to the outside, so it also gets the variables that say how:
// without them it fails behind a proxy or a private certificate authority.
func pluginEnv() []string {
	return codeexec.AllowlistedEnv("BROKOLI_PLUGIN_PASS_ENV",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
		"http_proxy", "https_proxy", "no_proxy", "all_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS",
		"PYTHONIOENCODING")
}
