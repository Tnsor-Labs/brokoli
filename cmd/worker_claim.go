package cmd

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
)

// runKindJob runs one job of a registered kind and settles it: acknowledged
// when the handler returns nil, returned to the queue when it cannot handle
// the job. Its claim is renewed while it runs, as a pipeline run's is.
func runKindJob(ctx context.Context, queue extensions.JobQueue, handler extensions.JobHandler, job extensions.RunJob) {
	stopRenewing := keepClaim(ctx, queue, job.ID)
	err := handler(ctx, job)
	stopRenewing()
	if err != nil {
		log.Printf("Worker: %s job %s could not be handled: %v", job.Kind, job.ID, err)
		if settleErr := queue.Fail(job.ID, err); settleErr != nil {
			log.Printf("Worker: fail %s job %s: %v", job.Kind, job.ID, settleErr)
		}
		return
	}
	if settleErr := queue.Ack(job.ID); settleErr != nil {
		log.Printf("Worker: ack %s job %s: %v", job.Kind, job.ID, settleErr)
		return
	}
	log.Printf("Worker: completed %s job %s", job.Kind, job.ID)
}

// validInstanceJobIdentity reports whether a WorkOrder-bearing job
// carries the identity the worker needs to settle it.
//
// A task node has no expansion semantics, so it dispatches ONE job whose
// identity is the whole-node attempt: (RunID, NodeID, "", Attempt). That
// empty instance key is the same convention the execution-attempt store
// and the data-plane blob endpoint already use for a node-level attempt,
// not a missing field.
//
// The instance-key requirement was written when every WorkOrder job was
// an expansion instance, which always has a non-empty derived key, and
// was never revisited when task dispatch arrived. The effect was that
// every remotely dispatched task node was rejected on arrival, the
// dispatcher waited out its full timeout, and the run failed with
// "timed out waiting for a worker" -- a message naming the symptom and
// hiding the cause entirely.
func validInstanceJobIdentity(job extensions.RunJob) bool {
	if job.ID == "" || job.RunID == "" || job.NodeID == "" {
		return false
	}
	if job.WorkOrder != nil && job.WorkOrder.NodeType == string(models.NodeTypeTask) {
		return true
	}
	return job.InstanceKey != ""
}

// jobClaimRenewInterval is how often a job's transport-level claim is
// renewed (extensions.JobQueueRenewer) while it is still being processed.
// Found live: RunPipeline (a whole-pipeline job) and a single dynamic-
// expansion instance (a WorkOrder job) can both legitimately run past
// RedisJobQueue's own default 30s visibility timeout, at which point
// another idle worker's XAUTOCLAIM correctly-per-Redis-semantics but
// wrongly-for-us steals the still-in-flight job's claim — the true
// owner's own eventual Ack/Fail then fails with "not claimed". A fixed
// interval well under any reasonable visibility timeout, not derived
// from one: this queue has no way to know what timeout another
// JobQueueRenewer implementation might use.
var jobClaimRenewInterval = 10 * time.Second

// keepClaim renews a job's claim until stop is called. Call stop before the job
// is settled: it waits for the last renewal, because one after that would touch
// a claim that is no longer ours. A queue whose claims do not expire needs none.
func keepClaim(ctx context.Context, queue extensions.JobQueue, jobID string) (stop func()) {
	renewer, ok := queue.(extensions.JobQueueRenewer)
	if !ok {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	var renewing sync.WaitGroup
	renewing.Go(func() { renewJobClaim(ctx, renewer, jobID) })
	return func() {
		cancel()
		renewing.Wait()
	}
}

// renewJobClaim periodically renews jobID's transport-level claim until
// ctx is cancelled — call cancel once the job's own processing returns,
// successfully or not, so this goroutine doesn't outlive it. A queue
// that doesn't implement extensions.JobQueueRenewer needs no renewal
// (nothing has a timeout to race), so callers should only start this
// after a successful type assertion.
func renewJobClaim(ctx context.Context, renewer extensions.JobQueueRenewer, jobID string) {
	ticker := time.NewTicker(jobClaimRenewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := renewer.RenewClaim(jobID); err != nil {
				log.Printf("Worker: renew claim for job %s: %v", jobID, err)
			}
		}
	}
}
