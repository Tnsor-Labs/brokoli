package plugins

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Manager is the host-side plugin registry. It scans a directory of
// installed plugin manifests at startup, maintains a map from node
// type to manifest, and implements the extensions.NodeExecutor
// interface so the existing runner's executor loop in
// engine/runner.go picks up plugin-registered node types without any
// code change to the engine itself.
//
// Usage:
//
//	mgr, _ := plugins.NewManager(plugins.DefaultDir())
//	registry := extensions.DefaultRegistry()
//	registry.Executors = append(registry.Executors, mgr)
//
// The engine's node-resolution loop asks each registered executor
// "CanHandle(nodeType)?" before falling through to the built-in
// switch. Plugin-registered types are handled by this manager; the
// engine never learns about them individually.
type Manager struct {
	dir string

	// Default timeout for plugin invocations. Can be overridden per
	// call by the node executor via context deadlines.
	DefaultTimeout time.Duration

	// StateStore persists the incremental-sync cursor a source plugin
	// returns, so the next run of the same (pipeline, node, stream)
	// resumes. Optional: when nil (a CLI invocation, or any host with no
	// run store), a source node reads from the start every run and logs a
	// warning when a plugin returns a cursor it cannot keep. The server
	// wires this to its store in cmd/serve.go.
	StateStore ConnectorStateStore

	mu        sync.RWMutex
	manifests map[string]*Manifest // plugin name -> manifest
	previous  map[string]*Manifest // plugin name -> the version before it
	nodeTypes map[string]*Manifest // node type -> owning manifest
}

// ConnectorStateStore is the narrow persistence contract the manager needs
// to keep incremental-sync cursors across runs (Tnsor-Labs/brokoli#993).
// The implementation lives in package store (SQLiteStore and PostgresStore);
// the manager depends on this interface rather than importing store, so the
// plugin package stays free of a database dependency and a store-less host
// (the CLI) keeps working with StateStore left nil.
//
// state is the plugin's opaque MsgState value serialized as JSON. configHash
// fingerprints the node config the cursor was stored under: a read whose
// config hash differs from the stored one ignores the cursor and starts from
// scratch, so a config change never resumes against a stale cursor.
type ConnectorStateStore interface {
	GetConnectorState(pipelineID, nodeID, stream string) (state, configHash string, ok bool, err error)
	SetConnectorState(pipelineID, nodeID, stream, state, configHash string) error
}

// configFingerprint returns a stable hash of a node's config, used to decide
// whether a stored cursor still applies. encoding/json sorts map keys, so the
// same config always hashes the same regardless of field order.
func configFingerprint(config map[string]interface{}) (string, error) {
	b, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// DefaultDir returns the default plugin directory. In order of
// preference: BROKOLI_PLUGIN_DIR env var, then $XDG_DATA_HOME/brokoli/plugins,
// then $HOME/.brokoli/plugins. Never returns an error — if none of
// the above can be resolved it returns a relative "./plugins" and
// LoadAll silently does nothing when the directory doesn't exist.
func DefaultDir() string {
	if dir := os.Getenv("BROKOLI_PLUGIN_DIR"); dir != "" {
		return dir
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "brokoli", "plugins")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".brokoli", "plugins")
	}
	return "plugins"
}

// NewManager constructs a plugin manager rooted at dir and loads any
// manifests already present. Missing dir is not an error — the manager
// starts empty and a later `brokoli plugins install` populates it.
func NewManager(dir string) (*Manager, error) {
	m := &Manager{
		dir:            dir,
		DefaultTimeout: 5 * time.Minute,
	}
	if err := m.LoadAll(); err != nil {
		return m, err
	}
	return m, nil
}

