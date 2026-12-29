package plugins

import (
	"context"
	"io"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
)

// Launch runs one call of a plugin for a pipeline node and returns what the
// plugin produced. A Manager with one hands it every such call, so a host can
// run plugins its own way, in a sandbox or on another machine, and keep the
// manager's cursors, units and node logs.
type Launch func(ctx context.Context, call Call) (*RunResult, error)

// Call is one plugin command to run.
type Call struct {
	Manifest *Manifest
	// Node is the node the plugin runs for: its run, attempt and type. For
	// CmdValidate, which is about several nodes and no run, it has a type only.
	Node    extensions.ExecutionContext
	Command Command
	// Input is the command's parameters, the first line of the plugin's
	// standard input. Records follow it, for a write.
	Input   []byte
	Records io.Reader
	// Timeout bounds the call. It is 0 when ctx already has a deadline.
	Timeout time.Duration
	// Log and Progress take what the plugin says while it runs. Neither may
	// be called once Launch has returned.
	Log      func(LogLevel, string)
	Progress func(Progress)
}

// Local runs the call as a process on this machine, which is what a Manager
// without a Launch does. A Launch that only changes the command line calls it
// with another Manifest.
func (c Call) Local(ctx context.Context) (*RunResult, error) {
	r := NewRunner(c.Manifest, c.Timeout)
	r.LogHandler, r.ProgressHandler = c.Log, c.Progress
	return r.Run(ctx, c.Command, c.Input, c.Records)
}
