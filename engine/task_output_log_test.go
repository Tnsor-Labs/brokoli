package engine

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

// What a task prints is in the run's log, line by line, in every language.
func TestWhatATaskPrintsIsLogged(t *testing.T) {
	want := []string{"[task] café", "[task] to stderr", "[task] no newline"}
	for name, run := range map[string]func(t *testing.T, e *taskTestEngine) string{
		"python": func(t *testing.T, e *taskTestEngine) string {
			skipIfNoPython3(t)
			return e.bundle(t, "import sys\ndef run(**kw):\n    print('caf\\u00e9\\n')\n    print('to stderr', file=sys.stderr)\n    print('no newline', end='')\n    return 1\n")
		},
		"node": func(t *testing.T, e *taskTestEngine) string {
			if _, err := exec.LookPath("node"); err != nil {
				t.Skip("node not on PATH")
			}
			return e.nodeBundle(t, "export function run() {\n  console.log('caf\\u00e9\\n');\n  console.error('to stderr');\n  process.stdout.write('no newline');\n  return 1;\n}\n")
		},
		"jvm": func(t *testing.T, e *taskTestEngine) string {
			t.Setenv("LC_ALL", "C")
			return e.jvmBundle(t, "FixtureTask", "public final class FixtureTask {\n    public static Object run() {\n        System.out.println(\"caf\\u00e9\\n\");\n"+
				"        System.err.println(\"to stderr\");\n        System.out.print(\"no newline\");\n        return 1;\n    }\n}\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTaskEngine(t)
			got, err := e.runPipeline(t, "prints-"+name, run(t, e), nil)
			if err != nil || got.Status != models.RunStatusSuccess {
				t.Fatalf("run %+v, %v", got, err)
			}
			if lines := e.taskLines(t, got.ID); !slices.Equal(lines, want) {
				t.Errorf("logged %q, want %q", lines, want)
			}
		})
	}
}

// A task that prints without end does not fill the store.
func TestTheLinesOfATaskAreLimited(t *testing.T) {
	skipIfNoPython3(t)
	prev := maxOutputLogLines
	maxOutputLogLines = 5
	t.Cleanup(func() { maxOutputLogLines = prev })
	e := newTaskEngine(t)
	run, err := e.runPipeline(t, "prints-much", e.bundle(t, "def run(**kw):\n    for i in range(50): print(i)\n    return 1\n"), nil)
	if err != nil || run.Status != models.RunStatusSuccess {
		t.Fatalf("run %+v, %v", run, err)
	}
	if lines := e.taskLines(t, run.ID); len(lines) != 5 {
		t.Errorf("logged %q, want 5 lines", lines)
	}
	logs, err := e.s.GetLogs(run.ID)
	if err != nil || !slices.ContainsFunc(logs, func(l models.LogEntry) bool {
		return strings.Contains(l.Message, "45 further output lines were not logged")
	}) {
		t.Errorf("no word of the 45 other lines: %+v, %v", logs, err)
	}
}

// taskLines is what the task of a run printed.
func (e *taskTestEngine) taskLines(t *testing.T, runID string) []string {
	t.Helper()
	logs, err := e.s.GetLogs(runID)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range logs {
		if strings.HasPrefix(l.Message, "[task] ") {
			lines = append(lines, l.Message)
		}
	}
	return lines
}
