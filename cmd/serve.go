package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Tnsor-Labs/brokoli/api"
	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/drivers"
	"github.com/Tnsor-Labs/brokoli/pkg/identity"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
	"github.com/Tnsor-Labs/brokoli/pkg/runas"
	"github.com/Tnsor-Labs/brokoli/pkg/secrets"
	"github.com/Tnsor-Labs/brokoli/pkg/secretstore"
	"github.com/Tnsor-Labs/brokoli/pkg/tracing"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/web"
	"github.com/spf13/cobra"
)

var (
	host   string
	port   int
	dbPath string
	apiKey string
)

// RunMode controls which components this instance runs.
// "all" (default): API + Scheduler + Worker (single binary mode)
// "api": HTTP server + WebSocket only (enterprise distributed mode)
// "scheduler": Cron scheduler only (enterprise distributed mode)
// "worker": Pipeline executor only (enterprise distributed mode)
var RunMode = "all"

// Extensions is the plugin registry. Open source uses defaults.
// Enterprise binary overrides this before calling Execute().
var Extensions *extensions.Registry

// UIOverride allows the enterprise binary to provide its own UI assets.
// When set, this FS is used instead of the open source embedded UI.
var UIOverride fs.FS

var rootCmd = &cobra.Command{
	Use:   "brokoli",
	Short: "Brokoli — Data Orchestration Platform",
	Long:  "A data-aware orchestration engine with a minimalist UI. Built on top of BrokoliSQL.",
}

// SetVersion wires build-time version info (from main.go's ldflag vars)
// into the root command, which enables `brokoli --version` / `brokoli -v`.
// cobra auto-registers the flag when rootCmd.Version is non-empty.
//
// The custom template keeps the output parseable for scripts while
// still showing the commit/date a human would want at a glance:
//
//	brokoli v0.7.5 (abc123, 2026-04-13)
func SetVersion(version, commit, date string) {
	rootCmd.Version = version
	// The UI asks the server what it is running, via /api/system/info.
	api.SetBuildVersion(version)
	// And so does every endpoint this process calls out to, via the
	// User-Agent on outbound requests (#737).
	netguard.SetUserAgentVersion(version)
	rootCmd.SetVersionTemplate(fmt.Sprintf(
		"brokoli %s (%s, %s)\n", version, shortCommit(commit), date,
	))
}

