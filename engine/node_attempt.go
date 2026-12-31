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

// attemptRenewInterval is how often the claim on a running attempt is renewed.
// A var so a test can shrink it.
var attemptRenewInterval = store.DefaultRenewInterval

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
	// stopRenewing ends the renewal of the claim, and waits for one that is
	// under way: it must not come after the claim was given up.
	stopRenewing func()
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
		span: trace.SpanFromContext(context.Background()), stopRenewing: func() {},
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
	return a, nil
}

// persistStart stores the attempt as running, claims it and notes it in the
// run's history: all of it or nothing.
//
// The lease is short and is renewed while the attempt runs (execute). A
// process that died stops renewing it, so recovery can take the attempt over
// within seconds, whatever the node's own timeout is.
func (a *nodeAttempt) persistStart(woken bool) error {
	r, node := a.r, a.node
	leases, _ := r.store.(store.ExecutionAttemptStore)
	var fence int64
	if err := r.storeWithEvent(a.event(models.AttemptStarted, models.RunEventPayload{
		Status:    models.RunStatusRunning,
		StartedAt: a.record.StartedAt,
		ReadyAt:   a.record.ReadyAt,
		QueueMs:   a.record.QueueMs,
		TraceID:   a.record.TraceID,
		SpanID:    a.record.SpanID,
	}), func(tx *sql.Tx) error {
		save := r.store.CreateNodeRunTx
		if woken {
			save = r.store.UpdateNodeRunTx
		}
		if err := save(tx, a.record); err != nil || leases == nil {
			return err
		}
		var err error
		fence, err = r.startAttemptTx(tx, leases, &models.ExecutionAttempt{RunID: r.run.ID, NodeID: node.ID, Attempt: a.number, IdempotencyKey: a.key})
		return err
	}); err != nil {
		return fmt.Errorf("persist node attempt for %s (attempt %d): %w", node.Name, a.number, err)
	}
	a.leases, a.fence = leases, fence
	return nil
}

// startAttemptTx claims an attempt for this runner and returns the generation
// it is held under.
func (r *Runner) startAttemptTx(tx *sql.Tx, leases store.ExecutionAttemptStore, attempt *models.ExecutionAttempt) (int64, error) {
	fence, claimed, err := leases.StartAttemptTx(tx, attempt, r.instanceID, store.DefaultLeaseDuration)
	if err == nil && !claimed {
		err = errors.New("the attempt has ended or somebody else runs it")
	}
	return fence, err
}

// startAttempt starts the attempt of one part of a node: a page, a partition.
func (r *Runner) startAttempt(leases store.ExecutionAttemptStore, nodeID, instanceKey string, number int) (fence int64, err error) {
	err = r.store.WithTx(func(tx *sql.Tx) error {
		var err error
		fence, err = r.startAttemptTx(tx, leases, &models.ExecutionAttempt{
			RunID: r.run.ID, NodeID: nodeID, InstanceKey: instanceKey, Attempt: number,
			IdempotencyKey: fmt.Sprintf("%s:%s:%s:%d", r.run.ID, nodeID, instanceKey, number),
		})
		return err
	})
	return fence, err
}

// persistEnd stores how the attempt ended, in its record, in the run's
// history and in its claim, and what else belongs to its end: a crash cannot
// leave one without the others.
func (a *nodeAttempt) persistEnd(event models.RunEvent, to models.AttemptStatus, also ...func(*sql.Tx) error) error {
	a.stopRenewing()
	r, node := a.r, a.node
	var refused error
	if err := r.storeWithEvent(event, func(tx *sql.Tx) error {
		for _, store := range also {
			if err := store(tx); err != nil {
				return err
			}
		}
		if err := r.store.UpdateNodeRunTx(tx, a.record); err != nil {
			return err
		}
		if a.leases != nil {
			refused = a.leases.SettleAttemptTx(tx, r.run.ID, node.ID, "", a.number, a.fence, to, a.record.Error)
		}
		return nil
	}); err != nil {
		return errors.Join(err, refused) // a failed statement fails the ones after it
	}
	if refused != nil { // the record above is what counts
		r.log(node.ID, models.LogLevelWarning, "Failed to settle execution attempt %d as %s (harmless, the node's result is stored): %v", a.number, to, refused)
	}
	return nil
}

// stillRunningError is an attempt that timed out and did not stop. It is not
// retried: the retry would run beside it.
type stillRunningError struct{ timeout, grace time.Duration }

func (e *stillRunningError) Error() string {
	return fmt.Sprintf("node timed out after %s and was still running %s later, so it was not retried: a retry alongside it could write twice", e.timeout, e.grace)
}

