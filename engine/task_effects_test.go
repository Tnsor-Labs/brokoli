package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/pkg/taskruntime"
	"github.com/Tnsor-Labs/brokoli/store"
)

// effectBench runs tasks that write down each start, with the key they got.
type effectBench struct {
	*taskTestEngine
	t       *testing.T
	effects string
	remote  bool
	started string
}

func newEffectBench(t *testing.T, effects string, remote bool) *effectBench {
	t.Helper()
	skipIfNoPython3(t)
	b := &effectBench{newTaskEngine(t), t, effects, remote, filepath.Join(t.TempDir(), "started")}
	if remote {
		b.useWorker()
	}
	return b
}

// useWorker gives the engine a worker, which runs its tasks.
func (e *taskTestEngine) useWorker() {
	e.eng.InstanceJobQueue = &fakeInstanceJobQueue{
		attempts: e.s, artifacts: e.eng.ArtifactStore, delay: time.Millisecond,
		respond: func(job extensions.RunJob) ([]string, []common.DataRow, string) {
			ds, err := ExecuteTaskWorkOrderContext(context.Background(), e.s, job.RunID, job.NodeID, job.WorkOrder)
			if err != nil {
				return nil, nil, err.Error()
			}
			return ds.Columns, ds.Rows, ""
		},
	}
}

// task is a node that notes its start and then runs body.
func (b *effectBench) task(id, body string, config map[string]any) models.Node {
	b.t.Helper()
	source := fmt.Sprintf(`import os
def run(input=None):
    item = (list(input) or [{}])[0].get("id", "") if input is not None else ""
    with open(%q, "a") as f:
        f.write("%%s:%%s\n" %% (item, os.environ.get("BROKOLI_EFFECT_IDEMPOTENCY_KEY", "")))
    starts = open(%q).read().count(item + ":")
%s
`, b.started, b.started, body)
	digest := "sha256:" + strings.Repeat("0", 64)
	archive, err := taskbundlev2.Assemble(map[string]string{"fixture_task.py": source}, &taskbundlev2.Manifest{
		Format: taskbundlev2.Format, Name: "fixture-task", InterfaceDigest: digest, SourceDigest: digest,
		Payloads: []taskbundlev2.Payload{{
			ID: "python-any", Runtime: taskbundlev2.RuntimePython, OS: "any", Arch: "any", PayloadDigest: digest,
			Entrypoint: taskbundlev2.Entrypoint{Module: "fixture_task", Symbol: "run"}, Effects: b.effects,
		}},
	})
	if err != nil {
		b.t.Fatal(err)
	}
	if _, err := b.s.PutTaskBundleV2(taskOrg, taskbundlev2.DigestOf(archive), archive); err != nil {
		b.t.Fatal(err)
	}
	config["task_bundle"] = map[string]any{"digest": taskbundlev2.DigestOf(archive), "format": taskbundlev2.Format}
	config["max_retries"], config["retry_delay"] = 2.0, 1.0
	return models.Node{ID: id, Name: id, Type: models.NodeTypeTask, Config: config}
}

func (b *effectBench) run(nodes []models.Node, edges ...models.Edge) *models.Run {
	b.t.Helper()
	p := &models.Pipeline{ID: common.NewID(), Name: "effects", Enabled: true, OrgID: taskOrg, IRVersion: "2.3", Nodes: nodes, Edges: edges}
	if refused := ValidatePipeline(p); refused.HasErrors() {
		b.t.Fatal(refused.Error())
	}
	if err := b.s.CreatePipeline(p); err != nil {
		b.t.Fatal(err)
	}
	run, err := b.eng.RunPipeline(p.ID)
	if run == nil {
		b.t.Fatal(err)
	}
	return run
}

// starts are the items that were started and the keys they had, in order.
func (b *effectBench) starts() (items, keys []string) {
	b.t.Helper()
	data, err := os.ReadFile(b.started)
	if err != nil && !os.IsNotExist(err) {
		b.t.Fatal(err)
	}
	for line := range strings.Lines(string(data)) {
		item, key, _ := strings.Cut(strings.TrimSpace(line), ":")
		items, keys = append(items, item), append(keys, key)
	}
	return items, keys
}

func onBoth(t *testing.T, test func(t *testing.T, remote bool)) {
	for name, remote := range map[string]bool{"here": false, "on a worker": true} {
		t.Run(name, func(t *testing.T) { test(t, remote) })
	}
}

