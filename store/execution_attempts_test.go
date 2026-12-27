package store

import (
	"database/sql"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
)

type attemptStore interface {
	Store
	ExecutionAttemptStore
	ExpansionInstanceStore
}

// seedRunForAttempts creates the pipeline + run rows execution_attempts'
// run_id foreign key requires, mirroring seedRunForEvents in
// run_events_test.go.
func seedRunForAttempts(t *testing.T, s attemptStore, pipelineID, runID string) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := s.CreatePipeline(&models.Pipeline{
		ID: pipelineID, Name: "Attempt Test Pipeline", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	t.Cleanup(func() { _ = s.DeletePipeline(pipelineID) })
	if err := s.CreateRun(&models.Run{ID: runID, PipelineID: pipelineID, Status: models.RunStatusRunning, StartedAt: &now}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
}

// createAttempt inserts a queued outbox/intent row via CreateExecutionAttemptTx
// (the only writer of a fresh row — ClaimAttempt only ever transitions an
// existing row), exactly the way Engine.RunPipelineAsync's dispatch outbox does.
func createAttempt(t *testing.T, s attemptStore, runID, nodeID string, attempt int) {
	t.Helper()
	err := s.WithTx(func(tx *sql.Tx) error {
		return s.CreateExecutionAttemptTx(tx, &models.ExecutionAttempt{
			RunID:          runID,
			NodeID:         nodeID,
			Attempt:        attempt,
			Status:         models.AttemptStatusQueued,
			IdempotencyKey: runID + ":" + nodeID,
		})
	})
	if err != nil {
		t.Fatalf("createAttempt(%s,%s,%d): %v", runID, nodeID, attempt, err)
	}
}

func TestCreateExecutionAttemptTxIsIdempotent(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s := st.(attemptStore)
		seedRunForAttempts(t, s, prefix+"pipe-outbox", prefix+"run-outbox")

		createAttempt(t, s, prefix+"run-outbox", "node-a", 0)
		// Re-creating the same (run_id, node_id, attempt) row must be a silent
		// no-op, not an error — duplicate outbox writes from a redelivered
		// dispatch must be safe.
		createAttempt(t, s, prefix+"run-outbox", "node-a", 0)

		got, err := s.GetExecutionAttempt(prefix+"run-outbox", "node-a", "", 0)
		if err != nil {
			t.Fatalf("GetExecutionAttempt: %v", err)
		}
		if got.Status != models.AttemptStatusQueued {
			t.Fatalf("status = %q, want queued", got.Status)
		}
		if got.FencingGeneration != 0 {
			t.Fatalf("fencing generation = %d, want 0 (never claimed)", got.FencingGeneration)
		}
	})
}

func TestClaimAttemptCASOnlyOneWinnerAmongConcurrentClaims(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s := st.(attemptStore)
		seedRunForAttempts(t, s, prefix+"pipe-claim", prefix+"run-claim")
		createAttempt(t, s, prefix+"run-claim", "node-a", 0)

		const workers = 8
		var wg sync.WaitGroup
		var mu sync.Mutex
		wins := 0
		generations := make(map[int64]int)

		for i := range workers {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				gen, ok, err := s.ClaimAttempt(prefix+"run-claim", "node-a", "", 0, fmt.Sprintf("worker-%d", worker), time.Minute)
				if err != nil {
					t.Errorf("ClaimAttempt(worker %d): %v", worker, err)
					return
				}
				if ok {
					mu.Lock()
					wins++
					generations[gen]++
					mu.Unlock()
				}
			}(i)
		}
		wg.Wait()

		if wins != 1 {
			t.Fatalf("concurrent claims won by %d workers, want exactly 1", wins)
		}
		if generations[1] != 1 {
			t.Fatalf("winning fencing generation = %v, want {1: 1}", generations)
		}

		got, err := s.GetExecutionAttempt(prefix+"run-claim", "node-a", "", 0)
		if err != nil {
			t.Fatalf("GetExecutionAttempt: %v", err)
		}
		if got.Status != models.AttemptStatusClaimed {
			t.Fatalf("status after claim = %q, want claimed", got.Status)
		}
		if got.ClaimedBy == "" {
			t.Fatal("claimed_by not recorded")
		}
		if got.FencingGeneration != 1 {
			t.Fatalf("fencing generation = %d, want 1", got.FencingGeneration)
		}
	})
}

