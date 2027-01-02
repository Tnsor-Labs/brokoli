package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

type scriptLine struct {
	level models.LogLevel
	text  string
}

// collectScriptLines is a context whose scripts add their lines to lines. on is
// called with each.
func collectScriptLines(ctx context.Context, on func(string)) (_ context.Context, lines func() []scriptLine) {
	var mu sync.Mutex
	var got []scriptLine
	return withScriptOutput(ctx, func(level models.LogLevel, text string) {
			mu.Lock()
			got = append(got, scriptLine{level, text})
			mu.Unlock()
			if on != nil {
				on(text)
			}
		}), func() []scriptLine {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(got)
		}
}

// The script goes on only once its first line has arrived, so it succeeds only
// if the line arrives while it runs.
func TestAScriptsLinesArriveWhileItRuns(t *testing.T) {
	const python = `
import os, sys, time
print("waiting")
until = time.time() + 20
while not os.path.exists(config["go"]):
    if time.time() > until: raise SystemExit("nobody read the line")
    time.sleep(0.01)
print('{"not": "the result"}')
print("careful", file=sys.stderr)
print("no newline", end="")
output_data = {"columns": ["n"], "rows": [{"n": 1}] if config["rows"] else []}
`
	for name, c := range map[string]struct {
		pool string
		rows bool
	}{
		"warm worker":                 {"1", true},
		"warm worker, no rows":        {"1", false},
		"process of its own":          {"0", true},
		"process of its own, no rows": {"0", false},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := exec.LookPath("python3"); err != nil {
				t.Skip("python3 not available")
			}
			t.Setenv("BROKOLI_CODE_POOL", c.pool)
			sign := filepath.Join(t.TempDir(), "go")
			ctx, lines := collectScriptLines(t.Context(), func(text string) {
				if text == "waiting" {
					_ = os.WriteFile(sign, nil, 0o644)
				}
			})
			out, _, err := ExecuteCodeNodeContext(ctx, python, nil, map[string]any{"go": sign, "rows": c.rows}, nil, nil, 60)
			if err != nil {
				t.Fatal(err)
			}
			if want := map[bool]int{true: 1}[c.rows]; len(out.Rows) != want || !slices.Equal(out.Columns, []string{"n"}) {
				t.Errorf("the output is %v %v", out.Columns, out.Rows)
			}
			got := lines()
			if got[0] != (scriptLine{models.LogLevelInfo, "waiting"}) || !slices.Contains(got, scriptLine{models.LogLevelWarning, "careful"}) {
				t.Errorf("the lines are %v", got)
			}
			if !slices.Contains(got, scriptLine{models.LogLevelInfo, `{"not": "the result"}`}) {
				t.Errorf("a printed object is missing: %v", got)
			}
			for _, l := range got {
				if strings.Contains(l.text, `"columns"`) && !strings.HasPrefix(l.text, "no newline") {
					t.Errorf("the result is in the log: %v", l)
				}
			}
		})
	}
}

func TestATypeScriptsLinesKeepTheirLevel(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	ctx, lines := collectScriptLines(t.Context(), nil)
	script := "console.log('a'); console.warn('b'); console.error('c'); output_data = {columns: ['n'], rows: []}"
	if _, _, err := ExecuteCodeNodeContext(ctx, script, nil, map[string]any{"language": "typescript"}, nil, nil, 60); err != nil {
		t.Fatal(err)
	}
	if want := []scriptLine{{models.LogLevelInfo, "a"}, {models.LogLevelWarning, "b"}, {models.LogLevelError, "c"}}; !slices.Equal(lines(), want) {
		t.Errorf("the lines are %v, want %v", lines(), want)
	}
}

// What a script printed before it was stopped is in the log, and nothing
// arrives once the step has ended.
func TestAStoppedScriptLeavesItsLines(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	for name, pool := range map[string]string{"warm worker": "1", "process of its own": "0"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("BROKOLI_CODE_POOL", pool)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx, lines := collectScriptLines(ctx, func(string) { cancel() })
			if _, _, err := ExecuteCodeNodeContext(ctx, "while True: print('again')", nil, nil, nil, nil, 60); err == nil {
				t.Fatal("it succeeded")
			}
			ended := len(lines())
			time.Sleep(50 * time.Millisecond)
			if now := len(lines()); ended == 0 || now != ended {
				t.Errorf("%d lines when it ended and %d later", ended, now)
			}
		})
	}
}

// An endless loop that prints must not fill the store or the memory.
func TestAScriptsLinesAreLimited(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	prev := maxOutputLogLines
	maxOutputLogLines = 5
	t.Cleanup(func() { maxOutputLogLines = prev })
	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "runs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.CreatePipeline(&models.Pipeline{ID: "p", Name: "p"}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRun(&models.Run{ID: "r", PipelineID: "p", Status: models.RunStatusRunning}); err != nil {
		t.Fatal(err)
	}
	const secret = "a-secret-that-the-limit-cuts"
	r := &Runner{store: st, run: &models.Run{ID: "r"}, redactions: orderSecrets(&extensions.InstanceWorkOrder{Secrets: []string{secret}})}
	node := models.Node{ID: "n", Type: models.NodeTypeCode, Config: map[string]any{
		"script": "print('x' * (16 * 1024 - 5) + '" + secret + "')\nfor i in range(1000): print(i)\noutput_data = {'columns': ['n'], 'rows': []}"}}
	if _, err := r.runCode(t.Context(), node, &common.DataSet{}); err != nil {
		t.Fatal(err)
	}
	r.flushLogs()
	logs, err := st.GetLogs("r")
	if err != nil {
		t.Fatal(err)
	}
	printed, dropped := 0, false
	for _, l := range logs {
		if strings.HasPrefix(l.Message, "python: ") {
			printed++
		}
		if len(l.Message) > maxOutputLineBytes+100 || strings.Contains(l.Message, secret[:5]) {
			t.Errorf("a line of %d bytes ends in %q", len(l.Message), l.Message[len(l.Message)-60:])
		}
		dropped = dropped || strings.Contains(l.Message, "996 further output lines were not logged")
	}
	if printed != 5 || !dropped {
		t.Errorf("%d lines are logged and dropped is %v", printed, dropped)
	}
}
