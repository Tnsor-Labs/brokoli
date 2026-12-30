package engine

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// Two organizations with a pipeline of the same name and the same pipeline_id.
func TestTheRunsOfOneTenantDoNotHoldUpAnother(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		slug := "nightly-" + common.NewID()
		of := func(org string) func(*models.Pipeline) {
			return func(p *models.Pipeline) { p.OrgID, p.WorkspaceID, p.PipelineID, p.Name = org, "ws-"+org, slug, slug }
		}
		a, b := newTurns(t, s, models.OverlapWait, of("a")), newTurns(t, s, models.OverlapWait, of("b"))
		first := a.start(RunOptions{})
		behind := a.start(RunOptions{})
		other := b.start(RunOptions{})
		if other.BlockedByRunID != "" || behind.BlockedByRunID != first.ID {
			t.Fatalf("the run of b stands behind %q, the second one of a behind %q", other.BlockedByRunID, behind.BlockedByRunID)
		}
		if first.OrgID != "a" || behind.OrgID != "a" || other.OrgID != "b" {
			t.Errorf("the runs belong to %q, %q and %q", first.OrgID, behind.OrgID, other.OrgID)
		}
		// The end of a run of b is no turn of a.
		b.e.nextTurn(b.id)
		if err := b.e.CancelRun(other.ID); err != nil {
			t.Fatal(err)
		}
		a.sched.pollParkedWaits()
		a.e.bg.Wait()
		if a.read(behind.ID).StartedAt != nil {
			t.Error("a run of a started when one of b ended")
		}
	})
}

// A host that places runs itself goes through the same door.
func TestAHostAcceptsARunLikeTheEngineDoes(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		inA := func(p *models.Pipeline) { p.OrgID = "a" }
		for _, c := range []struct {
			overlap string
			change  func(*models.Pipeline)
			busy    bool
			want    models.RunStatus
		}{
			{models.OverlapAllow, inA, true, models.RunStatusPending},
			{models.OverlapSkip, inA, false, models.RunStatusPending},
			{models.OverlapSkip, inA, true, models.RunStatusBlocked},
			{models.OverlapWait, inA, true, models.RunStatusWaiting},
			{models.OverlapWait, func(p *models.Pipeline) { p.OrgID, p.DependsOn = "a", []string{"none"} }, false, models.RunStatusBlocked},
		} {
			x := newTurns(t, s, c.overlap, c.change)
			if c.busy {
				x.start(RunOptions{})
			}
			run, err := x.e.AcceptRun(x.id, RunOptions{
				Params: map[string]string{"day": "1"}, TriggeredBy: &models.RunAttribution{Kind: models.RunTriggerKindUser, UserName: "Ana"},
			})
			if err != nil {
				t.Fatal(err)
			}
			stored := x.read(run.ID)
			if run.Status != c.want || stored.Status != c.want {
				t.Errorf("%s, busy %v: %s, stored as %s", c.overlap, c.busy, run.Status, stored.Status)
			}
			if stored.PipelineID != x.id || stored.OrgID != "a" || stored.PipelineVersion < 1 || stored.Params["day"] != "1" {
				t.Errorf("%s, busy %v: stored as %+v", c.overlap, c.busy, stored)
			}
			if who, err := s.GetRunAttribution([]string{run.ID}); err != nil || who[run.ID].UserName != "Ana" {
				t.Errorf("%s, busy %v: started by %+v, %v", c.overlap, c.busy, who[run.ID], err)
			}
		}
	})
}

// Only a pipeline of nobody takes the organization of whoever asks.
func TestARunIsOfTheOrganizationOfItsPipeline(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		for pipeline, want := range map[string]string{"a": "a", "": "b"} {
			x := newTurns(t, s, "", func(p *models.Pipeline) { p.OrgID = pipeline })
			openGate(t, x.gate)
			accepted, err := x.e.AcceptRun(x.id, RunOptions{OrgID: "b"})
			if err != nil {
				t.Fatal(err)
			}
			ran, err := x.e.RunPipelineOpts(x.id, RunOptions{OrgID: "b"})
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{accepted.ID, ran.ID} {
				if got := x.read(id).OrgID; got != want {
					t.Errorf("a pipeline of %q, asked for by b: the run is of %q", pipeline, got)
				}
			}
		}
	})
}

