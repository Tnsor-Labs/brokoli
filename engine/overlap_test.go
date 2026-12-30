package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// turns is a pipeline whose runs end when the gate file is there: until then
// they are parked at its wait node.
type turns struct {
	t     *testing.T
	s     store.Store
	e     *Engine
	sched *Scheduler
	id    string
	gate  string
}

// onEachStore runs a test on SQLite and, if there is one, on PostgreSQL.
func onEachStore(t *testing.T, test func(t *testing.T, s store.Store)) {
	t.Run("sqlite", func(t *testing.T) {
		s, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "turns.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		test(t, s)
	})
	t.Run("postgres", func(t *testing.T) {
		uri := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
		if uri == "" {
			t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
		}
		s, err := store.NewPostgresStore(uri)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		test(t, s)
	})
}

func newTurns(t *testing.T, s store.Store, overlap string, change ...func(*models.Pipeline)) *turns {
	t.Helper()
	dir := t.TempDir()
	x := &turns{t: t, s: s, id: common.NewID(), gate: filepath.Join(dir, "gate")}
	x.restart()
	pipe := &models.Pipeline{
		ID: x.id, Name: "turns " + x.id, Enabled: true, Overlap: overlap, Schedule: "0 * * * *",
		Nodes: []models.Node{{ID: "gate", Name: "gate", Type: models.NodeTypeWait,
			Config: map[string]any{"condition": "file_exists", "path": x.gate, "poll_interval": "1ms"}}},
	}
	for _, c := range change {
		c(pipe)
	}
	x.create(pipe)
	return x
}

func (x *turns) create(p *models.Pipeline) {
	x.t.Helper()
	if err := x.s.CreatePipeline(p); err != nil {
		x.t.Fatal(err)
	}
	x.t.Cleanup(func() { _ = x.s.DeletePipeline(p.ID) })
}

// restart is what remains after the server has been started again.
func (x *turns) restart() {
	x.e = drainEngineOnCleanup(x.t, NewEngine(x.s))
	x.sched = NewScheduler(x.e, x.s, nil)
}

func (x *turns) start(opts RunOptions) *models.Run {
	x.t.Helper()
	run, err := x.e.RunPipelineOpts(x.id, opts)
	if err != nil {
		x.t.Fatal(err)
	}
	return x.read(run.ID)
}

func (x *turns) read(id string) *models.Run {
	x.t.Helper()
	run, err := x.s.GetRun(id)
	if err != nil {
		x.t.Fatal(err)
	}
	return run
}

func (x *turns) runs() []models.Run {
	x.t.Helper()
	runs, err := x.s.ListRunsByPipeline(x.id, 100)
	if err != nil {
		x.t.Fatal(err)
	}
	return runs
}

// goOn lets the watcher work until done, and never lets two runs overlap.
func (x *turns) goOn(done func() bool) {
	x.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			for _, r := range x.runs() {
				x.t.Logf("%s %s behind %q", r.ID, r.Status, r.BlockedByRunID)
			}
			x.t.Fatal("the runs did not go on")
		}
		x.sched.pollParkedWaits()
		active := 0
		for _, r := range x.runs() {
			if !isTerminalRunStatus(r.Status) && r.BlockedByRunID == "" {
				active++
			}
		}
		if active > 1 {
			x.t.Fatalf("%d runs at once", active)
		}
	}
}

func (x *turns) ended(ids ...string) func() bool {
	return func() bool {
		return !slices.ContainsFunc(ids, func(id string) bool { return !isTerminalRunStatus(x.read(id).Status) })
	}
}

