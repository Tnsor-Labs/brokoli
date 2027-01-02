package engine

import (
	"context"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
)

// scriptOutput takes the lines that a script prints, one at a time while it
// runs. It can be called from more than one goroutine.
type scriptOutput func(level models.LogLevel, line string)

type scriptOutputKey struct{}

// withScriptOutput makes the scripts that run under the returned context give
// out their lines. It is in the context because the functions that run a script
// are several layers below the one that has a log.
func withScriptOutput(ctx context.Context, out scriptOutput) context.Context {
	return context.WithValue(ctx, scriptOutputKey{}, out)
}

// withScriptLog writes what scripts print to the run's log. source is what each
// line starts with, and budget is the node's: an endless loop that prints must
// not fill the metadata store.
func (r *Runner) withScriptLog(ctx context.Context, nodeID, source string, budget *logBudget) context.Context {
	return withScriptOutput(ctx, func(level models.LogLevel, line string) {
		if budget.take() {
			// Masked before it is cut, or half a secret would stay.
			r.log(nodeID, level, "%s: %s", source, cutLine(r.redact(line)))
		}
	})
}

// scriptTail is how many of a script's last lines its error has.
const scriptTail = 100

// scriptPrinted hands on what a script prints and keeps the end of it.
type scriptPrinted struct {
	out  scriptOutput
	last []string
}

func newScriptPrinted(ctx context.Context) *scriptPrinted {
	out, _ := ctx.Value(scriptOutputKey{}).(scriptOutput)
	return &scriptPrinted{out: out}
}

func (p *scriptPrinted) keep(level models.LogLevel, line string) {
	if p.last = append(p.last, line); len(p.last) > scriptTail {
		p.last = p.last[1:]
	}
	p.pass(level, line)
}

// pass hands a line on without keeping it.
func (p *scriptPrinted) pass(level models.LogLevel, line string) {
	if p.out == nil || strings.TrimSpace(line) == "" {
		return
	}
	switch level {
	case models.LogLevelDebug, models.LogLevelInfo, models.LogLevelWarning, models.LogLevelError:
	default: // the worker says it, and the script runs in the worker
		level = models.LogLevelInfo
	}
	p.out(level, line)
}

func (p *scriptPrinted) String() string { return strings.Join(p.last, "\n") }

// cutLine limits a line as lineWriter does.
func cutLine(line string) string {
	if len(line) <= maxOutputLineBytes {
		return line
	}
	return strings.ToValidUTF8(line[:maxOutputLineBytes], "") + lineCut
}

// scriptStdout is the standard output of a script with a process of its own.
// The wrapper prints a small result as the last line of it, so a line that may
// be one waits until it is known not to be.
type scriptStdout struct {
	lineWriter
	printed *scriptPrinted
	held    string
}

func newScriptStdout(printed *scriptPrinted) *scriptStdout {
	s := &scriptStdout{printed: printed}
	s.emit = func(line string) {
		s.release()
		if strings.HasPrefix(line, "{") {
			s.held = line
			return
		}
		printed.pass(models.LogLevelInfo, line)
	}
	return s
}

func (s *scriptStdout) release() {
	s.printed.pass(models.LogLevelInfo, s.held)
	s.held = ""
}
