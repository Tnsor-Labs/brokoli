package cmd

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/taskbundlev2"
	"github.com/Tnsor-Labs/brokoli/pkg/taskharness"
	"github.com/Tnsor-Labs/brokoli/pkg/taskinterface"
)

func newBundleInspectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "inspect <bundle>",
		Short: "Show what is in a task bundle and whether this machine can run it",
		Long: `Reads a task bundle, checks every file in it against its manifest, and shows
its payloads: the versions of the task for different runtimes and platforms. It
says which payload this machine would run, or why it cannot run any.

With --json it prints the manifest.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			archive, manifest, err := readBundle(args[0])
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(manifest)
			}
			return describeBundle(out, archive, manifest)
		},
	}
	cmd.Flags().Bool("json", false, "print the manifest as JSON")
	return cmd
}

// readBundle reads a bundle and verifies its files.
func readBundle(path string) ([]byte, *taskbundlev2.Manifest, error) {
	archive, err := os.ReadFile(path) // #nosec G304 -- a path the operator passed on their own command line
	if err != nil {
		return nil, nil, err
	}
	dir, err := os.MkdirTemp("", "brokoli-bundle-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(dir)
	manifest, err := taskbundlev2.Extract(archive, dir)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return archive, manifest, nil
}

func describeBundle(w io.Writer, archive []byte, manifest *taskbundlev2.Manifest) error {
	var size int64
	for _, f := range manifest.Files {
		size += f.Size
	}
	fmt.Fprintf(w, "%s\n", manifest.Name)
	fmt.Fprintf(w, "digest: %s\n", taskbundlev2.DigestOf(archive))
	fmt.Fprintf(w, "files:  %d, %d bytes, all as the manifest says\n\n", len(manifest.Files), size)

	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "PAYLOAD\tRUNTIME\tPLATFORM\tENTRYPOINT\tEFFECTS")
	for _, p := range manifest.Payloads {
		fmt.Fprintf(table, "%s\t%s\t%s/%s\t%s\t%s\n",
			p.ID, strings.TrimSpace(p.Runtime+" "+p.Requires), p.OS, p.Arch, entrypointText(p.Entrypoint), p.Effects)
	}
	if err := table.Flush(); err != nil {
		return err
	}

	payload, rt, err := engine.SelectTaskPayload(manifest)
	if err != nil {
		fmt.Fprintf(w, "\nThis machine cannot run it: %v\n", err)
		return nil
	}
	fmt.Fprintf(w, "\nThis machine runs %s with %s (%s).\n", payload.ID, rt.Version, rt.Path)
	return nil
}

func entrypointText(e taskbundlev2.Entrypoint) string {
	switch {
	case e.Module != "":
		return e.Module + "#" + e.Symbol
	case e.Executable != "":
		return e.Executable
	}
	return strings.Join(slices.Concat(e.Command, e.Args), " ")
}

func newBundleRunCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run <bundle>",
		Short: "Run a task bundle on this machine, without a server",
		Long: `Runs the task of a bundle the way a pipeline run does, with rows from a file,
and writes its output as one JSON object per line.

  brokoli bundle run daily-rollup.tar.gz --input rows.ndjson --param region=emea

What a task takes and returns is declared in the pipeline that uses it. Name the
pipeline's file to have both checked, and to use the timeout, the limits and the
parameters it sets:

  brokoli bundle run daily-rollup.tar.gz --pipeline pipeline.json --input rows.ndjson

Without --pipeline a task that is given --input returns rows, and any other task
returns one value. --returns says otherwise.

The input is a file of JSON objects, one after another or in one array, or - for
the standard input.