// LoadAll (re)scans the plugin directory and refreshes the registry.
// Safe to call concurrently with other manager operations — grabs the
// write lock for the swap. Errors loading individual plugins are
// logged but do not abort the whole scan; one bad plugin shouldn't
// take the whole host down.
func (m *Manager) LoadAll() error {
	installs, err := scan(m.dir)
	if err != nil {
		return err
	}
	manifests := make(map[string]*Manifest, len(installs))
	previous := make(map[string]*Manifest)
	nodeTypes := make(map[string]*Manifest)
	for _, name := range slices.Sorted(maps.Keys(installs)) {
		man := installs[name][0]
		manifests[name] = man
		if len(installs[name]) > 1 {
			previous[name] = installs[name][1]
		}
		for _, nt := range man.NodeTypes {
			if owner := nodeTypes[nt.Type]; owner != nil {
				log.Printf("plugins: node type %q already owned by plugin %q (skipping declaration in %q)",
					nt.Type, owner.Name, name)
				continue
			}
			nodeTypes[nt.Type] = man
		}
	}

	m.mu.Lock()
	m.manifests, m.previous, m.nodeTypes = manifests, previous, nodeTypes
	m.mu.Unlock()

	if len(manifests) > 0 {
		log.Printf("plugins: loaded %d plugin(s) registering %d node type(s) from %s",
			len(manifests), len(nodeTypes), m.dir)
	}
	return nil
}

// Dir returns the directory this manager scans.
func (m *Manager) Dir() string { return m.dir }

// List returns a stable-ordered snapshot of installed plugin manifests.
// Used by the `brokoli plugins list` CLI command.
func (m *Manager) List() []*Manifest {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Manifest, 0, len(m.manifests))
	for _, man := range m.manifests {
		out = append(out, man)
	}
	// Stable by name so CLI output is deterministic.
	sortManifestsByName(out)
	return out
}

// Get returns the manifest for a given plugin name, or nil if not
// installed.
func (m *Manager) Get(name string) *Manifest {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.manifests[name]
}

// Resolve returns the manifest that owns the given node type, or nil
// if the type isn't registered with any plugin.
func (m *Manager) Resolve(nodeType string) *Manifest {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.nodeTypes[nodeType]
}

// resolveOnDisk is Resolve for a caller about to run the plugin. The command
// line, or another server on a shared volume, may have upgraded it more than
// once since the last LoadAll and deleted the version this manager knows.
func (m *Manager) resolveOnDisk(nodeType string) *Manifest {
	man := m.Resolve(nodeType)
	if man == nil || exists(man.Dir()) {
		return man
	}
	if err := m.LoadAll(); err != nil {
		log.Printf("plugins: reload: %v", err)
	}
	return m.Resolve(nodeType)
}

// NodeTypes returns the full list of plugin-registered node types
// (names only). Used by the CLI and UI to enumerate available nodes.
func (m *Manager) NodeTypes() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.nodeTypes))
	for t := range m.nodeTypes {
		out = append(out, t)
	}
	return out
}

// Previous returns the version of a plugin that Rollback would return to, or
// nil.
func (m *Manager) Previous(name string) *Manifest {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.previous[name]
}

// Rollback returns a plugin to its previous version and reloads.
func (m *Manager) Rollback(name string) (*Manifest, error) {
	man, err := Rollback(m.dir, name)
	if err != nil {
		return nil, err
	}
	return man, m.LoadAll()
}

// Remove deletes every version of a plugin from disk and drops it from the
// in-memory registry. Errors if the plugin isn't installed.
func (m *Manager) Remove(name string) error {
	all, err := scan(m.dir)
	if err != nil {
		return err
	}
	if len(all[name]) == 0 {
		return fmt.Errorf("plugin %q is not installed", name)
	}
	// The active version last: a removal that fails partway leaves it
	// installed, rather than an older one in its place.
	for _, man := range slices.Backward(all[name]) {
		if err := os.RemoveAll(man.Dir()); err != nil {
			return fmt.Errorf("remove plugin %s: %w", name, err)
		}
	}
	return m.LoadAll()
}

// ─── extensions.NodeExecutor implementation ───────────────────────
//
// The engine's node resolver (engine/runner.go:runNodeLogic) iterates
// registered NodeExecutors before falling through to built-in types.
// A plugin manager satisfying this interface lets plugin-registered
// node types flow through the exact same path as the enterprise K8s
// executor — no special-casing in the engine.

// Name returns the executor name for log lines.
func (m *Manager) Name() string { return "plugins" }

// CanHandle reports whether a loaded plugin can currently execute the given
// node type. Transform manifests remain discoverable and structurally
// declarable, but Manager.Execute does not implement them yet.
func (m *Manager) CanHandle(nodeType string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	man := m.nodeTypes[nodeType]
	if man == nil {
		return false
	}
	kind := kindOfNodeType(man, nodeType)
	return kind == KindSource || kind == KindSink
}

