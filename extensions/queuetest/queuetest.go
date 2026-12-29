// Package queuetest tests what every extensions.JobQueue promises, for one in
// memory as for one that several processes share.
package queuetest

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/pkg/taskruntime"
)

// Run tests the queues that open returns, each new and empty. tenantLimit is how
// many claimed jobs one tenant can have, or 0 for any number. Run closes them.
func Run(t *testing.T, open func(t *testing.T, tenantLimit int) extensions.JobQueue) {
	for name, test := range map[string]struct {
		limit int
		run   func(q queue)
	}{
		"a job arrives whole":                          {0, arrivesWhole},
		"the jobs of a tenant keep their order":        {0, keepsOrder},
		"tenants take turns":                           {0, takesTurns},
		"an idle tenant has saved up no turns":         {0, savesNothing},
		"a job that waited long sets nothing back":     {0, keepsClock},
		"a retried job goes behind those of its own":   {0, retriedGoesLast},
		"a tenant at its limit is passed over":         {2, passesOver},
		"a settled job makes a place":                  {1, makesPlace},
		"the organization stands for no tenant":        {1, organizationStands},
		"a job goes only to a worker that can do it":   {0, goesToAbleWorker},
		"a task goes to a worker with its runtime":     {0, goesToItsRuntime},
		"a worker may become able while it waits":      {0, becomesAble},
		"the same job is there once":                   {0, isThereOnce},
		"only a claimed job is settled, and only once": {0, settlesOnce},
		"every job is claimed by one worker":           {3, claimedByOne},
		"a closed queue gives out no more":             {0, closes},
	} {
		t.Run(name, func(t *testing.T) {
			q := queue{t, open(t, test.limit)}
			t.Cleanup(func() { _ = q.Close() })
			test.run(q)
		})
	}
}

type queue struct {
	t *testing.T
	extensions.JobQueue
}

// patience is how long a job that is due may take to come. Only a test that
// fails waits for it.
const patience = 20 * time.Second

// add enqueues a job for each id. Its first letter is its tenant.
func (q queue) add(ids ...string) {
	q.t.Helper()
	for _, id := range ids {
		q.enqueue(extensions.RunJob{ID: id, OrgID: "org", Tenant: id[:1]})
	}
}

func (q queue) enqueue(job extensions.RunJob) {
	q.t.Helper()
	if err := q.Enqueue(job); err != nil {
		q.t.Fatalf("enqueue %s: %v", job.ID, err)
	}
}

type claimed struct {
	job extensions.RunJob
	err error
}

// next claims a job as a worker does: a queue may also return none after a
// while, and is asked again then.
func next(claim func() (extensions.RunJob, error)) claimed {
	for {
		if job, err := claim(); err != nil || job.ID != "" {
			return claimed{job, err}
		}
	}
}

// claim asks for a job in the background, as a worker with capabilities if there
// are some.
func (q queue) claim(capabilities ...string) <-chan claimed {
	got := make(chan claimed, 1)
	able, ok := q.JobQueue.(extensions.CapabilityJobQueue)
	if len(capabilities) > 0 && !ok {
		q.t.Skip("the queue does not look at capabilities")
	}
	go func() {
		if len(capabilities) == 0 {
			got <- next(q.Dequeue)
			return
		}
		got <- next(func() (extensions.RunJob, error) {
			return able.DequeueForCapabilities(func() []string { return capabilities })
		})
	}()
	return got
}

func (q queue) wait(got <-chan claimed) extensions.RunJob {
	q.t.Helper()
	select {
	case c := <-got:
		if c.err != nil {
			q.t.Fatalf("claim: %v", c.err)
		}
		return c.job
	case <-time.After(patience):
		q.t.Fatal("no job came")
	}
	panic("unreachable")
}

// claims checks which jobs come next, in order.
func (q queue) claims(want string) {
	q.t.Helper()
	var got []string
	for range strings.FieldsSeq(want) {
		got = append(got, q.wait(q.claim()).ID)
	}
	if s := strings.Join(got, " "); s != want {
		q.t.Fatalf("claimed %s, want %s", s, want)
	}
}

// nothing checks that a claim still waits.
func (q queue) nothing(got <-chan claimed) {
	q.t.Helper()
	select {
	case c := <-got:
		q.t.Fatalf("claimed %q, %v, want nothing", c.job.ID, c.err)
	case <-time.After(300 * time.Millisecond):
	}
}

func (q queue) check(what string, err error) {
	q.t.Helper()
	if err != nil {
		q.t.Fatalf("%s: %v", what, err)
	}
}