func TestARunDoesNotOverlapAnotherOne(t *testing.T) {
	t0, t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	starts := map[string]struct {
		start      func(x *turns) (string, error)
		underSkip  models.RunStatus
		underAllow models.RunStatus
	}{
		"a tick of the schedule": {func(x *turns) (string, error) {
			run, err := x.e.RunPipelineOpts(x.id, RunOptions{Trigger: models.RunTriggerScheduled, DataIntervalStart: &t0, DataIntervalEnd: &t1})
			return run.ID, err
		}, models.RunStatusBlocked, models.RunStatusWaiting},
		"a tick that is not to be missed": {func(x *turns) (string, error) {
			pipe, err := x.s.GetPipeline(x.id)
			if err != nil {
				return "", err
			}
			pipe.Catchup = true
			if err := x.s.UpdatePipeline(pipe); err != nil {
				return "", err
			}
			run, err := x.e.RunPipelineOpts(x.id, RunOptions{Trigger: models.RunTriggerScheduled, DataIntervalStart: &t0, DataIntervalEnd: &t1})
			return run.ID, err
		}, models.RunStatusWaiting, models.RunStatusWaiting},
		"a run from the API": {func(x *turns) (string, error) { return x.e.RunPipelineAsync(x.id) }, models.RunStatusBlocked, models.RunStatusWaiting},
		"a run for a worker": {func(x *turns) (string, error) {
			x.e.JobQueue = &recordingJobQueue{}
			return x.e.RunPipelineAsync(x.id)
		}, models.RunStatusBlocked, models.RunStatusPending},
		"a slice of a backfill": {func(x *turns) (string, error) {
			run, err := x.e.RunPipelineOpts(x.id, RunOptions{Trigger: models.RunTriggerBackfill, DataIntervalStart: &t0, DataIntervalEnd: &t1})
			return run.ID, err
		}, models.RunStatusWaiting, models.RunStatusWaiting},
		"a retry": {func(x *turns) (string, error) {
			now := time.Now().UTC()
			failed := &models.Run{ID: common.NewID(), PipelineID: x.id, Status: models.RunStatusFailed, StartedAt: &now, FinishedAt: &now}
			if err := x.s.CreateRun(failed); err != nil {
				return "", err
			}
			return x.e.ResumeRun(failed.ID, ResumeOptions{})
		}, models.RunStatusWaiting, models.RunStatusWaiting},
		"a step of another pipeline": {func(x *turns) (string, error) {
			x.create(&models.Pipeline{ID: "caller-" + x.id, Name: "caller " + x.id, Enabled: true, Nodes: []models.Node{
				{ID: "c", Name: "c", Type: models.NodeTypeCall, Config: map[string]any{"pipeline_id": x.id}}}})
			parent, err := x.e.RunPipeline("caller-" + x.id)
			if err != nil {
				return "", err
			}
			for _, r := range x.runs() {
				if full := x.read(r.ID); r.ID != parent.ID && full.BlockedByRunID != "" {
					return r.ID, nil
				}
			}
			return x.runs()[0].ID, nil
		}, models.RunStatusWaiting, models.RunStatusWaiting},
	}
	onEachStore(t, func(t *testing.T, s store.Store) {
		for name, c := range starts {
			for overlap, want := range map[string]models.RunStatus{
				"": c.underAllow, models.OverlapAllow: c.underAllow, models.OverlapSkip: c.underSkip, models.OverlapWait: models.RunStatusWaiting,
			} {
				t.Run(name+"/"+overlap, func(t *testing.T) {
					x := newTurns(t, s, overlap)
					first := x.start(RunOptions{})
					id, err := c.start(x)
					if err != nil {
						t.Fatal(err)
					}
					x.e.bg.Wait()
					run := x.read(id)
					held := overlap == models.OverlapSkip || overlap == models.OverlapWait
					if behind := run.BlockedByRunID; run.Status != want || held != (behind == first.ID) || !held && behind != "" {
						t.Fatalf("it is %s behind %q, want %s (%s)", run.Status, behind, want, run.Error)
					}
					if !held {
						return
					}
					if want == models.RunStatusBlocked {
						if !strings.Contains(run.Error, first.ID) || run.FinishedAt == nil {
							t.Errorf("a skipped run is recorded as %+v", run)
						}
						return
					}
					if run.StartedAt != nil || len(run.NodeRuns) > 0 {
						t.Errorf("a waiting run has started: %+v", run)
					}
					openGate(t, x.gate)
					x.e.JobQueue = nil // so that it ends here
					x.goOn(x.ended(first.ID, id))
					if run := x.read(id); run.Status != models.RunStatusSuccess || run.StartedAt == nil || run.BlockedByRunID != "" {
						t.Errorf("after its turn it is %+v", run)
					}
				})
			}
		}
	})
}

