package cmd

import (
	"database/sql"
	"fmt"
	"log"
	"os"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/store"
)

// requireSharedQueueForMode refuses a split role (anything but "all") whose job
// queue is not shared across processes. Core alone has only the in-memory,
// single-process queue, on which a split role would accept runs that never
// execute (#1028). "all" always passes; a queue that does not mark itself
// process-local (the enterprise shared queue) passes too.
func requireSharedQueueForMode(mode string, jq extensions.JobQueue) error {
	if mode == "all" {
		return nil
	}
	if jq == nil {
		return fmt.Errorf("--mode %s needs a job queue shared across processes, but none is configured; core alone supports only --mode all. Enterprise distributed mode provides the shared queue", mode)
	}
	if _, local := jq.(extensions.ProcessLocalJobQueue); local {
		return fmt.Errorf("--mode %s needs a job queue shared across processes, but only the in-memory single-process queue is configured, on which runs would never execute. Use --mode all, or run enterprise distributed mode with a shared queue", mode)
	}
	return nil
}

// sqlArtifactDialect reports the SQL dialect engine.NewSQLArtifactStore
// needs for s, and whether s is a backend it supports at all — a type
// switch on the concrete store, not a URI re-parse, since s is already
// the constructed store.Store this process is using, not a connection
// string lying around to parse.
func sqlArtifactDialect(s store.Store) (string, bool) {
	switch s.(type) {
	case *store.PostgresStore:
		return "postgres", true
	case *store.SQLiteStore:
		return "sqlite", true
	default:
		return "", false
	}
}

// instanceDispatchEnabled reports whether single instances of a step also go to
// workers over the job queue (ADR-017). It is asked for and not assumed: a
// deployment that has a queue must not start to do so because of an update.
func instanceDispatchEnabled() bool {
	return os.Getenv("BROKOLI_INSTANCE_DISPATCH") == "1"
}

// wireCancelBroadcaster lets a cancel reach the process that runs the run.
// Every process sends and listens, with or without a job queue: an API process
// takes no jobs, and still cancels.
func wireCancelBroadcaster(eng *engine.Engine, ext *extensions.Registry) {
	if ext.CancelBroadcaster == nil {
		return
	}
	eng.CancelBroadcaster = ext.CancelBroadcaster
	if err := ext.CancelBroadcaster.SubscribeCancels(eng.CancelRelayedRun); err != nil {
		log.Printf("WARNING: run-cancel broadcaster subscription failed: %v (cross-instance cancels degraded)", err)
		return
	}
	log.Printf("Run-cancel broadcaster enabled (mode: %s)", RunMode)
}

// wireJobQueue connects eng to the queue that the roles of a deployment share.
// A single process ("all") has none.
func wireJobQueue(eng *engine.Engine, s store.Store, ext *extensions.Registry, mode string) error {
	if err := requireSharedQueueForMode(mode, ext.JobQueue); err != nil {
		return err
	}
	distributed := mode != "all"

	// A file step reads and writes on whichever worker it lands: harmless in
	// one process, a hazard with several (engine/file_storage.go).
	engine.SetDistributedWorkers(distributed)
	if w := engine.FileStorageWarning(); w != "" {
		log.Printf("WARNING: %s", w)
	}
	if !distributed {
		return nil
	}
	eng.JobQueue = ext.JobQueue
	log.Printf("Job queue enabled (mode: %s)", mode)

	// Accepted runs whose delivery got lost, such as with a restarted queue that
	// keeps nothing (#216). Every process may do it: a job is queued once by its
	// ID, and one worker claims the run.
	eng.StartPendingRedispatchSweep(engine.DefaultPendingRedispatchInterval, engine.DefaultPendingRedispatchGrace)
	log.Printf("Pending-run redispatch sweep enabled (interval %s, grace %s)",
		engine.DefaultPendingRedispatchInterval, engine.DefaultPendingRedispatchGrace)

	shareArtifacts(eng, s)

	// The same queue for single instances: the worker tells them apart by their
	// WorkOrder.
	if instanceDispatchEnabled() {
		eng.InstanceJobQueue = ext.JobQueue
		// This worker takes from the queue itself, so at least one worker has
		// the plugins of the runs it executes. The queue must keep a unit from
		// the workers that do not.
		if _, ok := ext.JobQueue.(extensions.CapabilityJobQueue); ok && mode == "worker" {
			eng.UnitJobQueue = ext.JobQueue
		}
		log.Printf("Instance-level remote dispatch enabled (mode: %s)", mode)
	}
	return nil
}

// shareArtifacts keeps artifacts in the database instead of on this machine's
// disk. A run that is resumed is taken by any worker, and the files of the
// first attempt are on the disk of another. What a worker then has on its own
// disk is scratch, which is removed when the run ends (#215).
func shareArtifacts(eng *engine.Engine, s store.Store) {
	dialect, ok := sqlArtifactDialect(s)
	if !ok {
		return
	}
	db, ok := s.RawDB().(*sql.DB)
	if !ok {
		return
	}
	artifacts, err := engine.NewSQLArtifactStore(db, dialect, os.Getenv("BROKOLI_ARTIFACT_DIR"))
	if err != nil {
		log.Printf("WARNING: SQL artifact store init failed, cross-pod artifact reads degraded: %v", err)
		return
	}
	eng.ArtifactStore = artifacts
	log.Printf("Artifact store: SQL-backed (%s), for cross-pod artifacts and terminal blob reclaim", dialect)
}
