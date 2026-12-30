package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// remoteInstanceDispatchMargin is what the wait for a remote instance adds to
// the instance's own time limit, for the time it spends in the queue (ADR-017).
// A variable, so that a test need not wait that long.
var remoteInstanceDispatchMargin = 2 * time.Minute

// How often dispatchWorkOrder looks whether a remote instance has ended: soon
// at first, because a short one has, and then half as often each time until the
// second interval. Neither is the interval that keeps a lease alive: that one
// may be coarse, and here each tick is time that a finished result waits.
var (
	remoteInstanceInitialPollInterval = 25 * time.Millisecond
	remoteInstanceStatusPollInterval  = time.Second
)

// sendsItems reports whether this run sends the items of a mapped node to
// workers.
func (r *Runner) sendsItems() bool {
	_, ok := r.store.(store.ExecutionAttemptStore)
	return ok && r.instanceJobQueue != nil
}

// remoteTimeoutReason says why the wait for a remote instance ran out. It names
// the capabilities that the job needs: a queue gives it only to a worker that
// has all of them, so a missing one looks like no workers at all (#529). The
// attempt cannot tell a job that no worker took from one that ran for too long,
// because the dispatcher marks it as started itself.
func remoteTimeoutReason(instanceKey string, required []string, waited time.Duration) string {
	if len(required) == 0 {
		return fmt.Sprintf("remote instance dispatch for %s timed out waiting for a worker: no result within %s; check that a worker is running and connected", instanceKey, waited)
	}
	return fmt.Sprintf("remote instance dispatch for %s timed out waiting for a worker: no result within %s; only a worker advertising all of %s takes it, so check that one is running", instanceKey, waited, strings.Join(required, ", "))
}

// dispatchInstanceWorkOrderRemotely sends an item, a page, a partition or a
// task to the workers of this run: see dispatchWorkOrder.
func (r *Runner) dispatchInstanceWorkOrderRemotely(nodeID string, nodeAttempt int, instanceKey string, execFencingGen int64, workOrder *extensions.InstanceWorkOrder, timeoutSec int, extraCapabilities []string) (*common.DataSet, error) {
	return r.dispatchWorkOrder(r.instanceJobQueue, nodeID, nodeAttempt, instanceKey, execFencingGen, workOrder, timeoutSec, extraCapabilities)
}