// Execute runs a pipeline node through its plugin. The plugin's
// declared Kind determines whether it's a source (read records),
// a sink (write records), or a transform (read + write).
func (m *Manager) Execute(ctx extensions.ExecutionContext) (*extensions.ExecutionResult, error) {
	man := m.resolveOnDisk(ctx.NodeType)
	if man == nil {
		// Shouldn't happen — the engine only calls Execute after
		// CanHandle returned true — but defensive.
		return nil, fmt.Errorf("plugin manager: no plugin registered for node type %q", ctx.NodeType)
	}
	kind := kindOfNodeType(man, ctx.NodeType)
	if kind == "" {
		return nil, fmt.Errorf("plugin %s: node type %q not declared in manifest", man.Name, ctx.NodeType)
	}

	// Config comes from the node. Stream is a required config field
	// for source/sink nodes — the plugin needs to know which of its
	// discoverable streams to read/write. Transforms don't need one.
	cfg := Config(ctx.Config)
	stream, _ := ctx.Config["stream"].(string)

	// Use the real run/attempt context now threaded through ExecutionContext
	// so a plugin invocation is cancelled along
	// with the pipeline run or the node's own timeout, instead of running
	// on an unrelated background context that never observes either.
	bgCtx := ctx.Context
	if bgCtx == nil {
		bgCtx = context.Background()
	}
	if bgCtx.Err() != nil {
		return nil, fmt.Errorf("plugin %s: not started: %w", man.Name, context.Cause(bgCtx))
	}

	// One owner for the deadline (#235). An attempt that has one keeps it,
	// and the runner adds none of its own; DefaultTimeout is only for a
	// caller that set no limit.
	timeout := m.DefaultTimeout
	if _, ok := bgCtx.Deadline(); ok {
		timeout = 0
	}
	runner := NewRunner(man, timeout)

	// Runner invokes LogHandler from two goroutines - the stderr drain
	// and the stdout JSONL decoder - so appends must be synchronized.
	// Reading logs after Run returns needs no lock: Run joins both
	// goroutines (stderrWG.Wait, proc.Wait) before returning.
	var (
		logsMu sync.Mutex
		logs   []string
	)
	appendLog := func(line string) {
		logsMu.Lock()
		logs = append(logs, line)
		logsMu.Unlock()
	}
	runner.LogHandler = func(level LogLevel, msg string) {
		appendLog(fmt.Sprintf("[%s] %s", level, msg))
	}

	// Surface structured progress in the run log for now. Delivering it
	// live to the UI needs a progress sink on
	// extensions.ExecutionContext - deliberately out of scope for this
	// change; see ADR-013's Update section.
	runner.ProgressHandler = func(p Progress) {
		appendLog("[progress] " + formatProgress(p))
	}

	start := time.Now()
	switch kind {
	case KindSource:
		if stream == "" {
			return nil, fmt.Errorf("plugin %s: source node %q missing required 'stream' config field",
				man.Name, ctx.NodeType)
		}
		// Incremental-sync state (Tnsor-Labs/brokoli#993). When a run store
		// is wired and this is a real pipeline node, load the cursor the
		// last successful run of this (pipeline, node, stream) returned and
		// pass it back to the plugin, then persist the advanced cursor on
		// success. The cursor only applies if the node config has not
		// changed since it was stored; otherwise the run reads from the
		// start, so a config change never resumes against a stale cursor.
		canPersistState := m.StateStore != nil && ctx.PipelineID != "" && ctx.NodeID != ""
		var (
			priorState map[string]interface{}
			cfgHash    string
		)
		if canPersistState {
			h, herr := configFingerprint(ctx.Config)
			if herr != nil {
				// A config that will not serialize cannot be fingerprinted,
				// so we cannot safely match a stored cursor to it: read from
				// the start and skip persistence for this run.
				appendLog(fmt.Sprintf("[warn] could not fingerprint config for stream %q (%v); reading from the start and not storing state", stream, herr))
				canPersistState = false
			} else {
				cfgHash = h
				raw, storedHash, ok, gerr := m.StateStore.GetConnectorState(ctx.PipelineID, ctx.NodeID, stream)
				switch {
				case gerr != nil:
					appendLog(fmt.Sprintf("[warn] could not load incremental state for stream %q (%v); reading from the start", stream, gerr))
				case ok && storedHash != cfgHash:
					appendLog(fmt.Sprintf("[info] node config changed since the last run; incremental state for stream %q is reset and this run reads from the start", stream))
				case ok:
					if uerr := json.Unmarshal([]byte(raw), &priorState); uerr != nil {
						appendLog(fmt.Sprintf("[warn] stored incremental state for stream %q is unreadable (%v); reading from the start", stream, uerr))
						priorState = nil
					}
				}
			}
		}

		res, err := runner.Read(bgCtx, cfg, stream, priorState)
		if err != nil {
			// A failed run keeps whatever cursor was already stored: we
			// have not written anything, so the next run retries from the
			// same point.
			return &extensions.ExecutionResult{Logs: logs}, err
		}

		if len(res.State) > 0 {
			switch {
			case canPersistState:
				raw, merr := json.Marshal(res.State)
				if merr != nil {
					appendLog(fmt.Sprintf("[warn] could not serialize incremental state for stream %q (%v); it was not stored, so the next run reads from the start", stream, merr))
				} else if serr := m.StateStore.SetConnectorState(ctx.PipelineID, ctx.NodeID, stream, string(raw), cfgHash); serr != nil {
					appendLog(fmt.Sprintf("[warn] could not persist incremental state for stream %q (%v); the next run reads from the start", stream, serr))
				}
			default:
				// No run store (a CLI invocation) or no pipeline/node
				// identity: the cursor cannot be kept, so an incremental
				// connector reads from the start every run. Surface that
				// rather than let it look like working incremental sync.
				appendLog(fmt.Sprintf(
					"[warn] plugin %s returned incremental state for stream %q, "+
						"but this host does not persist or replay it, so the "+
						"next run reads from the start (Tnsor-Labs/brokoli#993)",
					man.Name, stream))
			}
		}
		ds := recordsToDataSet(res.Records)
		return &extensions.ExecutionResult{
			OutputData: ds,
			RowCount:   len(ds.Rows),
			DurationMs: time.Since(start).Milliseconds(),
			Logs:       logs,
		}, nil

	case KindSink:
		if stream == "" {
			return nil, fmt.Errorf("plugin %s: sink node %q missing required 'stream' config field",
				man.Name, ctx.NodeType)
		}
		input, ok := ctx.InputData.(*common.DataSet)
		if !ok || input == nil {
			return nil, fmt.Errorf("plugin %s: sink node %q requires input data",
				man.Name, ctx.NodeType)
		}
		if err := runner.Write(bgCtx, cfg, stream, dataSetToRecords(input)); err != nil {
			return &extensions.ExecutionResult{Logs: logs}, err
		}
		return &extensions.ExecutionResult{
			OutputData: input, // pass-through so downstream nodes (rare for sinks) still see the data
			RowCount:   len(input.Rows),
			DurationMs: time.Since(start).Milliseconds(),
			Logs:       logs,
		}, nil

	case KindTransform:
		// Transforms read the input via stdin, emit new records on
		// stdout. We reuse the same read path as sources but pipe the
		// upstream dataset in as the "extraStdin" body of the call.
		// Phase 1: shell out to Read() with a synthetic ReadParams —
		// plugins that declare transform kind must accept records on
		// stdin after the config header. Real support is a Phase 2
		// item; for now we return an explicit error so authors get a
		// clear signal.
		return nil, fmt.Errorf("plugin %s: transform node kind is not yet supported in Phase 1", man.Name)

	default:
		return nil, fmt.Errorf("plugin %s: unknown node kind %q", man.Name, kind)
	}
}