// shortCommit trims a git SHA to 7 characters unless it's a sentinel
// value like "none" (no commit info at build time).
func shortCommit(c string) string {
	if len(c) < 7 || c == "none" {
		return c
	}
	return c[:7]
}

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the Brokoli server",
	RunE: func(cmd *cobra.Command, args []string) error {
		// Before anything runs user code: a deployment that asked for user
		// code to run as separate users must not start running it as root.
		if err := runas.Check(); err != nil {
			return err
		}
		// OpenTelemetry tracing (Tnsor-Labs/brokoli#11): a no-op unless an
		// operator explicitly sets BROKOLI_OTEL_EXPORTER=otlp, so this is a
		// no-behavior-change default for every existing deployment — see
		// pkg/tracing's package doc comment.
		tracingShutdown, err := tracing.Init(cmd.Context())
		if err != nil {
			log.Printf("WARNING: tracing init failed, continuing without export: %v", err)
			tracingShutdown = func(context.Context) error { return nil }
		}
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := tracingShutdown(shutdownCtx); err != nil {
				log.Printf("WARNING: tracing shutdown: %v", err)
			}
		}()

		syncPortEnvForSelfReferences(host, port)

		// Initialize extensions (community defaults unless overridden by enterprise binary)
		if Extensions == nil {
			Extensions = extensions.DefaultRegistry()
		}
		Extensions.Executors = withPluginManager(Extensions.Executors)
		if nodePath, reason := plugins.ResolveNode(">=20.0"); nodePath != "" {
			api.SetCodeRuntime(nodePath)
			log.Printf("code nodes: TypeScript enabled with Node %s", nodePath)
		} else {
			api.SetCodeRuntime("")
			log.Printf("code nodes: TypeScript unavailable: %s", reason)
		}
		license, _ := Extensions.License.Validate()
		log.Printf("Edition: %s", license.Edition)
		if license.Company != "" {
			log.Printf("Licensed to: %s", license.Company)
		}

		// After the store has closed (defers are LIFO), and so without a word
		// about the runs that the engine could not wait for: they are
		// interrupted, as recovery will find, and their scripts have not failed.
		defer codeexec.CloseGlobalPool()

		s, err := store.NewStore(dbPath)
		if err != nil {
			return fmt.Errorf("open database: %w", err)
		}
		defer s.Close()
		log.Printf("Database: %s", store.Describe(dbPath))
		warnIfSQLiteMultiInstanceRisk(dbPath, RunMode)
		if StoreHook != nil {
			if err := StoreHook(s); err != nil {
				return fmt.Errorf("set up the store: %w", err)
			}
		}

		// Let plugin source nodes resume incremental reads across runs by
		// persisting the cursor they return. Both built-in stores satisfy
		// the interface; a store that does not leaves StateStore nil and
		// the manager keeps its store-less behaviour (read from the start,
		// warn once). Executors registered before this command ran get the
		// store too. See Tnsor-Labs/brokoli#993.
		if css, ok := s.(plugins.ConnectorStateStore); ok {
			keepConnectorState(Extensions.Executors, css)
		}

		// Keep the server's own state out of reach of pipeline file
		// nodes, whatever BROKOLI_DATA_DIRS allows: the metadata database,
		// the encryption key that decrypts stored credentials, and the
		// JWT signing secret. The engine protects its artifact and
		// checkpoint directories itself.
		common.ProtectSQLiteDatabase(dbPath)
		common.ProtectServerPath(encryptionKeyPath(dbPath))
		common.ProtectServerPath(api.JWTSecretFilePath)

		eng := engine.NewEngine(s)
		// Native ADBC drivers load only in a one-shot `worker task` child of
		// this executable, so a faulty C driver cannot take the server down.
		eng.NativeADBCWorker = engine.NativeWorkerLauncher{DriverDir: drivers.DefaultDir()}
		nativeCapabilities := newNativeCapabilities()
		// Registered after s.Close so it runs before it (defers are LIFO):
		// the engine's background goroutines — trigger-mode dependency
		// fan-out in particular — write through the store, so they must be
		// drained before the store closes underneath them. This is the
		// production half of Tnsor-Labs/brokoli#94; before it, shutdowns
		// logged "database is closed" from goroutines that outlived
		// everything.
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := eng.Close(ctx); err != nil {
				log.Printf("Engine shutdown: %v", err)
			}
		}()

		// Adapt resource defaults to the container this process actually
		// landed in (GOMEMLIMIT from the cgroup ceiling, run concurrency
		// from available memory) — see memlimit.go. Must run before the
		// scheduler starts or the worker loop sizes workerSlots off
		// GetQueueInfo, so the adapted concurrency is what everything
		// downstream observes.
		applyAdaptiveResourceDefaults(eng.SetMaxConcurrentRuns)

		// Platform services (enterprise: trial checker, SLA checker, etc).
		//
		// Ordered before the startup recovery sweep below, and that
		// ordering is load-bearing: this is where the platform installs
		// its engine-level recovery hooks, and a sweep that runs first
		// runs without them. Boot is exactly when that matters — every
		// pod restart sweeps once, and a rolling deploy during live
		// traffic is precisely when runs are in flight on remote workers.
		// Nothing between here and the old call site touches
		// Extensions.Platform, so moving it up changes nothing else.
		if startPlatformServices(Extensions, RunMode, s, eng) {
			defer Extensions.Platform.StopServices()
		}

		// Recover runs a prior process left in a non-terminal status
		// (Tnsor-Labs/brokoli#9) — e.g. "running" because it was kill -9'd
		// mid-execution. Must happen before the scheduler starts firing new
		// runs and before any worker loop below begins pulling jobs, so
		// recovery never races a freshly dispatched run into being observed
		// mid-creation and misdiagnosed as orphaned.
		if _, err := eng.RecoverNonTerminalRuns(); err != nil {
			log.Printf("WARNING: startup recovery failed: %v", err)
		}

		// Scheduled run retention (Tnsor-Labs/brokoli#214): opt-in via
		// BROKOLI_RUN_RETENTION_DAYS; unset or 0 keeps runs forever,
		// exactly the old behavior. Safe on every instance concurrently —
		// the purge is one conditional bulk DELETE and artifact deletes
		// are idempotent.
		if v := os.Getenv("BROKOLI_RUN_RETENTION_DAYS"); v != "" {
			days, convErr := strconv.Atoi(v)
			switch {
			case convErr != nil || days < 0:
				// #nosec G706 -- the operator's own environment, quoted with %q
				log.Printf("WARNING: invalid BROKOLI_RUN_RETENTION_DAYS %q — retention disabled", v)
			case days > 0:
				eng.StartRunRetentionSweep(days, engine.DefaultRetentionSweepInterval)
				log.Printf("Run retention enabled: %d day(s), sweep every %s", days, engine.DefaultRetentionSweepInterval)
			}
		}

		// Wire the run-cancel broadcaster from extensions (enterprise
		// distributed mode). Every instance both broadcasts (CancelRun falls
		// back to it for runs it doesn't own) and subscribes (so a broadcast
		// reaches the instance that DOES own the run). Wired independently
		// of the job queue: an API pod in scheduler mode never dequeues jobs
		// but must still broadcast and receive cancels.
		if Extensions != nil && Extensions.CancelBroadcaster != nil {
			eng.CancelBroadcaster = Extensions.CancelBroadcaster
			if err := Extensions.CancelBroadcaster.SubscribeCancels(eng.CancelRelayedRun); err != nil {
				log.Printf("WARNING: run-cancel broadcaster subscription failed: %v (cross-instance cancels degraded)", err)
			} else {
				log.Printf("Run-cancel broadcaster enabled (mode: %s)", RunMode)
			}
		}

		// A split role (api, scheduler or worker) needs a job queue shared
		// across processes so the roles reach one another's runs. Core alone
		// has only the in-memory, single-process queue, on which a split role
		// accepts runs that then stay pending forever (#1028). Refuse to start
		// rather than log "Job queue enabled" and silently execute nothing.
		var jobQueue extensions.JobQueue
		if Extensions != nil {
			jobQueue = Extensions.JobQueue
		}
		if err := requireSharedQueueForMode(RunMode, jobQueue); err != nil {
			return err
		}

		// Wire job queue from extensions (enterprise distributed mode)
		distributed := Extensions != nil && Extensions.JobQueue != nil && RunMode != "all"

		// File nodes read and write whichever worker executes them. That is
		// unambiguous in a single process and a hazard once work is
		// dispatched to separate workers, so the engine is told which of the
		// two this is — see engine/file_storage.go.
		engine.SetDistributedWorkers(distributed)
		if w := engine.FileStorageWarning(); w != "" {
			log.Printf("WARNING: %s", w)
		}

		if distributed {
			eng.JobQueue = Extensions.JobQueue
			log.Printf("Job queue enabled (mode: %s)", RunMode)

			// Consume the dispatch outbox: re-enqueue accepted runs whose
			// queue delivery was lost (Tnsor-Labs/brokoli#216 — e.g. a
			// Redis restart wiping a non-persistent queue). Safe on every
			// instance concurrently: enqueue is idempotent by job ID and
			// the claim CAS settles genuine duplicates.
			eng.StartPendingRedispatchSweep(engine.DefaultPendingRedispatchInterval, engine.DefaultPendingRedispatchGrace)
			log.Printf("Pending-run redispatch sweep enabled (interval %s, grace %s)",
				engine.DefaultPendingRedispatchInterval, engine.DefaultPendingRedispatchGrace)

			// eng.ArtifactStore defaults to local disk (see
			// engine.NewEngine). In distributed mode that default is
			// wrong twice over. First, resume: a resumed run is claimed
			// by whichever worker dequeues it, but the original run's
			// artifacts sit on the ORIGINAL worker's own disk — restore
			// works only by placement luck. Second, lifecycle: the
			// TransientBlobJanitor reclaim (Tnsor-Labs/brokoli#215) only
			// engages on the SQL store, because only there are worker-
			// local blobs pure scratch — live verification of that fix
			// found it dormant on this exact deployment shape, worker
			// disks still growing, because this wiring used to happen
			// only alongside ADR-017 instance dispatch (which nothing
			// enables yet). Swap in the SQL-backed store — the same
			// database every pod already connects to — for EVERY
			// distributed deployment. Single-process "all" mode keeps
			// the local-disk default: no cross-pod problem to solve, no
			// reason to route artifacts through the database.
			if dialect, ok := sqlArtifactDialect(s); ok {
				if rawDB, ok := s.RawDB().(*sql.DB); ok {
					if artifactStore, err := engine.NewSQLArtifactStore(rawDB, dialect, os.Getenv("BROKOLI_ARTIFACT_DIR")); err != nil {
						log.Printf("WARNING: SQL artifact store init failed, cross-pod artifact reads degraded: %v", err)
					} else {
						eng.ArtifactStore = artifactStore
						log.Printf("Artifact store: SQL-backed (%s), for cross-pod artifacts and terminal blob reclaim", dialect)
					}
				}
			}

			// Wire the SAME queue for instance-level remote dispatch
			// (ADR-017). One shared queue rather than a second
			// transport: the worker loop below already dequeues both
			// whole-pipeline and WorkOrder-bearing jobs from this same
			// queue, branching on job.WorkOrder != nil.
			if instanceDispatchEnabled() {
				eng.InstanceJobQueue = Extensions.JobQueue
				// The worker loop below takes from this queue, so at least
				// one worker has the plugins of the runs it executes. The
				// queue must keep a unit from the workers that do not.
				if _, ok := Extensions.JobQueue.(extensions.CapabilityJobQueue); ok && RunMode == "worker" {
					eng.UnitJobQueue = Extensions.JobQueue
				}
				log.Printf("Instance-level remote dispatch enabled (mode: %s)", RunMode)
			}
		}

		var uiFS fs.FS
		if UIOverride != nil {
			uiFS = UIOverride
			log.Println("Serving enterprise UI")
		} else if bundled, built := web.Built(); bundled != nil {
			// Built() distinguishes a real bundle from the placeholder.
			// The check here used to be "does dist/index.html exist",
			// which was always true: a built index.html was committed
			// while its assets were gitignored, so this logged "Serving
			// embedded UI" and served a blank screen.
			uiFS = bundled
			if built {
				log.Println("Serving embedded UI")
			} else {
				log.Println("WARNING: this binary has no web UI bundle (build-ui.sh was not run before it was compiled); serving a placeholder page. The API is unaffected.")
			}
		}

		// Setup auth
		auth := api.NewAuthConfig()
		if apiKey != "" {
			auth.AddKey(apiKey, "CLI-provided key")
			log.Println("API key authentication enabled")
		}

		// Setup user accounts
		// A user store that cannot be built is fatal, not a warning.
		//
		// NewServer mounts JWTAuth only when this is non-nil, so carrying
		// on without one starts a server with no authentication at all,
		// on a database that may be full of users — previously marked by
		// nothing but the WARNING below. A database that is still coming
		// up produces exactly this, and the honest response is to fail
		// and be restarted, not to serve everything to everyone in the
		// meantime.
		rawDB, ok := s.RawDB().(*sql.DB)
		if !ok {
			return fmt.Errorf("cannot set up user accounts: the store does not expose a *sql.DB, so authentication cannot be enforced")
		}
		userStore, err := api.NewUserStore(rawDB)
		if err != nil {
			return fmt.Errorf("user store init failed, refusing to start without authentication: %w", err)
		}
		// Account lockout lives in the store layer, which owns the
		// login_attempts schema and writes it correctly for both
		// dialects. UserStore used to reimplement it against a raw
		// *sql.DB and got the Postgres column types wrong, so no
		// attempt was ever recorded and no account was ever locked.
		if la, ok := s.(store.LoginAttemptStore); ok {
			userStore.UseLoginAttemptStore(la)
		} else {
			log.Printf("WARNING: this store does not implement LoginAttemptStore — account lockout after repeated failed logins is DISABLED")
		}
		switch count, cerr := userStore.UserCountErr(); {
		case cerr != nil:
			// Not fatal: the middleware refuses requests while the
			// count is unavailable, so the server is safe to start
			// and will recover when the database does.
			log.Printf("WARNING: cannot determine user count at startup (%v) — API requests will be refused until the database responds", cerr)
		case count == 0:
			log.Println("No users configured — running in open mode (create first user via API or UI)")
		default:
			log.Printf("User authentication enabled (%d users)", count)
		}

		// Encryption for connection secrets
		cryptoCfg, err := loadEncryptionKey(dbPath)
		if err != nil {
			return err
		}
		// ADR-051: envelope encryption. When the store can hold wrapped data
		// keys, the master key becomes the KEK behind the software provider,
		// and new writes use the rotatable, key-id'd envelope format; legacy
		// blobs still read directly under the master key.
		envelopeOn, eerr := enableEnvelopeEncryption(s, cryptoCfg)
		if eerr != nil {
			return eerr
		}
		if envelopeOn {
			log.Printf("Encryption: envelope (software KEK, data keys)")
		} else {
			log.Printf("Encryption: legacy single-key (store has no data-key support)")
		}
		// ADR-051: install the per-scope tenant binder for EVERY serve mode,
		// so api, worker and scheduler pods all seal and open secrets under the
		// same binding. RegisterRoutes installs it too (api/all), harmlessly
		// re-setting the same binder; this hook is what reaches worker and
		// scheduler, which build no full server.
		if CryptoScopeHook != nil {
			if err := CryptoScopeHook(s, cryptoCfg); err != nil {
				return fmt.Errorf("install crypto scope binder: %w", err)
			}
			log.Printf("Encryption: per-scope tenant binding installed (%s)", RunMode)
		}

		// Wire variable store and connection resolver into engine
		eng.VarStore = engine.NewVarStoreAdapter(s, cryptoCfg)
		secretsChain := secrets.NewDefaultChain(cryptoCfg)
		eng.ConnResolver = engine.NewConnectionResolver(s, secretsChain)
		// OIDC tokens for workload identity federation: the distribution's
		// source if it has one, else tokens a platform writes to disk.
		var tokenSource identity.TokenSource
		if Extensions != nil && Extensions.TokenSource != nil {
			tokenSource = Extensions.TokenSource
		} else if files := identity.FileTokenSourceFromEnv(); files != nil {
			tokenSource = files
			log.Printf("OIDC token source: %s (the machine's identity; honours %s)", identity.FilesEnv, identity.AmbientEnv)
		}
		if tokenSource != nil {
			eng.ConnResolver.SetTokenSource(tokenSource)
		}
		// ADR-041: secret:// references into the workspace's secret stores.
		if ss, ok := s.(store.SecretStoreStore); ok {
			providers := secretstore.NewRegistry(secretstore.Builtin()...)
			if Extensions != nil {
				for _, p := range Extensions.SecretStoreProviders {
					providers.Add(p)
				}
			}
			storeResolver := engine.NewSecretStoreResolver(ss, providers, secretsChain)
			if tokenSource != nil {
				storeResolver.SetTokenSource(tokenSource)
			}
			secretsChain.Register(storeResolver)
			eng.SecretStores = storeResolver
			log.Printf("[secrets] secret stores: providers %v", providers.Names())
		}
		if Extensions != nil && len(Extensions.Executors) > 0 {
			eng.Executors = Extensions.Executors
			log.Printf("Enterprise: %d external executor(s) registered", len(Extensions.Executors))
		}
		// Wire notification provider from extensions (enterprise: Slack, PagerDuty, etc.)
		if Extensions != nil && Extensions.Notifier != nil {
			eng.Notifier = Extensions.Notifier
			if Extensions.Notifier.Enabled() {
				log.Printf("Notifications enabled (%s)", Extensions.Notifier.Name())
			}
		}

		// Wire the lineage emitter. It was constructed by the enterprise
		// build and read by nothing: the registry field had no consumer in
		// either repository, so a deployment that configured a catalogue
		// endpoint received no events at all.
		if Extensions != nil && Extensions.OpenLineage != nil {
			eng.Lineage = Extensions.OpenLineage
		}

		wireDataCapIssuer(eng)
		wireGenerators(eng, s, Extensions, RunMode)

		// The scheduler, in the modes that have one. It is started at the
		// very end, by serveWithScheduler.
		var sched *engine.Scheduler
		if RunMode == "all" || RunMode == "scheduler" {
			created, stopScheduler := newScheduler(eng, s)
			defer stopScheduler()
			sched = created
		}

		// Agent triggers (ADR-047): run events delivered to agents. The
		// dispatcher works only while the scheduler leads, so it starts
		// where a scheduler does.
		if sched != nil {
			stopTriggers, err := api.StartAgentTriggers(s, userStore, cryptoCfg, sched, os.Getenv("BROKOLI_PUBLIC_URL"))
			if err != nil {
				log.Printf("agent triggers unavailable: %v", err)
			} else {
				defer stopTriggers()
			}
		}

		// Worker-only mode: pull jobs from the queue and execute them
		if RunMode == "worker" {
			if Extensions == nil || Extensions.JobQueue == nil {
				return fmt.Errorf("worker mode requires a job queue (set BROKOLI_REDIS_URL)")
			}

			// The platform's driver set, before the first run is taken: a
			// run pinned to one of them must find it here.
			if err := ensureManagedDrivers(context.Background()); err != nil {
				return fmt.Errorf("managed native drivers: %w", err)
			}

			// Say what this worker holds, at the top of its log.
			//
			// This mode connects straight to the database, and where the
			// deployment also sets a signing secret it can mint any
			// session it likes. That is a reasonable trade for a worker
			// running inside the same trust boundary as the control
			// plane, and it is the wrong shape for one running anywhere
			// else -- a single compromised worker then reaches every
			// tenant's data, whatever capability model sits above it.
			//
			// Announced rather than enforced: this is a legitimate
			// configuration and refusing it would break every existing
			// deployment. But the riskier of the two worker shapes was
			// also the quieter one, indistinguishable at a glance from a
			// worker that holds nothing, so the trade was being made by
			// operators who had never been told they were making it.
			AnnounceWorkerTrustAssumptions()

			// Forward engine events to EventBus so API pods can broadcast via WebSocket
			if Extensions.EventBus != nil {
				go func() {
					for event := range eng.Events() {
						channel := "events:run"
						if event.OrgID != "" {
							channel = "events:org:" + event.OrgID
						}
						if data, err := json.Marshal(event); err == nil {
							Extensions.EventBus.Publish(channel, data)
						}
					}
				}()
				log.Println("Worker: forwarding events to EventBus")
			} else {
				// Drain the channel to prevent blocking
				go func() {
					for range eng.Events() {
					}
				}()
			}

			// Minimal HTTP server for Kubernetes liveness probing. Worker
			// mode has no leader concept (workers don't
			// run leader election — only scheduler/all do, see newLeaderElector
			// above), so sched is nil here and NewMinimalServer omits
			// /health/leader, registering only /health and /metrics. Runs in
			// the background: its own SIGINT/SIGTERM handling (api.Server.Start)
			// is independent of the dequeue loop's below, and either one
			// finishing is fine since main() exits once RunE returns.
			go func() {
				srv := api.NewMinimalServer(port, s, eng, nil)
				srv.Host = host
				if err := srv.Start(); err != nil {
					log.Printf("Worker: health server error: %v", err)
				}
			}()

			log.Println("Worker mode: waiting for jobs...")
			_, workerCount := eng.GetQueueInfo()
			workerSlots := make(chan struct{}, workerCount)

			// Last, after the jobs in flight have settled.
			defer func() {
				if err := Extensions.JobQueue.Close(); err != nil {
					log.Printf("Worker: close the job queue: %v", err)
				}
			}()

			// Graceful shutdown: on SIGINT/SIGTERM,
			// stop claiming new jobs and give in-flight jobs a bounded window
			// to finish via drainWorkerSlots before returning, so
			// terminationGracePeriodSeconds in Kubernetes actually buys
			// something for worker pods. A job that doesn't finish in time is
			// abandoned to the execution-attempt lease/recovery system
			// (Tnsor-Labs/brokoli#6/#7/#9's RecoverNonTerminalRuns), same as
			// today's hard-kill case — this just makes the common case clean.
			quit := make(chan os.Signal, 1)
			signal.Notify(quit, os.Interrupt, syscall.SIGTERM)

			shutdownDraining := func(sig os.Signal) {
				log.Printf("Worker: received %v, draining in-flight jobs (up to %s)...", sig, workerShutdownGracePeriod)
				if drainWorkerSlots(workerSlots, workerCount, workerShutdownGracePeriod) {
					log.Println("Worker: all in-flight jobs completed, shutting down cleanly")
				} else {
					log.Println("Worker: grace period expired with jobs still in-flight — abandoning to the recovery system")
				}
			}

			runtimes := engine.TaskCapabilities()
			capabilities := func() []string {
				return append(workerCapabilities(eng, nativeCapabilities.advertised()), runtimes...)
			}

			var lastAdmission time.Time
			for {
				// A second, independent admission gate alongside workerSlots'
				// count-based one (docs/adr/018-chunked-execution-and-backpressure.md):
				// don't claim a new slot at all while this pod is genuinely
				// low on memory, regardless of how much of workerCount is
				// still unused. Checked before entering the slot-claim select
				// below so a memory-constrained worker backs off instead of
				// racing into it. Also enforces memoryBackpressureSettleDelay
				// since the last successful admission — a cgroup reading
				// can't see a job that was just admitted but hasn't started
				// allocating yet, so a bare headroom check alone doesn't
				// prevent two jobs landing back-to-back before the first
				// one's memory footprint becomes visible.
				if admit, wait := admissionDecision(lastAdmission); !admit {
					select {
					case sig := <-quit:
						shutdownDraining(sig)
						return nil
					case <-time.After(wait):
					}
					continue
				}

				select {
				case sig := <-quit:
					shutdownDraining(sig)
					return nil
				case workerSlots <- struct{}{}:
					lastAdmission = time.Now()
				}

				type dequeueResult struct {
					job extensions.RunJob
					err error
				}
				resultCh := make(chan dequeueResult, 1)
				go func() {
					if capabilityQueue, ok := Extensions.JobQueue.(extensions.CapabilityJobQueue); ok {
						job, err := capabilityQueue.DequeueForCapabilities(capabilities)
						resultCh <- dequeueResult{job, err}
						return
					}
					job, err := Extensions.JobQueue.Dequeue()
					resultCh <- dequeueResult{job, err}
				}()

				var job extensions.RunJob
				var err error
				select {
				case sig := <-quit:
					// A job may still arrive on resultCh later (buffered, so
					// that goroutine won't leak), but nobody will process it —
					// same abandon-to-recovery fallback as a job that times
					// out mid-execution below.
					<-workerSlots
					log.Printf("Worker: received %v while waiting for work, draining in-flight jobs (up to %s)...", sig, workerShutdownGracePeriod)
					if drainWorkerSlots(workerSlots, workerCount, workerShutdownGracePeriod) {
						log.Println("Worker: all in-flight jobs completed, shutting down cleanly")
					} else {
						log.Println("Worker: grace period expired with jobs still in-flight — abandoning to the recovery system")
					}
					return nil
				case res := <-resultCh:
					job, err = res.job, res.err
				}

				if err != nil {
					<-workerSlots
					if err == extensions.ErrQueueClosed {
						return nil
					}
					log.Printf("Dequeue error: %v", err)
					time.Sleep(time.Second)
					continue
				}
				if job.PipelineID == "" && job.WorkOrder == nil && job.Kind == "" {
					<-workerSlots
					if job.ID != "" {
						if settleErr := Extensions.JobQueue.Ack(job.ID); settleErr != nil {
							log.Printf("Worker: reject invalid job %s: %v", job.ID, settleErr)
						}
					}
					continue // empty job (timeout) or invalid delivery
				}
				if missing := drivers.MissingCapability(job.RequiredCapabilities, nativeCapabilities.advertised()); missing != "" {
					<-workerSlots
					err := fmt.Errorf("worker does not advertise required capability %q", missing)
					log.Printf("Worker: returning job %s to the queue: %v", job.ID, err)
					// Fail releases the job back to the queue for a worker
					// that has the driver. A queue that cannot route by
					// capability may hand it straight back; pause so that is
					// a slow retry, not a hot loop.
					if settleErr := Extensions.JobQueue.Fail(job.ID, err); settleErr != nil {
						log.Printf("Worker: release incompatible job %s: %v", job.ID, settleErr)
					}
					select {
					case sig := <-quit:
						shutdownDraining(sig)
						return nil
					case <-time.After(incompatibleJobBackoff):
					}
					continue
				}

				// A job of a registered kind is not a pipeline run: its handler
				// runs it, and the run checks below do not apply.
				if job.Kind != "" && job.Kind != engine.ResumedRunJob {
					handler := Extensions.JobHandlers[job.Kind]
					if handler == nil {
						<-workerSlots
						err := fmt.Errorf("worker has no handler for job kind %q", job.Kind)
						log.Printf("Worker: returning job %s to the queue: %v", job.ID, err)
						if settleErr := Extensions.JobQueue.Fail(job.ID, err); settleErr != nil {
							log.Printf("Worker: release job %s: %v", job.ID, settleErr)
						}
						select {
						case sig := <-quit:
							shutdownDraining(sig)
							return nil
						case <-time.After(incompatibleJobBackoff):
						}
						continue
					}
					log.Printf("Worker: executing %s job %s", job.Kind, job.ID)
					go func(j extensions.RunJob) {
						defer func() { <-workerSlots }()
						runKindJob(context.Background(), Extensions.JobQueue, handler, j)
					}(job)
					continue
				}

				// ADR-017 instance dispatch: a WorkOrder-bearing job's
				// identity is (RunID, NodeID, InstanceKey, Attempt), not the
				// whole-pipeline job's own ID==RunID convention below —
				// job.ID is a fresh, independent identity for the job-queue
				// delivery itself, deliberately distinct from the attempt it
				// carries (see extensions.RunJob's own doc comment).
				if job.WorkOrder != nil {
					if !validInstanceJobIdentity(job) {
						<-workerSlots
						log.Printf("Worker: rejecting invalid instance job identity: job=%q run=%q node=%q instance=%q", job.ID, job.RunID, job.NodeID, job.InstanceKey)
						if job.ID != "" {
							if settleErr := Extensions.JobQueue.Ack(job.ID); settleErr != nil {
								log.Printf("Worker: reject invalid instance job %s: %v", job.ID, settleErr)
							}
						}
						continue
					}
					log.Printf("Worker: executing instance %s of node %s (run %s)", job.InstanceKey, job.NodeID, job.RunID)
					go func(j extensions.RunJob) {
						defer func() { <-workerSlots }()
						if renewer, ok := Extensions.JobQueue.(extensions.JobQueueRenewer); ok {
							renewCtx, cancelRenew := context.WithCancel(context.Background())
							defer cancelRenew()
							go renewJobClaim(renewCtx, renewer, j.ID)
						}
						if execErr := eng.ExecuteInstanceJob(j); execErr != nil {
							log.Printf("Worker: instance job failed: %v", execErr)
							if settleErr := Extensions.JobQueue.Fail(j.ID, execErr); settleErr != nil {
								log.Printf("Worker: fail instance job %s: %v", j.ID, settleErr)
							}
							return
						}
						if settleErr := Extensions.JobQueue.Ack(j.ID); settleErr != nil {
							log.Printf("Worker: ack instance job %s: %v", j.ID, settleErr)
						} else {
							log.Printf("Worker: completed instance %s of node %s (run %s)", j.InstanceKey, j.NodeID, j.RunID)
						}
					}(job)
					continue
				}

				if job.ID == "" || job.RunID == "" || job.ID != job.RunID {
					<-workerSlots
					log.Printf("Worker: rejecting invalid job identity: job=%q run=%q", job.ID, job.RunID)
					if job.ID != "" {
						if settleErr := Extensions.JobQueue.Ack(job.ID); settleErr != nil {
							log.Printf("Worker: reject invalid job %s: %v", job.ID, settleErr)
						}
					}
					continue
				}
				log.Printf("Worker: executing pipeline %s (run %s)", job.PipelineID, job.RunID)
				go func(j extensions.RunJob) {
					defer func() { <-workerSlots }()
					if renewer, ok := Extensions.JobQueue.(extensions.JobQueueRenewer); ok {
						renewCtx, cancelRenew := context.WithCancel(context.Background())
						defer cancelRenew()
						go renewJobClaim(renewCtx, renewer, j.ID)
					}
					run, err := eng.ExecuteQueuedRun(j.RunID, j.PipelineID, j.Params)
					if err != nil {
						log.Printf("Worker: run failed: %v", err)
						if run == nil {
							if errors.Is(err, engine.ErrInvalidQueuedRun) {
								if settleErr := Extensions.JobQueue.Ack(j.ID); settleErr != nil {
									log.Printf("Worker: discard invalid job %s: %v", j.ID, settleErr)
								}
								return
							}
							if settleErr := Extensions.JobQueue.Fail(j.ID, err); settleErr != nil {
								log.Printf("Worker: fail job %s: %v", j.ID, settleErr)
							}
							return
						}
					}
					if settleErr := Extensions.JobQueue.Ack(j.ID); settleErr != nil {
						log.Printf("Worker: ack job %s: %v", j.ID, settleErr)
					} else {
						log.Printf("Worker: completed run %s with status %s", j.RunID, run.Status)
					}
				}(job)
			}
		}

		// Scheduler-only mode: minimal HTTP server (health/metrics/leader),
		// no UI/auth/API routes. /health/leader
		// gives Kubernetes a real leader-aware readiness probe target instead
		// of falling back to bare process liveness. SIGINT/SIGTERM handling
		// (including the graceful cleanupLeader()/sched.Stop() shutdown
		// registered as defers above, which already correctly blocks on
		// releasing leadership before this function returns) is unchanged —
		// Start() traps the same signals api.NewServer's HTTP path always
		// has and returns once its own graceful HTTP shutdown completes.
		if RunMode == "scheduler" {
			log.Printf("Scheduler mode: starting HTTP server (health/metrics/leader) on port %d", port)
			srv := api.NewMinimalServer(port, s, eng, sched)
			srv.Host = host
			return serveWithScheduler(sched, srv.Start)
		}

		// API or all mode: start HTTP server
		srv := api.NewServer(port, s, eng, uiFS, auth, userStore, sched, Extensions, cryptoCfg)
		srv.Host = host
		return serveWithScheduler(sched, srv.Start)
	},
}

