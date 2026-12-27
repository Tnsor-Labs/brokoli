//go:build unix

package plugins

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
)

// The whole file is Unix-only: the fixture is a POSIX shell script and
// the orphan test probes a PID with a signal, neither of which has a
// Windows equivalent. Windows cancellation is deliberately reduced
// and is not covered here.

// slowPlugin loads the blocking fixture directly from testdata. Unlike
// setupTestPluginDir in manager_test.go there is no copy into a temp
// dir: that exists to exercise plugin *discovery*, and the runner only
// needs a manifest and an executable on disk. The exec bit is carried
// by git.
func slowPlugin(t *testing.T) *Manifest {
	t.Helper()
	man, err := LoadManifest(filepath.Join("testdata", "slow-plugin"))
	if err != nil {
		t.Fatalf("load slow-plugin manifest: %v", err)
	}
	return man
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pidfile %s: %v", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse pid %q: %v", raw, err)
	}
	return pid
}

// requireChildGone waits for the process in pidfile to end.
func requireChildGone(t *testing.T, pidfile string) {
	t.Helper()
	pid := readPIDFile(t, pidfile)
	// It was never our direct child, so we do not reap it: signal 0 asks
	// whether it lives. Ask more than once, because the kill and the reaping
	// by the system are not one step.
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if err != nil {
			t.Fatalf("probing child %d: %v", pid, err)
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL) // not into the rest of the suite
			t.Fatalf("child %d survived: the process group was not signalled", pid)
		}
	}
}

// TestRunner_Cancel_StopsBlockingPlugin is the baseline: a well-behaved
// plugin blocked in a read is stopped by SIGTERM promptly, well before
// either its own 60s sleep or the runner's timeout would have ended it.
func TestRunner_Cancel_StopsBlockingPlugin(t *testing.T) {
	runner := NewRunner(slowPlugin(t), 30*time.Second)
	runner.terminationGrace = 300 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)

	start := time.Now()
	res, err := runner.Read(ctx, Config{}, "blocking", nil)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("cancelled read returned a nil error")
	}
	// Bounded well under the fixture's sleep and the runner's timeout:
	// proves the process was signalled rather than waited out.
	if elapsed > 3*time.Second {
		t.Errorf("Run took %s to return after cancel, want well under 3s", elapsed)
	}
	// Whatever the plugin produced before it blocked is still returned —
	// Run yields (result, err), never (nil, err).
	if res == nil || len(res.Records) != 1 {
		t.Errorf("want the 1 record emitted before blocking, got %#v", res)
	}
}

// TestRunner_Cancel_KillsPluginThatIgnoresSIGTERM proves the escalation
// exists. Without it this test hangs until the runner's timeout.
func TestRunner_Cancel_KillsPluginThatIgnoresSIGTERM(t *testing.T) {
	const grace = 300 * time.Millisecond

	runner := NewRunner(slowPlugin(t), 30*time.Second)
	runner.terminationGrace = grace

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)

	start := time.Now()
	if _, err := runner.Read(ctx, Config{}, "stubborn", nil); err == nil {
		t.Fatal("cancelled read returned a nil error")
	}
	elapsed := time.Since(start)

	// It must have outlasted SIGTERM — this stream ignores it — so a
	// fast return would mean the grace period was never actually
	// applied and the test is proving nothing.
	if elapsed < grace {
		t.Errorf("returned in %s, before the %s grace period elapsed", elapsed, grace)
	}
	// And it must not have waited out the runner's 30s timeout.
	if elapsed > grace+3*time.Second {
		t.Errorf("Run took %s, want roughly the %s grace period", elapsed, grace)
	}
}

// TestRunner_Spec_KillsPluginThatIgnoresSIGTERM proves the Spec path —
// the install-time drift probe — applies the same SIGTERM-then-SIGKILL
// grace as Run. Before the fix Spec used exec.CommandContext's default
// (immediate Process.Kill), so a plugin that ignored SIGTERM was killed
// with no grace; the documented window did not apply here (#110).
// Without the fix this test cannot distinguish that, and with a plugin
// that ignores SIGTERM it would hang to the runner's timeout.
func TestRunner_Spec_KillsPluginThatIgnoresSIGTERM(t *testing.T) {
	const grace = 300 * time.Millisecond
	t.Setenv("SLOW_SPEC_HANG", "1") // make `spec` ignore SIGTERM and hold
	t.Setenv("BROKOLI_PLUGIN_PASS_ENV", "SLOW_SPEC_HANG")

	runner := NewRunner(slowPlugin(t), 30*time.Second)
	runner.terminationGrace = grace

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)

	start := time.Now()
	if _, err := runner.Spec(ctx); err == nil {
		t.Fatal("cancelled spec returned a nil error")
	}
	elapsed := time.Since(start)

	// Must outlast SIGTERM (ignored) — a faster return would mean the
	// grace was never applied and the test proves nothing.
	if elapsed < grace {
		t.Errorf("returned in %s, before the %s grace period elapsed", elapsed, grace)
	}
	// Must not have waited out the 30s runner timeout.
	if elapsed > grace+3*time.Second {
		t.Errorf("Spec took %s, want roughly cancel + the %s grace", elapsed, grace)
	}
}

