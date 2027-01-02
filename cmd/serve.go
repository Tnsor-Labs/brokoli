package cmd

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"os"

	"github.com/Tnsor-Labs/brokoli/api"
	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"github.com/Tnsor-Labs/brokoli/pkg/runas"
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
	RunE:  func(cmd *cobra.Command, _ []string) error { return runServe(cmd.Context()) },
}

// runServe puts a server together and runs it until it is told to stop.
//
// The order of the steps matters, and so does the order of the defers, which
// is its reverse: what is closed last is what the rest still needs while it
// stops. The scripts go last, after the store, and so without a word about the
// runs that the engine could not wait for: those are interrupted, as recovery
// will find, and their scripts have not failed.
func runServe(ctx context.Context) error {
	// Before anything runs user code: a deployment that asked for user
	// code to run as separate users must not start running it as root.
	if err := runas.Check(); err != nil {
		return err
	}
	defer startTracing(ctx)()
	syncPortEnvForSelfReferences(host, port)
	ext := loadExtensions()

	defer codeexec.CloseGlobalPool()
	s, err := openStore(ext)
	if err != nil {
		return err
	}
	defer s.Close()
	eng := newEngine(s)
	defer closeEngine(eng)

	// Before the recovery below: here the platform installs the hooks that
	// recovery asks whether a run is still at work on a remote worker. A sweep
	// without them starts such a run a second time, and every restart sweeps.
	if startPlatformServices(ext, RunMode, s, eng) {
		defer ext.Platform.StopServices()
	}
	// Runs that an earlier process left unfinished (#9). Before the scheduler
	// and the worker take new ones, so that none of those is seen half made
	// and taken for an orphan.
	if _, err := eng.RecoverNonTerminalRuns(); err != nil {
		log.Printf("WARNING: startup recovery failed: %v", err)
	}
	startRunRetention(eng)
	wireCancelBroadcaster(eng, ext)
	if err := wireJobQueue(eng, s, ext, RunMode); err != nil {
		return err
	}

	ui, auth := uiBundle(), apiKeyAuth()
	users, err := openUserStore(s)
	if err != nil {
		return err
	}
	cryptoCfg, err := setUpEncryption(s)
	if err != nil {
		return err
	}
	wireSecrets(eng, s, cryptoCfg, ext)
	wireExtensions(eng, ext)
	wireDataCapIssuer(eng)
	wireGenerators(eng, s, ext, RunMode)

	// The scheduler, in the modes that have one. serveWithScheduler starts it,
	// at the very end.
	var sched *engine.Scheduler
	if RunMode == "all" || RunMode == "scheduler" {
		created, stop := newScheduler(eng, s)
		defer stop()
		sched = created

		// Agent triggers (ADR-047): run events delivered to agents. The
		// dispatcher works only while this scheduler leads.
		if stop, err := api.StartAgentTriggers(s, users, cryptoCfg, sched, os.Getenv("BROKOLI_PUBLIC_URL")); err != nil {
			log.Printf("agent triggers unavailable: %v", err)
		} else {
			defer stop()
		}
	}

	switch RunMode {
	case "worker":
		return runWorker(ctx, eng, s, ext)
	case "scheduler":
		// Health, metrics and /health/leader only: no UI, no accounts, no API.
		log.Printf("Scheduler mode: starting HTTP server (health/metrics/leader) on port %d", port)
		srv := api.NewMinimalServer(port, s, eng, sched)
		srv.Host = host
		return serveWithScheduler(sched, srv.Start)
	default:
		srv := api.NewServer(port, s, eng, ui, auth, users, sched, ext, cryptoCfg)
		srv.Host = host
		return serveWithScheduler(sched, srv.Start)
	}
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

func Execute() error {
	return rootCmd.Execute()
}
