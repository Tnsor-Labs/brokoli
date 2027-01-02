package codeexec

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A warm worker serves the next script while a thread and a child process of
// the last one still print. Their lines are in neither log, and the frames of
// the next script stay whole.
func TestWhatAScriptLeftBehindPrintsNowhere(t *testing.T) {
	p := testPool(t)
	out := filepath.Join(t.TempDir(), "out.ndjson")
	leave := inlineReq(`
import os, threading, time
def chatter():
    until = time.time() + 1.5
    while time.time() < until:
        print("left behind " + "x" * 5000)
if hasattr(os, "fork") and os.fork() == 0:
    chatter()
    os._exit(0)
threading.Thread(target=chatter, daemon=True).start()
output_data = {"columns": ["n"], "rows": [{"n": 1}]}
`, nil, out)
	if _, err := p.Exec(t.Context(), leave); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		next := inlineReq("for i in range(20): print('mine')\noutput_data = {'columns': ['n'], 'rows': [{'n': 2}]}", nil, out)
		var mine, others atomic.Int32
		next.LogHandler = func(_, message string) {
			if message == "mine" {
				mine.Add(1)
			} else {
				others.Add(1)
			}
		}
		res, err := p.Exec(t.Context(), next)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Meta.Warm {
			t.Fatal("the worker is a new one, so this tests nothing")
		}
		if mine.Load() != 20 || others.Load() != 0 {
			t.Fatalf("%d lines of its own and %d of others", mine.Load(), others.Load())
		}
	}
}

// Python prints from a destructor that the collector runs in the middle of
// another print, and text that is not valid Unicode.
func TestUnusualPrints(t *testing.T) {
	p := testPool(t)
	req := inlineReq(`
import gc
class Loud:
    def __init__(self): self.me = self
    def __del__(self): print("gone")
gc.set_threshold(1)
for i in range(300):
    Loud()
    print("line", i)
print("half a pair \ud83d")
print("10%\r20%\r", end="", flush=True)
output_data = {"columns": ["n"], "rows": [{"n": 1}]}
`, nil, filepath.Join(t.TempDir(), "out.ndjson"))
	var all strings.Builder
	req.LogHandler = func(_, message string) { all.WriteString(message + "\n") }
	if _, err := p.Exec(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"line 299\n", "gone\n", "half a pair \\ud83d\n", "10%\n20%\n"} {
		if !strings.Contains(all.String(), want) {
			t.Errorf("%q is missing", want)
		}
	}
}

// A cancelled script has printed more than was read. None of it comes once Exec
// has returned: the run may have ended by then.
func TestNoLineComesAfterACancellation(t *testing.T) {
	p := testPool(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := inlineReq("while True: print('again')", nil, filepath.Join(t.TempDir(), "out.ndjson"))
	var lines atomic.Int32
	req.LogHandler = func(string, string) {
		if lines.Add(1) == 1 {
			cancel()
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := p.Exec(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("the error is %v", err)
	}
	ended := lines.Load()
	time.Sleep(100 * time.Millisecond)
	if now := lines.Load(); now != ended {
		t.Errorf("%d lines when Exec returned and %d later", ended, now)
	}
}