func TestWaitingRunsTakeTurnsInOrder(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		x := newTurns(t, s, models.OverlapWait)
		var ids []string
		for range 5 {
			ids = append(ids, x.start(RunOptions{Params: map[string]string{"n": fmt.Sprint(len(ids))}}).ID)
		}
		for range 3 {
			x.sched.pollParkedWaits()
			x.e.bg.Wait()
		}
		if x.read(ids[1]).BlockedByRunID == "" {
			t.Fatal("a run started while the one before it waits at a node")
		}

		x.restart() // the turns are in the database
		openGate(t, x.gate)
		if err := x.e.CancelRun(ids[2]); err != nil {
			t.Fatal(err)
		}
		x.goOn(x.ended(ids...))
		last := time.Time{}
		for i, id := range ids {
			run := x.read(id)
			if i == 2 {
				if run.Status != models.RunStatusCancelled || run.StartedAt != nil {
					t.Errorf("the cancelled run is %+v", run)
				}
				continue
			}
			if run.Status != models.RunStatusSuccess || run.StartedAt.Before(last) || run.Params["n"] != fmt.Sprint(i) {
				t.Errorf("run %d is %+v, the one before it ended at %s", i, run, last)
			}
			last = *run.FinishedAt
		}
	})
}

// Two servers on one database, and several starts at the same instant.
func TestOnlyOneOfTheRunsThatStartAtOnceGoesAhead(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		for _, overlap := range []string{models.OverlapSkip, models.OverlapWait} {
			for range 5 {
				x := newTurns(t, s, overlap)
				other := drainEngineOnCleanup(t, NewEngine(s))
				var wg sync.WaitGroup
				for i := range 8 {
					wg.Go(func() {
						e := []*Engine{x.e, other}[i%2]
						if _, err := e.RunPipelineOpts(x.id, RunOptions{}); err != nil {
							t.Error(err)
						}
					})
				}
				wg.Wait()
				ahead := 0
				for _, r := range x.runs() {
					if r.BlockedByRunID == "" {
						ahead++
					}
				}
				if ahead != 1 || len(x.runs()) != 8 {
					t.Fatalf("%s: %d of %d runs went ahead", overlap, ahead, len(x.runs()))
				}
			}
		}
	})
}

