package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/Tnsor-Labs/brokoli/api"
	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/drivers"
	"github.com/Tnsor-Labs/brokoli/store"
)

// worker takes jobs from the queue and runs them, as many at once as it has
// slots. A job holds its slot from before it is asked for until it is settled.
type worker struct {
	eng      *engine.Engine
	queue    extensions.JobQueue
	handlers map[string]extensions.JobHandler
	native   *nativeCapabilitySource
	runtimes []string // what the task runtimes on this machine can run
	slots    chan struct{}
	admitted time.Time // when the last job was asked for
}

// runWorker is `serve --mode worker`: it runs jobs until ctx ends, the process
// is told to stop, or the queue closes.
func runWorker(ctx context.Context, eng *engine.Engine, s store.Store, ext *extensions.Registry) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The platform's driver set, before the first run is taken: a
	// run pinned to one of them must find it here.
	if err := ensureManagedDrivers(ctx); err != nil {
		return fmt.Errorf("managed native drivers: %w", err)
	}
	AnnounceWorkerTrustAssumptions()
	go forwardEvents(eng, ext.EventBus)
	go func() {
		// For the liveness probe and metrics. A worker leads nothing, so there is
		// no /health/leader. It handles the stop signal by itself.
		srv := api.NewMinimalServer(port, s, eng, nil)
		srv.Host = host
		if err := srv.Start(); err != nil {
			log.Printf("Worker: health server error: %v", err)
		}
	}()
	// Last, after the jobs in flight have settled.
	defer func() {
		if err := ext.JobQueue.Close(); err != nil {
			log.Printf("Worker: close the job queue: %v", err)
		}
	}()

	_, slots := eng.GetQueueInfo()
	w := &worker{
		eng:      eng,
		queue:    ext.JobQueue,
		handlers: ext.JobHandlers,
		native:   newNativeCapabilities(),
		runtimes: engine.TaskCapabilities(),
		slots:    make(chan struct{}, slots),
	}
	log.Println("Worker mode: waiting for jobs...")
	w.run(ctx)
	return nil
}

// forwardEvents publishes the engine's events, so that the API processes can
// pass them to the browsers. Without a bus it only empties the channel, which
// the engine would otherwise wait for.
func forwardEvents(eng *engine.Engine, bus extensions.EventBus) {
	if bus == nil {
		for range eng.Events() {
		}
		return
	}
	log.Println("Worker: forwarding events to EventBus")
	for event := range eng.Events() {
		channel := "events:run"
		if event.OrgID != "" {
			channel = "events:org:" + event.OrgID
		}
		if data, err := json.Marshal(event); err == nil {
			bus.Publish(channel, data)
		}
	}
}

// run takes jobs until ctx ends, and then waits for those in flight, or until
// the queue closes.
func (w *worker) run(ctx context.Context) {
	for w.reserve(ctx) {
		var work func()
		var pause time.Duration
		job, err := w.next(ctx)
		switch {
		case ctx.Err() != nil && err != nil:
			// Stopped while it waited. A job that still arrives is left to recovery.
		case errors.Is(err, extensions.ErrQueueClosed):
			w.release()
			return
		case err != nil:
			log.Printf("Dequeue error: %v", err)
			pause = time.Second
		default:
			work, pause = w.plan(job)
		}
		if work == nil {
			w.release()
			sleep(ctx, pause)
			continue
		}
		go func() {
			defer w.release()
			work()
		}()
	}
	w.drain(ctx)
}

// reserve waits for a free slot, and for the memory to use it (ADR-018). It
// returns false when ctx has ended.
//
// Memory is a gate next to the number of slots: a worker that is short of it
// takes no job, however many slots are free. It also waits a moment after the
// last job, whose memory does not show yet.
func (w *worker) reserve(ctx context.Context) bool {
	for {
		admit, wait := admissionDecision(w.admitted)
		if admit {
			break
		}
		if !sleep(ctx, wait) {
			return false
		}
	}
	if ctx.Err() != nil {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case w.slots <- struct{}{}:
		w.admitted = time.Now()
		return true
	}
}

func (w *worker) release() { <-w.slots }

// next waits for a job. A queue cannot be told to stop waiting, so when ctx ends
// first its answer is dropped; the job in it, if any, is left to recovery.
func (w *worker) next(ctx context.Context) (extensions.RunJob, error) {
	type answer struct {
		job extensions.RunJob
		err error
	}
	answers := make(chan answer, 1)
	go func() {
		var a answer
		if q, ok := w.queue.(extensions.CapabilityJobQueue); ok {
			a.job, a.err = q.DequeueForCapabilities(w.capabilities)
		} else {
			a.job, a.err = w.queue.Dequeue()
		}
		answers <- a
	}()
	select {
	case <-ctx.Done():
		return extensions.RunJob{}, ctx.Err()
	case a := <-answers:
		return a.job, a.err
	}
}

func (w *worker) capabilities() []string {
	return append(workerCapabilities(w.eng, w.native.advertised()), w.runtimes...)
}

