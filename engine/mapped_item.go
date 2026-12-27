package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/tracing"
	"github.com/Tnsor-Labs/brokoli/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// mappedItem is one item of a mapped node in one attempt of that node. An item
// has no attempts of its own: it is tried again when its node is.
type mappedItem struct {
	node    models.Node
	attempt int
	index   int
	total   int
	key     string // unique in the run
	remote  bool   // a worker runs it
}

// logItem logs a line about the item.
func (r *Runner) logItem(item mappedItem, level models.LogLevel, metadata map[string]string, format string, args ...any) {
	r.logWithTrace(item.node.ID, level, "", item.attempt, metadata, "expansion instance %d/%d (key=%s)%s",
		item.index+1, item.total, item.key, fmt.Sprintf(format, args...))
}

func (item mappedItem) metadata() map[string]string {
	return map[string]string{"instance_index": strconv.Itoa(item.index), "instance_key": item.key}
}

func (item mappedItem) instance(runID string, status models.RunStatus, began time.Time) *models.ExpansionInstance {
	return &models.ExpansionInstance{
		ID:            common.NewID(),
		RunID:         runID,
		NodeID:        item.node.ID,
		NodeAttempt:   item.attempt,
		InstanceIndex: item.index,
		InstanceKey:   item.key,
		Status:        status,
		StartedAt:     &began,
	}
}

func (item mappedItem) executionAttempt(runID string, status models.AttemptStatus) *models.ExecutionAttempt {
	return &models.ExecutionAttempt{
		RunID: runID, NodeID: item.node.ID, InstanceKey: item.key, Attempt: item.attempt,
		Status:         status,
		IdempotencyKey: fmt.Sprintf("%s:%s:%s:%d", runID, item.node.ID, item.key, item.attempt),
	}
}

// itemRecord is what the store keeps of a running item: its instance row, for
// the reader, and its execution attempt, which only one runner can hold.
type itemRecord struct {
	r        *Runner
	item     mappedItem
	instance *models.ExpansionInstance
	fencing  int64 // of the attempt this runner holds
	goesOn   bool  // it waited, and goes on under the same row

	// What the store can do; nil if it cannot.
	instances store.ExpansionInstanceStore
	attempts  store.ExecutionAttemptStore
	// both does the writes of an item in two transactions instead of six.
	// With many items those commits were most of what an item cost.
	both store.InstanceAttemptStore
}

// openItem records that item runs, and claims its attempt for as long as it may
// run.
func (r *Runner) openItem(item mappedItem, timeoutSec int) (*itemRecord, error) {
	rec := &itemRecord{r: r, item: item, instance: item.instance(r.run.ID, models.RunStatusRunning, time.Now().UTC())}
	waited, err := r.earlierItem(item.node, item.key)
	if err != nil {
		return nil, err
	}
	if waited != nil && waited.Status == models.RunStatusWaiting {
		// Also when the group was tried again meanwhile.
		rec.goesOn = true
		rec.instance.ID, rec.instance.StartedAt = waited.ID, waited.StartedAt
		waited.Status = models.RunStatusRunning
	}
	rec.instances, _ = r.store.(store.ExpansionInstanceStore)
	rec.attempts, _ = r.store.(store.ExecutionAttemptStore)
	rec.both, _ = r.store.(store.InstanceAttemptStore)
	// A local item is one call, so a lease that covers it needs no renewal. The
	// wait for a worker has no such bound: dispatchWorkOrder renews its lease.
	lease := time.Duration(timeoutSec)*time.Second + 30*time.Second
	if item.remote {
		lease = store.DefaultLeaseDuration
	}
	return rec, rec.claim(lease)
}