var generateKeyCmd = &cobra.Command{
	Use:   "generate-key",
	Short: "Generate a new API key",
	RunE: func(cmd *cobra.Command, args []string) error {
		key, err := api.GenerateKey()
		if err != nil {
			return err
		}
		fmt.Println(key)
		return nil
	},
}

func init() {
	serveCmd.Flags().StringVar(&host, "host", "", "Address to listen on, such as 127.0.0.1 (default: every address)")
	serveCmd.Flags().IntVarP(&port, "port", "p", 8080, "HTTP server port")
	serveCmd.Flags().StringVar(&dbPath, "db", defaultDatabasePath(), "Database path or PostgreSQL URL")
	serveCmd.Flags().StringVar(&apiKey, "api-key", "", "Enable auth with this API key")
	serveCmd.Flags().StringVar(&RunMode, "mode", "all", "Run mode: all, api, scheduler, worker")
	rootCmd.AddCommand(serveCmd)
	rootCmd.AddCommand(generateKeyCmd)
}

func defaultDatabasePath() string {
	if value := os.Getenv("BROKOLI_DB_URL"); value != "" {
		return value
	}
	return "./brokoli.db"
}

// incompatibleJobBackoff is how long a worker waits after returning a job it
// lacks a native driver for, before asking the queue for another.
const incompatibleJobBackoff = 2 * time.Second

