package cmd

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/spf13/cobra"
)

var importCmd = &cobra.Command{
	Use:   "import <file.yaml>",
	Short: "Import a pipeline from a YAML file",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		data, err := os.ReadFile(args[0])
		if err != nil {
			return fmt.Errorf("read file: %w", err)
		}

		p, err := engine.ImportPipelineYAML(data)
		if err != nil {
			return fmt.Errorf("parse YAML: %w", err)
		}
		if err := p.Validate(); err != nil {
			return fmt.Errorf("validate pipeline: %w", err)
		}

		db, _ := cmd.Flags().GetString("db")
		s, err := store.NewStore(db)
		if err != nil {
			return fmt.Errorf("open database: %w", err)
		}
		defer s.Close()

		// Without a workspace the server would not list it.
		p.WorkspaceID, _ = cmd.Flags().GetString("workspace")
		p.Source = models.PipelineSourceUI
		if err := s.CreatePipeline(p); err != nil {
			return fmt.Errorf("create pipeline: %w", err)
		}

		fmt.Printf("Imported pipeline %q (ID: %s)\n", p.Name, p.ID)
		fmt.Printf("  Nodes: %d\n", len(p.Nodes))
		fmt.Printf("  Edges: %d\n", len(p.Edges))
		return nil
	},
}

var exportCmd = &cobra.Command{
	Use:   "export <pipeline>",
	Short: "Export a pipeline to YAML",
	Long: `Writes a pipeline as YAML, for import into this or another server. Name it by
its id or its pipeline_id.

The file has everything but what belongs to the server: its internal id, its
workspace, and its webhook token, which is a secret. A dependency on another
pipeline is written with that pipeline's internal id, which is different on
another server.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		db, _ := cmd.Flags().GetString("db")
		s, err := store.NewStore(db)
		if err != nil {
			return fmt.Errorf("open database: %w", err)
		}
		defer s.Close()

		p, err := namedPipeline(s, args[0])
		if err != nil {
			return err
		}

		data, err := engine.ExportPipelineYAML(p)
		if err != nil {
			return fmt.Errorf("export YAML: %w", err)
		}

		outFile, _ := cmd.Flags().GetString("output")
		if outFile != "" {
			if err := os.WriteFile(outFile, data, 0o644); err != nil {
				return fmt.Errorf("write file: %w", err)
			}
			fmt.Printf("Exported to %s\n", outFile)
		} else {
			fmt.Print(string(data))
		}
		return nil
	},
}

// namedPipeline finds a pipeline by its id or its pipeline_id. The command
// works on the whole database, where several workspaces may use one
// pipeline_id.
func namedPipeline(s store.Store, ref string) (*models.Pipeline, error) {
	p, err := s.GetPipeline(ref)
	if err == nil {
		return p, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("get pipeline: %w", err)
	}
	all, err := s.ListPipelines()
	if err != nil {
		return nil, fmt.Errorf("list pipelines: %w", err)
	}
	var found []string
	for i := range all {
		if all[i].PipelineID == ref {
			p = &all[i]
			found = append(found, fmt.Sprintf("%s (workspace %s)", p.ID, p.WorkspaceID))
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("no pipeline has the id or pipeline_id %q", ref)
	case 1:
		return p, nil
	}
	return nil, fmt.Errorf("several workspaces have a pipeline %q, so use its id: %s", ref, strings.Join(found, ", "))
}

func init() {
	for _, c := range []*cobra.Command{importCmd, exportCmd} {
		c.Flags().String("db", defaultDatabasePath(), "Database path or PostgreSQL URL")
	}
	importCmd.Flags().String("workspace", models.DefaultWorkspaceID, "Workspace to put the pipeline in")
	exportCmd.Flags().StringP("output", "o", "", "Output file (defaults to stdout)")
	rootCmd.AddCommand(importCmd)
	rootCmd.AddCommand(exportCmd)
}
