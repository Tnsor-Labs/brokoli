package engine

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// Connection pools (#398): a named concurrency budget nodes draw from.
//
// The engine's one pre-existing knob (SetMaxConcurrentRuns) protects the
// worker; it protects nothing behind it -- forty pipelines pointed at one
// database each hold a run slot happily while the database saturates.
// The budget lives where the contention lives: Connection.MaxConcurrent
// bounds how many node executions hold that connection at once, and a
// node waits -- visibly, in its run log -- rather than failing when the
// pool is full.
//
// The budget covers every server that shares the store (#407). Each process
// counts its own nodes first, since a process that fills the budget alone
// has nothing to ask, then claims a leased slot in the store. A store that
// cannot count slots leaves the budget per process.

// connectionPools tracks in-use slot counts per pool name. Limits are
// not stored here: the caller passes the limit on every Acquire, read
// fresh from the connection record, so an operator raising or lowering
// max_concurrent applies to every acquire after the edit with no resize
// machinery.
type connectionPools struct {
	mu    sync.Mutex
	inUse map[string]int
	conds map[string]*sync.Cond
	// shared counts slots across servers; nil when the store cannot.
	shared store.ConnectionSlotStore
}

func newConnectionPools(s store.Store) *connectionPools {
	shared, _ := s.(store.ConnectionSlotStore)
	return &connectionPools{inUse: map[string]int{}, conds: map[string]*sync.Cond{}, shared: shared}
}

// Acquire takes one slot in the named pool, blocking while inUse >= limit.
// onWait is called once, outside the lock, the first time this acquire
// actually has to wait -- the visibility hook, because a silent wait is
// how operators conclude the system is hung. A limit <= 0 acquires
// nothing and always succeeds (unlimited, the 0-default's meaning).
// ctx ending while waiting abandons the acquire with ctx's error.
func (p *connectionPools) Acquire(ctx context.Context, pool string, limit int, onWait func(inUse, limit int)) error {
	if limit <= 0 || pool == "" {
		return nil
	}
	p.mu.Lock()
	c := p.conds[pool]
	if c == nil {
		c = sync.NewCond(&p.mu)
		p.conds[pool] = c
	}
	// A cond can't select on a context; wake the herd when ctx dies and
	// let the loop below observe ctx.Err.
	stop := context.AfterFunc(ctx, func() {
		p.mu.Lock()
		c.Broadcast()
		p.mu.Unlock()
	})
	defer stop()

	waited := false
	for p.inUse[pool] >= limit {
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return err
		}
		if !waited && onWait != nil {
			waited = true
			in := p.inUse[pool]
			p.mu.Unlock()
			onWait(in, limit)
			p.mu.Lock()
			continue // state may have moved while logging; re-check
		}
		c.Wait()
	}
	p.inUse[pool]++
	p.mu.Unlock()
	return nil
}

// Release returns one slot and wakes waiters. Releasing an empty pool is
// a no-op rather than a panic: the release path runs in the node's own
// goroutine and must never take the run down over bookkeeping.
func (p *connectionPools) Release(pool string) {
	if pool == "" {
		return
	}
	p.mu.Lock()
	if p.inUse[pool] > 0 {
		p.inUse[pool]--
	}
	if c := p.conds[pool]; c != nil {
		c.Broadcast()
	}
	p.mu.Unlock()
}

const (
	// slotPollMin and slotPollMax space out the attempts to claim a slot
	// another server holds. At most limit nodes per process poll: the rest
	// wait on the process's own count.
	slotPollMin = 200 * time.Millisecond
	slotPollMax = 3 * time.Second
	// slotStoreGrace is how long the store may keep failing before a node
	// waiting for a slot fails too.
	slotStoreGrace = 30 * time.Second
)

// Take acquires a slot in this process and then, when the store can count
// them, across servers. The returned release must be called once.
func (p *connectionPools) Take(ctx context.Context, pool string, limit int, onWait func(inUse, limit int)) (release func(), err error) {
	if limit <= 0 || pool == "" {
		return func() {}, nil
	}
	var told sync.Once
	waiting := func(inUse, limit int) {
		if onWait != nil {
			told.Do(func() { onWait(inUse, limit) })
		}
	}
	if err := p.Acquire(ctx, pool, limit, waiting); err != nil {
		return nil, err
	}
	if p.shared == nil {
		return func() { p.Release(pool) }, nil
	}
	holder := common.NewID()
	if err := p.claimShared(ctx, pool, holder, limit, waiting); err != nil {
		p.Release(pool)
		return nil, err
	}
	stopRenewing := p.renewShared(pool, holder)
	return func() {
		// The process's own slot last: the node it wakes then finds the
		// shared one free.
		defer p.Release(pool)
		stopRenewing()
		if err := p.shared.ReleaseConnectionSlot(pool, holder); err != nil {
			common.SLog().Warn("connection slot not released; it frees itself when its lease ends", "pool", pool, "error", err)
		}
	}, nil
}

