package engine

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/robfig/cron/v3"
)

// ScheduleInfo describes an active schedule for API responses.
type ScheduleInfo struct {
	PipelineID   string    `json:"pipeline_id"`
	PipelineName string    `json:"pipeline_name"`
	Schedule     string    `json:"schedule"`
	NextRun      time.Time `json:"next_run"`
	LastRun      string    `json:"last_run,omitempty"` // ISO timestamp or empty
}

// scheduled is the schedule that a pipeline is registered with.
type scheduled struct {
	id                       cron.EntryID
	name, schedule, timezone string
}

// Scheduler manages cron-based pipeline scheduling.
type Scheduler struct {
	cron    *cron.Cron
	engine  *Engine
	store   store.Store
	entries map[string]scheduled // by pipeline ID
	mu      sync.Mutex

	// leader gates actual dispatch (Tnsor-Labs/brokoli#10): every instance
	// still loads pipelines and holds cron entries ready (so Status/NextRun
	// keep working identically on every instance — see point 5 of the
	// issue, "read-only endpoints on any instance"), but only the current
	// leader's cron ticks and catch-up pass are allowed to actually call
	// engine.RunPipeline. Defaults to store.NewNoopLeaderElector() (always
	// leader) so single-instance/SQLite deployments and existing callers
	// that don't know about leader election see zero behavior change.
	leader store.LeaderElector

	stopReclaim chan struct{}
	reclaimDone chan struct{}
	syncDone    chan struct{}
	waitDone    chan struct{}

	// The waits that ask another server (askAside): which are being asked for,
	// how many may be, and what ends them all when the scheduler stops.
	asking    sync.Map // run ID
	askSlots  chan struct{}
	waitCtx   context.Context
	stopWaits context.CancelFunc

	// loopsStarted records that Start launched the three loops Stop waits
	// for; stopOnce makes Stop safe to call more than once.
	loopsStarted atomic.Bool
	stopOnce     sync.Once

	// caughtUp is the tenure as leader in which missed runs were started, or
	// -1. Only Start and the schedule sync, which comes after it, use it.
	caughtUp int64
}

// NewScheduler creates a scheduler that uses the given engine to run
// pipelines. leader gates whether this instance's cron ticks and missed-run
// catch-up actually dispatch (Tnsor-Labs/brokoli#10); pass nil to always
// dispatch (single-instance/SQLite behavior, and every prior caller's
// implicit expectation before leader election existed).
func NewScheduler(engine *Engine, s store.Store, leader store.LeaderElector) *Scheduler {
	if leader == nil {
		leader = store.NewNoopLeaderElector()
	}
	waitCtx, stopWaits := context.WithCancel(context.Background())
	return &Scheduler{
		cron:        cron.New(cron.WithLocation(time.UTC)),
		engine:      engine,
		store:       s,
		entries:     make(map[string]scheduled),
		leader:      leader,
		stopReclaim: make(chan struct{}),
		reclaimDone: make(chan struct{}),
		syncDone:    make(chan struct{}),
		waitDone:    make(chan struct{}),
		askSlots:    make(chan struct{}, waitAsksAtOnce),
		waitCtx:     waitCtx,
		stopWaits:   stopWaits,
		caughtUp:    -1,
	}
}

// tzCronSchedule wraps a cron.Schedule with per-pipeline timezone support.
type tzCronSchedule struct {
	inner cron.Schedule
	loc   *time.Location
}

func (s *tzCronSchedule) Next(t time.Time) time.Time {
	// Convert to pipeline's timezone, compute next fire time, convert back to UTC
	tInTZ := t.In(s.loc)
	nextInTZ := s.inner.Next(tInTZ)
	return nextInTZ.UTC()
}

// Start loads all scheduled pipelines, checks for missed runs, and begins the cron scheduler.
func (s *Scheduler) Start() error {
	pipelines, err := s.store.ListPipelineOutlines()
	if err != nil {
		return fmt.Errorf("list pipelines: %w", err)
	}

	registered := 0
	for _, p := range pipelines {
		if p.Enabled && !p.Draft && p.Schedule != "" {
			if err := s.Register(p.ID, p.Name, p.Schedule, p.ScheduleTimezone); err != nil {
				log.Printf("WARNING: failed to register schedule for pipeline %s (%s): %v", p.Name, p.Schedule, err)
			} else {
				registered++
			}
		}
	}

	// Run catch-up BEFORE starting cron to prevent duplicate runs
	s.catchUpAsNewLeader(pipelines)

	s.cron.Start()
	s.loopsStarted.Store(true)
	go s.runReclaimSweep()
	go s.runScheduleSync()
	go s.runWaitWatcher()
	common.SLog().Info("scheduler started", "pipelines_scheduled", registered)

	return nil
}

