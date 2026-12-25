package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
)

// unitsPlugin plans the units listed in the file "units" of its directory,
// up to the cursor in "upto", and notes every call in "calls". A unit whose
// "fail-<id>" file exists fails and removes it, and moves the source on, as
// a live source would between two attempts.
const unitsPlugin = `#!/bin/sh
set -eu
dir='%s'
read -r params
offset=$(printf '%%s' "$params" | sed -n 's/.*"unit":{"id":"\([a-z]*\)"}.*/\1/p')
state=$(printf '%%s' "$params" | sed -n 's/.*"state":{"upto":\([0-9]*\)}.*/\1/p')
note=$(echo "$params" | sed -n 's/.*"note":"\([^"]*\)".*/\1/p')
echo "$1 $offset from ${state:-start}" >> "$dir/calls"
case "$1" in
plan)
    cat "$dir/units"
    printf '{"type":"state","value":{"upto":%%s}}\n' "$(cat "$dir/upto")"
    ;;
read)
    if [ -e "$dir/together" ]; then
        touch "$dir/started-$offset"
        n=0
        while [ "$(ls "$dir" | grep -c '^started-')" -lt 2 ]; do
            n=$((n + 1)); [ $n -gt 100 ] && exit 3; sleep 0.05
        done
    elif ! mkdir "$dir/reading" 2>/dev/null; then
        exit 4
    fi
    if [ -e "$dir/fail-$offset" ]; then
        [ -e "$dir/forever" ] || rm "$dir/fail-$offset"
        echo 9 > "$dir/upto"
        echo '{"type":"work_unit","work_unit":{"unit_id":"late","params":{"id":"late"}}}' > "$dir/units"
        [ ! -d "$dir/reading" ] || rmdir "$dir/reading"
        echo '{"type":"log","level":"info","message":"the source hung up"}'
        echo '{"type":"error","message":"read refused '"$note"'"}'
        exit 1
    fi
    if [ -e "$dir/pause" ]; then
        echo '{"type":"progress","progress":{"current":1,"total":2,"unit":"pages"}}'
        echo 'plain words' >&2
        n=0
        while [ -e "$dir/pause" ]; do n=$((n + 1)); [ $n -gt 200 ] && exit 5; sleep 0.05; done
    fi
    [ -z "$note" ] || echo '{"type":"log","level":"info","message":"note '"$note"'"}'
    printf '{"type":"record","data":{"unit":"%%s"}}\n' "$offset"
    [ -n "$offset" ] || printf '{"type":"state","value":{"upto":%%s}}\n' "$(cat "$dir/upto")"
    [ ! -d "$dir/reading" ] || rmdir "$dir/reading"
    ;;
esac
`

type unitsFixture struct {
	*sftpFixture
	t   *testing.T
	src string
}

func newUnitsFixture(t *testing.T, units ...string) *unitsFixture {
	t.Helper()
	return newSourceFixture(t, true, units...)
}

func newSourceFixture(t *testing.T, supportsPlan bool, units ...string) *unitsFixture {
	t.Helper()
	f := &unitsFixture{sftpFixture: newSFTPFixture(t, false, nil), t: t, src: t.TempDir()}
	dir := filepath.Join(t.TempDir(), "units")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"manifest.json": `{"protocol_version":1,"name":"units","version":"0.1.0","binary":"./bin","node_types":[{"type":"source_units","kind":"source","supports_plan":` + strconv.FormatBool(supportsPlan) + `}]}`,
		"bin":           fmt.Sprintf(unitsPlugin, f.src),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mgr, err := plugins.NewManager(filepath.Dir(dir))
	if err != nil {
		t.Fatal(err)
	}
	mgr.StateStore = f.st
	f.eng.Executors = []extensions.NodeExecutor{mgr}
	f.plan(7, units...)
	return f
}

// plan sets the units the source has, and the cursor they add up to.
func (f *unitsFixture) plan(upto int, units ...string) {
	var lines strings.Builder
	for _, id := range units {
		fmt.Fprintf(&lines, `{"type":"work_unit","work_unit":{"unit_id":"%s","params":{"id":"%[1]s"},"label":"part %[1]s"}}`+"\n", id)
	}
	f.write("units", lines.String())
	f.write("upto", fmt.Sprint(upto))
}

func (f *unitsFixture) write(name, body string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.src, name), []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// calls returns the plugin calls since the last time it was asked.
func (f *unitsFixture) calls() []string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.src, "calls"))
	if err != nil {
		f.t.Fatal(err)
	}
	f.write("calls", "")
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func (f *unitsFixture) cursor() string {
	f.t.Helper()
	state, _, _, err := f.st.GetConnectorState("units", "src", "orders")
	if err != nil {
		f.t.Fatal(err)
	}
	return state
}

