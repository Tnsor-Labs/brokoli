package engine

// The physical planner (ADR-015, #90 M2): turn a logical pipeline into
// the physical plan the engine would schedule. This slice produces the
// plan on demand for explanation before execution — it does not persist
// instances or drive dispatch. It mirrors the runner's real semantics
// so the explanation is truthful: a node is in the first stage that comes
// after every node it waits for, and its work-unit shape is read from the
// same config the handlers read (pagination execution policy, expansion
// blocks).

import (
	"cmp"
	"encoding/json"
	"fmt"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// PlanPipeline computes the physical plan for a pipeline. It returns an
// error only when the graph can't be staged (a cycle) — the executable
// validator catches that earlier at save time, but the planner must not
// loop on a bad graph reached another way.
//
// executors say which nodes are read in units their connector plans.
func PlanPipeline(p *models.Pipeline, executors ...extensions.NodeExecutor) (*models.PhysicalPlan, error) {
	waves, err := topoWaves(p.Nodes, p.Edges)
	if err != nil {
		return nil, err
	}
	plan := &models.PhysicalPlan{PipelineID: p.PipelineID, IRVersion: p.IRVersion}
	for i, wave := range waves {
		stage := models.PhysicalStage{Index: i}
		for _, n := range wave {
			unit := planNode(n, executors)
			stage.WorkUnits = append(stage.WorkUnits, unit)
			if unit.RuntimeResolved {
				plan.DynamicNodes++
			} else {
				plan.StaticInstanceCount += unit.StaticInstanceCount
			}
		}
		plan.Stages = append(plan.Stages, stage)
	}
	return plan, nil
}

// planNode classifies one logical node's physical shape from its config,
// reading exactly the keys the runtime handlers read.
func planNode(n models.Node, executors []extensions.NodeExecutor) models.PhysicalWorkUnit {
	u := models.PhysicalWorkUnit{
		LogicalNodeID:       n.ID,
		NodeType:            string(n.Type),
		Kind:                models.WorkUnitSingle,
		InstanceKeyTemplate: n.ID,
		StaticInstanceCount: 1,
		RetryScope:          models.RetryScopeNode,
		Explain:             "one instance, retried as a whole node",
	}

	// Dynamic expansion: a code node carrying an `expansion` or `map`
	// block fans out to one instance per item in the resolved upstream
	// collection. The explanation reads the same parsed config the runtime
	// uses, so it cannot describe a limit the runtime does not apply.
	if nodeHasExpansion(n) || nodeIsMapped(n) {
		u.Kind = models.WorkUnitExpansion
		u.RuntimeResolved = true
		u.StaticInstanceCount = 0
		u.RetryScope = models.RetryScopeWorkUnit
		u.InstanceKeyTemplate = n.ID + "[<item>]"
		u.ConcurrencyGroup = n.ID
		cfg, err := parseExpansionConfig(n)
		if err != nil {
			u.Explain = "fans out at runtime; its fan-out config is invalid: " + err.Error()
			return u
		}
		if cfg.KeyColumn != "" {
			u.InstanceKeyTemplate = fmt.Sprintf("%s[<%s>]", n.ID, cfg.KeyColumn)
		}
		u.MaxConcurrency = cfg.parallelism(false)
		u.Explain = fmt.Sprintf("fans out over %d input(s): %v at runtime; at most %d item(s), %d at a time on one worker, each retried independently; a failed item: %s",
			len(cfg.Over), sortedKeys(stringMapToInterface(cfg.Over)), cfg.MaxInstances, u.MaxConcurrency, cfg.OnItemFailure)
		return u
	}

	// Paginated source: pages are fetched as bounded, page-retried work
	// within the node. Page count is runtime-resolved.
	if _, ok := mapField(n.Config, "pagination"); ok {
		u.Kind = models.WorkUnitPagination
		u.RuntimeResolved = true
		u.StaticInstanceCount = 0
		u.RetryScope = models.RetryScopeWorkUnit
		u.InstanceKeyTemplate = n.ID + "#page-<n>"
		u.ConcurrencyGroup = n.ID
		u.MaxConcurrency = 1 // matches rest_fetcher's default max_concurrency
		if exec, ok := mapField(n.Config, "execution"); ok {
			if mc, ok := intField(exec, "max_concurrency"); ok && mc > 0 {
				u.MaxConcurrency = mc
			}
		}
		u.Explain = fmt.Sprintf("fetches pages at runtime; %s; ≤%d concurrent, each page retried independently", executionPolicyExplain(n.Config), u.MaxConcurrency)
		return u
	}

	if plansUnits(n, executors) {
		u.Kind = models.WorkUnitConnector
		u.RuntimeResolved = true
		u.StaticInstanceCount = 0
		u.RetryScope = models.RetryScopeWorkUnit
		u.InstanceKeyTemplate = n.ID + "[<unit>]"
		u.ConcurrencyGroup = n.ID
		limits := currentMapLimits()
		parallel, err := unitConcurrency(n, limits)
		if err != nil {
			u.Explain = "read in units its connector plans at runtime; its config is invalid: " + err.Error()
			return u
		}
		u.MaxConcurrency = parallel
		u.Explain = fmt.Sprintf("read in the units its connector plans at runtime; at most %d, %d at a time, each retried independently", limits.MaxItems, parallel)
	}
	return u
}

// plansUnits reports whether the executor that runs n reads it in units.
func plansUnits(n models.Node, executors []extensions.NodeExecutor) bool {
	for _, exec := range executors {
		if exec != nil && exec.CanHandle(string(n.Type)) {
			reader, ok := exec.(extensions.UnitReader)
			return ok && reader.PlansUnits(string(n.Type))
		}
	}
	return false
}

func executionPolicyExplain(config map[string]any) string {
	exec, ok := mapField(config, "execution")
	if !ok {
		return "default timeout/retry/rate/checkpoint policy"
	}
	return fmt.Sprintf("timeout=%v, retries=%v, rate=%v req/s, checkpoint_every=%v",
		config["timeout"], config["max_retries"], exec["requests_per_second"], exec["checkpoint_every"])
}

// ProjectRunInstances returns the physical instances that executed in a
// run, projected from the records the run already keeps (ADR-015 §8, #90:
// "physical stages/instances on demand"). Plain nodes contribute one
// `single` instance each; a dynamic-expansion node contributes one
// `expansion` instance per resolved item — the node's own NodeRun stays
// the aggregate summary and is not itself emitted as an instance.
//
// It reads through the optional ExpansionInstanceStore capability; a
// store without it still projects the single-node instances. Pages of a
// paginated source are not individually recorded yet, so such a node
// projects as one single instance — honest about what's persisted.
func ProjectRunInstances(s store.Store, runID string) ([]models.PhysicalInstance, error) {
	nodeRuns, err := s.ListNodeRunsByRun(runID)
	if err != nil {
		return nil, err
	}

	// Which nodes fanned out — those have expansion_instances rows and
	// their per-item instances replace the single-node projection.
	expansionByNode := map[string][]models.ExpansionInstance{}
	if es, ok := s.(store.ExpansionInstanceStore); ok {
		items, err := es.ListExpansionInstancesByRun(runID)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			expansionByNode[it.NodeID] = append(expansionByNode[it.NodeID], it)
		}
	}

	kinds := plannedKinds(s, runID)
	var out []models.PhysicalInstance
	for _, nr := range nodeRuns {
		if _, fanned := expansionByNode[nr.NodeID]; fanned {
			continue // fan-out node: its instances come from the expansion rows
		}
		out = append(out, models.PhysicalInstance{
			LogicalNodeID: nr.NodeID,
			Kind:          models.WorkUnitSingle,
			InstanceKey:   nr.NodeID,
			Index:         0,
			Status:        nr.Status,
			RowCount:      nr.RowCount,
			StartedAt:     nr.StartedAt,
			DurationMs:    nr.DurationMs,
			Error:         nr.Error,
			Attempt:       nr.Attempt,
		})
	}
	for nodeID, items := range expansionByNode {
		for _, it := range items {
			key := it.InstanceKey
			if key == "" {
				key = fmt.Sprintf("%s[%d]", nodeID, it.InstanceIndex)
			}
			out = append(out, models.PhysicalInstance{
				LogicalNodeID: nodeID,
				Kind:          cmp.Or(kinds[nodeID], models.WorkUnitExpansion),
				InstanceKey:   key,
				Index:         it.InstanceIndex,
				Status:        it.Status,
				RowCount:      it.RowCount,
				StartedAt:     it.StartedAt,
				DurationMs:    it.DurationMs,
				Error:         it.Error,
				Attempt:       it.NodeAttempt,
			})
		}
	}
	return out, nil
}

