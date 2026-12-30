package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/tracing"
	"github.com/Tnsor-Labs/brokoli/store"
)

// defaultNodeTimeout bounds one node attempt that sets no numeric
// "timeout". A var so a test can shrink it.
var defaultNodeTimeout = 30 * time.Minute

// maxAttemptStopGrace caps how long a timed-out attempt is given to
// stop before its node fails without a retry. The grace is the node's
// own timeout, up to this.
const maxAttemptStopGrace = 30 * time.Second

// attemptPolicy is how often a node is tried and how long a try may take.
type attemptPolicy struct {
	retries int
	backoff RetryConfig
	timeout time.Duration
}

func (r *Runner) attemptPolicyOf(node models.Node) attemptPolicy {
	p := attemptPolicy{
		backoff: RetryConfig{BackoffType: "exponential", BackoffBase: time.Second, BackoffMax: 60 * time.Second},
		timeout: defaultNodeTimeout,
	}
	if n, ok := node.Config["max_retries"].(float64); ok {
		p.retries = int(n)
	}
	if ms, ok := node.Config["retry_delay"].(float64); ok && ms > 0 {
		p.backoff.BackoffBase = time.Duration(ms) * time.Millisecond
	}
	if kind, ok := node.Config["retry_backoff"].(string); ok && kind != "" {
		p.backoff.BackoffType = kind
	}
	if seconds, ok := node.Config["timeout"].(float64); ok && seconds > 0 {
		p.timeout = time.Duration(seconds) * time.Second
	}
	if node.Type == models.NodeTypeWait && r.waitInPlace {
		// A wait in place ends on its own deadline. Its "timeout" is the
		// wait's duration string, not this numeric attempt timeout, so
		// without this every in-place wait was cut off at the default.
		if _, poll, waitTimeout, err := parseWaitCondition(node); err == nil {
			p.timeout = waitTimeout + poll + time.Minute
		}
	}
	return p
}

// waitForRetry announces retry number attempt and waits out its delay.
func (r *Runner) waitForRetry(node models.Node, attempt int, policy attemptPolicy, cause error) error {
	delay := ComputeBackoff(policy.backoff, attempt)
	r.logWithTrace(node.ID, models.LogLevelWarning, "", attempt, nil,
		"Retry %d/%d in %v (%s backoff)", attempt, policy.retries, delay, policy.backoff.BackoffType)
	r.emit(models.Event{
		Type: models.EventNodeStarted, RunID: r.run.ID, NodeID: node.ID,
		Status: "retrying", Error: fmt.Sprintf("retry %d/%d", attempt, policy.retries),
	})
	if !r.dryRun {
		r.appendEvent(models.RunEvent{
			RunID: r.run.ID, NodeID: node.ID, Attempt: &attempt, EventType: models.RetryScheduled,
			Payload: models.RunEventPayload{Error: cause.Error(), BackoffMs: delay.Milliseconds()},
		})
	}
	select {
	case <-time.After(delay):
		return nil
	case <-r.ctx.Done():
		return errors.New("cancelled during retry wait")
	}
}

// nodeAttempt is one try at running a node: its record, its lease and its
// span. beginAttempt makes it, execute runs it, and exactly one of succeed,
// park and fail ends it.
type nodeAttempt struct {
	r      *Runner
	node   preparedNode
	number int // from 0
	record *models.NodeRun
	// key tells an external executor that it was given this attempt before.
	key string
	// leases keeps the attempt's claim, and fence is the generation this
	// runner claimed it under. leases is nil in a preview, and for a store
	// without that capability (Tnsor-Labs/brokoli#90 M3).
	leases store.ExecutionAttemptStore
	fence  int64
	// span records nothing in a preview.
	span trace.Span
}

