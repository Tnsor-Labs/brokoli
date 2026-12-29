package taskharness

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/proctree"
)

func newStart(t *testing.T) StartFrame {
	t.Helper()
	dir := t.TempDir()
	return NewStartFrame(dir+"/invocation", dir+"/result.json", dir)
}

func TestRun_HappyPath(t *testing.T) {
	cmd, env := fakeHarnessCommand("ready|log:info:working|completed")
	var readyCalls int
	var logs []Log
	res, err := Run(context.Background(), newStart(t), Options{Command: cmd, Env: env}, Handlers{
		OnReady: func(r Ready) error { readyCalls++; return nil },
		OnLog:   func(l Log) { logs = append(logs, l) },
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Failure != nil {
		t.Fatalf("expected success, got failure: %+v", res.Failure)
	}
	if readyCalls != 1 {
		t.Errorf("OnReady called %d times, want 1", readyCalls)
	}
	if len(logs) != 1 || logs[0].Message != "working" {
		t.Errorf("logs = %+v, want one 'working' log", logs)
	}
}

func TestRun_FailedFrame(t *testing.T) {
	cmd, env := fakeHarnessCommand("ready|failed:user_code:boom")
	res, err := Run(context.Background(), newStart(t), Options{Command: cmd, Env: env}, Handlers{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Failure == nil {
		t.Fatal("expected a failure result")
	}
	if res.Failure.Category != FailureUserCode || res.Failure.Message != "boom" {
		t.Errorf("Failure = %+v, want category=user_code message=boom", res.Failure)
	}
}

func TestRun_HandshakeTimeout(t *testing.T) {
	cmd, env := fakeHarnessCommand("sleep:2s|ready|completed")
	res, err := Run(context.Background(), newStart(t), Options{
		Command:          cmd,
		Env:              env,
		HandshakeTimeout: 100 * time.Millisecond,
		TerminationGrace: 200 * time.Millisecond,
	}, Handlers{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Failure == nil || res.Failure.Code != "handshake_timeout" {
		t.Fatalf("Failure = %+v, want code=handshake_timeout", res.Failure)
	}
}

func TestRun_OutputBeforeReady(t *testing.T) {
	cmd, env := fakeHarnessCommand(`raw:{"type":"log","level":"info","message":"too early"}|ready|completed`)
	res, err := Run(context.Background(), newStart(t), Options{Command: cmd, Env: env}, Handlers{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Failure == nil || res.Failure.Code != "output_before_ready" {
		t.Fatalf("Failure = %+v, want code=output_before_ready", res.Failure)
	}
}

func TestRun_MalformedJSONIsAFrameDecodeError(t *testing.T) {
	cmd, env := fakeHarnessCommand(`raw:not json at all|ready|completed`)
	res, err := Run(context.Background(), newStart(t), Options{Command: cmd, Env: env}, Handlers{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Failure == nil || res.Failure.Code != "frame_decode_error" {
		t.Fatalf("Failure = %+v, want code=frame_decode_error", res.Failure)
	}
}

func TestRun_DuplicateKeyIsAFrameDecodeError(t *testing.T) {
	cmd, env := fakeHarnessCommand(`raw:{"type":"ready","type":"ready","protocol":"brokoli.task-runtime/v1","adapter":"a","adapter_version":"1","capabilities":[]}`)
	res, err := Run(context.Background(), newStart(t), Options{Command: cmd, Env: env}, Handlers{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Failure == nil || res.Failure.Code != "frame_decode_error" {
		t.Fatalf("Failure = %+v, want code=frame_decode_error (duplicate key)", res.Failure)
	}
	if !strings.Contains(res.Failure.Message, "duplicate key") {
		t.Errorf("Message = %q, want it to name the duplicate key", res.Failure.Message)
	}
}

func TestRun_ReadyRejectedByHandler(t *testing.T) {
	cmd, env := fakeHarnessCommand("ready|completed")
	res, err := Run(context.Background(), newStart(t), Options{Command: cmd, Env: env}, Handlers{
		OnReady: func(r Ready) error { return errCapabilityMissing },
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Failure == nil || res.Failure.Code != "ready_rejected" {
		t.Fatalf("Failure = %+v, want code=ready_rejected", res.Failure)
	}
}

var errCapabilityMissing = &testCapabilityError{}

type testCapabilityError struct{}

func (e *testCapabilityError) Error() string { return "missing required capability" }

func TestRun_FrameAfterTerminalOverridesTheResult(t *testing.T) {
	cmd, env := fakeHarnessCommand(`ready|completed|log:info:too late`)
	res, err := Run(context.Background(), newStart(t), Options{Command: cmd, Env: env}, Handlers{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Failure == nil || res.Failure.Code != "frame_after_terminal" {
		t.Fatalf("Failure = %+v, want code=frame_after_terminal", res.Failure)
	}
}

func TestRun_NonzeroExitAfterCompletedIsAProtocolFailure(t *testing.T) {
	cmd, env := fakeHarnessCommand(`ready|completed|exit:7`)
	res, err := Run(context.Background(), newStart(t), Options{Command: cmd, Env: env}, Handlers{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Failure == nil || res.Failure.Code != "nonzero_exit_after_completed" {
		t.Fatalf("Failure = %+v, want code=nonzero_exit_after_completed", res.Failure)
	}
}

func TestRun_ExitsBeforeAnyTerminalFrame(t *testing.T) {
	cmd, env := fakeHarnessCommand(`ready|exit:0`)
	res, err := Run(context.Background(), newStart(t), Options{Command: cmd, Env: env}, Handlers{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Failure == nil || res.Failure.Code != "exited_before_terminal" {
		t.Fatalf("Failure = %+v, want code=exited_before_terminal", res.Failure)
	}
}

func TestRun_CancellationAfterReadyReceivesCancelAck(t *testing.T) {
	cmd, env := fakeHarnessCommand("ready|read_cancel_ack")
	ctx, cancel := context.WithCancel(context.Background())
	res, err := Run(ctx, newStart(t), Options{Command: cmd, Env: env, TerminationGrace: 2 * time.Second}, Handlers{
		OnReady: func(r Ready) error { cancel(); return nil },
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Failure == nil || res.Failure.Category != FailureCancelled || res.Failure.Code != "cancelled" {
		t.Fatalf("Failure = %+v, want category=cancelled code=cancelled", res.Failure)
	}
}

func TestRun_CancellationGraceExpiresEscalatesToKill(t *testing.T) {
	cmd, env := fakeHarnessCommand("ready|sleep:10s") // never acks, never exits on its own
	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	res, err := Run(ctx, newStart(t), Options{Command: cmd, Env: env, TerminationGrace: 300 * time.Millisecond}, Handlers{
		OnReady: func(r Ready) error { cancel(); return nil },
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Failure == nil || res.Failure.Code != "cancel_grace_expired" {
		t.Fatalf("Failure = %+v, want code=cancel_grace_expired", res.Failure)
	}
	if elapsed > 5*time.Second {
		t.Errorf("Run took %s to escalate past a 300ms grace period -- the kill fallback isn't bounding this", elapsed)
	}
}

func TestRun_CancellationBeforeReadyTerminatesDirectly(t *testing.T) {
	cmd, env := fakeHarnessCommand("sleep:10s|ready|completed")
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled before Run starts
	res, err := Run(ctx, newStart(t), Options{Command: cmd, Env: env, TerminationGrace: 500 * time.Millisecond}, Handlers{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Failure == nil {
		t.Fatal("expected a failure result for a harness cancelled before it ever became ready")
	}
}

// TestRun_CPULimitIsEnforcedAndReclassified is the resource-ceiling
// test the ADR-033 Phase 2a plan calls for: a CPU-bound harness under a
// tight rlimit gets killed well before it could otherwise run forever,
// and the generic exit is reclassified as resource_exhausted (mirroring
// engine.signalBreachError's approach for code nodes) rather than left
// as an uninformative exited_before_terminal.
func TestRun_CPULimitIsEnforcedAndReclassified(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("rlimit CPU enforcement is Linux-only (pkg/proctree)")
	}
	cmd, env := fakeHarnessCommand("ready|spin")
	start := time.Now()
	res, err := Run(context.Background(), newStart(t), Options{
		Command: cmd,
		Env:     env,
		Rlimits: proctree.Rlimits{CPUSeconds: 1},
	}, Handlers{})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Failure == nil || res.Failure.Category != FailureResourceExhausted {
		t.Fatalf("Failure = %+v, want category=resource_exhausted", res.Failure)
	}
	if elapsed > 10*time.Second {
		t.Errorf("CPU-limited harness took %s to be killed -- the rlimit doesn't appear to be applied", elapsed)
	}
}

// A harness that breaks the protocol is told to stop at once, and not when the
// grace period is over.
func TestRunStopsAHarnessThatBreaksTheProtocol(t *testing.T) {
	cmd, env := fakeHarnessCommand("ready|raw:{nonsense|sleep:20s")
	begin := time.Now()
	res, err := Run(t.Context(), newStart(t), Options{Command: cmd, Env: env, TerminationGrace: 15 * time.Second}, Handlers{})
	if err != nil || res.Failure == nil || res.Failure.Code != "frame_decode_error" {
		t.Fatalf("%+v, %v", res.Failure, err)
	}
	if took := time.Since(begin); took > 10*time.Second {
		t.Errorf("took %s", took)
	}
}

func TestATaskCanTakeLongerThanTheHandshake(t *testing.T) {
	cmd, env := fakeHarnessCommand("ready|sleep:3s|completed")
	res, err := Run(t.Context(), newStart(t), Options{Command: cmd, Env: env, HandshakeTimeout: 2 * time.Second}, Handlers{})
	if err != nil || res.Failure != nil {
		t.Errorf("%+v, %v", res.Failure, err)
	}
}

// What a harness wrote to stderr explains a crash. A task that reports its own
// failure has said what it wants to.
func TestStderrIsInTheMessageOfACrashOnly(t *testing.T) {
	for script, want := range map[string]string{
		"ready|stderr:no such module|exit:1":                       "harness closed its output before sending a terminal frame\nharness stderr: no such module\n",
		"ready|stderr:no such module|failed:user_code:boom":        "boom",
		"ready|stderr:no such module|failed:user_code:boom|exit:3": "boom",
	} {
		cmd, env := fakeHarnessCommand(script)
		var printed strings.Builder
		res, err := Run(t.Context(), newStart(t), Options{Command: cmd, Env: env}, Handlers{Stderr: &printed})
		if err != nil || res.Failure == nil || res.Failure.Message != want {
			t.Errorf("%s: %+v, %v, want %q", script, res.Failure, err, want)
		}
		if printed.String() != "no such module\n" {
			t.Errorf("%s: the reader of stderr got %q", script, &printed)
		}
	}
}

func TestEveryEventReachesItsHandler(t *testing.T) {
	cmd, env := fakeHarnessCommand(`ready|raw:{"type":"progress","completed":"many"}|raw:{"type":"progress","completed":2}|raw:{"type":"warning","message":"w"}|raw:{"type":"metric","name":"m","value":3}|completed`)
	var got []string
	res, err := Run(t.Context(), newStart(t), Options{Command: cmd, Env: env}, Handlers{
		OnProgress: func(p Progress) { got = append(got, fmt.Sprintf("%+v", p)) },
		OnWarning:  func(w Warning) { got = append(got, fmt.Sprintf("%+v", w)) },
		OnMetric:   func(m Metric) { got = append(got, fmt.Sprintf("%+v", m)) },
	})
	if err != nil || res.Failure != nil || len(got) != 3 {
		t.Errorf("%q, %+v, %v, want one of each: the first is not well formed", got, res.Failure, err)
	}
}

// However a harness misbehaves, Run ends soon after the grace period: a node
// cannot be cancelled or time out while Run waits for the process.
func TestRunEndsWhateverTheHarnessDoes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs signals and setsid")
	}
	for _, c := range []struct{ name, script, want string }{
		{"closes its output and goes on", "ready|close_stdout|sleep:15s", "exited_before_terminal"},
		{"ends its work, closes its output and goes on", "ready|completed|close_stdout|sleep:15s", "nonzero_exit_after_completed"},
		{"goes on after its work", "ready|completed|sleep:15s", "nonzero_exit_after_completed"},
		{"sends nonsense and ignores the signal", "ignore_term|ready|raw:{nonsense|sleep:15s", "frame_decode_error"},
		{"is never ready and ignores the signal", "ignore_term|sleep:15s", "handshake_timeout"},
		{"sends an unknown frame and ignores the signal", `ignore_term|ready|raw:{"type":"other"}|sleep:15s`, "unexpected_frame_type"},
		{"leaves a process behind", "ready|leave_child|completed", ""},
		{"leaves a process behind and fails", "ready|leave_child|failed:user_code:boom", "fake"},
		{"leaves a process in its own session", "ready|leave_daemon|completed", ""},
		{"never stops sending", "ignore_term|ready|completed|flood", "frame_after_terminal"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			cmd, env := fakeHarnessCommand(c.script)
			begin := time.Now()
			res, err := Run(t.Context(), newStart(t), Options{
				Command: cmd, Env: env, TerminationGrace: 2 * time.Second, HandshakeTimeout: 3 * time.Second, // a program with the race detector takes a second to exit
				Rlimits: proctree.Rlimits{CPUSeconds: 60}, // the kill is ours, not the limit's
			}, Handlers{})
			if err != nil {
				t.Fatal(err)
			}
			if took := time.Since(begin); took > 9*time.Second {
				t.Errorf("took %s", took)
			}
			got := ""
			if res.Failure != nil {
				got = res.Failure.Code
			}
			if got != c.want {
				t.Errorf("%+v, want %q", res.Failure, c.want)
			}
		})
	}
	// The one that reads the frames ends too.
	t.Cleanup(func() {
		for range 50 {
			stacks := make([]byte, 1<<20)
			if stacks = stacks[:runtime.Stack(stacks, true)]; !strings.Contains(string(stacks), "taskharness.") ||
				!strings.Contains(string(stacks), "taskharness/run.go") {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Error("a goroutine of Run is left")
	})
}
