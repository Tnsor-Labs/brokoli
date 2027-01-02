package cmd

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/drivers"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// scriptedQueue gives its jobs in order and then nothing until it is closed.
type scriptedQueue struct {
	settleQueue
	jobs   chan extensions.RunJob
	errs   chan error
	closed chan struct{}
}

func newScriptedQueue(jobs ...extensions.RunJob) *scriptedQueue {
	q := &scriptedQueue{jobs: make(chan extensions.RunJob, len(jobs)), errs: make(chan error, 1), closed: make(chan struct{})}
	for _, j := range jobs {
		q.jobs <- j
	}
	return q
}

func (q *scriptedQueue) Dequeue() (extensions.RunJob, error) {
	select {
	case err := <-q.errs:
		return extensions.RunJob{}, err
	default:
	}
	select {
	case j := <-q.jobs:
		return j, nil
	case <-q.closed:
		return extensions.RunJob{}, extensions.ErrQueueClosed
	}
}

func (q *scriptedQueue) settled() (acked, failed []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.acked), slices.Clone(q.failed)
}

func testWorker(t *testing.T, q extensions.JobQueue, handlers map[string]extensions.JobHandler) *worker {
	t.Helper()
	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.NewEngine(st)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = eng.Close(ctx)
		st.Close()
	})
	return &worker{eng: eng, queue: q, handlers: handlers, native: newNativeCapabilities(), slots: make(chan struct{}, 2)}
}

func TestWorkerDecidesWhatToDoWithAJob(t *testing.T) {
	handled := func(context.Context, extensions.RunJob) error { return nil }
	order := &extensions.InstanceWorkOrder{}
	for name, c := range map[string]struct {
		job     extensions.RunJob
		work    bool
		settled string // "", "ack" or "fail"
	}{
		"nothing to do":                 {job: extensions.RunJob{}},
		"a job without a target":        {job: extensions.RunJob{ID: "j"}, settled: "ack"},
		"a run":                         {job: extensions.RunJob{ID: "r", RunID: "r", PipelineID: "p"}, work: true},
		"a resumed run":                 {job: extensions.RunJob{ID: "r", RunID: "r", PipelineID: "p", Kind: engine.ResumedRunJob}, work: true},
		"a run under another ID":        {job: extensions.RunJob{ID: "j", RunID: "r", PipelineID: "p"}, settled: "ack"},
		"a run without an ID":           {job: extensions.RunJob{RunID: "r", PipelineID: "p"}},
		"a kind with a handler":         {job: extensions.RunJob{ID: "j", Kind: "sync"}, work: true},
		"a kind without one":            {job: extensions.RunJob{ID: "j", Kind: "other"}, settled: "fail"},
		"an instance":                   {job: extensions.RunJob{ID: "j", RunID: "r", NodeID: "n", InstanceKey: "k", WorkOrder: order}, work: true},
		"an instance without a key":     {job: extensions.RunJob{ID: "j", RunID: "r", NodeID: "n", WorkOrder: order}, settled: "ack"},
		"a driver this worker has not":  {job: extensions.RunJob{ID: "r", RunID: "r", PipelineID: "p", RequiredCapabilities: []string{drivers.NativeADBCCapability + ":none"}}, settled: "fail"},
		"a kind that needs that driver": {job: extensions.RunJob{ID: "j", Kind: "sync", RequiredCapabilities: []string{drivers.NativeADBCCapability + ":none"}}, settled: "fail"},
	} {
		t.Run(name, func(t *testing.T) {
			q := newScriptedQueue()
			w := testWorker(t, q, map[string]extensions.JobHandler{"sync": handled})
			work, pause := w.plan(c.job)
			if (work != nil) != c.work {
				t.Errorf("work = %v, want %v", work != nil, c.work)
			}
			acked, failed := q.settled()
			if (len(acked) == 1) != (c.settled == "ack") || (len(failed) == 1) != (c.settled == "fail") {
				t.Errorf("acked %v, failed %v, want %q", acked, failed, c.settled)
			}
			// A job that went back is not asked for again at once.
			if (pause > 0) != (c.settled == "fail") {
				t.Errorf("pause = %s for a job settled as %q", pause, c.settled)
			}
		})
	}
}

// Told to stop, the worker takes no new job and lets the one at work finish.
func TestWorkerFinishesItsJobsWhenItStops(t *testing.T) {
	started, finish := make(chan struct{}), make(chan struct{})
	q := newScriptedQueue(extensions.RunJob{ID: "j", Kind: "slow"})
	w := testWorker(t, q, map[string]extensions.JobHandler{"slow": func(ctx context.Context, _ extensions.RunJob) error {
		close(started)
		<-finish
		return ctx.Err()
	}})
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); w.run(ctx) }()
	<-started
	stop()
	select {
	case <-done:
		t.Fatal("the worker stopped with a job in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(finish)
	<-done
	if acked, failed := q.settled(); !slices.Equal(acked, []string{"j"}) || len(failed) != 0 {
		t.Fatalf("acked %v, failed %v: the job was not finished", acked, failed)
	}
	if len(w.slots) != cap(w.slots) { // drain holds them all
		t.Fatalf("%d of %d slots taken after the drain", len(w.slots), cap(w.slots))
	}
}

// A queue that answers with an error is asked again, and one that is closed ends
// the worker without a slot left taken.
func TestWorkerGoesOnAfterAQueueError(t *testing.T) {
	var ran sync.WaitGroup
	ran.Add(1)
	q := newScriptedQueue(extensions.RunJob{ID: "j", Kind: "quick"})
	q.errs <- errors.New("connection reset")
	w := testWorker(t, q, map[string]extensions.JobHandler{"quick": func(context.Context, extensions.RunJob) error { ran.Done(); return nil }})
	done := make(chan struct{})
	go func() { defer close(done); w.run(t.Context()) }()
	ran.Wait()
	close(q.closed)
	<-done
	for deadline := time.Now().Add(5 * time.Second); len(w.slots) > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d slots still taken", len(w.slots))
		}
	}
}

// slowRenewer takes a moment to renew, and notes a renewal that ends after the
// job was settled.
type slowRenewer struct {
	settleQueue
	late bool
}

func (q *slowRenewer) RenewClaim(string) error {
	time.Sleep(time.Second)
	q.mu.Lock()
	defer q.mu.Unlock()
	q.renewed++
	q.late = q.late || len(q.acked)+len(q.failed) > 0
	return nil
}

func TestAClaimIsNotRenewedOnceItsJobIsSettled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := &slowRenewer{}
		stop := keepClaim(t.Context(), q, "j")
		time.Sleep(jobClaimRenewInterval + time.Millisecond) // a renewal is under way
		stop()
		_ = q.Ack("j")
		time.Sleep(3 * jobClaimRenewInterval)
		if q.renewed != 1 || q.late {
			t.Fatalf("renewed %d times, late = %v", q.renewed, q.late)
		}
	})
}
