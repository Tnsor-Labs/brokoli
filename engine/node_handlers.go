package engine

// Node handler methods for the Runner.
// Extracted from runner.go for maintainability.

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	actuallyfine "github.com/Tnsor-Labs/actually-fine/adapter/brokoli"
	actualfineresult "github.com/Tnsor-Labs/actually-fine/result"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/artifact"
	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/dbdialect"
	"github.com/Tnsor-Labs/brokoli/pkg/fetchers"
	"github.com/Tnsor-Labs/brokoli/pkg/identity"
	"github.com/Tnsor-Labs/brokoli/pkg/loaders"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"github.com/Tnsor-Labs/brokoli/quality"
	"github.com/Tnsor-Labs/brokoli/quality/contractgate"
)

// validateFilePath ensures the path is within the configured data
// directories and has no traversal. Delegates to common.PathAllowed so
// the engine and the loaders cannot disagree about which directories are
// usable — they used to, and /data was reachable according to one and
// refused by the other.
func validateFilePath(path string) error {
	return common.PathAllowed(path)
}

// redactURI returns uri with any embedded userinfo password replaced by
// url.URL.Redacted()'s "xxxxx" placeholder, for logging a connection
// string without leaking the credential it carries. Connection.BuildURI()
// builds these via url.UserPassword(...).String(), which embeds the
// plaintext password -- Redacted() is Go's own answer to exactly this
// (net/url's doc comment: "for cases such as logging"). Uses of this
// value are never for anything but display: the real, unredacted uri is
// what QueryDatabase/GenerateSQL/ExecuteSQL actually connect with.
//
// A uri that doesn't parse as a URL (SQLite's BuildURI returns a bare
// file path, not a URL) has no userinfo component for Redacted() to
// find in the first place, so it comes back unchanged -- this is a
// no-op for that case, not a failure.
func redactURI(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	return u.Redacted()
}

// runCondition evaluates a condition and returns its decision separately from
// the unchanged data payload. IR 2.0 compatibility is applied by runNodeLogic.
func (r *Runner) runCondition(node models.Node, input *common.DataSet) (*common.DataSet, bool, error) {
	expr, _ := node.Config["expression"].(string)
	if expr == "" {
		r.log(node.ID, models.LogLevelWarning, "Condition node has no expression — passing through")
		return input, true, nil
	}

	result := EvaluateCondition(expr, input)
	r.log(node.ID, models.LogLevelInfo, "Condition '%s' → %v (%s)", expr, result.Passed, result.Reason)
	return input, result.Passed, nil
}

func (r *Runner) runSourceFile(ctx context.Context, node models.Node) (*common.DataSet, error) {
	path, _ := node.Config["path"].(string)
	if path == "" {
		return nil, fmt.Errorf("source_file node requires 'path' config")
	}

	file, cleanup, err := r.openSourceFile(ctx, node, path)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	loader, err := loaders.GetLoader(file.local)
	if err != nil {
		return nil, fmt.Errorf("get loader: %w", err)
	}

	ds, err := loader.Load(file.local)
	if err != nil {
		return nil, file.loadError(err)
	}

	// Detailed source logging
	fi, _ := os.Stat(file.local)
	var sizeStr string
	if fi != nil {
		mb := float64(fi.Size()) / 1024 / 1024
		if mb >= 1 {
			sizeStr = fmt.Sprintf("%.1f MB", mb)
		} else {
			sizeStr = fmt.Sprintf("%.0f KB", float64(fi.Size())/1024)
		}
	}
	ext := filepath.Ext(file.name)
	r.log(node.ID, models.LogLevelInfo, "Loaded %d rows, %d columns from %s (%s, %s)", len(ds.Rows), len(ds.Columns), filepath.Base(file.name), ext, sizeStr)
	if unsharedFileStorage() && !file.remote {
		// Which pod, and how old — the two facts an operator needs to tell
		// a correct read from a stale one, recorded while the run is
		// happening rather than reconstructed afterwards.
		host, _ := os.Hostname()
		age := "unknown age"
		if fi != nil {
			age = fmt.Sprintf("last written %s", fi.ModTime().UTC().Format(time.RFC3339))
		}
		r.log(node.ID, models.LogLevelWarning,
			"Read from this worker's own filesystem (%s, %s); another worker may hold a different copy of %s. Set BROKOLI_DATA_DIRS_SHARED=1 once the data directories are on shared storage",
			host, age, file.name)
	}
	r.log(node.ID, models.LogLevelInfo, "Columns: %s", strings.Join(ds.Columns, ", "))
	if len(ds.Rows) > 0 {
		// Log first row as sample
		sample := make([]string, 0, len(ds.Columns))
		for _, col := range ds.Columns {
			v := fmt.Sprintf("%v", ds.Rows[0][col])
			if len(v) > 30 {
				v = v[:27] + "..."
			}
			sample = append(sample, col+"="+v)
		}
		r.log(node.ID, models.LogLevelInfo, "Sample row: %s", strings.Join(sample, " | "))
	}
	throughput := float64(len(ds.Rows))
	if fi != nil {
		mbps := float64(fi.Size()) / 1024 / 1024
		r.log(node.ID, models.LogLevelInfo, "Throughput: %.0f rows loaded, %.1f MB read", throughput, mbps)
	}
	return ds, nil
}

// runSourceAPI fetches under ctx, the attempt's context, when the fetcher
// can be bounded by one: a timed-out or cancelled attempt abandons its
// request and fetches no further page. It used a background context.
func (r *Runner) runSourceAPI(ctx context.Context, node models.Node) (*common.DataSet, error) {
	// One item of a mapped node: its values are bound into a copy of the
	// config (map_api.go), and it never fetches through remote pagination
	// instances, whose keys belong to the whole node.
	item, mapped := mapItemFrom(ctx)
	if mapped {
		bound, err := bindAPIItem(node.Config, item)
		if err != nil {
			return nil, err
		}
		node.Config = bound
	} else if path := firstItemReferencePath(node.Config, ""); path != "" {
		return nil, fmt.Errorf("${item...} in '%s': item references are only available in a node with a 'map' block", path)
	}
	source, _ := node.Config["url"].(string)
	sourceType, _ := node.Config["source_type"].(string)
	if source == "" {
		return nil, fmt.Errorf("source_api node requires 'url' config")
	}
	if sourceType == "" {
		sourceType = "rest"
	}

	fetcher, err := fetchers.GetFetcher(sourceType)
	if err != nil {
		// Validation catches this up front; if a run still reaches here, name
		// the supported types rather than failing with a bare "unsupported".
		return nil, fmt.Errorf("source_api source_type %q is not supported; supported source types: %s",
			sourceType, strings.Join(fetchers.SupportedSourceTypes(), ", "))
	}
	r.attachArtifactSink(fetcher)

	paginationCfg, hasPagination := node.Config["pagination"].(map[string]any)
	execCfg, _ := node.Config["execution"].(map[string]any)

	// max_concurrency is implemented for the "offset" and "numbered"
	// pagination strategies (fetchPaginated dispatches a bounded concurrent
	// batch of pages for those two) but not for "cursor"/"next_link"/
	// "link_header", which can only compute their next request from the
	// current response and so stay sequential regardless of this setting.
	// Warn rather than silently ignoring a setting that has no effect.
	if v, ok := execCfg["max_concurrency"]; ok {
		if !hasPagination {
			if strictExecution(node.Config) {
				return nil, fmt.Errorf("strict execution profile sets max_concurrency without pagination")
			}
			r.log(node.ID, models.LogLevelWarning, "source_api execution.max_concurrency=%v has no effect without a pagination config — ignoring", v)
		} else {
			switch strategy, _ := paginationCfg["strategy"].(string); strategy {
			case "cursor", "next_link", "link_header":
				if strictExecution(node.Config) {
					return nil, fmt.Errorf("strict execution profile sets max_concurrency=%v for sequential pagination strategy %q", v, strategy)
				}
				r.log(node.ID, models.LogLevelWarning, "source_api execution.max_concurrency=%v is not applicable to pagination strategy %q — each page's request depends on the previous page's response, so pages run sequentially regardless of this setting", v, strategy)
			}
		}
	}

	// retry_scope="page" (the only value documented for pagination — RFC
	// §14.4) describes what fetchPaginated's page-level retry loop already
	// does by default, so it needs no behavior change here — just
	// acknowledgment rather than silent disregard. Anything else is
	// unrecognized for this node type; warn instead of pretending it did
	// something.
	if v, ok := execCfg["retry_scope"].(string); ok && v != "" && v != "page" {
		if strictExecution(node.Config) {
			return nil, fmt.Errorf("strict execution profile does not recognize source_api execution.retry_scope=%q", v)
		}
		r.log(node.ID, models.LogLevelWarning, "source_api execution.retry_scope=%q is not a recognized value for source_api pagination (only \"page\" applies here) — ignoring", v)
	}

	// Page jobs are found by node ID, which every item of a group shares, so
	// inside a group the pages are fetched here.
	if !mapped && itemScope(ctx) == "" {
		if ds, handled, remoteErr := r.runSourceAPIRemotePages(node, source, sourceType, paginationCfg, execCfg); handled {
			if remoteErr != nil {
				return nil, fmt.Errorf("fetch %s: %w", source, remoteErr)
			}
			r.log(node.ID, models.LogLevelInfo, "Fetched %d rows from %s through remote pagination instances", len(ds.Rows), source)
			return ds, nil
		}
	}

	ds, err := r.fetchSourceAPI(ctx, node, fetcher, source, hasPagination, execCfg)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", source, err)
	}
	r.log(node.ID, models.LogLevelInfo, "Fetched %d rows from %s", len(ds.Rows), source)
	return ds, nil
}