// scheduleSyncInterval is how often the scheduler reconciles its cron
// entries against the pipelines actually in the store.
//
// Start() registers what exists at boot, and SyncPipeline keeps an
// in-process scheduler current — but in distributed mode the scheduler
// runs in its own pod and SyncPipeline is called from the API's process,
// which is a different one. Nothing carried the change across, and
// nothing re-read the store, so a pipeline created after the scheduler
// pod started never ran: no error, no missed-run warning, just silence
// until someone restarted the pod. Found by deploying a "* * * * *"
// pipeline and watching it not fire for three minutes while an older
// one on "*/5 * * * *" kept firing beside it.
//
// A package variable so a test can shrink it rather than wait out a
// real interval.
var scheduleSyncInterval = 30 * time.Second

// runScheduleSync periodically reconciles registered cron entries with
// the store: pipelines added since boot get registered, ones that were
// disabled, rescheduled or deleted get updated or dropped.
//
// Deliberately not gated on leadership. Every scheduler instance should
// know about every schedule so that a failover has nothing to catch up
// on; firing is already leader-gated inside the cron job itself, so
// keeping followers current costs a periodic read and buys an instant
// handover.
func (s *Scheduler) runScheduleSync() {
	defer close(s.syncDone)
	ticker := time.NewTicker(scheduleSyncInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopReclaim:
			return
		case <-ticker.C:
			s.syncSchedulesFromStore()
		}
	}
}

// syncSchedulesFromStore brings the cron entries in line with the store
// in one pass: register or update everything that should be scheduled,
// then drop anything registered that should not be.
func (s *Scheduler) syncSchedulesFromStore() {
	pipelines, err := s.store.ListPipelineOutlines()
	if err != nil {
		common.SLog().Warn("scheduler: could not reload pipelines", "error", err)
		return
	}

	live := make(map[string]struct{}, len(pipelines))
	for _, p := range pipelines {
		if p.Enabled && !p.Draft && p.Schedule != "" {
			live[p.ID] = struct{}{}
		}
		// SyncPipeline leaves an unchanged schedule alone, and
		// unregisters a disabled or unscheduled pipeline.
		// A draft is passed as disabled, so SyncPipeline unregisters it
		// the moment a running pipeline is turned back into one.
		s.SyncPipeline(p.ID, p.Name, p.Schedule, p.Enabled && !p.Draft, p.ScheduleTimezone)
	}

	s.catchUpAsNewLeader(pipelines)

	// A pipeline deleted from the store is in neither list above, so
	// drop whatever is registered but no longer live.
	s.mu.Lock()
	stale := make([]string, 0)
	for pid := range s.entries {
		if _, ok := live[pid]; !ok {
			stale = append(stale, pid)
		}
	}
	s.mu.Unlock()
	for _, pid := range stale {
		s.Unregister(pid)
	}
}

// reclaimSweepInterval is how often the current leader re-runs
// Engine.RecoverNonTerminalRuns after startup, not just once at boot.
//
// Found live: a worker OOMKilled mid-node-execution left a run's
// execution_attempts row with an expired lease, permanently orphaned —
// every other already-running process's own one-shot startup recovery
// pass had already executed and correctly deferred it (the lease still
// looked live at that exact moment, per claimsOf's
// own documented safety rule), and nothing ever checked again.
// RecoverNonTerminalRuns already documents itself as safe to call
// repeatedly — this just does that, instead of leaving the one useful
// invocation stranded at process boot.
// A package variable, not a literal, so a test can shrink it instead of
// waiting out a real 20s tick to prove the sweep actually fires.
var reclaimSweepInterval = 20 * time.Second

