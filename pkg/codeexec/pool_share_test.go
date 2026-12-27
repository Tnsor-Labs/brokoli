//go:build unix

package codeexec

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const doNothing = `output_data = {"columns": columns, "rows": rows}`

// smallPool returns a pool of one worker, and a function that runs a script
// in it for a tenant.
func smallPool(t *testing.T, queue bool) (*Pool, func(ctx context.Context, tenant, script string) (*Result, error)) {
	t.Helper()
	p := testPool(t)
	p.maxWorkers, p.queueAtCap, p.takeOverAfter = 1, queue, 0
	dir := t.TempDir()
	return p, func(ctx context.Context, tenant, script string) (*Result, error) {
		out, err := os.CreateTemp(dir, "*.ndjson")
		if err != nil {
			return nil, err
		}
		_ = out.Close()
		return p.Exec(WithTenant(ctx, tenant), inlineReq(script, []map[string]any{{"a": float64(1)}}, out.Name()))
	}
}

// A tenant that has stopped using its workers must not keep the others from
// having one: they would pay for a new interpreter with every script.
func TestAnIdleWorkerGivesWayToAnotherTenant(t *testing.T) {
	p, run := smallPool(t, false)
	p.overflowWait = 20 * time.Second
	if _, err := run(t.Context(), "a", doNothing); err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	for i := range 3 {
		res, err := run(t.Context(), "b", doNothing)
		if err != nil {
			t.Fatal(err)
		}
		if res.Meta.Warm != (i > 0) {
			t.Errorf("script %d of b: warm is %v", i, res.Meta.Warm)
		}
	}
	if took := time.Since(begin); took > 15*time.Second {
		t.Errorf("took %s, so it waited for a worker that nobody uses", took)
	}
	if p.WorkerBoots() != 2 {
		t.Errorf("%d interpreters started, want one for each tenant", p.WorkerBoots())
	}
}

// A worker that is only between two scripts is in use.
func TestABusyTenantKeepsItsWorker(t *testing.T) {
	p, run := smallPool(t, false)
	p.takeOverAfter = time.Hour
	for i, tenant := range []string{"a", "b", "a"} {
		res, err := run(t.Context(), tenant, doNothing)
		if err != nil {
			t.Fatal(err)
		}
		if res.Meta.Warm != (i == 2) {
			t.Errorf("script %d, of %s: warm is %v", i, tenant, res.Meta.Warm)
		}
	}
}

// The worker that goes is the one that nobody has used for the longest.
func TestTheWorkerUnusedTheLongestGoes(t *testing.T) {
	p, run := smallPool(t, false)
	p.maxWorkers = 2
	for i, c := range []struct {
		tenant string
		warm   bool
	}{{"a", false}, {"b", false}, {"a", true}, {"c", false}, {"a", true}, {"b", false}} {
		res, err := run(t.Context(), c.tenant, doNothing)
		if err != nil {
			t.Fatal(err)
		}
		if res.Meta.Warm != c.warm {
			t.Errorf("script %d, of %s: warm is %v", i, c.tenant, res.Meta.Warm)
		}
	}
	if len(p.live) != 2 || p.total != 2 {
		t.Errorf("%d workers, counted as %d, want 2", len(p.live), p.total)
	}
}

func TestReapRetiresOnlyWhatIsUnused(t *testing.T) {
	p, run := smallPool(t, false)
	p.maxWorkers = 3
	count := func() (idle, total int) {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, workers := range p.idle {
			idle += len(workers)
		}
		return idle, p.total
	}
	var cutoff time.Time
	for _, tenant := range []string{"a", "b", "c"} {
		if tenant == "c" {
			cutoff = time.Now()
		}
		if _, err := run(t.Context(), tenant, doNothing); err != nil {
			t.Fatal(err)
		}
	}
	if !p.reap(cutoff) {
		t.Error("an open pool says it is closed")
	}
	if idle, total := count(); idle != 1 || total != 1 {
		t.Errorf("%d idle of %d, want only that of c", idle, total)
	}
	if res, err := run(t.Context(), "c", doNothing); err != nil || !res.Meta.Warm {
		t.Errorf("c lost its worker: %v", err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		p.mu.Lock()
		live := len(p.live)
		p.mu.Unlock()
		if live == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d workers are left", live)
		}
	}
	p.Close()
	if p.reap(cutoff) {
		t.Error("a closed pool says it is open")
	}
}

// With BROKOLI_CODE_POOL_QUEUE=1 nothing but a free worker ends the wait.
func TestAQueuedScriptIsNotForgotten(t *testing.T) {
	t.Run("behind the idle worker of another tenant", func(t *testing.T) {
		_, run := smallPool(t, true)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		for _, tenant := range []string{"a", "b", "a"} {
			if _, err := run(ctx, tenant, doNothing); err != nil {
				t.Fatalf("the script of %s: %v", tenant, err)
			}
		}
	})
	t.Run("behind one that gave up", func(t *testing.T) {
		p, run := smallPool(t, true)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		done := make(chan error, 3)
		start := func(ctx context.Context, script string, waiting int) {
			go func() {
				_, err := run(ctx, "a", script)
				done <- err
			}()
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
				p.mu.Lock()
				ready := p.total == 1 && len(p.waiters) == waiting
				p.mu.Unlock()
				if ready {
					return
				}
			}
			t.Fatalf("there are not %d scripts waiting", waiting)
		}
		start(ctx, "import time; time.sleep(2)\n"+doNothing, 0)
		impatient, giveUp := context.WithCancel(ctx)
		start(impatient, doNothing, 1)
		start(ctx, doNothing, 2)
		giveUp()
		if err := <-done; err == nil {
			t.Fatal("the cancelled script ended first, and well")
		}
		for range 2 {
			if err := <-done; err != nil {
				t.Errorf("a script that waited its turn: %v", err)
			}
		}
	})
}