func TestClaimAttemptRejectsAlreadyClaimedLiveLease(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s := st.(attemptStore)
		seedRunForAttempts(t, s, prefix+"pipe-live", prefix+"run-live")
		createAttempt(t, s, prefix+"run-live", "node-a", 0)

		gen1, ok, err := s.ClaimAttempt(prefix+"run-live", "node-a", "", 0, "worker-1", time.Hour)
		if err != nil || !ok {
			t.Fatalf("first claim: ok=%v err=%v", ok, err)
		}
		if gen1 != 1 {
			t.Fatalf("first claim generation = %d, want 1", gen1)
		}

		// A second worker attempting to claim the same, still-live-leased
		// attempt must lose (no-op, not an error).
		gen2, ok2, err := s.ClaimAttempt(prefix+"run-live", "node-a", "", 0, "worker-2", time.Hour)
		if err != nil {
			t.Fatalf("second claim: %v", err)
		}
		if ok2 {
			t.Fatalf("second claim succeeded against a live lease (generation %d), want rejected", gen2)
		}
	})
}

func TestClaimAttemptExpiredLeaseCanBeReclaimedWithHigherFencingGeneration(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s := st.(attemptStore)
		seedRunForAttempts(t, s, prefix+"pipe-expire", prefix+"run-expire")
		createAttempt(t, s, prefix+"run-expire", "node-a", 0)

		gen1, ok, err := s.ClaimAttempt(prefix+"run-expire", "node-a", "", 0, "worker-1", -time.Second) // already expired
		if err != nil || !ok {
			t.Fatalf("first claim: ok=%v err=%v", ok, err)
		}
		if gen1 != 1 {
			t.Fatalf("first claim generation = %d, want 1", gen1)
		}

		// worker-1's lease is already expired, so worker-2 must be able to
		// reclaim it, and the fencing generation must strictly increase so
		// worker-1 can detect its lease was reassigned if it wakes back up.
		gen2, ok2, err := s.ClaimAttempt(prefix+"run-expire", "node-a", "", 0, "worker-2", time.Hour)
		if err != nil {
			t.Fatalf("reclaim after expiry: %v", err)
		}
		if !ok2 {
			t.Fatal("reclaim after expiry was rejected, want accepted")
		}
		if gen2 <= gen1 {
			t.Fatalf("reclaim generation = %d, want > %d", gen2, gen1)
		}

		// worker-1, using its now-stale fencing generation, must fail to renew.
		renewed, err := s.RenewLease(prefix+"run-expire", "node-a", "", 0, "worker-1", gen1, time.Hour)
		if err != nil {
			t.Fatalf("RenewLease (stale worker-1): %v", err)
		}
		if renewed {
			t.Fatal("stale worker-1 renewed the lease worker-2 now holds")
		}

		// worker-2, using the correct (current) fencing generation, must renew.
		renewed2, err := s.RenewLease(prefix+"run-expire", "node-a", "", 0, "worker-2", gen2, time.Hour)
		if err != nil {
			t.Fatalf("RenewLease (worker-2): %v", err)
		}
		if !renewed2 {
			t.Fatal("worker-2 failed to renew its own lease")
		}
	})
}

func TestClaimAttemptCannotReclaimTerminalAttempt(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s := st.(attemptStore)
		seedRunForAttempts(t, s, prefix+"pipe-terminal", prefix+"run-terminal")
		createAttempt(t, s, prefix+"run-terminal", "node-a", 0)

		gen, ok, err := s.ClaimAttempt(prefix+"run-terminal", "node-a", "", 0, "worker-1", time.Hour)
		if err != nil || !ok {
			t.Fatalf("claim: ok=%v err=%v", ok, err)
		}
		if err := s.CompleteAttempt(prefix+"run-terminal", "node-a", "", 0, gen); err != nil {
			t.Fatalf("CompleteAttempt: %v", err)
		}

		// Duplicate delivery: re-claiming an already-completed attempt is a
		// documented no-op, never an error.
		_, ok2, err := s.ClaimAttempt(prefix+"run-terminal", "node-a", "", 0, "worker-2", time.Hour)
		if err != nil {
			t.Fatalf("reclaim of completed attempt: %v", err)
		}
		if ok2 {
			t.Fatal("reclaim of a completed attempt succeeded, want rejected")
		}
	})
}

