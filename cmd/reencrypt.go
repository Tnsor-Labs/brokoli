package cmd

import (
	"context"
	"fmt"
	"sort"

	"github.com/Tnsor-Labs/brokoli/crypto"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/spf13/cobra"
)

var reencryptCmd = &cobra.Command{
	Use:   "reencrypt",
	Short: "Re-seal stored credentials in the envelope format (ADR-051, Stage 1b)",
	Long: `Rewrites every stored credential that is still in the legacy format into
the versioned envelope format under the active data key.

Stage 1 made new writes use the envelope format while legacy blobs kept
decrypting under the master key. This sweep closes that gap for data that
already exists, so the legacy read path can eventually be retired. It covers
connection passwords and extra, secret-typed variables, secret-store
credentials, and agent-trigger signing secrets.

The sweep is safe to re-run: a value already in the envelope format is left
untouched, so an interrupted run resumes simply by running the command again.
A value that does not decrypt under the current key is counted and left as it
is, never rewritten.

Rehearse on a copy of the database first, and run it with the server stopped or
quiesced so no credential is written while the sweep is in flight.

Examples:
  # See what would change, without writing
  brokoli reencrypt --db ./brokoli.db --dry-run

  # Perform the sweep
  brokoli reencrypt --db ./brokoli.db
  brokoli reencrypt --db postgres://user:pass@host:5432/brokoli`,
	RunE: runReencrypt,
}

var (
	reencryptDB     string
	reencryptDryRun bool
)

// ReencryptHook lets an enterprise build extend `brokoli reencrypt` without the
// core knowing its tenancy model (the same injection idiom as the api package's
// resolver funcs). Both are optional and nil in core.
//
//   - BeforeSweep runs after envelope encryption is enabled and before the core
//     sweep, to install a tenant binder on cfg so the sweep re-seals per tenant.
//   - ExtraTables runs after the core sweep, to re-seal credential tables the
//     core does not know; its per-column stats are merged into the report.
var ReencryptHook struct {
	BeforeSweep func(ctx context.Context, s store.Store, cfg *crypto.Config) error
	ExtraTables func(ctx context.Context, s store.Store, cfg *crypto.Config, dryRun bool) (map[string]*store.ReencryptStats, error)
}

func init() {
	reencryptCmd.Flags().StringVar(&reencryptDB, "db", defaultDatabasePath(), "Database path or PostgreSQL URL")
	reencryptCmd.Flags().BoolVar(&reencryptDryRun, "dry-run", false, "Report what would change without writing")
	rootCmd.AddCommand(reencryptCmd)
}

func runReencrypt(cmd *cobra.Command, args []string) error {
	ctx := context.Background()

	s, err := store.NewStore(reencryptDB)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer s.Close()

	cfg, err := loadEncryptionKey(reencryptDB)
	if err != nil {
		return err
	}
	on, err := enableEnvelopeEncryption(s, cfg)
	if err != nil {
		return err
	}
	if !on {
		return fmt.Errorf("this store has no data-key support, so the envelope format is unavailable; nothing to re-encrypt")
	}

	// An enterprise build installs per-tenant selection here (a TenantBinder on
	// cfg), so the sweep below re-seals per tenant rather than under the default
	// tenant. No-op in core.
	if ReencryptHook.BeforeSweep != nil {
		if err := ReencryptHook.BeforeSweep(ctx, s, cfg); err != nil {
			return fmt.Errorf("re-encrypt setup: %w", err)
		}
	}

	sweeper, ok := s.(store.SecretReencryptor)
	if !ok {
		return fmt.Errorf("this store does not support the re-encrypt sweep")
	}

	if reencryptDryRun {
		fmt.Println("Re-encrypt sweep (dry run) — no data will be written.")
	} else {
		fmt.Println("Re-encrypt sweep — re-sealing credentials under their tenant.")
	}
	fmt.Printf("Database: %s\n\n", store.Describe(reencryptDB))

	stats, err := sweeper.ReencryptSecrets(ctx, cfg, reencryptDryRun)
	if err != nil {
		return fmt.Errorf("re-encrypt: %w", err)
	}

	// An enterprise build sweeps its own credential tables here and merges the
	// per-column counts into the report. No-op in core.
	if ReencryptHook.ExtraTables != nil {
		extra, err := ReencryptHook.ExtraTables(ctx, s, cfg, reencryptDryRun)
		if err != nil {
			return fmt.Errorf("re-encrypt (enterprise tables): %w", err)
		}
		for k, v := range extra {
			stats[k] = v
		}
	}

	cols := make([]string, 0, len(stats))
	for k := range stats {
		cols = append(cols, k)
	}
	sort.Strings(cols)

	var totRewrite, totAlready, totSkip, totUnread, totForeign int
	fmt.Printf("%-32s %9s %9s %9s %9s %11s\n", "column", "rewrote", "already", "skipped", "foreign", "unreadable")
	for _, c := range cols {
		st := stats[c]
		fmt.Printf("%-32s %9d %9d %9d %9d %11d\n", c, st.Rewritten, st.AlreadyNew, st.Skipped, st.Foreign, st.Unreadable)
		totRewrite += st.Rewritten
		totAlready += st.AlreadyNew
		totSkip += st.Skipped
		totUnread += st.Unreadable
		totForeign += st.Foreign
	}
	fmt.Printf("%-32s %9d %9d %9d %9d %11d\n", "TOTAL", totRewrite, totAlready, totSkip, totForeign, totUnread)

	if reencryptDryRun {
		fmt.Printf("\nDry run: %d value(s) would be rewritten.\n", totRewrite)
	} else {
		fmt.Printf("\nDone: %d value(s) rewritten under their tenant.\n", totRewrite)
	}
	if totForeign > 0 {
		fmt.Printf("NOTE: %d value(s) were sealed under another tenant and were left unchanged.\n", totForeign)
	}
	if totUnread > 0 {
		fmt.Printf("WARNING: %d value(s) looked like ciphertext but would not decrypt and were left unchanged.\n", totUnread)
	}
	return nil
}
