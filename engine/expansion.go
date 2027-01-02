// Dynamic node expansion (Tnsor-Labs/brokoli#31) — execution support for
// brokoli-sdk's `.expand()` (`_TaskWrapper.expand()`, brokoli/pipeline.py).
//
// ── The architectural tension, and how it's resolved here ──────────────
//
// engine/runner.go's Execute schedules the pipeline as a STATIC DAG: Kahn's-
// algorithm over pipe.Edges, where every node produces
// exactly one *common.DataSet consumed by its statically-known downstream
// edges. `.expand()`'s fan-out count is only known at RUNTIME (it depends on
// the size of an upstream collection) — a real mismatch with that model, not
// a detail to paper over.
//
// Tracing brokoli-sdk confirms the exact compiled shape (see
// _TaskWrapper.expand() and CollectionRef.collect(), brokoli/pipeline.py):
// `.expand()` does NOT introduce a new node type or N static nodes. It
// compiles onto the existing `code` node type, adding a single `expansion`
// config block: {"over": {param: upstream_node_id, ...}, "key": {...}?}.
// `.collect(mode="union")` on the resulting CollectionRef calls the same
// `_build_union_node` helper the module-level `union()` function uses, with
// refs=[the CollectionRef] — i.e. exactly ONE static edge from the expand
// node into an explicit `union` node. There is no way for the SDK to emit N
// edges for a fan-out whose count it doesn't know at authoring time.
//
// Given that, "expand node produces N dynamic outputs, then a downstream
// union node combines them" does not fit: engine/union.go's UnionDatasets
// requires >=2 non-nil inputs and errors otherwise, but the graph only ever
// has one static edge into that union node here.
//
// The resolution implemented below: the expansion node does its own
// per-item fan-out AND its own internal combination as part of executing
// that single static node, producing one *common.DataSet as its output —
// matching every other node's one-output-per-node contract. Concretely,
// runCodeExpansion:
//  1. resolves the upstream collection(s) named in expansion.over (each
//     item = one row of the upstream dataset — there is no separate
//     "collection" type in the engine; ordinary edge-resolved
//     *common.DataSet rows ARE the items),
//  2. executes the task script once per item (fanOut and runMappedItem), in
//     the code node's subprocess bridge (ExecuteCodeNodeContext,
//     engine/codenode.go) or on a remote worker,
//  3. combines the per-item results into that one output dataset via
//     combineExpansionResults, which reuses UnionDatasets (#34) once
//     there are 2+ per-item results.
//
// A downstream explicit `union`/`.collect(mode="union")` node, if present,
// then receives this one already-combined dataset as its single input —
// which would otherwise trip UnionDatasets's >=2-input check, since it's
// the union node's ONLY input. Decision: option (a) from the issue — the
// union node's single-input case becomes a documented no-op pass-through
// ("identity union") exactly when validation has established it's fed by a
// single dynamic-expansion node (see validateEdgeSemantics's union case and
// runUnion) — a legitimate scenario this issue
// introduces, not a validation gap. Option (b) (not compiling a node at
// all) was checked against the SDK trace above and ruled out: `.collect()`
// always compiles a real `union` node, even for a single-ref collection.
package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// defaultMaxExpansionInstances bounds how many per-item instances a single
// expansion node may fan out into, per the issue's requirement that an
// unbounded upstream collection can't silently create an unmanageable
// number of instances. 1000 is a sane default for an in-process, sequential
// first version (a genuinely large collection is better served by the
// distributed/parallel physical planner the issue explicitly scopes out).
// Overridable per-node via expansion.max_instances.
const defaultMaxExpansionInstances = 1000

// maxConcurrentRemoteExpansionDispatch bounds how many of one expansion
// node's instances runCodeExpansion dispatches to remote workers at once.
// Not unbounded: defaultMaxExpansionInstances allows up to 1000 items, and
// firing 1000 simultaneous JobQueue enqueues plus ClaimAttempt calls at
// once would hammer the store and the queue for no real benefit once the
// worker fleet is saturated. Not maxParallel's much smaller 4, either:
// that bound exists for concurrent *nodes* sharing one pod's CPU within a
// single RunPipeline call — remote instances execute on other pods
// entirely, so the limiting resource is worker fleet size and queue
// throughput, not this pod's own cores. A package variable, not a
// literal, so a test can shrink it without needing hundreds of fake
// workers to prove the bound is actually respected.
var maxConcurrentRemoteExpansionDispatch = 16