// runReclaimSweep periodically re-runs recovery, gated on leadership the
// same way catchUpMissedRuns is: only one instance should be reclaiming
// expired leases at a time, and the scheduler already has the
// leader-election machinery to guarantee that. Runs until Stop closes
// stopReclaim.
func (s *Scheduler) runReclaimSweep() {
	defer close(s.reclaimDone)
	ticker := time.NewTicker(reclaimSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopReclaim:
			return
		case <-ticker.C:
			if !s.leader.IsLeader() {
				continue
			}
			if _, err := s.engine.RecoverNonTerminalRuns(); err != nil {
				common.SLog().Warn("reclaim sweep: recovery pass failed", "error", err)
			}
		}
	}
}

// catchUpAsNewLeader starts what was missed, once in each tenure as leader. A
// schedule that fires between two leaders is skipped by both: the one that
// went, and the one that does not lead yet. Who does not lead has tenure 0, and
// catchUpMissedRuns starts nothing then.
func (s *Scheduler) catchUpAsNewLeader(pipelines []store.PipelineOutline) {
	tenure := s.leader.FencingGeneration()
	if tenure == s.caughtUp {
		return
	}
	if err := s.catchUpMissedRuns(pipelines); err != nil {
		common.SLog().Warn("catch-up: missed runs are not started yet", "error", err)
		return // the next schedule sync tries again
	}
	s.caughtUp = tenure
}

// catchUpMissedRuns checks each scheduled pipeline's last run vs its schedule.
// If a run was missed during downtime, triggers it now.
//
// Gated on leadership (Tnsor-Labs/brokoli#10): a standby instance must not
// independently fire the same missed-run dispatch a concurrently-booting
// leader (or the leader that never went down at all) already owns. Checked
// both up front (cheap early exit for the common non-leader case) and
// again on every loop iteration below, since a long pipeline list could in
// principle take long enough for this instance's lease to lapse mid-pass.
func (s *Scheduler) catchUpMissedRuns(pipelines []store.PipelineOutline) error {
	if !s.leader.IsLeader() {
		common.SLog().Debug("catch-up skipped: not leader")
		return nil
	}
	var scheduled []string
	for _, p := range pipelines {
		if p.Enabled && !p.Draft && p.Schedule != "" {
			scheduled = append(scheduled, p.ID)
		}
	}
	// A run that was skipped counts: its tick was not missed.
	latest, err := s.store.ListRecentRunsByPipelineIDs(scheduled, 1)
	if err != nil {
		return fmt.Errorf("read the last runs: %w", err)
	}
	for _, p := range pipelines {
		if !p.Enabled || p.Draft || p.Schedule == "" {
			continue
		}
		// Re-check leadership on every iteration, not just once up front:
		// a long pipeline list could take long enough for this instance's
		// lease to lapse and a new leader to be elected mid-loop, and we
		// must stop dispatching the moment that happens rather than
		// racing the new leader's own catch-up pass over the same
		// pipelines still left in this loop.
		if !s.leader.IsLeader() {
			common.SLog().Info("catch-up stopped mid-pass: leadership lost")
			return nil
		}

		// Parse the cron schedule
		parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
		sched, err := parser.Parse(p.Schedule)
		if err != nil {
			continue
		}

		// Wrap with timezone if configured
		var schedule cron.Schedule = sched
		if p.ScheduleTimezone != "" {
			if loc, lerr := time.LoadLocation(p.ScheduleTimezone); lerr == nil {
				schedule = &tzCronSchedule{inner: sched, loc: loc}
			}
		}

		// Opted-in pipelines (ADR-028 phase 2): one run per missed
		// interval instead of the single-shot below.
		if p.Catchup {
			s.catchUpPerInterval(p, schedule)
			continue
		}

		// Without a run there is nothing to catch up on: a first deploy
		// must not start everything it registers.
		if len(latest[p.ID]) == 0 || latest[p.ID][0].StartedAt == nil {
			continue
		}
		last := latest[p.ID][0]

		// Find when the schedule should have fired after the last run
		now := time.Now().UTC()
		nextExpected := schedule.Next(*last.StartedAt)

		// If the expected fire time is in the past (we missed it), and it's been less than 24h
		if nextExpected.Before(now) && now.Sub(nextExpected) < 24*time.Hour {
			common.SLog().Info("catch-up: pipeline missed scheduled run, triggering now",
				common.PipelineAttr(p.ID), "pipeline_name", p.Name, "expected_at", nextExpected)
			// The run fires now, but its interval is the MISSED tick's
			// (ADR-028): [previous tick before it, nextExpected). That is
			// what makes the catch-up run process the slice it was owed
			// rather than whatever is current -- and the dispatch
			// uniqueness makes racing a concurrently-booting leader's own
			// catch-up pass a quiet no-op instead of a duplicate.
			missed := nextExpected
			go func(pid string, sched cron.Schedule, tick time.Time) {
				opts := RunOptions{
					Trigger: models.RunTriggerScheduled,
					// #241: nobody pressed anything; the cron tick did.
					TriggeredBy: &models.RunAttribution{Kind: models.RunTriggerKindSchedule},
				}
				if start, ok := prevTick(sched, tick); ok {
					t0, t1 := start, tick
					opts.DataIntervalStart, opts.DataIntervalEnd = &t0, &t1
				}
				_, err := s.engine.RunPipelineOpts(pid, opts)
				if errors.Is(err, store.ErrDuplicateScheduledRun) {
					common.SLog().Debug("catch-up already dispatched elsewhere", common.PipelineAttr(pid))
					return
				}
				if err != nil {
					common.SLog().Error("catch-up run failed", common.PipelineAttr(pid), "error", err)
				}
			}(p.ID, schedule, missed)
		}
	}
	return nil
}

