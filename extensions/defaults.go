package extensions

import (
	"cmp"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"

	"github.com/Tnsor-Labs/brokoli/pkg/fairqueue"
)

// ── Default implementations (open source / community edition) ──

// CommunityAuth is the default (no external SSO).
type CommunityAuth struct{}

func (c *CommunityAuth) Name() string                                { return "builtin" }
func (c *CommunityAuth) Enabled() bool                               { return false }
func (c *CommunityAuth) Middleware() func(http.Handler) http.Handler { return nil }
func (c *CommunityAuth) CallbackHandler() http.HandlerFunc           { return nil }

// CommunityAudit is the default (no audit logging).
type CommunityAudit struct{}

func (c *CommunityAudit) Log(entry AuditEntry) error                     { return nil }
func (c *CommunityAudit) Query(filter AuditFilter) ([]AuditEntry, error) { return nil, nil }

// CommunityGitSync is the default (no git sync).
type CommunityGitSync struct{}

func (c *CommunityGitSync) Enabled() bool                    { return false }
func (c *CommunityGitSync) Push(pipelineID string) error     { return nil }
func (c *CommunityGitSync) Pull() (int, error)               { return 0, nil }
func (c *CommunityGitSync) WebhookHandler() http.HandlerFunc { return nil }
func (c *CommunityGitSync) Config() GitSyncConfig            { return GitSyncConfig{} }
func (c *CommunityGitSync) Status() GitSyncStatus            { return GitSyncStatus{} }

// CommunityNotifier is the default (no notifications).
type CommunityNotifier struct{}

func (c *CommunityNotifier) Name() string              { return "none" }
func (c *CommunityNotifier) Enabled() bool             { return false }
func (c *CommunityNotifier) Send(n Notification) error { return nil }

// CommunityLicense always returns community edition.
type CommunityLicense struct{}

func (c *CommunityLicense) Validate() (*LicenseInfo, error) {
	return &LicenseInfo{
		Edition:  "community",
		Features: []string{},
	}, nil
}
func (c *CommunityLicense) HasFeature(feature string) bool { return false }
func (c *CommunityLicense) Edition() string                { return "community" }

// CommunityContracts is the default (no contract validation).
type CommunityContracts struct{}

func (c *CommunityContracts) Validate(contract DataContract, columns []string, rows []map[string]any) []ContractViolation {
	return nil
}

// CommunityPII is the default (no PII detection).
type CommunityPII struct{}

func (c *CommunityPII) Scan(columns []string, rows []map[string]any, sampleSize int) []PIIDetection {
	return nil
}

// CommunityOpenLineage is the default (no OpenLineage emission).
type CommunityOpenLineage struct{}

func (c *CommunityOpenLineage) EmitRunStart(pipelineID, pipelineName, runID string, inputs, outputs []LineageDataset) error {
	return nil
}
func (c *CommunityOpenLineage) EmitRunComplete(pipelineID, pipelineName, runID string, durationMs int64, inputs, outputs []LineageDataset) error {
	return nil
}
func (c *CommunityOpenLineage) EmitRunFail(pipelineID, pipelineName, runID string, err string, inputs, outputs []LineageDataset) error {
	return nil
}

// noopPlatform is the default (no platform features).
type noopPlatform struct{}

func (n *noopPlatform) Enabled() bool                           { return false }
func (n *noopPlatform) RegisterRoutes(r, s, us any, eng ...any) {}
func (n *noopPlatform) StartServices(s any, engine ...any)      {}
func (n *noopPlatform) StopServices()                           {}
func (n *noopPlatform) MigrateDB(db any)                        {}

// noopTeam is the default (no team features).
type noopTeam struct{}

func (n *noopTeam) Enabled() bool                              { return false }
func (n *noopTeam) RegisterRoutes(r, s any)                    {}
func (n *noopTeam) PermissionMiddleware(permission string) any { return nil }
func (n *noopTeam) MigrateDB(db any)                           {}

// ── In-memory EventBus (single-process default) ──

// inMemoryEventBus implements EventBus using Go channels (single process).
type inMemoryEventBus struct {
	mu   sync.RWMutex
	subs map[string][]chan EventMessage
}

func newInMemoryEventBus() *inMemoryEventBus {
	return &inMemoryEventBus{subs: make(map[string][]chan EventMessage)}
}

func (b *inMemoryEventBus) Publish(channel string, data []byte) error {
	b.mu.RLock()
	defer b.mu.RUnlock()
	msg := EventMessage{Channel: channel, Data: data}
	for pattern, chs := range b.subs {
		if matchPattern(pattern, channel) {
			for _, ch := range chs {
				select {
				case ch <- msg:
				default: // drop if subscriber is slow
				}
			}
		}
	}
	return nil
}

func (b *inMemoryEventBus) Subscribe(pattern string) (<-chan EventMessage, func(), error) {
	ch := make(chan EventMessage, 64)
	b.mu.Lock()
	b.subs[pattern] = append(b.subs[pattern], ch)
	b.mu.Unlock()

	closer := func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		subs := b.subs[pattern]
		for i, s := range subs {
			if s == ch {
				b.subs[pattern] = append(subs[:i], subs[i+1:]...)
				break
			}
		}
		close(ch)
	}
	return ch, closer, nil
}

