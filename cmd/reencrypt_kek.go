package cmd

import (
	"context"
	"fmt"

	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/spf13/cobra"
)

// #nosec G101 -- the help text below describes key-encryption keys; it holds no credential.
var reencryptKEKCmd = &cobra.Command{
	Use:   "reencrypt-kek",
	Short: "Re-wrap data keys under the active key-encryption key (ADR-051)",
	Long: `Re-wraps every data key under the active key-encryption key (KEK).

Field data is not touched -- only the wrapped-key bytes and key id of each row
in data_keys change. This is how a deployment moves KEK custody: point the
server at a new KEK provider (for example an external key-management service),
then run this once so every data key is wrapped under it. After it, the
previous KEK no longer unwraps any data key, so the old key material can be
retired.

It is safe to re-run: a data key already wrapped under the active KEK is left
alone. Run it with the server stopped or quiesced.

The active KEK is whatever this build selects (the software KEK by default, or
an external provider when configured), so in a plain core deployment this is a
no-op.

Examples:
  brokoli reencrypt-kek --db ./brokoli.db
  brokoli reencrypt-kek --db postgres://user:pass@host:5432/brokoli`,
	RunE: runReencryptKEK,
}

var reencryptKEKDB string

func init() {
	reencryptKEKCmd.Flags().StringVar(&reencryptKEKDB, "db", defaultDatabasePath(), "Database path or PostgreSQL URL")
	rootCmd.AddCommand(reencryptKEKCmd)
}

func runReencryptKEK(cmd *cobra.Command, args []string) error {
	ctx := context.Background()

	s, err := store.NewStore(reencryptKEKDB)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer s.Close()

	cfg, err := loadEncryptionKey(reencryptKEKDB)
	if err != nil {
		return err
	}
	mgr, on, err := buildDEKManager(s, cfg)
	if err != nil {
		return err
	}
	if !on {
		return fmt.Errorf("this store has no data-key support; nothing to re-wrap")
	}

	fmt.Printf("Re-wrapping data keys under the active KEK.\nDatabase: %s\n\n", store.Describe(reencryptKEKDB))

	rewrapped, skipped, err := mgr.RotateKEK(ctx)
	if err != nil {
		return fmt.Errorf("rotate KEK: %w", err)
	}
	fmt.Printf("Done: %d data key(s) re-wrapped, %d already under the active KEK.\n", rewrapped, skipped)
	if rewrapped == 0 && skipped > 0 {
		fmt.Println("Every data key was already wrapped under the active KEK.")
	}
	return nil
}