func (rec *itemRecord) claim(lease time.Duration) error {
	item, runID, holder := rec.item, rec.r.run.ID, rec.r.instanceID
	attempt := item.executionAttempt(runID, models.AttemptStatusQueued)
	refused := fmt.Errorf("claim execution attempt for expansion instance %d: already claimed or terminal", item.index)

	if rec.both != nil {
		fencing, claimed, err := rec.both.StartInstanceAttempt(rec.instance, attempt, holder, lease)
		if err != nil {
			return fmt.Errorf("start expansion instance %d: %w", item.index, err)
		}
		if !claimed {
			return refused
		}
		rec.fencing = fencing
		return nil
	}

	if rec.instances != nil {
		if err := rec.instances.CreateExpansionInstance(rec.instance); err != nil {
			return fmt.Errorf("persist expansion instance %d: %w", item.index, err)
		}
	}
	if rec.attempts == nil {
		return nil
	}
	if err := rec.r.store.WithTx(func(tx *sql.Tx) error {
		return rec.attempts.CreateExecutionAttemptTx(tx, attempt)
	}); err != nil {
		return fmt.Errorf("persist execution attempt for expansion instance %d: %w", item.index, err)
	}
	fencing, claimed, err := rec.attempts.ClaimAttempt(runID, item.node.ID, item.key, item.attempt, holder, lease)
	if err != nil {
		return fmt.Errorf("claim execution attempt for expansion instance %d: %w", item.index, err)
	}
	if !claimed {
		return refused
	}
	rec.fencing = fencing
	if err := rec.attempts.AckAttempt(runID, item.node.ID, item.key, item.attempt, holder, fencing); err != nil {
		return fmt.Errorf("ack execution attempt for expansion instance %d: %w", item.index, err)
	}
	return nil
}

// park records that the item waits, and lets go of its attempt, so that the
// woken run can claim it at once.
func (rec *itemRecord) park() error {
	if rec.instances == nil || rec.attempts == nil {
		return errors.New("this store cannot keep an item that waits")
	}
	rec.instance.Status = models.RunStatusWaiting
	if err := rec.instances.UpdateExpansionInstance(rec.instance); err != nil {
		return err
	}
	item := rec.item
	rec.r.parkedItems.Store(instanceRef{item.node.ID, item.key}, rec.instance)
	_, err := rec.attempts.RenewLease(rec.r.run.ID, item.node.ID, item.key, item.attempt, rec.r.instanceID, rec.fencing, 0)
	return err
}

// settle records how the item ended. The item has run, so a store that fails
// here changes nothing about its result.
func (rec *itemRecord) settle(rows int, failure error) {
	item, runID := rec.item, rec.r.run.ID
	rec.instance.Status, rec.instance.RowCount = models.RunStatusSuccess, rows
	if failure != nil {
		rec.instance.Status, rec.instance.Error = models.RunStatusFailed, failure.Error()
	}
	var instanceErr, attemptErr error
	if rec.both != nil {
		instanceErr, attemptErr = rec.both.SettleInstanceAttempt(rec.instance, item.key, rec.fencing)
	} else {
		if rec.instances != nil {
			instanceErr = rec.instances.UpdateExpansionInstance(rec.instance)
		}
		switch {
		case rec.attempts == nil:
		case failure != nil:
			attemptErr = rec.attempts.FailAttempt(runID, item.node.ID, item.key, item.attempt, rec.fencing, failure.Error())
		default:
			// The server that takes a worker's result has done this already for
			// a remote item. Once more does nothing.
			attemptErr = rec.attempts.CompleteAttempt(runID, item.node.ID, item.key, item.attempt, rec.fencing)
		}
	}
	if instanceErr != nil {
		rec.r.log(item.node.ID, models.LogLevelWarning, "failed to persist the outcome of expansion instance %d: %v", item.index, instanceErr)
	}
	if attemptErr != nil {
		rec.r.log(item.node.ID, models.LogLevelWarning, "failed to settle the execution attempt of expansion instance %d: %v", item.index, attemptErr)
	}
}

// itemSpan starts the span of an item, which does nothing in a dry run.
func (r *Runner) itemSpan(ctx context.Context, item mappedItem) trace.Span {
	if r.dryRun {
		return trace.SpanFromContext(context.Background())
	}
	_, span := tracing.Tracer().Start(ctx, "brokoli.node.expansion_instance",
		trace.WithAttributes(
			attribute.String("run_id", r.run.ID),
			attribute.String("node_id", item.node.ID),
			attribute.Int("node_attempt", item.attempt),
			attribute.Int("instance_index", item.index),
			attribute.String("instance_key", item.key),
		))
	return span
}

