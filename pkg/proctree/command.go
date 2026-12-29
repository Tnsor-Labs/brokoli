package proctree

import (
	"errors"
	"os"
	"os/exec"
	"time"
)

// StopGently makes the end of cmd's context a request to end: SIGTERM for
// cmd and for everything it started. What is left after grace is killed.
//
// The same grace holds for a process that cmd leaves behind and that keeps its
// output open. It applies only to output that os/exec copies, so set Stdout and
// Stderr rather than read the pipes. Call it before cmd starts, and Wait after.
func StopGently(cmd *exec.Cmd, grace time.Duration) {
	stopWith(cmd, TerminateProcessTree, grace)
}

// StopByInterrupt is StopGently with SIGINT in place of SIGTERM, for a tool that
// only cleans up on that.
func StopByInterrupt(cmd *exec.Cmd, grace time.Duration) {
	stopWith(cmd, InterruptProcessTree, grace)
}

func stopWith(cmd *exec.Cmd, ask func(*os.Process) error, grace time.Duration) {
	ConfigureProcessGroup(cmd)
	// A closure, because cmd.Process is nil until Start succeeds.
	cmd.Cancel = func() error { return ask(cmd.Process) }
	cmd.WaitDelay = grace
}

// Run starts cmd and waits for it as Wait does.
func Run(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	return Wait(cmd)
}

// Wait waits for a command prepared with StopGently. What the command started
// and left behind ends with it, and is no reason for it to have failed.
func Wait(cmd *exec.Cmd) error {
	err := cmd.Wait()
	_ = KillProcessTree(cmd.Process)
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil // cmd itself ended well
	}
	return err
}