// beginAttempt records an attempt and claims it. Nothing outside the engine
// may be touched before the record is stored, so a failure here ends the
// node.
func (r *Runner) beginAttempt(node preparedNode, number int, readyAt time.Time) (*nodeAttempt, error) {
	startedAt := time.Now().UTC()
	a := &nodeAttempt{
		r: r, node: node, number: number,
		key:  nodeAttemptIdempotencyKey(r.run.ID, node.ID, number),
		span: trace.SpanFromContext(context.Background()),
		record: &models.NodeRun{
			ID: common.NewID(), RunID: r.run.ID, NodeID: node.ID, Attempt: number,
			Status: models.RunStatusRunning, StartedAt: &startedAt, ReadyAt: &readyAt,
			TraceID: r.traceID, SpanID: common.NewID(),
		},
	}
	parked, woken := r.parkedAttempts[node.ID]
	switch woken = woken && parked.Attempt == number; {
	case woken:
		// The same attempt goes on, so its record does too.
		a.record.ID, a.record.StartedAt = parked.ID, parked.StartedAt
		a.record.ReadyAt, a.record.QueueMs = parked.ReadyAt, parked.QueueMs
	case number == 0:
		a.record.QueueMs = startedAt.Sub(readyAt).Milliseconds()
	}

	crashAt(crashPointBeforeNodeAttemptCreate, node.ID)
	if !r.dryRun {
		if err := a.persistStart(woken); err != nil {
			return nil, err
		}
	}
	crashAt(crashPointAfterNodeAttemptCreate, node.ID)
	if !r.dryRun {
		_, a.span = tracing.Tracer().Start(r.ctx, "brokoli.node.attempt",
			trace.WithAttributes(
				attribute.String("run_id", r.run.ID),
				attribute.String("node_id", node.ID),
				attribute.Int("attempt", number),
			))
		r.metrics.incrAttemptsStarted()
		if number > 0 && !woken {
			r.metrics.incrAttemptsRetried()
		}
	}

	switch {
	case woken && r.quietly():
	case woken:
		a.log(models.LogLevelInfo, nil, "Going on with node: %s (%s)", node.Name, node.Type)
	case number == 0:
		a.log(models.LogLevelInfo, map[string]string{"queue_ms": fmt.Sprint(a.record.QueueMs)},
			"Starting node: %s (%s)", node.Name, node.Type)
	default:
		a.log(models.LogLevelInfo, nil, "Retry attempt %d for node: %s", number, node.Name)
	}

	if a.leases != nil {
		// Checked against the fence, like the claim: when it fails, someone
		// else holds the lease, and running anyway would run it twice.
		if err := a.leases.AckAttempt(r.run.ID, node.ID, "", number, r.instanceID, a.fence); err != nil {
			err = fmt.Errorf("ack execution attempt for %s (attempt %d): %w", node.Name, number, err)
			a.endSpan(err)
			return nil, err
		}
	}
	return a, nil
}

// persistStart stores the attempt as running and claims it. The record and
// the claim are created in one transaction, like a run and its place in the
// queue.
//
// The lease is short and is renewed while the attempt runs (execute). A
// process that died stops renewing it, so recovery can take the attempt over
// within seconds, whatever the node's own timeout is.
func (a *nodeAttempt) persistStart(woken bool) error {
	r, node := a.r, a.node
	leases, ok := r.store.(store.ExecutionAttemptStore)
	if !ok {
		store := r.store.CreateNodeRun
		if woken {
			store = r.store.UpdateNodeRun
		}
		if err := store(a.record); err != nil {
			return fmt.Errorf("persist node attempt for %s (attempt %d): %w", node.Name, a.number, err)
		}
	} else {
		if err := r.store.WithTx(func(tx *sql.Tx) error {
			store := r.store.CreateNodeRunTx
			if woken {
				store = r.store.UpdateNodeRunTx
			}
			if err := store(tx, a.record); err != nil {
				return err
			}
			return leases.CreateExecutionAttemptTx(tx, &models.ExecutionAttempt{
				RunID: r.run.ID, NodeID: node.ID, Attempt: a.number,
				Status: models.AttemptStatusQueued, IdempotencyKey: a.key,
			})
		}); err != nil {
			return fmt.Errorf("persist node attempt for %s (attempt %d): %w", node.Name, a.number, err)
		}
		fence, claimed, err := leases.ClaimAttempt(r.run.ID, node.ID, "", a.number, r.instanceID, store.DefaultLeaseDuration)
		if err != nil {
			return fmt.Errorf("claim execution attempt for %s (attempt %d): %w", node.Name, a.number, err)
		}
		if !claimed {
			// It was created a moment ago, so nobody else can have it.
			return fmt.Errorf("claim execution attempt for %s (attempt %d): already claimed or terminal", node.Name, a.number)
		}
		a.leases, a.fence = leases, fence
	}
	r.appendEvent(a.event(models.AttemptStarted, models.RunEventPayload{
		Status:    models.RunStatusRunning,
		StartedAt: a.record.StartedAt,
		ReadyAt:   a.record.ReadyAt,
		QueueMs:   a.record.QueueMs,
		TraceID:   a.record.TraceID,
		SpanID:    a.record.SpanID,
	}))
	return nil
}

