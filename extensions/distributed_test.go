package extensions

import (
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
