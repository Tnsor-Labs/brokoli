package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
)

// plugins command group — lists, installs, inspects, tests, and
// removes plugins. Not a daemon operation; all commands act on the
// on-disk plugin directory directly and don't require a running
// Brokoli server.

var pluginsCmd = &cobra.Command{
	Use:   "plugins",
	Short: "Manage Brokoli plugins (connectors and custom node types)",
	Long: `Plugins extend Brokoli with new source/sink/transform node types
from outside the core binary. Each plugin is an executable that speaks
the Brokoli plugin protocol over stdin/stdout; the host launches it
when a pipeline node with that type runs.

Plugins live in ~/.brokoli/plugins/ by default (override with the
BROKOLI_PLUGIN_DIR environment variable). Each plugin is its own
subdirectory containing manifest.json + an executable.`,
}

var pluginsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List installed plugins and the node types they register",
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := plugins.NewManager(plugins.DefaultDir())
		if err != nil {
			return err
		}
		installed := mgr.List()
		if len(installed) == 0 {
			fmt.Printf("No plugins installed in %s\n", mgr.Dir())
			fmt.Println("Install one with: brokoli plugins install <path-or-url>")
			return nil
		}
		fmt.Printf("Plugin directory: %s\n\n", mgr.Dir())
		fmt.Printf("%-20s %-12s %s\n", "NAME", "VERSION", "NODE TYPES")
		for _, p := range installed {
			types := make([]string, 0, len(p.NodeTypes))
			for _, nt := range p.NodeTypes {
				types = append(types, nt.Type)
			}
			fmt.Printf("%-20s %-12s %s\n", p.Name, p.Version, join(types, ", "))
		}
		return nil
	},
}

var (
	pluginsInstallFrom     string
	pluginsInstallIndexURL string
)

var pluginsInstallCmd = &cobra.Command{
	Use:   "install <source>",
	Short: "Install a plugin from the community catalog, a package archive (.bkg), or a local directory",
	Long: `Install a plugin into the Brokoli plugin directory.

Without --from, <source> is a local path and two shapes are supported:
  - a package archive (.bkg — see ADR-016): a gzipped tar carrying a
    manifest with per-platform/runtime payloads. Installation selects
    the first payload feasible on this host (native os/arch match, or an
    interpreter satisfying the payload's requirement), verifies its
    integrity hash, and runs the plugin's own 'spec' as a drift check —
    all before anything lands in the plugin directory.
  - a local plugin directory (manifest.json + executable), copied as-is.

With --from community, <source> is a plugin NAME resolved against the
community catalog index (ADR-016 §5): a static JSON catalog of names,
versions, archive URLs, and SHA-256 digests. The named entry's archive
is downloaded and its bytes verified against the digest the index
published — no bytes reach the installer on a mismatch — then installed
through the same package path above (tree-hash check plus the plugin's
own spec drift check). The index URL comes from --index-url, else the
` + plugins.IndexEnvVar + ` environment variable, else the built-in
default.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if pluginsInstallFrom != "" {
			return runCommunityInstall(cmd.Context(), pluginsInstallFrom, args[0])
		}
		src := args[0]
		srcInfo, err := os.Stat(src)
		if err != nil {
			return fmt.Errorf("source %q: %w", src, err)
		}
		if !srcInfo.IsDir() {
			dir := plugins.DefaultDir()
			installed, err := plugins.InstallArchive(src, dir)
			if err != nil {
				return err
			}
			printInstalled(installed)
			return nil
		}
		// Load the source's manifest to learn the plugin name, then
		// copy the directory into ~/.brokoli/plugins/<name>.
		man, err := plugins.LoadManifest(src)
		if err != nil {
			return fmt.Errorf("source %q is not a valid plugin: %w", src, err)
		}
		dir := plugins.DefaultDir()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create plugin dir %s: %w", dir, err)
		}
		dst := filepath.Join(dir, man.Name)
		if _, err := os.Stat(dst); err == nil {
			return fmt.Errorf("plugin %q is already installed at %s — remove it first with 'brokoli plugins remove %s'",
				man.Name, dst, man.Name)
		}
		if err := copyTree(src, dst); err != nil {
			return fmt.Errorf("copy plugin: %w", err)
		}
		// Verify the freshly-copied manifest loads cleanly, and that the
		// plugin's own spec agrees with it (the drift check package
		// installs get; directory installs deserve it too).
		copied, err := plugins.LoadManifest(dst)
		if err != nil {
			_ = os.RemoveAll(dst)
			return fmt.Errorf("installed plugin failed to load: %w", err)
		}
		if err := plugins.VerifySpec(copied); err != nil {
			_ = os.RemoveAll(dst)
			return err
		}
		printInstalled(copied)
		return nil
	},
}

func printInstalled(m *plugins.Manifest) {
	fmt.Printf("Installed plugin %s %s at %s\n", m.Name, m.Version, m.Dir())
	fmt.Printf("  Registers node types: ")
	for i, nt := range m.NodeTypes {
		if i > 0 {
			fmt.Print(", ")
		}
		fmt.Print(nt.Type)
	}
	fmt.Println()
}

var pluginsRemoveCmd = &cobra.Command{
	Use:     "remove <name>",
	Aliases: []string{"uninstall", "rm"},
	Short:   "Remove an installed plugin",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := plugins.NewManager(plugins.DefaultDir())
		if err != nil {
			return err
		}
		if mgr.Get(args[0]) == nil {
			return fmt.Errorf("plugin %q is not installed", args[0])
		}
		if err := mgr.Remove(args[0]); err != nil {
			return err
		}
		fmt.Printf("Removed plugin %s\n", args[0])
		return nil
	},
}

var pluginsInspectCmd = &cobra.Command{
	Use:     "inspect <name>",
	Aliases: []string{"show"},
	Short:   "Show an installed plugin's manifest",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := plugins.NewManager(plugins.DefaultDir())
		if err != nil {
			return err
		}
		man := mgr.Get(args[0])
		if man == nil {
			return fmt.Errorf("plugin %q is not installed", args[0])
		}
		buf, err := json.MarshalIndent(man, "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(buf))
		fmt.Printf("\nInstalled at: %s\n", man.Dir())
		fmt.Printf("Binary:       %s\n", man.BinaryPath())
		return nil
	},
}

var pluginsTestCmd = &cobra.Command{
	Use:   "test <name>",
	Short: "Run the plugin's check command against an empty config (smoke test)",
	Long: `Launches the plugin with its check subcommand, passing an empty
config. Useful for verifying that an installed plugin is executable and
its protocol handshake works end-to-end. Real connection validation
requires a real config, which the UI's "Test Connection" button
provides.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		mgr, err := plugins.NewManager(plugins.DefaultDir())
		if err != nil {
			return err
		}
		man := mgr.Get(args[0])
		if man == nil {
			return fmt.Errorf("plugin %q is not installed", args[0])
		}
		runner := plugins.NewRunner(man, 30*time.Second)
		runner.LogHandler = func(level plugins.LogLevel, msg string) {
			fmt.Fprintf(os.Stderr, "  [%s] %s\n", level, msg)
		}
		if err := runner.Check(context.Background(), plugins.Config{}); err != nil {
			return fmt.Errorf("check failed: %w", err)
		}
		fmt.Printf("Plugin %s: ok\n", man.Name)
		return nil
	},
}

