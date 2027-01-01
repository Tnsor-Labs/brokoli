package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// awayStore is a database that can be away.
type awayStore struct {
	*store.SQLiteStore
	away    atomic.Bool
	refused atomic.Int64
}

func (s *awayStore) answer() error {
	if s.away.Load() {
		s.refused.Add(1)
		return fmt.Errorf("begin transaction: %w", io.ErrUnexpectedEOF)
	}
	return nil
}

func (s *awayStore) WithTx(do func(*sql.Tx) error) error {
	if err := s.answer(); err != nil {
		return err
	}
	return s.SQLiteStore.WithTx(do)
}

func (s *awayStore) Ping(ctx context.Context) error {
	if err := s.answer(); err != nil {
		return err
	}
	return s.SQLiteStore.Ping(ctx)
}

func (s *awayStore) ListNonTerminalRuns(after string, limit int) ([]models.Run, bool, error) {
	if err := s.answer(); err != nil {
		return nil, false, err
	}
	return s.SQLiteStore.ListNonTerminalRuns(after, limit)
}

func (s *awayStore) ListRecentRunsByPipelineIDs(ids []string, limit int) (map[string][]models.Run, error) {
	if err := s.answer(); err != nil {
		return nil, err
	}
	return s.SQLiteStore.ListRecentRunsByPipelineIDs(ids, limit)
}

func (s *awayStore) GetRun(id string) (*models.Run, error) {
	if err := s.answer(); err != nil {
		return nil, err
	}
	return s.SQLiteStore.GetRun(id)
}

func (s *awayStore) RenewLease(runID, nodeID, key string, attempt int, by string, generation int64, lease time.Duration) (bool, error) {
	if err := s.answer(); err != nil {
		return false, err
	}
	return s.SQLiteStore.RenewLease(runID, nodeID, key, attempt, by, generation, lease)
}

func retryFast(t *testing.T) {
	retry, renew := storeRetryEvery, attemptRenewInterval
	storeRetryEvery, attemptRenewInterval = 5*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { storeRetryEvery, attemptRenewInterval = retry, renew })
}

// The database goes away while a step executes, and the step ends before it is
// back. Its work is done once and the run goes on.
func TestRunComesThroughADatabaseThatIsAway(t *testing.T) {
	retryFast(t)
	_, sqlite, _ := newQueuedRunTestEngine(t, &recordingJobQueue{})
	s := &awayStore{SQLiteStore: sqlite}
	eng := NewEngine(s)
	queue := &recordingJobQueue{}
	eng.JobQueue = queue

	dir := t.TempDir()
	began, goOn := filepath.Join(dir, "began"), filepath.Join(dir, "go-on")
	pipe := &models.Pipeline{ID: "away", Name: "away", Enabled: true,
		Nodes: []models.Node{
			{ID: "one", Type: models.NodeTypeCode, Name: "One", Config: map[string]any{"language": "python", "script": fmt.Sprintf(`
import os, time
open(%q, "a").write("x")
while not os.path.exists(%q):
    time.sleep(0.01)
output_data = {"columns": ["a"], "rows": [{"a": 1}]}`, began, goOn)}},
			{ID: "two", Type: models.NodeTypeCode, Name: "Two", Config: map[string]any{"language": "python", "script": `output_data = {"columns": columns, "rows": rows}`}},
		},
		Edges: []models.Edge{{From: "one", To: "two"}},
	}
	if err := s.CreatePipeline(pipe); err != nil {
		t.Fatal(err)
	}
	runID, err := eng.RunPipelineAsync(pipe.ID)
	if err != nil {
		t.Fatal(err)
	}

	// It is away when the worker asks for the run, too.
	s.away.Store(true)
	type result struct {
		run *models.Run
		err error
	}
	done := make(chan result, 1)
	go func() { run, err := eng.ExecuteQueuedRun(runID, pipe.ID, nil); done <- result{run, err} }()
	until(t, "the worker asks for its run", func() bool { return s.refused.Load() > 3 })
	s.away.Store(false)

	until(t, "the step began", func() bool { _, err := os.Stat(began); return err == nil })
	s.away.Store(true)
	refused := s.refused.Load()
	if err := os.WriteFile(goOn, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	until(t, "the end of the step cannot be stored", func() bool { return s.refused.Load() > refused+20 })
	s.away.Store(false)

	got := <-done
	if got.err != nil || got.run.Status != models.RunStatusSuccess {
		t.Fatalf("run = %+v, %v", got.run, got.err)
	}
	if text, err := os.ReadFile(began); err != nil || string(text) != "x" {
		t.Fatalf("the step ran %d times (%v), want once", len(text), err)
	}
}

func until(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("it did not happen that %s", what)
		}
	}
}

