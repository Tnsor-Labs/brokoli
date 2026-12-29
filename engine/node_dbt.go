package engine

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbtmanifest"
	"github.com/Tnsor-Labs/brokoli/pkg/proctree"
	"github.com/Tnsor-Labs/brokoli/pkg/runas"
)

// dbtCommands are the subcommands this node will invoke, and the ones the UI
// offers. Anything else is refused by name rather than passed through: the
// argument list below is assembled for these, and a command with different
// flags would be handed options it does not accept -- which is exactly the
// defect this file was rewritten to fix (#348).
var dbtCommands = map[string]bool{
	"run": true, "test": true, "build": true, "seed": true,
	"snapshot": true, "compile": true, "ls": true,
}

func dbtCommandError(command string) error {
	if command == "" || dbtCommands[command] {
		return nil
	}
	return fmt.Errorf("dbt: unsupported command %q (allowed: run, test, build, seed, snapshot, compile, ls)", command)
}

// runDBT runs a dbt command against a dbt project and returns its per-model
// results. It needs dbt-core on the worker.
//
// ctx is the attempt's context, so a timeout or a cancelled run stops dbt, and
// a retry does not start a second one beside it.
func (r *Runner) runDBT(ctx context.Context, node models.Node, attempt int) (nodeExecutionResult, error) {
	command, _ := node.Config["command"].(string)
	projectDir, _ := node.Config["project_dir"].(string)
	profiles, _ := node.Config["profiles_dir"].(string)
	target, _ := node.Config["target"].(string)
	selectModels, _ := node.Config["select"].(string)
	varsJSON, _ := node.Config["vars"].(string)

	if command == "" {
		command = "run"
	}
	if err := dbtCommandError(command); err != nil {
		return nodeExecutionResult{}, err
	}
	if projectDir == "" {
		projectDir = "."
	}

	// #353 Phase 2: a conn_id generates the profile from a Brokoli
	// connection, so a dbt project needs no second copy of the warehouse
	// password. An explicit profiles_dir stays authoritative -- a project
	// with a profile it already maintains should keep using it, and
	// silently overriding that would be the wrong kind of helpful.
	generatedProfile := "" // set when the profile below is generated for this run
	if connID, _ := node.Config["conn_id"].(string); connID != "" && profiles == "" {
		generated, err := r.generateDBTProfileForNode(node, connID)
		if err != nil {
			return nodeExecutionResult{}, fmt.Errorf("dbt: %w", err)
		}
		// Removed when this node finishes, including on failure: the file
		// holds a resolved credential.
		defer generated.Cleanup()
		profiles = generated.Dir
		generatedProfile = generated.Dir
		r.log(node.ID, models.LogLevelInfo,
			"using a generated dbt profile for connection %q; the project's own profiles.yml is not consulted", connID)
	}

	args := []string{command, "--project-dir", projectDir}
	if profiles != "" {
		args = append(args, "--profiles-dir", profiles)
	}
	if target != "" {
		args = append(args, "--target", target)
	}
	if selectModels != "" {
		args = append(args, "--select", selectModels)
	}
	if varsJSON != "" {
		args = append(args, "--vars", varsJSON)
	}
	// --output json is a flag on `dbt ls` alone. Appending it to every
	// command -- which this node did until #348 -- makes dbt exit at its
	// option parser before reading the project, so run/test/build/seed
	// could never execute. The machine-readable flag those commands do
	// have is --log-format json, and the authoritative per-model result is
	// run_results.json in the project's target directory.
	if command == "ls" {
		args = append(args, "--output", "json")
	}
	args = append(args, "--log-format", "json", "--no-use-colors")

	r.log(node.ID, models.LogLevelInfo, "Running: dbt %s", strings.Join(args, " "))

	// The attempt's context, so the node's configured timeout and a
	// cancelled run both stop dbt where it is. Without it a hung invocation
	// outlived both, which no other external call in the engine allows.
	cmd := exec.CommandContext(ctx, "dbt", args...)
	cmd.Dir = projectDir
	// Only override DBT_PROFILES_DIR when one was configured. Setting it
	// unconditionally exported an empty value and overrode dbt's own
	// ~/.dbt default, so a project relying on that default could not
	// resolve its profile.
	//
	// The filtered worker environment, as code nodes get: a dbt project is
	// pipeline-author code too, and env_var() read the server's whole
	// environment, its database URL and keys included. A project that
	// needs a variable of its own names it in BROKOLI_DBT_PASS_ENV.
	// DBT_PROFILES_DIR is a path, and the operator's way of pointing every
	// project at its profiles when the node names none.
	cmd.Env = codeexec.AllowlistedEnv("BROKOLI_DBT_PASS_ENV", "DBT_PROFILES_DIR")
	if profiles != "" {
		cmd.Env = append(cmd.Env, "DBT_PROFILES_DIR="+profiles)
	}
	// As the tenant's own user when BROKOLI_USER_CODE_UIDS is set: a dbt
	// project runs its macros and Python models. It gets its own HOME and
	// TMPDIR, and the profile generated for it; the project folder is used
	// as it is, so dbt can write its target there only if that user may.
	scratch, err := newUserCodeDir(ctx, "brokoli-dbt-")
	if err != nil {
		return nodeExecutionResult{}, fmt.Errorf("dbt: %w", err)
	}
	defer scratch.remove()
	if generatedProfile != "" {
		if err := scratch.id.Own(generatedProfile); err != nil {
			return nodeExecutionResult{}, fmt.Errorf("dbt: %w", err)
		}
	}
	if err := scratch.handOver(); err != nil {
		return nodeExecutionResult{}, fmt.Errorf("dbt: %w", err)
	}
	scratch.prepare(cmd)

	earlier := readDBTRunResults(projectDir)
	start := time.Now()
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	// On SIGTERM it would end at once, and leave its queries running in the
	// database. To cancel them and write its results takes a second or two.
	proctree.StopByInterrupt(cmd, 3*childGrace)
	err = proctree.Run(cmd)
	duration := time.Since(start)
	outputStr := output.String()

	for line := range strings.SplitSeq(outputStr, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			r.log(node.ID, models.LogLevelInfo, "[dbt] %s", dbtLogLine(line))
		}
	}

	// run_results.json is written even when the command fails, and it names
	// which models failed -- strictly better than an exit code, so it is
	// read on both paths. Not by every command, though: ls writes none, nor
	// does one that fails before it reaches a model, and the file is then
	// still that of an earlier command.
	resultsFile := readDBTRunResults(projectDir)
	if bytes.Equal(resultsFile, earlier) {
		resultsFile = nil
	}
	artifacts := parseDBTArtifacts(projectDir, resultsFile)

	// #353: one invocation, an outcome per model. The manifest supplies the
	// dependency graph, which is what lets a skip say WHICH failure caused
	// it -- dbt records the status and nothing linking it to the cause.
	// Best-effort: a project whose artifacts cannot be read still reports
	// exactly what it reported before.
	var relations []models.BuiltRelation
	if artifacts.err != nil {
		r.log(node.ID, models.LogLevelInfo,
			"per-model history unavailable (%v); the run log is dbt's own output", artifacts.err)
	} else {
		outcomes := r.recordDBTModelOutcomes(node, attempt, artifacts.project, artifacts.results)
		relations = builtRelations(command, outcomes)
		summary := dbtmanifest.Summarize(outcomes)
		r.log(node.ID, models.LogLevelInfo,
			"dbt %s: %d succeeded, %d failed, %d skipped, %d warned",
			command, summary.Succeeded, summary.Failed, summary.Skipped, summary.Warned)
	}

	if err != nil {
		// #353 Phase 2: "dbt failed" is not one thing. A failing test means
		// the models built and the data is wrong; a compile error means
		// nothing ran at all. Those call for different actions, and the
		// artifacts already distinguish them.
		failure := classifyDBTFailure(command, err, contextErrOf(ctx), artifacts.results)
		if len(relations) > 0 { // built all the same, and there for anybody to read
			r.saveProvenance(&models.NodeProvenance{NodeID: node.ID, Relations: relations})
		}
		r.log(node.ID, models.LogLevelError, "dbt %s failed after %.1fs (%s)",
			command, duration.Seconds(), failure.Kind)
		return nodeExecutionResult{}, failure
	}

	r.log(node.ID, models.LogLevelInfo, "dbt %s completed in %.1fs", command, duration.Seconds())

	// #353 Phase 3: a model dbt just built is a named relation on a known
	// server, which is what an ADR-023 reference is. Handing one downstream
	// lets a sink on the same connection compose through the pushdown
	// compiler that already exists, without the engine learning what dbt
	// is. Only when the node asks for it by naming an output_model.
	if artifacts.err == nil {
		ref, refErr := r.dbtOutputTableRef(ctx, node, projectDir, artifacts.project, artifacts.results)
		if refErr != nil {
			return nodeExecutionResult{}, fmt.Errorf("dbt: %w", refErr)
		}
		if ref != nil {
			r.log(node.ID, models.LogLevelInfo,
				"handing %s downstream as a reference; its rows stay in the database",
				strings.TrimPrefix(ref.Query, "SELECT * FROM "))
			return nodeExecutionResult{outputTable: ref, relations: relations}, nil
		}
	} else if wanted, _ := node.Config["output_model"].(string); wanted != "" {
		return nodeExecutionResult{}, fmt.Errorf(
			"dbt: output_model %q was requested but dbt's artifacts could not be read: %w", wanted, artifacts.err)
	}

	var results dbtRunResults
	if json.Unmarshal(resultsFile, &results) == nil && len(results.Results) > 0 {
		return nodeExecutionResult{output: dbtResultsDataSet(results), relations: relations}, nil
	}
	// ls and compile write no run_results.json; neither does a command that
	// selected nothing. The output stays available rather than being
	// discarded.
	return nodeExecutionResult{output: &common.DataSet{
		Columns: []string{"command", "output"},
		Rows:    []common.DataRow{{"command": command, "output": strings.TrimSpace(outputStr)}},
	}}, nil
}

