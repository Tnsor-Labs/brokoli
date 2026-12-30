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
		by := &models.RunAttribution{Kind: models.RunTriggerKindUser, UserName: "Ana"}
		for _, c := range []struct {
			overlap string
			change  func(*models.Pipeline)
			first   bool
			want    models.RunStatus
		}{
			{models.OverlapAllow, nil, true, models.RunStatusPending},
			{models.OverlapSkip, nil, false, models.RunStatusPending},
			{models.OverlapSkip, nil, true, models.RunStatusBlocked},
			{models.OverlapWait, nil, true, models.RunStatusWaiting},
			{models.OverlapWait, func(p *models.Pipeline) { p.DependsOn = []string{"none"} }, false, models.RunStatusBlocked},
		} {
			x := newTurns(t, s, c.overlap, func(p *models.Pipeline) {
				p.OrgID = "a"
				if c.change != nil {
					c.change(p)
				}
			})
			if c.first {
				x.start(RunOptions{})
			}
			pipe, err := s.GetPipeline(x.id)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			// A caller that is wrong about whose run it is.
			run := &models.Run{PipelineID: "another", OrgID: "b", Status: models.RunStatusPending, StartedAt: &now, PipelineVersion: 3}
			ahead, err := x.e.AcceptRun(pipe, run, by)
			if err != nil {
				t.Fatal(err)
			}
			stored := x.read(run.ID)
			if ahead != (c.want == models.RunStatusPending) || run.Status != c.want || stored.Status != c.want {
				t.Errorf("%+v: ahead %v, %s, stored as %s", c, ahead, run.Status, stored.Status)
			}
			if stored.PipelineID != x.id || stored.OrgID != "a" || stored.PipelineVersion != 3 {
				t.Errorf("%+v: stored as %+v", c, stored)
			}
			if who, err := s.GetRunAttribution([]string{run.ID}); err != nil || who[run.ID].UserName != "Ana" {
				t.Errorf("%+v: started by %+v, %v", c, who[run.ID], err)
			}
		}
		if _, err := newTurns(t, s, "").e.AcceptRun(&models.Pipeline{Draft: true}, &models.Run{}, nil); !errors.Is(err, ErrPipelineIsDraft) {
			t.Errorf("a draft: %v", err)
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