// funcRef mirrors brokoli-sdk's _func_ref(fn) output — a name/description
// reference, NOT executable code (see brokoli/pipeline.py's _func_ref doc
// comment). Used for expansion.key.
type funcRef struct {
	Name string
	Doc  string
}

// defaultMapMaxParallel is how many items of a node's `map` block run at
// once when the block does not say. Local items share this pod's CPU and
// code worker pool, the same resources maxParallel (4) bounds for whole
// nodes; remote items are bounded by maxConcurrentRemoteExpansionDispatch
// instead.
const defaultMapMaxParallel = 4

// maxKeyLength bounds an instance key taken from an item's key column. The
// key is stored with every instance record and travels in work orders; a
// column holding whole documents is a mistake to report, not to store.
const maxKeyLength = 256

// On-item-failure policies of a `map` block (ADR-050).
const (
	// onItemFailureFail stops starting new items at the first failure,
	// waits for those in flight, and fails the node.
	onItemFailureFail = "fail"
	// onItemFailureContinue runs every item, then fails the node naming
	// the items that failed.
	onItemFailureContinue = "continue"
	// onItemFailureSkip runs every item and leaves the failed ones out of
	// the output. The node fails only when no item succeeded.
	onItemFailureSkip = "skip"
)

// expansionConfig is the parsed form of a code node's fan-out: either the
// `expansion` block brokoli-sdk's _TaskWrapper.expand() compiles,
//
//	{"over": {param: upstream_node_id, ...}, "key": {"name": ..., "doc": ...}?, "max_instances": N?}
//
// or the `map` block ADR-050 introduces,
//
//	{"over": upstream_node_id | {param: upstream_node_id, ...},
//	 "key": column?, "max_items": N?, "max_parallel": N?,
//	 "on_item_failure": "fail" | "continue" | "skip"?}
//
// Both run through runCodeExpansion. The `expansion` form keeps its
// original behaviour (index keys, sequential local execution, fail on the
// first failed item) so pipelines compiled before `map` existed run as
// they did.
type expansionConfig struct {
	// Over maps a task parameter name to the upstream node ID whose output
	// rows are the items to fan out over, e.g. {"file": "files_node_id"}.
	Over map[string]string
	// Key is expand()'s optional key= callable, serialized as a name/doc
	// reference only (see funcRef) — not executable. Nil when absent.
	Key *funcRef
	// MaxInstances bounds the fan-out: the block's max_items or
	// max_instances, or the server default (mapLimits.DefaultItems).
	MaxInstances int
	// maxInstancesDeclared reports MaxInstances came from the block, not
	// from the server default.
	maxInstancesDeclared bool
	// KeyColumn names the item column whose value is the instance key
	// (map's "key"). Empty means index keys (idx:N).
	KeyColumn string
	// GroupBy names the columns whose values split a sink's input into
	// items (map's "group_by"), and which are then the instance key.
	GroupBy []string
	// MaxParallel is the declared number of items to run at once, or 0
	// when the config does not say (see parallelism).
	MaxParallel int
	// OnItemFailure is one of the onItemFailure* policies.
	OnItemFailure string
	// fromMap reports the config came from a `map` block, which runs
	// local items in parallel by default; `expansion` stays sequential.
	fromMap bool
	// limits are the server's mapping limits when the block was parsed.
	limits mapLimits
}

// parallelism is how many items run at once on this runner.
// Remote items are also bounded by mapLimits.MaxRemoteParallel, which
// lowers a higher max_parallel instead of refusing it: it protects the job
// queue, and the same pipeline may run locally elsewhere.
func (c *expansionConfig) parallelism(remote bool) int {
	limits := c.limits
	if limits.MaxRemoteParallel == 0 {
		limits = currentMapLimits()
	}
	if c.MaxParallel > 0 {
		if remote && c.MaxParallel > limits.MaxRemoteParallel {
			return limits.MaxRemoteParallel
		}
		return c.MaxParallel
	}
	switch {
	case remote:
		return limits.MaxRemoteParallel
	case c.fromMap:
		return limits.DefaultParallel
	default:
		return 1
	}
}

