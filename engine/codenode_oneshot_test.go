package engine

import (
	"os/exec"
	"testing"
)

// What a script with a process of its own reports when it fails.
func TestAFailedOneShotScriptSaysWhy(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	t.Setenv("BROKOLI_CODE_POOL", "0")
	const progress = "import sys, time\nprint('#PROGRESS:50:half', file=sys.stderr)\nprint('  a warning', file=sys.stderr, flush=True)\n"
	for name, c := range map[string]struct{ script, want string }{
		"it fails":       {progress + "sys.exit(3)", "script failed: exit status 3\nstderr: a warning"},
		"it is too slow": {progress + "time.sleep(30)", "script timed out after 2s"},
	} {
		t.Run(name, func(t *testing.T) {
			_, stderr, err := ExecuteCodeNode(c.script, nil, nil, nil, nil, 2)
			if err == nil {
				t.Fatal("it succeeded")
			}
			if err.Error() != c.want {
				t.Errorf("error %q, want %q", err, c.want)
			}
			if stderr != "a warning" {
				t.Errorf("stderr %q, want only the warning", stderr)
			}
		})
	}
}