// DeclaredCapabilities implements extensions.NodeKindDeclarer, translating
// a plugin's manifest-declared Kind into the engine's structural
// capability tags. Without this, a pipeline whose only source is a
// plugin-registered node type silently fails the "pipeline must have a
// source" structural check unless its author manually sets
// Node.Capabilities — the manifest's Kind: "source" declaration was
// otherwise never connected to that check (Tnsor-Labs/brokoli#62).
func (m *Manager) DeclaredCapabilities(nodeType string) ([]string, bool) {
	man := m.Resolve(nodeType)
	if man == nil {
		return nil, false
	}
	switch kindOfNodeType(man, nodeType) {
	case KindSource:
		return []string{"source"}, true
	case KindSink:
		return []string{"sink"}, true
	case KindTransform:
		return []string{"compute"}, true
	default:
		return nil, false
	}
}

// ─── helpers ──────────────────────────────────────────────────────

// kindOfNodeType looks up a manifest's declared kind for the given
// node type. Returns "" if the type isn't in the manifest.
func kindOfNodeType(m *Manifest, nodeType string) NodeKind {
	for _, nt := range m.NodeTypes {
		if nt.Type == nodeType {
			return nt.Kind
		}
	}
	return ""
}

// formatProgress renders a Progress into a single human-readable log
// line. Every field is optional, so this degrades cleanly: a plugin
// reporting only a count produces "21 pages", one reporting nothing
// measurable still produces a stable "progress" prefix rather than an
// empty line.
func formatProgress(p Progress) string {
	var b strings.Builder
	// hasTotal carries the divide guard (*p.Total > 0) as well as the
	// nil checks, so the percentage below can never divide by zero and
	// the condition stays in one place rather than being restated.
	hasTotal := p.Current != nil && p.Total != nil && *p.Total > 0
	switch {
	case hasTotal:
		fmt.Fprintf(&b, "%d/%d", *p.Current, *p.Total)
	case p.Current != nil:
		fmt.Fprintf(&b, "%d", *p.Current)
	default:
		b.WriteString("progress")
	}
	if p.Current != nil && p.Unit != "" {
		fmt.Fprintf(&b, " %s", p.Unit)
	}
	if hasTotal {
		fmt.Fprintf(&b, " (%.0f%%)", float64(*p.Current)/float64(*p.Total)*100)
	}
	if p.RowsOut > 0 {
		fmt.Fprintf(&b, " · %d rows out", p.RowsOut)
	}
	if p.Rate > 0 {
		fmt.Fprintf(&b, " · %.1f/s", p.Rate)
	}
	if p.Message != "" {
		fmt.Fprintf(&b, " · %s", p.Message)
	}
	return b.String()
}