// catchUpMaxIntervals bounds one opted-in catch-up pass per pipeline.
// Unlike backfill's cap this one truncates rather than refuses -- catch-up
// is unattended, there is no caller to hand a refusal to -- and it keeps
// the NEWEST intervals, because a capped catch-up must still land the
// pipeline current. The dropped older slices are logged with their range
// (no silent caps) and stay reachable through an explicit backfill. A
// variable so tests can shrink it.
var catchUpMaxIntervals = 50

// catchUpPerInterval is the opted-in (pipeline.catchup) half of
// catchUpMissedRuns: enumerate every complete interval the schedule owed
// between the last processed slice and now, and dispatch one run per
// interval, oldest first, sequentially. Runs carry trigger "scheduled" --
// they ARE the scheduled runs that never fired -- so the scheduled-dispatch
// unique index collapses races against a concurrently-booting leader's own
// pass into quiet no-ops.
func (s *Scheduler) catchUpPerInterval(p store.PipelineOutline, sched cron.Schedule) {
	// A pipeline that has never run is owed nothing: same first-deploy
	// rule as the single-shot path, otherwise enabling catchup on a brand
	// new pipeline would immediately replay history nobody asked for.
	runs, err := s.store.ListRunsByPipeline(p.ID, 50)
	if err != nil || len(runs) == 0 {
		return
	}

	// The anchor is the newest DataIntervalEnd on record -- "the last
	// slice that was processed" -- so catch-up continues the interval
	// chain rather than re-deriving it from wall clocks. Runs from before
	// phase 1 (or manual runs only) have no interval; fall back to the
	// newest StartedAt, which is what the single-shot path anchors on.
	var anchor time.Time
	for _, r := range runs {
		if r.DataIntervalEnd != nil && r.DataIntervalEnd.After(anchor) {
			anchor = *r.DataIntervalEnd
		}
	}
	if anchor.IsZero() {
		for _, r := range runs { // newest first
			if r.StartedAt != nil {
				anchor = *r.StartedAt
				break
			}
		}
	}
	if anchor.IsZero() {
		return
	}

	now := time.Now().UTC()
	if lb := now.Add(-maxIntervalLookback); anchor.Before(lb) {
		common.SLog().Warn("catch-up lookback clamped to a year; older slices need an explicit backfill",
			common.PipelineAttr(p.ID), "anchor", anchor)
		anchor = lb
	}

	// Count the complete missed intervals first, so the cap can drop the
	// OLDEST ones without holding the whole list. An interval is missed
	// only when its END has passed; the one still in progress is cron's.
	total := 0
	for a := sched.Next(anchor.Add(-time.Nanosecond)); !a.IsZero(); {
		b := sched.Next(a)
		if b.IsZero() || b.After(now) {
			break
		}
		total++
		a = b
	}
	if total == 0 {
		return
	}
	skip := 0
	if total > catchUpMaxIntervals {
		skip = total - catchUpMaxIntervals
		common.SLog().Warn("catch-up cap truncated the oldest missed intervals; recover them with an explicit backfill",
			common.PipelineAttr(p.ID), "missed", total, "dispatching", catchUpMaxIntervals, "dropped_oldest", skip)
	}
	kept := make([][2]time.Time, 0, total-skip)
	i := 0
	for a := sched.Next(anchor.Add(-time.Nanosecond)); !a.IsZero(); {
		b := sched.Next(a)
		if b.IsZero() || b.After(now) {
			break
		}
		if i >= skip {
			kept = append(kept, [2]time.Time{a, b})
		}
		i++
		a = b
	}

	common.SLog().Info("catch-up: dispatching missed intervals",
		common.PipelineAttr(p.ID), "pipeline_name", p.Name, "intervals", len(kept),
		"first", kept[0][0], "last", kept[len(kept)-1][1])

	// Sequential, oldest first, joined to the engine's background group so
	// shutdown waits for the run in flight instead of orphaning it.
	s.engine.bg.Go(func() {
		for _, iv := range kept {
			if s.engine.closing() {
				return
			}
			if !s.leader.IsLeader() {
				common.SLog().Info("catch-up stopped mid-pipeline: leadership lost", common.PipelineAttr(p.ID))
				return
			}
			start, end := iv[0], iv[1]
			_, err := s.engine.RunPipelineOpts(p.ID, RunOptions{
				Trigger:           models.RunTriggerScheduled,
				TriggeredBy:       &models.RunAttribution{Kind: models.RunTriggerKindSchedule},
				DataIntervalStart: &start,
				DataIntervalEnd:   &end,
			})
			if errors.Is(err, store.ErrDuplicateScheduledRun) {
				common.SLog().Debug("catch-up interval already dispatched elsewhere",
					common.PipelineAttr(p.ID), "interval_start", start)
				continue
			}
			if err != nil {
				// A failed slice does not stop the rest, same rule as
				// backfill: slices are independent units of work and the
				// failure is recorded on its run.
				common.SLog().Error("catch-up run failed",
					common.PipelineAttr(p.ID), "interval_start", start, "error", err)
			}
		}
	})
}