// Two watchers, and a run that comes with an ID before the one that is about
// to start: a dependent's ID has the time of the run it depends on.
func TestATurnIsTakenOnce(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		for range 5 {
			x := newTurns(t, s, models.OverlapWait)
			early := common.NewID()
			first := x.start(RunOptions{})
			waiting := []string{x.start(RunOptions{}).ID, x.start(RunOptions{}).ID, x.start(RunOptions{RunID: early}).ID}
			if err := x.e.CancelRun(first.ID); err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			for _, id := range append(waiting, waiting...) {
				wg.Go(func() {
					if _, err := x.e.WakeParkedRun(id); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			for _, id := range waiting {
				if started := x.read(id).StartedAt != nil; started != (id == early) {
					t.Fatalf("run %s started: %v, and %s is first", id, started, early)
				}
			}
		}
	})
}

func TestAWaitingRunGoesToAWorkerWhenItsTurnComes(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		x := newTurns(t, s, models.OverlapWait)
		first := x.start(RunOptions{})
		queue := &recordingJobQueue{}
		x.e.JobQueue = queue
		id, err := x.e.RunPipelineAsyncWithCapabilities(x.id, []string{"gpu"}, map[string]string{"day": "monday"})
		if err != nil {
			t.Fatal(err)
		}
		if queue.Len() != 0 {
			t.Fatal("it went to the queue before its turn")
		}
		openGate(t, x.gate)
		x.goOn(func() bool { return x.ended(first.ID)() && queue.Len() > 0 })
		x.e.bg.Wait()
		run, job := x.read(id), queue.jobs[0]
		if run.Status != models.RunStatusPending || job.RunID != id || !slices.Equal(job.RequiredCapabilities, []string{"gpu"}) || job.Params["day"] != "monday" || queue.Len() != 1 {
			t.Fatalf("the run is %s and the job %+v", run.Status, job)
		}
		if attempt, err := s.(store.ExecutionAttemptStore).GetExecutionAttempt(id, "", "", 0); err != nil || attempt.Status != models.AttemptStatusQueued {
			t.Errorf("a server that stops now cannot send it again: %+v, %v", attempt, err)
		}
		if ended, err := x.e.ExecuteQueuedRun(id, x.id, job.Params); err != nil || ended.Status != models.RunStatusSuccess {
			t.Errorf("the worker ended it as %+v, %v", ended, err)
		}
	})
}

// A run that never started says nothing about how the pipeline did last.
func TestASkippedOrWaitingRunIsNotTheLastRun(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		for _, overlap := range []string{models.OverlapSkip, models.OverlapWait} {
			x := newTurns(t, s, overlap)
			now := time.Now().UTC()
			done := &models.Run{ID: common.NewID(), PipelineID: x.id, Status: models.RunStatusSuccess, StartedAt: &now, FinishedAt: &now}
			later := now.Add(time.Second)
			status := models.RunStatusWaiting
			held := &models.Run{ID: common.NewID(), PipelineID: x.id, Status: status, BlockedByRunID: done.ID}
			if overlap == models.OverlapSkip {
				held.Status, held.StartedAt, held.FinishedAt = models.RunStatusBlocked, &later, &later
			}
			for _, r := range []*models.Run{done, held} {
				if err := s.CreateRun(r); err != nil {
					t.Fatal(err)
				}
			}
			if ok, _, reason := CheckDependencies(s, &models.Pipeline{DependencyRules: []models.DependencyRule{{PipelineID: x.id}}}, later); !ok {
				t.Errorf("%s: a pipeline that depends on it is blocked: %s", overlap, reason)
			}
			met, err := waitConditionMet(t.Context(), s, &models.Run{PipelineID: x.id}, waitCondition{Type: "pipeline", PipelineID: x.id})
			if err != nil || !met {
				t.Errorf("%s: a wait for the pipeline is met: %v, %v", overlap, met, err)
			}
			if recent, err := s.ListRecentRunsByPipelineIDs([]string{x.id}, 5); err != nil || len(recent[x.id]) != 2 {
				t.Errorf("%s: the history has %d runs, %v", overlap, len(recent[x.id]), err)
			}
		}
	})
}

// A pipeline that calls itself would otherwise wait for itself.
func TestARunIsNotHeldUpByTheRunThatCallsIt(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		x := newTurns(t, s, models.OverlapWait)
		first := x.start(RunOptions{})
		id, err := x.e.RunPipelineAsyncOpts(x.id, RunOptions{ParentRunID: first.ID, ParentNodeID: "n"})
		if err != nil {
			t.Fatal(err)
		}
		if run := x.read(id); run.BlockedByRunID != "" {
			t.Errorf("it stands behind the run that waits for it: %+v", run)
		}
	})
}