// Nobody can renew a claim while the database is away. The process that has it
// does so when it is back.
func TestRenewalGoesOnAfterTheDatabaseWasAway(t *testing.T) {
	retryFast(t)
	eng, sqlite, _ := newQueuedRunTestEngine(t, &recordingJobQueue{})
	s := &awayStore{SQLiteStore: sqlite}
	eng.store = s
	run, attempt := claimedAttempt(t, eng, sqlite)
	r := &Runner{store: s, run: run, instanceID: "worker", ctx: t.Context()}
	s.away.Store(true)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		r.renewAttemptLease(t.Context(), s, attempt.NodeID, "", attempt.Attempt, attempt.FencingGeneration)
	}()
	until(t, "renewals fail", func() bool { return s.refused.Load() > 3 })
	s.away.Store(false)
	until(t, "the claim is renewed", func() bool {
		a, err := sqlite.GetExecutionAttempt(run.ID, attempt.NodeID, "", attempt.Attempt)
		return err == nil && a.LeaseExpiresAt.After(time.Now())
	})
	// Somebody else has ended it: nothing is left to renew.
	if err := sqlite.FailAttempt(run.ID, attempt.NodeID, "", attempt.Attempt, attempt.FencingGeneration, "x"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("it renews a claim that it does not have")
	}
}