// Stop gracefully stops the scheduler.
//
// Stop returns when called after a Start that failed, and when called
// again. serve logs a failed Start and carries on with Stop deferred;
// Stop used to wait for loops that failed Start never launched, so
// shutdown hung until the process was killed, and a second Stop panicked
// closing a closed channel.
func (s *Scheduler) Stop() {
	s.stopOnce.Do(s.stop)
}

func (s *Scheduler) stop() {
	close(s.stopReclaim)
	s.stopWaits()
	if !s.loopsStarted.Load() {
		<-s.cron.Stop().Done()
		return
	}
	<-s.reclaimDone // wait for the sweep goroutine to actually exit
	// The sync loop shares the stop channel but was never joined, and an
	// unjoined goroutine outliving Stop is exactly how the -race suite
	// caught one test's leftover sync loop reading scheduleSyncInterval
	// while the next test wrote it -- the package-level-override disease
	// TestRecoverNonTerminalRuns' grace period had (#358), one goroutine
	// over. Stop now means stopped.
	<-s.syncDone
	<-s.waitDone
	ctx := s.cron.Stop()
	<-ctx.Done() // wait for running jobs to finish
}

// Register adds or updates a cron schedule for a pipeline.
// scheduleTimezone is optional — if empty, UTC is used.
func (s *Scheduler) Register(pipelineID, pipelineName, schedule, scheduleTimezone string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if e, ok := s.entries[pipelineID]; ok {
		// The regular sync comes here with every pipeline. An entry that is
		// taken out and put back would miss a tick in between, and each one
		// makes cron sort all of them again.
		if e.schedule == schedule && e.timezone == scheduleTimezone {
			e.name = pipelineName
			s.entries[pipelineID] = e
			return nil
		}
		s.cron.Remove(e.id)
		delete(s.entries, pipelineID)
	}

	// Parse timezone
	loc := time.UTC
	if scheduleTimezone != "" {
		parsed, err := time.LoadLocation(scheduleTimezone)
		if err == nil {
			loc = parsed
		} else {
			log.Printf("WARNING: invalid schedule timezone %q for pipeline %s, falling back to UTC", scheduleTimezone, pipelineName)
		}
	}

	// Parse cron expression and wrap with timezone
	parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	cronSchedule, err := parser.Parse(schedule)
	if err != nil {
		return fmt.Errorf("parse cron: %w", err)
	}
	var tzSched cron.Schedule = cronSchedule
	if loc != time.UTC {
		tzSched = &tzCronSchedule{inner: cronSchedule, loc: loc}
	}

	pid := pipelineID // capture for closure
	entryID := s.cron.Schedule(tzSched, cron.FuncJob(func() {
		// Leadership gate (Tnsor-Labs/brokoli#10): every instance still
		// registers this cron entry (so Status()/NextRun() report the same
		// schedule everywhere — see catchUpMissedRuns' doc comment above
		// for why standbys still need to hold entries ready), but only the
		// current leader is allowed to actually dispatch. Standbys log and
		// skip on every tick they're not leader, which is a normal,
		// expected, non-error condition — not logged as a warning.
		if !s.leader.IsLeader() {
			common.SLog().Debug("scheduled fire skipped: not leader", common.PipelineAttr(pid))
			return
		}
		common.SLog().Info("scheduled run triggered", common.PipelineAttr(pid))
		opts := s.scheduledRunOptions(pid, tzSched) // of this tick, also if it has to wait
		if err := whenReachable(s.waitCtx, common.PipelineAttr(pid), func() error { return s.store.Ping(s.waitCtx) }); err != nil {
			common.SLog().Error("scheduled run not started: the database is away", common.PipelineAttr(pid), "error", err)
			return
		}
		run, err := s.engine.RunPipelineOpts(pid, opts)
		if errors.Is(err, store.ErrDuplicateScheduledRun) {
			// The leader-failover race resolving correctly (ADR-028):
			// another instance fired this tick first and its run exists.
			// Losing the insert IS the design, not a failure.
			common.SLog().Debug("scheduled fire already dispatched elsewhere", common.PipelineAttr(pid))
			return
		}
		if err != nil {
			common.SLog().Error("scheduled run failed", common.PipelineAttr(pid), "error", err)
			return
		}
		if run != nil && run.Status == models.RunStatusBlocked {
			common.SLog().Warn("scheduled run blocked", common.PipelineAttr(pid), common.RunAttr(run.ID), "reason", run.Error)
		} else if run != nil {
			common.SLog().Info("scheduled run dispatched", common.PipelineAttr(pid), common.RunAttr(run.ID))
		}
	}))

	s.entries[pipelineID] = scheduled{id: entryID, name: pipelineName, schedule: schedule, timezone: scheduleTimezone}
	return nil
}

