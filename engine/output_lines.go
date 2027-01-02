package engine

import (
	"bytes"
	"strings"
	"sync"

	"github.com/Tnsor-Labs/brokoli/models"
)

// maxOutputLineBytes and maxOutputLogLines bound what one node's command or
// task prints. It goes to the run log, a row per line: a command that prints a
// generated file or loops forever must not fill the metadata store.
// Beyond the limits the output is still read -- a command blocked on a
// full pipe would never finish -- but no longer logged.
const maxOutputLineBytes = 16 << 10

// lineCut is at the end of a line that was longer than that.
const lineCut = " ... [line truncated]"

// maxOutputLogLines is a variable so tests can lower it.
var maxOutputLogLines = 10000

// logOutputLine writes one output line to the run log, within the node's
// budget.
func (r *Runner) logOutputLine(nodeID string, level models.LogLevel, prefix, line string, budget *logBudget) {
	if line == "" || r.store == nil || r.run == nil {
		return
	}
	if !budget.take() {
		return
	}
	r.log(nodeID, level, "[%s] %s", prefix, line)
}

// logDroppedLines says so if the node printed more than its budget.
func (r *Runner) logDroppedLines(nodeID string, budget *logBudget) {
	if budget.dropped > 0 && r.store != nil && r.run != nil {
		r.log(nodeID, models.LogLevelWarning, "%d further output lines were not logged (the limit is %d lines per node)", budget.dropped, maxOutputLogLines)
	}
}

type logBudget struct {
	mu        sync.Mutex
	remaining int
	dropped   int
}

func (b *logBudget) take() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.remaining <= 0 {
		b.dropped++
		return false
	}
	b.remaining--
	return true
}

// lineWriter splits a stream into lines for emit. It never refuses a
// write: a writer that errors stops exec's copy, and a command writing
// into a pipe nobody reads blocks until the node times out. A line longer
// than maxOutputLineBytes is cut there and the rest of it discarded.
type lineWriter struct {
	emit      func(string)
	tail      int
	buf       []byte
	truncated bool
	last      []string
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}
		if room := maxOutputLineBytes - len(w.buf); room > 0 {
			if len(chunk) > room {
				w.buf = append(w.buf, chunk[:room]...)
				w.truncated = true
			} else {
				w.buf = append(w.buf, chunk...)
			}
		} else if len(chunk) > 0 {
			w.truncated = true
		}
		if i < 0 {
			break
		}
		w.line()
		p = p[i+1:]
	}
	return n, nil
}

func (w *lineWriter) line() {
	text := strings.TrimRight(string(w.buf), "\r")
	if w.truncated {
		text += lineCut
	}
	w.buf, w.truncated = w.buf[:0], false
	if w.tail > 0 && text != "" {
		w.last = append(w.last, text)
		if len(w.last) > w.tail {
			w.last = w.last[1:]
		}
	}
	w.emit(text)
}

// flush emits a final line that had no newline.
func (w *lineWriter) flush() {
	if len(w.buf) > 0 || w.truncated {
		w.line()
	}
}

func (w *lineWriter) tailText() string {
	return strings.Join(w.last, "\n")
}