// plan decides what to do with a job. It returns the work, or nil for a job
// that is not for this worker and that it has settled, with how long to wait
// before the next one.
//
// The work is not stopped with the worker: it has the time that drain gives it.
func (w *worker) plan(job extensions.RunJob) (work func(), pause time.Duration) {
	if job.PipelineID == "" && job.WorkOrder == nil && job.Kind == "" {
		if job.ID != "" { // without one the queue only had nothing to give
			w.discard(job)
		}
		return nil, 0
	}
	if missing := drivers.MissingCapability(job.RequiredCapabilities, w.native.advertised()); missing != "" {
		return nil, w.giveBack(job, fmt.Errorf("worker does not advertise required capability %q", missing))
	}
	switch {
	case job.Kind != "" && job.Kind != engine.ResumedRunJob:
		// Not a pipeline run: its handler runs it, and the checks of a run do
		// not apply.
		handler := w.handlers[job.Kind]
		if handler == nil {
			return nil, w.giveBack(job, fmt.Errorf("worker has no handler for job kind %q", job.Kind))
		}
		log.Printf("Worker: executing %s job %s", job.Kind, job.ID)
		return func() { runKindJob(context.Background(), w.queue, handler, job) }, 0

	case job.WorkOrder != nil:
		// A single instance of a step (ADR-017). Its job has an ID of its own, and
		// not the run's.
		if !validInstanceJobIdentity(job) {
			log.Printf("Worker: rejecting invalid instance job identity: job=%q run=%q node=%q instance=%q", job.ID, job.RunID, job.NodeID, job.InstanceKey)
			w.discard(job)
			return nil, 0
		}
		log.Printf("Worker: executing instance %s of node %s (run %s)", job.InstanceKey, job.NodeID, job.RunID)
		return func() { w.runInstance(job) }, 0

	case job.ID == "" || job.ID != job.RunID:
		log.Printf("Worker: rejecting invalid job identity: job=%q run=%q", job.ID, job.RunID)
		w.discard(job)
		return nil, 0

	default:
		log.Printf("Worker: executing pipeline %s (run %s)", job.PipelineID, job.RunID)
		return func() { w.runPipeline(job) }, 0
	}
}

// discard settles a job that no worker can run.
func (w *worker) discard(job extensions.RunJob) {
	if job.ID == "" {
		return
	}
	if err := w.queue.Ack(job.ID); err != nil {
		log.Printf("Worker: reject invalid job %s: %v", job.ID, err)
	}
}

// giveBack returns a job to the queue for another worker. The queue may hand it
// straight back, so the pause keeps that from being a hot loop.
func (w *worker) giveBack(job extensions.RunJob, why error) (pause time.Duration) {
	log.Printf("Worker: returning job %s to the queue: %v", job.ID, why)
	if err := w.queue.Fail(job.ID, why); err != nil {
		log.Printf("Worker: release job %s: %v", job.ID, err)
	}
	return incompatibleJobBackoff
}

func (w *worker) runInstance(job extensions.RunJob) {
	stopRenewing := keepClaim(context.Background(), w.queue, job.ID)
	err := w.eng.ExecuteInstanceJob(job)
	stopRenewing()
	if err != nil {
		log.Printf("Worker: instance job failed: %v", err)
		if settleErr := w.queue.Fail(job.ID, err); settleErr != nil {
			log.Printf("Worker: fail instance job %s: %v", job.ID, settleErr)
		}
		return
	}
	if settleErr := w.queue.Ack(job.ID); settleErr != nil {
		log.Printf("Worker: ack instance job %s: %v", job.ID, settleErr)
		return
	}
	log.Printf("Worker: completed instance %s of node %s (run %s)", job.InstanceKey, job.NodeID, job.RunID)
}

// runPipeline runs a whole pipeline. A run that failed is a finished job: only
// one that never came to a run goes back to the queue.
func (w *worker) runPipeline(job extensions.RunJob) {
	stopRenewing := keepClaim(context.Background(), w.queue, job.ID)
	run, err := w.eng.ExecuteQueuedRun(job.RunID, job.PipelineID, job.Params)
	stopRenewing()
	if err != nil {
		log.Printf("Worker: run failed: %v", err)
	}
	if run == nil {
		if errors.Is(err, engine.ErrInvalidQueuedRun) {
			w.discard(job)
		} else if settleErr := w.queue.Fail(job.ID, err); settleErr != nil {
			log.Printf("Worker: fail job %s: %v", job.ID, settleErr)
		}
		return
	}
	if settleErr := w.queue.Ack(job.ID); settleErr != nil {
		log.Printf("Worker: ack job %s: %v", job.ID, settleErr)
		return
	}
	log.Printf("Worker: completed run %s with status %s", job.RunID, run.Status)
}

// drain waits for the jobs in flight, up to workerShutdownGracePeriod, which is
// what a pod's termination grace period buys. A job that needs longer is left to
// recovery, as it is after a hard kill.
func (w *worker) drain(ctx context.Context) {
	log.Printf("Worker: %v, draining in-flight jobs (up to %s)...", context.Cause(ctx), workerShutdownGracePeriod)
	if drainWorkerSlots(w.slots, cap(w.slots), workerShutdownGracePeriod) {
		log.Println("Worker: all in-flight jobs completed, shutting down cleanly")
	} else {
		log.Println("Worker: grace period expired with jobs still in-flight, abandoning to the recovery system")
	}
}