func arrivesWhole(q queue) {
	sent := extensions.RunJob{
		ID: "j", Kind: "kind", PipelineID: "p", RunID: "r", OrgID: "o", Tenant: "w", Params: map[string]string{"day": "monday"},
		NodeID: "n", InstanceKey: "key:1", Attempt: 2, IdempotencyKey: "r:n", FencingGeneration: 3, EnqueuedAt: time.Now().UTC().Truncate(time.Millisecond),
		WorkOrder: &extensions.InstanceWorkOrder{NodeType: "code", Script: "x = 1", ItemColumns: []string{"id"}, ItemRow: map[string]any{"id": int64(1<<53 + 1)}},
	}
	q.enqueue(sent)
	if q.Len() != 1 {
		q.t.Errorf("%d wait", q.Len())
	}
	got := q.wait(q.claim())
	got.DeliveryCount = 0 // the queue's own
	order := got.WorkOrder
	if order == nil {
		q.t.Fatal("the work order is missing")
	}
	if fmt.Sprintf("%+v", *order) != fmt.Sprintf("%+v", *sent.WorkOrder) {
		q.t.Errorf("work order %+v, want %+v", *order, *sent.WorkOrder)
	}
	got.WorkOrder, sent.WorkOrder = nil, nil
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", sent) {
		q.t.Errorf("got  %+v\nwant %+v", got, sent)
	}
}

func keepsOrder(q queue) {
	q.add("a1", "a2", "a3", "a4")
	q.claims("a1 a2 a3 a4")
}

func takesTurns(q queue) {
	q.add("a1", "a2", "a3", "a4", "b1", "b2", "c1")
	q.claims("a1 b1 c1 a2 b2 a3 a4")
}

func savesNothing(q queue) {
	q.add("a1", "a2", "a3", "a4", "a5")
	q.claims("a1 a2 a3")
	q.add("b1", "b2", "b3")
	q.claims("a4 b1 a5 b2 b3")
}

func keepsClock(q queue) {
	q.enqueue(extensions.RunJob{ID: "a1", Tenant: "a", RequiredCapabilities: []string{"gpu"}})
	q.enqueue(extensions.RunJob{ID: "d1", Tenant: "d", RequiredCapabilities: []string{"none has it"}}) // the queue is never empty
	q.add("b1", "b2", "b3")
	for _, want := range []string{"b1", "b2", "b3"} {
		if job := q.wait(q.claim("cpu")); job.ID != want {
			q.t.Fatalf("claimed %s, want %s", job.ID, want)
		}
	}
	if job := q.wait(q.claim("gpu")); job.ID != "a1" {
		q.t.Fatalf("claimed %s, want a1", job.ID)
	}
	q.add("b4", "c1", "c2")
	for _, want := range []string{"b4", "c1", "c2"} {
		if job := q.wait(q.claim("cpu")); job.ID != want {
			q.t.Fatalf("claimed %s, want %s", job.ID, want)
		}
	}
}

func retriedGoesLast(q queue) {
	q.add("a1", "a2", "a3")
	q.claims("a1")
	q.check("fail", q.Fail("a1", errors.New("refused")))
	q.claims("a2 a3 a1")
}

func passesOver(q queue) {
	q.add("a1", "a2", "a3", "b1", "b2")
	q.claims("a1 b1 a2 b2")
	waits := q.claim()
	q.nothing(waits)
	q.add("c1")
	if job := q.wait(waits); job.ID != "c1" {
		q.t.Errorf("claimed %s, want c1", job.ID)
	}
}

func makesPlace(q queue) {
	q.add("a1", "a2")
	q.claims("a1")
	waits := q.claim()
	q.nothing(waits)
	q.check("ack", q.Ack("a1"))
	if job := q.wait(waits); job.ID != "a2" {
		q.t.Errorf("claimed %s, want a2", job.ID)
	}
	waits = q.claim()
	q.nothing(waits)
	q.check("fail", q.Fail("a2", nil))
	if job := q.wait(waits); job.ID != "a2" {
		q.t.Errorf("claimed %s, want a2 again", job.ID)
	}
}

func organizationStands(q queue) {
	q.enqueue(extensions.RunJob{ID: "1", OrgID: "a"})
	q.enqueue(extensions.RunJob{ID: "2", OrgID: "a"})
	q.enqueue(extensions.RunJob{ID: "3", OrgID: "b"})
	q.claims("1 3")
	q.nothing(q.claim())
}

func goesToAbleWorker(q queue) {
	q.enqueue(extensions.RunJob{ID: "a1", Tenant: "a", RequiredCapabilities: []string{"gpu", "big"}})
	q.enqueue(extensions.RunJob{ID: "a2", Tenant: "a", RequiredCapabilities: []string{"cpu"}})
	q.enqueue(extensions.RunJob{ID: "a3", Tenant: "a"})
	cpu := q.claim("cpu", "gpu")
	if job := q.wait(cpu); job.ID != "a2" {
		q.t.Fatalf("claimed %s, want a2", job.ID)
	}
	if job := q.wait(q.claim("cpu", "gpu")); job.ID != "a3" {
		q.t.Fatalf("claimed %s, want a3", job.ID)
	}
	q.nothing(q.claim("cpu", "gpu"))
	if job := q.wait(q.claim("gpu", "big")); job.ID != "a1" {
		q.t.Fatalf("claimed %s, want a1", job.ID)
	}
}