// nodeHasExpansion reports whether n is a `code` node carrying an
// `expansion` config block — the engine's sole signal for routing to
// runCodeExpansion instead of the ordinary runCode (see runNodeLogic's
// NodeTypeCode case). Deliberately keys off Config directly rather than
// Node.Capabilities' "dynamic-expansion" tag: Config is authoritative and
// present regardless of whether a given SDK/client version also sets
// capabilities (see models.CapabilityDynamicExpansion's doc comment).
func nodeHasExpansion(n models.Node) bool {
	if n.Type != models.NodeTypeCode {
		return false
	}
	_, hasExpansion := n.Config["expansion"]
	_, hasMap := n.Config["map"]
	return hasExpansion || hasMap
}

// mapUnsupportedError refuses a `map` block on a node type that cannot fan
// out yet, or returns nil. Without it the block would be ignored and the
// node would run once over its whole input, which looks like success.
func mapUnsupportedError(n models.Node) error {
	// A group carries a map block too, but it is a distinct construct
	// (ADR-050 phase 2) advertised by the "mapped-groups" feature, not a
	// node type you attach `map` to -- so it is allowed here but kept out
	// of mappableTypes and of /api/capabilities' map_node_types.
	if _, ok := n.Config["map"]; !ok || mappableTypes[n.Type] || n.Type == models.NodeTypeGroup {
		return nil
	}
	return fmt.Errorf("node %s (%s): 'map' is not supported on %s nodes in this version; %s nodes can map", n.Name, n.ID, n.Type, strings.Join(MappableNodeTypes(), ", "))
}

// mappableTypes are the node types a `map` block can fan out.
var mappableTypes = map[models.NodeType]bool{
	models.NodeTypeCode:      true,
	models.NodeTypeSourceDB:  true,
	models.NodeTypeSourceAPI: true,
	models.NodeTypeTask:      true,
	models.NodeTypeSinkFile:  true,
	models.NodeTypeSinkDB:    true,
	models.NodeTypeSinkAPI:   true,
}

// MappableNodeTypes lists the node types a `map` block can fan out, sorted.
// /api/capabilities reports it, so an SDK can refuse to deploy a `map` on
// a type this server would refuse, rather than find out at save.
func MappableNodeTypes() []string {
	out := make([]string, 0, len(mappableTypes))
	for t := range mappableTypes {
		out = append(out, string(t))
	}
	sort.Strings(out)
	return out
}

// mapOverEdge reports whether an edge from `from` feeds n's `map` block:
// the one kind of incoming edge a source node can have.
func mapOverEdge(n models.Node, from string) bool {
	if !nodeIsMapped(n) {
		return false
	}
	cfg, err := parseMapConfig(n)
	if err != nil {
		return false
	}
	for _, id := range cfg.Over {
		if id == from {
			return true
		}
	}
	return false
}