// plannedKinds is each node's kind of work in the plan the run was saved
// with, or nothing when it has none.
func plannedKinds(s store.Store, runID string) map[string]models.WorkUnitKind {
	plans, ok := s.(store.PhysicalPlanStore)
	if !ok {
		return nil
	}
	raw, err := plans.GetRunPlan(runID)
	if err != nil {
		return nil
	}
	var plan models.PhysicalPlan
	if json.Unmarshal([]byte(raw), &plan) != nil {
		return nil
	}
	kinds := make(map[string]models.WorkUnitKind)
	for _, stage := range plan.Stages {
		for _, u := range stage.WorkUnits {
			kinds[u.LogicalNodeID] = u.Kind
		}
	}
	return kinds
}

// TopoOrderedNodes flattens topoWaves into one dependency-ordered list --
// the row order the grid view (#400) reads correctly, because it is the
// order the runner actually executes in. A cyclic graph (which Validate
// refuses at persistence, so only historical corruption could produce)
// falls back to authored order rather than erroring: the grid is a view,
// and a view that refuses to render helps nobody diagnose anything.
func TopoOrderedNodes(nodes []models.Node, edges []models.Edge) []models.Node {
	waves, err := topoWaves(nodes, edges)
	if err != nil {
		return nodes
	}
	out := make([]models.Node, 0, len(nodes))
	for _, w := range waves {
		out = append(out, w...)
	}
	return out
}

