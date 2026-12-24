package engine

import (
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// watchBed has a generator "gen" that watches the file `watched`.
type watchBed struct {
	t                *testing.T
	s                *store.SQLiteStore
	e                *Engine
	applier          *recordingApplier
	watched, scratch string
	gen              *models.Pipeline
}

func newWatchBed(t *testing.T) *watchBed {
	t.Helper()
	dir := t.TempDir()
	s, err := storetest.NewSQLiteStore(filepath.Join(dir, "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	b := &watchBed{t: t, s: s, applier: &recordingApplier{}, watched: filepath.Join(dir, "sites.json"), scratch: filepath.Join(dir, "other.json")}
	b.e = drainEngineOnCleanup(t, NewEngine(s))
	b.e.PipelineApplier, b.e.Generators = b.applier, b.applier
	rows := []any{map[string]any{"key": "a", "pipeline": map[string]any{"name": "A"}}}
	writeJSONFile(t, b.watched, rows)
	writeJSONFile(t, b.scratch, rows)
	b.gen = b.generator("gen", b.watched)
	b.add(b.gen)
	return b
}

func (b *watchBed) add(p *models.Pipeline) {
	b.t.Helper()
	if err := b.s.CreatePipeline(p); err != nil {
		b.t.Fatal(err)
	}
	if IsGenerator(p) {
		b.applier.generators = append(b.applier.generators, p.ID)
	}
}

func (b *watchBed) generator(id, reads string) *models.Pipeline {
	p := generatorOf(map[string]any{"apply": "auto", "run_on_input_change": true})
	p.ID, p.Name, p.PipelineID = id, id, id
	p.Nodes[0].Config["path"] = reads
	return p
}

// copier copies the file `from` to the file `to`.
func (b *watchBed) copier(id, from, to string) *models.Pipeline {
	return &models.Pipeline{
		ID: id, Name: id, PipelineID: id, Enabled: true,
		Nodes: []models.Node{
			{ID: "in", Type: models.NodeTypeSourceFile, Name: "In", Config: map[string]any{"path": from, "format": "json"}},
			{ID: "out", Type: models.NodeTypeSinkFile, Name: "Out", Config: map[string]any{"path": to, "format": "json"}},
		},
		Edges: []models.Edge{{From: "in", To: "out"}},
	}
}

// calls adds a call of another pipeline to p.
func (b *watchBed) calls(p *models.Pipeline, called string) *models.Pipeline {
	p.Nodes = append(p.Nodes,
		models.Node{ID: "call", Type: models.NodeTypeCall, Name: "Call", Config: map[string]any{"pipeline_id": called}},
		models.Node{ID: "answer", Type: models.NodeTypeSinkFile, Name: "Answer", Config: map[string]any{"path": b.scratch + ".answer", "format": "json"}})
	p.Edges = append(p.Edges, models.Edge{From: "call", To: "answer"})
	return p
}

// ran runs a pipeline, waits for everything that follows from it, and says
// how often generator id has run since the bed was made.
func (b *watchBed) ran(pipeline, id string) int {
	b.t.Helper()
	if run, err := b.e.RunPipeline(pipeline); run == nil {
		b.t.Fatalf("run %s: %v", pipeline, err)
	}
	b.e.bg.Wait()
	runs, err := b.s.ListRunsByPipeline(id, 100)
	if err != nil {
		b.t.Fatal(err)
	}
	return len(runs)
}

func TestAGeneratorRunsWhenItsInputIsWritten(t *testing.T) {
	b := newWatchBed(t)
	b.add(b.copier("writer", b.scratch, b.watched))
	b.add(b.copier("elsewhere", b.watched, b.scratch))
	if n := b.ran("writer", "gen"); n != 1 {
		t.Fatalf("the generator ran %d times, want 1", n)
	}
	runs, _ := b.s.ListRunsByPipeline("gen", 1)
	by, err := b.s.GetRunAttribution([]string{runs[0].ID})
	if err != nil || by[runs[0].ID].Kind != models.RunTriggerKindDependency {
		t.Errorf("started by %+v, %v", by, err)
	}
	if n := b.ran("elsewhere", "gen"); n != 1 {
		t.Errorf("writing another file ran the generator")
	}
}

func TestWhatDoesNotRunAGenerator(t *testing.T) {
	for name, change := range map[string]func(b *watchBed, gen, writer *models.Pipeline){
		"it does not ask": func(_ *watchBed, gen, _ *models.Pipeline) {
			delete(gen.Nodes[1].Config, "run_on_input_change")
		},
		"it is paused": func(_ *watchBed, gen, _ *models.Pipeline) { gen.Enabled = false },
		"the write failed": func(b *watchBed, _, writer *models.Pipeline) {
			writer.Nodes[0].Config["path"] = b.scratch + ".missing"
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newWatchBed(t)
			gen, writer := b.gen, b.copier("writer", b.scratch, b.watched)
			change(b, gen, writer)
			if err := b.s.UpdatePipeline(gen); err != nil {
				t.Fatal(err)
			}
			b.add(writer)
			if n := b.ran("writer", "gen"); n != 0 {
				t.Errorf("it ran %d times", n)
			}
		})
	}
}

// A generator does not run after what its own run leads to: that would never
// end.
func TestAGeneratorDoesNotStartItself(t *testing.T) {
	after := func(p *models.Pipeline, upstream string) *models.Pipeline {
		p.DependencyRules = []models.DependencyRule{{PipelineID: upstream, Mode: models.DepModeTrigger}}
		return p
	}
	writesToo := func(p *models.Pipeline, path string) *models.Pipeline {
		p.Nodes = append(p.Nodes, models.Node{ID: "also", Type: models.NodeTypeSinkFile, Name: "Also", Config: map[string]any{"path": path, "format": "json"}})
		p.Edges = append(p.Edges, models.Edge{From: "src", To: "also"})
		return p
	}
	for name, build := range map[string]func(b *watchBed){
		"by a dependency": func(b *watchBed) { b.add(after(b.copier("writer", b.scratch, b.watched), "gen")) },
		"by a dependency and a call": func(b *watchBed) {
			b.add(b.calls(after(b.copier("middle", b.scratch, b.scratch), "gen"), "writer"))
			b.add(b.copier("writer", b.scratch, b.watched))
		},
		"by another generator": func(b *watchBed) {
			gen := writesToo(b.gen, b.scratch)
			if err := b.s.UpdatePipeline(gen); err != nil {
				b.t.Fatal(err)
			}
			b.add(writesToo(b.generator("writer", b.scratch), b.watched))
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newWatchBed(t)
			build(b)
			if n := b.ran("writer", "gen"); n != 0 {
				t.Errorf("after the pipeline it starts, it ran %d times", n)
			}
			if n := b.ran("gen", "gen"); n != 1 {
				t.Errorf("one run became %d", n)
			}
		})
	}
}

// Which pipeline a call runs may depend on data, so the caller is found from
// the run.
func TestARunCountsAsItsCallers(t *testing.T) {
	b := newWatchBed(t)
	middle := b.copier("middle", b.scratch, b.scratch)
	middle.DependencyRules = []models.DependencyRule{{PipelineID: "gen", Mode: models.DepModeTrigger}}
	b.add(middle)
	b.add(b.copier("writer", b.scratch, b.watched))
	if _, err := b.e.RunPipelineOpts("middle", RunOptions{RunID: "parent"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RunPipelineOpts("writer", RunOptions{ParentRunID: "parent", ParentNodeID: "call"}); err != nil {
		t.Fatal(err)
	}
	b.e.bg.Wait()
	if runs, _ := b.s.ListRunsByPipeline("gen", 10); len(runs) != 0 {
		t.Errorf("the generator ran %d times after a run it leads to", len(runs))
	}
}

func TestACallToADeletedPipelineIsNoLoop(t *testing.T) {
	b := newWatchBed(t)
	gen := b.calls(b.gen, "gone")
	if err := b.s.UpdatePipeline(gen); err != nil {
		t.Fatal(err)
	}
	b.add(b.copier("writer", b.scratch, b.watched))
	if n := b.ran("writer", "gen"); n != 1 {
		t.Errorf("the generator ran %d times, want 1", n)
	}
}

// A write that finishes while the generator runs waits for that run.
func TestWritesDuringARunShareTheNext(t *testing.T) {
	b := newWatchBed(t)
	b.add(b.copier("writer", b.scratch, b.watched))
	started, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	b.applier.during = func() {
		first.Do(func() {
			close(started)
			<-release
		})
	}
	write := func() {
		if _, err := b.e.RunPipeline("writer"); err != nil {
			t.Error(err)
		}
	}
	waiting := func() bool {
		b.e.inputRuns.mu.Lock()
		defer b.e.inputRuns.mu.Unlock()
		return b.e.inputRuns.next["gen"] != nil
	}
	write()
	<-started
	write()
	for deadline := time.Now().Add(10 * time.Second); !waiting(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Error("the second write did not wait for the first run")
			break
		}
	}
	close(release)
	b.e.bg.Wait()
	if n := len(b.applier.got); n != 2 {
		t.Errorf("the generator applied %d times, want 2", n)
	}
}

func TestDatasetsOf(t *testing.T) {
	got := datasetsOf([]PipelineAsset{
		{ID: "table:orders", Type: "table", Name: "orders"},
		{ID: "table:unknown_table", Type: "table", Name: "unknown_table"},
		{ID: "table:unknown_db", Type: "table", Name: "unknown_db"},
		{ID: "table:", Type: "table"},
		{ID: "api:https://example.com", Type: "api", Name: "https://example.com"},
		{ID: "file:/data/${item.region}.csv", Type: "file", Name: "${item.region}.csv"},
	})
	if fmt.Sprint(got) != "map[table:orders:true]" {
		t.Errorf("got %v", got)
	}
}

func TestCoalescerRunsTheLatestOfWhatCameMeanwhile(t *testing.T) {
	var c coalescer
	var runs atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.do("g", func() {
			if runs.Add(1) == 1 {
				close(started)
				<-release
			}
		})
	}()
	<-started
	for range 5 {
		c.do("g", func() { t.Error("ran, though a later one came") })
	}
	c.do("g", func() { runs.Add(1) })
	other := false
	c.do("h", func() { other = true })
	close(release)
	<-done
	if n := runs.Load(); n != 2 || !other {
		t.Errorf("ran %d times, want 2; another key ran: %v", n, other)
	}
	c.do("g", func() { runs.Add(1) })
	if n := runs.Load(); n != 3 {
		t.Errorf("a later request ran it %d times in all, want 3", n)
	}
}
