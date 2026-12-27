package engine

// Mapping a group of nodes over a collection (ADR-050 phase 2, #968).
//
// A `group` node is a named subgraph -- its own Nodes and Edges -- with one
// input port and one output port. With a `map` block (the same block every
// mappable node carries, in Config["map"]) it runs its subgraph once per
// item of the collection on its single incoming edge: each item, a dataset
// of exactly that one row, is fed to the subgraph's entry node, the subgraph
// runs to its single terminal node, and that terminal's output is the item's
// result. `collect` names how the per-item results become the group's one
// output: "union" concatenates them into one dataset, "none" discards them
// (a group run for its sinks' side effects, yielding an empty dataset).
//
// A `condition` node inside the group routes each item separately (#968
// phase 2b): the subgraph runs with the same IR 2.1 skip semantics as the
// top-level graph -- a conditional inner edge is active only when its label
// matches the condition's decision, a node runs when every incoming edge
// has resolved and at least one is active, and a node whose inputs all
// resolve inactive is skipped and resolves its own outgoing edges inactive
// in turn. So a condition can filter an item out (its branch reaches the
// terminal, the other is skipped, the terminal is skipped, the item yields
// nothing to the union) or pick between branches that reconverge at the one
// terminal.
//
// A group inside a group nests the mapping (#968 phase 2c): the inner group
// maps over a sub-collection derived from each outer item, and the run's
// one instance budget (pipeline `max_instances`) bounds the N*M blow-up,
// charged as items are discovered at every level. `collect` has a third
// mode, `"list"`: each item's output is kept as one row -- {"key", "rows",
// "columns"} -- so the group's output is a collection a later group can map
// over again, each of whose rows carries one item's full output under
// `rows`. `union` concatenates, `none` discards.
//
// Still refused rather than mis-run: an inner leaf node (not a group) that
// carries its own `map` block -- a "group of one" map is a later slice; for
// now only an inner group maps. Per-item durability is recorded at the
// group-item granularity (one models.ExpansionInstance per item), not per
// inner node -- the finer physical plan is ADR-015 follow-up work.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// mappedGroupErrors checks a group node's shape, both when the pipeline is
// saved and again when the node runs (a pipeline stored before the check, or
// reaching a worker by another route, must not run a malformed group). It
// returns human-readable messages; an empty slice means the group is sound.
func mappedGroupErrors(n models.Node) []string {
	if n.Type != models.NodeTypeGroup {
		return nil
	}
	var errs []string

	// A group in this version is always mapped: the map block is what makes
	// it run once per item. parseMapConfig also enforces the shared map
	// limits (max_items, max_parallel, on_item_failure).
	if _, ok := n.Config["map"]; !ok {
		errs = append(errs, fmt.Sprintf("Node %q: a group needs a 'map' block; a group that does not map is not supported in this version", n.Name))
	} else if _, err := parseMapConfig(n); err != nil {
		errs = append(errs, err.Error())
	}

	switch n.Collect {
	case models.CollectUnion, models.CollectNone, models.CollectList:
	default:
		errs = append(errs, fmt.Sprintf("Node %q: collect must be \"union\", \"list\" or \"none\", got %q", n.Name, n.Collect))
	}

	if len(n.Nodes) == 0 {
		errs = append(errs, fmt.Sprintf("Node %q: a group needs at least one inner node", n.Name))
		return errs
	}

	// Inner node identities, and the per-PR refusals.
	ids := make(map[string]bool, len(n.Nodes))
	for _, inner := range n.Nodes {
		if inner.ID == "" {
			errs = append(errs, fmt.Sprintf("Node %q: an inner node has no id", n.Name))
			continue
		}
		if ids[inner.ID] {
			errs = append(errs, fmt.Sprintf("Node %q: duplicate inner node id %q", n.Name, inner.ID))
		}
		ids[inner.ID] = true
		// An inner group is checked by the same rules. The messages carry the
		// inner node's name, so the author sees which one is at fault
		// however deep it is.
		ve := &ValidationError{}
		checkNode(inner).addTo(ve)
		for _, msg := range ve.Errors {
			errs = append(errs, fmt.Sprintf("Node %q > %s", n.Name, msg))
		}
		if inner.Type == models.NodeTypeGroup {
			continue
		}
		if readsAndArchives(inner) {
			errs = append(errs, fmt.Sprintf("Node %q: inner node %q has after_read, which a group does not support: its items would each move the file", n.Name, inner.ID))
		}
		if _, mapped := inner.Config["map"]; mapped {
			errs = append(errs, fmt.Sprintf("Node %q: inner node %q is not a group but carries a 'map' block; only an inner group maps in this version", n.Name, inner.ID))
		}
	}

	// Inner node types, to check a conditional inner edge leaves a condition.
	innerType := make(map[string]models.NodeType, len(n.Nodes))
	for _, inner := range n.Nodes {
		innerType[inner.ID] = inner.Type
	}

	// Edges reference only inner nodes, the subgraph is acyclic, and it has
	// exactly one entry (no incoming edge) and one terminal (no outgoing). A
	// conditional edge (one that carries a routing label) must leave a
	// condition node, as it does at the top level -- otherwise nothing
	// produces the decision it is labelled against.
	incoming := make(map[string]int, len(n.Nodes))
	outgoing := make(map[string]int, len(n.Nodes))
	routed := false
	for _, e := range n.Edges {
		if !ids[e.From] {
			errs = append(errs, fmt.Sprintf("Node %q: inner edge references unknown node %q", n.Name, e.From))
		}
		if !ids[e.To] {
			errs = append(errs, fmt.Sprintf("Node %q: inner edge references unknown node %q", n.Name, e.To))
		}
		if e.Condition != nil && ids[e.From] && innerType[e.From] != models.NodeTypeCondition {
			errs = append(errs, fmt.Sprintf("Node %q: inner edge %q -> %q carries a routing label but does not leave a condition node", n.Name, e.From, e.To))
		}
		routed = routed || e.Condition != nil
		outgoing[e.From]++
		incoming[e.To]++
	}
	if _, err := topoWaves(n.Nodes, n.Edges); err != nil {
		errs = append(errs, fmt.Sprintf("Node %q: the group's subgraph %v", n.Name, err))
	}
	var entries, terminals int
	for _, inner := range n.Nodes {
		inputs := incoming[inner.ID]
		if inputs == 0 {
			entries++
			inputs = 1 // the item
		}
		if outgoing[inner.ID] == 0 {
			terminals++
		}
		// Branches may meet in a node that reads one input, since an item
		// takes only one of them: that is counted when the item runs. A join
		// needs both its inputs for every item.
		if routed && inputs > 1 && inner.Type != models.NodeTypeJoin {
			continue
		}
		if problem := inputCountProblem(inner, inputs); problem != "" {
			errs = append(errs, fmt.Sprintf("Node %q > %s", n.Name, problem))
		}
	}
	if entries != 1 {
		errs = append(errs, fmt.Sprintf("Node %q: a group's subgraph must have exactly one entry node (no inner input), got %d", n.Name, entries))
	}
	if terminals != 1 {
		errs = append(errs, fmt.Sprintf("Node %q: a group's subgraph must have exactly one terminal node (its output), got %d", n.Name, terminals))
	}
	return errs
}

