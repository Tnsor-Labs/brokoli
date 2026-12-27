package codeexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/runas"
)

// Pool keeps warm code-node workers of several kinds (workerKind), and
// an execution only gets one of its own, so a node's
// runtime override or custom ceiling never shares a process with
// differently-configured nodes — and a task-bundle execution never
// shares a process with a different bundle (a warm python worker's
// sys.modules is process-global; ADR-031's per-bundle scoping cannot
// undo another bundle's imports, so the pool fences at the sub-key
// instead). Concurrency never regresses relative to spawn-per-invocation:
// when every pooled slot is busy at the cap, Exec spawns a one-shot
// ephemeral worker instead of queueing — today N concurrent code nodes
// get N interpreters, and that stays exactly true, so pool exhaustion
// cannot deadlock anything (queue-at-cap is opt-in for
// memory-constrained hosts via BROKOLI_CODE_POOL_QUEUE=1).
type Pool struct {
	maxWorkers int
	maxExecs   int
	idleAfter  time.Duration
	queueAtCap bool
	// overflowWait is how long an execution that finds every pooled
	// worker busy waits for one to come free before spawning a one-shot
	// worker; see acquire.
	overflowWait time.Duration
	// takeOverAfter is how long a worker has to be unused before an
	// execution of another kind may have its place.
	takeOverAfter time.Duration
	boots         atomic.Int64
	janitor       sync.Once

	mu      sync.Mutex
	idle    map[string][]*Worker // by kind, the one used last at the end
	live    map[*Worker]struct{} // every worker, one-shots as well
	total   int                  // pooled workers alive or starting (busy + idle), excludes one-shots
	waiters []chan struct{}
	sockDir string // made with the first worker
	closed  bool
}

// workerKind is what a worker is started with. An execution only gets one of
// its own kind.
type workerKind struct {
	tenant, language, interpreter string
	limits                        Limits
	bundle                        string // ADR-031 bundle digest, "" for bare-script executions
}

var errPoolClosed = errors.New("code worker pool is shut down")

// PoolEnabled reports whether the warm pool runs code nodes. Default ON
// for unix (ADR-029, benchmarked in the wiring PR); BROKOLI_CODE_POOL=0
// keeps the legacy spawn-per-invocation path for one release. Windows
// always takes the legacy path — no process groups, no AF_UNIX story,
// no rlimits.
func PoolEnabled() bool {
	if runtime.GOOS == "windows" {
		return false
	}
	return os.Getenv("BROKOLI_CODE_POOL") != "0"
}

var (
	globalPool     *Pool
	globalPoolOnce sync.Once
)

// GlobalPool is the process singleton (engine runner and remote
// instance workers are separate processes; each gets its own).
func GlobalPool() *Pool {
	globalPoolOnce.Do(func() { globalPool = NewPool() })
	return globalPool
}

// CloseGlobalPool ends the workers of GlobalPool and removes what this
// process wrote for them. For the end of the process: nothing runs after it.
func CloseGlobalPool() {
	GlobalPool().Close()
	removeJSWrapper()
}

// NewPool builds a pool from the environment knobs.
func NewPool() *Pool {
	maxWorkers := envInt("BROKOLI_CODE_POOL_MAX_WORKERS")
	if maxWorkers <= 0 {
		maxWorkers = max(runtime.NumCPU()/2, 2)
	}
	maxExecs := envInt("BROKOLI_CODE_POOL_MAX_EXECS")
	if maxExecs <= 0 {
		maxExecs = 500
	}
	idle := time.Duration(envInt("BROKOLI_CODE_POOL_IDLE_SECONDS")) * time.Second
	if idle <= 0 {
		idle = 5 * time.Minute
	}
	// A wait of about one worker start. Negative or unparsable means the
	// default; 0 spawns at once, as before the wait existed.
	overflowWait := 100 * time.Millisecond
	if v, ok := os.LookupEnv("BROKOLI_CODE_POOL_OVERFLOW_WAIT_MS"); ok {
		if ms, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && ms >= 0 {
			overflowWait = time.Duration(ms) * time.Millisecond
		}
	}
	p := &Pool{
		idle:          map[string][]*Worker{},
		live:          map[*Worker]struct{}{},
		maxWorkers:    maxWorkers,
		maxExecs:      maxExecs,
		idleAfter:     idle,
		queueAtCap:    os.Getenv("BROKOLI_CODE_POOL_QUEUE") == "1",
		overflowWait:  overflowWait,
		takeOverAfter: time.Second,
	}
	if p.queueAtCap {
		// Nothing else ends the wait of an execution whose kind has no worker.
		p.takeOverAfter = 0
	}
	return p
}