// parseExpansionConfig parses and structurally validates node.Config's
// `expansion` block. Returns an error naming the node if malformed — both
// runCodeExpansion (execution time) and validate.go's validateNodeConfig/
// validateNodeConfigDetailed (deploy time) call this directly for the
// actual shape rules, so the two stay in sync by construction rather than
// by convention.
func parseExpansionConfig(node models.Node) (*expansionConfig, error) {
	if _, hasMap := node.Config["map"]; hasMap {
		if _, hasExpansion := node.Config["expansion"]; hasExpansion {
			return nil, fmt.Errorf("node %s (%s): 'map' and 'expansion' cannot both be set; 'map' replaces 'expansion'", node.Name, node.ID)
		}
		return parseMapConfig(node)
	}
	raw, ok := node.Config["expansion"]
	if !ok {
		return nil, fmt.Errorf("node %s (%s) has no 'expansion' config", node.Name, node.ID)
	}
	expMap, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("node %s (%s): 'expansion' must be an object", node.Name, node.ID)
	}

	overRaw, ok := expMap["over"]
	if !ok {
		return nil, fmt.Errorf("node %s (%s): 'expansion.over' is required", node.Name, node.ID)
	}
	overMap, ok := overRaw.(map[string]any)
	if !ok || len(overMap) == 0 {
		return nil, fmt.Errorf("node %s (%s): 'expansion.over' must be a non-empty object mapping parameter name(s) to upstream node id(s)", node.Name, node.ID)
	}
	over := make(map[string]string, len(overMap))
	for param, v := range overMap {
		s, ok := v.(string)
		if !ok || s == "" {
			return nil, fmt.Errorf("node %s (%s): 'expansion.over[%q]' must be a non-empty upstream node id string", node.Name, node.ID, param)
		}
		over[param] = s
	}

	limits := currentMapLimits()
	cfg := &expansionConfig{Over: over, MaxInstances: limits.DefaultItems, limits: limits}

	if keyRaw, ok := expMap["key"]; ok {
		keyMap, ok := keyRaw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("node %s (%s): 'expansion.key' must be an object (a name/doc reference — see brokoli-sdk's _func_ref)", node.Name, node.ID)
		}
		name, _ := keyMap["name"].(string)
		doc, _ := keyMap["doc"].(string)
		cfg.Key = &funcRef{Name: name, Doc: doc}
	}

	if miRaw, ok := expMap["max_instances"]; ok {
		mi, ok := miRaw.(float64)
		if !ok || mi <= 0 {
			return nil, fmt.Errorf("node %s (%s): 'expansion.max_instances' must be a positive number", node.Name, node.ID)
		}
		cfg.MaxInstances = int(mi)
		cfg.maxInstancesDeclared = true
		if err := limits.itemCeilingError("expansion.max_instances", cfg.MaxInstances); err != nil {
			return nil, fmt.Errorf("node %s (%s): %w", node.Name, node.ID, err)
		}
	}

	cfg.OnItemFailure = onItemFailureFail
	return cfg, nil
}

// parseMapConfig parses a node's `map` block (ADR-050).
func parseMapConfig(node models.Node) (*expansionConfig, error) {
	cfg, err := readMapBlock(node)
	if err != nil {
		return nil, fmt.Errorf("node %s (%s): %w", node.Name, node.ID, err)
	}
	return cfg, nil
}

// readMapBlock is parseMapConfig, with errors that do not name the node.
func readMapBlock(node models.Node) (*expansionConfig, error) {
	block, ok := node.Config["map"].(map[string]any)
	if !ok {
		return nil, errors.New("'map' must be an object")
	}
	for k := range block {
		switch k {
		case "over", "key", "group_by", "max_items", "max_parallel", "on_item_failure":
		default:
			return nil, fmt.Errorf("'map.%s' is not a map setting; the settings are over, key, group_by, max_items, max_parallel and on_item_failure", k)
		}
	}
	limits := currentMapLimits()
	cfg := &expansionConfig{MaxInstances: limits.DefaultItems, OnItemFailure: onItemFailureFail, fromMap: true, limits: limits}
	var err error
	if cfg.Over, err = mapOver(block["over"]); err != nil {
		return nil, err
	}
	if raw, ok := block["key"]; ok {
		key, ok := raw.(string)
		if !ok || strings.TrimSpace(key) == "" {
			return nil, errors.New("'map.key' must be the name of an item column")
		}
		cfg.KeyColumn = key
	}
	if raw, ok := block["group_by"]; ok {
		if !mappableSinks[node.Type] {
			return nil, fmt.Errorf("'map.group_by' is for sinks; a %s node maps over rows", node.Type)
		}
		if cfg.KeyColumn != "" {
			return nil, errors.New("'map.key' and 'map.group_by' cannot both be set: the group_by values are the key")
		}
		if cfg.GroupBy, err = mapGroupBy(raw); err != nil {
			return nil, err
		}
	}
	if err := cfg.setMapLimits(block); err != nil {
		return nil, err
	}
	if raw, ok := block["on_item_failure"]; ok {
		switch policy, _ := raw.(string); policy {
		case onItemFailureFail, onItemFailureContinue, onItemFailureSkip:
			cfg.OnItemFailure = policy
		default:
			return nil, errors.New("'map.on_item_failure' must be fail, continue or skip")
		}
	}
	return cfg, nil
}