// fetchSourceAPI performs the actual fetch for a source_api node, adding
// mid-pagination checkpoint save/resume when the node sets
// execution().checkpoint_every and the fetcher implements
// fetchers.CheckpointingFetcher (issue #41 M2). Falls back to a plain
// fetcher.Fetch — identical to this codebase's behavior before M2 —
// whenever checkpointing isn't applicable: no checkpoint_every set, no
// pagination config, no checkpoint store configured, or a fetcher type that
// doesn't support it. That fallback keeps checkpointing strictly opt-in and
// zero-overhead for every pipeline that doesn't set checkpoint_every.
func (r *Runner) fetchSourceAPI(ctx context.Context, node models.Node, fetcher fetchers.Fetcher, source string, hasPagination bool, execCfg map[string]any) (*common.DataSet, error) {
	checkpointEvery, hasCheckpointEvery := execConfigInt(execCfg, "checkpoint_every")
	cf, supportsCheckpointing := fetcher.(fetchers.CheckpointingFetcher)

	if !hasCheckpointEvery || checkpointEvery <= 0 || !hasPagination || !supportsCheckpointing || r.checkpointStore == nil {
		if hasCheckpointEvery && checkpointEvery > 0 {
			if strictExecution(node.Config) {
				return nil, fmt.Errorf("strict execution profile cannot apply checkpoint_every=%v: pagination, checkpoint support, and a checkpoint store are all required", execCfg["checkpoint_every"])
			}
			switch {
			case !hasPagination:
				r.log(node.ID, models.LogLevelWarning, "source_api execution.checkpoint_every=%v has no effect without a pagination config — ignoring", execCfg["checkpoint_every"])
			case !supportsCheckpointing:
				r.log(node.ID, models.LogLevelWarning, "source_api execution.checkpoint_every=%v is not supported by source_type %q — ignoring", execCfg["checkpoint_every"], node.Config["source_type"])
			case r.checkpointStore == nil:
				r.log(node.ID, models.LogLevelWarning, "source_api execution.checkpoint_every=%v set but no checkpoint store is configured — ignoring", execCfg["checkpoint_every"])
			}
		}
		if bounded, ok := fetcher.(fetchers.ContextFetcher); ok {
			return bounded.FetchContext(ctx, source, node.Config)
		}
		return fetcher.Fetch(source, node.Config)
	}

	// Look for a checkpoint under this run first (a node-level retry within
	// the same run), falling back to the original run's checkpoint on a
	// resume — mirroring restoreSkippedNodeOutput's resumedFromRunID
	// lineage lookup for durable artifacts.
	var resume *fetchers.PaginationCheckpoint
	var resumeRecords []map[string]any
	sourceRunID := r.run.ID

	if cp, ds, loadErr := r.checkpointStore.LoadCheckpoint(r.run.ID, node.ID); loadErr == nil {
		resume, resumeRecords = cp, dataSetToRecords(ds)
	} else if !errors.Is(loadErr, ErrCheckpointNotFound) {
		r.log(node.ID, models.LogLevelWarning, "Failed to load pagination checkpoint for node %s (starting fresh): %v", node.Name, loadErr)
	}
	if resume == nil && r.resumedFromRunID != "" {
		if cp, ds, loadErr := r.checkpointStore.LoadCheckpoint(r.resumedFromRunID, node.ID); loadErr == nil {
			resume, resumeRecords = cp, dataSetToRecords(ds)
			sourceRunID = r.resumedFromRunID
		} else if !errors.Is(loadErr, ErrCheckpointNotFound) {
			r.log(node.ID, models.LogLevelWarning, "Failed to load pagination checkpoint for node %s from original run %s (starting fresh): %v", node.Name, r.resumedFromRunID, loadErr)
		}
	}
	if resume != nil {
		r.log(node.ID, models.LogLevelInfo, "Resuming pagination for node %s from checkpoint: %d pages already fetched (run %s)", node.Name, resume.PagesFetched, sourceRunID)
	}

	// Saves target sourceRunID, not always r.run.ID: for a same-run retry
	// that's identical (sourceRunID == r.run.ID), but for a cross-run
	// resume it means checkpoint saves keep appending to the *original*
	// run's existing records file instead of starting a fresh one under
	// the new run's key — no need to copy resumeRecords forward first
	// (issue #52).
	onCheckpoint := func(cp fetchers.PaginationCheckpoint, newRecords []map[string]any) error {
		if err := r.checkpointStore.SaveCheckpoint(sourceRunID, node.ID, cp, newRecords); err != nil {
			r.log(node.ID, models.LogLevelWarning, "Failed to persist pagination checkpoint for node %s (a retry will restart this fetch from the beginning instead of resuming): %v", node.Name, err)
			return err
		}
		return nil
	}

	var ds *common.DataSet
	var err error
	if bounded, ok := fetcher.(fetchers.CheckpointingContextFetcher); ok {
		ds, err = bounded.FetchPaginatedResumableContext(ctx, source, node.Config, resume, resumeRecords, onCheckpoint)
	} else {
		ds, err = cf.FetchPaginatedResumable(source, node.Config, resume, resumeRecords, onCheckpoint)
	}
	if err != nil {
		return nil, err
	}

	// The fetch succeeded — the checkpoint is now superseded by the node's
	// normal durable artifact (written by executeNode after this returns).
	// Clear it so a later run doesn't see stale interim state.
	if delErr := r.checkpointStore.DeleteCheckpoint(sourceRunID, node.ID); delErr != nil {
		r.log(node.ID, models.LogLevelWarning, "Failed to clear pagination checkpoint for node %s after successful fetch: %v", node.Name, delErr)
	}
	return ds, nil
}

// execConfigInt reads an integer-valued execution() policy field out of a
// node's execution config, which arrives from JSON as float64 (or
// json.Number, depending on decode path) rather than int.
func execConfigInt(execCfg map[string]any, key string) (int, bool) {
	switch v := execCfg[key].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case json.Number:
		f, err := v.Float64()
		return int(f), err == nil
	}
	return 0, false
}

// dataSetToRecords converts a DataSet's rows back into the plain
// []map[string]any shape PaginationCheckpoint's accumulated
// records are carried as. nil-safe: a nil ds (no records checkpointed yet)
// yields a nil slice, not a panic.
func dataSetToRecords(ds *common.DataSet) []map[string]any {
	if ds == nil {
		return nil
	}
	records := make([]map[string]any, len(ds.Rows))
	for i, row := range ds.Rows {
		records[i] = map[string]any(row)
	}
	return records
}

// runSourceDB reads under ctx, the attempt's context, so a timed-out or
// cancelled attempt's query is cancelled in the database. It used a
// background context with a five-minute ceiling, and the run's context
// for native and BigQuery sources, so a query outlived its attempt.
func (r *Runner) runSourceDB(ctx context.Context, node models.Node, attempt int) (nodeExecutionResult, error) {
	if native, err := r.nativeSourceRequest(ctx, node); err != nil {
		return nodeExecutionResult{}, err
	} else if native != nil {
		maxRows := 0
		if r.dryRun {
			maxRows = r.dryRunMaxRows
		}
		return r.runNativeSource(ctx, node, native, attempt, maxRows)
	}
	uri, _ := node.Config["uri"].(string)
	query, _ := node.Config["query"].(string)
	if uri == "" {
		return nodeExecutionResult{}, fmt.Errorf("source_db node requires 'uri' config")
	}
	if query == "" {
		return nodeExecutionResult{}, fmt.Errorf("source_db node requires 'query' config")
	}

	query, args, err := r.bindNodeSQL(ctx, uri, query)
	if err != nil {
		return nodeExecutionResult{}, fmt.Errorf("source_db query: %w", err)
	}
	r.recordExecutedSQL(node.ID, attempt, query)
	if isBigQueryURI(uri) {
		config, auth, err := r.bigQueryRequest(node)
		if err != nil {
			return nodeExecutionResult{}, err
		}
		ds, err := QueryBigQuery(ctx, uri, query, config, auth, args...)
		if err != nil {
			return nodeExecutionResult{}, fmt.Errorf("query BigQuery: %w", err)
		}
		r.log(node.ID, models.LogLevelInfo, "Queried %d rows, %d columns from BigQuery", len(ds.Rows), len(ds.Columns))
		return nodeExecutionResult{output: ds}, nil
	}
	ds, err := QueryDatabaseContext(ctx, uri, query, args...)
	if err != nil {
		return nodeExecutionResult{}, fmt.Errorf("query database: %w", err)
	}
	r.log(node.ID, models.LogLevelInfo, "Queried %d rows, %d columns from database", len(ds.Rows), len(ds.Columns))

	// #363: the server already knows what these columns are. Ask it, so a
	// downstream sink creating a table does not have to guess from the
	// values. Only when something downstream would use the answer -- this
	// is a second round trip, and most pipelines have no use for it.
	return nodeExecutionResult{output: ds, outputSchema: r.sourceSchema(node, uri, query, args...)}, nil
}

// sourceSchema probes a source's column types, or returns nil.
//
// Every failure is nil, never an error: a source that cannot report types is
// the absent-capability-degrades path (a file source never could), and the
// consumer falls back to inference exactly as before.
func (r *Runner) sourceSchema(node models.Node, uri, query string, args ...any) columnSchema {
	if !r.schemaCarryWanted() {
		return nil
	}
	if isBigQueryURI(uri) {
		config, auth, err := r.bigQueryRequest(node)
		if err != nil {
			r.log(node.ID, models.LogLevelWarning, "BigQuery dry-run schema discovery skipped: %v", err)
			return nil
		}
		schema, bytesProcessed, err := bigQuerySourceSchema(r.ctx, uri, query, config, auth, args...)
		if err != nil {
			r.log(node.ID, models.LogLevelWarning, "BigQuery dry-run schema discovery failed: %v", err)
			return nil
		}
		r.log(node.ID, models.LogLevelInfo, "BigQuery dry run discovered %d columns; estimated %d bytes processed", len(schema), bytesProcessed)
		return schema
	}
	types, _, ok := sourceColumnTypes(r.ctx, uri, query, args...)
	if !ok {
		r.log(node.ID, models.LogLevelWarning,
			"This source could not report its column types, so a downstream create_table will "+
				"infer them from values -- widths and precision may not match")
		return nil
	}
	return columnSchema(types)
}

func (r *Runner) runCode(ctx context.Context, node models.Node, input *common.DataSet) (*common.DataSet, error) {
	// A code node's script source is exactly one of: a bare 'script'
	// string, or a 'task_bundle' reference (ADR-031). Validation has
	// already refused the "both" and "neither" shapes at deploy time;
	// this re-parses because validation is not the arbiter of a node
	// that reached run time through a version-gated path.
	var script string
	var bundle *codeBundleSpec
	digest, isBundle, tbErr := taskBundleReference(node.Config)
	if tbErr != nil {
		return nil, tbErr
	}
	if isBundle {
		b, err := r.materializeTaskBundle(digest)
		if err != nil {
			return nil, err
		}
		bundle = b
		defer os.RemoveAll(bundle.dir)
	} else {
		script, _ = node.Config["script"].(string)
		if script == "" {
			return nil, fmt.Errorf("code node requires 'script' in config")
		}
	}

	timeoutSec := 30
	if t, ok := node.Config["timeout"].(float64); ok && t > 0 {
		timeoutSec = int(t)
	}

	// Remove the script source from config before passing to the script
	// (avoid circular ref).
	configForScript := make(map[string]any)
	for k, v := range node.Config {
		if k != "script" && k != "task_bundle" {
			configForScript[k] = v
		}
	}

	// Get run params
	var runParams map[string]string
	if r.varCtx != nil {
		runParams = r.varCtx.Params
	}

	// ADR-029 P0 audit line: which wrapper contract and which ceilings
	// this execution ran under, durable with the run.
	language, languageErr := codeLanguage(configForScript)
	if languageErr != nil {
		return nil, languageErr
	}
	r.log(node.ID, models.LogLevelInfo, "code exec: language=%s wrapper v%d, %s",
		language, codeWrapperVersion(language), codeexec.Resolve(configForScript))

	result, stderr, err := func() (*common.DataSet, string, error) {
		if bundle != nil {
			return ExecuteTaskBundleNodeProgress(ctx, *bundle, input, configForScript, runParams, r.parameters, timeoutSec,
				func(percent int, message string) {
					r.log(node.ID, models.LogLevelInfo, "progress %d%%: %s", percent, message)
				})
		}
		return ExecuteCodeNodeProgress(ctx, script, input, configForScript, runParams, r.parameters, timeoutSec,
			func(percent int, message string) {
				r.log(node.ID, models.LogLevelInfo, "progress %d%%: %s", percent, message)
			})
	}()
	if stderr != "" {
		// Log stderr as warnings (user print statements, warnings, etc.)
		for _, line := range splitLines(stderr) {
			if line != "" {
				r.log(node.ID, models.LogLevelWarning, "%s: %s", language, line)
			}
		}
	}
	if err != nil {
		return nil, err
	}

	inRows := 0
	inCols := ""
	if input != nil {
		inRows = len(input.Rows)
		inCols = truncateList(input.Columns, 6)
	}
	outRows := 0
	outCols := ""
	if result != nil {
		outRows = len(result.Rows)
		outCols = truncateList(result.Columns, 6)
	}
	r.log(node.ID, models.LogLevelInfo, "Python: %d rows in [%s] → %d rows out [%s]", inRows, inCols, outRows, outCols)
	return result, nil
}