// maxCommunityArchiveBytes bounds a community-catalog download, mirroring the
// server-side install-by-name ceiling.
const maxCommunityArchiveBytes = 256 << 20 // 256 MiB

// runCommunityInstall resolves a plugin name against the community catalog
// index, downloads the digest-verified archive, and installs it through the
// normal archive path (which re-verifies the payload tree hash and runs the
// plugin's spec). It mirrors the server-side InstallByName handler.
func runCommunityInstall(ctx context.Context, from, name string) error {
	if from != "community" {
		return fmt.Errorf("unknown --from %q: only \"community\" is supported", from)
	}
	indexURL := pluginsInstallIndexURL
	if indexURL == "" {
		indexURL = plugins.IndexURL()
	}

	idx, err := plugins.FetchIndex(ctx, indexURL)
	if err != nil {
		return err
	}
	entry := idx.FindEntry(name)
	if entry == nil {
		return fmt.Errorf("no plugin named %q in the community catalog at %s", name, indexURL)
	}

	tmp, err := os.CreateTemp("", "brokoli-community-*.bkg")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := plugins.DownloadArchive(ctx, entry.ArchiveURL, entry.SHA256, tmpPath, maxCommunityArchiveBytes); err != nil {
		return err
	}

	installed, err := plugins.InstallArchive(tmpPath, plugins.DefaultDir())
	if err != nil {
		return err
	}
	printInstalled(installed)
	return nil
}

var (
	pluginsPackageOut    string
	pluginsPackageVerify bool
)