// WorkerBoots is the pool-lifetime count of processes spawned —
// pooled and one-shot — for tests and the audit trail.
func (p *Pool) WorkerBoots() int64 { return p.boots.Load() }

func (k workerKind) key() string {
	raw, _ := json.Marshal(k.limits)
	key := k.language + "|" + k.interpreter + "|" + string(raw)
	if k.tenant != "" {
		key += "|tenant:" + k.tenant
	}
	if k.bundle != "" {
		key += "|bundle:" + k.bundle
	}
	// Who the worker runs as: a worker started as one user must not serve
	// a request meant to run as another (pkg/runas).
	if id, err := runas.For(k.tenant); err == nil && id.Enabled() {
		key += "|" + id.String()
	}
	return key
}

// acquire returns a warm worker of the kind, or spawns one. The bool
// reports warmth (true = reused). At the cap it takes the place of a worker
// that nobody uses. If there is none it waits for one: in the opt-in queue
// until there is, and otherwise for overflowWait, after which it spawns a
// one-shot worker.
//
// Spawning costs an interpreter start, about 100ms, while a short execution
// frees a pooled worker in a few: a node mapped over many items spent most of
// its waiting starting interpreters (#967 benchmark). The wait is bounded, so
// a long-running execution holding every worker still delays another by at
// most overflowWait, and N concurrent executions still get N interpreters.
func (p *Pool) acquire(ctx context.Context, kind workerKind) (*Worker, bool, error) {
	p.janitor.Do(func() { go p.reapLoop() })
	// RLIMIT_CPU is cumulative for a process, not resettable per frame.
	// A CPU-limited request therefore gets a one-shot worker so every
	// node receives its full declared per-execution budget.
	if kind.limits.CPUSeconds > 0 {
		w, err := p.spawn(ctx, kind, true)
		return w, false, err
	}
	key := kind.key()
	var overflow <-chan time.Time // never, in the queue
	if !p.queueAtCap {
		timer := time.NewTimer(p.overflowWait)
		defer timer.Stop()
		overflow = timer.C
	}
	for {
		warm, unused, waiter, err := p.take(key)
		if err != nil || warm != nil {
			return warm, warm != nil, err
		}
		if waiter == nil {
			if unused != nil {
				p.retire(unused)
			}
			w, err := p.spawn(ctx, kind, false)
			if err != nil {
				p.freeSlot()
			}
			return w, false, err
		}
		select {
		case <-waiter:
		case <-overflow:
			p.dropWaiter(waiter)
			w, err := p.spawn(ctx, kind, true)
			return w, false, err
		case <-ctx.Done():
			p.dropWaiter(waiter)
			return nil, false, ctx.Err()
		}
	}
}

// take gives an execution one of three things: a warm worker of its kind; a
// slot to start one in, with the unused worker that has to end for it, if any;
// or, when every worker is busy, a channel that is closed when it is worth
// trying again.
func (p *Pool) take(key string) (warm, unused *Worker, waiter chan struct{}, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, nil, nil, errPoolClosed
	}
	if n := len(p.idle[key]); n > 0 {
		warm = p.idle[key][n-1]
		p.setIdleLocked(key, p.idle[key][:n-1])
		return warm, nil, nil, nil
	}
	if p.total < p.maxWorkers {
		p.total++
		return nil, nil, nil, nil
	}
	if unused = p.takeUnusedLocked(); unused != nil {
		return nil, unused, nil, nil
	}
	waiter = make(chan struct{})
	p.waiters = append(p.waiters, waiter)
	return nil, nil, waiter, nil
}

// spawn starts a worker and keeps it in p.live until it is retired.
func (p *Pool) spawn(ctx context.Context, kind workerKind, oneShot bool) (*Worker, error) {
	dir, err := p.folder()
	if err != nil {
		return nil, err
	}
	w, err := spawnWorker(ctx, kind.language, kind.interpreter, kind.limits, dir, oneShot)
	if err != nil {
		return nil, err
	}
	w.key = kind.key()
	p.boots.Add(1)
	p.mu.Lock()
	closed := p.closed
	p.live[w] = struct{}{}
	p.mu.Unlock()
	if closed {
		p.retire(w)
		return nil, errPoolClosed
	}
	return w, nil
}