func truncateList(items []string, max int) string {
	if len(items) == 0 {
		return "(empty)"
	}
	var result strings.Builder
	for i, item := range items {
		if i >= max {
			fmt.Fprintf(&result, ", ...+%d more", len(items)-max)
			break
		}
		if i > 0 {
			result.WriteString(", ")
		}
		result.WriteString(item)
	}
	return result.String()
}

func splitLines(s string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

// joinConfig is a join node's settings.
type joinConfig struct {
	leftKey, rightKey string
	joinType          JoinType
	options           JoinOptions
}

func parseJoinConfig(node models.Node) (joinConfig, error) {
	var c joinConfig
	c.leftKey, _ = node.Config["left_key"].(string)
	c.rightKey, _ = node.Config["right_key"].(string)
	joinType, _ := node.Config["join_type"].(string)
	policy, policyIsString := node.Config["collision_policy"].(string)
	if raw, present := node.Config["collision_policy"]; present && raw != nil && !policyIsString {
		return c, fmt.Errorf("join node 'collision_policy' must be a string")
	}
	alias, aliasIsString := node.Config["right_alias"].(string)
	if raw, present := node.Config["right_alias"]; present && raw != nil && !aliasIsString {
		return c, fmt.Errorf("join node 'right_alias' must be a string")
	}
	if c.leftKey == "" {
		return c, fmt.Errorf("join node requires 'left_key' config")
	}
	if c.rightKey == "" {
		c.rightKey = c.leftKey
	}
	c.joinType = ParseJoinType(joinType)
	c.options = JoinOptions{CollisionPolicy: JoinCollisionPolicy(policy), RightAlias: alias}
	return c, nil
}

// outputSchema is the types of the join's columns, as far as its inputs'
// are known.
func (c joinConfig) outputSchema(inputs []columnSchema, left, right []string) (columnSchema, error) {
	if len(inputs) < 2 {
		return nil, nil
	}
	return joinSchema(inputs[0], inputs[1], left, right, c.leftKey, c.rightKey, c.options)
}

func (r *Runner) runJoin(node models.Node, inputs []*common.DataSet, inputSchemas []columnSchema) (nodeExecutionResult, error) {
	if len(inputs) < 2 {
		return nodeExecutionResult{}, fmt.Errorf("join node requires exactly 2 inputs, got %d", len(inputs))
	}
	cfg, err := parseJoinConfig(node)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	result, err := JoinDatasetsWithOptions(inputs[0], inputs[1], cfg.leftKey, cfg.rightKey, cfg.joinType, cfg.options)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	schema, err := cfg.outputSchema(inputSchemas, inputs[0].Columns, inputs[1].Columns)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	r.log(node.ID, models.LogLevelInfo, "%s join on %s=%s: %d + %d -> %d rows",
		cfg.joinType, cfg.leftKey, cfg.rightKey, len(inputs[0].Rows), len(inputs[1].Rows), len(result.Rows))
	return nodeExecutionResult{output: result, outputSchema: schema}, nil
}

// runUnion concatenates all of a union node's upstream datasets into one.
// See UnionDatasets (engine/union.go) for the schema-mismatch and
// output-shape design decisions.
//
// Identity-union exception (#31): a single input is passed through
// unchanged instead of erroring. This is the compiled shape of
// `CollectionRef.collect(mode="union")` on a `.expand()` node — brokoli-sdk
// always emits exactly one static edge into the union node in that case
// (see engine/expansion.go's top-of-file doc comment for the full trace),
// and by the time execution reaches here that shape has already been
// vetted by validate.go's validateEdgeSemantics (which still requires >=2
// edges into a union node UNLESS the sole upstream is a dynamic-expansion
// node) — so a single input at runtime is a legitimate "identity union",
// not a validation gap slipping through.
func (r *Runner) runUnion(node models.Node, inputs []*common.DataSet) (*common.DataSet, error) {
	if len(inputs) == 1 {
		result := inputs[0]
		if result == nil {
			result = &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}
		}
		r.log(node.ID, models.LogLevelInfo, "union: single input (identity union — see #31, e.g. .collect(mode=\"union\") over a single .expand() node) — passing through %d rows (%d columns) unchanged",
			len(result.Rows), len(result.Columns))
		return result, nil
	}

	result, err := UnionDatasets(inputs)
	if err != nil {
		return nil, fmt.Errorf("union node: %w", err)
	}
	r.log(node.ID, models.LogLevelInfo, "union: combined %d input dataset(s) into %d rows (%d columns)",
		len(inputs), len(result.Rows), len(result.Columns))
	return result, nil
}

// runDatasetMap applies a dataset_map node's referenced function to every
// row of the WHOLE upstream dataset. See ExecutePartitionTransform
// (engine/partition_transform.go) for the exact config shape, the current
// brokoli-sdk gap it works around, and why this is whole-dataset (not
// per-partition) execution.
func (r *Runner) runDatasetMap(node models.Node, input *common.DataSet) (*common.DataSet, error) {
	return r.runPartitionTransform(node, input, "dataset_map")
}

// runDatasetFilter applies a dataset_filter node's referenced predicate to
// the WHOLE upstream dataset. See ExecutePartitionTransform
// (engine/partition_transform.go) for the exact config shape, the current
// brokoli-sdk gap it works around, and why this is whole-dataset (not
// per-partition) execution.
func (r *Runner) runDatasetFilter(node models.Node, input *common.DataSet) (*common.DataSet, error) {
	return r.runPartitionTransform(node, input, "dataset_filter")
}

func (r *Runner) runPartitionTransform(node models.Node, input *common.DataSet, kind string) (*common.DataSet, error) {
	var runParams map[string]string
	if r.varCtx != nil {
		runParams = r.varCtx.Params
	}

	result, fnName, stderr, err := ExecutePartitionTransform(node.Config, input, runParams, r.parameters, kind)
	if stderr != "" {
		for _, line := range splitLines(stderr) {
			if line != "" {
				r.log(node.ID, models.LogLevelWarning, "python: %s", line)
			}
		}
	}
	if err != nil {
		return nil, err
	}

	inRows := 0
	if input != nil {
		inRows = len(input.Rows)
	}
	outRows := 0
	if result != nil {
		outRows = len(result.Rows)
	}
	r.log(node.ID, models.LogLevelInfo, "%s: applied function %q to whole dataset (no partitioning yet): %d rows in -> %d rows out",
		kind, fnName, inRows, outRows)
	return result, nil
}

// parseNodeTransformRules decodes a transform node's rule list from its
// config — shared by runTransform and the ADR-019 streaming-eligibility
// check (stream_exec.go), so the two can never disagree about what the
// rules are.
func parseNodeTransformRules(node models.Node) ([]TransformRule, error) {
	rulesRaw := node.Config["rules"]
	rulesJSON, err := json.Marshal(rulesRaw)
	if err != nil {
		return nil, fmt.Errorf("marshal transform rules: %w", err)
	}
	var rules []TransformRule
	if err := json.Unmarshal(rulesJSON, &rules); err != nil {
		return nil, fmt.Errorf("parse transform rules: %w", err)
	}
	return rules, nil
}

func (r *Runner) runTransform(node models.Node, input *common.DataSet, inputSchema columnSchema) (nodeExecutionResult, error) {
	if input == nil {
		return nodeExecutionResult{}, fmt.Errorf("transform node requires input data")
	}

	rules, err := parseNodeTransformRules(node)
	if err != nil {
		return nodeExecutionResult{}, err
	}

	// Clone dataset to avoid mutating upstream
	clone := &common.DataSet{
		Columns: make([]string, len(input.Columns)),
		Rows:    make([]common.DataRow, len(input.Rows)),
	}
	copy(clone.Columns, input.Columns)
	for i, row := range input.Rows {
		newRow := make(common.DataRow, len(row))
		maps.Copy(newRow, row)
		clone.Rows[i] = newRow
	}

	// Apply each rule individually with logging
	for i, rule := range rules {
		beforeRows := len(clone.Rows)
		beforeCols := len(clone.Columns)
		if err := ApplyTransforms([]TransformRule{rule}, clone); err != nil {
			return nodeExecutionResult{}, fmt.Errorf("rule %d (%s): %w", i+1, rule.Type, err)
		}
		afterRows := len(clone.Rows)
		afterCols := len(clone.Columns)

		detail := rule.Type
		switch rule.Type {
		case "filter_rows":
			dropped := beforeRows - afterRows
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [filter_rows] condition=%q: %d → %d rows (%d dropped, %.1f%% kept)",
				i+1, len(rules), rule.Condition, beforeRows, afterRows, dropped,
				float64(afterRows)/float64(beforeRows)*100)
		case "drop_columns":
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [drop_columns]: %d → %d columns (dropped: %s)",
				i+1, len(rules), beforeCols, afterCols, strings.Join(rule.Columns, ", "))
		case "add_column":
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [add_column] %q = %s: %d → %d columns",
				i+1, len(rules), rule.Name, rule.Expression, beforeCols, afterCols)
		case "apply_function":
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [apply_function] %s(%s) on %d rows",
				i+1, len(rules), rule.Function, rule.Column, afterRows)
		case "sort":
			dir := "ASC"
			if !rule.Ascending {
				dir = "DESC"
			}
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [sort] by %s %s on %d rows",
				i+1, len(rules), strings.Join(rule.Columns, ", "), dir, afterRows)
		case "rename_columns":
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [rename] %d columns renamed",
				i+1, len(rules), len(rule.Mapping))
		case "deduplicate":
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [deduplicate] by %s: %d → %d rows (%d duplicates removed)",
				i+1, len(rules), strings.Join(rule.Columns, ", "), beforeRows, afterRows, beforeRows-afterRows)
		case "aggregate":
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [aggregate] group by %s: %d → %d groups",
				i+1, len(rules), strings.Join(rule.GroupBy, ", "), beforeRows, afterRows)
		default:
			r.log(node.ID, models.LogLevelInfo, "Rule %d/%d [%s]: %d rows, %d columns",
				i+1, len(rules), detail, afterRows, afterCols)
		}
	}

	r.log(node.ID, models.LogLevelInfo, "Transform summary: %d rules applied, %d → %d rows, %d → %d columns",
		len(rules), len(input.Rows), len(clone.Rows), len(input.Columns), len(clone.Columns))

	// #363: carry the input's column types through the same rules the rows
	// went through, so a downstream create_table keeps the ones no rule
	// touched. Per column: a rule that cannot describe its effect
	// invalidates only what it wrote.
	return nodeExecutionResult{
		output:       clone,
		outputSchema: applyRulesToSchema(rules, inputSchema),
	}, nil
}

// runNativeOperator executes a dedicated relational node without passing
// through a language runtime. The evaluator is shared with legacy transform
// rules, but the node type makes planning and capability negotiation explicit.
func (r *Runner) runNativeOperator(node models.Node, input *common.DataSet, inputSchema columnSchema, operator string) (nodeExecutionResult, error) {
	if input == nil {
		return nodeExecutionResult{}, fmt.Errorf("%s node requires input data", operator)
	}
	ruleJSON, err := json.Marshal(node.Config)
	if err != nil {
		return nodeExecutionResult{}, fmt.Errorf("marshal %s config: %w", operator, err)
	}
	var rule TransformRule
	if err := json.Unmarshal(ruleJSON, &rule); err != nil {
		return nodeExecutionResult{}, fmt.Errorf("parse %s config: %w", operator, err)
	}
	rule.Type = operator
	if operator == "filter" {
		rule.Type = "filter_native"
	}
	clone := &common.DataSet{Columns: append([]string(nil), input.Columns...), Rows: make([]common.DataRow, len(input.Rows))}
	for i, row := range input.Rows {
		clone.Rows[i] = make(common.DataRow, len(row))
		maps.Copy(clone.Rows[i], row)
	}
	if err := ApplyTransforms([]TransformRule{rule}, clone); err != nil {
		return nodeExecutionResult{}, fmt.Errorf("%s operator: %w", operator, err)
	}
	r.log(node.ID, models.LogLevelInfo, "Native %s: %d rows, %d -> %d columns", operator, len(clone.Rows), len(input.Columns), len(clone.Columns))
	return nodeExecutionResult{output: clone, outputSchema: applyRuleToSchema(rule, inputSchema)}, nil
}