This is not a sandbox. The task runs as you, and what it does to other systems
is done, also when its bundle says that it must not run twice. It sees the
variables of your environment that a server passes on, which are few:
BROKOLI_CODE_PASS_ENV names more.`,
		Args: cobra.ExactArgs(1),
		RunE: runBundle,
	}
	f := cmd.Flags()
	f.String("input", "", "file with the rows the task receives, or - for the standard input")
	f.StringArray("param", nil, "a parameter of the run, as name=value (repeatable)")
	f.String("pipeline", "", "pipeline file (JSON or YAML) that declares what the task takes and returns")
	f.String("node", "", "the task's node in --pipeline, when it has several")
	f.String("returns", "", "what the task returns without --pipeline: dataset, scalar, artifact or collection")
	f.String("out", "", "write the output to this file instead of the standard output")
	f.String("files", "", "folder that keeps the files the task returns")
	f.Duration("timeout", 0, "stop the task after this long (default: the pipeline's timeout, or 30s)")
	return cmd
}

func runBundle(cmd *cobra.Command, args []string) (err error) {
	cmd.SilenceUsage = true
	flags := cmd.Flags()
	inputPath, _ := flags.GetString("input")
	params, _ := flags.GetStringArray("param")
	pipelinePath, _ := flags.GetString("pipeline")
	nodeID, _ := flags.GetString("node")
	returns, _ := flags.GetString("returns")
	outPath, _ := flags.GetString("out")
	filesDir, _ := flags.GetString("files")
	timeout, _ := flags.GetDuration("timeout")

	archive, manifest, err := readBundle(args[0])
	if err != nil {
		return err
	}
	trial := engine.BundleTrial{Archive: archive}
	if pipelinePath != "" {
		if returns != "" {
			return errors.New("--returns and --pipeline both say what the task returns, so give one of them")
		}
		err = trialOfPipeline(&trial, pipelinePath, nodeID, params)
	} else {
		if nodeID != "" {
			return errors.New("--node names a node of a pipeline, so it needs --pipeline")
		}
		trial.Node.Interface, err = plainInterface(inputPath != "", returns)
		if err == nil {
			trial.Params, err = textParameters(params)
		}
	}
	if err != nil {
		return err
	}
	if timeout > 0 {
		if trial.Node.Config == nil {
			trial.Node.Config = map[string]any{}
		}
		trial.Node.Config["timeout"] = math.Ceil(timeout.Seconds())
	}
	if inputPath != "" {
		if trial.Input, err = readInputRows(cmd.InOrStdin(), inputPath); err != nil {
			return err
		}
	}
	if filesDir != "" {
		trial.Files = artifact.NewLocalDiskStore(filesDir)
	}

	// Everything but the output goes to the standard error, so the output can
	// be piped on.
	said := cmd.ErrOrStderr()
	payload, rt, err := engine.SelectTaskPayload(manifest)
	if err != nil {
		return err
	}
	fmt.Fprintf(said, "Running %s of %s with %s (%s), as you and without a sandbox.\n", payload.ID, manifest.Name, rt.Version, rt.Path)
	if payload.Effects != taskbundlev2.EffectPure {
		fmt.Fprintf(said, "Its effects are %s: what it does to other systems is done for real.\n", payload.Effects)
	}
	trial.Handlers = taskharness.Handlers{
		OnLog:      func(l taskharness.Log) { fmt.Fprintf(said, "[%s] %s\n", l.Level, l.Message) },
		OnWarning:  func(w taskharness.Warning) { fmt.Fprintf(said, "[warning] %s\n", w.Message) },
		OnProgress: func(p taskharness.Progress) { fmt.Fprintf(said, "progress: %v %s\n", p.Completed, p.Unit) },
		Stderr:     said,
	}

	begun := time.Now()
	out, err := trial.Run(cmd.Context())
	if err != nil {
		return err
	}
	fmt.Fprintf(said, "Done in %s, %d row(s).\n", time.Since(begun).Round(time.Millisecond), len(out.Rows))

	w := cmd.OutOrStdout()
	if outPath != "" {
		f, err := os.Create(outPath) // #nosec G304 -- a path the operator passed on their own command line
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, f.Close()) }()
		return writeRows(f, out)
	}
	return writeRows(w, out)
}

// trialOfPipeline takes the task's node and the run's parameters from a
// pipeline's file.
func trialOfPipeline(trial *engine.BundleTrial, path, nodeID string, params []string) error {
	raw, err := os.ReadFile(path) // #nosec G304 -- a path the operator passed on their own command line
	if err != nil {
		return err
	}
	pipe, err := engine.ImportPipelineYAML(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if trial.Node, err = taskNode(pipe, nodeID); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	given, err := textParameters(params)
	if err != nil {
		return err
	}
	if len(pipe.Parameters) == 0 {
		trial.Params = maps.Clone(pipe.Params)
		if trial.Params == nil {
			trial.Params = map[string]string{}
		}
		maps.Copy(trial.Params, given)
		return nil
	}
	submitted := make(map[string]any, len(given))
	for name, text := range given {
		submitted[name] = typedValue(text)
	}
	trial.Parameters, err = taskinterface.ResolveParameters(pipe.Parameters, submitted)
	return err
}

// taskNode returns the task named id, or the only one there is.
func taskNode(pipe *models.Pipeline, id string) (models.Node, error) {
	var tasks []string
	var found models.Node
	for _, n := range pipe.Nodes {
		if n.Type != models.NodeTypeTask {
			continue
		}
		tasks = append(tasks, n.ID)
		if id == "" || n.ID == id {
			found = n
		}
	}
	switch {
	case len(tasks) == 0:
		return found, errors.New("the pipeline has no task node")
	case id == "" && len(tasks) > 1:
		return found, fmt.Errorf("the pipeline has several tasks, so name one with --node: %s", strings.Join(tasks, ", "))
	case found.ID == "":
		return found, fmt.Errorf("the pipeline has no task %q; its tasks are %s", id, strings.Join(tasks, ", "))
	}
	return found, nil
}

// plainInterface is the interface of a task that nothing declares one for.
func plainInterface(hasInput bool, returns string) (map[string]any, error) {
	port := func(kind taskinterface.ValueKind) map[string]any {
		return map[string]any{"value": map[string]any{"kind": string(kind)}}
	}
	kinds := []taskinterface.ValueKind{
		taskinterface.ValueDataset, taskinterface.ValueScalar, taskinterface.ValueArtifact, taskinterface.ValueCollection,
	}
	kind := taskinterface.ValueKind(returns)
	if returns == "" {
		kind = taskinterface.ValueScalar
		if hasInput {
			kind = taskinterface.ValueDataset
		}
	} else if !slices.Contains(kinds, kind) {
		return nil, fmt.Errorf("--returns %s: a task returns one of %v", returns, kinds)
	}
	inputs := map[string]any{}
	if hasInput {
		inputs["input"] = port(taskinterface.ValueDataset)
	}
	return map[string]any{"inputs": inputs, "outputs": map[string]any{"result": port(kind)}}, nil
}

// textParameters reads name=value pairs.
func textParameters(pairs []string) (map[string]string, error) {
	params := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		name, value, ok := strings.Cut(pair, "=")
		if !ok || name == "" {
			return nil, fmt.Errorf("--param %s: write it as name=value", pair)
		}
		params[name] = value
	}
	return params, nil
}

// typedValue is a declared parameter's value: JSON where the text is JSON,
// and otherwise the text.
func typedValue(text string) any {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return text
	}
	return common.NormalizeJSONNumbers(v)
}

// readInputRows reads JSON objects, one after another or in arrays.
func readInputRows(stdin io.Reader, path string) (*common.DataSet, error) {
	r := stdin
	if path != "-" {
		f, err := os.Open(path) // #nosec G304 -- a path the operator passed on their own command line
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	dec := json.NewDecoder(bufio.NewReader(r))
	dec.UseNumber()
	ds := &common.DataSet{Rows: []common.DataRow{}}
	for {
		var v any
		if err := dec.Decode(&v); errors.Is(err, io.EOF) {
			return ds, nil
		} else if err != nil {
			return nil, fmt.Errorf("read the input %s after %d row(s): %w", path, len(ds.Rows), err)
		}
		values, isList := v.([]any)
		if !isList {
			values = []any{v}
		}
		for _, v := range values {
			row, ok := common.NormalizeJSONNumbers(v).(map[string]any)
			if !ok {
				return nil, fmt.Errorf("read the input %s: row %d is not a JSON object", path, len(ds.Rows)+1)
			}
			ds.Rows = append(ds.Rows, row)
		}
	}
}

// writeRows writes one JSON object per line, in the form a task's contract
// gives to bytes.
func writeRows(w io.Writer, ds *common.DataSet) error {
	buf := bufio.NewWriter(w)
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	for _, row := range ds.Rows {
		row, _ = common.TagBytes(row)
		if err := common.WriteJSON(row, enc.Encode); err != nil {
			return err
		}
	}
	return buf.Flush()
}

func init() {
	bundleCmd.AddCommand(newBundleInspectCmd(), newBundleRunCmd())
}