// recordsToDataSet converts a flat record list into a common.DataSet.
// Column order is stable: first-row key order, then keys seen later,
// appended in the order they show up. Later records with missing keys
// produce nil cells for those columns so the dataset stays rectangular.
func recordsToDataSet(records []map[string]interface{}) *common.DataSet {
	ds := &common.DataSet{}
	if len(records) == 0 {
		return ds
	}
	seen := make(map[string]bool)
	// First pass: collect column order.
	for _, rec := range records {
		for k := range rec {
			if !seen[k] {
				seen[k] = true
				ds.Columns = append(ds.Columns, k)
			}
		}
	}
	// Second pass: build rows.
	ds.Rows = make([]common.DataRow, 0, len(records))
	for _, rec := range records {
		row := make(common.DataRow, len(ds.Columns))
		for _, col := range ds.Columns {
			if v, ok := rec[col]; ok {
				row[col] = v
			}
		}
		ds.Rows = append(ds.Rows, row)
	}
	return ds
}

// dataSetToRecords converts a DataSet back into flat record form for
// sink plugins. Each row becomes a map[string]interface{} with the
// declared columns.
func dataSetToRecords(ds *common.DataSet) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(ds.Rows))
	for _, row := range ds.Rows {
		rec := make(map[string]interface{}, len(ds.Columns))
		for _, col := range ds.Columns {
			rec[col] = row[col]
		}
		out = append(out, rec)
	}
	return out
}

// sortManifestsByName sorts in place.
func sortManifestsByName(m []*Manifest) {
	for i := 1; i < len(m); i++ {
		for j := i; j > 0 && m[j-1].Name > m[j].Name; j-- {
			m[j-1], m[j] = m[j], m[j-1]
		}
	}
}

// WriteManifest helper for install-time: serializes a manifest to a
// manifest.json file inside a plugin directory. Kept here so the CLI
// and integration tests share one code path.
func WriteManifest(dir string, m *Manifest) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	buf, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "manifest.json"), buf, 0o600)
}
