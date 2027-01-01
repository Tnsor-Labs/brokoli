package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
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

	// Launch runs the calls made for pipeline nodes. Nil runs them as local
	// processes.
	Launch Launch

	mu        sync.RWMutex
	manifests map[string]*Manifest // plugin name -> manifest
	previous  map[string]*Manifest // plugin name -> the version before it
	nodeTypes map[string]*Manifest // node type -> owning manifest
}

// SetStateStore sets StateStore. A type that embeds a Manager has it too, so
// a host can give one store to every executor that keeps cursors.
func (m *Manager) SetStateStore(s ConnectorStateStore) { m.StateStore = s }

// Registry returns m. A type that embeds a Manager has it too, which is how
// ManagerOf finds the manager of a host.
func (m *Manager) Registry() *Manager { return m }

// ManagerOf returns the plugin manager among executors, also one that a host
// has embedded in a type of its own, or nil. A server has one: the API
// installs into the same manager that runs the plugins.
func ManagerOf(executors []extensions.NodeExecutor) *Manager {
	for _, ex := range executors {
		if r, ok := ex.(interface{ Registry() *Manager }); ok {
			return r.Registry()
		}
	}
	return nil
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

// CanHandle reports whether a loaded plugin has the given node type.
func (m *Manager) CanHandle(nodeType string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.nodeTypes[nodeType] != nil
}

// invocation is one call of a plugin for a pipeline node: the version that
// runs, its config, and where its log lines go.
type invocation struct {
	man    *Manifest
	kind   NodeKind
	cfg    Config
	stream string
	runner *Runner
	ctx    context.Context
	start  time.Time

	// live is ExecutionContext.Log. Without it the lines are kept in logs.
	//
	// The runner logs from two goroutines, the stderr drain and the stdout
	// decoder. It joins both before a call returns, so reading logs after
	// one needs no lock.
	live func(string)
	mu   sync.Mutex
	logs []string
}

func (inv *invocation) log(line string) {
	if inv.live != nil {
		inv.live(line)
		return
	}
	inv.mu.Lock()
	defer inv.mu.Unlock()
	inv.logs = append(inv.logs, line)
}

// result is what a read returned, as the engine takes it.
func (inv *invocation) result(res *RunResult) *extensions.ExecutionResult {
	ds := recordsToDataSet(res.Records, res.Columns)
	return &extensions.ExecutionResult{
		OutputData: ds,
		RowCount:   len(ds.Rows),
		DurationMs: time.Since(inv.start).Milliseconds(),
		Logs:       inv.logs,
	}
}

// invocation prepares a call of the plugin that owns ctx's node type, to run
// the node.
func (m *Manager) invocation(ctx extensions.ExecutionContext) (*invocation, error) {
	inv, err := m.call(ctx)
	if err != nil {
		return nil, err
	}
	// A source or sink has to say which of the plugin's streams it means.
	inv.stream, _ = ctx.Config["stream"].(string)
	if inv.stream == "" && (inv.kind == KindSource || inv.kind == KindSink) {
		return nil, fmt.Errorf("plugin %s: %s node %q missing required 'stream' config field", inv.man.Name, inv.kind, ctx.NodeType)
	}
	return inv, nil
}

// call prepares any call of the plugin that owns ctx's node type.
func (m *Manager) call(ctx extensions.ExecutionContext) (*invocation, error) {
	man := m.resolveOnDisk(ctx.NodeType)
	if man == nil {
		// The engine asks CanHandle first, so this is defensive.
		return nil, fmt.Errorf("plugin manager: no plugin registered for node type %q", ctx.NodeType)
	}
	inv := &invocation{man: man, kind: kindOfNodeType(man, ctx.NodeType), cfg: Config(ctx.Config), ctx: ctx.Context, live: ctx.Log, start: time.Now()}
	if inv.kind == "" {
		return nil, fmt.Errorf("plugin %s: node type %q not declared in manifest", man.Name, ctx.NodeType)
	}
	if inv.ctx == nil {
		inv.ctx = context.Background()
	}
	if inv.ctx.Err() != nil {
		return nil, fmt.Errorf("plugin %s: not started: %w", man.Name, context.Cause(inv.ctx))
	}

	// One owner for the deadline (#235). An attempt that has one keeps it,
	// and the runner adds none of its own; DefaultTimeout is only for a
	// caller that set no limit.
	timeout := m.DefaultTimeout
	if _, ok := inv.ctx.Deadline(); ok {
		timeout = 0
	}
	inv.runner = NewRunner(man, timeout)
	inv.runner.LogHandler = func(level LogLevel, msg string) {
		inv.log(fmt.Sprintf("[%s] %s", level, msg))
	}
	inv.runner.ProgressHandler = func(p Progress) {
		inv.log("[progress] " + formatProgress(p))
	}
	if m.Launch != nil {
		inv.runner.launch = func(callCtx context.Context, cmd Command, input []byte, records io.Reader) (*RunResult, error) {
			return m.Launch(callCtx, Call{
				Manifest: man, Node: ctx, Command: cmd, Input: input, Records: records,
				Timeout: timeout, Log: inv.runner.LogHandler, Progress: inv.runner.ProgressHandler,
			})
		}
	}
	return inv, nil
}

// connect gives the call the connections its node names, if the plugin asks
// for them.
func (inv *invocation) connect(ctx extensions.ExecutionContext) error {
	if decl := inv.man.nodeType(ctx.NodeType); decl == nil || !decl.Connections {
		return nil
	}
	var err error
	if inv.runner.connections, err = connectionsOf(ctx); err != nil {
		return fmt.Errorf("plugin %s: %w", inv.man.Name, err)
	}
	return nil
}

// input is the data that goes into a sink or a transform.
func (inv *invocation) input(ctx extensions.ExecutionContext) (*common.DataSet, error) {
	input, _ := ctx.InputData.(*common.DataSet)
	if input == nil {
		return nil, fmt.Errorf("plugin %s: %s node %q requires input data", inv.man.Name, inv.kind, ctx.NodeType)
	}
	return input, nil
}

// Execute runs a pipeline node through its plugin. The plugin's
// declared Kind determines whether it's a source (read records),
// a sink (write records), a transform (read + write) or an action (run,
// with what it has for input).
func (m *Manager) Execute(ctx extensions.ExecutionContext) (*extensions.ExecutionResult, error) {
	inv, err := m.invocation(ctx)
	if err != nil {
		return nil, err
	}
	if err := inv.connect(ctx); err != nil {
		return nil, err
	}
	switch inv.kind {
	case KindSource:
		cur := m.cursor(ctx, inv.stream, inv.log)
		res, err := inv.runner.Read(inv.ctx, inv.cfg, inv.stream, cur.load())
		if err != nil {
			return &extensions.ExecutionResult{Logs: inv.logs}, err
		}
		cur.stage(inv.man.Name, res.State)
		return inv.result(res), nil

	case KindSink:
		input, err := inv.input(ctx)
		if err != nil {
			return nil, err
		}
		if err := inv.runner.Write(inv.ctx, inv.cfg, inv.stream, input); err != nil {
			return &extensions.ExecutionResult{Logs: inv.logs}, err
		}
		return &extensions.ExecutionResult{
			OutputData: input, // pass-through so downstream nodes (rare for sinks) still see the data
			RowCount:   len(input.Rows),
			DurationMs: time.Since(inv.start).Milliseconds(),
			Logs:       inv.logs,
		}, nil

	case KindTransform:
		input, err := inv.input(ctx)
		if err != nil {
			return nil, err
		}
		res, err := inv.runner.Transform(inv.ctx, inv.cfg, input)
		if err != nil {
			return &extensions.ExecutionResult{Logs: inv.logs}, err
		}
		return inv.result(res), nil

	case KindAction:
		input, _ := ctx.InputData.(*common.DataSet)
		res, err := inv.runner.Action(inv.ctx, inv.runParams(ctx), input)
		if err != nil {
			return &extensions.ExecutionResult{Logs: inv.logs}, err
		}
		if res.Wait != nil {
			return &extensions.ExecutionResult{Logs: inv.logs, Wait: res.Wait}, nil
		}
		return inv.result(res), nil

	default:
		return nil, fmt.Errorf("plugin %s: unknown node kind %q", inv.man.Name, inv.kind)
	}
}

// runParams is the first line that an action gets.
func (inv *invocation) runParams(ctx extensions.ExecutionContext) RunParams {
	params := RunParams{
		Config: inv.cfg, Connections: inv.runner.connections,
		Run: RunInfo{
			ID: ctx.RunID, PipelineID: ctx.PipelineID, NodeID: ctx.NodeID,
			Attempt: ctx.Attempt, IdempotencyKey: ctx.IdempotencyKey, CanWait: ctx.CanWait,
		},
	}
	if w := ctx.Waited; w != nil {
		params.Waited = &WaitedInfo{State: w.State, Since: w.Since}
	}
	return params
}

// StopWaiting implements extensions.WaitStopper.
func (m *Manager) StopWaiting(ctx extensions.ExecutionContext, reason extensions.StopReason) error {
	inv, err := m.invocation(ctx)
	if err != nil {
		return err
	}
	if err := inv.connect(ctx); err != nil {
		return err
	}
	params := inv.runParams(ctx)
	params.Reason = string(reason)
	return inv.runner.Stop(inv.ctx, params)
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
		return []string{models.CapabilityCompute}, true
	case KindAction:
		return []string{models.CapabilityCompute, models.CapabilityAction}, true
	default:
		return nil, false
	}
}

// ─── helpers ──────────────────────────────────────────────────────

// kindOfNodeType looks up a manifest's declared kind for the given
// node type. Returns "" if the type isn't in the manifest.
func kindOfNodeType(m *Manifest, nodeType string) NodeKind {
	if decl := m.nodeType(nodeType); decl != nil {
		return decl.Kind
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

// recordsToDataSet converts a flat record list into a common.DataSet with
// the given columns. A key that is not one of them, from a Launch that does not
// fill in RunResult.Columns, comes after them, by name.
func recordsToDataSet(records []map[string]any, columns []string) *common.DataSet {
	ds := &common.DataSet{Columns: columns}
	if len(records) == 0 {
		return ds
	}
	known := make(map[string]bool, len(columns))
	for _, col := range columns {
		known[col] = true
	}
	ds.Rows = make([]common.DataRow, 0, len(records))
	for _, rec := range records {
		for col := range rec {
			if !known[col] {
				known[col] = true
				ds.Columns = append(ds.Columns, col)
			}
		}
		ds.Rows = append(ds.Rows, rec)
	}
	slices.Sort(ds.Columns[len(columns):])
	return ds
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