// dbtArtifacts is what dbt wrote about a command.
type dbtArtifacts struct {
	project *dbtmanifest.Project
	results *dbtmanifest.RunResults // nil if the command wrote none that this build reads
	err     error                   // why project and results are not both there
}

// parseDBTArtifacts reads the project's manifest, and the content of the
// run_results.json that the command wrote.
func parseDBTArtifacts(projectDir string, resultsFile []byte) dbtArtifacts {
	var a dbtArtifacts
	if resultsFile == nil {
		a.err = errors.New("the command wrote no run results")
	} else {
		a.results, a.err = dbtmanifest.ParseRunResults(bytes.NewReader(resultsFile))
	}
	project, err := dbtmanifest.ParseProject(projectDir)
	a.project, a.err = project, cmp.Or(err, a.err)
	return a
}

// dbtRunResults is the subset of dbt's run_results.json this node reads. The
// file is a documented dbt artifact with its own schema version; only fields
// stable across the 1.x line are taken, and an unknown shape degrades to the
// raw output rather than failing the node.
type dbtRunResults struct {
	Results []struct {
		UniqueID      string  `json:"unique_id"`
		Status        string  `json:"status"`
		ExecutionTime float64 `json:"execution_time"`
		Message       string  `json:"message"`
		FailuresRaw   *int    `json:"failures"`
	} `json:"results"`
}