func (r *Runner) runQualityCheck(node models.Node, input *common.DataSet) (*common.DataSet, error) {
	if input == nil {
		return nil, fmt.Errorf("quality_check node requires input data")
	}

	// Parse checks from node config
	checksRaw, _ := node.Config["rules"]
	if checksRaw == nil {
		checksRaw, _ = node.Config["checks"]
	}
	checksJSON, err := json.Marshal(checksRaw)
	if err != nil {
		return nil, fmt.Errorf("marshal checks config: %w", err)
	}

	var checks []quality.Check
	if err := json.Unmarshal(checksJSON, &checks); err != nil {
		return nil, fmt.Errorf("parse checks config: %w", err)
	}

	// Apply default on_failure from node config
	defaultOnFailure, _ := node.Config["on_failure"].(string)
	if defaultOnFailure == "" {
		defaultOnFailure = "warn"
	}
	for i := range checks {
		if checks[i].OnFailure == "" {
			checks[i].OnFailure = defaultOnFailure
		}
	}

	// Log input data context first — helps debugging when checks fail
	r.log(node.ID, models.LogLevelInfo, "Input: %d rows, %d columns: [%s]",
		len(input.Rows), len(input.Columns), truncateList(input.Columns, 10))
	if len(input.Rows) > 0 && len(input.Rows) <= 3 {
		// Show full rows if very small dataset (likely a parsing issue)
		for i, row := range input.Rows {
			keys := make([]string, 0, len(row))
			for k := range row {
				keys = append(keys, k)
			}
			r.log(node.ID, models.LogLevelInfo, "  Row %d keys: [%s]", i+1, truncateList(keys, 8))
		}
	} else if len(input.Rows) > 0 {
		// Show sample of first row
		row := input.Rows[0]
		var sample strings.Builder
		count := 0
		for k, v := range row {
			if count >= 4 {
				sample.WriteString(", ...")
				break
			}
			if count > 0 {
				sample.WriteString(", ")
			}
			vs := fmt.Sprintf("%v", v)
			if len(vs) > 40 {
				vs = vs[:40] + "..."
			}
			fmt.Fprintf(&sample, "%s=%s", k, vs)
			count++
		}
		r.log(node.ID, models.LogLevelInfo, "  Sample row: {%s}", sample.String())
	}

	checker := quality.NewChecker()
	result, err := checker.Run(checks, input)
	if err != nil {
		return nil, err
	}

	// Log each check result with actionable details
	passCount := 0
	failCount := 0
	for i, cr := range result.Results {
		check := cr.Check
		if cr.Passed {
			passCount++
			r.log(node.ID, models.LogLevelInfo, "Check %d/%d PASS: %s(%s)",
				i+1, len(result.Results), check.Rule, check.Column)
		} else {
			failCount++
			r.log(node.ID, models.LogLevelWarning, "Check %d/%d FAIL: %s(%s) [%s] — %s",
				i+1, len(result.Results), check.Rule, check.Column, check.OnFailure, cr.Message)
			// Show which column is missing if not_null fails
			if check.Rule == "not_null" || check.Rule == "unique" {
				found := slices.Contains(input.Columns, check.Column)
				if !found {
					r.log(node.ID, models.LogLevelWarning, "  Column %q not found in data. Available columns: [%s]",
						check.Column, truncateList(input.Columns, 15))
				}
			}
			if check.Rule == "row_count" {
				r.log(node.ID, models.LogLevelWarning, "  Actual row count: %d", len(input.Rows))
			}
		}
	}

	r.log(node.ID, models.LogLevelInfo, "Quality summary: %d passed, %d failed out of %d checks on %d rows",
		passCount, failCount, len(result.Results), len(input.Rows))

	if blocking := result.Blocking(); len(blocking) > 0 {
		var errMsg strings.Builder
		fmt.Fprintf(&errMsg, "quality check failed: %d/%d checks failed on %d rows", len(blocking), len(result.Results), len(input.Rows))
		for _, cr := range blocking {
			fmt.Fprintf(&errMsg, "\n  FAIL: %s(%s): %s", cr.Check.Rule, cr.Check.Column, cr.Message)
		}
		return nil, errors.New(errMsg.String())
	}

	// Pass data through
	return input, nil
}

// contractEvidenceSink turns one contract finding into a run log line.
// Shared by the batch and streamed gates so a finding reads identically
// whichever path produced it -- the point of the gate is the evidence,
// and evidence that changed shape with the execution mode would be worse
// than none.
func (r *Runner) contractEvidenceSink(node models.Node) func(actualfineresult.Event) error {
	return func(event actualfineresult.Event) error {
		level := models.LogLevelWarning
		if event.Status == "warning" {
			level = models.LogLevelInfo
		}
		r.log(node.ID, level, "actually-fine %s: rule=%s line=%d action=%s path=%s message=%s",
			event.Status, event.RuleID, event.Line, event.Action, event.Path, event.Message)
		return nil
	}
}

// contractSummaryLine is the one-line outcome both paths log.
func (r *Runner) contractSummaryLine(node models.Node, summary actuallyfine.Summary) {
	r.log(node.ID, models.LogLevelInfo,
		"actually-fine summary: %d records, %d cleared, %d warnings, %d quarantined, %d breached, halted=%t",
		summary.Total, summary.Cleared, summary.Warnings, summary.Quarantined, summary.Breached, summary.Halted)
}

func (r *Runner) runContractGate(node models.Node, input *common.DataSet) (*common.DataSet, error) {
	raw, ok := node.Config["contract"]
	if !ok {
		return nil, fmt.Errorf("contract_gate node requires contract config")
	}
	c, err := contractgate.DecodeContract(raw)
	if err != nil {
		return nil, fmt.Errorf("decode contract_gate contract: %w", err)
	}
	evidence := r.contractEvidenceSink(node)
	output, summary, err := contractgate.Run(r.ctx, c, input, evidence)
	r.contractSummaryLine(node, summary)
	if err != nil {
		return nil, err
	}
	return output, nil
}

func (r *Runner) runSQLGenerate(node models.Node, input *common.DataSet) (*common.DataSet, error) {
	if input == nil {
		return nil, fmt.Errorf("sql_generate node requires input data")
	}

	dialectName, _ := node.Config["dialect"].(string)
	tableName, _ := node.Config["table"].(string)
	batchSize := 100
	if bs, ok := node.Config["batch_size"].(float64); ok {
		batchSize = int(bs)
	}
	createTable, _ := node.Config["create_table"].(bool)

	cfg := SQLGenConfig{
		Dialect:     dialectName,
		Table:       tableName,
		BatchSize:   batchSize,
		CreateTable: createTable,
	}

	sql, err := GenerateSQL(cfg, input)
	if err != nil {
		return nil, fmt.Errorf("generate SQL: %w", err)
	}

	numBatches := (len(input.Rows) + batchSize - 1) / batchSize
	sqlMB := float64(len(sql)) / 1024 / 1024
	r.log(node.ID, models.LogLevelInfo, "Generated %s SQL for table %q", cfg.Dialect, cfg.Table)
	r.log(node.ID, models.LogLevelInfo, "  Rows: %d, Batches: %d (batch size: %d)", len(input.Rows), numBatches, batchSize)
	r.log(node.ID, models.LogLevelInfo, "  Columns: %d, CREATE TABLE: %v", len(input.Columns), createTable)
	if sqlMB >= 1 {
		r.log(node.ID, models.LogLevelInfo, "  Output: %.1f MB SQL (%d bytes)", sqlMB, len(sql))
	} else {
		r.log(node.ID, models.LogLevelInfo, "  Output: %.0f KB SQL (%d bytes)", float64(len(sql))/1024, len(sql))
	}

	// Pass SQL downstream as a single-row dataset
	return &common.DataSet{
		Columns: []string{"sql_output"},
		Rows:    []common.DataRow{{"sql_output": sql}},
	}, nil
}

// sinkFileFormat resolves a sink_file node's output format from its config
// or, failing that, its path extension. Shared with the streamed path so
// the two cannot disagree about what a ".csv" means.
func sinkFileFormat(node models.Node) string {
	if format, _ := node.Config["format"].(string); format != "" {
		return format
	}
	path := uncompressedPath(node)
	switch {
	case strings.HasSuffix(path, ".csv") || strings.HasSuffix(path, ".tsv"):
		return "csv"
	case strings.HasSuffix(path, ".sql"):
		return "sql"
	default:
		return "json"
	}
}

// sinkFileGzips reports whether a sink_file node compresses what it writes.
func sinkFileGzips(node models.Node) bool {
	return getStr(node.Config, "compress") == "gzip"
}

// uncompressedPath is the path of a sink_file node, without the ".gz" of a
// compressed one: what is left says what is inside.
func uncompressedPath(node models.Node) string {
	path := getStr(node.Config, "path")
	if sinkFileGzips(node) {
		path = strings.TrimSuffix(path, ".gz")
	}
	return path
}

// sinkFileErrors refuses a format, a compression or a size of the parts that
// sink_file does not have, which it would otherwise replace with another or
// ignore. A save checks what is already known (withoutReferences), a run the
// resolved values.
func sinkFileErrors(node models.Node) []string {
	var errs []string
	switch format := getStr(node.Config, "format"); format {
	case "", "csv", "json", "sql":
	default:
		errs = append(errs, fmt.Sprintf("Node %q: sink_file cannot write the format %q; use csv, json or sql", node.Name, format))
	}
	switch compress := node.Config["compress"]; compress {
	case nil, "", "gzip":
	default:
		errs = append(errs, fmt.Sprintf("Node %q: sink_file cannot compress with %v; use gzip, or leave compress out", node.Name, compress))
	}
	if _, err := uploadPartSize(node); err != nil {
		errs = append(errs, fmt.Sprintf("Node %q: sink_file: %v", node.Name, err))
	}
	return errs
}

// sinkFileSQLConfig reads the SQL options off a sink_file node.
//
// The keys are the ones sql_generate already uses -- table, dialect,
// create_table, batch_size -- rather than a second vocabulary for the
// same ideas. Both nodes render through GenerateSQL, so a pipeline
// author who has configured one already knows how to configure the
// other.
//
// An unset table falls back to the output file's stem, which is almost
// always what someone writing customers.sql meant. GenerateSQL's own
// default of "data" still applies when the stem is not a usable
// identifier, and runSinkFile logs whichever name was used so the
// choice is visible rather than guessed at.
func sinkFileSQLConfig(node models.Node) SQLGenConfig {
	cfg := SQLGenConfig{
		Dialect:     getStr(node.Config, "dialect"),
		Table:       getStr(node.Config, "table"),
		CreateTable: configBool(node.Config["create_table"]),
	}
	if bs, ok := node.Config["batch_size"].(float64); ok {
		cfg.BatchSize = int(bs)
	}
	if cfg.Table == "" {
		cfg.Table = tableNameFromPath(uncompressedPath(node))
	}
	return cfg
}