// scheduledRunOptions builds the provenance for a tick that just fired:
// trigger "scheduled" and the interval [previous tick, this tick).
//
// The activation instant comes from the cron entry's own Prev, which the
// library sets to the scheduled time before invoking the job -- exact even
// when the callback starts late. The fallback derives it from the clock,
// which is correct whenever the callback runs after its tick (always, in
// practice: timers fire at-or-after).
func (s *Scheduler) scheduledRunOptions(pipelineID string, sched cron.Schedule) RunOptions {
	opts := RunOptions{
		Trigger: models.RunTriggerScheduled,
		// #241: nobody pressed anything; the cron tick did.
		TriggeredBy: &models.RunAttribution{Kind: models.RunTriggerKindSchedule},
	}

	var tick time.Time
	s.mu.Lock()
	if e, ok := s.entries[pipelineID]; ok {
		tick = s.cron.Entry(e.id).Prev
	}
	s.mu.Unlock()
	if tick.IsZero() {
		if t, ok := prevTick(sched, time.Now().UTC()); ok {
			tick = t
		} else {
			return opts // no derivable tick: dispatch without an interval
		}
	}
	if start, ok := prevTick(sched, tick); ok {
		t0, t1 := start, tick
		opts.DataIntervalStart, opts.DataIntervalEnd = &t0, &t1
	}
	return opts
}

// Unregister removes the cron schedule for a pipeline.
func (s *Scheduler) Unregister(pipelineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if e, ok := s.entries[pipelineID]; ok {
		s.cron.Remove(e.id)
		delete(s.entries, pipelineID)
	}
}