// The folder of a pool is the only one it may delete.
func TestCloseLeavesOtherFilesAlone(t *testing.T) {
	tmp := t.TempDir()
	mine := filepath.Join(tmp, "somebody-elses-file")
	if err := os.WriteFile(mine, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	if err := os.Chmod(tmp, 0o500); err != nil { // the pool cannot make a folder of its own
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(tmp, 0o700) })
	NewPool().Close()
	if _, err := os.Stat(mine); err != nil {
		t.Error("Close deleted a file that is not the pool's:", err)
	}
}

func TestCloseLeavesNothingBehind(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	if _, err := WrapperPath(); err != nil { // shared by all, and stays
		t.Fatal(err)
	}
	before, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := smallPool(t, false)
	pidFile := filepath.Join(t.TempDir(), "pid")
	ended := make(chan error, 1)
	go func() {
		_, err := p.Exec(t.Context(), inlineReq("import os, time\nopen("+strconv.Quote(pidFile)+", 'w').write(str(os.getpid()))\ntime.sleep(60)\n"+doNothing,
			nil, filepath.Join(t.TempDir(), "o.ndjson")))
		ended <- err
	}()
	pid := 0
	for deadline := time.Now().Add(15 * time.Second); pid == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		raw, _ := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
	}
	if pid == 0 {
		t.Fatal("the script did not start")
	}
	p.Close()
	select {
	case err := <-ended:
		if err == nil {
			t.Error("the script that Close stopped ended well")
		}
	case <-time.After(10 * time.Second):
		t.Error("the script goes on after Close")
	}
	for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("its process is still there")
		}
	}
	after, err := os.ReadDir(tmp)
	if err != nil || len(after) > len(before) {
		t.Errorf("left %v, %v", after, err)
	}
}

// An interpreter that does not start must not use up a place for good.
func TestAWorkerThatDoesNotStartGivesItsPlaceBack(t *testing.T) {
	p, run := smallPool(t, true)
	req := inlineReq(doNothing, nil, filepath.Join(t.TempDir(), "o.ndjson"))
	req.Interpreter = "/bin/false"
	if _, err := p.Exec(t.Context(), req); err == nil {
		t.Fatal("/bin/false ran a script")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if _, err := run(ctx, "a", doNothing); err != nil {
		t.Error("after a worker that did not start:", err)
	}
}

func TestNoWorkerStartsAfterClose(t *testing.T) {
	p, run := smallPool(t, false)
	slow := filepath.Join(t.TempDir(), "slow-python")
	started := slow + ".started"
	if err := os.WriteFile(slow, []byte("#!/bin/sh\ntouch "+started+"\nsleep 1\nexec python3 \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() {
		req := inlineReq(doNothing, nil, filepath.Join(t.TempDir(), "o.ndjson"))
		req.Interpreter = slow
		_, err := p.Exec(t.Context(), req)
		ended <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker did not start")
		}
	}
	// Only the first half of Close, which has seen no worker to end. The other
	// half removes the socket, and most workers fail on that already.
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	if err := <-ended; !errors.Is(err, errPoolClosed) {
		t.Errorf("a worker that was starting when the pool closed: %v", err)
	}
	if len(p.live) != 0 {
		t.Errorf("%d workers are left", len(p.live))
	}
	if _, err := run(t.Context(), "a", doNothing); !errors.Is(err, errPoolClosed) {
		t.Errorf("a script after Close: %v", err)
	}
}

// Nobody else wakes a script in the queue, so there every unused worker gives
// way at once.
func TestTheQueueTakesAnyUnusedWorker(t *testing.T) {
	for queue, want := range map[string]time.Duration{"1": 0, "": time.Second} {
		t.Setenv("BROKOLI_CODE_POOL_QUEUE", queue)
		if p := NewPool(); p.takeOverAfter != want || p.queueAtCap != (queue == "1") {
			t.Errorf("queue %q: takes over after %s, queues: %v", queue, p.takeOverAfter, p.queueAtCap)
		}
	}
}

// The folder of a worker has its scripts, and goes with it: a server runs for
// longer than any of them.
func TestAWorkerTakesItsFolderWithIt(t *testing.T) {
	p, run := smallPool(t, false)
	p.maxExecs = 1
	for range 2 {
		if _, err := run(t.Context(), "a", doNothing); err != nil {
			t.Fatal(err)
		}
	}
	if left, err := os.ReadDir(p.sockDir); err != nil || len(left) != 0 {
		t.Errorf("two workers that have ended left %v, %v", left, err)
	}
}

// CloseGlobalPool is for the end of a process, so this one starts another.
func TestCloseGlobalPoolLeavesOnlyWhatIsShared(t *testing.T) {
	if os.Getenv("BROKOLI_TEST_CLOSE_GLOBAL_POOL") == "1" {
		path, err := JSWrapperPath()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
		req := inlineReq(doNothing, nil, filepath.Join(t.TempDir(), "o.ndjson"))
		if _, err := GlobalPool().Exec(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		CloseGlobalPool()
		return
	}
	tmp, err := os.MkdirTemp("", "gp") // short, for the path of a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	cmd := exec.Command(os.Args[0], "-test.run=^TestCloseGlobalPoolLeavesOnlyWhatIsShared$")
	cmd.Env = append(os.Environ(), "BROKOLI_TEST_CLOSE_GLOBAL_POOL=1", "TMPDIR="+tmp)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	left, err := os.ReadDir(tmp)
	if err != nil || len(left) != 1 || !strings.HasPrefix(left[0].Name(), "brokoli-pywrapper-") {
		t.Errorf("left %v, %v, want only the files of the Python wrapper", left, err)
	}
}