// runMappedGroup runs a mapped group node through the shared fanOut core,
// executing the subgraph once per item and combining per item by collect.
func (r *Runner) runMappedGroup(ctx context.Context, node models.Node, edgeInputsByFrom map[string]*common.DataSet, nodeAttempt int) (*common.DataSet, error) {
	if errs := mappedGroupErrors(node); len(errs) > 0 {
		return nil, fmt.Errorf("%s", errs[0])
	}
	cfg, err := parseMapConfig(node)
	if err != nil {
		return nil, err
	}
	items, _, err := resolveExpansionItems(node, cfg, edgeInputsByFrom)
	if err != nil {
		return nil, err
	}
	if r.dryRun && len(items) > dryRunMappedItems {
		r.log(node.ID, models.LogLevelInfo, "dry run: mapping the group over the first %d of %d item(s)", dryRunMappedItems, len(items))
		items = items[:dryRunMappedItems]
	}
	timeoutSec := 0
	if t, ok := node.Config["timeout"].(float64); ok && t > 0 {
		timeoutSec = int(t)
	}
	// Each inner node is prepared when the first item reaches it, and once: a
	// secret is not fetched again for every item, and a branch that no item
	// takes needs no connection.
	prepare := make(map[string]func() (preparedNode, error), len(node.Nodes))
	for _, inner := range node.Nodes {
		prepare[inner.ID] = sync.OnceValues(func() (preparedNode, error) { return r.prepareNode(inner) })
	}
	if pool, ok := node.Config["pool"].(string); ok {
		ctx = withHeldPool(ctx, pool)
	}
	// A group's subgraph runs in this process; there is no remote dispatch
	// of a whole subgraph in this version. Each item's per-item contribution
	// to fanOut's union depends on collect: union returns the item's output,
	// none returns an empty, and list wraps the output as one nested row so
	// the union of N items is an N-row collection a later group can map over.
	return r.fanOut(ctx, node, cfg, items, nodeAttempt, false, func(ctx context.Context, i int, key string) (*common.DataSet, error) {
		itemCtx := withItemScope(ctx, node.ID, key)
		progress, err := r.loadProgress(itemCtx, node, key)
		if err != nil {
			return nil, err
		}
		if parked := r.stillWaits(itemCtx, prepare, progress); parked != nil {
			return nil, parked
		}
		itemDS := &common.DataSet{Columns: columnsOf(items[i]), Rows: []common.DataRow{items[i]}}
		out, err := r.executeMappedInstance(ctx, node, nodeAttempt, i, key, len(items), timeoutSec, false, func(ctx context.Context, fencingGen int64, dispatched bool) (*common.DataSet, string, error) {
			ds, err := r.runGroupSubgraph(withItemScope(ctx, node.ID, key), node, prepare, itemDS, key, nodeAttempt, progress)
			return ds, "", err
		})
		if err != nil {
			return nil, err
		}
		switch node.Collect {
		case models.CollectNone:
			// The subgraph ran for its side effects; the group contributes
			// nothing. fanOut unions these empties into one empty dataset.
			return &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}, nil
		case models.CollectList:
			// One row per item, carrying the item's whole output nested under
			// "rows" (with its "columns"), keyed by the item key. fanOut
			// unions these single rows into the collection.
			if out == nil {
				out = &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}
			}
			row := common.DataRow{"key": strings.TrimPrefix(key, itemScope(ctx)), "rows": out.Rows, "columns": out.Columns}
			return &common.DataSet{Columns: []string{"key", "rows", "columns"}, Rows: []common.DataRow{row}}, nil
		default:
			return out, nil
		}
	})
}