// sleep waits for d, and returns false when ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// incompatibleJobBackoff is how long a worker waits after returning a job it
// lacks a native driver for, before asking the queue for another.
const incompatibleJobBackoff = 2 * time.Second

// workerShutdownGracePeriod bounds how long --mode worker's dequeue loop
// waits for in-flight jobs to finish after receiving SIGINT/SIGTERM before
// giving up and returning anyway. Chosen to comfortably fit inside a
// Kubernetes pod's typical terminationGracePeriodSeconds (commonly 30s)
// with headroom for the SIGTERM-to-SIGKILL race: a job still running past
// this point is abandoned to the execution-attempt lease/recovery system
// (Tnsor-Labs/brokoli#6/#7/#9) rather than blocking shutdown indefinitely.
var workerShutdownGracePeriod = defaultWorkerDrainTimeout()

// defaultWorkerDrainTimeout resolves how long the dequeue loop waits for
// in-flight jobs on SIGTERM.
//
// 25 seconds fits inside Kubernetes' default 30s
// terminationGracePeriodSeconds, but it is far shorter than a real
// pipeline: measured on the lab cluster, a job of 56 seconds was
// abandoned by every graceful eviction — a KEDA scale-down, a node
// drain, an ordinary rolling deploy — and recovery then failed the run
// with "interrupted mid-execution" rather than retrying it. An
// autoscaling fleet therefore kills work every time it shrinks.
//
// BROKOLI_WORKER_DRAIN_TIMEOUT lets an operator match the window to
// their longest run. It only helps alongside a matching
// terminationGracePeriodSeconds — the kernel's SIGKILL is not
// negotiable — so the chart sets both from one value.
func defaultWorkerDrainTimeout() time.Duration {
	if v := os.Getenv("BROKOLI_WORKER_DRAIN_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
		if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
		// #nosec G706 -- the operator's own environment, quoted with %q
		log.Printf("WARNING: ignoring BROKOLI_WORKER_DRAIN_TIMEOUT=%q: expected a duration like 5m or a number of seconds", v)
	}
	return 25 * time.Second
}

// drainWorkerSlots waits for every in-flight worker job to finish, up to
// timeout, and reports whether it fully drained in time.
//
// It works by acquiring every slot in the workerSlots semaphore itself:
// each in-flight job holds exactly one slot for its duration (the dequeue
// loop above pushes a token before dispatching a job's goroutine; that
// goroutine pops it via `defer func() { <-workerSlots }()` when it
// finishes). Acquiring all `capacity` slots is therefore only possible once
// every currently in-flight job has released its own — the same trick a
// sync.WaitGroup.Wait() would give, reusing the semaphore that already
// exists rather than adding a second tracking mechanism.
//
// Extracted as a standalone function (rather than inlined in the dequeue
// loop) specifically so it's unit-testable without sending real OS signals
// to a running process.
func drainWorkerSlots(slots chan struct{}, capacity int, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		for range capacity {
			slots <- struct{}{}
		}
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// AnnounceWorkerTrustAssumptions logs the credentials this worker process
// holds beyond its own identity.
//
// Exported because there are two worker binaries and only one of them was
// saying this. The enterprise `worker` subcommand -- the API-only shape
// this whole line exists to distinguish -- could not print "holds no
// control-plane secrets", which is precisely the sentence that proves a
// deployment has moved off shared-store. A claim only the risky shape can
// make is not much of a signal.
//
// Each of these grants something that outlives one job and is not scoped
// to the work this worker was given: a database URL reads and writes every
// tenant's rows directly, and a signing secret mints any session including
// an administrative one. Named individually rather than as one line,
// because which of them is set is the difference between "inside our
// boundary" and "should never have been deployed there".
func AnnounceWorkerTrustAssumptions() {
	held := []struct{ env, grants string }{
		{"BROKOLI_DB_URL", "direct read/write access to every tenant's data"},
		{"BROKOLI_JWT_SECRET", "the ability to mint any session, including an administrative one"},
		{"BROKOLI_JWT_SECRET_ACCEPTED", "the ability to mint any session, including an administrative one"},
		{"BROKOLI_ENCRYPTION_KEY", "the ability to decrypt stored connection credentials"},
	}
	var found []struct{ env, grants string }
	for _, h := range held {
		if os.Getenv(h.env) != "" {
			found = append(found, h)
		}
	}
	if len(found) == 0 {
		log.Printf("Worker: holds no control-plane secrets; all state goes through the API")
		return
	}
	log.Printf("Worker: SHARED-STORE MODE. This process holds control-plane secrets:")
	for _, h := range found {
		log.Printf("Worker:   %s grants %s", h.env, h.grants)
	}
	log.Printf("Worker: this is safe only where the worker is inside the same trust boundary")
	log.Printf("Worker: as the control plane. Do not run it anywhere you would not run the database.")
}