// mapOver reads which upstream node each parameter takes its item from. One
// node alone is the parameter "item".
func mapOver(raw any) (map[string]string, error) {
	switch over := raw.(type) {
	case string:
		if over != "" {
			return map[string]string{"item": over}, nil
		}
	case map[string]any:
		out := make(map[string]string, len(over))
		for param, v := range over {
			id, ok := v.(string)
			if !ok || id == "" {
				return nil, fmt.Errorf("'map.over[%q]' must be an upstream node id", param)
			}
			out[param] = id
		}
		if len(out) > 0 {
			return out, nil
		}
	default:
		return nil, errors.New("'map.over' is required: an upstream node id, or an object of parameter name to upstream node id")
	}
	return nil, errors.New("'map.over' must name an upstream node")
}

// mapGroupBy reads the columns whose values make one item: a name, or a list
// of them.
func mapGroupBy(raw any) ([]string, error) {
	if column, ok := raw.(string); ok {
		raw = []any{column}
	}
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return nil, errors.New("'map.group_by' must be a column name or a list of them")
	}
	columns := make([]string, 0, len(list))
	for _, c := range list {
		column, _ := c.(string)
		if strings.TrimSpace(column) == "" || slices.Contains(columns, column) {
			return nil, errors.New("'map.group_by' must be a column name or a list of them, each once")
		}
		columns = append(columns, column)
	}
	return columns, nil
}

// setMapLimits reads max_items and max_parallel, which may not pass what the
// server allows.
func (cfg *expansionConfig) setMapLimits(block map[string]any) error {
	maxItems, err := positiveMapSetting(block, "max_items")
	if err != nil {
		return err
	}
	if maxItems > 0 {
		if err := cfg.limits.itemCeilingError("map.max_items", maxItems); err != nil {
			return err
		}
		cfg.MaxInstances, cfg.maxInstancesDeclared = maxItems, true
	}
	if cfg.MaxParallel, err = positiveMapSetting(block, "max_parallel"); err != nil {
		return err
	}
	return cfg.limits.parallelCeilingError(cfg.MaxParallel)
}

// positiveMapSetting is a number of the map block, 0 when it is not set.
func positiveMapSetting(block map[string]any, name string) (int, error) {
	raw, ok := block[name]
	if !ok {
		return 0, nil
	}
	n, ok := raw.(float64)
	if !ok || n < 1 || n != float64(int(n)) {
		return 0, fmt.Errorf("'map.%s' must be a whole number of at least 1", name)
	}
	return int(n), nil
}

// instanceKeys returns each item's instance key: the item's key column when
// the config names one, otherwise its index (deriveInstanceKey). A key
// column must hold a value in every item, distinct across items, so two
// items can never share an identity that resume and retries rely on.
func instanceKeys(node models.Node, cfg *expansionConfig, items []common.DataRow) ([]string, error) {
	keys := make([]string, len(items))
	if len(cfg.GroupBy) > 0 {
		for i, item := range items {
			key, err := partitionKey(cfg.GroupBy, item)
			if err != nil {
				return nil, fmt.Errorf("node %s (%s): item %d %w", node.Name, node.ID, i+1, err)
			}
			if len(key) > maxKeyLength {
				return nil, fmt.Errorf("node %s (%s): item %d's key is %d characters, over the %d a key may have (map.group_by)", node.Name, node.ID, i+1, len(key), maxKeyLength)
			}
			keys[i] = "key:" + key
		}
		return keys, nil
	}
	if cfg.KeyColumn == "" {
		for i := range items {
			keys[i] = deriveInstanceKey(i)
		}
		return keys, nil
	}
	seen := make(map[string]int, len(items))
	for i, item := range items {
		raw, ok := item[cfg.KeyColumn]
		if !ok || raw == nil {
			return nil, fmt.Errorf("node %s (%s): item %d has no value in key column %q (map.key)", node.Name, node.ID, i+1, cfg.KeyColumn)
		}
		value := fmt.Sprint(raw)
		if len(value) > maxKeyLength {
			return nil, fmt.Errorf("node %s (%s): item %d's key in column %q is %d characters, over the %d a key may have (map.key)", node.Name, node.ID, i+1, cfg.KeyColumn, len(value), maxKeyLength)
		}
		if first, dup := seen[value]; dup {
			return nil, fmt.Errorf("node %s (%s): items %d and %d have the same key %q in column %q; map.key must be unique per item", node.Name, node.ID, first+1, i+1, value, cfg.KeyColumn)
		}
		seen[value] = i
		keys[i] = "key:" + value
	}
	return keys, nil
}