// stillRunningError is an attempt that timed out and did not stop. It is not
// retried: the retry would run beside it.
type stillRunningError struct{ timeout, grace time.Duration }

func (e *stillRunningError) Error() string {
	return fmt.Sprintf("node timed out after %s and was still running %s later, so it was not retried: a retry alongside it could write twice", e.timeout, e.grace)
}

// execute runs the node's work and records how long it took.
func (a *nodeAttempt) execute(in *nodeInputs, outputs *nodeOutputs, timeout time.Duration) (nodeExecutionResult, error) {
	result, err := a.runWithTimeout(in, outputs, timeout)
	crashAt(crashPointAfterNodeExecutionBeforePersist, a.node.ID)
	a.record.DurationMs = time.Since(*a.record.StartedAt).Milliseconds()
	if err == nil {
		err = a.checkResult(result)
	}
	return result, err
}

// runWithTimeout runs the work in a goroutine of its own, so an attempt ends
// at its timeout or with the run, also when a handler does not watch its
// context.
func (a *nodeAttempt) runWithTimeout(in *nodeInputs, outputs *nodeOutputs, timeout time.Duration) (nodeExecutionResult, error) {
	r := a.r
	leaseCtx, release := context.WithCancel(r.ctx)
	defer release()
	if a.leases != nil {
		// Also while the attempt waits for a connection slot.
		go r.renewAttemptLease(leaseCtx, a.leases, a.node.ID, "", a.number, a.fence)
	}

	// The wait for a slot (#398) is not the node running, so the timeout
	// starts after it.
	freeSlots, err := r.acquireConnectionSlots(r.ctx, a.node)
	if err != nil {
		if r.ctx.Err() != nil {
			err = ErrRunCancelled
		}
		return nodeExecutionResult{}, err
	}
	ctx, stop := context.WithTimeout(leaseCtx, timeout)
	defer stop()

	type outcome struct {
		result nodeExecutionResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		// Freed here and not by the caller: a handler that outlives its
		// timeout still uses the connection.
		defer freeSlots()
		var o outcome
		// An unrecovered panic in any goroutine ends the process, and every
		// other run in it. Here it fails the attempt.
		defer func() {
			if rec := recover(); rec != nil {
				common.SLog().Error("node panicked", common.RunAttr(r.run.ID),
					"node", a.node.ID, "panic", fmt.Sprint(rec), "stack", string(debug.Stack()))
				o = outcome{err: fmt.Errorf("node %s panicked: %v", a.node.Name, rec)}
			}
			done <- o
		}()
		crashAt(crashPointBeforeNodeExecution, a.node.ID)
		o.result, o.err = a.dispatch(ctx, in, outputs)
	}()

	select {
	case o := <-done:
		return o.result, o.err
	case <-ctx.Done():
	}
	if r.ctx.Err() != nil {
		return nodeExecutionResult{}, ErrRunCancelled
	}
	// The attempt was told to stop, and may still be writing. Its retry
	// waits until it has stopped.
	grace := min(timeout, maxAttemptStopGrace)
	select {
	case o := <-done:
		err := fmt.Errorf("node timed out after %s", timeout)
		if _, ok := errors.AsType[*startedOnceError](o.err); ok {
			err = &startedOnceError{err}
		}
		return nodeExecutionResult{}, err
	case <-time.After(grace):
		return nodeExecutionResult{}, &stillRunningError{timeout, grace}
	}
}