// runMappedItem runs one item of a mapped node through exec and records it: its
// instance row, its execution attempt, its span and its log lines. exec gets
// the fencing generation of the attempt, for a worker that has to prove whose
// result it brings. timeoutSec is how long a local item may take.
func (r *Runner) runMappedItem(ctx context.Context, item mappedItem, timeoutSec int, exec func(ctx context.Context, fencing int64) (*common.DataSet, error)) (*common.DataSet, error) {
	began := time.Now()
	rec, err := r.openItem(item, timeoutSec)
	if err != nil {
		return nil, err
	}
	span := r.itemSpan(ctx, item)
	defer span.End()
	looksAgain := rec.goesOn && r.quietly()
	if !looksAgain {
		r.logItem(item, models.LogLevelInfo, item.metadata(), ": starting")
	}

	out, err := exec(ctx, rec.fencing)

	took := time.Since(began).Milliseconds()
	rec.instance.DurationMs = took
	if _, waits := errors.AsType[*WaitParkError](err); waits {
		parkErr := rec.park()
		if parkErr == nil {
			if !looksAgain {
				r.logItem(item, models.LogLevelInfo, nil, ": waiting")
			}
			return nil, err
		}
		err = fmt.Errorf("park expansion instance %d: %w", item.index, parkErr)
	}
	if err != nil {
		masked := r.masked(err)
		rec.settle(0, masked)
		span.RecordError(masked)
		span.SetStatus(codes.Error, masked.Error())
		r.logItem(item, models.LogLevelError, nil, " failed after %dms: %v", took, err)
		return nil, err
	}
	rows := rowCount(out)
	rec.settle(rows, nil)
	span.SetAttributes(attribute.Int("row_count", rows), attribute.Int64("duration_ms", took))
	span.SetStatus(codes.Ok, "")
	r.logItem(item, models.LogLevelInfo, nil, " completed: %d rows in %dms", rows, took)
	return out, nil
}

// recordReusedItem records an item that does not run because it succeeded in an
// earlier attempt of its node. Every attempt has a row for every item, so that
// its history is complete.
func (r *Runner) recordReusedItem(item mappedItem, out *common.DataSet) error {
	r.logItem(item, models.LogLevelInfo, item.metadata(), ": reusing the result from a prior attempt, not re-running")
	if attempts, ok := r.store.(store.ExecutionAttemptStore); ok {
		// Completed from the start, and with no fencing generation, because
		// nobody claimed it.
		if err := r.store.WithTx(func(tx *sql.Tx) error {
			return attempts.CreateExecutionAttemptTx(tx, item.executionAttempt(r.run.ID, models.AttemptStatusCompleted))
		}); err != nil {
			r.log(item.node.ID, models.LogLevelWarning, "failed to persist execution attempt for reused expansion instance %d: %v", item.index, err)
		}
	}
	instances, ok := r.store.(store.ExpansionInstanceStore)
	if !ok {
		return nil
	}
	instance := item.instance(r.run.ID, models.RunStatusSuccess, time.Now().UTC())
	instance.RowCount = rowCount(out)
	return instances.CreateExpansionInstance(instance)
}

// columnsOf returns the columns of one row, sorted: a row is a map, and what a
// script sees must be the same in every run.
func columnsOf(row common.DataRow) []string {
	return slices.Sorted(maps.Keys(row))
}

// rowDataset is the input of an item that takes its row as a dataset.
func rowDataset(row common.DataRow) *common.DataSet {
	return &common.DataSet{Columns: columnsOf(row), Rows: []common.DataRow{row}}
}

func emptyDataset() *common.DataSet {
	return &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}
}

func rowCount(ds *common.DataSet) int {
	if ds == nil {
		return 0
	}
	return len(ds.Rows)
}