func (f *unitsFixture) pipeline(config map[string]any) *models.Pipeline {
	config["stream"] = "orders"
	return chain("units", fileNode("src", "source_units", config),
		fileNode("out", models.NodeTypeSinkFile, map[string]any{"path": filepath.Join(f.dir, "out.csv")}))
}

func (f *unitsFixture) delivered() []string {
	f.t.Helper()
	ds, err := readCSVFile(filepath.Join(f.dir, "out.csv"))
	if err != nil {
		f.t.Fatal(err)
	}
	var got []string
	for _, row := range ds.Rows {
		got = append(got, toStr(row["unit"]))
	}
	return got
}

func TestASourceIsReadInTheUnitsItsPluginPlans(t *testing.T) {
	f := newUnitsFixture(t, "a", "b", "c")
	run, logs := f.run(t, f.pipeline(map[string]any{}))
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s\n%s", run.Status, logs)
	}
	if got := f.delivered(); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("delivered %v", got)
	}
	if got := f.calls(); !slices.Equal(got, []string{"plan  from start", "read a from start", "read b from start", "read c from start"}) {
		t.Errorf("calls %q", got)
	}
	if !strings.Contains(logs, "part b") {
		t.Errorf("the log does not carry the units' labels:\n%s", logs)
	}

	instances, err := ProjectRunInstances(f.st, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, in := range instances {
		if in.LogicalNodeID == "src" {
			if in.Kind != models.WorkUnitConnector || in.Status != models.RunStatusSuccess || in.RowCount != 1 {
				t.Errorf("instance %+v", in)
			}
			keys = append(keys, in.InstanceKey)
		}
	}
	if !slices.Equal(keys, []string{"key:a", "key:b", "key:c"}) {
		t.Errorf("instances %v", keys)
	}

	// The next run plans from the cursor, and has nothing to read.
	f.plan(8)
	next, err := f.eng.RunPipeline("units")
	if err != nil || next.Status != models.RunStatusSuccess {
		t.Fatalf("run with nothing to read: %+v, %v", next, err)
	}
	if got := f.calls(); !slices.Equal(got, []string{"plan  from 7"}) {
		t.Errorf("calls %q", got)
	}
	if got := f.cursor(); got != `{"upto":8}` {
		t.Errorf("cursor %q", got)
	}
}

func TestASourceWhosePluginPlansNothingIsReadInOneCall(t *testing.T) {
	f := newSourceFixture(t, false, "a", "b")
	run, logs := f.run(t, f.pipeline(map[string]any{}))
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s\n%s", run.Status, logs)
	}
	if got := f.calls(); !slices.Equal(got, []string{"read  from start"}) {
		t.Errorf("calls %q", got)
	}
}

// A retry finishes the plan it has. Planning again would drop the unit that
// failed, keep the rows of units the new plan does not know, and store a
// cursor past rows nobody read.
func TestARetryReadsOnlyTheUnitsThatFailed(t *testing.T) {
	f := newUnitsFixture(t, "a", "b", "c")
	f.write("fail-b", "")
	run, logs := f.run(t, f.pipeline(map[string]any{"max_retries": float64(1), "retry_delay": float64(1)}))
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s\n%s", run.Status, logs)
	}
	if got := f.calls(); !slices.Equal(got, []string{"plan  from start", "read a from start", "read b from start", "read b from start", "read c from start"}) {
		t.Errorf("calls %q", got)
	}
	if got := f.delivered(); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("delivered %v", got)
	}
	if got := f.cursor(); got != `{"upto":7}` {
		t.Errorf("cursor %q, want the first plan's", got)
	}
}

func TestAUnitThatFailsFailsTheNode(t *testing.T) {
	f := newUnitsFixture(t, "a", "b", "c")
	f.write("fail-b", "")
	f.write("forever", "")
	run, logs := f.run(t, f.pipeline(map[string]any{}))
	if run.Status != models.RunStatusFailed || !strings.Contains(run.Error, "key:b") || !strings.Contains(run.Error, "read refused") {
		t.Errorf("run %s: %s", run.Status, run.Error)
	}
	if !strings.Contains(logs, "the source hung up") {
		t.Errorf("the plugin's own lines are missing from the failed node's log:\n%s", logs)
	}
	if got := f.calls(); slices.Contains(got, "read c from start") {
		t.Errorf("a unit was read after one had failed: %q", got)
	}
	if got := f.cursor(); got != "" {
		t.Errorf("cursor %q", got)
	}
}

