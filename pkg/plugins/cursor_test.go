package plugins

import (
	"encoding/json"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
)

// Every cursor stored before CursorConfig is under the fingerprint of the
// whole config. It must hold, or an update makes every source read from the
// start once.
func TestACursorOfTheVersionBeforeStillApplies(t *testing.T) {
	st := newFakeStateStore()
	m := &Manager{StateStore: st}
	ctx := extensions.ExecutionContext{
		RunID: "r", PipelineID: "p", NodeID: "n",
		Config: map[string]any{"table": "orders", "token": "s3cret"},
	}
	silent := func(string) {}
	m.cursor(ctx, "orders", silent).stage("hello", map[string]any{"upto": 7})

	ctx.CursorConfig = map[string]any{"table": "orders", "token": "${var.token}"}
	c := m.cursor(ctx, "orders", silent)
	if got := c.load(); got["upto"] != json.Number("7") {
		t.Fatalf("state %v", got)
	}
	c.stage("hello", map[string]any{"upto": 8})
	ctx.Config = map[string]any{"table": "orders", "token": "another"}
	if got := m.cursor(ctx, "orders", silent).load(); got["upto"] != json.Number("8") {
		t.Errorf("after the token was rotated: state %v", got)
	}
	ctx.CursorConfig = map[string]any{"table": "refunds", "token": "${var.token}"}
	if got := m.cursor(ctx, "orders", silent).load(); got != nil {
		t.Errorf("another table starts from %v", got)
	}
}
