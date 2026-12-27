package engine

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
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

// Few rows go through stdin and many through a file, and a script must not see
// a difference.
func TestAOneShotScriptKeepsTypesAndColumns(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	t.Setenv("BROKOLI_CODE_POOL", "0")
	const script = `
print("a line of its own")
print(params["who"], *columns, file=sys.stderr)
for r in rows:
    r["next"] = r["id"] + 1
output_data = {"columns": ["z", "next", "id", "raw"], "rows": rows}
`
	for _, n := range []int{2, fileModeThreshold} {
		t.Run(fmt.Sprint(n, " rows"), func(t *testing.T) {
			in := &common.DataSet{Columns: []string{"id", "z", "raw"}}
			for i := range n {
				in.Rows = append(in.Rows, common.DataRow{"id": int64(1<<53 + 1 + i), "z": nil, "raw": common.Binary([]byte{0xff, byte(i)})})
			}
			out, stderr, err := ExecuteCodeNode(script, in, nil, map[string]string{"who": "me"}, nil, 60)
			if err != nil || stderr != "me id z raw" {
				t.Fatalf("stderr %q, %v", stderr, err)
			}
			if !slices.Equal(out.Columns, []string{"z", "next", "id", "raw"}) || len(out.Rows) != n {
				t.Fatalf("%d rows of %v", len(out.Rows), out.Columns)
			}
			if got, want := fmt.Sprint(out.Rows[1]), fmt.Sprint(common.DataRow{"id": int64(1<<53 + 2), "next": int64(1<<53 + 3), "z": nil, "raw": common.Binary([]byte{0xff, 1})}); got != want {
				t.Errorf("row %s, want %s", got, want)
			}
		})
	}
	t.Run("no rows come back", func(t *testing.T) {
		out, _, err := ExecuteCodeNode("print('nothing today')\noutput_data = {'columns': ['a'], 'rows': []}", nil, nil, nil, nil, 60)
		if err != nil || len(out.Rows) != 0 || !slices.Equal(out.Columns, []string{"a"}) {
			t.Errorf("%+v, %v", out, err)
		}
	})
	t.Run("what cannot be sent is an error", func(t *testing.T) {
		in := &common.DataSet{Columns: []string{"f"}, Rows: make([]common.DataRow, fileModeThreshold)}
		in.Rows[0] = common.DataRow{"f": func() {}}
		if out, _, err := ExecuteCodeNode(script, in, nil, nil, nil, 60); err == nil || !strings.Contains(err.Error(), "stage code input") {
			t.Errorf("%v, %v", out, err)
		}
	})
}

// What a node says about its interpreter holds without the warm pool, too, and
// a run leaves nothing in the temporary folder.
func TestAOneShotScriptRunsAsItsNodeSays(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	t.Setenv("BROKOLI_CODE_POOL", "0")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	other := filepath.Join(t.TempDir(), "other-python")
	if err := os.WriteFile(other, []byte("#!/bin/sh\nVIA=other exec "+python+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := map[string]any{"python_path": other, "max_cpu_seconds": float64(77)}
	const script = `
import os, resource
row = {"via": os.environ.get("VIA"), "cpu": resource.getrlimit(resource.RLIMIT_CPU)[0], "table": parameters["table"]}
output_data = {"columns": list(row), "rows": [row]}
`
	out, _, err := ExecuteCodeNode(script, nil, config, nil, map[string]any{"table": "orders"}, 60)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(out.Rows), fmt.Sprint([]common.DataRow{{"via": "other", "cpu": int64(77), "table": "orders"}}); got != want {
		t.Errorf("%s, want %s", got, want)
	}
	// The wrapper itself is kept for the next script.
	left, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range left {
		if !strings.HasPrefix(entry.Name(), "brokoli-pywrapper-") {
			t.Errorf("left behind: %s", entry.Name())
		}
	}
}