// claimShared polls the store until holder has a slot, ctx ends, or the
// store has failed for slotStoreGrace.
func (p *connectionPools) claimShared(ctx context.Context, pool, holder string, limit int, waiting func(inUse, limit int)) error {
	delay := slotPollMin
	var failingSince time.Time
	for {
		claimed, inUse, err := p.shared.ClaimConnectionSlot(pool, holder, limit, store.DefaultLeaseDuration)
		switch {
		case err != nil && failingSince.IsZero():
			failingSince = time.Now()
		case err != nil && time.Since(failingSince) > slotStoreGrace:
			return fmt.Errorf("claim a connection slot: %w", err)
		case err == nil && claimed:
			return nil
		case err == nil:
			failingSince = time.Time{}
			waiting(inUse, limit)
		}
		// Spread out, so servers that started waiting together do not keep
		// asking together.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay/2 + rand.N(delay/2)): // #nosec G404 -- spacing between polls, not a secret
		}
		delay = min(delay*3/2, slotPollMax)
	}
}

// renewShared keeps holder's slot until the returned stop is called. stop
// waits for a renewal in progress: one that landed after the release would
// put the slot back.
func (p *connectionPools) renewShared(pool, holder string) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(store.DefaultRenewInterval)
		defer tick.Stop()
		for {
			select {
			case <-quit:
				return
			case <-tick.C:
				if err := p.shared.RenewConnectionSlot(pool, holder, store.DefaultLeaseDuration); err != nil {
					common.SLog().Warn("connection slot not renewed", "pool", pool, "error", err)
				}
			}
		}
	}()
	return func() {
		close(quit)
		<-done
	}
}

// acquireConnectionSlots takes a slot of every connection the node uses, and
// returns what releases them. They are taken in sorted order: two nodes that
// copy between the same databases in opposite directions would otherwise each
// hold the slot the other waits for.
func (r *Runner) acquireConnectionSlots(ctx context.Context, node preparedNode) (func(), error) {
	var held []func()
	release := func() {
		for _, free := range held {
			free()
		}
	}
	for _, pool := range node.pools {
		free, err := r.acquireConnectionSlot(ctx, node, pool)
		if err != nil {
			release()
			return nil, err
		}
		held = append(held, free)
	}
	return release, nil
}

// acquireConnectionSlot resolves one pool of the node to a budget and takes a
// slot, returning the release func. Three shapes come back:
//
//   - the pool names a connection with max_concurrent > 0: block until a
//     slot frees (logging the wait into the node's run log), release on
//     return;
//   - the budget is 0/absent, or an implicit conn_id doesn't resolve: no
//     limiting -- the resolver already owns warning about bad conn_ids;
//   - an EXPLICIT pool: naming no connection is an error, because a
//     budget that silently doesn't limit is a disabled control, and this
//     codebase has been bitten by exactly that shape before.
//
// ctx bounds the wait.
func (r *Runner) acquireConnectionSlot(ctx context.Context, node preparedNode, pool string) (func(), error) {
	if r.connResolver == nil || r.connResolver.pools == nil || poolHeld(ctx, pool) {
		return func() {}, nil
	}
	// The pool is a connection of this pipeline's workspace, and its budget
	// is that connection's: keyed by name alone, two tenants' connections
	// of the same name shared one budget, and one read the other's limit.
	workspaceID := ""
	if r.pipe != nil {
		workspaceID = r.pipe.WorkspaceID
	}
	conn, err := r.connResolver.lookup(pool, workspaceID)
	if err != nil {
		if node.explicitPool {
			return nil, fmt.Errorf(
				"node %s (%s) names pool %q, which matches no connection: %w -- a budget that "+
					"cannot be enforced must fail loudly, not silently not limit", node.Name, node.ID, pool, err)
		}
		return func() {}, nil
	}
	if conn.MaxConcurrent <= 0 {
		return func() {}, nil
	}
	key := workspaceID + "/" + pool
	release, err := r.connResolver.pools.Take(ctx, key, conn.MaxConcurrent, func(inUse, limit int) {
		r.log(node.ID, models.LogLevelInfo,
			"waiting for connection pool %q (%d/%d in use)", pool, inUse, limit)
	})
	if r.ctx.Err() != nil {
		if err == nil {
			release()
		}
		return nil, ErrRunCancelled
	}
	if err != nil {
		return nil, fmt.Errorf("wait for connection pool %q: %w", pool, err)
	}
	return release, nil
}