// deriveInstanceKey computes this item's stable per-item instance identity.
//
// expansion.key, when present, is a name/doc REFERENCE to the SDK-side
// key= callable (brokoli-sdk's _func_ref) — not executable code, the same
// gap #34 encountered for DatasetRef.map()/.filter()'s function references
// (see engine/partition_transform.go). There is no serialized script to run
// server-side, so it cannot be executed here. This is a documented
// limitation, not a silent one: callers log a warning when key is present
// (see runCodeExpansion) and fall back to this deterministic index-based
// scheme, which is stable across retries/re-runs as long as the upstream
// collection's row order doesn't change between runs — the same assumption
// an index-based key implicitly makes anywhere ordering substitutes for
// identity.
func deriveInstanceKey(index int) string {
	return fmt.Sprintf("idx:%d", index)
}

// expansionItemSource is one named collection contributing items to an
// expansion (one entry per expansion.over[param]).
type expansionItemSource struct {
	param  string
	nodeID string
	ds     *common.DataSet
}

// resolveExpansionItems resolves expansion.over against edgeInputsByFrom
// (this node's upstream outputs, keyed by upstream node ID — see
// Runner.executeNode) and builds the per-item input rows.
//
// Per the issue's framing, there is no separate "collection" type in the
// engine: the resolved upstream node's output IS the collection, and each
// of its ROWS is one item to fan out over (mirrors CollectionRef's doc
// comment — "one entry per file/page/record"). When expansion.over names
// more than one collection (multiple task parameters), items are zipped by
// index and each instance's input row is the union of that index's row
// across all named collections — all named collections must have equal
// row counts, or this errors naming the mismatched pair.
func resolveExpansionItems(node models.Node, cfg *expansionConfig, edgeInputsByFrom map[string]*common.DataSet) ([]common.DataRow, error) {
	params := make([]string, 0, len(cfg.Over))
	for p := range cfg.Over {
		params = append(params, p)
	}
	sort.Strings(params) // deterministic column/merge order

	sources := make([]expansionItemSource, 0, len(params))
	for _, p := range params {
		nodeID := cfg.Over[p]
		ds, ok := edgeInputsByFrom[nodeID]
		if !ok || ds == nil {
			return nil, fmt.Errorf("node %s (%s): expansion.over[%q] references upstream node %q but no input data was found for it (missing edge, or the upstream node produced no output)", node.Name, node.ID, p, nodeID)
		}
		sources = append(sources, expansionItemSource{param: p, nodeID: nodeID, ds: ds})
	}

	n := len(sources[0].ds.Rows)
	for _, s := range sources[1:] {
		if len(s.ds.Rows) != n {
			return nil, fmt.Errorf("node %s (%s): expansion.over collections have mismatched item counts: %q (%s) has %d, %q (%s) has %d — expand() requires every named collection to have the same number of items",
				node.Name, node.ID, sources[0].param, sources[0].nodeID, n, s.param, s.nodeID, len(s.ds.Rows))
		}
	}

	items := make([]common.DataRow, n)
	for i := range n {
		row := make(common.DataRow)
		for _, s := range sources {
			maps.Copy(row, s.ds.Rows[i])
		}
		items[i] = row
	}

	return items, nil
}

