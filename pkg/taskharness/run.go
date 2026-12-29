package taskharness

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/proctree"
)

const (
	defaultHandshakeTimeout = 10 * time.Second
	defaultTerminationGrace = 5 * time.Second
	stderrTailBytes         = 8 * 1024
)

// Options configures one harness invocation. Zero-value HandshakeTimeout
// and TerminationGrace fall back to their documented defaults.
type Options struct {
	// Command is the argv used to launch the harness process, e.g.
	// {"/usr/bin/python3", "/path/to/pyharness/harness.py"}.
	Command []string
	Dir     string
	Env     []string

	// Prepare, when set, adjusts the command just before it starts: the
	// engine uses it to start the harness as the task's tenant's own user
	// (pkg/runas).
	Prepare func(*exec.Cmd)

	// Rlimits bounds the harness process the same way a code node is
	// bounded today (reusing pkg/proctree's rlimit primitive, ADR-029) —
	// the trusted-profile resource baseline this phase reuses rather
	// than reimplements.
	Rlimits proctree.Rlimits

	// HandshakeTimeout bounds how long the harness has to send ready
	// before Run gives up and reports a runtime_protocol failure.
	// Defaults to 10s.
	HandshakeTimeout time.Duration

	// TerminationGrace bounds both how long a cancelled harness has to
	// reply cancel_ack and exit, and how long any other terminating path
	// (handshake timeout, protocol violation) waits before Run escalates
	// from SIGTERM to SIGKILL. Defaults to 5s.
	TerminationGrace time.Duration
}

// Result is Run's outcome. Failure is nil exactly when the attempt
// completed successfully.
type Result struct {
	Failure *Failure
}

// stderrTail retains only the last stderrTailBytes of a harness's
// stderr, for inclusion in a synthesized failure's diagnostic message —
// stdout is reserved for protocol frames (framing doc), so stderr is
// the only place an interpreter crash's traceback would otherwise go.
type stderrTail struct {
	mu        sync.Mutex
	buf       []byte
	truncated bool
}

func (t *stderrTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(p) >= stderrTailBytes {
		t.buf = append(t.buf[:0], p[len(p)-stderrTailBytes:]...)
		t.truncated = true
		return len(p), nil
	}
	if excess := len(t.buf) + len(p) - stderrTailBytes; excess > 0 {
		copy(t.buf, t.buf[excess:])
		t.buf = t.buf[:len(t.buf)-excess]
		t.truncated = true
	}
	t.buf = append(t.buf, p...)
	return len(p), nil
}

func (t *stderrTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := strings.ToValidUTF8(string(t.buf), "�")
	if t.truncated {
		return "[harness stderr truncated to last 8 KiB]\n" + s
	}
	return s
}

type frameEvent struct {
	typ    string
	fields map[string]json.RawMessage
	err    error
}

func protocolFailure(code, format string, args ...any) *Failure {
	return &Failure{Category: FailureRuntimeProtocol, Code: code, Message: fmt.Sprintf(format, args...)}
}

// Run spawns the harness, performs the full start->ready->events->
// terminal handshake over the task-runtime/v1 protocol, waits for
// process exit, and returns the outcome. It never returns a non-nil
// error for a task or protocol failure -- those become Result.Failure.
// A non-nil error means the harness could not be run at all (spawn
// failure, bad Options).
//
// Cancellation: if ctx is done after ready has been observed, Run sends
// a protocol cancel frame and waits up to Options.TerminationGrace for
// cancel_ack (or a racing terminal frame — framing doc: "resolved by
// whichever frame the worker reads first") before escalating to
// SIGTERM/SIGKILL. If ctx is done before ready, Run terminates the
// process tree directly (the protocol has nothing to say about
// cancelling a harness that hasn't finished its handshake).
func Run(ctx context.Context, start StartFrame, opts Options, handlers Handlers) (Result, error) {
	if len(opts.Command) == 0 {
		return Result{}, fmt.Errorf("taskharness: Options.Command must not be empty")
	}
	if opts.HandshakeTimeout <= 0 {
		opts.HandshakeTimeout = defaultHandshakeTimeout
	}
	if opts.TerminationGrace <= 0 {
		opts.TerminationGrace = defaultTerminationGrace
	}
	h, err := launch(start, opts, handlers.Stderr)
	if err != nil {
		return Result{}, fmt.Errorf("taskharness: %w", err)
	}
	defer close(h.over)
	said := h.converse(ctx, handlers)
	return Result{Failure: h.finish(said)}, nil
}