// claimedAttempt is a running step whose claim ran out a minute ago.
func claimedAttempt(t *testing.T, eng *Engine, s *store.SQLiteStore) (*models.Run, *models.ExecutionAttempt) {
	t.Helper()
	began := time.Now().Add(-time.Hour)
	run := &models.Run{ID: "run-1", PipelineID: "queued-pipeline", Status: models.RunStatusRunning, StartedAt: &began}
	if err := s.CreateRun(run); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvent(claimedEvent(run)); err != nil {
		t.Fatal(err)
	}
	attempt := &models.ExecutionAttempt{RunID: run.ID, NodeID: "one", Attempt: 1, IdempotencyKey: "k"}
	if err := s.WithTx(func(tx *sql.Tx) (err error) {
		var claimed bool
		if attempt.FencingGeneration, claimed, err = s.StartAttemptTx(tx, attempt, "worker", -time.Minute); err == nil && !claimed {
			err = fmt.Errorf("not claimed")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return run, attempt
}

// When the database was away, every claim has run out when it is back.
func TestRecoveryLooksTwiceBeforeItEndsARun(t *testing.T) {
	for name, alive := range map[string]bool{"its owner is gone": false, "its owner renews the claim": true} {
		t.Run(name, func(t *testing.T) {
			eng, s, _ := newQueuedRunTestEngine(t, &recordingJobQueue{})
			eng.RecoveryTransitionGracePeriod = 0
			run, attempt := claimedAttempt(t, eng, s)
			pass := func() *models.Run {
				t.Helper()
				if _, err := eng.RecoverNonTerminalRuns(); err != nil {
					t.Fatal(err)
				}
				got, err := s.GetRun(run.ID)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			for range 2 { // the second comes at once, which is no confirmation
				if got := pass(); got.Status != models.RunStatusRunning {
					t.Fatalf("after one look the run is %s", got.Status)
				}
			}
			if alive {
				if ok, err := s.RenewLease(run.ID, attempt.NodeID, "", attempt.Attempt, "worker", attempt.FencingGeneration, time.Minute); err != nil || !ok {
					t.Fatal(ok, err)
				}
				lookedBefore(eng, run.ID)
				if got := pass(); got.Status != models.RunStatusRunning {
					t.Fatalf("a run with an owner is %s", got.Status)
				}
				if _, still := eng.ownerless.since[run.ID]; still {
					t.Fatal("the run still counts as one without an owner")
				}
				return
			}
			lookedBefore(eng, run.ID)
			if got := pass(); got.Status == models.RunStatusRunning {
				t.Fatal("a run whose owner is gone goes on for ever")
			}
		})
	}
}

// The database goes away again between the two looks. The first says nothing
// about the claims that have run out since.
func TestRecoveryLooksTwiceAfterEachOutage(t *testing.T) {
	eng, sqlite, _ := newQueuedRunTestEngine(t, &recordingJobQueue{})
	eng.RecoveryTransitionGracePeriod = 0
	run, _ := claimedAttempt(t, eng, sqlite)
	s := &awayStore{SQLiteStore: sqlite}
	eng.store = s
	look := func() models.RunStatus {
		t.Helper()
		if _, err := eng.RecoverNonTerminalRuns(); err != nil && !s.away.Load() {
			t.Fatal(err)
		}
		got, err := sqlite.GetRun(run.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.Status
	}
	look()
	lookedBefore(eng, run.ID)
	s.away.Store(true)
	look()
	s.away.Store(false)
	if got := look(); got != models.RunStatusRunning {
		t.Fatalf("after the first look since the outage the run is %s", got)
	}
	lookedBefore(eng, run.ID)
	eng.forgetOwnerless(errors.New("another run has no pipeline")) // is no outage
	if got := look(); got == models.RunStatusRunning {
		t.Fatal("the second look since the outage does not end the run")
	}
}

// The time of a schedule comes while the database is away. Its run starts when
// it is back, for the interval of that time.
func TestScheduleWaitsForTheDatabase(t *testing.T) {
	retryFast(t)
	sqlite := newLeaderTestStore(t).(*store.SQLiteStore)
	s := &awayStore{SQLiteStore: sqlite}
	p := blockedPipeline("nightly")
	if err := s.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	sched := NewScheduler(drainEngineOnCleanup(t, NewEngine(s)), s, nil)
	if err := sched.Register(p.ID, p.Name, "0 2 * * *", ""); err != nil {
		t.Fatal(err)
	}
	runs := func() []models.Run {
		got, err := sqlite.ListRunsByPipeline(p.ID, 10)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	s.away.Store(true)
	fired := make(chan struct{})
	go func() { defer close(fired); fireScheduledJob(t, sched, p.ID) }()
	until(t, "the schedule asks for the database", func() bool { return s.refused.Load() > 5 })
	s.away.Store(false)
	<-fired
	if got := runs(); len(got) != 1 || got[0].DataIntervalEnd == nil || got[0].DataIntervalEnd.UTC().Hour() != 2 {
		t.Fatalf("runs after the database came back: %+v", got)
	}

	// The scheduler stops while one waits.
	s.away.Store(true)
	refused := s.refused.Load()
	stopped := make(chan struct{})
	go func() { defer close(stopped); fireScheduledJob(t, sched, p.ID) }()
	until(t, "it asks again", func() bool { return s.refused.Load() > refused+5 })
	sched.Stop()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("a schedule that waits for the database keeps the scheduler from stopping")
	}
	if got := runs(); len(got) != 1 {
		t.Fatalf("%d runs, want 1", len(got))
	}
}

// A schedule fires while nobody leads. Whoever leads next starts its run.
func TestNewLeaderStartsWhatWasMissed(t *testing.T) {
	s := &awayStore{SQLiteStore: newLeaderTestStore(t).(*store.SQLiteStore)}
	began := time.Now().UTC().Add(-3 * time.Hour)
	add := func(id string) {
		t.Helper()
		p := blockedPipeline(id)
		p.Schedule = "0 * * * *"
		if err := s.CreatePipeline(p); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateRun(&models.Run{ID: id + "-1", PipelineID: id, Status: models.RunStatusSuccess, StartedAt: &began, FinishedAt: &began}); err != nil {
			t.Fatal(err)
		}
	}
	runs := func(id string) int {
		t.Helper()
		got, err := s.ListRunsByPipeline(id, 10)
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	add("missed")
	leader := &fakeLeaderElector{}
	sched := NewScheduler(drainEngineOnCleanup(t, NewEngine(s)), s, leader)
	if err := sched.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sched.Stop)
	sched.syncSchedulesFromStore()
	time.Sleep(50 * time.Millisecond)
	if n := runs("missed"); n != 1 {
		t.Fatalf("one that does not lead started %d runs", n-1)
	}
	leader.leader, leader.generation = true, 7
	s.away.Store(true)
	sched.syncSchedulesFromStore() // cannot read what was missed
	s.away.Store(false)
	sched.syncSchedulesFromStore()
	until(t, "the new leader starts the run", func() bool { return runs("missed") == 2 })

	// Once: a pipeline that is enabled again later does not start at once.
	add("enabled later")
	sched.syncSchedulesFromStore()
	time.Sleep(50 * time.Millisecond)
	if n := runs("enabled later"); n != 1 {
		t.Fatalf("the schedule sync started %d runs", n-1)
	}
}
