package plugins

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// scriptManager is a manager with one plugin, a shell script that gets the
// command as $1.
func scriptManager(t *testing.T, script string, types ...NodeTypeDecl) *Manager {
	t.Helper()
	dir := t.TempDir()
	home := filepath.Join(dir, "acme")
	if err := WriteManifest(home, &Manifest{
		ProtocolVersion: ProtocolVersion, Name: "acme", Version: "1.0.0", Binary: "plugin.sh", NodeTypes: types,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "plugin.sh"), []byte("#!/bin/sh\n"+script), 0o700); err != nil { //nolint:gosec // the host runs it
		t.Fatal(err)
	}
	mgr, err := NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	return mgr
}

func acmeNode(nodeType, runID string) extensions.ExecutionContext {
	return extensions.ExecutionContext{
		NodeType: nodeType, RunID: runID, PipelineID: "p", NodeID: "n",
		Config: map[string]any{"stream": "orders"},
	}
}

const pastFloat = 9007199254740993 // 2^53 + 1, which no float64 is

func TestARecordKeepsItsNumbersAndColumnOrder(t *testing.T) {
	mgr := scriptManager(t, `cat <<'EOF'
{"type":"record","data":{"zone":"eu","id":9007199254740993,"type":"a","meta":{"id":9007199254740993},"rate":0.5}}
{"type":"record","data":{"id":2,"zone":"us","late":true,"data":"x"}}
EOF`, NodeTypeDecl{Type: "source_acme", Kind: KindSource})

	res, err := mgr.Execute(acmeNode("source_acme", "r1"))
	if err != nil {
		t.Fatal(err)
	}
	got := res.OutputData.(*common.DataSet)
	if want := []string{"zone", "id", "type", "meta", "rate", "late", "data"}; !reflect.DeepEqual(got.Columns, want) {
		t.Errorf("columns %v, want %v", got.Columns, want)
	}
	want := []common.DataRow{
		{"zone": "eu", "id": int64(pastFloat), "type": "a", "meta": map[string]any{"id": int64(pastFloat)}, "rate": 0.5},
		{"zone": "us", "id": int64(2), "late": true, "data": "x"},
	}
	if !reflect.DeepEqual(got.Rows, want) {
		t.Errorf("rows %#v\nwant %#v", got.Rows, want)
	}
}

// A Launch may return records without saying what their columns are.
func TestRecordsWithoutColumnsHaveOneOrder(t *testing.T) {
	records := []map[string]any{{"d": 1, "b": 1, "c": 1}, {"a": 1, "b": 1}}
	for range 20 {
		if got := recordsToDataSet(records, []string{"c"}).Columns; !reflect.DeepEqual(got, []string{"c", "a", "b", "d"}) {
			t.Fatalf("columns %v", got)
		}
	}
}

// A cursor and the params of a unit go back to the plugin as it wrote them.
func TestACursorAndAUnitKeepTheirNumbers(t *testing.T) {
	const exact = `9007199254740993`
	mgr := scriptManager(t, `
case "$1" in
plan)
  echo '{"type":"work_unit","work_unit":{"unit_id":"a","params":{"from":`+exact+`}}}'
  echo '{"type":"state","value":{"last_id":`+exact+`}}' ;;
read)
  head -n 1 >&2
  echo '{"type":"state","value":{"last_id":`+exact+`}}' ;;
esac`, NodeTypeDecl{Type: "source_acme", Kind: KindSource, SupportsPlan: true})
	states := newFakeStateStore()
	mgr.StateStore = states
	node := acmeNode("source_acme", "r1")

	if _, err := mgr.Execute(node); err != nil {
		t.Fatal(err)
	}
	if got := states.state[states.key("p", "n", "orders")]; got != `{"last_id":`+exact+`}` {
		t.Errorf("stored cursor %s", got)
	}
	again, err := mgr.Execute(node)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(again.Logs, "\n"); !strings.Contains(got, `"state":{"last_id":`+exact+`}`) {
		t.Errorf("the plugin did not get its cursor back:\n%s", got)
	}

	plan, err := mgr.PlanUnits(node)
	if err != nil {
		t.Fatal(err)
	}
	// To a worker, a unit goes as JSON.
	sent, err := json.Marshal(extensions.InstanceWorkOrder{Unit: &extensions.UnitWorkOrder{Unit: plan.Units[0], State: plan.State, NextState: plan.NextState}})
	if err != nil {
		t.Fatal(err)
	}
	var order extensions.InstanceWorkOrder
	if err := json.Unmarshal(sent, &order); err != nil {
		t.Fatal(err)
	}
	read, err := mgr.ReadUnit(node, &extensions.UnitPlan{State: order.Unit.State, NextState: order.Unit.NextState}, order.Unit.Unit)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(read.Logs, "\n"); !strings.Contains(got, `"unit":{"from":`+exact+`}`) || !strings.Contains(got, `"state":{"last_id":`+exact+`}`) {
		t.Errorf("the unit's params or cursor changed on the way:\n%s", got)
	}
}