// topoWaves groups nodes into dependency waves (Kahn by level): every
// node in wave i has all its predecessors in waves < i. The runner does not
// wait for a whole wave: a node starts when its own predecessors have ended.
func topoWaves(nodes []models.Node, edges []models.Edge) ([][]models.Node, error) {
	byID := make(map[string]models.Node, len(nodes))
	indeg := make(map[string]int, len(nodes))
	adj := make(map[string][]string)
	for _, n := range nodes {
		byID[n.ID] = n
		indeg[n.ID] = 0
	}
	for _, e := range edges {
		if _, ok := byID[e.From]; !ok {
			continue
		}
		if _, ok := byID[e.To]; !ok {
			continue
		}
		adj[e.From] = append(adj[e.From], e.To)
		indeg[e.To]++
	}

	// Preserve authored order within a wave for stable, readable plans.
	var current []string
	for _, n := range nodes {
		if indeg[n.ID] == 0 {
			current = append(current, n.ID)
		}
	}

	var waves [][]models.Node
	placed := 0
	for len(current) > 0 {
		wave := make([]models.Node, 0, len(current))
		var next []string
		for _, id := range current {
			wave = append(wave, byID[id])
			placed++
		}
		// Decrement successors after the whole wave, so a node only drops
		// into the next wave once every predecessor in this wave is done.
		for _, id := range current {
			for _, succ := range adj[id] {
				indeg[succ]--
				if indeg[succ] == 0 {
					next = append(next, succ)
				}
			}
		}
		waves = append(waves, wave)
		current = next
	}
	if placed < len(nodes) {
		return nil, fmt.Errorf("pipeline contains a cycle; cannot compute a physical plan")
	}
	return waves, nil
}

// --- small typed config accessors (node config is map[string]any) ---

func mapField(cfg map[string]any, key string) (map[string]any, bool) {
	if cfg == nil {
		return nil, false
	}
	m, ok := cfg[key].(map[string]any)
	return m, ok
}

func intField(cfg map[string]any, key string) (int, bool) {
	if cfg == nil {
		return 0, false
	}
	switch v := cfg[key].(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64: // JSON numbers decode to float64
		return int(v), true
	}
	return 0, false
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	// small maps; insertion into a slice + simple sort keeps output stable
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// stringMapToInterface adapts a string map for sortedKeys.
func stringMapToInterface(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// topoSort performs Kahn's algorithm for topological ordering.
// savePhysicalPlan computes and persists the run's physical plan, best
// effort. Skips silently if the store doesn't implement the optional
// PhysicalPlanStore capability, if planning fails (the executable
// validator already rejects unplannable graphs at save time), or if the
// write fails — none of which should abort a run.
func (r *Runner) savePhysicalPlan() {
	pp, ok := r.store.(store.PhysicalPlanStore)
	if !ok {
		return
	}
	plan, err := PlanPipeline(r.pipe, r.executors...)
	if err != nil {
		return
	}
	planJSON, err := json.Marshal(plan)
	if err != nil {
		return
	}
	if err := pp.SaveRunPlan(r.run.ID, string(planJSON)); err != nil {
		r.log("", models.LogLevelWarning, "could not persist physical plan: %v", err)
	}
}

// savePhysicalInstances persists the run's physical instances, best
// effort. Runs at Execute exit (deferred), by which point node_runs and
// any expansion_instances are written, so the projection is complete.
// Skips silently if the store lacks the optional capability or the run
// row never got created.
func (r *Runner) savePhysicalInstances() {
	pi, ok := r.store.(store.PhysicalInstanceStore)
	if !ok || r.run == nil {
		return
	}
	instances, err := ProjectRunInstances(r.store, r.run.ID)
	if err != nil || len(instances) == 0 {
		return
	}
	if err := pi.SavePhysicalInstances(r.run.ID, instances); err != nil {
		r.log("", models.LogLevelWarning, "could not persist physical instances: %v", err)
	}
}

func topoSort(nodes []models.Node, edges []models.Edge) ([]models.Node, error) {
	nodeMap := make(map[string]models.Node)
	inDegree := make(map[string]int)
	adj := make(map[string][]string)

	for _, n := range nodes {
		nodeMap[n.ID] = n
		inDegree[n.ID] = 0
	}

	for _, e := range edges {
		adj[e.From] = append(adj[e.From], e.To)
		inDegree[e.To]++
	}

	var queue []string
	for _, n := range nodes {
		if inDegree[n.ID] == 0 {
			queue = append(queue, n.ID)
		}
	}

	var sorted []models.Node
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		sorted = append(sorted, nodeMap[id])

		for _, next := range adj[id] {
			inDegree[next]--
			if inDegree[next] == 0 {
				queue = append(queue, next)
			}
		}
	}

	if len(sorted) != len(nodes) {
		return nil, fmt.Errorf("cycle detected in pipeline graph")
	}

	return sorted, nil
}