// SyncPipeline updates the scheduler when a pipeline is saved.
// Call this after every pipeline update.
func (s *Scheduler) SyncPipeline(pipelineID, pipelineName, schedule string, enabled bool, scheduleTimezone string) {
	if enabled && schedule != "" {
		if err := s.Register(pipelineID, pipelineName, schedule, scheduleTimezone); err != nil {
			log.Printf("WARNING: failed to sync schedule for %s: %v", pipelineName, err)
		}
	} else {
		s.Unregister(pipelineID)
	}
}

// Status returns info about all active schedules, the next to fire first.
func (s *Scheduler) Status() []ScheduleInfo {
	return s.Upcoming(0, func(string) bool { return true })
}

// Upcoming is the schedules that fire next, of the pipelines that are wanted.
// There are at most limit of them, or all with 0.
func (s *Scheduler) Upcoming(limit int, wanted func(pipelineID string) bool) []ScheduleInfo {
	s.mu.Lock()
	infos := []ScheduleInfo{}
	next := make(map[cron.EntryID]time.Time, len(s.entries))
	for _, e := range s.cron.Entries() { // cron.Entry copies all of them for each one
		next[e.ID] = e.Next
	}
	for pid, e := range s.entries {
		if wanted(pid) {
			infos = append(infos, ScheduleInfo{PipelineID: pid, PipelineName: e.name, Schedule: e.schedule, NextRun: next[e.id]})
		}
	}
	s.mu.Unlock()
	slices.SortFunc(infos, func(a, b ScheduleInfo) int {
		if a.NextRun.IsZero() != b.NextRun.IsZero() { // never fires again
			return cmp.Compare(b.NextRun.Unix(), a.NextRun.Unix())
		}
		return cmp.Or(a.NextRun.Compare(b.NextRun), cmp.Compare(a.PipelineID, b.PipelineID))
	})
	if limit > 0 {
		infos = infos[:min(limit, len(infos))]
	}
	ids := make([]string, len(infos))
	for i, info := range infos {
		ids[i] = info.PipelineID
	}

	// One query, made after releasing s.mu: a firing schedule takes the
	// same lock, and one query per pipeline under it held every schedule
	// up for as long as the list took to read.
	latest, err := s.store.GetLatestRunsByPipelineIDs(ids)
	if err != nil {
		return infos
	}
	for i := range infos {
		if run := latest[infos[i].PipelineID]; run != nil && run.StartedAt != nil {
			infos[i].LastRun = run.StartedAt.UTC().Format(time.RFC3339)
		}
	}
	return infos
}

// NextRun returns the next scheduled run time for a pipeline, or zero time if not scheduled.
func (s *Scheduler) NextRun(pipelineID string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()

	if e, ok := s.entries[pipelineID]; ok {
		return s.cron.Entry(e.id).Next
	}
	return time.Time{}
}

// IsLeader reports whether this instance currently believes it is the
// scheduler leader — always true for the default NoopLeaderElector
// (single-instance/SQLite). Read-only callers (e.g. status endpoints) don't
// need this; it exists for api.PrometheusHandler and diagnostics, mirroring
// how engine.Engine exposes RunsTotal/RunsSucceeded/RunsFailed directly for
// that same handler to read at scrape time (Tnsor-Labs/brokoli#10 point 6).
func (s *Scheduler) IsLeader() bool { return s.leader.IsLeader() }

// LeaderFencingGeneration returns the fencing generation for this
// instance's current leadership tenure, 0 whenever IsLeader() is false —
// see store.LeaderElector.FencingGeneration for the full contract.
func (s *Scheduler) LeaderFencingGeneration() int64 { return s.leader.FencingGeneration() }

// LeaderAcquisitions, LeaderReleases, and LeaderElectionFailures are
// cumulative counters passed through from the underlying LeaderElector.
func (s *Scheduler) LeaderAcquisitions() int64     { return s.leader.Acquisitions() }
func (s *Scheduler) LeaderReleases() int64         { return s.leader.Releases() }
func (s *Scheduler) LeaderElectionFailures() int64 { return s.leader.ElectionFailures() }

// waitWatchInterval is the watcher's own tick; each park's next_poll_at
// respects its condition's poll_interval on top of this. A var so tests
// can shrink it.
var waitWatchInterval = 2 * time.Second