func TestUnitsAreReadTogetherWhenTheNodeAsks(t *testing.T) {
	f := newUnitsFixture(t, "a", "b")
	f.write("together", "") // each read waits for the other
	run, logs := f.run(t, f.pipeline(map[string]any{"execution": map[string]any{"max_concurrency": float64(2)}}))
	if run.Status != models.RunStatusSuccess {
		t.Fatalf("run %s\n%s", run.Status, logs)
	}
	if got := f.delivered(); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("delivered %v, want the plan's order", got)
	}
}

func TestUnitPlansThatCannotBeRun(t *testing.T) {
	line := func(unit string) string { return `{"type":"work_unit","work_unit":{` + unit + `}}` + "\n" }
	for name, tc := range map[string]struct {
		units  string
		config map[string]any
		env    map[string]string
		want   string
	}{
		"no id":            {units: line(`"params":{"id":"a"}`), want: "unit 1 has no unit_id"},
		"repeated id":      {units: line(`"unit_id":"a","params":{"id":"a"}`) + line(`"unit_id":"a","params":{"id":"b"}`), want: `two units have the unit_id "a"`},
		"no params":        {units: line(`"unit_id":"a"`), want: `unit "a" has no params`},
		"too many":         {units: line(`"unit_id":"a","params":{"id":"a"}`) + line(`"unit_id":"b","params":{"id":"b"}`), env: map[string]string{envMapMaxItems: "1"}, want: "planned 2 units, above this server's ceiling of 1"},
		"too many at once": {units: line(`"unit_id":"a","params":{"id":"a"}`), config: map[string]any{"execution": map[string]any{"max_concurrency": float64(3)}}, env: map[string]string{envMapMaxParallel: "2"}, want: "'execution.max_concurrency' is 3, above this server's ceiling of 2"},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			f := newUnitsFixture(t)
			f.write("units", tc.units)
			if tc.config == nil {
				tc.config = map[string]any{}
			}
			run, _ := f.run(t, f.pipeline(tc.config))
			if run.Status != models.RunStatusFailed || !strings.Contains(run.Error, tc.want) {
				t.Errorf("run %s: %s\nwant %q", run.Status, run.Error, tc.want)
			}
		})
	}
}

func TestThePlanSaysASourceIsReadInUnits(t *testing.T) {
	f := newUnitsFixture(t)
	for limit, want := range map[float64]struct {
		concurrency int
		explain     string
	}{
		0:   {1, "1 at a time"},
		4:   {4, "4 at a time"},
		1e6: {0, "its config is invalid"},
	} {
		plan, err := PlanPipeline(f.pipeline(map[string]any{"execution": map[string]any{"max_concurrency": limit}}), f.eng.Executors...)
		if err != nil {
			t.Fatal(err)
		}
		u := plan.Stages[0].WorkUnits[0]
		if u.Kind != models.WorkUnitConnector || !u.RuntimeResolved || u.RetryScope != models.RetryScopeWorkUnit || u.MaxConcurrency != want.concurrency || !strings.Contains(u.Explain, want.explain) {
			t.Errorf("max_concurrency %v: %+v", limit, u)
		}
		if plan.DynamicNodes != 1 {
			t.Errorf("dynamic nodes %d", plan.DynamicNodes)
		}
	}
}

// What a plugin says is in the log while it runs, and once.
func TestAPluginsLinesAreLoggedWhileItRuns(t *testing.T) {
	const progress, words = "[progress] 1/2 pages (50%)", "[info] plain words"
	for name, tc := range map[string]struct {
		fixture func(*testing.T) *unitsFixture
		config  map[string]any
		lines   []string
	}{
		"one call": {
			func(t *testing.T) *unitsFixture { return newSourceFixture(t, false, "a") }, map[string]any{},
			[]string{"[plugins] " + progress, "[plugins] " + words},
		},
		"units": {
			func(t *testing.T) *unitsFixture { return newUnitsFixture(t, "a") }, map[string]any{},
			[]string{"[plugins] unit a: " + progress, "[plugins] unit a: " + words},
		},
		"units on another worker": {
			func(t *testing.T) *unitsFixture { f, _ := newRemoteUnits(t, "a", "b"); return f }, together(map[string]any{}),
			[]string{"[plugins] unit a: " + progress, "[plugins] unit a: " + words, "[plugins] unit b: " + progress, "[plugins] unit b: " + words},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := tc.fixture(t)
			f.write("pause", "")
			if err := f.st.CreatePipeline(f.pipeline(tc.config)); err != nil {
				t.Fatal(err)
			}
			id, err := f.eng.RunPipelineAsync("units")
			if err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				got := messages(t, f.st, id)
				if !slices.ContainsFunc(tc.lines, func(line string) bool { return !strings.Contains(got, line) }) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("not in the log while the plugin runs, of %q:\n%s", tc.lines, got)
				}
			}
			if err := os.Remove(filepath.Join(f.src, "pause")); err != nil {
				t.Fatal(err)
			}
			run := waitForRun(t, f.st, id)
			if run.Status != models.RunStatusSuccess {
				t.Fatalf("run %s: %s", run.Status, run.Error)
			}
			for _, line := range tc.lines {
				if n := strings.Count(messages(t, f.st, run.ID), line); n != 1 {
					t.Errorf("%q is in the log %d times", line, n)
				}
			}
		})
	}
}

