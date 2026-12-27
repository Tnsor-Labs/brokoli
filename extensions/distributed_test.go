package extensions

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func TestInMemoryEventBus_PublishSubscribe(t *testing.T) {
	bus := newInMemoryEventBus()

	msgs, closer, err := bus.Subscribe("events:run")
	if err != nil {
		t.Fatal(err)
	}
	defer closer()

	payload := []byte(`{"type":"run.started"}`)
	if err := bus.Publish("events:run", payload); err != nil {
		t.Fatal(err)
	}

	select {
	case msg := <-msgs:
		if msg.Channel != "events:run" {
			t.Errorf("expected channel events:run, got %s", msg.Channel)
		}
		if string(msg.Data) != string(payload) {
			t.Errorf("expected payload %s, got %s", payload, msg.Data)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for message")
	}
}

func TestInMemoryEventBus_Pattern(t *testing.T) {
	bus := newInMemoryEventBus()

	msgs, closer, err := bus.Subscribe("events:*")
	if err != nil {
		t.Fatal(err)
	}
	defer closer()

	bus.Publish("events:run", []byte("run"))
	bus.Publish("events:org:123", []byte("org"))
	bus.Publish("other:stuff", []byte("nope"))

	received := 0
	timeout := time.After(500 * time.Millisecond)
loop:
	for {
		select {
		case <-msgs:
			received++
		case <-timeout:
			break loop
		}
	}

	if received != 2 {
		t.Errorf("expected 2 messages matching events:*, got %d", received)
	}
}

func TestInMemoryEventBus_ExactMatch(t *testing.T) {
	bus := newInMemoryEventBus()

	msgs, closer, err := bus.Subscribe("events:run")
	if err != nil {
		t.Fatal(err)
	}
	defer closer()

	bus.Publish("events:run:extra", []byte("no"))
	bus.Publish("events:run", []byte("yes"))

	select {
	case msg := <-msgs:
		if string(msg.Data) != "yes" {
			t.Errorf("expected exact match only, got %s", msg.Data)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out")
	}
}

func TestInMemoryEventBus_MultipleSubscribers(t *testing.T) {
	bus := newInMemoryEventBus()

	msgs1, closer1, _ := bus.Subscribe("events:*")
	defer closer1()
	msgs2, closer2, _ := bus.Subscribe("events:*")
	defer closer2()

	bus.Publish("events:test", []byte("hello"))

	for _, ch := range []<-chan EventMessage{msgs1, msgs2} {
		select {
		case msg := <-ch:
			if string(msg.Data) != "hello" {
				t.Errorf("unexpected data: %s", msg.Data)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out")
		}
	}
}

func TestInMemoryJobQueue_EnqueueDequeue(t *testing.T) {
	q := newInMemoryJobQueue()

	job := RunJob{
		ID:         "j1",
		PipelineID: "pipe1",
		RunID:      "run1",
		OrgID:      "org1",
		Priority:   0,
		EnqueuedAt: time.Now(),
	}

	if err := q.Enqueue(job); err != nil {
		t.Fatal(err)
	}

	if q.Len() != 1 {
		t.Errorf("expected len 1, got %d", q.Len())
	}

	got, err := q.Dequeue()
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "j1" {
		t.Errorf("expected job id j1, got %s", got.ID)
	}
	if got.PipelineID != "pipe1" {
		t.Errorf("expected pipeline_id pipe1, got %s", got.PipelineID)
	}
}

func TestInMemoryJobQueue_FIFO(t *testing.T) {
	q := newInMemoryJobQueue()

	for i := range 3 {
		q.Enqueue(RunJob{ID: string(rune('a' + i))})
	}

	for i := range 3 {
		got, _ := q.Dequeue()
		expected := string(rune('a' + i))
		if got.ID != expected {
			t.Errorf("expected %s, got %s", expected, got.ID)
		}
	}
}

func TestInMemoryJobQueue_TenantsTakeTurns(t *testing.T) {
	t.Setenv("BROKOLI_MAX_SLOTS_PER_TENANT", "2")
	q := newInMemoryJobQueue()
	for _, job := range []RunJob{
		{ID: "a1", OrgID: "a", Tenant: "a"}, {ID: "a2", OrgID: "a"}, {ID: "a3", Tenant: "a"}, {ID: "a4", Tenant: "a"},
		{ID: "b1", Tenant: "b"},
	} {
		if err := q.Enqueue(job); err != nil {
			t.Fatal(err)
		}
	}
	next := func(want string) {
		t.Helper()
		if job, err := q.Dequeue(); err != nil || job.ID != want {
			t.Fatalf("got %q, %v, want %s", job.ID, err, want)
		}
	}
	next("a1")
	next("b1")
	next("a2")

	// Now a has its two, and a worker waits until one of them is settled. One
	// that is to be retried goes to the end.
	if err := q.Fail("a1", nil); err != nil {
		t.Fatal(err)
	}
	next("a3")
	got := make(chan string)
	go func() { job, _ := q.Dequeue(); got <- job.ID }()
	select {
	case id := <-got:
		t.Fatalf("%s went over the limit", id)
	case <-time.After(50 * time.Millisecond):
	}
	if err := q.Ack("a2"); err != nil {
		t.Fatal(err)
	}
	if id := <-got; id != "a4" {
		t.Errorf("got %s, want a4", id)
	}
	if q.Len() != 1 {
		t.Errorf("%d wait, want a1", q.Len())
	}
}

func TestInMemoryJobQueue_DequeueForCapabilitiesLeavesIncompatibleJobsPending(t *testing.T) {
	q := newInMemoryJobQueue()
	if err := q.Enqueue(RunJob{ID: "gpu", RequiredCapabilities: []string{"gpu"}}); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(RunJob{ID: "cpu"}); err != nil {
		t.Fatal(err)
	}

	job, err := q.DequeueForCapabilities(func() []string { return []string{"cpu"} })
	if err != nil {
		t.Fatal(err)
	}
	if job.ID != "cpu" {
		t.Fatalf("dequeued %q, want compatible cpu job", job.ID)
	}
	if err := q.Ack(job.ID); err != nil {
		t.Fatal(err)
	}
	if q.Len() != 1 {
		t.Fatalf("pending jobs = %d, want incompatible job retained", q.Len())
	}

	job, err = q.DequeueForCapabilities(func() []string { return []string{"gpu"} })
	if err != nil {
		t.Fatal(err)
	}
	if job.ID != "gpu" {
		t.Fatalf("dequeued %q, want gpu", job.ID)
	}
}

// Two workers wait: one can run the job, one cannot. A single wake-up that
// reached only the wrong one would leave the job pending until some other
// enqueue happened along.
func TestInMemoryJobQueue_CapabilityWaitersAllWake(t *testing.T) {
	for i := range 50 {
		q := newInMemoryJobQueue()
		got := make(chan RunJob, 1)
		for _, have := range [][]string{{"cpu"}, {"gpu"}} {
			go func() {
				job, err := q.DequeueForCapabilities(func() []string { return have })
				if err == nil {
					got <- job
				}
			}()
		}
		time.Sleep(5 * time.Millisecond) // let both block
		if err := q.Enqueue(RunJob{ID: "gpu-job", RequiredCapabilities: []string{"gpu"}}); err != nil {
			t.Fatal(err)
		}
		select {
		case job := <-got:
			if job.ID != "gpu-job" {
				t.Fatalf("dequeued %q", job.ID)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d: the capable waiter never woke", i)
		}
		_ = q.Close()
	}
}

// A worker that gains a capability while it waits (a driver installed) is
// offered matching jobs without reconnecting.
func TestInMemoryJobQueue_CapabilitiesAreReadPerAttempt(t *testing.T) {
	q := newInMemoryJobQueue()
	var mu sync.Mutex
	have := []string{}
	got := make(chan RunJob, 1)
	go func() {
		job, err := q.DequeueForCapabilities(func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), have...)
		})
		if err == nil {
			got <- job
		}
	}()
	if err := q.Enqueue(RunJob{ID: "native", RequiredCapabilities: []string{"native-adbc:flightsql"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case job := <-got:
		t.Fatalf("dequeued %q before the capability existed", job.ID)
	case <-time.After(50 * time.Millisecond):
	}
	mu.Lock()
	have = []string{"native-adbc:flightsql"}
	mu.Unlock()
	if err := q.Enqueue(RunJob{ID: "other"}); err != nil { // any queue activity re-evaluates
		t.Fatal(err)
	}
	select {
	case job := <-got:
		if job.ID != "native" && job.ID != "other" {
			t.Fatalf("dequeued %q", job.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a waiter that gained the capability was never offered a job")
	}
}

func TestInMemoryJobQueue_IdempotentEnqueue(t *testing.T) {
	q := newInMemoryJobQueue()
	job := RunJob{ID: "same", PipelineID: "pipe", RunID: "run"}
	if err := q.Enqueue(RunJob{}); err == nil {
		t.Fatal("empty job ID was accepted")
	}

	if err := q.Enqueue(job); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(job); err != nil {
		t.Fatalf("duplicate enqueue: %v", err)
	}
	if got := q.Len(); got != 1 {
		t.Fatalf("queue length = %d, want 1", got)
	}
	if err := q.Enqueue(RunJob{ID: "same", PipelineID: "other"}); !errors.Is(err, ErrJobConflict) {
		t.Fatalf("conflicting enqueue error = %v, want ErrJobConflict", err)
	}
}

func TestInMemoryJobQueue_ExactSettlement(t *testing.T) {
	q := newInMemoryJobQueue()
	if err := q.Enqueue(RunJob{ID: "a"}); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(RunJob{ID: "b"}); err != nil {
		t.Fatal(err)
	}
	first, err := q.Dequeue()
	if err != nil {
		t.Fatal(err)
	}
	second, err := q.Dequeue()
	if err != nil {
		t.Fatal(err)
	}

	if err := q.Ack(first.ID); err != nil {
		t.Fatalf("ack first: %v", err)
	}
	if err := q.Ack(first.ID); !errors.Is(err, ErrJobNotClaimed) {
		t.Fatalf("second ack error = %v, want ErrJobNotClaimed", err)
	}
	if err := q.Fail(second.ID, errors.New("execution failed")); err != nil {
		t.Fatalf("fail second: %v", err)
	}
	if got := q.Len(); got != 1 {
		t.Fatalf("queue length after fail = %d, want 1", got)
	}
	retried, err := q.Dequeue()
	if err != nil || retried.ID != second.ID {
		t.Fatalf("retried job = %+v, %v; want %s", retried, err, second.ID)
	}
}

func TestInMemoryJobQueue_Close(t *testing.T) {
	q := newInMemoryJobQueue()

	// Enqueue a job, close, then dequeue should get it
	q.Enqueue(RunJob{ID: "last"})
	q.Close()

	// Enqueue after close should fail
	err := q.Enqueue(RunJob{ID: "nope"})
	if err != ErrQueueClosed {
		t.Errorf("expected ErrQueueClosed, got %v", err)
	}

	// Dequeue should get buffered job then ErrQueueClosed
	got, err := q.Dequeue()
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "last" {
		t.Errorf("expected last, got %s", got.ID)
	}

	_, err = q.Dequeue()
	if err != ErrQueueClosed {
		t.Errorf("expected ErrQueueClosed, got %v", err)
	}
}

func TestInMemoryJobQueue_Concurrent(t *testing.T) {
	q := newInMemoryJobQueue()
	n := 100

	// Concurrent enqueue
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			q.Enqueue(RunJob{ID: string(rune(i))})
		}(i)
	}
	wg.Wait()

	if q.Len() != n {
		t.Errorf("expected %d jobs, got %d", n, q.Len())
	}

	// Concurrent dequeue
	received := int32(0)
	var mu sync.Mutex
	for range n {
		wg.Go(func() {
			_, err := q.Dequeue()
			if err == nil {
				mu.Lock()
				received++
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	if received != int32(n) {
		t.Errorf("expected %d dequeued, got %d", n, received)
	}
}

func TestMatchPattern(t *testing.T) {
	tests := []struct {
		pattern, channel string
		want             bool
	}{
		{"events:run", "events:run", true},
		{"events:*", "events:run", true},
		{"events:*", "events:org:123", true},
		{"*", "anything", true},
		{"events:run", "events:run:extra", false},
		{"events:*", "other:stuff", false},
		{"exact", "other", false},
	}
	for _, tt := range tests {
		got := matchPattern(tt.pattern, tt.channel)
		if got != tt.want {
			t.Errorf("matchPattern(%q, %q) = %v, want %v", tt.pattern, tt.channel, got, tt.want)
		}
	}
}