// TestRunner_Cancel_KillsOrphanedChild is the process-group test: the
// plugin leaves a background child holding stdout, and cancellation has
// to reach it. Without a process group the child survives and, because
// it holds the write end of the pipe, stdout never reaches EOF.
func TestRunner_Cancel_KillsOrphanedChild(t *testing.T) {
	runner := NewRunner(slowPlugin(t), 30*time.Second)
	runner.terminationGrace = 300 * time.Millisecond

	pidfile := filepath.Join(t.TempDir(), "child.pid")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(500*time.Millisecond, cancel)

	start := time.Now()
	if _, err := runner.Read(ctx, Config{"pidfile": pidfile}, "orphan", nil); err == nil {
		t.Fatal("cancelled read returned a nil error")
	}
	elapsed := time.Since(start)

	// Bound the return before probing the PID. Without a process group
	// the orphan keeps holding stdout, so Run blocks until that child
	// exits on its own — by which time the probe below would find it
	// gone and this test would pass for the wrong reason.
	if elapsed > 3*time.Second {
		t.Fatalf("Run took %s to return after cancel — the orphan was still holding stdout", elapsed)
	}

	requireChildGone(t, pidfile)
}

// A plugin may use the time after SIGTERM to say how far it has come.
func TestRunner_Cancel_KeepsWhatThePluginSaysLast(t *testing.T) {
	runner := NewRunner(slowPlugin(t), 30*time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	time.AfterFunc(300*time.Millisecond, cancel)

	result, err := runner.Read(ctx, Config{}, "tidy", nil)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("error: %v, want one that says cancelled", err)
	}
	if result == nil || fmt.Sprint(result.State) != "map[at:1]" {
		t.Errorf("result: %+v, want the state from after SIGTERM", result)
	}
}

// SIGTERM does not end every child of a plugin, and one that is left holds the
// output open. The call has to return all the same.
func TestRunner_Cancel_ReturnsDespiteAnOrphanThatStays(t *testing.T) {
	for _, stream := range []string{"deaf", "escaped"} {
		t.Run(stream, func(t *testing.T) {
			if _, err := exec.LookPath("setsid"); err != nil && stream == "escaped" {
				t.Skip("no setsid on this machine")
			}
			runner := NewRunner(slowPlugin(t), 30*time.Second)
			runner.terminationGrace = 300 * time.Millisecond
			pidfile := filepath.Join(t.TempDir(), "child.pid")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			time.AfterFunc(500*time.Millisecond, cancel)

			start := time.Now()
			result, err := runner.Read(ctx, Config{"pidfile": pidfile}, stream, nil)
			if err == nil || !strings.Contains(err.Error(), "cancelled") {
				t.Errorf("error: %v, want one that says cancelled", err)
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("the call took %s", took)
			}
			if result == nil || len(result.Records) != 1 {
				t.Errorf("result: %+v, want the record from before the cancel", result)
			}
			if stream == "escaped" { // out of the host's reach
				_ = syscall.Kill(readPIDFile(t, pidfile), syscall.SIGKILL)
			}
			requireChildGone(t, pidfile)
		})
	}
}

// TestRunner_Cancel_ReportsCancellationNotDecodeFailure locks in that
// the host's own shutdown is not reported as plugin misbehavior. The
// runner closes the plugin's pipes on cancel, which surfaces as a read
// error inside DecodeStream — that must not reach the run log as the
// plugin emitting malformed output.
func TestRunner_Cancel_ReportsCancellationNotDecodeFailure(t *testing.T) {
	runner := NewRunner(slowPlugin(t), 30*time.Second)
	runner.terminationGrace = 300 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)

	_, err := runner.Read(ctx, Config{}, "stubborn", nil)
	if err == nil {
		t.Fatal("cancelled read returned a nil error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "cancelled") {
		t.Errorf("error %q does not report the cancellation", msg)
	}
	for _, leak := range []string{"decode stdout", "file already closed", "signal: killed"} {
		if strings.Contains(msg, leak) {
			t.Errorf("error %q leaks host-shutdown detail %q", msg, leak)
		}
	}
}