type itemScopeKey struct{}

// itemScopeEscaper keeps the "/" that ends an id or a key apart from one
// inside it: both may hold any text.
var (
	itemScopeEscaper   = strings.NewReplacer("~", "~0", "/", "~1")
	itemScopeUnescaper = strings.NewReplacer("~0", "~", "~1", "/")
)

// withItemScope marks what runs under ctx as running for one item of a
// group. A node inside a group runs once per item under one node id, which
// is unique only within that group, so its own instance keys repeat. Reused
// results, attempts and records are found by node id and instance key:
// without the group and item in the key, one item is handed another's
// results. key is the item's instance key, scope included.
func withItemScope(ctx context.Context, groupID, key string) context.Context {
	outer := itemScope(ctx)
	own := strings.TrimPrefix(key, outer)
	return context.WithValue(ctx, itemScopeKey{},
		outer+itemScopeEscaper.Replace(groupID)+"/"+itemScopeEscaper.Replace(own)+"/")
}

// itemScope is the prefix of every instance key made under ctx: the groups
// and items it runs for, outermost first, or "" outside a group.
func itemScope(ctx context.Context) string {
	scope, _ := ctx.Value(itemScopeKey{}).(string)
	return scope
}

// runGroupSubgraph executes one group item's subgraph in topological order,
// resolving each inner edge active or inactive exactly as Runner.Execute does
// at the top level so a `condition` inside the group routes this item on its
// own. The entry node is fed the item row; a node runs when every incoming
// edge has resolved and at least one is active, taking its inputs only from
// the active ones; a node whose incoming edges all resolve inactive is
// skipped and resolves its outgoing edges inactive in turn. A condition
// node's outgoing conditional edges are active only when their label matches
// its decision. The single terminal node's output is the item's result; if
// the terminal is skipped (every branch to it was routed away), the item
// yields an empty dataset and contributes nothing to the union.
//
// A topological pass suffices because every edge into a node leaves a node
// earlier in the order, so by the time a node is reached all its incoming
// edges are resolved. It reuses runNodeLogic for the real per-node work, so
// every built-in node type runs inside a group exactly as it does at the top
// level. Inner nodes carry no separate durability, leasing or schema
// inference in this version (nil schemas, fencing 0): that finer physical
// plan is deferred. mappedGroupErrors has already proved the subgraph is
// acyclic with one entry, one terminal, and conditional edges only out of
// condition nodes.
func (r *Runner) runGroupSubgraph(ctx context.Context, group models.Node, prepare map[string]func() (preparedNode, error), seed *common.DataSet, itemKey string, nodeAttempt int, progress *itemProgress) (*common.DataSet, error) {
	order := TopoOrderedNodes(group.Nodes, group.Edges)
	empty := func() *common.DataSet { return &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}} }

	// Inner edges indexed by target and by source, in edge order so a
	// multi-input inner node (a join) sees its inputs left-to-right as
	// authored.
	type edgeResolution int
	const (
		edgeUnresolved edgeResolution = iota
		edgeActive
		edgeInactive
	)
	incoming := make(map[string][]int, len(group.Nodes))
	outgoing := make(map[string][]int, len(group.Nodes))
	for i, e := range group.Edges {
		incoming[e.To] = append(incoming[e.To], i)
		outgoing[e.From] = append(outgoing[e.From], i)
	}
	edgeState := make([]edgeResolution, len(group.Edges))
	unresolvedIn := make(map[string]int, len(group.Nodes))
	activeIn := make(map[string]int, len(group.Nodes))
	for _, e := range group.Edges {
		unresolvedIn[e.To]++
	}
	resolve := func(edgeIndex int, active bool) {
		if active {
			edgeState[edgeIndex] = edgeActive
			activeIn[group.Edges[edgeIndex].To]++
		} else {
			edgeState[edgeIndex] = edgeInactive
		}
		unresolvedIn[group.Edges[edgeIndex].To]--
	}

	innerOutputs := make(map[string]*common.DataSet, len(group.Nodes))
	results := make(map[string]nodeExecutionResult, len(group.Nodes))
	var terminalOut *common.DataSet
	terminalSkipped := false

	for _, inner := range order {
		froms := incoming[inner.ID]
		isTerminal := len(outgoing[inner.ID]) == 0

		// Skip: every incoming edge resolved and none active. (The entry,
		// with no incoming edge, never takes this branch.)
		if len(froms) > 0 && unresolvedIn[inner.ID] == 0 && activeIn[inner.ID] == 0 {
			for _, ei := range outgoing[inner.ID] {
				resolve(ei, false)
			}
			if isTerminal {
				terminalSkipped = true
			}
			continue
		}

		// Run: inputs come only from active incoming edges, in edge order.
		var input *common.DataSet
		var allInputs []*common.DataSet
		if len(froms) == 0 {
			// The subgraph entry receives the mapped item.
			input = seed
			allInputs = []*common.DataSet{seed}
		} else {
			allInputs = make([]*common.DataSet, 0, len(froms))
			for _, ei := range froms {
				if edgeState[ei] != edgeActive {
					continue
				}
				ds := innerOutputs[group.Edges[ei].From]
				if ds == nil {
					ds = empty()
				}
				allInputs = append(allInputs, ds)
			}
			// A join requires every input; a routed-away branch makes it
			// unsatisfiable, exactly as at the top level.
			if inner.Type == models.NodeTypeJoin && len(allInputs) != len(froms) {
				return nil, fmt.Errorf("group %s (%s) item %s: join node %q (%s) has an inactive required input: %d of %d inputs active",
					group.Name, group.ID, itemKey, inner.Name, inner.ID, len(allInputs), len(froms))
			}
			if len(allInputs) == 0 {
				allInputs = []*common.DataSet{empty()}
			}
			if problem := inputCountProblem(inner, len(allInputs)); problem != "" {
				return nil, fmt.Errorf("group %s (%s) item %s: %s", group.Name, group.ID, itemKey, problem)
			}
			input = allInputs[0]
		}

		// A stable, item-and-node-scoped idempotency key, so a retry of the
		// group re-running this item dedups an inner sink's writes rather
		// than doubling them. The run is part of it: the next run writes its
		// own rows.
		idemKey := fmt.Sprintf("%s:%s:%s:%s", r.run.ID, group.ID, itemKey, inner.ID)
		var res nodeExecutionResult
		var err error
		if done, ok := progress.nodeDone(inner.ID); ok {
			res, err = r.restoreInnerNode(ctx, group, inner, done, progress)
		} else {
			var prepared preparedNode
			if prepared, err = prepare[inner.ID](); err == nil {
				res, err = r.runInnerNode(ctx, prepared, input, allInputs, innerOutputs, nodeAttempt, idemKey)
			}
		}
		if _, waits := errors.AsType[*WaitParkError](err); waits {
			if saveErr := r.saveProgress(ctx, group, progress, results, inner.ID); saveErr != nil {
				err = saveErr
			}
		}
		if err != nil {
			return nil, fmt.Errorf("group %s (%s) item %s: inner node %q (%s): %w", group.Name, group.ID, itemKey, inner.Name, inner.ID, err)
		}
		out := res.output
		if out == nil {
			out = empty()
		}
		innerOutputs[inner.ID] = out
		results[inner.ID] = res

		// Resolve outgoing edges. A conditional edge is active only when its
		// label matches the condition's decision; every other edge is active.
		for _, ei := range outgoing[inner.ID] {
			e := group.Edges[ei]
			active := true
			if e.Condition != nil {
				if inner.Type != models.NodeTypeCondition {
					return nil, fmt.Errorf("group %s (%s) item %s: conditional edge %q -> %q does not leave a condition node",
						group.Name, group.ID, itemKey, e.From, e.To)
				}
				if res.condition == nil {
					return nil, fmt.Errorf("group %s (%s) item %s: condition node %q (%s) produced no routing decision",
						group.Name, group.ID, itemKey, inner.Name, inner.ID)
				}
				active = *e.Condition == *res.condition
			}
			resolve(ei, active)
		}
		if isTerminal {
			terminalOut = out
		}
	}

	if terminalSkipped || terminalOut == nil {
		return empty(), nil
	}
	return terminalOut, nil
}