// dispatch picks the way this node runs. The gate on the node's type is
// checked here, where every way passes.
func (a *nodeAttempt) dispatch(ctx context.Context, in *nodeInputs, outputs *nodeOutputs) (nodeExecutionResult, error) {
	r, node := a.r, a.node.Node
	if err := r.checkNodeTypeGate(node); err != nil {
		return nodeExecutionResult{}, err
	}
	// Work that can stay in the database does (ADR-023).
	pushed, handled, err := r.tryPushdown(node, in.table, a.number)
	refused := in.table.refusedBy(err)
	if !refused && (handled || err != nil) {
		return pushed, err
	}
	if in.table == nil {
		return a.runOn(ctx, in, outputs)
	}
	// This node cannot use the reference. Read the rows rather than run it
	// against nothing, which would report success having written zero.
	read, err := in.withRows(ctx, r, node, refused, outputs, a.number)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	result, err := a.runOn(ctx, read, outputs)
	result.inputRead = read
	if refused {
		result.pushedAbsorbed = in.table.Absorbed // whose work was done here
		result.pushedRowCount = int64(nodeRowCount(result.output, result.outputRef, read.data, read.ref))
	}
	return result, err
}

// runOn runs the node on the rows it was given.
func (a *nodeAttempt) runOn(ctx context.Context, in *nodeInputs, outputs *nodeOutputs) (nodeExecutionResult, error) {
	r, node := a.r, a.node.Node
	switch {
	case in.join != nil:
		return r.runJoinStreamed(ctx, node, in.join, outputs)
	case in.streamed:
		return r.runNodeStreamed(ctx, node, in, outputs, nodeTry{a.number, a.key, a.fence})
	default:
		return r.runNodeLogic(ctx, node, in, nodeTry{a.number, a.key, a.fence})
	}
}

// checkResult holds a result against what the node promised.
func (a *nodeAttempt) checkResult(result nodeExecutionResult) error {
	var columns []string
	switch {
	case result.output != nil:
		columns = result.output.Columns
	case result.outputRef != nil:
		columns = result.outputRef.Columns
	}
	if result.output != nil || result.outputRef != nil {
		if err := validateDatasetSchemaColumnsFromConfig(a.node.Config, columns); err != nil {
			return fmt.Errorf("validate dataset schema: %w", err)
		}
	}
	if a.routes() && result.condition == nil {
		return errors.New("condition node completed without a routing decision")
	}
	return nil
}

// routes reports whether this node's result decides which edges are taken.
func (a *nodeAttempt) routes() bool {
	return a.node.Type == models.NodeTypeCondition &&
		models.IRVersionAtLeast(a.r.pipe.IRVersion, models.ConditionalEdgesIRVersion)
}

// succeed records a finished attempt and hands on its output. An error means
// that this could not be done, and ends the node.
func (a *nodeAttempt) succeed(result nodeExecutionResult, in *nodeInputs, outputs *nodeOutputs) (err error) {
	r, node := a.r, a.node
	defer func() { a.endSpan(err) }()

	r.saveNodeProfile(node.ID, result.output, result.outputRef)
	a.countRows(result, in)
	a.record.Status = models.RunStatusSuccess
	if !r.dryRun {
		if err := a.persistSuccess(result.condition); err != nil {
			return err
		}
	}
	crashAt(crashPointAfterNodeCompletionPersist, node.ID)
	if a.number > 0 {
		a.log(models.LogLevelInfo, nil, "Succeeded after %d retries", a.number)
	}
	if err := a.keepOutput(result, in, outputs); err != nil {
		return err
	}
	// After the output is stored in every form: a node that returned rows in
	// memory has a digest only once they are spilled, and its consumer
	// records that digest.
	r.recordNodeProvenance(node.Node, outputs, in.edges, result)
	a.announceSuccess(result)
	return nil
}

func (a *nodeAttempt) countRows(result nodeExecutionResult, in *nodeInputs) {
	if result.inputRead != nil {
		in = result.inputRead
	}
	rows := 0
	for _, one := range result.ports {
		rows += nodeRowCount(one.output, one.outputRef, nil, nil)
	}
	if result.ports == nil {
		rows = nodeRowCount(result.output, result.outputRef, in.data, in.ref)
	}
	if result.pushedRowCount > 0 || len(result.pushedAbsorbed) > 0 {
		// Work done in the database has one count, the server's, and it is
		// the count of every node that took part (ADR-023).
		rows = int(result.pushedRowCount)
		a.r.creditAbsorbedNodes(result.pushedAbsorbed, result.pushedRowCount, a.node.ID)
	}
	a.record.RowCount = rows
	if ms := a.record.DurationMs; ms > 0 && rows > 0 {
		a.record.RowsPerSec = float64(rows) / (float64(ms) / 1000)
	}
}