func TestATaskIsRetriedAsItsEffectsAllow(t *testing.T) {
	const failsOnce = "    if starts == 1: raise RuntimeError('the answer was lost')\n    return 7"
	for effects, want := range map[string]struct {
		status models.RunStatus
		starts int
		key    bool
	}{
		taskbundlev2.EffectPure:              {models.RunStatusSuccess, 2, false},
		taskbundlev2.EffectIdempotentWithKey: {models.RunStatusSuccess, 2, true},
		taskbundlev2.EffectNonIdempotent:     {models.RunStatusFailed, 1, false},
	} {
		t.Run(effects, func(t *testing.T) {
			onBoth(t, func(t *testing.T, remote bool) {
				b := newEffectBench(t, effects, remote)
				run := b.run([]models.Node{b.task("task", failsOnce, map[string]any{})})
				_, keys := b.starts()
				if run.Status != want.status || len(keys) != want.starts {
					t.Fatalf("the run is %s after %d starts, want %s after %d: %s", run.Status, len(keys), want.status, want.starts, run.Error)
				}
				if want.key != (len(keys[0]) == 64) || len(slices.Compact(keys)) != 1 {
					t.Errorf("keys = %q, want the same one in every attempt: %v", keys, want.key)
				}
				if want.status == models.RunStatusFailed && !strings.Contains(run.Error, "the answer was lost") {
					t.Errorf("the run says %q, and not what went wrong", run.Error)
				}
			})
		})
	}
}

// The failure comes before the start, so the task may be tried again.
func TestATaskThatMustNotRunTwiceIsRetriedUntilItStarts(t *testing.T) {
	b := newEffectBench(t, taskbundlev2.EffectNonIdempotent, false)
	node := b.task("task", "    return 7", map[string]any{})
	broken := &bundlesFailingOnce{SQLiteStore: b.s}
	b.eng.store = broken
	if run := b.run([]models.Node{node}); run.Status != models.RunStatusSuccess {
		t.Fatalf("the run is %s: %s", run.Status, run.Error)
	}
	if items, _ := b.starts(); len(items) != 1 || !broken.failed {
		t.Errorf("%d starts, and a failure before the first: %v", len(items), broken.failed)
	}
}

type bundlesFailingOnce struct {
	*store.SQLiteStore
	failed bool
}

func (s *bundlesFailingOnce) GetTaskBundleV2(org, digest string) ([]byte, error) {
	if !s.failed {
		s.failed = true
		return nil, fmt.Errorf("the connection was reset")
	}
	return s.SQLiteStore.GetTaskBundleV2(org, digest)
}

// A job is delivered again when its worker is gone, and the second worker
// cannot know what the first one did.
func TestATaskThatMustNotRunTwiceIsRefusedToASecondWorker(t *testing.T) {
	b := newEffectBench(t, taskbundlev2.EffectNonIdempotent, false)
	node := b.task("task", "    return 7", map[string]any{})
	order := &extensions.InstanceWorkOrder{NodeType: "task", OrgID: taskOrg, Config: node.Config, TimeoutSeconds: 60}
	deliver := func(run string) error {
		_, err := ExecuteTaskWorkOrderContext(t.Context(), b.s, run, "task", order)
		return err
	}
	if err := deliver("run-1"); err != nil {
		t.Fatal(err)
	}
	if err := deliver("run-1"); err == nil || !strings.Contains(err.Error(), "must not run twice") {
		t.Errorf("the second delivery ended with %v", err)
	}
	if err := deliver("run-2"); err != nil {
		t.Errorf("another run is its own: %v", err)
	}
	if items, _ := b.starts(); len(items) != 2 {
		t.Errorf("%d starts, want one per run", len(items))
	}
}

// An attempt that is over before the task starts leaves the start to the next.
func TestATaskThatIsOverBeforeItStartsMayStartAgain(t *testing.T) {
	b := newEffectBench(t, taskbundlev2.EffectNonIdempotent, false)
	node := b.task("task", "    return 7", map[string]any{})
	order := &extensions.InstanceWorkOrder{NodeType: "task", OrgID: taskOrg, Config: node.Config, TimeoutSeconds: 60}
	over, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ExecuteTaskWorkOrderContext(over, b.s, "run", "task", order); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled attempt ended with %v", err)
	}
	if _, err := ExecuteTaskWorkOrderContext(t.Context(), b.s, "run", "task", order); err != nil {
		t.Errorf("the next attempt: %v", err)
	}
	if items, _ := b.starts(); len(items) != 1 {
		t.Errorf("%d starts, want 1", len(items))
	}
}