// combineExpansionResults folds each item's script output into this node's
// single output dataset. See this file's top-of-file doc comment for why
// this happens INSIDE the expansion node rather than in a downstream union
// node fed by N dynamic edges.
//
// 0 results (an empty upstream collection — a legitimate, non-error case)
// yields an empty dataset. Exactly 1 result is returned as-is: UnionDatasets
// requires >=2 non-nil inputs, and one item's output needs no combining
// anyway. 2+ results are combined via UnionDatasets (#34), inheriting its
// column-union/schema-mismatch behavior for consistency with every other
// multi-input combination in the engine.
func combineExpansionResults(results []*common.DataSet) (*common.DataSet, error) {
	switch len(results) {
	case 0:
		return &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}, nil
	case 1:
		return results[0], nil
	default:
		return UnionDatasets(results)
	}
}

// runCodeExpansion runs a `code` node with a `map` or an `expansion` block (#31)
// once per item: here, or on workers if the run has a queue for them (ADR-017).
//
// A local item runs under ctx, the context of the attempt, so an attempt that
// is cancelled or timed out stops its scripts. The wait for a worker is under
// the context of the run: to stop that wait would not stop the work, and a
// retry would then send the same item again beside it.
func (r *Runner) runCodeExpansion(ctx context.Context, node models.Node, edgeInputsByFrom map[string]*common.DataSet, nodeAttempt int) (*common.DataSet, error) {
	cfg, err := parseExpansionConfig(node)
	if err != nil {
		return nil, err
	}

	rows, err := resolveExpansionItems(node, cfg, edgeInputsByFrom)
	if err != nil {
		return nil, err
	}

	if cfg.Key != nil {
		r.log(node.ID, models.LogLevelWarning,
			"expansion.key (%q) is a name/description reference, not executable code (brokoli-sdk records it via _func_ref, never serializes it as runnable code) — this backend version cannot execute it, so instance identity falls back to a deterministic collection-index scheme (idx:N) instead",
			cfg.Key.Name)
	}

	// A code node's source is a script or a task bundle (ADR-031).
	script, _ := node.Config["script"].(string)
	var bundle *codeBundleSpec
	if script == "" {
		if bundle, err = r.mappedNodeBundle(node); err != nil {
			return nil, fmt.Errorf("node %s (%s): %w", node.Name, node.ID, err)
		}
		defer os.RemoveAll(bundle.dir)
	}
	timeoutSec := configTimeout(node, 30)

	// The script has no use for its own text, nor for what only the engine
	// acts on.
	config := maps.Clone(node.Config)
	for _, k := range []string{"script", "expansion", "map", "task_bundle"} {
		delete(config, k)
	}
	var runParams map[string]string
	if r.varCtx != nil {
		runParams = r.varCtx.Params
	}

	budget := &logBudget{remaining: maxOutputLogLines} // of all the items
	defer r.logDroppedLines(node.ID, budget)
	runLocally := func(ctx context.Context, input *common.DataSet) (*common.DataSet, string, error) {
		return ExecuteCodeNodeContext(ctx, script, input, config, runParams, r.parameters, timeoutSec)
	}
	remote := r.sendsItems()
	if bundle != nil {
		// Bundle items are never dispatched as remote instance jobs: a remote
		// worker that predates this would take the job and refuse a bundle work
		// order, and no capability keeps such jobs off it. They still run up to
		// the node's parallelism.
		remote = false
		runLocally = func(ctx context.Context, input *common.DataSet) (*common.DataSet, string, error) {
			return ExecuteTaskBundleNodeProgress(ctx, *bundle, input, config, runParams, r.parameters, timeoutSec, nil)
		}
	}

	return r.fanOut(ctx, node, cfg, rows, nodeAttempt, remote, func(ctx context.Context, item mappedItem) (*common.DataSet, error) {
		row, logAs := rows[item.index], fmt.Sprintf("python[instance %d]", item.index)
		return r.runMappedItem(ctx, item, timeoutSec, func(ctx context.Context, fencing int64) (*common.DataSet, error) {
			if item.remote {
				return r.dispatchInstanceWorkOrderRemotely(node.ID, item.attempt, item.key, fencing, &extensions.InstanceWorkOrder{
					NodeType: string(node.Type), Script: script, Config: config,
					ItemColumns: columnsOf(row), ItemRow: common.WireRow(row),
					RunParams: runParams, TypedParams: r.parameters, TimeoutSeconds: timeoutSec, LogAs: logAs,
				}, timeoutSec, nil)
			}
			out, _, err := runLocally(r.withScriptLog(ctx, node.ID, logAs, budget), rowDataset(row))
			return out, err
		})
	})
}