// runWaitWatcher is the triggerer (#399): one goroutine babysits every
// parked wait -- thousands of waits cost this loop, not thousands of run
// slots. Leader-gated like the cron ticks and the catch-up pass, so a
// multi-instance deployment does not double-poll; the wake claim
// (waiting -> running) makes even a gate mistake a no-op, not a double
// run.
func (s *Scheduler) runWaitWatcher() {
	defer close(s.waitDone)
	ticker := time.NewTicker(waitWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopReclaim:
			return
		case <-ticker.C:
		}
		if !s.leader.IsLeader() {
			continue
		}
		s.pollParkedWaits()
	}
}

const (
	// waitsAtOnce is how many due waits one tick looks at.
	waitsAtOnce = 1000
	// waitAsksAtOnce is how many of them ask another server at the same time.
	waitAsksAtOnce = 64
)

func (s *Scheduler) pollParkedWaits() {
	now := time.Now().UTC()
	due, err := s.store.ListDueParkedWaits(now, waitsAtOnce)
	if err != nil {
		common.SLog().Error("wait watcher: list due parks", "error", err)
		return
	}
	for _, w := range due {
		s.pollParkedWait(w, now)
	}
}

func (s *Scheduler) pollParkedWait(w models.ParkedWait, now time.Time) {
	run, err := s.store.GetRun(w.RunID)
	switch {
	case errors.Is(err, sql.ErrNoRows) || err == nil && isTerminalRunStatus(run.Status):
		_, _ = s.store.DeleteParkedWait(w.RunID) // left over from a crash
		return
	case err != nil:
		common.SLog().Warn("wait watcher: read the run", common.RunAttr(w.RunID), "error", err)
		return
	case run.Status != models.RunStatusWaiting:
		// It has been woken, or is about to wait: parkRun writes the
		// record first. Nothing else wakes it, so the record stays.
		return
	}
	var cond waitCondition
	if err := json.Unmarshal([]byte(w.Condition), &cond); err != nil {
		s.engine.TimeoutParkedRun(w, now) // unparseable = unwakeable; fail it visibly
		return
	}
	switch {
	case now.After(w.ExpiresAt) && cond.Type != waitsForAny && cond.Type != waitsForTime:
		s.engine.TimeoutParkedRun(w, now)
	case run.CancelRequested:
		s.wake(w.RunID) // so that its steps stop what they started
	case cond.asksAServer():
		s.askAside(w, run, cond, now)
	case s.waitIsOver(run, cond):
		s.wake(w.RunID)
	default:
		s.lookAgain(w, now.Add(s.engine.lookAgainAfter(run, cond, time.Duration(w.PollInterval)*time.Millisecond)))
	}
}

// askAside checks a condition that another server answers, without holding up
// the other waits: one that hangs takes 15 seconds. The wait is due again after
// its interval, and is not asked for a second time while the first still runs.
func (s *Scheduler) askAside(w models.ParkedWait, run *models.Run, cond waitCondition, now time.Time) {
	again := time.Duration(w.PollInterval) * time.Millisecond
	defer func() { s.lookAgain(w, now.Add(again)) }()
	if _, asking := s.asking.LoadOrStore(w.RunID, nil); asking {
		return
	}
	select {
	case s.askSlots <- struct{}{}:
	default: // as many are asked for as may be
		s.asking.Delete(w.RunID)
		again = waitWatchInterval
		return
	}
	s.engine.goBG(func() {
		defer func() {
			<-s.askSlots
			s.asking.Delete(w.RunID)
		}()
		if s.waitIsOver(run, cond) {
			s.wake(w.RunID)
		}
	})
}

func (s *Scheduler) waitIsOver(run *models.Run, cond waitCondition) bool {
	met, err := waitConditionMet(s.waitCtx, s.store, run, cond)
	if err != nil {
		common.SLog().Warn("wait watcher: condition evaluation failed; treating as not met",
			common.RunAttr(run.ID), "condition", cond.Type, "error", err)
	}
	return met
}

func (s *Scheduler) wake(runID string) {
	s.engine.goBG(func() {
		if _, err := s.engine.WakeParkedRun(runID); err != nil {
			common.SLog().Error("wake parked run", common.RunAttr(runID), "error", err)
		}
	})
}

func (s *Scheduler) lookAgain(w models.ParkedWait, at time.Time) {
	if err := s.store.BumpParkedWait(w.RunID, at); err != nil {
		common.SLog().Warn("wait watcher: bump next poll", common.RunAttr(w.RunID), "error", err)
	}
}