func TestAckAttemptIsIdempotentAndFencingChecked(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s := st.(attemptStore)
		seedRunForAttempts(t, s, prefix+"pipe-ack", prefix+"run-ack")
		createAttempt(t, s, prefix+"run-ack", "node-a", 0)

		gen, ok, err := s.ClaimAttempt(prefix+"run-ack", "node-a", "", 0, "worker-1", time.Hour)
		if err != nil || !ok {
			t.Fatalf("claim: ok=%v err=%v", ok, err)
		}

		if err := s.AckAttempt(prefix+"run-ack", "node-a", "", 0, "worker-1", gen); err != nil {
			t.Fatalf("AckAttempt: %v", err)
		}
		got, err := s.GetExecutionAttempt(prefix+"run-ack", "node-a", "", 0)
		if err != nil {
			t.Fatalf("GetExecutionAttempt: %v", err)
		}
		if got.Status != models.AttemptStatusStarted {
			t.Fatalf("status after ack = %q, want started", got.Status)
		}

		// Re-acking with the same (still-current) fencing generation is a no-op.
		if err := s.AckAttempt(prefix+"run-ack", "node-a", "", 0, "worker-1", gen); err != nil {
			t.Fatalf("re-AckAttempt: %v", err)
		}

		// Acking with a stale fencing generation must error.
		if err := s.AckAttempt(prefix+"run-ack", "node-a", "", 0, "worker-1", gen+99); err == nil {
			t.Fatal("AckAttempt with wrong fencing generation succeeded, want error")
		}
	})
}

func TestCompleteAndFailAttemptAreIdempotentNoOpsOnDuplicateSettle(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s := st.(attemptStore)
		seedRunForAttempts(t, s, prefix+"pipe-settle", prefix+"run-settle")
		createAttempt(t, s, prefix+"run-settle", "node-a", 0)

		gen, ok, err := s.ClaimAttempt(prefix+"run-settle", "node-a", "", 0, "worker-1", time.Hour)
		if err != nil || !ok {
			t.Fatalf("claim: ok=%v err=%v", ok, err)
		}

		if err := s.CompleteAttempt(prefix+"run-settle", "node-a", "", 0, gen); err != nil {
			t.Fatalf("CompleteAttempt: %v", err)
		}
		// Duplicate delivery completing the same attempt again: documented no-op.
		if err := s.CompleteAttempt(prefix+"run-settle", "node-a", "", 0, gen); err != nil {
			t.Fatalf("duplicate CompleteAttempt: %v", err)
		}

		got, err := s.GetExecutionAttempt(prefix+"run-settle", "node-a", "", 0)
		if err != nil {
			t.Fatalf("GetExecutionAttempt: %v", err)
		}
		if got.Status != models.AttemptStatusCompleted {
			t.Fatalf("status = %q, want completed", got.Status)
		}

		// Failing an already-completed attempt is a genuine conflict, not a
		// silent duplicate settle of the same outcome — must error.
		if err := s.FailAttempt(prefix+"run-settle", "node-a", "", 0, gen, "late failure"); err == nil {
			t.Fatal("FailAttempt on an already-completed attempt succeeded, want error")
		}
	})
}

