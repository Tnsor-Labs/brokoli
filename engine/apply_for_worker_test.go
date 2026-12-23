package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
)

func TestAWorkerSendsAgainOnlyWhatMayHaveBeenLost(t *testing.T) {
	lost, refused := errors.New("connection reset"), errors.Join(extensions.ErrResultRefused, errors.New("409"))
	ok := `{"changes":[{"key":"a","action":"created"}]}`
	for name, tc := range map[string]struct {
		errs   []error
		answer string
		sent   int
		want   string // "" for success
	}{
		"at once":          {nil, ok, 1, ""},
		"after two lost":   {[]error{lost, lost}, ok, 3, ""},
		"always lost":      {[]error{lost, lost, lost, lost}, ok, 3, "connection reset"},
		"refused":          {[]error{refused}, ok, 1, "409"},
		"not applied":      {nil, `{"changes":[{"key":"a","action":"created"}],"error":"key b: no"}`, 1, "key b: no"},
		"answer cut short": {nil, `{"chan`, 3, "unexpected end"},
	} {
		t.Run(name, func(t *testing.T) {
			sent := 0
			a := ServerApplier{Wait: []time.Duration{0, 0}, Send: func(_ context.Context, runID string, _ []byte) ([]byte, error) {
				sent++
				if runID != "r" {
					t.Errorf("run = %q", runID)
				}
				if sent <= len(tc.errs) {
					return nil, tc.errs[sent-1]
				}
				return []byte(tc.answer), nil
			}}
			changes, err := a.ApplyPipelines(t.Context(), ApplyPipelinesRequest{RunID: "r"})
			if sent != tc.sent {
				t.Errorf("sent %d times, want %d", sent, tc.sent)
			}
			if tc.want == "" && (err != nil || len(changes) != 1) || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("changes %v, err %v", changes, err)
			}
			if name == "not applied" && len(changes) != 1 {
				t.Errorf("the changes made before the failure are missing: %v", changes)
			}
		})
	}

	ctx, cancel := context.WithCancel(t.Context())
	a := ServerApplier{Send: func(context.Context, string, []byte) ([]byte, error) { cancel(); return nil, lost }}
	if _, err := a.ApplyPipelines(ctx, ApplyPipelinesRequest{}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	a.Send = func(context.Context, string, []byte) ([]byte, error) { t.Error("sent"); return nil, nil }
	big := []GeneratedPipeline{{Key: "a", Definition: []byte(`"` + strings.Repeat("x", MaxGeneratorResult) + `"`)}}
	if _, err := a.ApplyPipelines(t.Context(), ApplyPipelinesRequest{Pipelines: big}); err == nil || !strings.Contains(err.Error(), "nothing was applied") {
		t.Errorf("too big: %v", err)
	}
}

type localQueue struct{ *idempotentFakeQueue }

func (localQueue) ProcessLocal() {}

func TestAGeneratorGoesOnlyToAWorkerThatCanSendItsResult(t *testing.T) {
	eng, s := newExecCtxTestEngine(t)
	gen := generatorOf(nil)
	gen.ID, gen.Name = "gen", "gen"
	if err := s.CreatePipeline(gen); err != nil {
		t.Fatal(err)
	}
	seedCancelTestPipeline(t, s, "plain")
	queue := newIdempotentFakeQueue()

	eng.PipelineApplier = &recordingApplier{}
	for _, tc := range []struct {
		queue   extensions.JobQueue
		applies bool
		want    bool
	}{{nil, false, true}, {localQueue{queue}, false, true}, {queue, false, false}, {queue, true, true}} {
		eng.JobQueue, eng.AppliesForWorkers = tc.queue, tc.applies
		if got := eng.GeneratorsSupported(); got != tc.want {
			t.Errorf("queue %T, applies %v: supported = %v", tc.queue, tc.applies, got)
		}
	}

	eng.JobQueue, eng.AppliesForWorkers = queue, false
	if _, err := eng.RunPipelineAsync("gen"); !errors.Is(err, ErrGeneratorsNotOnWorkers) {
		t.Fatalf("err = %v", err)
	}
	if queue.Len() != 0 {
		t.Fatal("the refused run was queued")
	}
	eng.AppliesForWorkers = true
	for _, id := range []string{"gen", "plain"} {
		run, err := eng.RunPipelineAsync(id)
		if err != nil {
			t.Fatal(err)
		}
		job, _ := queue.job(run)
		if needs := slices.Contains(job.RequiredCapabilities, models.FeatureGenerators); needs != (id == "gen") {
			t.Errorf("%s needs %v", id, job.RequiredCapabilities)
		}
	}

	// So it does when its first delivery was lost.
	seedPendingWithOutbox(t, s, "gen", "lost", 10*time.Minute, nil)
	if _, err := eng.redispatchPendingOnce(2 * time.Minute); err != nil {
		t.Fatal(err)
	}
	if job, _ := queue.job("lost"); !slices.Contains(job.RequiredCapabilities, models.FeatureGenerators) {
		t.Errorf("queued again, it needs %v", job.RequiredCapabilities)
	}
}

// A version is a copy of the pipeline as it was. Which organization and
// workspace it belongs to is a fact of today.
func TestAWorkersResultIsAppliedWhereTheGeneratorIsNow(t *testing.T) {
	eng, s := newExecCtxTestEngine(t)
	gen := generatorOf(map[string]any{"apply": "auto", "max_nodes": 7})
	gen.ID, gen.Name, gen.OrgID, gen.WorkspaceID = "gen", "gen", "org-now", "ws-now"
	if err := s.CreatePipeline(gen); err != nil {
		t.Fatal(err)
	}
	old := *gen
	old.ID, old.OrgID, old.WorkspaceID = "copied-from", "org-then", "ws-then"
	snapshot, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	version, err := s.SavePipelineVersion("gen", string(snapshot), "")
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	if err := s.CreateRun(&models.Run{ID: "r", PipelineID: "gen", OrgID: "org-now", Status: models.RunStatusRunning, StartedAt: &started, PipelineVersion: version}); err != nil {
		t.Fatal(err)
	}
	applier := &recordingApplier{}
	eng.PipelineApplier = applier
	if _, err := eng.ApplyForWorker(t.Context(), "r", []byte(`{"input_fingerprint":"f","pipelines":[{"key":"a","pipeline":{}}]}`)); err != nil {
		t.Fatal(err)
	}
	got := applier.got[0]
	if g := got.Generator; g.ID != "gen" || g.OrgID != "org-now" || g.WorkspaceID != "ws-now" {
		t.Errorf("generator %s of %s, %s", g.ID, g.OrgID, g.WorkspaceID)
	}
	if got.RunID != "r" || !got.StartedAt.Equal(started) || got.Review || got.MaxNodes != 7 || got.InputFingerprint != "f" {
		t.Errorf("request = %+v", got)
	}

	eng.PipelineApplier = nil
	if _, err := eng.ApplyForWorker(t.Context(), "r", []byte(`{}`)); !errors.Is(err, ErrNotApplicable) {
		t.Errorf("without an applier: %v", err)
	}
}