var pluginsPackageCmd = &cobra.Command{
	Use:   "package <staging-dir>",
	Short: "Build a distributable .bkg package from a staging directory (ADR-016)",
	Long: `Build a .bkg package from a staging directory.

The staging directory holds a manifest.json describing the plugin and one
directory per payload (the files that payload ships), referenced by each
payload's "path". This computes every payload's canonical tree hash, fills
it into the manifest, validates the result, and writes a gzipped tar —
manifest.json at the root, each payload tree under its path — that
'brokoli plugins install' accepts.

The output is reproducible: the same staging bytes produce a byte-identical
archive. The command prints the archive's SHA-256, which is the digest a
catalog index publishes for the package.

With --verify, the freshly built package is installed into a throwaway
directory, which re-checks the payload tree hash and runs the plugin's own
'spec' against the manifest (the ADR-016 drift check) — a publish-time smoke
test. --verify needs the payload's runtime available on this host.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runPackage(args[0], pluginsPackageOut, pluginsPackageVerify)
	},
}

// runPackage builds a .bkg from stagingDir and, when verify is set, installs
// it into a temporary directory as a smoke test.
func runPackage(stagingDir, out string, verify bool) error {
	m, outPath, archiveSHA, err := plugins.PackageDir(stagingDir, out)
	if err != nil {
		return err
	}

	fmt.Printf("Built %s\n", outPath)
	fmt.Printf("  Plugin:  %s %s\n", m.Name, m.Version)
	fmt.Printf("  SHA-256: %s\n", archiveSHA)
	fmt.Printf("  Payloads:\n")
	for _, p := range m.Payloads {
		fmt.Printf("    - %s %s/%s  (tree %s)\n", p.Runtime, p.OS, p.Arch, p.SHA256[:12])
	}

	if verify {
		tmp, err := os.MkdirTemp("", "brokoli-pkg-verify-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		if _, err := plugins.InstallArchive(outPath, tmp); err != nil {
			return fmt.Errorf("verify: %w", err)
		}
		fmt.Printf("  Verified: installed and spec agrees with the manifest\n")
	}
	return nil
}

var (
	pluginsSpecRuntime    string
	pluginsSpecEntrypoint string
	pluginsSpecArgs       []string
	pluginsSpecRequires   []string
)

var pluginsSpecCmd = &cobra.Command{
	Use:   "spec <payload-dir>",
	Short: "Run an uninstalled payload's spec and print its JSON",
	Long: `Run the 'spec' command of a built payload directory and print the
plugin's raw spec output (name, version, node types, config schema).

This runs the plugin itself, so the community build CI can derive a
manifest's node types from the plugin rather than a hand-written list
(ADR-016: the manifest must agree with spec). The payload's runtime must
be available on this host; for a native payload, the host must match the
build platform.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runSpec(cmd.Context(), args[0])
	},
}

func runSpec(ctx context.Context, payloadDir string) error {
	if pluginsSpecRuntime == "" || pluginsSpecEntrypoint == "" {
		return fmt.Errorf("--runtime and --entrypoint are required")
	}
	requires := make(map[string]string, len(pluginsSpecRequires))
	for _, kv := range pluginsSpecRequires {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return fmt.Errorf("--requires %q must be key=value", kv)
		}
		requires[k] = v
	}
	out, err := plugins.RunPayloadSpec(ctx, payloadDir, pluginsSpecRuntime, pluginsSpecEntrypoint, pluginsSpecArgs, requires)
	if err != nil {
		return err
	}
	if _, err := os.Stdout.Write(out); err != nil {
		return err
	}
	if len(out) == 0 || out[len(out)-1] != '\n' {
		fmt.Println()
	}
	return nil
}

func init() {
	pluginsInstallCmd.Flags().StringVar(&pluginsInstallFrom, "from", "", `install from a registry instead of a local path (only "community" is supported)`)
	pluginsInstallCmd.Flags().StringVar(&pluginsInstallIndexURL, "index-url", "", "community catalog index URL (default: $"+plugins.IndexEnvVar+", else the built-in default)")

	pluginsPackageCmd.Flags().StringVarP(&pluginsPackageOut, "out", "o", "", "output .bkg path (default: <name>-<version>.bkg)")
	pluginsPackageCmd.Flags().BoolVar(&pluginsPackageVerify, "verify", false, "install the built package into a throwaway dir and run its spec as a smoke test")

	pluginsSpecCmd.Flags().StringVar(&pluginsSpecRuntime, "runtime", "", "runtime class: native|python|node|jvm (required)")
	pluginsSpecCmd.Flags().StringVar(&pluginsSpecEntrypoint, "entrypoint", "", "entrypoint file relative to the payload dir (required)")
	pluginsSpecCmd.Flags().StringArrayVar(&pluginsSpecArgs, "arg", nil, "fixed arg passed before the protocol command (repeatable)")
	pluginsSpecCmd.Flags().StringArrayVar(&pluginsSpecRequires, "requires", nil, "runtime version constraint, e.g. python=>=3.9 (repeatable)")

	pluginsCmd.AddCommand(pluginsListCmd)
	pluginsCmd.AddCommand(pluginsInstallCmd)
	pluginsCmd.AddCommand(pluginsPackageCmd)
	pluginsCmd.AddCommand(pluginsSpecCmd)
	pluginsCmd.AddCommand(pluginsRemoveCmd)
	pluginsCmd.AddCommand(pluginsInspectCmd)
	pluginsCmd.AddCommand(pluginsTestCmd)
	rootCmd.AddCommand(pluginsCmd)
}

// ─── helpers ──────────────────────────────────────────────────────

// copyTree recursively copies a directory. Used at install time;
// intentionally simple — no symlinks, no permission preservation
// beyond the executable bit on files that were executable in src.
func copyTree(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		srcPath := filepath.Join(src, e.Name())
		dstPath := filepath.Join(dst, e.Name())
		if e.IsDir() {
			if err := copyTree(srcPath, dstPath); err != nil {
				return err
			}
			continue
		}
		info, err := os.Stat(srcPath)
		if err != nil {
			return err
		}
		in, err := os.Open(srcPath)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			in.Close()
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			in.Close()
			out.Close()
			return err
		}
		in.Close()
		out.Close()
	}
	return nil
}

func join(s []string, sep string) string {
	out := ""
	for i, v := range s {
		if i > 0 {
			out += sep
		}
		out += v
	}
	return out
}