// restoreInnerNode is the result a node had before the item waited. Its output
// is read only if a node that has not run yet needs it.
func (r *Runner) restoreInnerNode(ctx context.Context, group, inner models.Node, done doneNode, progress *itemProgress) (nodeExecutionResult, error) {
	res := nodeExecutionResult{condition: done.condition}
	needed := slices.ContainsFunc(group.Edges, func(e models.Edge) bool {
		_, ran := progress.nodeDone(e.To)
		return e.From == inner.ID && !ran
	})
	if !done.hasOutput || !needed {
		return res, nil
	}
	var err error
	if res.output, err = r.artifactStore.ReadArtifact(r.run.ID, inner.ID, itemScope(ctx)); err != nil {
		return res, fmt.Errorf("read the output it had before the item waited: %w", err)
	}
	return res, nil
}

// runInnerNode runs one node of a group for one item, holding a slot of its
// connection while it does.
func (r *Runner) runInnerNode(ctx context.Context, node preparedNode, input *common.DataSet, allInputs []*common.DataSet, innerOutputs map[string]*common.DataSet, nodeAttempt int, idemKey string) (nodeExecutionResult, error) {
	release, err := r.acquireConnectionSlots(ctx, node)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	defer release()
	return r.runNodeLogic(node.Node, input, nil, allInputs, make([]columnSchema, len(allInputs)), innerOutputs, nodeAttempt, idemKey, ctx, 0)
}
