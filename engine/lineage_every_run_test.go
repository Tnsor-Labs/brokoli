package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// settled is what the catalogue has heard once nothing is left to send.
func (c *capturingLineage) settled(e *Engine) string {
	e.bg.Wait()
	return strings.Join(c.kinds(), " ")
}

func TestTheCatalogueHearsOfEveryWayToRun(t *testing.T) {
	for name, start := range map[string]func(*testing.T, *Engine, *models.Pipeline) error{
		"synchronous": func(_ *testing.T, e *Engine, p *models.Pipeline) error {
			_, err := e.RunPipeline(p.ID)
			return err
		},
		"from the UI or API": func(_ *testing.T, e *Engine, p *models.Pipeline) error {
			_, err := e.RunPipelineAsync(p.ID)
			return err
		},
		"from the queue": func(t *testing.T, e *Engine, p *models.Pipeline) error {
			run := &models.Run{ID: common.NewID(), PipelineID: p.ID, Status: models.RunStatusPending}
			if err := e.store.CreateRun(run); err != nil {
				t.Fatal(err)
			}
			_, err := e.ExecuteQueuedRun(run.ID, p.ID, nil)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, p, _, _ := emitTestPipeline(t, false)
			e := drainEngineOnCleanup(t, NewEngine(s))
			heard := &capturingLineage{}
			e.Lineage = heard
			if err := start(t, e, p); err != nil {
				t.Fatal(err)
			}
			if got := heard.settled(e); got != "START COMPLETE" {
				t.Errorf("heard %q", got)
			}
		})
	}

	t.Run("resumed", func(t *testing.T) {
		s, p, in, _ := emitTestPipeline(t, true)
		e := drainEngineOnCleanup(t, NewEngine(s))
		failed, err := e.RunPipeline(p.ID)
		if err == nil {
			t.Fatal("the run did not fail")
		}
		if err := os.WriteFile(in, []byte("id\n1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		heard := &capturingLineage{}
		e.Lineage = heard
		if _, err := e.ResumeRun(failed.ID); err != nil {
			t.Fatal(err)
		}
		if got := heard.settled(e); got != "START COMPLETE" {
			t.Errorf("heard %q", got)
		}
	})
}

func TestTheCatalogueHearsOfAWaitingRunWhenItEnds(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "gate")
	for name, tc := range map[string]struct {
		end  func(t *testing.T, e *Engine, runID string)
		want string
		says string
	}{
		"woken": {func(t *testing.T, e *Engine, runID string) {
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(gate) })
			if _, err := e.WakeParkedRun(runID); err != nil {
				t.Fatal(err)
			}
		}, "START COMPLETE", ""},
		"timed out": {func(_ *testing.T, e *Engine, runID string) {
			e.TimeoutParkedRun(models.ParkedWait{RunID: runID, PipelineID: "w", NodeID: "gate", Condition: `{"type":"file_exists"}`}, time.Now().UTC())
		}, "START FAIL", "not met by"},
		"cancelled": {func(t *testing.T, e *Engine, runID string) {
			if err := e.CancelRun(runID); err != nil {
				t.Fatal(err)
			}
		}, "START FAIL", "cancelled"},
		"recovered": {func(t *testing.T, e *Engine, runID string) {
			run, err := e.store.GetRun(runID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.markRecoveryFailed(run, "the server stopped"); err != nil {
				t.Fatal(err)
			}
		}, "START FAIL", "the server stopped"},
	} {
		t.Run(name, func(t *testing.T) {
			s, e, dir := waitTestEngine(t)
			heard := &capturingLineage{}
			e.Lineage = heard
			mkWaitPipeline(t, s, dir, "w", gate, map[string]any{"timeout": "1h"})
			run, err := e.RunPipeline("w")
			if err != nil || run.Status != models.RunStatusWaiting {
				t.Fatalf("run = %+v, %v", run, err)
			}
			if got := heard.settled(e); got != "START" {
				t.Fatalf("while it waits, heard %q", got)
			}
			awaitNoActiveRuns(t, e)
			tc.end(t, e, run.ID)
			awaitNoActiveRuns(t, e)
			if got := heard.settled(e); got != tc.want {
				t.Fatalf("heard %q, want %q", got, tc.want)
			}
			if fail, _ := heard.find("FAIL"); !strings.Contains(fail.errMsg, tc.says) || (tc.says != "" && len(fail.inputs) != 1) {
				t.Errorf("fail = %+v, want it to say %q", fail, tc.says)
			}
		})
	}
}