// persistSuccess stores the success. A node whose success is not stored is
// not done.
func (a *nodeAttempt) persistSuccess(decision *bool) error {
	r, node := a.r, a.node
	completed := a.event(models.AttemptCompleted, models.RunEventPayload{
		Status:          models.RunStatusSuccess,
		RowCount:        a.record.RowCount,
		DurationMs:      a.record.DurationMs,
		RowsPerSec:      a.record.RowsPerSec,
		ConditionResult: decision,
	})
	if a.routes() {
		// The decision is only in the event, so it is stored with the
		// success or not at all.
		if err := r.store.WithTx(func(tx *sql.Tx) error {
			if err := r.store.UpdateNodeRunTx(tx, a.record); err != nil {
				return err
			}
			return r.store.AppendEventTx(tx, &completed)
		}); err != nil {
			return fmt.Errorf("persist successful condition %s with routing decision: %w", node.Name, err)
		}
		r.metrics.incrEventsAppended()
	} else {
		if err := r.store.UpdateNodeRun(a.record); err != nil {
			return fmt.Errorf("persist successful node attempt for %s (attempt %d): %w", node.Name, a.number, err)
		}
		r.appendEvent(completed)
	}
	if a.leases != nil {
		// Before crashPointAfterNodeCompletionPersist: a crash there must
		// not leave a live lease on a finished attempt, which recovery would
		// wait for. The record above is what counts, so this may fail.
		if err := a.leases.CompleteAttempt(r.run.ID, node.ID, "", a.number, a.fence); err != nil {
			r.log(node.ID, models.LogLevelWarning, "Failed to settle execution attempt %d as completed (node already succeeded; harmless — recovery reclaims it): %v", a.number, err)
		}
	}
	return nil
}

// announceSuccess tells the log, the page and the metrics.
func (a *nodeAttempt) announceSuccess(result nodeExecutionResult) {
	r, rec := a.r, a.record
	took := fmt.Sprintf("%dms", rec.DurationMs)
	if rec.DurationMs >= 1000 {
		took = fmt.Sprintf("%.1fs", float64(rec.DurationMs)/1000)
	}
	speed := ""
	if rec.RowsPerSec >= 1000 {
		speed = fmt.Sprintf(" (%.0fK rows/sec)", rec.RowsPerSec/1000)
	} else if rec.RowsPerSec > 0 {
		speed = fmt.Sprintf(" (%.0f rows/sec)", rec.RowsPerSec)
	}
	columns := ""
	if result.output != nil && len(result.output.Columns) > 0 {
		columns = fmt.Sprintf(", columns: [%s]", truncateList(result.output.Columns, 8))
	} else if result.outputRef != nil && len(result.outputRef.Columns) > 0 {
		columns = fmt.Sprintf(", columns: [%s]", truncateList(result.outputRef.Columns, 8))
	}
	a.log(models.LogLevelInfo, map[string]string{
		"duration_ms":  fmt.Sprint(rec.DurationMs),
		"row_count":    fmt.Sprint(rec.RowCount),
		"rows_per_sec": fmt.Sprintf("%.1f", rec.RowsPerSec),
		"queue_ms":     fmt.Sprint(rec.QueueMs),
	}, "Node completed: %d rows in %s%s%s", rec.RowCount, took, speed, columns)
	r.emit(models.Event{Type: models.EventNodeCompleted, RunID: r.run.ID, NodeID: a.node.ID, RowCount: rec.RowCount, DurationMs: rec.DurationMs})
	if !r.dryRun {
		r.metrics.incrAttemptsSucceeded()
		common.SLog().Info("node attempt succeeded",
			common.RunAttr(r.run.ID), common.NodeAttr(a.node.ID), common.AttemptAttr(a.number),
			"row_count", rec.RowCount, "duration_ms", rec.DurationMs)
	}
}