// dispatchWorkOrder sends a work order to a queue, waits until its attempt has
// ended, and returns the output that the worker stored.
//
// The caller has claimed the attempt under execFencingGen. The worker claims
// nothing: it runs on behalf of that claim, which is renewed here while it
// does. extraCapabilities are what this order needs of a worker beyond what the
// run does.
func (r *Runner) dispatchWorkOrder(queue extensions.JobQueue, nodeID string, nodeAttempt int, instanceKey string, execFencingGen int64, workOrder *extensions.InstanceWorkOrder, timeoutSec int, extraCapabilities []string) (*common.DataSet, error) {
	execAttemptStore, ok := r.store.(store.ExecutionAttemptStore)
	if !ok {
		return nil, fmt.Errorf("dispatch instance %s remotely: store does not support execution attempts", instanceKey)
	}
	if r.artifactStore == nil {
		return nil, fmt.Errorf("dispatch instance %s remotely: no artifact store configured to read the result back from", instanceKey)
	}

	// A cancelled run sends no more work. The runner reports a cancel
	// without waiting for the goroutines dispatching instances, so a page
	// retry, partition or item can still reach this after it; enqueued,
	// the job would run on a worker in full and only then find the
	// attempt settled. The attempt is settled here instead, fenced like
	// the wait below.
	if r.ctx.Err() != nil {
		reason := fmt.Sprintf("pipeline cancelled before remote instance %s was dispatched", instanceKey)
		if failErr := execAttemptStore.FailAttempt(r.run.ID, nodeID, instanceKey, nodeAttempt, execFencingGen, reason); failErr != nil {
			r.log(nodeID, models.LogLevelWarning, "failed to settle cancelled remote instance %s: %v", instanceKey, failErr)
		}
		return nil, fmt.Errorf("%s", reason)
	}

	var err error
	if workOrder.Secrets, err = r.secretsIn(workOrder); err != nil {
		return nil, fmt.Errorf("prepare the work order for %s: %w", instanceKey, err)
	}
	needs := slices.Concat(r.requiredCapabilities, extraCapabilities)
	if workOrder.Config[inputAsKey] == inputAsTable { // which not every start of a run looks for
		needs = appendUniqueCapabilities(needs, []string{models.FeatureTaskTables})
	}
	if workOrder.InputPorts != nil || namedOutputs(workOrderTask(workOrder)) != nil {
		needs = appendUniqueCapabilities(needs, []string{models.FeatureTaskPortsV1})
	}
	idempotencyKey := fmt.Sprintf("%s:%s:%s:%d", r.run.ID, nodeID, instanceKey, nodeAttempt)
	job := extensions.RunJob{
		ID: common.NewID(), PipelineID: r.pipe.ID, RunID: r.run.ID, OrgID: r.pipe.OrgID, Tenant: tenantOf(r.pipe),
		NodeID: nodeID, InstanceKey: instanceKey, Attempt: nodeAttempt,
		IdempotencyKey: idempotencyKey, FencingGeneration: execFencingGen,
		EnqueuedAt:           time.Now().UTC(),
		RequiredCapabilities: needs,
		WorkOrder:            workOrder,
	}
	if err := queue.Enqueue(job); err != nil {
		return nil, fmt.Errorf("enqueue remote instance dispatch for %s: %w", instanceKey, err)
	}

	// See remoteInstanceDispatchMargin's own doc comment for the deadline.
	waitCtx, cancel := context.WithTimeout(r.ctx, time.Duration(timeoutSec)*time.Second+remoteInstanceDispatchMargin)
	defer cancel()
	go r.renewAttemptLease(waitCtx, execAttemptStore, nodeID, instanceKey, nodeAttempt, execFencingGen)

	// checkAttempt polls current status; ok=true means it returned a
	// terminal result (result/error already the return values), ok=false
	// means still queued/claimed/started — keep waiting.
	checkAttempt := func() (result *common.DataSet, err error, ok bool) {
		attempt, getErr := execAttemptStore.GetExecutionAttempt(r.run.ID, nodeID, instanceKey, nodeAttempt)
		if getErr != nil {
			r.log(nodeID, models.LogLevelWarning, "failed to poll remote instance %s status: %v", instanceKey, getErr)
			return nil, nil, false
		}
		switch attempt.Status {
		case models.AttemptStatusCompleted:
			ds, readErr := r.artifactStore.ReadArtifact(r.run.ID, nodeID, instanceKey)
			if readErr != nil {
				return nil, fmt.Errorf("remote instance %s completed but its result could not be read back: %w", instanceKey, readErr), true
			}
			return ds, nil, true
		case models.AttemptStatusFailed:
			if attempt.Error != "" {
				return nil, fmt.Errorf("%s", attempt.Error), true
			}
			return nil, fmt.Errorf("remote instance %s failed with no error detail", instanceKey), true
		}
		return nil, nil, false
	}

	// Check once immediately — a fast worker (or one whose report was
	// already in flight when this call started, e.g. a redelivered/retried
	// dispatch) should not wait out a full poll interval before its
	// already-available result is noticed.
	if result, err, ok := checkAttempt(); ok {
		return result, err
	}

	// Adaptive: start fast, double on each miss, settle at the ceiling.
	interval := min(remoteInstanceInitialPollInterval, remoteInstanceStatusPollInterval)
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-waitCtx.Done():
			reason := remoteTimeoutReason(instanceKey, job.RequiredCapabilities, time.Duration(timeoutSec)*time.Second+remoteInstanceDispatchMargin)
			if r.ctx.Err() != nil {
				reason = fmt.Sprintf("pipeline cancelled while waiting for remote instance %s", instanceKey)
			}
			// Fencing-checked: if the worker's report is already in flight
			// and lands right after this, its own settlement call loses
			// this race honestly (fencing mismatch) rather than silently
			// overwriting whatever this decided — the same safety net
			// every other settlement path in this ADR relies on.
			if failErr := execAttemptStore.FailAttempt(r.run.ID, nodeID, instanceKey, nodeAttempt, execFencingGen, reason); failErr != nil {
				r.log(nodeID, models.LogLevelWarning, "failed to settle timed-out remote instance %s: %v", instanceKey, failErr)
			}
			return nil, fmt.Errorf("%s", reason)
		case <-timer.C:
			if result, err, ok := checkAttempt(); ok {
				return result, err
			}
			interval = min(2*interval, remoteInstanceStatusPollInterval)
			timer.Reset(interval)
		}
	}
}
