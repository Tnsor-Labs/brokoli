package cmd

import (
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
)

// sharedQueue implements extensions.JobQueue (methods promoted from the nil
// embedded interface; never called here) and does NOT mark itself
// process-local, so it stands in for the enterprise shared queue.
type sharedQueue struct{ extensions.JobQueue }

// localQueue additionally implements ProcessLocalJobQueue, like the in-memory
// default.
type localQueue struct{ extensions.JobQueue }

func (localQueue) ProcessLocal() {}

func TestRequireSharedQueueForMode(t *testing.T) {
	// "all" always starts, with or without a queue.
	if err := requireSharedQueueForMode("all", nil); err != nil {
		t.Fatalf("all with no queue: %v", err)
	}
	if err := requireSharedQueueForMode("all", localQueue{}); err != nil {
		t.Fatalf("all with a local queue: %v", err)
	}

	// A split role with no queue at all is refused.
	for _, mode := range []string{"api", "scheduler", "worker"} {
		err := requireSharedQueueForMode(mode, nil)
		if err == nil || !strings.Contains(err.Error(), "none is configured") {
			t.Fatalf("mode %s, no queue: err=%v", mode, err)
		}
	}

	// A split role with only the process-local queue is refused, naming it.
	err := requireSharedQueueForMode("worker", localQueue{})
	if err == nil || !strings.Contains(err.Error(), "single-process") {
		t.Fatalf("worker with a process-local queue: err=%v", err)
	}

	// A split role with a shared (non-process-local) queue starts.
	if err := requireSharedQueueForMode("worker", sharedQueue{}); err != nil {
		t.Fatalf("worker with a shared queue: %v", err)
	}
}
