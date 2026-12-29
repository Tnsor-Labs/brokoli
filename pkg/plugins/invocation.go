package plugins

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"syscall"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/proctree"
)

// command prepares a call of the plugin.
//
// It runs in the plugin's own directory: interpreted payloads find their
// entrypoint and vendored modules relative to it.
//
// At the end of ctx the plugin and what it spawned get SIGTERM, so that they can
// close their connections, and after terminationGrace the plugin is killed. The
// caller sees to the rest: what it spawned, and the pipes that it reads itself.
func (r *Runner) command(ctx context.Context, cmd Command) *exec.Cmd {
	proc := exec.CommandContext(ctx, r.manifest.BinaryPath(), append(slices.Clone(r.manifest.Args), string(cmd))...)
	proc.Env = pluginEnv()
	proc.Dir = r.manifest.dir
	proctree.StopGently(proc, r.terminationGrace)
	return proc
}

// log hands a line of the plugin to the LogHandler, if there is one.
func (r *Runner) log(level LogLevel, msg string) {
	if r.LogHandler != nil {
		r.LogHandler(level, msg)
	}
}

// logStderr logs every line the plugin writes to stderr. A plugin that wants
// levels sends MsgLog on stdout instead.
func (r *Runner) logStderr(stderr io.Reader) {
	sc := bufio.NewScanner(stderr)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	for sc.Scan() {
		r.log(LogInfo, sc.Text())
	}
	if errors.Is(sc.Err(), bufio.ErrTooLong) {
		// Keep reading, or the pipe fills and the plugin blocks on its next
		// write for ever.
		r.log(LogWarn, "a line on the plugin's stderr is too long, and the rest of it is not logged")
		_, _ = io.Copy(io.Discard, stderr)
	}
}

// isClosedPipe reports whether a write failed because the plugin no longer reads.
func isClosedPipe(err error) bool {
	return errors.Is(err, syscall.EPIPE) || errors.Is(err, os.ErrClosed)
}

// feed writes the header line and then the records, if there are any, and
// closes stdin to tell the plugin that this is all.
func feed(stdin io.WriteCloser, header []byte, records io.Reader) error {
	defer stdin.Close()
	if len(header) > 0 {
		if header[len(header)-1] != '\n' {
			header = append(slices.Clip(header), '\n')
		}
		_, err := stdin.Write(header)
		if records == nil && isClosedPipe(err) {
			// The plugin did not need its settings and closed its input or
			// ended. Its exit status says whether that is a failure, as in
			// os/exec. With records to follow it is one: they were not read.
			return nil
		}
		if err != nil {
			return fmt.Errorf("write stdin header: %w", err)
		}
	}
	if records != nil {
		if _, err := io.Copy(stdin, records); err != nil {
			return fmt.Errorf("write stdin body: %w", err)
		}
	}
	return nil
}

// answer collects what the plugin writes to stdout.
type answer struct {
	runner *Runner
	cmd    Command
	result RunResult
	seen   map[string]bool // the columns so far
	err    error           // the first one the plugin reported
}

func (a *answer) take(m Message) error {
	res := &a.result
	switch m.Type {
	case MsgRecord:
		if m.Data != nil {
			res.Records = append(res.Records, m.Data)
			for _, col := range m.newColumns(a.seen) {
				a.seen[col] = true
				res.Columns = append(res.Columns, col)
			}
		}
	case MsgState:
		if m.Value != nil {
			res.State = m.Value
		}
	case MsgProgress:
		if m.Progress != nil {
			res.LastProgress = m.Progress
			if a.runner.ProgressHandler != nil {
				a.runner.ProgressHandler(*m.Progress)
			}
		}
	case MsgStream:
		if m.Stream != nil {
			res.Streams = append(res.Streams, *m.Stream)
		}
	case MsgWorkUnit:
		if m.WorkUnit != nil {
			res.WorkUnits = append(res.WorkUnits, *m.WorkUnit)
		}
	case MsgLog:
		a.runner.log(cmp.Or(m.Level, LogInfo), m.Message)
	case MsgStatus:
		res.Status, res.Message = m.StatusCode, m.Message
	case MsgWait:
		wait, err := m.wait(a.cmd)
		if err != nil {
			a.err = cmp.Or(a.err, err)
			return nil
		}
		res.Wait = wait
	case MsgProblem:
		res.Problems = append(res.Problems, extensions.NodeProblem{
			NodeID: m.NodeID, Message: m.Message, Warning: m.Level == LogWarn,
		})
	case MsgError:
		a.err = cmp.Or(a.err, errors.New(m.Message))
		a.runner.log(LogError, m.Message)
	}
	return nil
}

// failure returns why a call failed, or nil. Often several things went wrong at
// once, and one is the reason for the others, so the order matters: reported is
// what the plugin said, fed gives the error of its stdin, decode is the one of
// its stdout, and exit its exit status.
func (r *Runner) failure(ctx context.Context, reported error, fed <-chan error, decode, exit error) error {
	if reported != nil {
		return reported
	}
	// At the end of ctx the host signals the process and closes the pipes
	// itself, and a broken pipe or "signal: killed" would blame the plugin for
	// it. A call that was done at that moment keeps its result. On a real
	// cancel exit is never nil: exec.Cmd makes Wait fail for a process that it
	// had to signal, even when that exits with 0.
	if ctx.Err() != nil && (exit != nil || decode != nil) {
		switch {
		case errors.Is(context.Cause(ctx), ErrInvocationTimeout):
			return fmt.Errorf("timed out after %s: %w", r.timeout, ErrInvocationTimeout)
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			return fmt.Errorf("timed out at the caller's deadline: %w", ctx.Err())
		}
		return errors.New("cancelled")
	}
	if err := <-fed; err != nil {
		switch {
		case !isClosedPipe(err):
			return err
		case exit == nil:
			return fmt.Errorf("it ended before it had read all its records: %w", err)
		}
		return fmt.Errorf("exit: %w", exit) // it did not read its input because it had failed
	}
	if decode != nil {
		return fmt.Errorf("decode stdout: %w", decode)
	}
	if exit != nil {
		return fmt.Errorf("exit: %w", exit)
	}
	return nil
}
