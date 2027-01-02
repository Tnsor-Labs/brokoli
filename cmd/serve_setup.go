package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/Tnsor-Labs/brokoli/api"
	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/drivers"
	"github.com/Tnsor-Labs/brokoli/pkg/identity"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
	"github.com/Tnsor-Labs/brokoli/pkg/secrets"
	"github.com/Tnsor-Labs/brokoli/pkg/secretstore"
	"github.com/Tnsor-Labs/brokoli/pkg/tracing"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/web"
)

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

// StoreHook lets a build set up the store, such as who a new alert is for
// (store.AlertAssigner). It runs once in every serve mode, before anything
// uses the store. Nil in core.
var StoreHook func(s store.Store) error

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

// startTracing turns on OpenTelemetry tracing, which does nothing unless
// BROKOLI_OTEL_EXPORTER asks for it (see pkg/tracing). stop sends what is left.
func startTracing(ctx context.Context) (stop func()) {
	shutdown, err := tracing.Init(ctx)
	if err != nil {
		log.Printf("WARNING: tracing init failed, continuing without export: %v", err)
		return func() {}
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdown(ctx); err != nil {
			log.Printf("WARNING: tracing shutdown: %v", err)
		}
	}
}

// loadExtensions returns what this build adds to the engine: the defaults,
// unless a distribution has set Extensions before.
func loadExtensions() *extensions.Registry {
	if Extensions == nil {
		Extensions = extensions.DefaultRegistry()
	}
	ext := Extensions
	ext.Executors = withPluginManager(ext.Executors)
	if nodePath, reason := plugins.ResolveNode(">=20.0"); nodePath != "" {
		api.SetCodeRuntime(nodePath)
		log.Printf("code nodes: TypeScript enabled with Node %s", nodePath)
	} else {
		api.SetCodeRuntime("")
		log.Printf("code nodes: TypeScript unavailable: %s", reason)
	}
	license, _ := ext.License.Validate()
	log.Printf("Edition: %s", license.Edition)
	if license.Company != "" {
		log.Printf("Licensed to: %s", license.Company)
	}
	return ext
}

// openStore opens the database, and keeps the server's own files out of reach
// of pipelines. The caller closes the store.
func openStore(ext *extensions.Registry) (store.Store, error) {
	s, err := store.NewStore(dbPath)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	log.Printf("Database: %s", store.Describe(dbPath))
	warnIfSQLiteMultiInstanceRisk(dbPath, RunMode)
	if StoreHook != nil {
		if err := StoreHook(s); err != nil {
			_ = s.Close()
			return nil, fmt.Errorf("set up the store: %w", err)
		}
	}
	// Plugin sources go on where they stopped in the run before. Without a
	// store for that they read from the start, and warn once (#993).
	if css, ok := s.(plugins.ConnectorStateStore); ok {
		keepConnectorState(ext.Executors, css)
	}
	// The database, the key of the stored credentials and the secret that signs
	// sessions, whatever BROKOLI_DATA_DIRS allows. The engine protects its own
	// artifact and checkpoint folders.
	common.ProtectSQLiteDatabase(dbPath)
	common.ProtectServerPath(encryptionKeyPath(dbPath))
	common.ProtectServerPath(api.JWTSecretFilePath)
	return s, nil
}

func newEngine(s store.Store) *engine.Engine {
	eng := engine.NewEngine(s)
	// Native ADBC drivers load only in a one-shot `worker task` child of
	// this executable, so a faulty C driver cannot take the server down.
	eng.NativeADBCWorker = engine.NativeWorkerLauncher{DriverDir: drivers.DefaultDir()}
	// What the container allows (memlimit.go). Before the scheduler and the
	// worker, which read from the engine how many runs fit.
	applyAdaptiveResourceDefaults(eng.SetMaxConcurrentRuns)
	return eng
}

// closeEngine waits for the engine's background work, which writes through the
// store and so has to end before the store closes (#94).
func closeEngine(eng *engine.Engine) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := eng.Close(ctx); err != nil {
		log.Printf("Engine shutdown: %v", err)
	}
}

// startRunRetention deletes runs older than BROKOLI_RUN_RETENTION_DAYS, and
// keeps all of them when it is not set (#214). Every instance may do it at the
// same time: it is one conditional delete, and deleting an artifact twice is
// no error.
func startRunRetention(eng *engine.Engine) {
	v := os.Getenv("BROKOLI_RUN_RETENTION_DAYS")
	if v == "" {
		return
	}
	days, err := strconv.Atoi(v)
	switch {
	case err != nil || days < 0:
		// #nosec G706 -- the operator's own environment, quoted with %q
		log.Printf("WARNING: invalid BROKOLI_RUN_RETENTION_DAYS %q, retention disabled", v)
	case days > 0:
		eng.StartRunRetentionSweep(days, engine.DefaultRetentionSweepInterval)
		log.Printf("Run retention enabled: %d day(s), sweep every %s", days, engine.DefaultRetentionSweepInterval)
	}
}