func (b *inMemoryEventBus) Close() error { return nil }

// matchPattern checks if a channel matches a subscription pattern.
// Supports simple glob: "events:*" matches "events:run:123".
func matchPattern(pattern, channel string) bool {
	if pattern == channel || pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, "*") {
		prefix := pattern[:len(pattern)-1]
		return strings.HasPrefix(channel, prefix)
	}
	return false
}

// ── In-memory JobQueue (single-process default) ──

const inMemoryJobQueueCapacity = 1000

// inMemoryJobQueue is the reference implementation of the JobQueue contract.
type inMemoryJobQueue struct {
	mu         sync.Mutex
	ready      *sync.Cond
	pending    *fairqueue.Queue[RunJob]
	known      map[string]RunJob
	processing map[string]RunJob
	closed     bool
}

// The in-memory queue is the single-process default, so it marks itself.
var _ ProcessLocalJobQueue = (*inMemoryJobQueue)(nil)

// ProcessLocal marks this queue as living in one process (it implements
// ProcessLocalJobQueue), so serve can refuse a split role that has only it.
func (q *inMemoryJobQueue) ProcessLocal() {}

func newInMemoryJobQueue() *inMemoryJobQueue {
	q := &inMemoryJobQueue{
		pending:    fairqueue.New[RunJob](fairqueue.TenantLimit()),
		known:      make(map[string]RunJob),
		processing: make(map[string]RunJob),
	}
	q.ready = sync.NewCond(&q.mu)
	return q
}

func (q *inMemoryJobQueue) Enqueue(job RunJob) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return ErrQueueClosed
	}
	if job.ID == "" {
		return fmt.Errorf("job ID is required")
	}
	if existing, ok := q.known[job.ID]; ok {
		if reflect.DeepEqual(existing, job) {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrJobConflict, job.ID)
	}
	if q.pending.Len() >= inMemoryJobQueueCapacity {
		return fmt.Errorf("job queue full")
	}
	q.known[job.ID] = job
	q.pending.Push(job.tenant(), job)
	// Broadcast, not Signal: a capability-aware waiter that cannot take
	// this job would consume a single wake-up and leave a waiter that
	// can asleep.
	q.ready.Broadcast()
	return nil
}

func (q *inMemoryJobQueue) Dequeue() (RunJob, error) {
	return q.claim(func() func(RunJob) bool { return nil })
}

func (q *inMemoryJobQueue) DequeueForCapabilities(advertised func() []string) (RunJob, error) {
	return q.claim(func() func(RunJob) bool {
		var available []string
		if advertised != nil {
			available = advertised()
		}
		return func(job RunJob) bool { return jobCapabilitiesMatch(job.RequiredCapabilities, available) }
	})
}

// claim waits for a job that fits. fit is asked for each time the queue is
// looked at, because a worker may have become able to do more.
func (q *inMemoryJobQueue) claim(fit func() func(RunJob) bool) (RunJob, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		if job, ok := q.pending.Take(fit()); ok {
			q.processing[job.ID] = job
			return job, nil
		}
		if q.closed {
			return RunJob{}, ErrQueueClosed
		}
		q.ready.Wait()
	}
}

func (j RunJob) tenant() string { return cmp.Or(j.Tenant, j.OrgID) }

func jobCapabilitiesMatch(required, available []string) bool {
	if len(required) == 0 {
		return true
	}
	have := make(map[string]struct{}, len(available))
	for _, capability := range available {
		have[capability] = struct{}{}
	}
	for _, capability := range required {
		if _, ok := have[capability]; !ok {
			return false
		}
	}
	return true
}

func (q *inMemoryJobQueue) Ack(jobID string) error {
	return q.settle(jobID, false)
}

func (q *inMemoryJobQueue) Fail(jobID string, _ error) error {
	return q.settle(jobID, true)
}

// settle ends the claim of a job, which waits again if it is to be retried: as
// the last of its tenant, so that a worker that cannot do it does not get it
// back at once.
func (q *inMemoryJobQueue) settle(jobID string, retry bool) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	job, ok := q.processing[jobID]
	if !ok {
		return fmt.Errorf("%w: %s", ErrJobNotClaimed, jobID)
	}
	delete(q.processing, jobID)
	if retry {
		q.pending.Push(job.tenant(), job)
	}
	q.pending.Done(job.tenant())
	// All of them: a waiter may be unable to do the job that is free now, or
	// the tenant may be below its limit again.
	q.ready.Broadcast()
	return nil
}

func (q *inMemoryJobQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.pending.Len()
}

func (q *inMemoryJobQueue) Close() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.closed {
		q.closed = true
		q.ready.Broadcast()
	}
	return nil
}

// DefaultRegistry returns the community defaults.
func DefaultRegistry() *Registry {
	return &Registry{
		Auth:        &CommunityAuth{},
		Audit:       &CommunityAudit{},
		GitSync:     &CommunityGitSync{},
		License:     &CommunityLicense{},
		Notifier:    &CommunityNotifier{},
		Contracts:   &CommunityContracts{},
		PII:         &CommunityPII{},
		OpenLineage: &CommunityOpenLineage{},
		Platform:    &noopPlatform{},
		Team:        &noopTeam{},
		EventBus:    newInMemoryEventBus(),
		JobQueue:    newInMemoryJobQueue(),
	}
}
