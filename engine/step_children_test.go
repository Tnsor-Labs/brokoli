//go:build unix

package engine

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// A step may start a process that lives on and holds the step's output open.
// It must keep neither the step nor its result.
func TestTheChildrenOfAStep(t *testing.T) {
	old := childGrace
	childGrace = 500 * time.Millisecond
	t.Cleanup(func() { childGrace = old })
	t.Setenv("BROKOLI_CODE_POOL", "0")
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Each starts a child that ignores SIGTERM, writes its pid, and then ends
	// or stays, too.
	python := func(pidfile, then string) string {
		return `
import signal, subprocess, time
child = subprocess.Popen(["sleep", "60"], preexec_fn=lambda: signal.signal(signal.SIGTERM, signal.SIG_IGN))
open("` + pidfile + `", "w").write(str(child.pid))
time.sleep(` + then + `)
output_data = {"columns": ["n"], "rows": [{"n": 1}]}
`
	}
	shell := func(pidfile, then string) string {
		return `(trap '' TERM; exec sleep 60) & echo $! > ` + pidfile + `; sleep ` + then
	}
	steps := map[string]func(ctx context.Context, pidfile, then string) error{
		"script": func(ctx context.Context, pidfile, then string) error {
			out, _, err := ExecuteCodeNodeContext(ctx, python(pidfile, then), nil, nil, nil, nil, 60)
			if err == nil && len(out.Rows) != 1 {
				t.Errorf("rows: %v", out.Rows)
			}
			return err
		},
		"streamed script": func(ctx context.Context, pidfile, then string) error {
			out, err := executeCodeNodeStreamed(ctx, python(pidfile, then), nil, codeInput{}, nil, nil, nil, 60, nil)
			if err == nil {
				t.Cleanup(func() { _ = os.Remove(out.outputPath) })
			}
			return err
		},
		"dataset_map": func(ctx context.Context, pidfile, then string) error {
			node := models.Node{ID: "map", Config: map[string]any{"function": map[string]any{"name": "f", "script": python(pidfile, then)}}}
			_, err := (&Runner{}).runDatasetMap(ctx, node, &common.DataSet{Columns: []string{"n"}, Rows: []common.DataRow{{"n": 1}}})
			return err
		},
		"bash": func(ctx context.Context, pidfile, then string) error {
			_, err := (&Runner{}).runBash(ctx, bashTestNode(shell(pidfile, then), ""), nil)
			return err
		},
		"dbt": func(ctx context.Context, pidfile, then string) error {
			fake := "#!/bin/sh\n" + shell(pidfile, then) + "\n"
			if err := os.WriteFile(filepath.Join(bin, "dbt"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			_, err := dbtRunner(t).runDBT(ctx, dbtNode(map[string]any{"command": "compile", "project_dir": t.TempDir()}), 0)
			return err
		},
	}
	for name, run := range steps {
		for ending, then := range map[string]string{"it ends": "0", "it is stopped": "60"} {
			t.Run(name+"/"+ending, func(t *testing.T) {
				pidfile := filepath.Join(t.TempDir(), "pid")
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				stopped := then != "0"
				if stopped {
					go func() {
						for ctx.Err() == nil {
							if pid, _ := os.ReadFile(pidfile); len(pid) > 0 {
								cancel()
							}
							time.Sleep(20 * time.Millisecond)
						}
					}()
				}
				start := time.Now()
				err := run(ctx, pidfile, then)
				if took := time.Since(start); took > 15*time.Second {
					t.Errorf("it took %s", took)
				}
				if (err != nil) != stopped {
					t.Errorf("error: %v", err)
				}
				raw, _ := os.ReadFile(pidfile)
				pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
				if convErr != nil {
					t.Fatalf("no child was started: %v", err)
				}
				for deadline := time.Now().Add(3 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
					if time.Now().After(deadline) {
						_ = syscall.Kill(pid, syscall.SIGKILL)
						t.Fatal("the child outlived the step")
					}
				}
			})
		}
	}
}