// park records a wait whose condition is not met yet (#399). It did not
// fail. The lease is dropped, so whoever wakes the run can claim the attempt
// without waiting for it to expire.
func (a *nodeAttempt) park(signal *WaitParkError) error {
	r := a.r
	a.record.Status = models.RunStatusWaiting
	if err := r.store.UpdateNodeRun(a.record); err != nil {
		err = fmt.Errorf("persist waiting node attempt: %w", err)
		a.endSpan(err)
		return err
	}
	if a.leases != nil {
		if _, err := a.leases.RenewLease(r.run.ID, a.node.ID, "", a.number, r.instanceID, a.fence, 0); err != nil {
			r.log(a.node.ID, models.LogLevelWarning, "Failed to drop parked attempt lease (wake may wait out the expiry): %v", err)
		}
	}
	if !signal.Condition.forStep() && !r.quietly() {
		a.log(models.LogLevelInfo, nil, "Waiting: condition %q not met; run parks (poll %s, deadline %s)",
			signal.Condition.Type, signal.Poll, signal.Deadline.Format(time.RFC3339))
	}
	a.span.End()
	return nil
}

// fail records a failed attempt. An error means that this could not be
// stored; the node is then not tried again, since the store can no longer be
// trusted to know what ran.
func (a *nodeAttempt) fail(cause error) error {
	r, node, rec := a.r, a.node, a.record
	rec.Status = models.RunStatusFailed
	rec.Error = r.redact(cause.Error())
	if r.dryRun {
		// The last attempt's error is the one that stands.
		r.recordDryRun(&DryRunNodeResult{NodeID: node.ID, Name: node.Name, Status: string(models.RunStatusFailed), Error: rec.Error})
		return nil
	}
	if err := r.store.UpdateNodeRun(rec); err != nil {
		a.endSpan(err)
		return fmt.Errorf("node %s (%s) failed: %v; persist failed node attempt (attempt %d): %w", node.Name, node.ID, cause, a.number, err)
	}
	r.appendEvent(a.event(models.AttemptFailed, models.RunEventPayload{
		Status: models.RunStatusFailed, DurationMs: rec.DurationMs, Error: rec.Error,
	}))
	a.endSpan(cause)
	r.metrics.incrAttemptsFailed()
	common.SLog().Warn("node attempt failed",
		common.RunAttr(r.run.ID), common.NodeAttr(node.ID), common.AttemptAttr(a.number),
		"error", rec.Error, "duration_ms", rec.DurationMs)
	if a.leases != nil {
		// As in persistSuccess, the record above is what counts.
		if err := a.leases.FailAttempt(r.run.ID, node.ID, "", a.number, a.fence, rec.Error); err != nil {
			r.log(node.ID, models.LogLevelWarning, "Failed to settle execution attempt %d as failed (node already marked failed; harmless — recovery reclaims it): %v", a.number, err)
		}
	}
	return nil
}

// mayRetry reports whether another attempt could end differently. A missing
// column, a rejected credential or a denied grant fails the same way each
// time, so a retry only delays the message.
func (a *nodeAttempt) mayRetry(cause error) bool {
	if _, ok := errors.AsType[*stillRunningError](cause); ok {
		return false
	}
	if _, ok := errors.AsType[*startedOnceError](cause); ok {
		a.log(models.LogLevelWarning, nil, "Not retrying: the task has started, and its bundle says that it must not run twice (effects: non_idempotent)")
		return false
	}
	if isNonRetryableDBError(cause) {
		a.log(models.LogLevelWarning, nil, "Not retrying: this failure will not clear on another attempt")
		return false
	}
	return true
}

// event is an entry about this attempt for the run's durable history.
func (a *nodeAttempt) event(kind models.RunEventType, payload models.RunEventPayload) models.RunEvent {
	payload.NodeRunID = a.record.ID
	number := a.number
	return models.RunEvent{RunID: a.r.run.ID, NodeID: a.node.ID, Attempt: &number, EventType: kind, Payload: payload}
}

func (a *nodeAttempt) log(level models.LogLevel, metadata map[string]string, format string, args ...any) {
	a.r.logWithTrace(a.node.ID, level, a.record.SpanID, a.number, metadata, format, args...)
}

func (a *nodeAttempt) endSpan(err error) {
	if err != nil {
		err = a.r.masked(err)
		a.span.RecordError(err)
		a.span.SetStatus(codes.Error, err.Error())
	} else {
		a.span.SetAttributes(attribute.Int("row_count", a.record.RowCount), attribute.Int64("duration_ms", a.record.DurationMs))
		a.span.SetStatus(codes.Ok, "")
	}
	a.span.End()
}
