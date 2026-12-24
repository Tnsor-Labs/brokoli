package cmd

import (
	"database/sql"
	"errors"
	"fmt"
	"os"

	"github.com/Tnsor-Labs/brokoli/api"
	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/spf13/cobra"
)

var (
	migrateFrom      string
	migrateTo        string
	migrateDryRun    bool
	migrateOverwrite bool
)

var migrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Copy everything to another database (SQLite to PostgreSQL, or back)",
	Long: `Copy everything from one Brokoli database to another.

Stop the server first. Both databases are brought to the schema of this
version. The copy is one transaction: if anything cannot be copied, the target
stays as it was and the command fails.

A target that is already in use is refused, unless --overwrite is given.
Credentials are copied encrypted, so start the server on the new database with
the same encryption key.

Examples:
  # SQLite to PostgreSQL
  brokoli migrate --from ./brokoli.db --to postgres://user:pass@host:5432/brokoli

  # PostgreSQL to SQLite
  brokoli migrate --from postgres://user:pass@host:5432/brokoli --to ./copy.db

  # Check and count, and copy nothing
  brokoli migrate --from ./brokoli.db --to postgres://... --dry-run`,
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE:         runMigrate,
}

func init() {
	migrateCmd.Flags().StringVar(&migrateFrom, "from", "", "Source database path or PostgreSQL URL (required)")
	migrateCmd.Flags().StringVar(&migrateTo, "to", "", "Target database path or PostgreSQL URL (required)")
	migrateCmd.Flags().BoolVar(&migrateDryRun, "dry-run", false, "Check and count, and copy nothing")
	migrateCmd.Flags().BoolVar(&migrateOverwrite, "overwrite", false, "Replace what a target that is in use holds")
	_ = migrateCmd.MarkFlagRequired("from")
	_ = migrateCmd.MarkFlagRequired("to")
	rootCmd.AddCommand(migrateCmd)
}

// openForCopy opens a database with all the tables of this version: a server
// creates some of them itself when it starts, or when it needs one.
func openForCopy(uri string) (store.Store, error) {
	s, err := store.NewStore(uri)
	if err != nil {
		return nil, err
	}
	db, ok := s.RawDB().(*sql.DB)
	if !ok {
		return nil, errors.Join(fmt.Errorf("%T is not a database this can copy", s), s.Close())
	}
	if err := api.EnsureTables(db); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	if _, err := engine.NewSQLArtifactStore(db, store.DriverName(uri), ""); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

func runMigrate(cmd *cobra.Command, _ []string) error {
	if migrateFrom == migrateTo {
		return errors.New("--from and --to are the same database")
	}
	// Opening a SQLite file that does not exist creates it, so a mistyped
	// path would copy an empty database.
	if store.DriverName(migrateFrom) == "sqlite" {
		if _, err := os.Stat(migrateFrom); err != nil {
			return fmt.Errorf("source: %w", err)
		}
	}
	src, err := openForCopy(migrateFrom)
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer src.Close()
	dst, err := openForCopy(migrateTo)
	if err != nil {
		return fmt.Errorf("open target: %w", err)
	}
	defer dst.Close()

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "From: %s\nTo:   %s\n\n", store.Describe(migrateFrom), store.Describe(migrateTo))
	tables, err := store.CopyAll(cmd.Context(), src, dst, store.CopyOptions{Overwrite: migrateOverwrite, DryRun: migrateDryRun})
	if errors.Is(err, store.ErrTargetNotEmpty) {
		return fmt.Errorf("%w. Use a new database, or --overwrite to replace what it holds", err)
	}
	if err != nil {
		return fmt.Errorf("nothing was copied: %w", err)
	}
	var total int64
	for _, t := range tables {
		fmt.Fprintf(out, "  %-32s %d rows\n", t.Name, t.Rows)
		total += t.Rows
	}
	if migrateDryRun {
		fmt.Fprintf(out, "\nDry run: %d rows in %d tables would be copied.\n", total, len(tables))
		return nil
	}
	fmt.Fprintf(out, "\nCopied %d rows in %d tables. Start the server on the new database with the same encryption key.\n", total, len(tables))
	return nil
}