// mappedNodeBundle unpacks the task bundle of a mapped code node that has no
// script. The caller removes its directory.
func (r *Runner) mappedNodeBundle(node models.Node) (*codeBundleSpec, error) {
	digest, ok, err := taskBundleReference(node.Config)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("a mapped code node needs 'script' or 'task_bundle' in config")
	}
	return r.materializeTaskBundle(digest)
}

// chargeInstanceBudget adds count newly discovered instances to the run's
// running total and fails if that reaches past the run-wide budget (ADR-050
// phase 2c). The budget is the pipeline's declared max_instances, or the
// server default when it declares none. Nested mapping multiplies instances,
// so this one counter across every node and level is what bounds the blow-up
// -- it fails the run with the count reached, never truncates a collection.
func (r *Runner) chargeInstanceBudget(node models.Node, cfg *expansionConfig, count int) error {
	budget := cfg.limits.DefaultRunInstances
	declared := r.pipe != nil && r.pipe.MaxInstances > 0
	if declared {
		budget = r.pipe.MaxInstances
	}
	if budget <= 0 {
		return nil
	}
	used := int(r.instancesUsed.Add(int64(count)))
	if used <= budget {
		return nil
	}
	source := fmt.Sprintf("(this server's default; declare the pipeline's max_instances to raise it, up to %d — %s)", cfg.limits.MaxRunInstances, envMapMaxRunInstances)
	if declared {
		source = "(the pipeline's max_instances)"
	}
	return fmt.Errorf("node %s (%s): the run's instance budget is exhausted — discovering %d more instance(s) reaches %d, over the budget of %d %s; nested mapping multiplies instances, so raise max_instances or narrow the mapped collections — failing the run rather than truncating",
		node.Name, node.ID, count, used, budget, source)
}

// itemLimitError refuses a collection with more items than the node may
// fan out into, naming the count, the limit and where the limit came from.
func itemLimitError(node models.Node, cfg *expansionConfig, count int) error {
	setting := "expansion.max_instances"
	if cfg.fromMap {
		setting = "map.max_items"
	}
	source := fmt.Sprintf("(%s)", setting)
	if !cfg.maxInstancesDeclared {
		source = fmt.Sprintf("(this server's default, %s; set %s to raise it, up to %d)", envMapDefaultMaxItems, setting, cfg.limits.MaxItems)
	}
	return fmt.Errorf("node %s (%s): expansion would create %d instances, exceeding the configured limit of %d %s — refusing to fan out rather than silently truncating the collection", node.Name, node.ID, count, cfg.MaxInstances, source)
}

// reusedExpansionInstance returns a prior attempt's cached successful
// output for (nodeID, instanceKey) within this Runner's lifetime, if any —
// see Runner.expansionResults.
func (r *Runner) reusedExpansionInstance(nodeID, instanceKey string) (*common.DataSet, bool) {
	r.expansionResultsMu.RLock()
	defer r.expansionResultsMu.RUnlock()
	byKey, ok := r.expansionResults[nodeID]
	if !ok {
		return nil, false
	}
	ds, ok := byKey[instanceKey]
	return ds, ok
}

// rememberExpansionInstance caches a successful item's output so a later
// retry of the same node (same Runner, same run) can skip re-executing it.
func (r *Runner) rememberExpansionInstance(nodeID, instanceKey string, ds *common.DataSet) {
	r.expansionResultsMu.Lock()
	defer r.expansionResultsMu.Unlock()
	if r.expansionResults == nil {
		r.expansionResults = make(map[string]map[string]*common.DataSet)
	}
	byKey, ok := r.expansionResults[nodeID]
	if !ok {
		byKey = make(map[string]*common.DataSet)
		r.expansionResults[nodeID] = byKey
	}
	byKey[instanceKey] = ds
}
