package engine

import (
	"errors"
	"sync/atomic"
)

// EngineMetrics is a snapshot of the engine's counters.
type EngineMetrics struct {
	RunsTotal, RunsSucceeded, RunsFailed, RunsCancelled     int64
	RunsRecovered, RunsRecoveryFailed, RunsRecoveryRequeued int64
	AttemptsReclaimed                                       int64
	EventsAppended, EventsAppendFailed, EventsReplayed      int64
	AttemptsStarted, AttemptsSucceeded                      int64
	AttemptsFailed, AttemptsRetried                         int64
	RunsQueueWaiting                                        int64
}

// Metrics reads the engine's counters. They are updated with atomic adds
// while runs execute, so a plain read of the exported fields during a run
// is a data race; this reads each one atomically.
func (e *Engine) Metrics() EngineMetrics {
	return EngineMetrics{
		RunsTotal:            atomic.LoadInt64(&e.RunsTotal),
		RunsSucceeded:        atomic.LoadInt64(&e.RunsSucceeded),
		RunsFailed:           atomic.LoadInt64(&e.RunsFailed),
		RunsCancelled:        atomic.LoadInt64(&e.RunsCancelled),
		RunsRecovered:        atomic.LoadInt64(&e.RunsRecovered),
		RunsRecoveryFailed:   atomic.LoadInt64(&e.RunsRecoveryFailed),
		RunsRecoveryRequeued: atomic.LoadInt64(&e.RunsRecoveryRequeued),
		AttemptsReclaimed:    atomic.LoadInt64(&e.AttemptsReclaimed),
		EventsAppended:       atomic.LoadInt64(&e.EventsAppended),
		EventsAppendFailed:   atomic.LoadInt64(&e.EventsAppendFailed),
		EventsReplayed:       atomic.LoadInt64(&e.EventsReplayed),
		AttemptsStarted:      atomic.LoadInt64(&e.AttemptsStarted),
		AttemptsSucceeded:    atomic.LoadInt64(&e.AttemptsSucceeded),
		AttemptsFailed:       atomic.LoadInt64(&e.AttemptsFailed),
		AttemptsRetried:      atomic.LoadInt64(&e.AttemptsRetried),
		RunsQueueWaiting:     atomic.LoadInt64(&e.RunsQueueWaiting),
	}
}

// runnerMetrics carries pointers to the Engine-owned counters a Runner
// needs to update directly (Tnsor-Labs/brokoli#11's event-append and
// node-attempt metrics) without holding a reference to the whole Engine.
// Assigned at every NewRunner call site exactly like runner.artifactStore =
// e.ArtifactStore already is; nil-safe throughout (see incrMetric in
// runner.go) so a Runner built without one — DryRun, or a test constructing
// a Runner directly via NewRunner — simply skips these increments, the same
// way a nil artifactStore already skips artifact writes.
type runnerMetrics struct {
	attemptsStarted    *int64
	attemptsSucceeded  *int64
	attemptsFailed     *int64
	attemptsRetried    *int64
	eventsAppended     *int64
	eventsAppendFailed *int64
}

func (e *Engine) newRunnerMetrics() *runnerMetrics {
	return &runnerMetrics{
		attemptsStarted:    &e.AttemptsStarted,
		attemptsSucceeded:  &e.AttemptsSucceeded,
		attemptsFailed:     &e.AttemptsFailed,
		attemptsRetried:    &e.AttemptsRetried,
		eventsAppended:     &e.EventsAppended,
		eventsAppendFailed: &e.EventsAppendFailed,
	}
}

// The incr* methods below are safe to call on a nil *runnerMetrics receiver
// (a Runner built without one, e.g. DryRun, or a test constructing Runner
// directly) — each checks m != nil before touching any field, so call sites
// never need their own nil check.
func (m *runnerMetrics) incrAttemptsStarted() {
	if m != nil {
		atomic.AddInt64(m.attemptsStarted, 1)
	}
}

func (m *runnerMetrics) incrAttemptsSucceeded() {
	if m != nil {
		atomic.AddInt64(m.attemptsSucceeded, 1)
	}
}

func (m *runnerMetrics) incrAttemptsFailed() {
	if m != nil {
		atomic.AddInt64(m.attemptsFailed, 1)
	}
}

func (m *runnerMetrics) incrAttemptsRetried() {
	if m != nil {
		atomic.AddInt64(m.attemptsRetried, 1)
	}
}

func (m *runnerMetrics) incrEventsAppended() {
	if m != nil {
		atomic.AddInt64(m.eventsAppended, 1)
	}
}

func (m *runnerMetrics) incrEventsAppendFailed() {
	if m != nil {
		atomic.AddInt64(m.eventsAppendFailed, 1)
	}
}

// countRunOutcome adds a finished run to the engine's counters. Every
// path that executes a run counts through here, so a cancelled run is
// counted as cancelled everywhere rather than failed on some paths.
func (e *Engine) countRunOutcome(err error) {
	switch {
	case errors.Is(err, ErrRunCancelled):
		atomic.AddInt64(&e.RunsCancelled, 1)
	case err != nil:
		atomic.AddInt64(&e.RunsFailed, 1)
	default:
		atomic.AddInt64(&e.RunsSucceeded, 1)
	}
}