// uiBundle is the web UI to serve: the distribution's, or the one in this
// binary, which is a placeholder page when it was built without one.
func uiBundle() fs.FS {
	if UIOverride != nil {
		log.Println("Serving enterprise UI")
		return UIOverride
	}
	bundled, built := web.Built()
	switch {
	case bundled == nil:
	case built:
		log.Println("Serving embedded UI")
	default:
		log.Println("WARNING: this binary has no web UI bundle (build-ui.sh was not run before it was compiled); serving a placeholder page. The API is unaffected.")
	}
	return bundled
}

func apiKeyAuth() *api.AuthConfig {
	auth := api.NewAuthConfig()
	if apiKey != "" {
		auth.AddKey(apiKey, "CLI-provided key")
		log.Println("API key authentication enabled")
	}
	return auth
}

// openUserStore opens the accounts. One that cannot be opened stops the
// server: without accounts it would serve everything to everyone, on a
// database that may be full of them. A database that is still starting up
// gives this error too, and being restarted is the right answer to it.
func openUserStore(s store.Store) (*api.UserStore, error) {
	db, ok := s.RawDB().(*sql.DB)
	if !ok {
		return nil, errors.New("cannot set up user accounts: the store does not expose a *sql.DB, so authentication cannot be enforced")
	}
	users, err := api.NewUserStore(db)
	if err != nil {
		return nil, fmt.Errorf("user store init failed, refusing to start without authentication: %w", err)
	}
	if attempts, ok := s.(store.LoginAttemptStore); ok {
		users.UseLoginAttemptStore(attempts)
	} else {
		log.Printf("WARNING: this store does not implement LoginAttemptStore; account lockout after repeated failed logins is DISABLED")
	}
	switch count, err := users.UserCountErr(); {
	case err != nil:
		// Requests are refused while the count is unknown, so this is safe,
		// and it recovers when the database does.
		log.Printf("WARNING: cannot determine user count at startup (%v); API requests will be refused until the database responds", err)
	case count == 0:
		log.Println("No users configured; running in open mode (create first user via API or UI)")
	default:
		log.Printf("User authentication enabled (%d users)", count)
	}
	return users, nil
}

// wireSecrets gives eng what it reads variables, connections and secrets with.
func wireSecrets(eng *engine.Engine, s store.Store, cfg *crypto.Config, ext *extensions.Registry) {
	chain := secrets.NewDefaultChain(cfg)
	eng.VarStore = engine.NewVarStoreAdapter(s, cfg)
	eng.ConnResolver = engine.NewConnectionResolver(s, chain)
	tokens := tokenSource(ext)
	if tokens != nil {
		eng.ConnResolver.SetTokenSource(tokens)
	}

	// ADR-041: secret:// references into the workspace's secret stores.
	ss, ok := s.(store.SecretStoreStore)
	if !ok {
		return
	}
	providers := secretstore.NewRegistry(secretstore.Builtin()...)
	for _, p := range ext.SecretStoreProviders {
		providers.Add(p)
	}
	stores := engine.NewSecretStoreResolver(ss, providers, chain)
	if tokens != nil {
		stores.SetTokenSource(tokens)
	}
	chain.Register(stores)
	eng.SecretStores = stores
	log.Printf("[secrets] secret stores: providers %v", providers.Names())
}

// tokenSource is where OIDC tokens for workload identity come from: the
// distribution, or else files that the platform writes. nil means nowhere.
func tokenSource(ext *extensions.Registry) identity.TokenSource {
	if ext.TokenSource != nil {
		return ext.TokenSource
	}
	files := identity.FileTokenSourceFromEnv()
	if files == nil {
		return nil // not files: a nil pointer in the interface is not nil
	}
	log.Printf("OIDC token source: %s (the machine's identity; honours %s)", identity.FilesEnv, identity.AmbientEnv)
	return files
}

// wireExtensions gives eng the executors, notifications and lineage of this build.
func wireExtensions(eng *engine.Engine, ext *extensions.Registry) {
	if n := len(ext.Executors); n > 0 {
		eng.Executors = ext.Executors
		log.Printf("Enterprise: %d external executor(s) registered", n)
	}
	if ext.Notifier != nil {
		eng.Notifier = ext.Notifier
		if ext.Notifier.Enabled() {
			log.Printf("Notifications enabled (%s)", ext.Notifier.Name())
		}
	}
	if ext.OpenLineage != nil {
		eng.Lineage = ext.OpenLineage
	}
}