// tableNameFromPath turns an output path into a table name, or returns
// "" when it cannot produce a usable identifier and the generator's own
// default should stand.
//
// Deliberately conservative: letters, digits and underscores only, and
// never leading with a digit. Anything else would hand GenerateSQL a
// name its identifier validation rejects, turning a helpful default into
// a confusing failure.
func tableNameFromPath(path string) string {
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if stem == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range stem {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		case r == '-' || r == ' ' || r == '.':
			b.WriteRune('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" || (out[0] >= '0' && out[0] <= '9') {
		return ""
	}
	return out
}

func (r *Runner) runSinkFile(ctx context.Context, node models.Node, input *common.DataSet) (*common.DataSet, error) {
	if input == nil {
		return nil, fmt.Errorf("sink_file node requires input data")
	}

	path, _ := node.Config["path"].(string)
	if path == "" {
		return nil, fmt.Errorf("sink_file node requires 'path' config")
	}

	// A local path is refused before anything is encoded; a remote one is
	// a path on the server, which this machine's data directories do not
	// govern (ADR-040).
	if fileConnID(node) == "" {
		if err := validateFilePath(path); err != nil {
			return nil, fmt.Errorf("sink_file: %w", err)
		}
	}

	if errs := sinkFileErrors(node); len(errs) > 0 {
		return nil, errors.New(errs[0])
	}
	format := sinkFileFormat(node)

	var content []byte
	var err error

	switch format {
	case "csv":
		content, err = r.marshalCSV(input)
	case "sql":
		// A sql_generate node hands its rendered script down in a single
		// cell; write that through untouched.
		if len(input.Rows) > 0 {
			if sql, ok := input.Rows[0]["sql_output"].(string); ok {
				content = []byte(sql)
				break
			}
		}
		// Any other dataset is generated here. This used to fall through
		// to the JSON marshaller, so asking for SQL produced JSON in a
		// .sql file while the log below reported "sql" (#545).
		//
		// GenerateSQL is the same generator the sql_generate node uses,
		// on purpose. It resolves the dialect through pkg/dbdialect, so
		// quoting, boolean spelling, timestamp layout and the type map
		// come from the one table ADR-024 exists to keep singular. A
		// hand-rolled escaper here would be the third copy.
		var sqlText string
		sqlText, err = GenerateSQL(sinkFileSQLConfig(node), input)
		content = []byte(sqlText)
	default: // json
		err = common.WriteJSON(input.Rows, func(rows any) (err error) {
			content, err = json.MarshalIndent(rows, "", "  ")
			return err
		})
	}

	if err != nil {
		return nil, fmt.Errorf("marshal output as %s: %w", format, err)
	}

	out, err := r.writeFileOutput(ctx, node, path, func(w io.Writer) error {
		_, werr := w.Write(content)
		return werr
	})
	if err != nil {
		return nil, err
	}
	if out.skipped {
		return nil, nil
	}

	mb := float64(out.bytes) / 1024 / 1024
	if mb >= 1 {
		r.log(node.ID, models.LogLevelInfo, "Wrote %s to %s (%.1f MB, %d rows)", format, filepath.Base(path), mb, len(input.Rows))
	} else {
		r.log(node.ID, models.LogLevelInfo, "Wrote %s to %s (%.0f KB, %d rows)", format, filepath.Base(path), float64(out.bytes)/1024, len(input.Rows))
	}
	if format == "sql" {
		// Say which table and dialect the script was written for. Both
		// have defaults, and a default nobody can see is the thing that
		// turns "why does this not load" into an afternoon.
		cfg := sinkFileSQLConfig(node)
		table := cfg.Table
		if table == "" {
			table = "data" // GenerateSQL's own fallback
		}
		dialectName := cfg.Dialect
		if dialectName == "" {
			dialectName = "generic"
		}
		r.log(node.ID, models.LogLevelInfo, "  SQL for table %q, dialect %s, CREATE TABLE: %v",
			table, dialectName, cfg.CreateTable)
	}
	r.log(node.ID, models.LogLevelInfo, "  Full path: %s", out.where)
	if unsharedFileStorage() && !out.remote {
		host, _ := os.Hostname()
		r.log(node.ID, models.LogLevelWarning,
			"Written to this worker's own filesystem (%s); a later run on another worker will not see it. Set BROKOLI_DATA_DIRS_SHARED=1 once the data directories are on shared storage",
			host)
	}
	return nil, nil
}

func (r *Runner) marshalCSV(ds *common.DataSet) ([]byte, error) {
	var buf strings.Builder
	w := csv.NewWriter(&buf)

	// Header
	if err := w.Write(ds.Columns); err != nil {
		return nil, err
	}

	// Rows
	for _, row := range ds.Rows {
		if err := w.Write(csvRecordFor(row, ds.Columns)); err != nil {
			return nil, err
		}
	}

	w.Flush()
	return []byte(buf.String()), w.Error()
}

// runSinkDB writes under ctx, the attempt's context: when the attempt
// times out or the run is cancelled, the write is cancelled with it. It
// used to write under the run's context or a background one, so a write
// blocked on a lock carried on after its attempt gave up, and the retry
// wrote the rows a second time.
func (r *Runner) runSinkDB(ctx context.Context, node models.Node, input *common.DataSet, inputSchema columnSchema, attempt int) (*common.DataSet, error) {
	if input == nil {
		return nil, fmt.Errorf("sink_db node requires input data")
	}

	uri, _ := node.Config["uri"].(string)
	if uri == "" {
		return nil, fmt.Errorf("sink_db node requires 'uri' config")
	}
	if err := RefuseUnearnedWrite(uri, sinkMode(node)); err != nil {
		return nil, fmt.Errorf("sink_db: %w", err)
	}
	if isBigQueryURI(uri) {
		if len(input.Rows) == 1 {
			if _, ok := input.Rows[0]["sql_output"].(string); ok {
				return nil, fmt.Errorf("sink_db: BigQuery does not support SQL execution in this build")
			}
		}
		table, _ := node.Config["table"].(string)
		if table == "" {
			return nil, fmt.Errorf("sink_db requires a 'table' for BigQuery")
		}
		if len(input.Rows) == 0 {
			if err := r.writeNoRowsToBigQuery(ctx, node, uri, table); err != nil {
				return nil, fmt.Errorf("sink_db: %w", err)
			}
			return nil, nil
		}
		mode, _ := node.Config["mode"].(string)
		config, auth, err := r.bigQueryRequest(node)
		if err != nil {
			return nil, fmt.Errorf("sink_db: %w", err)
		}
		if err := LoadBigQuery(ctx, uri, table, mode, input, config, auth); err != nil {
			return nil, fmt.Errorf("sink_db: %w", err)
		}
		r.log(node.ID, models.LogLevelInfo, "Loaded %d rows into BigQuery table %s", len(input.Rows), table)
		return nil, nil
	}
	if err := refuseNativeDatabase(uri, "writes"); err != nil {
		return nil, fmt.Errorf("sink_db: %w", err)
	}
	// ADR-027's resume carve-out, surfaced in the run at risk rather than
	// only in the ADR. ClickHouse has no transactions, so the failed
	// attempt this run resumes from may have durably committed some of its
	// batches -- re-running the append writes them again. The operator
	// reading this run's log is exactly the person who needs to know.
	if dialectForURI(uri) == "clickhouse" && r.run != nil && r.run.ResumedFromRunID != "" {
		r.log(node.ID, models.LogLevelWarning,
			"This resumed run re-runs a ClickHouse write. Batches the failed attempt already committed "+
				"are still in the table (ClickHouse has no transaction to roll them back), so an append can "+
				"duplicate rows. Use overwrite for idempotent re-runs, or deduplicate downstream "+
				"(e.g. a ReplacingMergeTree table)")
	}

	// Path 1 (kept for back-compat): an upstream sql_generate node already
	// produced ready-to-run SQL in a single sql_output row.
	if len(input.Rows) == 1 {
		if s, ok := input.Rows[0]["sql_output"].(string); ok && s != "" {
			// Author-written (#667): a person wrote this SQL in a
			// sql_generate node and that node forwarded it here.
			r.recordExecutedSQL(node.ID, attempt, s)
			return r.execSinkSQL(ctx, node, uri, s)
		}
	}

	// Path 2: generate INSERT/UPSERT/overwrite SQL from table + mode + the
	// input rows, so sink_db writes a dataset on its own — no sql_generate
	// node required (brokoli-sdk#12).
	table, _ := node.Config["table"].(string)
	if table == "" {
		return nil, fmt.Errorf("sink_db requires a 'table' (or input from a sql_generate node providing sql_output)")
	}
	mode, _ := node.Config["mode"].(string)
	tableEngine, _ := node.Config["table_engine"].(string)
	cfg := SQLGenConfig{
		Dialect:     dialectForURI(uri),
		Table:       table,
		Mode:        mode,
		KeyColumns:  configStringSlice(node.Config["key_columns"]),
		DedupPolicy: getStr(node.Config, "dedup_policy"),
		CreateTable: configBool(node.Config["create_table"]),
		Truncate:    configBool(node.Config["truncate"]),
		TableEngine: tableEngine,
	}
	if len(input.Rows) == 0 {
		if err := r.writeNoRows(ctx, node.ID, uri, cfg); err != nil {
			return nil, fmt.Errorf("sink_db: %w", err)
		}
		return nil, nil
	}
	// #363: create the table from the columns' real types where an upstream
	// could report them, rather than from a sample of the values. Per
	// column -- anything the schema does not describe still falls back to
	// inference, which is what every sink did before.
	if cfg.CreateTable && inputSchema.anyKnown(input.Columns) {
		cfg.ColumnTypes = inputSchema
		r.log(node.ID, models.LogLevelInfo,
			"Creating %s from %d of %d column types carried from upstream; the rest are inferred from values",
			table, inputSchema.countKnown(input.Columns), len(input.Columns))
	} else if cfg.CreateTable {
		r.log(node.ID, models.LogLevelWarning,
			"No column types reached this sink, so %s will be created from sampled values -- "+
				"widths and precision may not match the source", table)
	}
	if err := r.checkMySQLUpsertKey(ctx, node.ID, uri, cfg); err != nil {
		return nil, fmt.Errorf("sink_db: %w", err)
	}
	// #376: a table that has to be created no longer costs the fast path.
	// The DDL moves into the writer's own transaction instead of being
	// rendered into the same SQL string as the rows, which used to pin the
	// whole write to the statement path over one statement.
	cfg, err := bulkCreateReady(cfg, input)
	if err != nil {
		return nil, fmt.Errorf("sink_db: %w", err)
	}

	// Appends and overwrites go through the dialect's bulk path where one
	// exists -- Postgres COPY (measured at 3.3x on 25k rows, see
	// copy_postgres.go), MySQL LOAD DATA LOCAL INFILE (see bulk_mysql.go)
	// -- which carries the rows as data instead of rendering them into
	// megabytes of SQL text for the server to parse back.
	if w, ok := bulkWriterFor(cfg); ok {
		r.recordBulkWrite(node.ID, attempt, cfg.Dialect, cfg.Table)
		affected, err := bulkWriteRowsContext(ctx, w, uri, cfg, input)
		if err != nil {
			return nil, fmt.Errorf("bulk write to %s: %w", table, err)
		}
		r.log(node.ID, models.LogLevelInfo, "Bulk-loaded %d rows into %s", affected, table)
		return nil, nil
	}

	cfg.BinaryColumns = binaryColumnsOf(ctx, uri, cfg, input)
	sql, err := GenerateSQL(cfg, input)
	if err != nil {
		return nil, fmt.Errorf("sink_db: %w", err)
	}
	// Engine-generated (#667): GenerateSQL rendered the input rows into
	// INSERT ... VALUES. Nobody wrote it, so a note is recorded in its place.
	r.recordGeneratedWrite(node.ID, attempt, cfg.Table)
	return r.execSinkSQL(ctx, node, uri, sql)
}

// execSinkSQL executes a sink's SQL and deliberately does NOT record it. Its
// two callers are not equivalent: one forwards author-written SQL from a
// sql_generate node, the other passes SQL the engine generated. Only the
// caller knows which (#667); recording here would have to guess from the
// text.
func (r *Runner) execSinkSQL(ctx context.Context, node models.Node, uri, sql string) (*common.DataSet, error) {
	affected, err := ExecuteSQLContext(ctx, uri, sql)
	if err != nil {
		return nil, fmt.Errorf("execute SQL: %w", err)
	}
	r.log(node.ID, models.LogLevelInfo, "Executed SQL against database: %d rows affected", affected)
	return nil, nil
}

// configStringSlice reads a config value that may be []string or the
// []any JSON decoding produces, into []string.
func configStringSlice(v any) []string {
	switch xs := v.(type) {
	case []string:
		return xs
	case []any:
		out := make([]string, 0, len(xs))
		for _, x := range xs {
			if s, ok := x.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// sinkMode is a sink_db node's write mode, for gates that run before the
// full config is assembled.
func sinkMode(node models.Node) string {
	m, _ := node.Config["mode"].(string)
	return m
}

func configBool(v any) bool {
	b, _ := v.(bool)
	return b
}

// ── Sink API ────────────────────────────────────────────────

// apiSinkConfig is everything runSinkAPI needs from a node, resolved once so
// the materialising and streamed paths cannot disagree about what a node
// meant.
type apiSinkConfig struct {
	url          string
	method       string
	headers      map[string]string
	batchSize    int
	authUser     string
	authPass     string
	bodyTemplate any // nil = send the rows array directly
}

// sinkRowsPlaceholder is the string value a sink_api body_template uses to mark
// where the batch's rows go. A string value exactly equal to it is replaced by
// the rows array; e.g. {"records":"{{rows}}"} sends {"records":[...rows...]}.
const sinkRowsPlaceholder = "{{rows}}"

// substituteSinkRows deep-copies a body template, replacing any string value
// exactly equal to sinkRowsPlaceholder with rows. Other values are unchanged.
func substituteSinkRows(tmpl any, rows any) any {
	switch v := tmpl.(type) {
	case string:
		if v == sinkRowsPlaceholder {
			return rows
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, val := range v {
			out[k] = substituteSinkRows(val, rows)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, val := range v {
			out[i] = substituteSinkRows(val, rows)
		}
		return out
	default:
		return v
	}
}

// templateReferencesRows reports whether a body template uses the rows
// placeholder anywhere. A template that does not would drop every row, which
// validation refuses rather than letting it happen silently.
func templateReferencesRows(tmpl any) bool {
	switch v := tmpl.(type) {
	case string:
		return v == sinkRowsPlaceholder
	case map[string]any:
		for _, val := range v {
			if templateReferencesRows(val) {
				return true
			}
		}
	case []any:
		if slices.ContainsFunc(v, templateReferencesRows) {
			return true
		}
	}
	return false
}

func apiSinkConfigFrom(node models.Node) (apiSinkConfig, error) {
	cfg := apiSinkConfig{batchSize: 100, method: "POST"}
	cfg.url, _ = node.Config["url"].(string)
	if cfg.url == "" {
		return cfg, fmt.Errorf("sink_api node requires 'url' config")
	}
	if m, _ := node.Config["method"].(string); m != "" {
		cfg.method = m
	}
	if bs, ok := node.Config["batch_size"].(float64); ok && bs > 0 {
		cfg.batchSize = int(bs)
	}
	cfg.headers = map[string]string{"Content-Type": "application/json"}
	if h, ok := node.Config["headers"].(map[string]any); ok {
		for k, v := range h {
			if sv, ok := v.(string); ok {
				cfg.headers[k] = sv
			}
		}
	}
	cfg.authUser, _ = node.Config["auth_user"].(string)
	cfg.authPass, _ = node.Config["auth_password"].(string)
	cfg.bodyTemplate = node.Config["body_template"]
	return cfg, nil
}

// sendAPIBatches posts rows in batches, pulling them from next until it
// returns io.EOF. Both sink_api paths go through here: the difference between
// them is only where the rows come from, and sharing the sender is what keeps
// a streamed run and a materialising one sending the same requests.
//
// totalBatches is 0 when the count is not known in advance, which is the
// streamed case -- the log then counts batches as it goes rather than claiming
// a denominator it cannot have.
// sendAPIBatches sends under ctx, the attempt's context, so a timed-out
// or cancelled attempt sends no further batches. It used the run's
// context, which a timeout never reaches: after the node had timed out
// and failed, the loop went on sending for as long as the run lasted.
func (r *Runner) sendAPIBatches(ctx context.Context, node models.Node, cfg apiSinkConfig, totalBatches int, next func() (*common.DataSet, error)) (int, int, error) {
	// sink_api's URL is arbitrary pipeline-editor-supplied config, so it must
	// use the same operator-configured outbound policy as every other
	// pipeline-triggered request. Previously this had no SSRF protection.
	client := netguard.Outbound().Client(30 * time.Second)
	totalSent, batchNum := 0, 0

	for {
		if ctx.Err() != nil {
			return totalSent, batchNum, fmt.Errorf("cancelled")
		}
		batch, err := next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return totalSent, batchNum, err
		}
		if batch == nil || len(batch.Rows) == 0 {
			continue
		}
		batchNum++

		// With a body_template, the batch's rows are substituted into it (at
		// the {{rows}} placeholder) and that is the request body; without one,
		// the rows array is the body, as before.
		var body any = batch.Rows
		if cfg.bodyTemplate != nil {
			body = substituteSinkRows(cfg.bodyTemplate, batch.Rows)
		}
		payload, err := json.Marshal(body)
		if err != nil {
			return totalSent, batchNum, fmt.Errorf("marshal batch %d: %w", batchNum, err)
		}

		req, err := http.NewRequestWithContext(ctx, cfg.method, cfg.url, strings.NewReader(string(payload)))
		if err != nil {
			return totalSent, batchNum, fmt.Errorf("create request: %w", err)
		}
		for k, v := range cfg.headers {
			req.Header.Set(k, v)
		}
		if cfg.authUser != "" {
			req.SetBasicAuth(cfg.authUser, cfg.authPass)
		}

		resp, err := client.Do(req)
		if err != nil {
			return totalSent, batchNum, fmt.Errorf("batch %d%s failed: %w", batchNum, ofTotal(totalBatches), err)
		}
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			return totalSent, batchNum, fmt.Errorf("batch %d%s: HTTP %d", batchNum, ofTotal(totalBatches), resp.StatusCode)
		}

		totalSent += len(batch.Rows)
		r.log(node.ID, models.LogLevelInfo, "Batch %d%s sent: %d rows (HTTP %d)",
			batchNum, ofTotal(totalBatches), len(batch.Rows), resp.StatusCode)
	}
	return totalSent, batchNum, nil
}

// ofTotal renders the "/N" half of "batch 3/7", or nothing when the total is
// not known ahead of time.
func ofTotal(total int) string {
	if total <= 0 {
		return ""
	}
	return fmt.Sprintf("/%d", total)
}

func (r *Runner) runSinkAPI(ctx context.Context, node models.Node, input *common.DataSet) (*common.DataSet, error) {
	if input == nil {
		return nil, fmt.Errorf("sink_api node requires input data")
	}
	cfg, err := apiSinkConfigFrom(node)
	if err != nil {
		return nil, err
	}

	totalBatches := (len(input.Rows) + cfg.batchSize - 1) / cfg.batchSize
	i := 0
	next := func() (*common.DataSet, error) {
		if i >= len(input.Rows) {
			return nil, io.EOF
		}
		end := min(i+cfg.batchSize, len(input.Rows))
		batch := &common.DataSet{Columns: input.Columns, Rows: input.Rows[i:end]}
		i = end
		return batch, nil
	}

	totalSent, batches, err := r.sendAPIBatches(ctx, node, cfg, totalBatches, next)
	if err != nil {
		return nil, err
	}
	r.log(node.ID, models.LogLevelInfo, "API sink complete: %d rows sent in %d batches to %s", totalSent, batches, cfg.url)
	return nil, nil
}

// migrateURI is the database at one side of a migrate node, "source" or
// "dest": the connection it names, or else the URI written in it.
func (r *Runner) migrateURI(node models.Node, side string, as models.NodeType) (string, error) {
	uri := getStr(node.Config, side+"_uri")
	connID := getStr(node.Config, side+"_conn_id")
	if connID == "" || r.connResolver == nil {
		return uri, nil
	}
	resolved, err := r.connResolver.ResolveScoped(map[string]any{"conn_id": connID}, as, r.credScope(node.ID))
	if err != nil {
		return "", err
	}
	if u, ok := resolved["uri"].(string); ok {
		uri = u
	}
	return uri, nil
}

// ── DB-to-DB Migration ──────────────────────────────────────

func (r *Runner) runMigrateSingle(ctx context.Context, node models.Node, attempt int) (result *common.DataSet, retErr error) {
	sourceURI, err := r.migrateURI(node, "source", models.NodeTypeSourceDB)
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	destURI, err := r.migrateURI(node, "dest", models.NodeTypeSinkDB)
	if err != nil {
		return nil, fmt.Errorf("destination: %w", err)
	}

	sourceQuery, _ := node.Config["source_query"].(string)
	destTable, _ := node.Config["dest_table"].(string)
	dialect, _ := node.Config["dialect"].(string)
	mode, _ := node.Config["mode"].(string)
	keyColumns := configStringSlice(node.Config["key_columns"])
	if dialect == "" && destURI != "" {
		dialect = dialectForURI(destURI)
	}

	// Soft delete: a full-refresh sync that, instead of dropping rows that
	// have left the source, keeps them and stamps __brokoli_deleted_at. It
	// loads the source as an UPSERT (so present rows merge and nothing is
	// truncated), clears the stamp on rows that are back, and after the load
	// marks the rows whose key is no longer in the source. It needs a key to
	// tell rows apart, and the whole source each run to know what is gone, so
	// it is full-refresh only; incremental (which reads only new rows) cannot
	// see deletions and is refused.
	softDelete := strings.EqualFold(strings.TrimSpace(getStr(node.Config, "delete_policy")), "soft_delete")
	if softDelete {
		if len(keyColumns) == 0 {
			return nil, fmt.Errorf("migrate: soft delete needs key_columns to tell rows apart")
		}
		if boolConfig(node.Config["incremental"]) {
			return nil, fmt.Errorf("migrate: soft delete needs the whole source each run to see deletions, so it cannot be used with an incremental cursor")
		}
		mode = ModeUpsert
	}

	// CDC writes its first copy and every change with an upsert, whatever the
	// mode. A destination without one is refused below, before the capture
	// creates a replication slot that would hold the source's log.
	if boolConfig(node.Config["cdc"]) {
		mode = ModeUpsert
	}

	if sourceURI == "" || sourceQuery == "" {
		return nil, fmt.Errorf("migrate node requires source connection (source_conn_id or source_uri) and 'source_query'")
	}
	if destURI == "" || destTable == "" {
		return nil, fmt.Errorf("migrate node requires dest connection (dest_conn_id or dest_uri) and 'dest_table'")
	}
	if err := RefuseUnearnedWrite(destURI, mode); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if dialect == "" {
		dialect = "generic"
	}

	chunkSize := 5000
	if cs := intConfig(node.Config["chunk_size"]); cs > 0 {
		chunkSize = cs
	}
	createTable, _ := node.Config["create_table"].(bool)

	// Log-based CDC: the near-real-time capture tier. It reads the source's
	// change log from a stored position instead of re-querying the table, and
	// its apply handles deletes, so it is a distinct run path. The first run
	// snapshots through the ordinary migrate below (via a snapshot node), so
	// this branch owns every later run and the position bookkeeping.
	if boolConfig(node.Config["cdc"]) {
		return r.runCDCMigrate(ctx, node, sourceURI, destURI, destTable, keyColumns, softDelete, attempt)
	}

	// Cursor-incremental read: filter the source to rows past the
	// high-water mark of the last run, and advance that mark once this run
	// has written. The write-back happens in a defer so it runs after any
	// of the copy paths below, and only when they succeeded.
	if boolConfig(node.Config["incremental"]) {
		if cursorCol := getStr(node.Config, "cursor_column"); cursorCol != "" {
			filtered, save, err := r.prepareIncrementalMigrate(ctx, node, sourceURI, sourceQuery, cursorCol)
			if err != nil {
				return nil, fmt.Errorf("migrate incremental: %w", err)
			}
			sourceQuery = filtered
			defer func() {
				if retErr == nil && save != nil {
					save()
				}
			}()
		}
	}

	redactedSourceURI := redactURI(sourceURI)
	r.log(node.ID, models.LogLevelInfo, "Migration: %s → %s.%s (chunk size: %d)", redactedSourceURI[:min(40, len(redactedSourceURI))], destTable, dialect, chunkSize)

	// Read all from source (for now — chunked read requires LIMIT/OFFSET rewriting)
	r.log(node.ID, models.LogLevelInfo, "Reading from source...")
	sourceQuery, sourceArgs, err := r.bindNodeSQL(ctx, sourceURI, sourceQuery)
	if err != nil {
		return nil, fmt.Errorf("source query: %w", err)
	}
	if partitionArgs, ok := node.Config["_partition_args"].([]any); ok {
		sourceArgs = partitionArgs
	}
	r.recordExecutedSQL(node.ID, attempt, sourceQuery)
	writeCfg := SQLGenConfig{
		Dialect: dialect, Table: destTable, BatchSize: chunkSize, Mode: mode, KeyColumns: keyColumns,
		Partitioned: boolConfig(node.Config["_partition_disjoint"]),
		DedupPolicy: getStr(node.Config, "dedup_policy"),
	}
	// replay: the bulk write failed on a row, and the node wants the others.
	replay := false
	if !softDelete && !createTable {
		summary, err := r.migrateUnread(ctx, node.ID, sourceURI, sourceQuery, sourceArgs, destURI, writeCfg)
		if err == nil && summary != nil {
			return summary, nil
		}
		if replay = r.replaysRows(node, destTable, err); err != nil && !replay {
			return nil, bulkMigrateError(err, destTable, keyColumns)
		}
	}
	sourceDS, err := QueryDatabaseContext(ctx, sourceURI, sourceQuery, sourceArgs...)
	if err != nil {
		return nil, fmt.Errorf("source query: %w", err)
	}
	r.log(node.ID, models.LogLevelInfo, "Source: %d rows, %d columns", len(sourceDS.Rows), len(sourceDS.Columns))

	// Soft delete: add the tombstone column to the rows being written, set to
	// NULL, so a row that is back in the source is un-deleted when it merges.
	// The rows that have actually left the source are found with a sentinel
	// (markSoftDeletePending / finalizeSoftDeletes) around the load, with no
	// key list to carry.
	if softDelete {
		addDeletedAtColumn(sourceDS)
	}

	if err := r.checkMySQLUpsertKey(ctx, node.ID, destURI, SQLGenConfig{
		Dialect: dialect, Table: destTable, Mode: mode, KeyColumns: keyColumns, CreateTable: createTable,
	}); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}

	// #360: create the destination from the source's REAL column types
	// rather than from a sample of its values. The source is already asked
	// this question for pushdown; here the answer is kept. Falls back to
	// value inference when the source cannot report types (a file source
	// never could), which is what every migration did before.
	//
	// #376: the DDL is rendered here but no longer executed here. It is
	// handed to the write path, which runs it inside the bulk writer's own
	// transaction when a writer takes the load -- so creating the table
	// stops costing the fast path, and on Postgres a failed load still
	// rolls the creation back. Where no writer takes it, it is executed on
	// its own below, exactly as before.
	typedDDL := ""
	if createTable {
		srcTypes, _, haveTypes := sourceColumnTypes(ctx, sourceURI, sourceQuery, sourceArgs...)
		// The soft-delete tombstone is injected into the rows, not read from the
		// source, so the type reader never saw it. Give it a canonical type so a
		// typed destination DDL can create it (a nullable timestamp; the markers
		// are written as timestamp-literal strings, valid in such a column).
		if softDelete && haveTypes && srcTypes != nil {
			srcTypes[deletedAtColumn] = dbdialect.ColumnType{Class: dbdialect.TypeTimestamp, Nullable: true}
		}
		// Reconcile an existing destination before writing: add the columns
		// the source has gained, and make sure an upsert has a unique key to
		// merge on. A destination that is not there yet is a no-op here and
		// is created by the DDL below.
		inferred := inferTypes(sourceDS.Columns, sourceDS.Rows)
		ignoredCols, rerr := r.reconcileDestSchema(ctx, node, destURI, getDialect(dialect), destTable, sourceDS.Columns, srcTypes, inferred, mode, keyColumns)
		if rerr != nil {
			return nil, fmt.Errorf("migrate: %w", rerr)
		}
		// "ignore" drift policy: the destination keeps its shape, so drop the
		// source columns it does not have from the rows before they are written.
		if len(ignoredCols) > 0 {
			dropColumnsFromDataSet(sourceDS, ignoredCols)
			delete(srcTypes, "")
			for _, c := range ignoredCols {
				delete(srcTypes, c)
			}
		}
		if haveTypes && rendersColumnTypes(dialect) {
			tableEngine, _ := node.Config["table_engine"].(string)
			// Create the table with a key when the write upserts, so the
			// merge has a PRIMARY KEY to conflict on.
			var ddlKeys []string
			if strings.EqualFold(mode, ModeUpsert) {
				ddlKeys = keyColumns
			}
			ddl, err := createTableFromSourceTypes(dialect, tableEngine, destTable, sourceDS.Columns, srcTypes, ddlKeys)
			if err != nil {
				return nil, fmt.Errorf("migrate: %w", err)
			}
			typedDDL = ddl
		} else {
			r.log(node.ID, models.LogLevelWarning,
				"%s is created with column types inferred from the values: the source's own types cannot be carried to %s, "+
					"so widths and precision may not match", destTable, dialect)
		}
	}

	// Soft delete, phase 1: before the load, stamp every currently-live row
	// with the sentinel. The upsert below clears it on the rows that are in
	// the source; whatever still carries the sentinel afterwards is a row that
	// left the source. A no-op on the first run (the table is not there yet).
	if softDelete {
		if derr := r.markSoftDeletePending(ctx, destURI, getDialect(dialect), destTable); derr != nil {
			return nil, fmt.Errorf("migrate: %w", derr)
		}
	}

	// One config for the whole migration, so the write path is chosen once
	// with full information rather than per chunk.
	//
	// A rendered DDL supersedes the flag: the statement path must not emit
	// CREATE TABLE a second time.
	writeCfg.CreateTable = createTable && typedDDL == ""
	writeCfg.CreateDDL = typedDDL
	if len(sourceDS.Rows) > 0 { // only rows tell what types to infer
		if writeCfg, err = bulkCreateReady(writeCfg, sourceDS); err != nil {
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}

	// #376: a migration is a bulk load, and used to be the one write path
	// that never said so -- it rendered every row as SQL text even when the
	// destination had COPY or LOAD DATA. Appends and overwrites now go
	// through the same writer sink_db uses. Upsert has no bulk protocol and
	// keeps the chunked statement path below.
	if w, ok := bulkWriterFor(writeCfg); ok && !replay {
		sent := 0
		chunkNum := 0
		next := func() (*common.DataSet, error) {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("cancelled at chunk %d", chunkNum+1)
			}
			if sent >= len(sourceDS.Rows) {
				return nil, io.EOF
			}
			end := min(sent+chunkSize, len(sourceDS.Rows))
			chunk := &common.DataSet{Columns: sourceDS.Columns, Rows: sourceDS.Rows[sent:end]}
			sent = end
			chunkNum++
			r.log(node.ID, models.LogLevelInfo, "Chunk %d/%d: %d rows handed to the bulk writer (%d total)",
				chunkNum, totalChunksFor(len(sourceDS.Rows), chunkSize), len(chunk.Rows), sent)
			return chunk, nil
		}
		affected, err := w(ctx, destURI, writeCfg, sourceDS.Columns, next)
		if err == nil {
			if writeCfg.CreateDDL != "" {
				r.log(node.ID, models.LogLevelInfo, "Created %s from the source's column types, unless it was there", destTable)
			}
			r.log(node.ID, models.LogLevelInfo,
				"Migration complete: %d rows migrated to %s in %d chunks (bulk)", affected, destTable, chunkNum)
			if softDelete {
				if derr := r.finalizeSoftDeletes(ctx, destURI, getDialect(dialect), destTable, node); derr != nil {
					return nil, fmt.Errorf("migrate: %w", derr)
				}
			}
			return migrateSummary(int(affected), destTable, chunkNum), nil
		}
		if !r.replaysRows(node, destTable, err) {
			return nil, bulkMigrateError(err, destTable, keyColumns)
		}
		// fall through to the statement path, which routes rejects
	}

	// No bulk writer for this destination: the table is created on its own,
	// before the chunked statement path. Its types come from the source or from
	// all of the rows, since a later chunk may have what the first does not.
	if writeCfg.CreateTable && len(sourceDS.Rows) > 0 {
		if writeCfg.CreateDDL, err = createTableDDL(getDialect(dialect), writeCfg, sourceDS); err != nil {
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}
	if writeCfg.CreateDDL != "" {
		if err := writeCfg.validateIdentifiers(sourceDS.Columns); err != nil {
			return nil, fmt.Errorf("migrate: %w", err)
		}
		if _, err := ExecuteSQLContext(ctx, destURI, writeCfg.CreateDDL); err != nil {
			return nil, fmt.Errorf("migrate: create %s: %w", destTable, err)
		}
		r.log(node.ID, models.LogLevelInfo, "Created %s, unless it was there", destTable)
	}

	// The first chunk of an overwrite clears the table, so a source without
	// rows needs the clear on its own. The bulk writers do it by themselves.
	if len(sourceDS.Rows) == 0 && overwrites(mode) {
		if err := r.writeNoRows(ctx, node.ID, destURI, writeCfg); err != nil {
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}

	// Process in chunks
	totalMigrated := 0
	totalRejected := 0
	totalChunks := (len(sourceDS.Rows) + chunkSize - 1) / chunkSize
	binaryColumns := binaryColumnsOf(ctx, destURI, writeCfg, sourceDS)

	for i := 0; i < len(sourceDS.Rows); i += chunkSize {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("cancelled at chunk %d", (i/chunkSize)+1)
		}

		end := min(i+chunkSize, len(sourceDS.Rows))

		chunk := &common.DataSet{
			Columns: sourceDS.Columns,
			Rows:    sourceDS.Rows[i:end],
		}

		chunkNum := (i / chunkSize) + 1
		// Overwrite clears the table exactly once — the first chunk does the
		// DELETE; later chunks append, or they would wipe the rows the
		// earlier chunks just wrote. Upsert and append apply to every chunk.
		chunkMode := mode
		if i > 0 && overwrites(mode) {
			chunkMode = ModeAppend
		}
		cfg := SQLGenConfig{
			Dialect:     dialect,
			Table:       destTable,
			BatchSize:   chunkSize,
			Mode:        chunkMode,
			KeyColumns:  keyColumns,
			DedupPolicy: getStr(node.Config, "dedup_policy"),

			BinaryColumns: binaryColumns,
		}

		// Bad-row routing: a managed sync keeps the rows the destination
		// accepts and quarantines the ones it rejects, rather than failing
		// the whole run on one poison row. Only on the failure path does
		// this leave the batch speed of a clean chunk.
		if rejectRoutingEnabled(node) {
			written, rejected, werr := r.writeChunkWithRejects(ctx, node.ID, destURI, cfg, chunk, rejectsTableName(destTable))
			if werr != nil {
				return nil, humanizeOr(werr, dbErrorHints{Role: "destination", Table: destTable, KeyCols: keyColumns}, fmt.Sprintf("execute chunk %d", chunkNum))
			}
			totalMigrated += written
			totalRejected += rejected
			if rejected > 0 {
				r.log(node.ID, models.LogLevelWarning, "Chunk %d/%d: %d rows written, %d rejected to %s (%d written total)",
					chunkNum, totalChunks, written, rejected, rejectsTableName(destTable), totalMigrated)
			} else {
				r.log(node.ID, models.LogLevelInfo, "Chunk %d/%d: %d rows written (%d total)", chunkNum, totalChunks, written, totalMigrated)
			}
			continue
		}

		sql, err := GenerateSQL(cfg, chunk)
		if err != nil {
			return nil, fmt.Errorf("generate SQL chunk %d: %w", chunkNum, err)
		}

		affected, err := ExecuteSQLContext(ctx, destURI, sql)
		if err != nil {
			return nil, humanizeOr(err, dbErrorHints{Role: "destination", Table: destTable, KeyCols: keyColumns}, fmt.Sprintf("execute chunk %d", chunkNum))
		}

		totalMigrated += int(affected)
		r.log(node.ID, models.LogLevelInfo, "Chunk %d/%d: %d rows written (%d total)", chunkNum, totalChunks, affected, totalMigrated)
	}

	if totalRejected > 0 {
		r.log(node.ID, models.LogLevelWarning, "Migration complete: %d rows migrated to %s in %d chunks, %d rejected to %s",
			totalMigrated, destTable, totalChunks, totalRejected, rejectsTableName(destTable))
	} else {
		r.log(node.ID, models.LogLevelInfo, "Migration complete: %d rows migrated to %s in %d chunks", totalMigrated, destTable, totalChunks)
	}

	if softDelete {
		if derr := r.finalizeSoftDeletes(ctx, destURI, getDialect(dialect), destTable, node); derr != nil {
			return nil, fmt.Errorf("migrate: %w", derr)
		}
	}

	return migrateSummaryWithRejects(totalMigrated, destTable, totalChunks, totalRejected), nil
}

// migrateUnread copies without holding the rows: inside PostgreSQL when both
// sides are one server, else from the source's cursor into the bulk writer.
// It returns nil when neither can take this copy.
func (r *Runner) migrateUnread(ctx context.Context, nodeID, sourceURI, query string, args []any, destURI string, cfg SQLGenConfig) (*common.DataSet, error) {
	if canMigratePostgresSameServer(sourceURI, destURI, cfg.Dialect, cfg.Mode, query) {
		r.log(nodeID, models.LogLevelInfo, "Migration: staging the source query inside PostgreSQL")
		affected, err := migratePostgresSameServer(ctx, destURI, query, cfg.Table, cfg.KeyColumns, args, cfg.Partitioned)
		if err != nil {
			return nil, err
		}
		return migrateSummary(int(affected), cfg.Table, 1), nil
	}
	writer, ok := bulkWriterFor(cfg)
	if !ok || !strings.EqualFold(cfg.Dialect, "postgres") {
		return nil, nil
	}
	r.log(nodeID, models.LogLevelInfo, "Migration: streaming source batches into the bulk writer")
	affected, chunks, err := r.streamMigrateBulk(ctx, sourceURI, query, args, destURI, cfg, writer)
	if err != nil {
		return nil, err
	}
	r.log(nodeID, models.LogLevelInfo, "Migration complete: %d rows migrated to %s in %d streamed chunks", affected, cfg.Table, chunks)
	return migrateSummary(int(affected), cfg.Table, chunks), nil
}

// bulkMigrateError words a failed bulk write for the person who reads the run.
// A dedup policy that stopped it has said all there is to say.
func bulkMigrateError(err error, table string, keyColumns []string) error {
	if errors.Is(err, errDedupPolicyFail) {
		return fmt.Errorf("migrate: %w", err)
	}
	return humanizeOr(err, dbErrorHints{Role: "destination", Table: table, KeyCols: keyColumns}, "migrate: bulk write to "+table)
}

// replaysRows reports whether a failed bulk write is repeated row by row, to
// keep the rows the destination accepts and set the others aside. The bulk
// write was one transaction, so the replay cannot write a row twice. A dropped
// connection or a missing column is not one row's fault, and a dedup policy
// of "fail" is a deliberate stop.
func (r *Runner) replaysRows(node models.Node, table string, err error) bool {
	if !rejectRoutingEnabled(node) || errors.Is(err, errDedupPolicyFail) || !isRowDataError(err) {
		return false
	}
	r.log(node.ID, models.LogLevelWarning,
		"the bulk write to %s was rejected by a row; re-running it row by row to keep the good rows and quarantine the bad ones", table)
	return true
}

// totalChunksFor is how many chunks a row count divides into, for the
// progress line both migrate paths log.
func totalChunksFor(rows, chunkSize int) int {
	if chunkSize <= 0 {
		return 1
	}
	return (rows + chunkSize - 1) / chunkSize
}

// migrateSummary is the one-row dataset a migrate node reports, shared so
// the bulk and statement paths cannot describe the same work differently.
func migrateSummary(rows int, table string, chunks int) *common.DataSet {
	return &common.DataSet{
		Columns: []string{"migrated_rows", "table", "chunks"},
		Rows: []common.DataRow{{
			"migrated_rows": rows,
			"table":         table,
			"chunks":        chunks,
		}},
	}
}

// migrateSummaryWithRejects is migrateSummary plus the count of rows
// quarantined to the rejects table, reported so a run that kept its good
// rows still says how many it set aside and why a person should look.
func migrateSummaryWithRejects(rows int, table string, chunks, rejected int) *common.DataSet {
	ds := migrateSummary(rows, table, chunks)
	ds.Columns = append(ds.Columns, "rejected_rows")
	ds.Rows[0]["rejected_rows"] = rejected
	return ds
}

// migratedRowsFromSummary reads the true count a migrate node moved from its
// one-row summary dataset (migrateSummary / migrateSummaryWithRejects), so the
// runner reports the rows moved rather than the summary's single row.
func migratedRowsFromSummary(ds *common.DataSet) (int, bool) {
	if ds == nil || len(ds.Rows) != 1 {
		return 0, false
	}
	v, ok := ds.Rows[0]["migrated_rows"]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	}
	return 0, false
}

func (r *Runner) nodeByID(id string) *models.Node {
	for i := range r.pipe.Nodes {
		if r.pipe.Nodes[i].ID == id {
			return &r.pipe.Nodes[i]
		}
	}
	return nil
}

// runArtifactSink stores bytes in one run's namespace, so a fetcher can hold
// a response by reference without being handed the whole store or the
// ability to reach another run's data.
type runArtifactSink struct {
	store artifact.Store
	runID string
}

func (s *runArtifactSink) PutArtifact(ctx context.Context, r io.Reader, mediaType string) (*artifact.ArtifactRef, error) {
	return s.store.Put(ctx, s.runID, r, artifact.PutOptions{MediaType: mediaType})
}

// attachArtifactSink gives a fetcher somewhere to store response="artifact"
// bodies, when this runner has both a blob store and a run to scope them to.
//
// Silent when either is missing: a dry run has no run ID, and an
// ArtifactStore that is not a BlobStoreProvider has nowhere to put bytes.
// The fetcher then keeps its previous behaviour of inlining the body, which
// is the correct result when there is nowhere to store it — see
// RESTFetcher.artifactResult.
func (r *Runner) attachArtifactSink(fetcher fetchers.Fetcher) {
	aware, ok := fetcher.(fetchers.ArtifactAwareFetcher)
	if !ok {
		return
	}
	provider, ok := r.artifactStore.(BlobStoreProvider)
	if !ok || r.run == nil || r.run.ID == "" {
		return
	}
	blobs := provider.Blobs()
	if blobs == nil {
		return
	}
	aware.SetArtifactSink(&runArtifactSink{store: blobs, runID: r.run.ID})
}

// bigQueryRequest is what every BigQuery call of a node takes: its config,
// with the IDs its jobs are labelled by, and how it authenticates.
func (r *Runner) bigQueryRequest(node models.Node) (map[string]any, googleAuth, error) {
	config := make(map[string]any, len(node.Config)+2)
	maps.Copy(config, node.Config)
	config["node_id"] = node.ID
	if r.run != nil {
		config["run_id"] = r.run.ID
	}
	auth, err := r.bigQuerySettings(node.Config, node.ID)
	return config, auth, err
}

// bigQuerySettings resolves the BigQuery connection a node names, in the
// run's workspace, and returns its settings for the backend to authenticate
// with. It is called at the moment the node talks to BigQuery, on the
// machine that runs it, and the result goes straight to the backend: the key
// never sits in node.Config, where it could reach a log, a persisted record
// or a work order (ADR-042 section 1; the pattern #760 uses for remote pages).
//
// A node with no conn_id has no stored settings, and the backend uses the
// machine's own identity where that is allowed.
func (r *Runner) bigQuerySettings(config map[string]any, nodeID string) (googleAuth, error) {
	connID, _ := config["conn_id"].(string)
	if connID == "" {
		return googleAuth{}, nil
	}
	if r.connResolver == nil {
		return googleAuth{}, fmt.Errorf("BigQuery connection %q cannot be resolved: this runner has no connection resolver", connID)
	}
	conn, err := r.connResolver.ResolveConnectionScoped(connID, r.credScope(nodeID))
	if err != nil {
		return googleAuth{}, err
	}
	if conn.Type != models.ConnTypeBigQuery {
		return googleAuth{}, fmt.Errorf("connection %q is type %q, not bigquery", connID, conn.Type)
	}
	return r.googleAuthFor(conn, models.Node{ID: nodeID}), nil
}

// googleAuthFor is how a node authenticates to Google (BigQuery, Cloud
// Storage) with conn: its settings, the deployment's token source, and a
// token request naming the run's workspace, the connection's immutable ID,
// the run and the node.
func (r *Runner) googleAuthFor(conn *models.Connection, node models.Node) googleAuth {
	auth := googleAuth{
		settings: conn.Extra,
		request: identity.TokenRequest{
			WorkspaceID: r.workspaceID(),
			SubjectKind: "connection",
			// The immutable ID, never the slug: a customer's trust
			// configuration matches the token's subject exactly (Azure
			// allows no wildcards), so a rename must not change it.
			SubjectID: conn.ID,
			NodeID:    node.ID,
		},
	}
	if r.connResolver != nil {
		auth.tokens = r.connResolver.TokenSource()
	}
	if r.run != nil {
		auth.request.RunID = r.run.ID
	}
	return auth
}