// runKindJob runs one job of a registered kind and settles it: acknowledged
// when the handler returns nil, returned to the queue when it cannot handle
// the job. Its claim is renewed while it runs, as a pipeline run's is.
func runKindJob(ctx context.Context, queue extensions.JobQueue, handler extensions.JobHandler, job extensions.RunJob) {
	stopRenewing := func() {}
	if renewer, ok := queue.(extensions.JobQueueRenewer); ok {
		renewCtx, cancelRenew := context.WithCancel(ctx)
		renewed := make(chan struct{})
		go func() {
			defer close(renewed)
			renewJobClaim(renewCtx, renewer, job.ID)
		}()
		stopRenewing = func() {
			cancelRenew()
			<-renewed
		}
	}
	err := handler(ctx, job)
	// Renewal stops, and has stopped, before the job is settled: a renewal
	// after settling would touch a claim that is no longer ours.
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

// nativeCapabilities is the native-driver capability set this worker
// advertises, read from the shared driver inventory so an install through
// the API is advertised without a restart. An install by another process
// (the drivers CLI) is picked up by a rescan at most every
// nativeRescanInterval.
type nativeCapabilitySource struct {
	mu       sync.Mutex
	lastScan time.Time
}

const nativeRescanInterval = 30 * time.Second

func newNativeCapabilities() *nativeCapabilitySource { return &nativeCapabilitySource{} }

func (n *nativeCapabilitySource) advertised() []string {
	if !engine.NativeADBCWorkerEnabled() {
		return nil
	}
	manager, err := drivers.Shared(drivers.DefaultDir())
	if err != nil {
		log.Printf("Worker: native driver inventory unavailable: %v", err)
		return nil
	}
	n.mu.Lock()
	if time.Since(n.lastScan) > nativeRescanInterval {
		n.lastScan = time.Now()
		if err := manager.LoadAll(); err != nil {
			log.Printf("Worker: rescan native drivers: %v", err)
		}
	}
	n.mu.Unlock()
	return manager.Advertised()
}

// workerCapabilities is what a worker running eng tells the queue it can run,
// given its native drivers.
func workerCapabilities(eng *engine.Engine, native []string) []string {
	caps := slices.Clone(native)
	for _, feature := range models.WorkerFeatures {
		if feature != models.FeatureGenerators || eng.PipelineApplier != nil {
			caps = append(caps, feature)
		}
	}
	for _, exec := range eng.Executors {
		if dispatcher, ok := exec.(extensions.UnitDispatcher); ok {
			caps = append(caps, dispatcher.Capabilities()...)
		}
	}
	return caps
}

// wireGenerators gives eng what generators need besides what the API server
// adds. A worker, though it may share the database, saves nothing itself:
// the permission checks that decide what a generator may do are the API
// server's.
func wireGenerators(eng *engine.Engine, s store.Store, ext *extensions.Registry, mode string) {
	if db, ok := s.RawDB().(*sql.DB); ok && db != nil {
		if gs, err := api.NewGeneratorStore(db); err != nil {
			log.Printf("Generators will not run when their input changes: %v", err)
		} else {
			eng.Generators = gs
		}
	}
	if ext == nil {
		return
	}
	eng.AppliesForWorkers = ext.AppliesForWorkers
	if mode == "worker" && ext.SendGeneratorResult != nil {
		eng.PipelineApplier = engine.ServerApplier{Send: ext.SendGeneratorResult}
	}
}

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

// loadEncryptionKey returns the key that encrypts stored credentials, or
// an error that stops the server. There is no stand-in key: one would
// encrypt new credentials under a key anyone can reproduce, and fail to
// read every credential saved under the real one (#754).
func loadEncryptionKey(databasePath string) (*crypto.Config, error) {
	keyPath := encryptionKeyPath(databasePath)
	key, err := crypto.LoadOrCreateKey(keyPath)
	if err != nil {
		return nil, fmt.Errorf("refusing to start without the encryption key for stored credentials: %w", err)
	}
	if os.Getenv("BROKOLI_ENCRYPTION_KEY") != "" {
		log.Printf("Encryption key: BROKOLI_ENCRYPTION_KEY")
	} else {
		log.Printf("Encryption key: %s", keyPath)
	}
	return &crypto.Config{Key: key}, nil
}

func encryptionKeyPath(databasePath string) string {
	if strings.Contains(databasePath, "://") {
		return "./brokoli.db.key"
	}
	return databasePath + ".key"
}

// enableEnvelopeEncryption attaches a software-KEK DEK manager to cfg when the
// store can hold wrapped data keys (ADR-051), so new writes use the envelope
// format. It returns false (without error) for a store that has no data-key
// support, which stays in the legacy single-key format. serve and the
// reencrypt command share it so both wire encryption identically.
func enableEnvelopeEncryption(s store.Store, cfg *crypto.Config) (bool, error) {
	mgr, on, err := buildDEKManager(s, cfg)
	if err != nil || !on {
		return on, err
	}
	cfg.UseDEKManager(mgr)
	return true, nil
}

// buildDEKManager wires a DEK manager over the store's data keys with the
// active KEK provider (and any unwrap-only providers), provisioning the default
// tenant. on is false for a store with no data-key support. serve and the
// reencrypt-kek command share it so both select the KEK the same way.
func buildDEKManager(s store.Store, cfg *crypto.Config) (*crypto.DEKManager, bool, error) {
	dks, ok := s.(crypto.DataKeyStore)
	if !ok {
		return nil, false, nil
	}
	active, unwrapOnly, err := keyProviders(cfg)
	if err != nil {
		return nil, false, err
	}
	mgr := crypto.NewDEKManager(dks, active)
	// Extra providers unwrap DEKs wrapped under a previous KEK (e.g. the
	// software KEK while a rotation to an external one is in flight).
	for _, p := range unwrapOnly {
		mgr.AddUnwrapProvider(p)
	}
	if err := mgr.EnsureDefault(context.Background()); err != nil {
		return nil, false, fmt.Errorf("initialise data keys: %w", err)
	}
	return mgr, true, nil
}

// KeyProviderFactory lets a build supply the KEK provider that wraps new data
// keys, plus any providers kept only to unwrap keys wrapped under a previous
// KEK during a rotation. Nil in core, which uses the software provider under
// the master key.
var KeyProviderFactory func(cfg *crypto.Config) (active crypto.KeyProvider, unwrapOnly []crypto.KeyProvider, err error)

// StoreHook lets a build set up the store, such as who a new alert is for
// (store.AlertAssigner). It runs once in every serve mode, before anything
// uses the store. Nil in core.
var StoreHook func(s store.Store) error

// CryptoScopeHook lets a build install a per-scope tenant binding on the
// crypto config (ADR-051) for EVERY serve mode. It runs once at startup, right
// after the envelope key is set up and before the engine's connection resolver
// uses it, so the same binding regime applies whether this process is
// --mode api, worker, scheduler, or all. Without this hook the binder was
// installed only from RegisterRoutes, i.e. only on the api/all modes, so a
// distributed deployment decrypted the same secret differently on an api pod
// (bound) than on a worker pod (unbound) -- a cross-pod inconsistency that
// broke credential resolution. Nil in core, which is single-tenant.
var CryptoScopeHook func(s store.Store, cfg *crypto.Config) error

func keyProviders(cfg *crypto.Config) (crypto.KeyProvider, []crypto.KeyProvider, error) {
	if KeyProviderFactory != nil {
		return KeyProviderFactory(cfg)
	}
	active, err := crypto.NewSoftwareKeyProvider(cfg.Key)
	return active, nil, err
}

// syncPortEnvForSelfReferences keeps pkg/fetchers/rest_fetcher.go's
// self-reference URL resolution (used by source_api/sink_api nodes
// configured with a relative "/..." URL — e.g. the built-in example
// templates' source nodes, which fetch /api/samples/data/*.json) in sync
// with the port this server actually binds to. That resolution reads
// BROKOLI_SERVER_URL first, then falls back to "http://127.0.0.1:$PORT"
// (defaulting to 8080) — but --port/-p only ever set the local `port`
// variable, never the PORT env var, so a deployment started with any port
// other than 8080 had every self-referencing fetch silently resolve
// against the wrong port (or nothing at all) instead of this process.
// Only sets PORT when the operator hasn't already configured either —
// never overrides an explicit choice. A host that 127.0.0.1 does not reach
// needs the whole URL.
func syncPortEnvForSelfReferences(host string, port int) {
	if os.Getenv("BROKOLI_SERVER_URL") != "" || os.Getenv("PORT") != "" {
		return
	}
	switch host {
	case "", "0.0.0.0", "::", "127.0.0.1", "localhost":
		_ = os.Setenv("PORT", strconv.Itoa(port))
	default:
		_ = os.Setenv("BROKOLI_SERVER_URL", "http://"+net.JoinHostPort(host, strconv.Itoa(port)))
	}
}

func shouldStartPlatformServices(mode string) bool {
	return mode == "all" || mode == "scheduler"
}

// startPlatformServices hands the platform extension the store and the
// engine, in every run mode that runs the engine's recovery sweep. It
// reports whether it started anything, so the caller knows whether a
// matching StopServices is owed.
//
// The engine is passed here, and not only to RegisterRoutes, because this
// is the single hook both of those modes reach. RegisterRoutes is called
// from api.NewServer, which `--mode scheduler` never builds -- it starts
// api.NewMinimalServer instead -- so an extension that only installed
// engine-level hooks from RegisterRoutes had none of them in the scheduler
// process, which is precisely the process that sweeps for runs to recover.
// That produced a real double execution: a run already executing on a
// remote worker was adopted and re-run in-cluster, and both finished.
//
// eng may be nil; the provider is required to tolerate that, as it must
// tolerate an older core passing no engine at all.
func startPlatformServices(ext *extensions.Registry, mode string, s store.Store, eng *engine.Engine) bool {
	if ext == nil || ext.Platform == nil || !ext.Platform.Enabled() || !shouldStartPlatformServices(mode) {
		return false
	}
	ext.Platform.StartServices(s, eng)
	return true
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

// instanceDispatchEnabled reports whether ADR-017's instance-level remote
// dispatch should be wired onto the whole-pipeline JobQueue. Deliberately
// opt-in, not automatic just because a JobQueue is present: a distributed
// deployment already running today must not silently start dispatching
// dynamic-expansion instances remotely the moment this ships. When this
// returns false, eng.InstanceJobQueue stays nil and every expansion
// instance keeps executing in-process exactly as before.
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

// wireDataCapIssuer gives the engine the capability issuer the blob
// endpoint verifies against (ADR-033 section 6) -- necessarily the same
// one, or nothing the engine issues would verify. Both derive from the
// server's root secret, so this needs no configuration of its own.
//
// Called for EVERY run mode, before any of them branch. It used to be
// set only on the API/all path, which meant a --mode worker process --
// the one that actually dispatches task nodes in a distributed
// deployment -- had no issuer at all. A task input over the inline row
// cap was then refused with "this server issues no data capabilities"
// rather than staged by reference, so the whole reference-based input
// path could never engage precisely where it was needed.
//
// A function rather than four lines inline so the wiring can be
// asserted: an unwired issuer produces a refusal far from its cause,
// which is how the original gap survived a green CI.
func wireDataCapIssuer(eng *engine.Engine) {
	issuer, err := api.DatacapIssuer()
	if err != nil {
		log.Printf("WARNING: data capabilities unavailable (%v); a task input too large to inline will be refused rather than staged", err)
		return
	}
	eng.DataCapIssuer = issuer
}

func instanceDispatchEnabled() bool {
	return os.Getenv("BROKOLI_INSTANCE_DISPATCH") == "1"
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

// newScheduler creates the scheduler without starting it. stop gives up the
// leadership as well, and works for a scheduler that was never started.
func newScheduler(eng *engine.Engine, s store.Store) (sched *engine.Scheduler, stop func()) {
	leader, cleanupLeader := newLeaderElector(s)
	sched = engine.NewScheduler(eng, s, leader)
	return sched, func() {
		sched.Stop()
		cleanupLeader()
	}
}

// serveWithScheduler starts the scheduler, if this mode has one, and then the
// HTTP server.
//
// The scheduler comes last on purpose: it starts the runs that were missed
// while the server was down at once, and a run needs all of the engine. When it
// was started earlier, those runs read their connections before there was a key
// to decrypt them with. Building the server belongs to what comes before it,
// because a distribution adds to the engine there.
//
// A scheduler that cannot start is an error and not a warning: a server that
// carries on without one runs nothing on a schedule.
func serveWithScheduler(sched *engine.Scheduler, serve func() error) error {
	if sched != nil {
		if err := sched.Start(); err != nil {
			return fmt.Errorf("scheduler failed to start: %w", err)
		}
	}
	return serve()
}

// newLeaderElector builds the LeaderElector this instance's Scheduler
// should use (Tnsor-Labs/brokoli#10): a real Postgres-backed election for
// PostgresStore, or the always-leader NoopLeaderElector for anything else
// (SQLite — see warnIfSQLiteMultiInstanceRisk below for why SQLite never
// gets real coordination). The returned cleanup func must be deferred by
// the caller; it stops the background election loop and, for the Postgres
// case, releases held leadership so a replacement doesn't have to wait out
// the full lease duration on a clean shutdown.
func newLeaderElector(s store.Store) (leader store.LeaderElector, cleanup func()) {
	pg, ok := s.(*store.PostgresStore)
	if !ok {
		return store.NewNoopLeaderElector(), func() {}
	}
	db, ok := pg.RawDB().(*sql.DB)
	if !ok {
		log.Printf("WARNING: PostgresStore.RawDB() was not *sql.DB; leader election disabled, running as always-leader")
		return store.NewNoopLeaderElector(), func() {}
	}

	holderID := store.DefaultHolderID()
	elector := store.NewPostgresLeaderElector(db, holderID, store.DefaultLeaseDuration, store.DefaultRenewInterval)
	electCtx, cancel := context.WithCancel(context.Background())

	// Block on one synchronous election attempt, bounded so a degraded
	// Postgres can't stall this instance's entire startup — including its
	// HTTP server and read-only endpoints in "all" mode — before the
	// scheduler's Start() decides whether to run missed-run catch-up, so a
	// cold-booting instance never runs catch-up before it actually knows
	// its own leadership status (see engine.Scheduler.catchUpMissedRuns).
	// A timeout here just means this instance starts as a standby and
	// retries in the background on the next tick (at most
	// DefaultRenewInterval later); it is not a fatal error.
	acquireCtx, acquireCancel := context.WithTimeout(electCtx, 5*time.Second)
	if err := elector.Acquire(acquireCtx); err != nil {
		log.Printf("WARNING: initial leader election attempt failed (holder=%s), starting as standby — will keep retrying in the background: %v", holderID, err)
	}
	acquireCancel()

	// runDone lets the returned cleanup func actually wait for Run's
	// shutdown-release path to finish, rather than merely cancelling the
	// context and returning immediately. cancel() alone does not block on
	// the background goroutine's release() UPDATE completing, so without
	// this a graceful shutdown could still race the process exiting before
	// the lease was ever cleared — silently defeating the "a standby
	// doesn't have to wait out the full lease on a clean shutdown"
	// guarantee documented on PostgresLeaderElector.Run.
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		elector.Run(electCtx)
	}()
	log.Printf("Leader election enabled (Postgres, holder=%s, leader=%v)", holderID, elector.IsLeader())

	return elector, func() {
		cancel()
		<-runDone
	}
}

// warnIfSQLiteMultiInstanceRisk logs a loud warning when this instance is
// about to dispatch scheduled work against a SQLite backend in a run mode
// meant for multi-replica deployments. SQLite has no leader election
// (Tnsor-Labs/brokoli#10 implements real coordination for Postgres only —
// see store/postgres_leader.go's design note) and no distributed locking of
// any kind: running more than one "scheduler"/"all"-mode replica against
// the same SQLite file means every replica independently believes it's the
// only scheduler and will duplicate-dispatch every cron tick and catch-up
// pass, on top of SQLite's well-known intolerance of concurrent writers
// from separate processes (especially over a network filesystem).
//
// This binary has no way to know how many *other* replicas are configured
// — there is no --replica-count flag or equivalent anywhere in this repo
// today — so the practical version of guarding against this is a loud,
// hard-to-miss log line plus documentation, not a hard runtime reject that
// would need information we don't have. True enforcement belongs at the
// deployment/orchestration layer — out of scope here.
func warnIfSQLiteMultiInstanceRisk(dbURI, mode string) {
	if store.DriverName(dbURI) != "sqlite" {
		return
	}
	if mode != "all" && mode != "scheduler" {
		return
	}
	log.Printf("WARNING: SQLite backend has no multi-instance leader election or locking. "+
		"Running more than one replica of `brokoli serve --mode %s` against this same database file "+
		"WILL duplicate-dispatch scheduled pipeline runs and can corrupt the database under concurrent writers. "+
		"SQLite deployments must run exactly one instance — use a postgres:// database URL for multi-instance/HA deployments.", mode)
}

func Execute() error {
	return rootCmd.Execute()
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

// managedDriversTimeout bounds installing the managed set at startup.
const managedDriversTimeout = 10 * time.Minute

// ensureManagedDrivers installs the platform's declared driver set
// (drivers.ManagedEnvVar) from the configured catalog. A build already
// installed costs nothing; one that cannot be installed, or whose library
// is not the declared one, stops the worker, which must not take runs
// pinned to a driver it does not have. A build that cannot load native
// drivers installs none and advertises none, so such runs are not routed
// to it.
func ensureManagedDrivers(ctx context.Context) error {
	if !drivers.Managed() {
		return nil
	}
	set, err := drivers.ManagedDrivers()
	if err != nil {
		return err
	}
	if !engine.NativeADBCWorkerEnabled() {
		log.Printf("Worker: the platform manages %d native driver(s), but this build cannot load native drivers; installing none", len(set))
		return nil
	}
	manager, err := drivers.Shared(drivers.DefaultDir())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, managedDriversTimeout)
	defer cancel()
	start := time.Now()
	if err := manager.EnsureManaged(ctx, drivers.IndexURL(), set); err != nil {
		return err
	}
	log.Printf("Worker: %d managed native driver(s) ready (%s)", len(set), time.Since(start).Round(time.Millisecond))
	return nil
}

// withPluginManager adds the plugin manager to executors, unless a host has put
// its own there, such as one that runs plugins in a sandbox. A second one would
// run what the first does not know, without the sandbox.
//
// Plugins in BROKOLI_PLUGIN_DIR (~/.brokoli/plugins by default) then are node
// types like the built-in ones. It is added with no plugins too, so that one
// installed later through the API works without a restart.
func withPluginManager(executors []extensions.NodeExecutor) []extensions.NodeExecutor {
	mgr := plugins.ManagerOf(executors)
	if mgr == nil {
		var err error
		if mgr, err = plugins.NewManager(plugins.DefaultDir()); err != nil {
			log.Printf("plugins: %v (continuing without plugin support)", err)
			return executors
		}
		executors = append(executors, mgr)
	}
	if n := len(mgr.NodeTypes()); n > 0 {
		log.Printf("plugins: %d node type(s) registered", n)
	}
	return executors
}

// keepConnectorState gives every executor that keeps plugin cursors the store
// to keep them in.
func keepConnectorState(executors []extensions.NodeExecutor, s plugins.ConnectorStateStore) {
	for _, ex := range executors {
		if keeper, ok := ex.(interface {
			SetStateStore(plugins.ConnectorStateStore)
		}); ok {
			keeper.SetStateStore(s)
		}
	}
}