func TestAHostIsRefusedWhatTheEngineRefuses(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		day := map[string]any{"day": map[string]any{"type": map[string]any{"kind": "string"}}}
		for name, c := range map[string]struct {
			change func(*models.Pipeline)
			opts   RunOptions
			want   func(error) bool
		}{
			"a draft": {func(p *models.Pipeline) { p.Draft = true }, RunOptions{}, func(err error) bool { return errors.Is(err, ErrPipelineIsDraft) }},
			"an invalid pipeline": {func(p *models.Pipeline) { p.Nodes[0].Type = "nothing" }, RunOptions{}, func(err error) bool {
				_, ok := errors.AsType[*ValidationError](err)
				return ok
			}},
			"a parameter of another type": {func(p *models.Pipeline) { p.Parameters = day }, RunOptions{TypedParams: map[string]any{"day": 1.0}},
				func(err error) bool { return errors.Is(err, ErrParameterResolution) }},
		} {
			x := newTurns(t, s, "", c.change)
			if run, err := x.e.AcceptRun(x.id, c.opts); !c.want(err) {
				t.Errorf("%s: %+v, %v", name, run, err)
			}
			if n := len(x.runs()); n != 0 {
				t.Errorf("%s: %d runs", name, n)
			}
		}
		x := newTurns(t, s, "", func(p *models.Pipeline) { p.Parameters = day })
		run, err := x.e.AcceptRun(x.id, RunOptions{TypedParams: map[string]any{"day": "monday"}})
		if err != nil || x.read(run.ID).Parameters["day"] != "monday" {
			t.Errorf("%+v, %v", run, err)
		}
	})
}

// A stored version may be from before its pipeline had a workspace.
func TestAStoredVersionDoesNotSayWhoseThePipelineIs(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		x := newTurns(t, s, "", func(p *models.Pipeline) { p.OrgID, p.WorkspaceID = "a", "ws-a" })
		pipe, err := s.GetPipeline(x.id)
		if err != nil {
			t.Fatal(err)
		}
		pipe.OrgID, pipe.WorkspaceID, pipe.Description = "b", "ws-b", "old"
		snapshot, err := json.Marshal(pipe)
		if err != nil {
			t.Fatal(err)
		}
		version, err := s.SavePipelineVersion(x.id, string(snapshot), "")
		if err != nil {
			t.Fatal(err)
		}
		got, err := x.e.resolvePipelineForRun(x.id, version)
		if err != nil || got.Description != "old" || got.OrgID != "a" || got.WorkspaceID != "ws-a" {
			t.Errorf("%+v, %v", got, err)
		}
	})
}

// What a run was accepted with is what it executes, however long it waited.
func TestAWaitingRunExecutesTheVersionItWasAcceptedWith(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		x := newTurns(t, s, models.OverlapWait)
		first, second := x.start(RunOptions{}), x.start(RunOptions{})
		pipe, err := s.GetPipeline(x.id)
		if err != nil {
			t.Fatal(err)
		}
		pipe.Nodes[0].ID = "edited"
		if err := s.UpdatePipeline(pipe); err != nil {
			t.Fatal(err)
		}
		openGate(t, x.gate)
		x.goOn(x.ended(first.ID, second.ID))
		if ran := executedNodes(t, s, second.ID); !slices.Equal(ran, []string{"gate"}) {
			t.Errorf("it ran %v", ran)
		}
	})
}

// Thousands of runs in the line of one pipeline are not to be looked at as
// often as the waits of everybody else.
func TestOnlyTheNextRunInLineIsLookedAtOften(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		x := newTurns(t, s, models.OverlapWait)
		x.start(RunOptions{})
		next, later := x.start(RunOptions{}), x.start(RunOptions{})
		turn := waitCondition{Type: waitsForTurn}
		if got := x.e.lookAgainAfter(next, turn, time.Second); got != time.Second {
			t.Errorf("the next one after %s", got)
		}
		if got := x.e.lookAgainAfter(later, turn, time.Second); got != turnPollLater {
			t.Errorf("a later one after %s", got)
		}
		if got := x.e.lookAgainAfter(later, waitCondition{Type: "http"}, time.Second); got != time.Second {
			t.Errorf("another wait after %s", got)
		}
	})
}

func TestAnUnknownOverlapIsRefused(t *testing.T) {
	for overlap, ok := range map[string]bool{"": true, "allow": true, "skip": true, "wait": true, "Skip": false, "cancel": false} {
		if err := ValidateOverlap(overlap); (err == nil) != ok {
			t.Errorf("%q: %v", overlap, err)
		}
	}
	pipe := &models.Pipeline{Name: "p", Overlap: "cancel", Nodes: []models.Node{{ID: "w", Name: "w", Type: models.NodeTypeWait, Config: map[string]any{"condition": "file_exists", "path": "/tmp/x"}}}}
	if !ValidatePipeline(pipe).HasErrors() {
		t.Error("a pipeline with an unknown overlap is valid")
	}
}