func TestFailAttemptRecordsError(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s := st.(attemptStore)
		seedRunForAttempts(t, s, prefix+"pipe-fail", prefix+"run-fail")
		createAttempt(t, s, prefix+"run-fail", "node-a", 0)

		gen, ok, err := s.ClaimAttempt(prefix+"run-fail", "node-a", "", 0, "worker-1", time.Hour)
		if err != nil || !ok {
			t.Fatalf("claim: ok=%v err=%v", ok, err)
		}
		if err := s.FailAttempt(prefix+"run-fail", "node-a", "", 0, gen, "boom"); err != nil {
			t.Fatalf("FailAttempt: %v", err)
		}
		got, err := s.GetExecutionAttempt(prefix+"run-fail", "node-a", "", 0)
		if err != nil {
			t.Fatalf("GetExecutionAttempt: %v", err)
		}
		if got.Status != models.AttemptStatusFailed || got.Error != "boom" {
			t.Fatalf("attempt = %+v, want status=failed error=boom", got)
		}

		// Duplicate delivery failing the same attempt again with the same
		// generation: documented no-op.
		if err := s.FailAttempt(prefix+"run-fail", "node-a", "", 0, gen, "boom again"); err != nil {
			t.Fatalf("duplicate FailAttempt: %v", err)
		}
	})
}

// An attempt can be taken from a holder whose lease has run out, unless it
// has ended: a finished node must not run a second time.
func TestAnEndedAttemptIsNeverClaimedAgain(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s, run := st.(attemptStore), prefix+"run-ended"
		seedRunForAttempts(t, s, prefix+"pipe-ended", run)
		for node, end := range map[string]func(generation int64) error{
			"completed": func(g int64) error { return s.CompleteAttempt(run, "completed", "", 0, g) },
			"failed":    func(g int64) error { return s.FailAttempt(run, "failed", "", 0, g, "no") },
		} {
			createAttempt(t, s, run, node, 0)
			generation, ok, err := s.ClaimAttempt(run, node, "", 0, "one", -time.Minute)
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			must(t, end(generation))
			if _, ok, err := s.ClaimAttempt(run, node, "", 0, "two", time.Hour); ok || err != nil {
				t.Errorf("%s: claimed again: %v, %v", node, ok, err)
			}
			if ok, err := s.RenewLease(run, node, "", 0, "one", generation, time.Hour); ok || err != nil {
				t.Errorf("%s: renewed after its end: %v, %v", node, ok, err)
			}
		}
	})
}

// What a process may do with an attempt ends when another one has claimed it.
func TestAProcessThatLostItsClaimCannotChangeTheAttempt(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s, run := st.(attemptStore), prefix+"run-lost"
		seedRunForAttempts(t, s, prefix+"pipe-lost", run)
		createAttempt(t, s, run, "n", 0)
		old, _, err := s.ClaimAttempt(run, "n", "", 0, "one", -time.Minute)
		must(t, err)
		current, ok, err := s.ClaimAttempt(run, "n", "", 0, "two", time.Hour)
		if err != nil || !ok || current != old+1 {
			t.Fatalf("generation %d after %d, %v, %v", current, old, ok, err)
		}

		for _, holder := range []struct {
			name       string
			generation int64
		}{{"one", old}, {"two", old}, {"one", current}} {
			if ok, err := s.RenewLease(run, "n", "", 0, holder.name, holder.generation, time.Hour); ok || err != nil {
				t.Errorf("%v renewed the lease: %v, %v", holder, ok, err)
			}
			if err := s.AckAttempt(run, "n", "", 0, holder.name, holder.generation); err == nil {
				t.Errorf("%v started the attempt", holder)
			}
		}
		if s.CompleteAttempt(run, "n", "", 0, old) == nil || s.FailAttempt(run, "n", "", 0, old, "late") == nil {
			t.Error("the old generation ended the attempt")
		}
		a, err := s.GetExecutionAttempt(run, "n", "", 0)
		if err != nil || a.Status != models.AttemptStatusClaimed || a.ClaimedBy != "two" || a.Error != "" {
			t.Errorf("the attempt is %+v, %v", a, err)
		}
		if ok, err := s.RenewLease(run, "n", "", 0, "two", current, time.Hour); !ok || err != nil {
			t.Errorf("its holder cannot renew the lease: %v, %v", ok, err)
		}
	})
}