func goesToItsRuntime(q queue) {
	choice := taskruntime.Required(&taskbundlev2.Manifest{Payloads: []taskbundlev2.Payload{
		{Runtime: "jvm", Requires: ">=21"}, {Runtime: "node", OS: "linux", Arch: "arm64"},
	}})
	q.enqueue(extensions.RunJob{ID: "a1", Tenant: "a", RequiredCapabilities: choice})
	q.enqueue(extensions.RunJob{ID: "a2", Tenant: "a", RequiredCapabilities: choice})
	q.nothing(q.claim(taskruntime.Offered("linux", "amd64", map[string]string{"node": "v24.1.0", "jvm": "17.0.2"})...))
	for _, able := range [][]string{
		taskruntime.Offered("linux", "arm64", map[string]string{"node": "v24.1.0"}),
		taskruntime.Offered("linux", "amd64", map[string]string{"jvm": "21.0.2"}),
	} {
		q.wait(q.claim(able...))
	}
}

func becomesAble(q queue) {
	able, ok := q.JobQueue.(extensions.CapabilityJobQueue)
	if !ok {
		q.t.Skip("the queue does not look at capabilities")
	}
	var mu sync.Mutex
	has := []string{"cpu"}
	got := make(chan claimed, 1)
	go func() {
		got <- next(func() (extensions.RunJob, error) {
			return able.DequeueForCapabilities(func() []string {
				mu.Lock()
				defer mu.Unlock()
				return has
			})
		})
	}()
	q.enqueue(extensions.RunJob{ID: "1", RequiredCapabilities: []string{"gpu"}})
	q.nothing(got)
	mu.Lock()
	has = append(has, "gpu")
	mu.Unlock()
	q.enqueue(extensions.RunJob{ID: "2", RequiredCapabilities: []string{"none has it"}}) // it looks again
	if job := q.wait(got); job.ID != "1" {
		q.t.Errorf("claimed %s", job.ID)
	}
}

func isThereOnce(q queue) {
	if err := q.Enqueue(extensions.RunJob{}); err == nil {
		q.t.Error("a job without an ID was taken")
	}
	job := extensions.RunJob{ID: "a1", PipelineID: "p"}
	q.enqueue(job)
	q.enqueue(job)
	if err := q.Enqueue(extensions.RunJob{ID: "a1", PipelineID: "other"}); !errors.Is(err, extensions.ErrJobConflict) {
		q.t.Errorf("another job with its ID: %v", err)
	}
	if q.Len() != 1 {
		q.t.Errorf("%d wait", q.Len())
	}
	q.claims("a1")
	q.enqueue(job)
	q.check("ack", q.Ack("a1"))
	q.enqueue(job)
	q.nothing(q.claim())
}

func settlesOnce(q queue) {
	q.add("a1", "a2", "a3")
	q.claims("a1 a2")
	q.check("ack", q.Ack("a2"))
	for id, settle := range map[string]func() error{
		"settled": func() error { return q.Ack("a2") },
		"waiting": func() error { return q.Ack("a3") },
		"unknown": func() error { return q.Fail("a4", nil) },
	} {
		if err := settle(); !errors.Is(err, extensions.ErrJobNotClaimed) {
			q.t.Errorf("a job that is %s: %v", id, err)
		}
	}
	q.check("fail", q.Fail("a1", nil))
	q.claims("a3 a1")
}

func claimedByOne(q queue) {
	const jobs, workers = 60, 8
	for i := range jobs {
		q.enqueue(extensions.RunJob{ID: fmt.Sprint(i), Tenant: fmt.Sprint(i % 4)})
	}
	var mu sync.Mutex
	times, now := map[string]int{}, map[string]int{}
	var done, running sync.WaitGroup
	done.Add(jobs)
	for range workers {
		running.Go(func() {
			for {
				c := next(q.Dequeue)
				if c.err != nil {
					return
				}
				job := c.job
				mu.Lock()
				times[job.ID]++
				if now[job.Tenant]++; now[job.Tenant] > 3 {
					q.t.Errorf("tenant %s has %d", job.Tenant, now[job.Tenant])
				}
				mu.Unlock()
				time.Sleep(time.Millisecond)
				mu.Lock()
				now[job.Tenant]--
				mu.Unlock()
				if err := q.Ack(job.ID); err != nil {
					q.t.Errorf("ack %s: %v", job.ID, err)
				}
				done.Done()
			}
		})
	}
	done.Wait()
	q.check("close", q.Close())
	running.Wait()
	for id, n := range times {
		if n != 1 {
			q.t.Errorf("job %s was claimed %d times", id, n)
		}
	}
	if len(times) != jobs {
		q.t.Errorf("%d jobs were claimed, want %d", len(times), jobs)
	}
}

func closes(q queue) {
	waits := q.claim()
	q.nothing(waits)
	q.check("close", q.Close())
	select {
	case c := <-waits:
		if !errors.Is(c.err, extensions.ErrQueueClosed) {
			q.t.Errorf("a worker that waited got %q, %v", c.job.ID, c.err)
		}
	case <-time.After(patience):
		q.t.Error("a worker still waits")
	}
	if err := q.Enqueue(extensions.RunJob{ID: "late"}); !errors.Is(err, extensions.ErrQueueClosed) {
		q.t.Errorf("a job after the end: %v", err)
	}
}
