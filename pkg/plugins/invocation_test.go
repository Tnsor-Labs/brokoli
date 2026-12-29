package plugins

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"syscall"
	"testing"
	"time"
)

// Several things go wrong at once when a call fails. The error has to name the
// one that is the reason for the others.
func TestTheReasonOfAFailedCall(t *testing.T) {
	r := NewRunner(&Manifest{Name: "p"}, time.Minute)
	live := t.Context()
	cancelled, cancel := context.WithCancel(live)
	cancel()
	late, cancel := context.WithDeadline(live, time.Unix(1, 0))
	defer cancel()
	overdue, cancel := context.WithDeadlineCause(live, time.Unix(1, 0), ErrInvocationTimeout)
	defer cancel()

	said, killed, garbled := errors.New("no such table"), errors.New("signal: killed"), errors.New("not JSON")
	closed := fmt.Errorf("write stdin body: %w", syscall.EPIPE)
	broken := fmt.Errorf("write stdin body: %w", io.ErrUnexpectedEOF)
	for name, c := range map[string]struct {
		ctx                         context.Context
		reported, fed, decode, exit error
		want                        string
	}{
		"nothing":                          {ctx: live},
		"done when it was cancelled":       {ctx: cancelled},
		"the plugin's own words":           {ctx: cancelled, reported: said, fed: closed, decode: garbled, exit: killed, want: "no such table"},
		"cancelled":                        {ctx: cancelled, fed: closed, exit: killed, want: "cancelled"},
		"cancelled while it was read":      {ctx: cancelled, decode: garbled, want: "cancelled"},
		"the caller's deadline":            {ctx: late, exit: killed, want: "timed out at the caller's deadline: context deadline exceeded"},
		"our own timeout":                  {ctx: overdue, exit: killed, want: "timed out after 1m0s: plugin invocation timeout"},
		"ended before it read everything":  {ctx: live, fed: closed, want: "it ended before it had read all its records: write stdin body: broken pipe"},
		"did not read, because it failed":  {ctx: live, fed: closed, decode: garbled, exit: killed, want: "exit: signal: killed"},
		"the records could not be written": {ctx: live, fed: broken, exit: killed, want: "write stdin body: unexpected EOF"},
		"an answer that is no JSON":        {ctx: live, decode: garbled, exit: killed, want: "decode stdout: not JSON"},
		"an exit status":                   {ctx: live, exit: killed, want: "exit: signal: killed"},
	} {
		fed := make(chan error, 1)
		fed <- c.fed
		got := ""
		if err := r.failure(c.ctx, c.reported, fed, c.decode, c.exit); err != nil {
			got = err.Error()
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestTheMessagesOfAnAnswer(t *testing.T) {
	r := NewRunner(&Manifest{Name: "p"}, time.Minute)
	var logs []string
	r.LogHandler = func(level LogLevel, msg string) { logs = append(logs, string(level)+": "+msg) }
	a := answer{runner: r, cmd: CmdRead, seen: map[string]bool{}}
	for _, m := range []Message{
		{Type: MsgLog, Message: "no level"},
		{Type: MsgLog, Level: LogWarn, Message: "slow"},
		{Type: MsgError, Message: "no such table"},
		{Type: MsgError, Message: "giving up"},
	} {
		if err := a.take(m); err != nil {
			t.Fatal(err)
		}
	}
	// The later errors are often only consequences of the first.
	if a.err == nil || a.err.Error() != "no such table" {
		t.Errorf("error: %v, want the first one", a.err)
	}
	want := []string{"info: no level", "warn: slow", "error: no such table", "error: giving up"}
	if !slices.Equal(logs, want) {
		t.Errorf("logs: %q, want %q", logs, want)
	}
}