func TestABackfillWaitsForItsOwnRuns(t *testing.T) {
	old := waitWatchInterval
	waitWatchInterval = 10 * time.Millisecond
	t.Cleanup(func() { waitWatchInterval = old })
	onEachStore(t, func(t *testing.T, s store.Store) {
		x := newTurns(t, s, models.OverlapSkip)
		x.start(RunOptions{})
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if _, err := x.e.Backfill(x.id, BackfillRequest{Start: start, End: start.Add(3 * time.Hour), Force: true}); err != nil {
			t.Fatal(err)
		}
		soon(t, "the first slice waits", func() bool { return len(x.runs()) == 2 })
		time.Sleep(50 * time.Millisecond)
		if n := len(x.runs()); n != 2 {
			t.Errorf("%d runs while the first slice waits, want 2", n)
		}
		openGate(t, x.gate)
		x.goOn(func() bool {
			runs := x.runs()
			return len(runs) == 4 && x.ended(runs[0].ID, runs[1].ID, runs[2].ID, runs[3].ID)()
		})
		for _, r := range x.runs() {
			if r.Status != models.RunStatusSuccess {
				t.Errorf("run %s is %s", r.ID, r.Status)
			}
		}
	})
}

// A run that has yet to start will read what has just been written.
func TestAnInputTriggerCountsOnAWaitingRun(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		x := newTurns(t, s, models.OverlapWait)
		x.start(RunOptions{})
		x.e.runInputWatcher(x.id, common.NewID())
		if n := len(x.runs()); n != 2 {
			t.Fatalf("%d runs, want the one at work and one that waits", n)
		}
		x.e.runInputWatcher(x.id, common.NewID())
		if n := len(x.runs()); n != 2 {
			t.Errorf("%d runs: one more was put in line", n)
		}
	})
}

// The tick of a skipped run was not missed.
func TestASkippedTickIsNotCaughtUp(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		x := newTurns(t, s, models.OverlapSkip)
		openGate(t, x.gate)
		now := time.Now().UTC()
		before := now.Add(-3 * time.Hour)
		done := &models.Run{ID: common.NewID(), PipelineID: x.id, Status: models.RunStatusSuccess, StartedAt: &before, FinishedAt: &now}
		skipped := &models.Run{ID: common.NewID(), PipelineID: x.id, Status: models.RunStatusBlocked, StartedAt: &now, FinishedAt: &now, BlockedByRunID: done.ID}
		for _, r := range []*models.Run{done, skipped} {
			if err := s.CreateRun(r); err != nil {
				t.Fatal(err)
			}
		}
		x.sched.catchUpMissedRuns([]store.PipelineOutline{{ID: x.id, Enabled: true, Schedule: "0 * * * *"}})
		time.Sleep(200 * time.Millisecond)
		if n := len(x.runs()); n != 2 {
			t.Errorf("%d runs: a tick was run again", n)
		}
	})
}

// A run that is under way counts, also with a later ID and while it waits at a
// step: only runs that wait for their own turn stand further back.
func TestARunThatWaitsAtAStepIsStillGoing(t *testing.T) {
	onEachStore(t, func(t *testing.T, s store.Store) {
		x := newTurns(t, s, models.OverlapWait)
		first, next, later := common.NewID(), common.NewID(), common.NewID()
		for _, r := range []*models.Run{
			{ID: first, PipelineID: x.id, Status: models.RunStatusWaiting, BlockedByRunID: "gone"},
			{ID: next, PipelineID: x.id, Status: models.RunStatusWaiting, BlockedByRunID: first},
			{ID: later, PipelineID: x.id, Status: models.RunStatusWaiting},
		} {
			if err := s.CreateRun(r); err != nil {
				t.Fatal(err)
			}
		}
		turns := s.(store.RunTurnStore)
		if ahead, err := turns.RunAhead(x.id, first); err != nil || ahead != later {
			t.Errorf("the first in line stands behind %q (%v), want the run that waits at a step", ahead, err)
		}
		if err := x.e.CancelRun(later); err != nil {
			t.Fatal(err)
		}
		if ahead, err := turns.RunAhead(x.id, first); err != nil || ahead != "" {
			t.Errorf("it stands behind %q (%v) when that one has ended", ahead, err)
		}
	})
}