// A cursor belongs to what the source reads. Losing it for anything else
// makes the source read everything again.
func TestWhatResetsACursor(t *testing.T) {
	setVar := func(key, value string, kind models.VariableType) func(*unitsFixture, *models.Pipeline) {
		return func(f *unitsFixture, _ *models.Pipeline) {
			if err := f.st.SetVariable(&models.Variable{Key: key, Value: value, Type: kind}); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	setConfig := func(key string, value any) func(*unitsFixture, *models.Pipeline) {
		return func(_ *unitsFixture, p *models.Pipeline) { p.Nodes[0].Config[key] = value }
	}
	for name, tc := range map[string]struct {
		change func(*unitsFixture, *models.Pipeline)
		resets bool
	}{
		"nothing":                   {func(*unitsFixture, *models.Pipeline) {}, false},
		"a rotated secret":          {setVar("token", "another-s3cret", models.VarTypeSecret), false},
		"a rotated operator secret": {func(f *unitsFixture, _ *models.Pipeline) { f.t.Setenv("BROKOLI_SECRET_KEY", "another-operator-s3cret") }, false},
		"the timeout":               {setConfig("timeout", float64(120)), false},
		"the retries":               {setConfig("max_retries", float64(3)), false},
		"the concurrency":           {setConfig("execution", map[string]any{"max_concurrency": float64(2)}), false},
		"another stream table":      {setConfig("table", "refunds"), true},
		"a plain variable":          {setVar("region", "us", models.VarTypeString), true},
		"a parameter":               {func(_ *unitsFixture, p *models.Pipeline) { p.Params["shop"] = "south" }, true},
		"another secret's name":     {setConfig("auth", map[string]any{"token": "${var.other}"}), true},
	} {
		t.Run(name, func(t *testing.T) {
			for kind, planned := range map[string]bool{"in units": true, "in one call": false} {
				f := newSourceFixture(t, planned, "a")
				f.eng.VarStore = NewVarStoreAdapter(f.st, nil)
				t.Setenv("BROKOLI_SECRET_KEY", "operator-s3cret")
				setVar("token", "first-s3cret", models.VarTypeSecret)(f, nil)
				setVar("other", "other-s3cret", models.VarTypeSecret)(f, nil)
				setVar("region", "eu", models.VarTypeString)(f, nil)
				pipe := f.pipeline(map[string]any{
					"table": "orders", "region": "${var.region}", "shop": "${param.shop}",
					"auth": map[string]any{"token": "${var.token}", "keys": []any{"${secret.key}"}},
					"job":  "${run.id} ${run.started_at|date:YYYYMMDD} ${interval.start}",
				})
				pipe.Params = map[string]string{"shop": "north"}
				if run, logs := f.run(t, pipe); run.Status != models.RunStatusSuccess {
					t.Fatalf("run %s\n%s", run.Status, logs)
				}
				f.calls()

				tc.change(f, pipe)
				if err := f.st.UpdatePipeline(pipe); err != nil {
					t.Fatal(err)
				}
				from, to := time.Now(), time.Now().Add(time.Hour)
				run, err := f.eng.RunPipelineOpts("units", RunOptions{DataIntervalStart: &from, DataIntervalEnd: &to})
				if err != nil || run.Status != models.RunStatusSuccess {
					t.Fatalf("second run: %+v, %v", run, err)
				}
				if got := strings.HasSuffix(f.calls()[0], "from start"); got != tc.resets {
					t.Errorf("%s: read from the start = %v, want %v", kind, got, tc.resets)
				}
			}
		})
	}
}
