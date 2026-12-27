package plugins

import (
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

var acmeJob = NodeTypeDecl{Type: "acme_job", Kind: KindAction}

func jobCall(canWait bool) extensions.ExecutionContext {
	ctx := acmeNode("acme_job", "r1")
	ctx.CanWait = canWait
	return ctx
}

func TestAnActionAsksToWait(t *testing.T) {
	mgr := scriptManager(t, `
[ "$1" = run ] || exit 9
read -r header; echo "got: $header" >&2
echo '{"type":"wait","seconds":1.5,"state":{"job": 9007199254740993},"message":"job 7 is queued"}'`, acmeJob)

	res, err := mgr.Execute(jobCall(true))
	if err != nil {
		t.Fatal(err)
	}
	if w := res.Wait; w == nil || w.For != 1500*time.Millisecond || string(w.State) != `{"job": 9007199254740993}` || w.Message != "job 7 is queued" {
		t.Errorf("wait %+v", res.Wait)
	}
	if res.OutputData != nil {
		t.Errorf("a step that is not done has the output %v", res.OutputData)
	}
	if got := strings.Join(res.Logs, "\n"); !strings.Contains(got, `"can_wait":true`) || strings.Contains(got, "waited") {
		t.Errorf("the first call was %s", got)
	}

	again := jobCall(true)
	again.Waited = &extensions.Waited{State: res.Wait.State, Since: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	if res, err = mgr.Execute(again); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(res.Logs, "\n"); !strings.Contains(got, `"waited":{"state":{"job":9007199254740993},"since":"2026-01-02T03:04:05Z"}`) {
		t.Errorf("the second call was %s", got)
	}

	// A host that does not offer it must not take the request for success.
	if _, err := mgr.Execute(jobCall(false)); err == nil || !strings.Contains(err.Error(), "does not offer") {
		t.Errorf("a host that cannot wait: %v", err)
	}
}

func TestARequestToWaitThatMakesNoSenseFails(t *testing.T) {
	for name, tc := range map[string]struct{ says, fails string }{
		"no time":       {`{"type":"wait"}`, "more than 0"},
		"negative":      {`{"type":"wait","seconds":-1}`, "more than 0"},
		"with a record": {`{"type":"record","data":{"a":1}}` + "\n" + `{"type":"wait","seconds":1}`, "returned records"},
	} {
		t.Run(name, func(t *testing.T) {
			mgr := scriptManager(t, "cat >/dev/null; echo '"+tc.says+"'", acmeJob)
			if _, err := mgr.Execute(jobCall(true)); err == nil || !strings.Contains(err.Error(), tc.fails) {
				t.Errorf("got %v", err)
			}
		})
	}
	t.Run("far away", func(t *testing.T) {
		mgr := scriptManager(t, `cat >/dev/null; echo '{"type":"wait","seconds":1e300}'`, acmeJob)
		if res, err := mgr.Execute(jobCall(true)); err != nil || res.Wait.For != longestWait {
			t.Errorf("got %+v, %v", res, err)
		}
	})
	t.Run("a transform", func(t *testing.T) {
		mgr := scriptManager(t, `cat >/dev/null; echo '{"type":"wait","seconds":1}'`, acmeClean)
		ds := &common.DataSet{Columns: []string{"a"}, Rows: []common.DataRow{{"a": "1"}}}
		if _, err := mgr.Execute(transformNode(ds)); err == nil || !strings.Contains(err.Error(), "only an action") {
			t.Errorf("got %v", err)
		}
	})
}

func TestAWaitingActionIsToldToStop(t *testing.T) {
	mgr := scriptManager(t, `
[ "$1" = stop ] || exit 9
read -r header
case "$header" in *'"waited":{"state":{"job":7}'*'"reason":"timeout"'*) exit 0 ;; esac
echo "$header" >&2; exit 1`, acmeJob)
	ctx := jobCall(true)
	ctx.Waited = &extensions.Waited{State: []byte(`{"job":7}`)}
	if err := mgr.StopWaiting(ctx, extensions.StopTimeout); err != nil {
		t.Error(err)
	}
	if err := mgr.StopWaiting(ctx, extensions.StopCancelled); err == nil {
		t.Error("a stop that failed was reported as done")
	}
}