// TestRunner_Timeout_StillReportsTimeout guards the branch moved in the
// same change: a plugin that outruns the runner's timeout is still
// reported as a timeout, not as a cancellation.
func TestRunner_Timeout_StillReportsTimeout(t *testing.T) {
	runner := NewRunner(slowPlugin(t), 400*time.Millisecond)
	runner.terminationGrace = 300 * time.Millisecond

	_, err := runner.Read(context.Background(), Config{}, "blocking", nil)
	if err == nil {
		t.Fatal("read past the runner timeout returned a nil error")
	}
	if !strings.Contains(err.Error(), "timed out after 400ms") || !errors.Is(err, ErrInvocationTimeout) {
		t.Errorf("error %q does not report the runner's own timeout", err)
	}
}

// Whichever deadline is sooner is the one reported, whether or not the
// runner has a timeout of its own (#235).
func TestRunner_ReportsTheCallersDeadline(t *testing.T) {
	for _, timeout := range []time.Duration{0, 30 * time.Second} {
		runner := NewRunner(slowPlugin(t), timeout)
		runner.terminationGrace = 300 * time.Millisecond
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)

		_, err := runner.Read(ctx, Config{}, "blocking", nil)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrInvocationTimeout) {
			t.Errorf("runner timeout %s: error %v does not report the caller's deadline", timeout, err)
		}
	}
}

// The attempt owns the deadline when it has one. DefaultTimeout applies only
// to a caller that set none, and must not cut a longer attempt short.
func TestManager_AttemptOwnsTheDeadline(t *testing.T) {
	mgr, err := NewManager("testdata")
	if err != nil {
		t.Fatal(err)
	}
	mgr.DefaultTimeout = 300 * time.Millisecond
	run := func(ctx context.Context) error {
		_, err := mgr.Execute(extensions.ExecutionContext{Context: ctx, NodeType: "source_slow",
			Config: map[string]any{"stream": "blocking"}})
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := run(ctx); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrInvocationTimeout) {
		t.Errorf("attempt with a deadline: error %v, want the attempt's own", err)
	}
	if took := time.Since(start); took < 800*time.Millisecond {
		t.Errorf("the plugin was stopped after %s, before the attempt's 900ms deadline", took)
	}
	if err := run(nil); !errors.Is(err, ErrInvocationTimeout) {
		t.Errorf("attempt with no deadline: error %v, want DefaultTimeout's", err)
	}

	cancelled, stop := context.WithCancel(context.Background())
	stop()
	if err := run(cancelled); !errors.Is(err, context.Canceled) {
		t.Errorf("attempt already cancelled: error %v, want context.Canceled", err)
	}
}

// TestRunner_SweepsOrphanWhenPluginExitsFirst covers the second way a
// survivor can be stranded, raised in review on Tnsor-Labs/brokoli#100:
// the plugin's own process exits while a child it spawned still holds
// stdout, with nothing cancelling the run.
//
// WaitDelay does not apply on this path, which is what the review
// expected it to do. Its "process exited, pipes still open" branch runs
// inside Wait, and Run reads stdout to EOF before calling Wait — it has
// to, since StdoutPipe's contract is that Wait closes the pipe. So the
// read stays blocked until the runner's own timeout fires, at which
// point the group SIGTERM sweeps the child, stdout reaches EOF, and the
// read returns as a timeout. Before the process group, the same
// situation blocked for as long as the orphan lived.
func TestRunner_SweepsOrphanWhenPluginExitsFirst(t *testing.T) {
	// Short timeout: on this path it is what eventually unblocks the read.
	runner := NewRunner(slowPlugin(t), 1*time.Second)
	runner.terminationGrace = 300 * time.Millisecond

	pidfile := filepath.Join(t.TempDir(), "child.pid")

	start := time.Now()
	_, err := runner.Read(context.Background(), Config{"pidfile": pidfile}, "detach", nil)
	elapsed := time.Since(start)

	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want a timeout error, got %v", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("Run took %s, want roughly the 1s timeout", elapsed)
	}

	requireChildGone(t, pidfile)
}