// A run that begins again claims the attempts it had before, and nobody from
// before can end them.
func TestTheAttemptsOfARunThatBeginsAgain(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s, run, other := st.(attemptStore), prefix+"run-again", prefix+"run-other"
		seedRunForAttempts(t, s, prefix+"pipe-again", run)
		seedRunForAttempts(t, s, prefix+"pipe-other", other)
		before := map[string]int64{}
		for _, r := range []string{run, other} {
			for node, lease := range map[string]time.Duration{"": -time.Minute, "completed": -time.Minute, "failed": -time.Minute, "expired": -time.Minute, "held": time.Hour} {
				createAttempt(t, s, r, node, 0)
				generation, ok, err := s.ClaimAttempt(r, node, "", 0, "one", lease)
				if err != nil || !ok {
					t.Fatal(node, ok, err)
				}
				before[r+node] = generation
			}
			must(t, s.CompleteAttempt(r, "", "", 0, before[r]))
			must(t, s.CompleteAttempt(r, "completed", "", 0, before[r+"completed"]))
			must(t, s.FailAttempt(r, "failed", "", 0, before[r+"failed"], "no"))
		}

		must(t, s.ReopenAttempts(run))
		for _, node := range []string{"completed", "failed", "expired"} {
			if s.CompleteAttempt(run, node, "", 0, before[run+node]) == nil {
				t.Errorf("%s: its old holder ended it", node)
			}
			if a, err := s.GetExecutionAttempt(run, node, "", 0); err != nil || a.Error != "" || a.ClaimedBy != "" {
				t.Errorf("%s: still says %+v, %v", node, a, err)
			}
			if _, ok, err := s.ClaimAttempt(run, node, "", 0, "two", time.Hour); !ok || err != nil {
				t.Errorf("%s: not claimed again: %v, %v", node, ok, err)
			}
			if _, ok, err := s.ClaimAttempt(other, node, "", 0, "two", time.Hour); ok != (node == "expired") || err != nil {
				t.Errorf("%s of another run: claimed %v, %v", node, ok, err)
			}
		}
		if err := s.CompleteAttempt(run, "held", "", 0, before[run+"held"]); err != nil {
			t.Errorf("the attempt that was held lost its holder: %v", err)
		}
		// That of the run itself is the queue's.
		if a, err := s.GetExecutionAttempt(run, "", "", 0); err != nil || a.Status != models.AttemptStatusCompleted {
			t.Errorf("the attempt of the run is %+v, %v", a, err)
		}
	})
}

func TestTheAttemptsOfARunReadBackAsTheyWereStored(t *testing.T) {
	recentRunsStores(t, func(t *testing.T, st Store, prefix string) {
		s, run := st.(attemptStore), prefix+"run-list"
		seedRunForAttempts(t, s, prefix+"pipe-list", run)
		created := time.Date(2026, 3, 1, 21, 30, 0, 123456000, time.UTC)
		var want []models.ExecutionAttempt
		for _, k := range []attemptKey{{run, "a", "", 0}, {run, "a", "", 1}, {run, "a", "item", 0}, {run, "b", "", 0}} {
			want = append(want, models.ExecutionAttempt{RunID: run, NodeID: k.nodeID, InstanceKey: k.instanceKey, Attempt: k.attempt,
				Status: models.AttemptStatusClaimed, ClaimedBy: "gone", FencingGeneration: 4, IdempotencyKey: "key", Error: "before", CreatedAt: created})
		}
		must(t, s.WithTx(func(tx *sql.Tx) error {
			for i := len(want) - 1; i >= 0; i-- {
				if err := s.CreateExecutionAttemptTx(tx, &want[i]); err != nil {
					return err
				}
			}
			return nil
		}))
		got, err := s.ListExecutionAttemptsByRun(run)
		must(t, err)
		for i := range got {
			if got[i].UpdatedAt.Before(created.AddDate(0, 0, 1)) || got[i].UpdatedAt.Location() != time.UTC {
				t.Errorf("changed at %v", got[i].UpdatedAt)
			}
			got[i].UpdatedAt = want[i].UpdatedAt
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got  %+v\nwant %+v", got, want)
		}

		// A claim without a lease has no holder that could still be alive.
		if generation, ok, err := s.ClaimAttempt(run, "b", "", 0, "next", time.Hour); !ok || generation != 5 || err != nil {
			t.Errorf("the attempt without a lease: %d, %v, %v", generation, ok, err)
		}
	})
}