// A task that somebody stops did not run out of time.
func TestATaskThatIsCancelledIsNotOutOfTime(t *testing.T) {
	b := newEffectBench(t, taskbundlev2.EffectPure, false)
	node := b.task("task", "    import time; time.sleep(60)", map[string]any{})
	order := &extensions.InstanceWorkOrder{NodeType: "task", OrgID: taskOrg, Config: node.Config, TimeoutSeconds: 60}
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		defer cancel()
		for i := 0; i < 1000; i++ {
			if _, err := os.Stat(b.started); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	_, err := ExecuteTaskWorkOrderContext(ctx, b.s, "run", "task", order)
	if err == nil || !strings.Contains(err.Error(), ": cancelled: ") {
		t.Errorf("error %v, want one that says it was cancelled", err)
	}
}

// Its platform does not matter to a worker that may not run the task at all.
func TestARefusedStartIsSaidOnAnyPlatform(t *testing.T) {
	digest := "sha256:" + strings.Repeat("0", 64)
	manifest := &taskbundlev2.Manifest{InterfaceDigest: digest, Payloads: []taskbundlev2.Payload{{
		ID: "elsewhere", Runtime: taskbundlev2.RuntimePython, OS: "plan9", Arch: "any", PayloadDigest: digest,
		Effects: taskbundlev2.EffectNonIdempotent,
	}}}
	s := newTaskEngine(t).s
	record := &taskruntime.ResolvedExecutionRecord{BundleDigest: digest, PayloadID: "elsewhere"}
	if err := claimOnlyStart(s, "run", "task", record); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveExecutionRecord(s, "run", "task", digest, manifest); !errors.Is(err, errTaskAlreadyStarted) {
		t.Errorf("refused with %v", err)
	}
}

func TestOfTwoWorkersOneMayStartTheTask(t *testing.T) {
	b := newEffectBench(t, taskbundlev2.EffectNonIdempotent, false)
	node := b.task("task", "    return 7", map[string]any{})
	order := &extensions.InstanceWorkOrder{NodeType: "task", OrgID: taskOrg, Config: node.Config, TimeoutSeconds: 60}
	results := make(chan error)
	for range 4 {
		go func() {
			_, err := ExecuteTaskWorkOrderContext(context.Background(), b.s, "run", "task", order)
			results <- err
		}()
	}
	done := 0
	for range 4 {
		if err := <-results; err == nil {
			done++
		} else if !strings.Contains(err.Error(), "must not run twice") {
			t.Error(err)
		}
	}
	if items, _ := b.starts(); done != 1 || len(items) != 1 {
		t.Errorf("%d of 4 workers finished it and it was started %d times, want 1 and 1", done, len(items))
	}
}

// Each item is its own task: one that failed after its start stays failed,
// and the others get their turn.
func TestTheItemsOfAMappedTaskStartOnceEach(t *testing.T) {
	onBoth(t, func(t *testing.T, remote bool) {
		b := newEffectBench(t, taskbundlev2.EffectNonIdempotent, remote)
		task := b.task("task", "    if item == 'b': raise RuntimeError('no')\n    return list(input)",
			map[string]any{"map": map[string]any{"over": "items", "key": "id"}})
		task.Interface = mappedTaskInterface()
		csv := writeCSV(t, t.TempDir(), "items.csv", "id\na\nb\nc\n")
		run := b.run([]models.Node{{ID: "items", Name: "items", Type: models.NodeTypeSourceFile,
			Config: map[string]any{"path": csv, "format": "csv"}}, task}, models.Edge{From: "items", To: "task"})
		items, _ := b.starts()
		slices.Sort(items)
		if run.Status != models.RunStatusFailed || !slices.Equal(items, []string{"a", "b", "c"}) {
			t.Errorf("the run is %s and started %v, want it failed and each item once", run.Status, items)
		}
		if !strings.Contains(run.Error, "RuntimeError: no") {
			t.Errorf("the run says %q, and not what went wrong", run.Error)
		}
	})
}

func TestATaskInAGroupStartsOncePerItem(t *testing.T) {
	onBoth(t, func(t *testing.T, remote bool) {
		b := newEffectBench(t, taskbundlev2.EffectNonIdempotent, remote)
		task := b.task("task", "    return list(input)", map[string]any{})
		task.Interface = mappedTaskInterface()
		csv := writeCSV(t, t.TempDir(), "items.csv", "id\na\nb\n")
		run := b.run([]models.Node{
			{ID: "items", Name: "items", Type: models.NodeTypeSourceFile, Config: map[string]any{"path": csv, "format": "csv"}},
			{ID: "each", Name: "each", Type: models.NodeTypeGroup, Collect: models.CollectUnion,
				Config: map[string]any{"map": map[string]any{"over": "items", "key": "id"}}, Nodes: []models.Node{task}},
		}, models.Edge{From: "items", To: "each"})
		items, _ := b.starts()
		slices.Sort(items)
		if run.Status != models.RunStatusSuccess || !slices.Equal(items, []string{"a", "b"}) {
			t.Errorf("the run is %s and started %v, want it done and each item once: %s", run.Status, items, run.Error)
		}
	})
}

// A timeout ends the attempt from outside, and the task had started. It ends
// within the time that a timed-out attempt has to stop: one that does not is
// never retried, whatever it runs.
func TestATaskThatMustNotRunTwiceIsNotRetriedAfterATimeout(t *testing.T) {
	b := newEffectBench(t, taskbundlev2.EffectNonIdempotent, false)
	run := b.run([]models.Node{b.task("task", "    import time; time.sleep(1.4)", map[string]any{"timeout": 1.0})})
	if items, _ := b.starts(); run.Status != models.RunStatusFailed || len(items) != 1 || strings.Contains(run.Error, "already started") {
		t.Errorf("the run is %s after %d starts, want it failed after one, with the timeout: %s", run.Status, len(items), run.Error)
	}
}

func TestEffectKey(t *testing.T) {
	keys := []string{effectKey("run", "node", ""), effectKey("run", "node", "a"), effectKey("run", "nodea", ""),
		effectKey("run2", "node", ""), effectKey("ru", "nnode", "")}
	slices.Sort(keys)
	if len(slices.Compact(keys)) != 5 {
		t.Error("two executions have the same key")
	}
}