// execute runs the node's work and records how long it took. The claim is
// renewed until the attempt has ended in the store: keeping a large output
// takes time too.
func (a *nodeAttempt) execute(in *nodeInputs, outputs *nodeOutputs, timeout time.Duration) (nodeExecutionResult, error) {
	if a.leases != nil {
		ctx, cancel := context.WithCancel(a.r.ctx)
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			a.r.renewAttemptLease(ctx, a.leases, a.node.ID, "", a.number, a.fence)
		}()
		a.stopRenewing = func() { cancel(); <-stopped }
	}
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
	// The wait for a slot (#398) is not the node running, so the timeout
	// starts after it.
	freeSlots, err := r.acquireConnectionSlots(r.ctx, a.node)
	if err != nil {
		if r.ctx.Err() != nil {
			err = ErrRunCancelled
		}
		return nodeExecutionResult{}, err
	}
	ctx, stop := context.WithTimeout(r.ctx, timeout)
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

// succeed hands on the output of a finished attempt and records it. The output
// comes first: a crash must not leave a node that is done and whose output is
// not there. An error means that this could not be done, and ends the node.
func (a *nodeAttempt) succeed(result nodeExecutionResult, in *nodeInputs, outputs *nodeOutputs) error {
	r, node := a.r, a.node
	r.saveNodeProfile(node.ID, result)
	a.countRows(result, in)
	shown, err := a.keepOutput(result, in, outputs)
	if err != nil {
		return errors.Join(err, a.fail(err))
	}
	if r.dryRun {
		if shown != nil {
			a.show(*shown)
		}
	} else if err := a.persistSuccess(result.condition, shown, r.provenanceOf(node.Node, outputs, in.edges, result)); err != nil {
		return errors.Join(err, a.fail(err))
	}
	crashAt(crashPointAfterNodeCompletionPersist, node.ID)
	a.endSpan(nil)
	if a.number > 0 {
		a.log(models.LogLevelInfo, nil, "Succeeded after %d retries", a.number)
	}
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

// persistSuccess stores the success with the preview and the provenance of what
// the node made. A node whose success is not stored is not done.
func (a *nodeAttempt) persistSuccess(decision *bool, shown *store.NodePreview, provenance *models.NodeProvenance) error {
	r, node := a.r, a.node
	a.record.Status = models.RunStatusSuccess
	var gap error
	save := func(tx *sql.Tx) error {
		if gap == nil {
			if gap = r.store.SaveNodeProvenanceTx(tx, provenance); gap != nil {
				return gap
			}
		}
		if shown != nil {
			if err := r.store.SaveNodePreviewTx(tx, r.run.ID, node.ID, *shown); err != nil {
				return a.previewError(err)
			}
		}
		return nil
	}
	end := func() error {
		return a.persistEnd(a.event(models.AttemptCompleted, models.RunEventPayload{
			Status:          models.RunStatusSuccess,
			RowCount:        a.record.RowCount,
			DurationMs:      a.record.DurationMs,
			RowsPerSec:      a.record.RowsPerSec,
			ConditionResult: decision,
		}), models.AttemptStatusCompleted, save)
	}
	err := end()
	if gap != nil {
		// Lineage does not decide whether a node is done, but a failed
		// statement undoes its transaction, so this is one without it.
		if err = end(); err == nil {
			r.noteLineageGap(lineageProvenance, node.ID, gap)
		}
	}
	switch {
	case err == nil:
		return nil
	case a.routes():
		return fmt.Errorf("persist successful condition %s with routing decision: %w", node.Name, err)
	default:
		return fmt.Errorf("persist successful node attempt for %s (attempt %d): %w", node.Name, a.number, err)
	}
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
	a.stopRenewing()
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
	if err := a.persistEnd(a.event(models.AttemptFailed, models.RunEventPayload{
		Status: models.RunStatusFailed, DurationMs: rec.DurationMs, Error: rec.Error,
	}), models.AttemptStatusFailed); err != nil {
		a.endSpan(err)
		return fmt.Errorf("node %s (%s) failed: %v; persist failed node attempt (attempt %d): %w", node.Name, node.ID, cause, a.number, err)
	}
	a.endSpan(cause)
	r.metrics.incrAttemptsFailed()
	common.SLog().Warn("node attempt failed",
		common.RunAttr(r.run.ID), common.NodeAttr(node.ID), common.AttemptAttr(a.number),
		"error", rec.Error, "duration_ms", rec.DurationMs)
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