// harness is one running harness process.
type harness struct {
	cmd    *exec.Cmd
	opts   Options
	stdin  io.Writer
	stderr stderrTail
	// frames has what the harness sends, and is closed when its output ends.
	frames chan frameEvent
	over   chan struct{} // closed when nobody reads frames any more
}

// ending is how the exchange with a harness ended. The zero value is a
// harness that completed its work.
type ending struct {
	failure *Failure
	// cutShort is set when Run ended the exchange, and not the harness with a
	// frame that says how its work ended. What the harness still sends then is
	// what it had written before the signal reached it.
	cutShort bool
}

// launch starts the harness and sends it the start frame. What it writes to its
// stderr goes to stderr too, if there is one.
func launch(start StartFrame, opts Options, stderr io.Writer) (*harness, error) {
	startBytes, err := encodeFrame(start)
	if err != nil {
		return nil, fmt.Errorf("encode start frame: %w", err)
	}
	cmd := exec.Command(opts.Command[0], opts.Command[1:]...) // #nosec G204 -- Command is caller-constructed (the trusted worker resolves the harness binary itself, matching pkg/plugins.Runner's own idiom)
	cmd.Dir = opts.Dir
	if opts.Env != nil {
		cmd.Env = opts.Env
	}
	if opts.Prepare != nil {
		opts.Prepare(cmd)
	}
	proctree.ConfigureProcessGroup(cmd)
	// A process that the task leaves behind in a session of its own is not
	// killed with it. It can hold stderr open, and Wait would wait for it.
	cmd.WaitDelay = opts.TerminationGrace

	h := &harness{cmd: cmd, opts: opts, frames: make(chan frameEvent), over: make(chan struct{})}
	cmd.Stderr = &h.stderr
	if stderr != nil {
		cmd.Stderr = io.MultiWriter(&h.stderr, stderr)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	h.stdin = stdin
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", opts.Command[0], err)
	}
	if err := proctree.ApplyRlimits(cmd.Process.Pid, opts.Rlimits); err != nil {
		h.kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("apply rlimits: %w", err)
	}
	if _, err := stdin.Write(startBytes); err != nil {
		h.kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("write start frame: %w", err)
	}
	go h.read(stdout)
	return h, nil
}

// read puts what the harness sends on h.frames until its output ends.
func (h *harness) read(stdout io.Reader) {
	defer close(h.frames)
	send := func(ev frameEvent) bool {
		select {
		case h.frames <- ev:
			return true
		case <-h.over:
			return false
		}
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 4096), MaxFrameLine+1)
	for scanner.Scan() {
		var ev frameEvent
		if ev.fields, ev.err = decodeFrameLine(scanner.Bytes()); ev.err == nil {
			ev.typ, ev.err = frameType(ev.fields)
		}
		if !send(ev) {
			return
		}
	}
	if err := scanner.Err(); err != nil {
		send(frameEvent{err: fmt.Errorf("read harness stdout: %w", err)})
	}
}

func (h *harness) terminate() { _ = proctree.TerminateProcessTree(h.cmd.Process) }
func (h *harness) kill()      { _ = proctree.KillProcessTree(h.cmd.Process) }

// violation ends the exchange because the harness broke the protocol.
func (h *harness) violation(code, format string, args ...any) *ending {
	h.terminate()
	return &ending{failure: protocolFailure(code, format, args...), cutShort: true}
}

// converse reads what the harness sends until one of the two ends it.
func (h *harness) converse(ctx context.Context, handlers Handlers) ending {
	handshake := time.NewTimer(h.opts.HandshakeTimeout)
	defer handshake.Stop()
	var graceOver <-chan time.Time
	cancelled, ready := ctx.Done(), false
	for {
		var end *ending
		select {
		case <-cancelled:
			cancelled = nil // handle a cancellation request at most once
			graceOver = time.After(h.opts.TerminationGrace)
			if ready {
				h.askToCancel()
			} else {
				h.terminate()
			}

		case <-graceOver:
			h.terminate()
			h.kill()
			return ending{
				failure:  &Failure{Category: FailureCancelled, Code: "cancel_grace_expired", Message: "harness did not exit within the cancellation grace period"},
				cutShort: true,
			}

		case <-handshake.C:
			end = h.violation("handshake_timeout", "harness did not send ready within %s", h.opts.HandshakeTimeout)

		case ev, ok := <-h.frames:
			switch {
			case !ok:
				// Without a signal: what it exits with can say why it stopped.
				return ending{failure: protocolFailure("exited_before_terminal", "harness closed its output before sending a terminal frame"), cutShort: true}
			case ev.err != nil:
				end = h.violation("frame_decode_error", "%v", ev.err)
			case !ready:
				end = h.greet(ev, handlers)
				ready = true
				handshake.Stop()
			default:
				end = h.handle(ev, handlers)
			}
		}
		if end != nil {
			return *end
		}
	}
}