// folder returns the folder of the pool's sockets. It has to be the pool's
// own, because Close removes it.
func (p *Pool) folder() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return "", errPoolClosed
	}
	if p.sockDir == "" {
		dir, err := os.MkdirTemp("", "brokoli-codeexec-")
		if err != nil {
			return "", fmt.Errorf("code worker pool: %w", err)
		}
		p.sockDir = dir
	}
	return p.sockDir, nil
}

// retire ends a worker.
func (p *Pool) retire(w *Worker) {
	w.kill()
	p.mu.Lock()
	delete(p.live, w)
	p.mu.Unlock()
}

// freeSlot lets another pooled worker start.
func (p *Pool) freeSlot() {
	p.mu.Lock()
	p.total--
	p.notifyWaiterLocked()
	p.mu.Unlock()
}

// takeUnusedLocked takes the worker that has been idle the longest out of the
// pool, if that is long enough, and leaves its slot to the caller. Without it
// a tenant that has stopped running scripts keeps its workers for idleAfter,
// and each script of the others pays for an interpreter of its own. A worker
// that is only between two scripts stays, or two busy tenants would take the
// workers from each other.
func (p *Pool) takeUnusedLocked() *Worker {
	var oldest *Worker
	for _, workers := range p.idle { // the first of each is the one idle the longest
		if w := workers[0]; oldest == nil || w.idleAt.Before(oldest.idleAt) {
			oldest = w
		}
	}
	if oldest == nil || time.Since(oldest.idleAt) < p.takeOverAfter {
		return nil
	}
	p.setIdleLocked(oldest.key, p.idle[oldest.key][1:])
	return oldest
}

// setIdleLocked sets the idle workers of a kind. One without any is not kept:
// every version of a bundle is a kind.
func (p *Pool) setIdleLocked(key string, workers []*Worker) {
	if len(workers) == 0 {
		delete(p.idle, key)
		return
	}
	p.idle[key] = workers
}

// release returns a healthy worker to the pool, or retires it.
func (p *Pool) release(w *Worker, healthy bool) {
	if w.oneShot {
		p.retire(w)
		return
	}
	w.execs++
	if !healthy || w.execs >= p.maxExecs {
		p.retire(w)
		p.freeSlot()
		return
	}
	w.idleAt = time.Now()
	p.mu.Lock()
	closed := p.closed
	if !closed {
		p.idle[w.key] = append(p.idle[w.key], w)
		p.notifyWaiterLocked()
	}
	p.mu.Unlock()
	if closed {
		p.retire(w)
	}
}

// dropWaiter removes a waiter that stopped waiting (timed out or
// cancelled), so a release does not wake it in place of one still
// waiting. If a release closed it meanwhile, that wake-up is passed on.
func (p *Pool) dropWaiter(waiter chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, w := range p.waiters {
		if w == waiter {
			p.waiters = append(p.waiters[:i], p.waiters[i+1:]...)
			return
		}
	}
	// Not in the list: a release already closed it, for us. Hand that
	// wake-up to the next waiter so it is not lost.
	p.notifyWaiterLocked()
}

func (p *Pool) notifyWaiterLocked() {
	if len(p.waiters) > 0 {
		close(p.waiters[0])
		p.waiters = p.waiters[1:]
	}
}

// reapLoop retires workers idle past the deadline.
func (p *Pool) reapLoop() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		if !p.reap(time.Now().Add(-p.idleAfter)) {
			return
		}
	}
}

// reap retires the workers that were last used before the cutoff, and
// reports whether the pool is still open.
func (p *Pool) reap(cutoff time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, workers := range p.idle {
		n := 0
		for ; n < len(workers) && workers[n].idleAt.Before(cutoff); n++ {
			w := workers[n]
			go func() {
				w.shutdown()
				p.retire(w)
			}()
			p.total--
			p.notifyWaiterLocked()
		}
		p.setIdleLocked(key, workers[n:])
	}
	return !p.closed
}

// Close ends every worker, also one that is running a script, and removes the
// folder of the pool. For tests and the end of the process.
func (p *Pool) Close() {
	p.mu.Lock()
	p.closed = true
	all := slices.Collect(maps.Keys(p.live))
	clear(p.idle)
	for _, waiter := range p.waiters {
		close(waiter)
	}
	p.waiters = nil
	dir := p.sockDir
	p.mu.Unlock()
	for _, w := range all {
		p.retire(w)
	}
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func unmarshalStrictEnough(payload []byte, v any) error {
	return json.Unmarshal(payload, v)
}
