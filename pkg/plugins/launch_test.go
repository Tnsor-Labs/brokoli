package plugins

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// embedsManager is how a host builds its own executor on a Manager.
type embedsManager struct{ *Manager }

func TestALaunchRunsEveryCallMadeForANode(t *testing.T) {
	mgr, err := NewManager(setupTestPluginDir(t))
	if err != nil {
		t.Fatal(err)
	}
	host := embedsManager{mgr}
	states := newFakeStateStore()
	host.SetStateStore(states)

	var commands []Command
	host.Launch = func(ctx context.Context, call Call) (*RunResult, error) {
		commands = append(commands, call.Command)
		if call.Node.NodeID != "n1" || call.Timeout != mgr.DefaultTimeout {
			t.Errorf("the call is for node %q with timeout %s", call.Node.NodeID, call.Timeout)
		}
		if call.Command == CmdPlan {
			return &RunResult{WorkUnits: []WorkUnit{{UnitID: "u1", Params: map[string]interface{}{"id": 1}}}}, nil
		}
		res, err := call.Local(ctx)
		if call.Command == CmdWrite && err == nil && !strings.Contains(res.Message, "wrote 1 ") {
			t.Errorf("the plugin says %q of one record", res.Message)
		}
		return res, err
	}
	node := func(nodeType string) extensions.ExecutionContext {
		return extensions.ExecutionContext{NodeType: nodeType, RunID: "r1", PipelineID: "p1", NodeID: "n1", Config: map[string]interface{}{"stream": "greetings"}}
	}

	res, err := host.Execute(node("source_hello"))
	if err != nil || res.RowCount == 0 || !strings.Contains(strings.Join(res.Logs, "\n"), "[info]") {
		t.Fatalf("read: %+v, %v", res, err)
	}
	if _, _, kept, _ := states.GetConnectorState("p1", "n1", "greetings"); !kept {
		t.Error("the cursor of a launched read was not kept")
	}
	plan, err := host.PlanUnits(node("source_hello"))
	if err != nil || len(plan.Units) != 1 {
		t.Fatalf("plan: %+v, %v", plan, err)
	}
	if _, err := host.ReadUnit(node("source_hello"), plan, plan.Units[0]); err != nil {
		t.Fatalf("read a unit: %v", err)
	}
	sink := node("sink_hello")
	sink.InputData = &common.DataSet{Columns: []string{"id"}, Rows: []common.DataRow{{"id": 1}}}
	if _, err := host.Execute(sink); err != nil {
		t.Fatalf("write: %v", err)
	}
	if want := []Command{CmdRead, CmdPlan, CmdRead, CmdWrite}; !slices.Equal(commands, want) {
		t.Errorf("launched %v, want %v", commands, want)
	}
}

// A Launch may refuse a write, and must not leave the goroutine that was
// going to send the records behind.
func TestALaunchThatReadsNoRecordsLeavesNothingRunning(t *testing.T) {
	mgr, err := NewManager(setupTestPluginDir(t))
	if err != nil {
		t.Fatal(err)
	}
	refused := errors.New("no writes here")
	mgr.Launch = func(context.Context, Call) (*RunResult, error) { return nil, refused }
	before := runtime.NumGoroutine()
	for i := range 20 {
		_, err := mgr.Execute(extensions.ExecutionContext{
			NodeType: "sink_hello", NodeID: fmt.Sprint(i), Config: map[string]interface{}{"stream": "greetings"},
			InputData: &common.DataSet{Columns: []string{"id"}, Rows: []common.DataRow{{"id": 1}}},
		})
		if !errors.Is(err, refused) {
			t.Fatalf("got %v", err)
		}
	}
	for deadline := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > before+2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines, %d before", runtime.NumGoroutine(), before)
		}
	}
}