func (h *harness) askToCancel() {
	if b, err := encodeFrame(CancelFrame{Type: "cancel", Reason: "context cancelled"}); err == nil {
		_, _ = h.stdin.Write(b)
	}
}

// greet takes the first frame, which has to be ready.
func (h *harness) greet(ev frameEvent, handlers Handlers) *ending {
	if ev.typ != "ready" {
		return h.violation("output_before_ready", "harness emitted %q before ready", ev.typ)
	}
	var r Ready
	if err := decodeInto(ev.fields, &r); err != nil {
		return h.violation("malformed_ready", "%v", err)
	}
	if handlers.OnReady != nil {
		if err := handlers.OnReady(r); err != nil {
			return h.violation("ready_rejected", "%v", err)
		}
	}
	return nil
}

// handle takes a frame after ready, and returns an ending if it is the last.
func (h *harness) handle(ev frameEvent, handlers Handlers) *ending {
	switch ev.typ {
	case "log":
		pass(ev, handlers.OnLog)
	case "progress":
		pass(ev, handlers.OnProgress)
	case "warning":
		pass(ev, handlers.OnWarning)
	case "metric":
		pass(ev, handlers.OnMetric)
	case "completed":
		return &ending{}
	case "failed":
		var f failedFrame
		if err := decodeInto(ev.fields, &f); err != nil {
			return h.violation("malformed_failed", "%v", err)
		}
		return &ending{failure: &f.Failure}
	case "cancel_ack":
		return &ending{failure: &Failure{Category: FailureCancelled, Code: "cancelled", Message: "harness acknowledged cancellation"}}
	default:
		return h.violation("unexpected_frame_type", "unexpected frame type %q", ev.typ)
	}
	return nil
}

// pass gives an event to its handler. One that is not well formed is left
// out: it only informs, and is no reason to stop the task.
func pass[T any](ev frameEvent, handler func(T)) {
	if handler == nil {
		return
	}
	var event T
	if err := decodeInto(ev.fields, &event); err == nil {
		handler(event)
	}
}

// finish waits for the process, kills it if it is still there after the grace
// period, and returns the failure of the attempt, nil if it has none.
func (h *harness) finish(said ending) *Failure {
	killed := make(chan struct{})
	timer := time.AfterFunc(h.opts.TerminationGrace, func() {
		close(killed) // before it is, so that whoever sees the exit knows
		h.kill()
	})
	defer timer.Stop()

	// The output has to be read to its end before Wait. A frame after the one
	// that ended the work is a violation, whatever that one said.
	failure := said.failure
	for frames := h.frames; frames != nil; {
		select {
		case ev, ok := <-frames:
			if !ok {
				frames = nil
			} else if ev.err == nil && !said.cutShort {
				failure = protocolFailure("frame_after_terminal", "harness emitted %q after its terminal frame", ev.typ)
			}
		case <-killed:
			frames = nil
		}
	}
	exitErr := h.cmd.Wait()
	if errors.Is(exitErr, exec.ErrWaitDelay) {
		exitErr = nil // it exited well, and left a process that holds stderr
	}

	if failure == nil && exitErr != nil {
		failure = protocolFailure("nonzero_exit_after_completed", "harness reported completed but exited with an error: %v", exitErr)
	}
	if failure == nil || failure.Category != FailureRuntimeProtocol {
		return failure
	}
	select {
	case <-killed: // by Run, so the signal says nothing about a limit
	default:
		// A generic protocol failure (most often "exited_before_terminal")
		// may really be a resource ceiling: rlimits deliver SIGXCPU/SIGKILL/
		// SIGXFSZ, which look identical to a crash unless the exit signal
		// is inspected -- mirrors engine.signalBreachError's approach for
		// code nodes, giving the same diagnostic honesty to task nodes.
		if limit := resourceLimitFailure(exitErr, h.opts.Rlimits); limit != nil {
			return limit
		}
	}
	if tail := h.stderr.String(); tail != "" {
		failure.Message += "\nharness stderr: " + tail
	}
	return failure
}