func TestTheCatalogueDoesNotHearOfARunThatNeverBegan(t *testing.T) {
	s, p, _, _ := emitTestPipeline(t, false)
	e := drainEngineOnCleanup(t, NewEngine(s))
	heard := &capturingLineage{}
	e.Lineage = heard
	if err := s.CreateRun(&models.Run{ID: "queued", PipelineID: p.ID, Status: models.RunStatusPending}); err != nil {
		t.Fatal(err)
	}
	if err := e.CancelRun("queued"); err != nil {
		t.Fatal(err)
	}
	if got := heard.settled(e); got != "" {
		t.Errorf("heard %q", got)
	}
}

// slowCatalogue answers when it is let go.
type slowCatalogue struct {
	capturingLineage
	hold chan struct{}
}

func (c *slowCatalogue) EmitRunStart(a, b, runID string, in, out []extensions.LineageDataset) error {
	<-c.hold
	return c.capturingLineage.EmitRunStart(a, b, runID, in, out)
}

func TestASlowCatalogueHoldsUpNoRun(t *testing.T) {
	s, p, _, _ := emitTestPipeline(t, false)
	e := drainEngineOnCleanup(t, NewEngine(s))
	slow := &slowCatalogue{hold: make(chan struct{})}
	e.Lineage = slow
	const runs = lineageSenders + 2
	for range runs {
		if _, err := e.RunPipeline(p.ID); err != nil { // hangs if it waits for the catalogue
			t.Fatal(err)
		}
	}
	if heard := slow.kinds(); len(heard) != 0 {
		t.Fatalf("heard %v before a start was answered", heard)
	}

	// Beyond the limit events are dropped, and a dropped start leaves
	// nothing for its end to wait for.
	e.lineage.waiting.Add(maxLineageWaiting)
	if _, err := e.RunPipeline(p.ID); err != nil {
		t.Fatal(err)
	}
	e.lineage.waiting.Add(-maxLineageWaiting)

	close(slow.hold)
	e.bg.Wait()
	order := map[string]string{}
	for _, event := range slow.events {
		order[event.runID] += event.kind + " "
	}
	if len(order) != runs {
		t.Errorf("heard of %d runs, want %d", len(order), runs)
	}
	for id, kinds := range order {
		if kinds != "START COMPLETE " {
			t.Errorf("run %s: %s", id, kinds)
		}
	}
	if n := e.lineage.waiting.Load(); n != 0 {
		t.Errorf("%d still counted as waiting", n)
	}
	e.lineage.starting.Range(func(k, _ any) bool { t.Errorf("run %v is still kept", k); return true })
}

func TestTheEndOfARunDuringShutdownIsReported(t *testing.T) {
	s, p, _, _ := emitTestPipeline(t, false)
	e := NewEngine(s)
	heard := &capturingLineage{}
	e.Lineage = heard
	now := time.Now()
	run := &models.Run{ID: "r", PipelineID: p.ID, Status: models.RunStatusRunning, StartedAt: &now}
	e.reportRunStart(p, run)
	if err := e.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	run.Status, run.FinishedAt = models.RunStatusSuccess, &now
	e.reportRunEnd(p, run)
	if got := strings.Join(heard.kinds(), " "); got != "START COMPLETE" {
		t.Errorf("heard %q", got)
	}
}

// A remote worker executes the run, and its host only writes down where it is.
func TestTheHostReportsARemoteRun(t *testing.T) {
	s, p, _, _ := emitTestPipeline(t, false)
	e := drainEngineOnCleanup(t, NewEngine(s))
	heard := &capturingLineage{}
	e.Lineage = heard
	began := time.Now().UTC()
	run := &models.Run{ID: "remote", PipelineID: p.ID, Status: models.RunStatusPending, StartedAt: &began}
	if err := s.CreateRun(run); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		status models.RunStatus
		want   string
	}{
		{models.RunStatusPending, ""},
		{models.RunStatusRunning, "START"},
		{models.RunStatusFailed, "START FAIL"},
	} {
		run.Status = step.status
		if step.status == models.RunStatusFailed {
			ended := began.Add(time.Second)
			run.FinishedAt, run.Error = &ended, "no route to the source"
		}
		if err := s.UpdateRun(run); err != nil {
			t.Fatal(err)
		}
		e.ReportRemoteRun(run.ID)
		if got := heard.settled(e); got != step.want {
			t.Errorf("when %s, heard %q, want %q", step.status, got, step.want)
		}
	}
	if fail, _ := heard.find("FAIL"); fail.errMsg != "no route to the source" || len(fail.inputs) != 1 {
		t.Errorf("fail = %+v", fail)
	}
	e.ReportRemoteRun("no-such-run")
	if got := heard.settled(e); got != "START FAIL" {
		t.Errorf("then heard %q", got)
	}
	e.Lineage = nil // no catalogue
	e.ReportRemoteRun(run.ID)
	e.bg.Wait()
}