// readDBTRunResults is the project's run_results.json, nil if there is none.
func readDBTRunResults(projectDir string) []byte {
	// Not followed out of the project: dbt may have run as the tenant's
	// own user, whose project it is to write (runas.OpenIn).
	f, err := runas.OpenIn(projectDir, filepath.Join("target", "run_results.json"))
	if err != nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	return data
}

func dbtResultsDataSet(res dbtRunResults) *common.DataSet {
	ds := &common.DataSet{Columns: []string{"model", "status", "execution_time", "message", "failures"}}
	for _, r := range res.Results {
		failures := any(nil)
		if r.FailuresRaw != nil {
			failures = *r.FailuresRaw
		}
		ds.Rows = append(ds.Rows, common.DataRow{
			"model":          r.UniqueID,
			"status":         r.Status,
			"execution_time": r.ExecutionTime,
			"message":        r.Message,
			"failures":       failures,
		})
	}
	return ds
}

// dbtLogLine renders one line of dbt's JSON log stream for the run log. With
// --log-format json each line is an object whose "info" carries the human
// message; anything that does not parse is passed through unchanged, so a
// plain-text line or a stack trace still reaches the author.
func dbtLogLine(line string) string {
	if !strings.HasPrefix(line, "{") {
		return line
	}
	var entry struct {
		Info struct {
			Msg   string `json:"msg"`
			Level string `json:"level"`
		} `json:"info"`
	}
	if err := json.Unmarshal([]byte(line), &entry); err != nil || entry.Info.Msg == "" {
		return line
	}
	return entry.Info.Msg
}
