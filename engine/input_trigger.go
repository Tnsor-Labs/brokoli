package engine

// Running a generator when what it reads changes (ADR-050 phase 5, #971).
//
// A generator that asks for it runs again after another pipeline of its
// workspace writes one of its inputs. Which datasets a pipeline reads and
// writes comes from the lineage graph (PipelineAssets), so what starts a
// generator is what its lineage shows.

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/Tnsor-Labs/brokoli/models"
)

// watchesInput reports whether p is a generator that runs when its input
// changes.
func watchesInput(p *models.Pipeline) bool {
	for _, n := range p.Nodes {
		if n.Type == models.NodeTypeApplyPipelines {
			cfg, err := parseApplyPipelinesConfig(n.Config)
			return err == nil && cfg.runOnInputChange
		}
	}
	return false
}

type assetSet map[string]bool

// datasetsOf is the subset of assets one pipeline can write and another
// read. An asset without a name of its own, or whose name depends on a
// mapped item, could be any dataset, and is none.
func datasetsOf(assets []PipelineAsset) assetSet {
	set := make(assetSet, len(assets))
	for _, a := range assets {
		switch {
		case a.Type == "api", a.Name == "", a.Name == unknownTable, a.Name == unknownDatabase, strings.Contains(a.ID, "${"):
		default:
			set[a.ID] = true
		}
	}
	return set
}

func (s assetSet) meets(other assetSet) bool {
	for id := range s {
		if other[id] {
			return true
		}
	}
	return false
}

func readsOf(p *models.Pipeline) assetSet {
	in, _ := PipelineAssets(p)
	return datasetsOf(in)
}

func writesOf(p *models.Pipeline) assetSet {
	_, out := PipelineAssets(p)
	return datasetsOf(out)
}

// fireInputWatchers runs the generators that read what upstream, which just
// succeeded, writes. deps are the dependencies within its organization.
func (e *Engine) fireInputWatchers(finished *models.Run, upstream *models.Pipeline, deps []models.PipelineDepSummary) {
	if e.Generators == nil {
		return
	}
	written := writesOf(upstream)
	if len(written) == 0 {
		return
	}
	generators, err := e.Generators.Generators(upstream.OrgID, upstream.WorkspaceID)
	if err != nil {
		log.Printf("input trigger: list the generators beside %s: %v", upstream.ID, err)
		return
	}
	watchers := make(map[string]assetSet)
	for _, id := range generators {
		g, err := e.store.GetPipeline(id)
		if err != nil {
			log.Printf("input trigger: read generator %s: %v", id, err)
			continue
		}
		if g.Enabled && watchesInput(g) {
			watchers[g.ID] = readsOf(g)
		}
	}
	for id, reads := range watchers {
		if !reads.meets(written) {
			continue
		}
		loops, err := e.startsAny(id, e.withCallers(finished), deps, watchers)
		if err != nil {
			log.Printf("input trigger: %s: %v", id, err)
			continue
		}
		if loops {
			continue
		}
		e.goBG(func() { e.inputRuns.do(id, func() { e.runInputWatcher(id, finished.ID) }) })
	}
}

func (e *Engine) runInputWatcher(id, finishedRunID string) {
	// A run that waits on the queue or for its turn has yet to read its
	// input, and answers for this change too.
	latest, err := e.store.ListRecentRunsByPipelineIDs([]string{id}, 1)
	if err != nil {
		log.Printf("input trigger: read the runs of %s: %v", id, err)
	} else if len(latest[id]) > 0 {
		run := latest[id][0]
		if run.Status == models.RunStatusPending || run.Status == models.RunStatusWaiting && run.BlockedByRunID != "" {
			return
		}
	}
	e.startDependent(id, finishedRunID)
}

// withCallers is the pipeline of run and those of the runs that called it.
func (e *Engine) withCallers(run *models.Run) map[string]bool {
	pipelines := map[string]bool{run.PipelineID: true}
	seen := map[string]bool{run.ID: true}
	for parent := run.ParentRunID; parent != "" && !seen[parent]; {
		seen[parent] = true
		caller, err := e.store.GetRun(parent)
		if err != nil || caller == nil {
			break
		}
		pipelines[caller.PipelineID] = true
		parent = caller.ParentRunID
	}
	return pipelines
}

// startsAny reports whether a run of the generator leads to a run of one of
// targets: by a trigger dependency, a call, or another generator that watches
// what is written on the way. Running the generator after such a run would
// never stop.
func (e *Engine) startsAny(generatorID string, targets map[string]bool, deps []models.PipelineDepSummary, watchers map[string]assetSet) (bool, error) {
	startedBy := make(map[string][]string)
	for i := range deps {
		for _, rule := range deps[i].Triggers() {
			startedBy[rule.PipelineID] = append(startedBy[rule.PipelineID], deps[i].ID)
		}
	}
	seen := map[string]bool{generatorID: true}
	for queue := []string{generatorID}; len(queue) > 0; queue = queue[1:] {
		id := queue[0]
		if targets[id] {
			return true, nil
		}
		p, err := e.store.GetPipeline(id)
		if errors.Is(err, sql.ErrNoRows) {
			continue // a call to a pipeline that is gone
		}
		if err != nil {
			return false, fmt.Errorf("read %s, which it starts: %w", id, err)
		}
		next := append(startedBy[id], callsFrom(p.Nodes)...)
		written := writesOf(p)
		for watcher, reads := range watchers {
			if reads.meets(written) {
				next = append(next, watcher)
			}
		}
		for _, n := range next {
			if !seen[n] {
				seen[n] = true
				queue = append(queue, n)
			}
		}
	}
	return false, nil
}

// callsFrom lists the pipelines that the call nodes among nodes name, those
// inside groups included. A name that depends on data is left out: withCallers finds the
// caller of such a run.
func callsFrom(nodes []models.Node) []string {
	var called []string
	for _, n := range nodes {
		if id := getStr(n.Config, "pipeline_id"); n.Type == models.NodeTypeCall && id != "" && !strings.Contains(id, "${") {
			called = append(called, id)
		}
		called = append(called, callsFrom(n.Nodes)...)
	}
	return called
}

// coalescer runs a function for each key one at a time. Of those that arrive
// while one runs, only the latest follows it.
type coalescer struct {
	mu   sync.Mutex
	next map[string]func() // a key is present while its function runs
}

func (c *coalescer) do(key string, fn func()) {
	c.mu.Lock()
	if _, running := c.next[key]; running {
		c.next[key] = fn
		c.mu.Unlock()
		return
	}
	if c.next == nil {
		c.next = make(map[string]func())
	}
	for fn != nil {
		c.next[key] = nil
		c.mu.Unlock()
		fn()
		c.mu.Lock()
		fn = c.next[key]
	}
	delete(c.next, key)
	c.mu.Unlock()
}
